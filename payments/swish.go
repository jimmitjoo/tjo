package payments

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/webhook"
)

const (
	// SwishProductionURL is the Swish Commerce production API base URL.
	SwishProductionURL = "https://cpc.getswish.net/swish-cpcapi"
	// SwishTestURL is the Swish Merchant Simulator (MSS) sandbox base URL.
	SwishTestURL = "https://mss.cpc.getswish.net/swish-cpcapi"

	// SwishCallbackTokenHeader is the header checked by SwishDriver's default
	// callback verifier when a shared callback token is configured.
	SwishCallbackTokenHeader = "X-Swish-Callback-Token"

	defaultSwishRefundSettleWindow = 15 * time.Minute
	maxSwishRefundAttempts         = 2

	maxSwishResponse = 2 << 20 // 2 MiB
)

// SwishError represents an error returned by the Swish Commerce HTTP API.
type SwishError struct {
	HTTPStatus int
	ErrorCode  string
	Message    string

	// confirmedNotCreated is set when Swish returned RP09/RF09 and GET
	// /api/v1/refunds/{uuid} returned 404 Not Found, proving no refund was
	// created at Swish for any attempted instructionUUID.
	confirmedNotCreated bool
}

func (e *SwishError) Error() string {
	if e.ErrorCode != "" {
		return fmt.Sprintf("payments/swish: HTTP %d (%s): %s", e.HTTPStatus, e.ErrorCode, e.Message)
	}
	return fmt.Sprintf("payments/swish: HTTP %d: %s", e.HTTPStatus, e.Message)
}

// Permanent reports whether Swish definitely rejected the request (HTTP 4xx
// except 408 Request Timeout, 409 Conflict, 429 Too Many Requests, and
// instructionUUID-already-used codes RP09 / RF09 which are ambiguous until
// verified absent via GET /api/v1/refunds/{id}).
func (e *SwishError) Permanent() bool {
	if e.confirmedNotCreated {
		return true
	}
	if strings.EqualFold(e.ErrorCode, "RP09") || strings.EqualFold(e.ErrorCode, "RF09") {
		return false
	}
	return e.HTTPStatus >= 400 && e.HTTPStatus < 500 &&
		e.HTTPStatus != http.StatusRequestTimeout &&
		e.HTTPStatus != http.StatusConflict &&
		e.HTTPStatus != http.StatusTooManyRequests
}

// ConfirmedNotCreated reports whether Swish positively confirmed via
// RP09/RF09 plus GET /api/v1/refunds/{uuid} == 404 that no refund resource
// exists for any attempted instructionUUID.
func (e *SwishError) ConfirmedNotCreated() bool {
	return e.confirmedNotCreated
}

func isSwishRP09OrRF09(err error) bool {
	var se *SwishError
	if errors.As(err, &se) {
		return strings.EqualFold(se.ErrorCode, "RP09") || strings.EqualFold(se.ErrorCode, "RF09")
	}
	return false
}

func isSwishNotFound(err error) bool {
	var se *SwishError
	return errors.As(err, &se) && se.HTTPStatus == http.StatusNotFound
}

func isValidSwishReference(ref string) bool {
	if len(ref) == 0 || len(ref) > 35 {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' {
			return false
		}
	}
	return true
}

func isSwishAmbiguous(err error) bool {
	if err == nil {
		return false
	}
	var se *SwishError
	if errors.As(err, &se) {
		return !se.Permanent()
	}
	return true
}

// SwishConfig holds required merchant configuration for Swish Commerce.
type SwishConfig struct {
	PayeeAlias  string // Swedish Swish merchant number, e.g. "1231181189"
	CallbackURL string // HTTPS callback URL Swish posts payment/refund updates to
	BaseURL     string // defaults to SwishProductionURL
}

// SwishOption configures NewSwishDriver.
type SwishOption func(*SwishDriver) error

// WithSwishBaseURL overrides the Swish API base URL (for MSS sandbox or tests).
func WithSwishBaseURL(baseURL string) SwishOption {
	return func(d *SwishDriver) error {
		if baseURL != "" {
			d.baseURL = strings.TrimRight(baseURL, "/")
		}
		return nil
	}
}

// WithSwishHTTPClient overrides the HTTP client (useful for custom mTLS or httptest).
func WithSwishHTTPClient(c *http.Client) SwishOption {
	return func(d *SwishDriver) error {
		if c != nil {
			d.client = c
		}
		return nil
	}
}

// WithSwishTLSConfig configures mutual TLS (mTLS) on the driver's HTTP client
// using Tjo's retrying httpclient transport.
func WithSwishTLSConfig(tlsCfg *tls.Config) SwishOption {
	return func(d *SwishDriver) error {
		if tlsCfg == nil {
			return errors.New("payments/swish: nil tls.Config")
		}
		base := http.DefaultTransport.(*http.Transport).Clone()
		base.TLSClientConfig = tlsCfg.Clone()
		d.client = httpclient.New(httpclient.WithTransport(base))
		return nil
	}
}

// WithSwishCertPEM configures mTLS directly from PEM-encoded merchant client
// certificate, private key, and optional Swish root CA bundle.
func WithSwishCertPEM(certPEM, keyPEM, caPEM []byte) SwishOption {
	return func(d *SwishDriver) error {
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return fmt.Errorf("payments/swish: load client keypair: %w", err)
		}
		tlsCfg := &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}
		if len(caPEM) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return errors.New("payments/swish: failed to parse CA PEM")
			}
			tlsCfg.RootCAs = pool
		}
		return WithSwishTLSConfig(tlsCfg)(d)
	}
}

// WithSwishCallbackToken configures a secret callback token verified in
// constant time via the X-Swish-Callback-Token header or ?token= query param.
// Because Swish callbacks are not HMAC-signed, ParseWebhook also verifies
// payment state directly against Swish's mTLS API by default.
func WithSwishCallbackToken(token string) SwishOption {
	return func(d *SwishDriver) error {
		if strings.TrimSpace(token) == "" {
			return errors.New("payments/swish: callback token cannot be empty")
		}
		d.callbackToken = token
		return nil
	}
}

// WithSwishWebhookVerifier configures a custom webhook.Verifier (for example,
// checking a reverse-proxy verified client-certificate header).
func WithSwishWebhookVerifier(v webhook.Verifier) SwishOption {
	return func(d *SwishDriver) error {
		if v == nil {
			return errors.New("payments/swish: webhook verifier cannot be nil")
		}
		d.customVerifier = v
		return nil
	}
}

// WithSwishVerifyCallbacksViaAPI controls whether ParseWebhook confirms the
// authoritative payment or refund status over mTLS against Swish's GET API
// before trusting an unsigned callback body (default true).
func WithSwishVerifyCallbacksViaAPI(v bool) SwishOption {
	return func(d *SwishDriver) error {
		d.verifyCallbacksViaAPI = v
		return nil
	}
}

// WithSwishRefundSettleWindow configures how long a Swish refund instructionUUID
// that returned an ambiguous error (such as 504/500/RP09) must remain absent
// (GET /api/v1/refunds/{uuid} == 404) before a later retry may send a fresh
// generation UUID or release the reservation (default 15 minutes).
//
// Attempt timestamps are recorded immediately before PUT using Manager's clock.
// In multi-node deployments, clock skew between servers reduces the effective
// settle window by the skew amount, so keep nodes NTP-synchronized or add margin
// to the configured window.
func WithSwishRefundSettleWindow(window time.Duration) SwishOption {
	return func(d *SwishDriver) error {
		if window < 0 {
			return errors.New("payments/swish: refund settle window cannot be negative")
		}
		d.refundSettleWindow = window
		return nil
	}
}

// SwishDriver implements Driver against the Swish Commerce API (v2 create,
// v1 read/cancel, mTLS, payment requests, cancellation, asynchronous refunds,
// reconciliation, and API-verified callbacks).
type SwishDriver struct {
	payeeAlias            string
	callbackURL           string
	baseURL               string
	client                *http.Client
	callbackToken         string
	customVerifier        webhook.Verifier
	verifyCallbacksViaAPI bool
	refundSettleWindow    time.Duration
}

// NewSwishDriver creates a SwishDriver for Swedish SEK payments.
func NewSwishDriver(cfg SwishConfig, opts ...SwishOption) (*SwishDriver, error) {
	if strings.TrimSpace(cfg.PayeeAlias) == "" {
		return nil, errors.New("payments/swish: PayeeAlias is required")
	}
	if strings.TrimSpace(cfg.CallbackURL) == "" {
		return nil, errors.New("payments/swish: CallbackURL is required")
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = SwishProductionURL
	}
	d := &SwishDriver{
		payeeAlias:            strings.TrimSpace(cfg.PayeeAlias),
		callbackURL:           strings.TrimSpace(cfg.CallbackURL),
		baseURL:               baseURL,
		client:                httpclient.New(),
		verifyCallbacksViaAPI: true,
		refundSettleWindow:    defaultSwishRefundSettleWindow,
	}
	for _, opt := range opts {
		if opt != nil {
			if err := opt(d); err != nil {
				return nil, err
			}
		}
	}
	return d, nil
}

// Name returns "swish".
func (d *SwishDriver) Name() string { return "swish" }

func (d *SwishDriver) CreateIntent(ctx context.Context, req CreateIntentRequest, _ string) (ProviderIntent, error) {
	if req.OffSession {
		return ProviderIntent{}, fmt.Errorf("%w: Swish does not support off-session payments", ErrUnsupported)
	}
	if req.CaptureMode == CaptureManual {
		return ProviderIntent{}, fmt.Errorf("%w: Swish captures immediately and does not support manual capture", ErrUnsupported)
	}
	if strings.ToUpper(req.Amount.Currency) != "SEK" {
		return ProviderIntent{}, fmt.Errorf("%w: Swish supports SEK only, got %q", ErrInvalidAmount, req.Amount.Currency)
	}
	ref := strings.TrimSpace(req.Reference)
	if ref != "" && !isValidSwishReference(ref) {
		return ProviderIntent{}, fmt.Errorf("payments/swish: invalid payeePaymentReference %q (must be 1-35 chars of a-zA-Z0-9-)", ref)
	}

	idem := req.IdempotencyKey
	if idem == "" {
		idem = newID("swishpay")
	}
	instructionUUID := swishUUID("pay:" + idem)
	body := map[string]any{
		"callbackUrl": d.callbackURL,
		"payeeAlias":  d.payeeAlias,
		"amount":      swishDecimalAmount(req.Amount),
		"currency":    "SEK",
	}
	if ref != "" {
		body["payeePaymentReference"] = ref
	}
	payerAlias := strings.TrimSpace(req.PayerPhone)
	if payerAlias == "" {
		payerAlias = strings.TrimSpace(req.Metadata["payer_alias"])
	}
	if payerAlias != "" {
		body["payerAlias"] = payerAlias
	}
	if req.Description != "" {
		body["message"] = truncateRunes(req.Description, 50)
	}

	headers, err := d.doJSON(ctx, http.MethodPut, "/api/v2/paymentrequests/"+instructionUUID, "application/json", body, nil)
	if err != nil {
		// On an ambiguous failure (such as 504 followed by retry getting 422 RP09),
		// check Swish's v1 GET endpoint. If the payment request already exists at
		// Swish with matching payee, amount, currency, and reference, adopt it so
		// it is not orphaned.
		if isSwishAmbiguous(err) {
			var existing swishCallbackPayload
			if _, getErr := d.doJSON(ctx, http.MethodGet, "/api/v1/paymentrequests/"+url.PathEscape(instructionUUID), "", nil, &existing); getErr == nil {
				if existing.PayeeAlias == d.payeeAlias &&
					parseSwishAmount(existing.Amount, existing.Currency) == req.Amount.Amount &&
					(existing.Currency == "" || strings.EqualFold(existing.Currency, "SEK")) &&
					(ref == "" || existing.PayeePaymentReference == ref) {
					// An m-commerce request (no payerAlias) adopted via GET has
					// no PaymentRequestToken, so the frontend cannot open the
					// Swish app. Cancel it if still CREATED and return an error.
					if payerAlias == "" && strings.EqualFold(existing.Status, "CREATED") {
						_, _ = d.Cancel(ctx, instructionUUID, "")
						return ProviderIntent{}, fmt.Errorf("payments/swish: m-commerce request %s lost PaymentRequestToken and was canceled for retry: %w", instructionUUID, err)
					}
					st := mapSwishPaymentStatus(existing.Status)
					if st == "" {
						st = StatusRequiresAction
					}
					return ProviderIntent{
						ProviderID:        instructionUUID,
						ProviderReference: existing.PaymentReference,
						Status:            st,
						FailureCode:       existing.ErrorCode,
						FailureMessage:    existing.ErrorMessage,
					}, nil
				}
			}
		}
		return ProviderIntent{}, err
	}

	return ProviderIntent{
		ProviderID:   instructionUUID,
		Status:       StatusRequiresAction,
		ClientSecret: headers.Get("PaymentRequestToken"),
	}, nil
}

func (d *SwishDriver) Confirm(context.Context, string, ConfirmRequest) (ProviderIntent, error) {
	return ProviderIntent{}, fmt.Errorf("%w: Swish payments are confirmed by the payer in the Swish app", ErrUnsupported)
}

func (d *SwishDriver) FetchIntent(ctx context.Context, providerIntentID string) (ProviderIntent, error) {
	var resp swishCallbackPayload
	if _, err := d.doJSON(ctx, http.MethodGet, "/api/v1/paymentrequests/"+url.PathEscape(providerIntentID), "", nil, &resp); err != nil {
		return ProviderIntent{}, err
	}
	return ProviderIntent{
		ProviderID:        providerIntentID,
		ProviderReference: resp.PaymentReference,
		Status:            mapSwishPaymentStatus(resp.Status),
		FailureCode:       resp.ErrorCode,
		FailureMessage:    resp.ErrorMessage,
	}, nil
}

func (d *SwishDriver) Capture(context.Context, string, *money.Money, string) (ProviderIntent, error) {
	return ProviderIntent{}, fmt.Errorf("%w: Swish captures immediately on payer approval", ErrUnsupported)
}

func (d *SwishDriver) Cancel(ctx context.Context, providerIntentID string, _ string) (ProviderIntent, error) {
	patch := []map[string]string{
		{"op": "replace", "path": "/status", "value": "cancelled"},
	}
	endpoint := "/api/v1/paymentrequests/" + url.PathEscape(providerIntentID)
	if _, err := d.doJSON(ctx, http.MethodPatch, endpoint, "application/json-patch+json", patch, nil); err != nil {
		return ProviderIntent{}, err
	}
	return ProviderIntent{
		ProviderID: providerIntentID,
		Status:     StatusCanceled,
	}, nil
}

func (d *SwishDriver) lookupOrigPaymentRef(ctx context.Context, providerIntentID, cachedRef string) (string, error) {
	if cachedRef != "" {
		return cachedRef, nil
	}
	var orig struct {
		PaymentReference string `json:"paymentReference"`
		Status           string `json:"status"`
	}
	if _, err := d.doJSON(ctx, http.MethodGet, "/api/v1/paymentrequests/"+url.PathEscape(providerIntentID), "", nil, &orig); err != nil {
		return "", err
	}
	if orig.PaymentReference == "" {
		return "", fmt.Errorf("%w: Swish payment %q has no paymentReference yet", ErrInvalidState, providerIntentID)
	}
	return orig.PaymentReference, nil
}

func (d *SwishDriver) fetchSwishRefund(ctx context.Context, refundUUID, origRef string, expectedAmount int64) (*ProviderRefund, bool, error) {
	var existing swishCallbackPayload
	_, getErr := d.doJSON(ctx, http.MethodGet, "/api/v1/refunds/"+url.PathEscape(refundUUID), "", nil, &existing)
	if getErr == nil {
		if existing.OriginalPaymentReference == origRef &&
			parseSwishAmount(existing.Amount, existing.Currency) == expectedAmount &&
			(existing.Currency == "" || strings.EqualFold(existing.Currency, "SEK")) {
			return &ProviderRefund{
				ProviderRefundID: refundUUID,
				Status:           mapSwishRefundStatus(existing.Status),
				Amount:           expectedAmount,
				FailureMessage:   existing.ErrorMessage,
			}, false, nil
		}
		return nil, false, fmt.Errorf("payments/swish: refund %s exists with mismatched payment reference or amount", refundUUID)
	}
	if isSwishNotFound(getErr) {
		return nil, true, nil
	}
	return nil, false, getErr
}

// ReconcilePendingRefund checks every recorded Swish instructionUUID on a
// pending refund row. If any UUID exists at Swish (200 OK matching payment and
// amount), it is returned for adoption. Only when every recorded UUID returns
// 404 AND the last attempt is older than refundSettleWindow AND all retry
// generations have been tried does it report confirmedAbsent=true.
func (d *SwishDriver) ReconcilePendingRefund(ctx context.Context, intent *Intent, refund *Refund, now time.Time) (*ProviderRefund, bool, error) {
	if len(refund.providerAttempts) == 0 {
		return nil, false, nil
	}
	origRef, err := d.lookupOrigPaymentRef(ctx, intent.ProviderID, intent.ProviderReference)
	if err != nil {
		return nil, false, err
	}
	var lastAt int64
	for _, att := range refund.providerAttempts {
		if att.At > lastAt {
			lastAt = att.At
		}
		found, notFound, fetchErr := d.fetchSwishRefund(ctx, att.ID, origRef, refund.Amount.Amount)
		if fetchErr != nil {
			return nil, false, fetchErr
		}
		if found != nil {
			return found, false, nil
		}
		if !notFound {
			return nil, false, nil
		}
	}
	settled := now.UTC().Sub(time.Unix(0, lastAt)) >= d.refundSettleWindow
	if settled && len(refund.providerAttempts) >= maxSwishRefundAttempts {
		return nil, true, nil
	}
	return nil, false, nil
}

// RefundTracked implements trackedRefundDriver for Swish:
//  1. Never sends a second generation and never releases in the same call that
//     encountered an ambiguous error or RP09.
//  2. Records every instructionUUID on tjo_payment_refunds.provider_attempts
//     before sending PUT /api/v2/refunds/{uuid}.
//  3. On a later retry, checks GET /api/v1/refunds/{uuid} for every recorded
//     UUID first. Only when all return 404 and the last PUT is older than
//     refundSettleWindow may it advance to the next generation (or confirm
//     absence once maxSwishRefundAttempts have been exhausted).
func (d *SwishDriver) RefundTracked(
	ctx context.Context,
	intent *Intent,
	refund *Refund,
	providerIdemKey string,
	clock func() time.Time,
	recordAttempt func(uuid string, at time.Time) error,
) (ProviderRefund, error) {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	if strings.ToUpper(refund.Amount.Currency) != "SEK" {
		return ProviderRefund{}, fmt.Errorf("%w: Swish supports SEK only, got %q", ErrInvalidAmount, refund.Amount.Currency)
	}
	origRef, err := d.lookupOrigPaymentRef(ctx, intent.ProviderID, intent.ProviderReference)
	if err != nil {
		return ProviderRefund{}, err
	}

	// If previous attempts exist, verify every recorded UUID first and enforce
	// the settle window before ever issuing a new generation UUID.
	if len(refund.providerAttempts) > 0 {
		var lastAt int64
		for _, att := range refund.providerAttempts {
			if att.At > lastAt {
				lastAt = att.At
			}
			found, _, fetchErr := d.fetchSwishRefund(ctx, att.ID, origRef, refund.Amount.Amount)
			if fetchErr != nil {
				return ProviderRefund{}, fetchErr
			}
			if found != nil {
				return *found, nil
			}
		}
		age := clock().UTC().Sub(time.Unix(0, lastAt))
		if age < d.refundSettleWindow {
			return ProviderRefund{}, &SwishError{
				HTTPStatus: http.StatusGatewayTimeout,
				ErrorCode:  "RP09",
				Message:    fmt.Sprintf("previous refund instructionUUID still within %s settle window; wait before retrying", d.refundSettleWindow),
			}
		}
		if len(refund.providerAttempts) >= maxSwishRefundAttempts {
			return ProviderRefund{}, &SwishError{
				HTTPStatus:          http.StatusUnprocessableEntity,
				ErrorCode:           "RP09",
				Message:             "Swish confirmed no refund exists for any attempted instructionUUID after settle window",
				confirmedNotCreated: true,
			}
		}
	}

	gen := len(refund.providerAttempts)
	seed := fmt.Sprintf("ref:%s:%s:g%d", intent.ProviderID, providerIdemKey, gen)
	refundUUID := swishUUID(seed)
	if recordAttempt != nil {
		if err := recordAttempt(refundUUID, clock().UTC()); err != nil {
			return ProviderRefund{}, err
		}
	}

	body := map[string]any{
		"originalPaymentReference": origRef,
		"payerPaymentReference":    intent.ProviderID,
		"callbackUrl":              d.callbackURL,
		"payerAlias":               d.payeeAlias,
		"amount":                   swishDecimalAmount(refund.Amount),
		"currency":                 "SEK",
	}
	if refund.Reason != "" {
		body["message"] = truncateRunes(refund.Reason, 50)
	}

	if _, err := d.doJSON(ctx, http.MethodPut, "/api/v2/refunds/"+refundUUID, "application/json", body, nil); err != nil {
		if !isSwishAmbiguous(err) {
			return ProviderRefund{}, err
		}
		// One read check in case the refund is already visible after a lost
		// response / RP09; if 404 or error, NEVER send a second generation or
		// release in this same call.
		if found, _, fetchErr := d.fetchSwishRefund(ctx, refundUUID, origRef, refund.Amount.Amount); fetchErr == nil && found != nil {
			return *found, nil
		}
		return ProviderRefund{}, err
	}

	return ProviderRefund{
		ProviderRefundID: refundUUID,
		Status:           RefundStatusPending,
		Amount:           refund.Amount.Amount,
	}, nil
}

func (d *SwishDriver) Refund(ctx context.Context, providerIntentID string, amount money.Money, reason, idempotencyKey string) (ProviderRefund, error) {
	refIdem := idempotencyKey
	if refIdem == "" {
		refIdem = newID("swishref")
	}
	return d.RefundTracked(ctx,
		&Intent{ProviderID: providerIntentID},
		&Refund{Amount: amount, Reason: reason},
		refIdem,
		nil,
		nil,
	)
}

func (d *SwishDriver) SaveMethod(context.Context, SaveMethodRequest) (ProviderMethod, error) {
	return ProviderMethod{}, fmt.Errorf("%w: Swish does not support generic saved payment methods", ErrUnsupported)
}

func (d *SwishDriver) DeleteMethod(context.Context, string) error {
	return fmt.Errorf("%w: Swish does not support generic saved payment methods", ErrUnsupported)
}

func (d *SwishDriver) WebhookVerifier() webhook.Verifier {
	if d.customVerifier != nil {
		return d.customVerifier
	}
	if d.callbackToken == "" {
		return nil
	}
	expected := []byte(d.callbackToken)
	return webhook.VerifierFunc(func(r *http.Request, body []byte, _ time.Time) (webhook.VerifiedEvent, error) {
		cand := r.Header.Get(SwishCallbackTokenHeader)
		if cand == "" {
			cand = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(cand), expected) != 1 {
			return webhook.VerifiedEvent{}, webhook.ErrInvalidSignature
		}
		var cb swishCallbackPayload
		if err := json.Unmarshal(body, &cb); err != nil || strings.TrimSpace(cb.ID) == "" || strings.TrimSpace(cb.Status) == "" {
			return webhook.VerifiedEvent{}, webhook.ErrMissingEventID
		}
		kind := "swish.payment." + strings.ToLower(cb.Status)
		if cb.OriginalPaymentReference != "" {
			kind = "swish.refund." + strings.ToLower(cb.Status)
		}
		return webhook.VerifiedEvent{
			ID:        cb.ID + ":" + strings.ToUpper(cb.Status),
			EventType: kind,
		}, nil
	})
}

type swishCallbackPayload struct {
	ID                       string          `json:"id"`
	PayeeAlias               string          `json:"payeeAlias"`
	PayerAlias               string          `json:"payerAlias"`
	PayeePaymentReference    string          `json:"payeePaymentReference"`
	PayerPaymentReference    string          `json:"payerPaymentReference"`
	PaymentReference         string          `json:"paymentReference"`
	OriginalPaymentReference string          `json:"originalPaymentReference"`
	Status                   string          `json:"status"`
	Amount                   json.RawMessage `json:"amount"`
	Currency                 string          `json:"currency"`
	ErrorCode                string          `json:"errorCode"`
	ErrorMessage             string          `json:"errorMessage"`
}

func parseSwishAmount(raw json.RawMessage, currency string) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	s = strings.Trim(s, `"`)
	if currency == "" {
		currency = "SEK"
	}
	m, err := money.Parse(s, currency)
	if err != nil {
		return 0
	}
	return m.Amount
}

func (d *SwishDriver) ParseWebhook(ctx context.Context, ev *webhook.InboundEvent) (WebhookUpdate, error) {
	if ev == nil {
		return WebhookUpdate{}, errors.New("payments/swish: nil webhook event")
	}
	var cb swishCallbackPayload
	if err := json.Unmarshal(ev.Payload, &cb); err != nil {
		return WebhookUpdate{}, fmt.Errorf("payments/swish: decode callback: %w", err)
	}
	if cb.ID == "" {
		return WebhookUpdate{}, ErrWebhookIgnored
	}

	// Refund callback.
	if cb.OriginalPaymentReference != "" {
		claimedStatus := mapSwishRefundStatus(cb.Status)
		if d.verifyCallbacksViaAPI {
			var auth swishCallbackPayload
			if _, err := d.doJSON(ctx, http.MethodGet, "/api/v1/refunds/"+url.PathEscape(cb.ID), "", nil, &auth); err != nil {
				return WebhookUpdate{}, fmt.Errorf("payments/swish: verify refund callback via API: %w", err)
			}
			authStatus := mapSwishRefundStatus(auth.Status)
			if claimedStatus != RefundStatusPending && authStatus == RefundStatusPending {
				return WebhookUpdate{}, fmt.Errorf("payments/swish: refund callback status %q not yet confirmed by API (%q)", cb.Status, auth.Status)
			}
			cb = auth
		}
		if cb.PayerPaymentReference == "" && cb.OriginalPaymentReference == "" {
			return WebhookUpdate{}, ErrWebhookIgnored
		}
		return WebhookUpdate{
			ProviderIntentID:  cb.PayerPaymentReference,
			ProviderReference: cb.OriginalPaymentReference,
			Refunds: []WebhookRefund{{
				ProviderRefundID: cb.ID,
				Status:           mapSwishRefundStatus(cb.Status),
				Amount:           parseSwishAmount(cb.Amount, cb.Currency),
				FailureMessage:   cb.ErrorMessage,
			}},
		}, nil
	}

	// Payment callback: because Swish callbacks are not HMAC-signed, confirm
	// authoritative status directly against Swish's GET endpoint over mTLS.
	if d.verifyCallbacksViaAPI {
		claimedStatus := mapSwishPaymentStatus(cb.Status)
		pi, err := d.FetchIntent(ctx, cb.ID)
		if err != nil {
			return WebhookUpdate{}, fmt.Errorf("payments/swish: verify payment callback via API: %w", err)
		}
		if claimedStatus.IsTerminal() && !pi.Status.IsTerminal() {
			return WebhookUpdate{}, fmt.Errorf("payments/swish: payment callback status %q not yet confirmed by API (%q)", cb.Status, pi.Status)
		}
		return WebhookUpdate{
			ProviderIntentID:  cb.ID,
			ProviderReference: pi.ProviderReference,
			Status:            pi.Status,
			FailureCode:       pi.FailureCode,
			FailureMessage:    pi.FailureMessage,
		}, nil
	}

	st := mapSwishPaymentStatus(cb.Status)
	if st == "" {
		return WebhookUpdate{}, ErrWebhookIgnored
	}
	return WebhookUpdate{
		ProviderIntentID:  cb.ID,
		ProviderReference: cb.PaymentReference,
		Status:            st,
		FailureCode:       cb.ErrorCode,
		FailureMessage:    cb.ErrorMessage,
	}, nil
}

func mapSwishPaymentStatus(s string) Status {
	switch strings.ToUpper(s) {
	case "PAID":
		return StatusSucceeded
	case "DECLINED", "ERROR":
		return StatusFailed
	case "CANCELLED":
		return StatusCanceled
	case "CREATED":
		return StatusRequiresAction
	default:
		return ""
	}
}

func mapSwishRefundStatus(s string) RefundStatus {
	switch strings.ToUpper(s) {
	case "PAID":
		return RefundStatusSucceeded
	case "ERROR", "DECLINED":
		return RefundStatusFailed
	case "CANCELLED":
		return RefundStatusCanceled
	default:
		return RefundStatusPending
	}
}

func (d *SwishDriver) doJSON(ctx context.Context, method, path, contentType string, body any, out any) (http.Header, error) {
	var rawBody []byte
	var err error
	if body != nil {
		rawBody, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	var reader io.Reader
	if len(rawBody) > 0 {
		reader = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("payments/swish: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSwishResponse))
	if err != nil {
		return nil, fmt.Errorf("payments/swish: read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var arr []struct {
			ErrorCode    string `json:"errorCode"`
			ErrorMessage string `json:"errorMessage"`
		}
		if err := json.Unmarshal(raw, &arr); err == nil && len(arr) > 0 {
			return nil, &SwishError{
				HTTPStatus: resp.StatusCode,
				ErrorCode:  arr[0].ErrorCode,
				Message:    arr[0].ErrorMessage,
			}
		}
		var single struct {
			ErrorCode    string `json:"errorCode"`
			ErrorMessage string `json:"errorMessage"`
		}
		_ = json.Unmarshal(raw, &single)
		msg := single.ErrorMessage
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, &SwishError{
			HTTPStatus: resp.StatusCode,
			ErrorCode:  single.ErrorCode,
			Message:    msg,
		}
	}

	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("payments/swish: decode response: %w", err)
		}
	}
	return resp.Header, nil
}

// swishUUID derives a deterministic 32-char uppercase hex UUIDv4 from seed so
// Swish v2 PUT endpoints are naturally idempotent across retries.
func swishUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

func swishDecimalAmount(m money.Money) string {
	amt, _, _ := strings.Cut(m.String(), " ")
	return amt
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

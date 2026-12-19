package payments

import (
	"bytes"
	"context"
	"crypto/subtle"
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
	// KlarnaProductionEUURL is Klarna's default European production API base URL.
	KlarnaProductionEUURL = "https://api.klarna.com"
	// KlarnaPlaygroundEUURL is Klarna's European sandbox/playground API base URL.
	KlarnaPlaygroundEUURL = "https://api.playground.klarna.com"

	// KlarnaNotificationTokenHeader is checked by KlarnaDriver's token verifier
	// when WithKlarnaNotificationToken is configured (in addition to ?token=).
	KlarnaNotificationTokenHeader = "X-Klarna-Notification-Token"

	maxKlarnaResponse = 2 << 20 // 2 MiB
)

// KlarnaError represents an error returned by the Klarna HTTP API.
type KlarnaError struct {
	HTTPStatus    int
	ErrorCode     string
	ErrorMessages []string
	CorrelationID string
}

func (e *KlarnaError) Error() string {
	msg := strings.Join(e.ErrorMessages, "; ")
	if msg == "" {
		msg = http.StatusText(e.HTTPStatus)
	}
	if e.ErrorCode != "" {
		return fmt.Sprintf("payments/klarna: HTTP %d (%s): %s", e.HTTPStatus, e.ErrorCode, msg)
	}
	return fmt.Sprintf("payments/klarna: HTTP %d: %s", e.HTTPStatus, msg)
}

// Permanent reports whether Klarna definitely rejected the request (HTTP 4xx
// except 408 Request Timeout, 409 Conflict, and 429 Too Many Requests).
func (e *KlarnaError) Permanent() bool {
	return e.HTTPStatus >= 400 && e.HTTPStatus < 500 &&
		e.HTTPStatus != http.StatusRequestTimeout &&
		e.HTTPStatus != http.StatusConflict &&
		e.HTTPStatus != http.StatusTooManyRequests
}

// KlarnaOption configures NewKlarnaDriver.
type KlarnaOption func(*KlarnaDriver)

// WithKlarnaBaseURL overrides the Klarna API base URL (for playground or tests).
func WithKlarnaBaseURL(baseURL string) KlarnaOption {
	return func(d *KlarnaDriver) {
		if baseURL != "" {
			d.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

// WithKlarnaHTTPClient overrides the HTTP client (defaults to httpclient.New()).
func WithKlarnaHTTPClient(c *http.Client) KlarnaOption {
	return func(d *KlarnaDriver) {
		if c != nil {
			d.client = c
		}
	}
}

// WithKlarnaCountryAndLocale sets the default purchase country (ISO 3166-1
// alpha-2, default "SE") and locale (default "sv-SE") for Klarna sessions.
func WithKlarnaCountryAndLocale(country, locale string) KlarnaOption {
	return func(d *KlarnaDriver) {
		if strings.TrimSpace(country) != "" {
			d.purchaseCountry = strings.ToUpper(strings.TrimSpace(country))
		}
		if strings.TrimSpace(locale) != "" {
			d.locale = strings.TrimSpace(locale)
		}
	}
}

// WithKlarnaNotificationURL sets merchant_urls.notification sent on Klarna
// Payments sessions and order placement requests so Klarna posts pending-order
// fraud review notifications (FRAUD_RISK_ACCEPTED / REJECTED / STOPPED) there.
func WithKlarnaNotificationURL(notificationURL string) KlarnaOption {
	return func(d *KlarnaDriver) {
		if strings.TrimSpace(notificationURL) != "" {
			d.notificationURL = strings.TrimSpace(notificationURL)
		}
	}
}

// WithKlarnaNotificationToken configures a shared token verified in constant
// time via X-Klarna-Notification-Token or the ?token= query parameter on
// merchant_urls.notification. Because Klarna does not HMAC-sign pending-order
// notifications, ParseWebhook also fetches authoritative order state from
// Klarna Order Management before applying any transition.
func WithKlarnaNotificationToken(token string) KlarnaOption {
	return func(d *KlarnaDriver) {
		if strings.TrimSpace(token) != "" {
			d.notificationToken = strings.TrimSpace(token)
		}
	}
}

// WithKlarnaWebhookVerifier configures a custom webhook.Verifier for Klarna
// notifications.
func WithKlarnaWebhookVerifier(v webhook.Verifier) KlarnaOption {
	return func(d *KlarnaDriver) {
		if v != nil {
			d.customVerifier = v
		}
	}
}

// WithKlarnaWebhookSecrets configures one or more HMAC signing secrets for
// deployments that front Klarna notifications with an HMAC-signing proxy.
// Klarna itself does not HMAC-sign notifications; prefer
// WithKlarnaNotificationToken plus merchant_urls.notification. ParseWebhook
// always verifies authoritative order state against Order Management regardless.
func WithKlarnaWebhookSecrets(secrets ...string) KlarnaOption {
	return func(d *KlarnaDriver) {
		for _, s := range secrets {
			if strings.TrimSpace(s) != "" {
				d.webhookSecrets = append(d.webhookSecrets, s)
			}
		}
	}
}

// KlarnaDriver implements Driver against Klarna Payments v1 and Klarna Order
// Management v1 using stdlib net/http and Tjo's retrying httpclient.
//
// Two-step checkout flow:
//  1. CreateIntent opens a Klarna Payments session (POST /payments/v1/sessions)
//     and returns session_id as ProviderID and client_token as ClientSecret
//     with StatusRequiresAction.
//  2. Confirm places the Klarna order using the frontend authorization_token
//     (POST /payments/v1/authorizations/{token}/order), replacing ProviderID
//     with order_id. Automatic-capture intents set auto_capture: true and move
//     directly to StatusSucceeded when accepted; manual-capture intents move to
//     StatusAuthorized.
//  3. Capture, Cancel, Refund, and FetchIntent call Klarna Order Management v1.
type KlarnaDriver struct {
	username          string
	password          string
	baseURL           string
	purchaseCountry   string
	locale            string
	notificationURL   string
	notificationToken string
	customVerifier    webhook.Verifier
	client            *http.Client
	webhookSecrets    []string
}

// NewKlarnaDriver creates a KlarnaDriver authenticated with HTTP Basic Auth.
func NewKlarnaDriver(username, password string, opts ...KlarnaOption) (*KlarnaDriver, error) {
	if strings.TrimSpace(username) == "" || strings.TrimSpace(password) == "" {
		return nil, errors.New("payments/klarna: username and password are required")
	}
	d := &KlarnaDriver{
		username:        username,
		password:        password,
		baseURL:         KlarnaProductionEUURL,
		purchaseCountry: "SE",
		locale:          "sv-SE",
		client:          httpclient.New(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d, nil
}

// Name returns "klarna".
func (d *KlarnaDriver) Name() string { return "klarna" }

type klarnaOrderLine struct {
	Type                string `json:"type,omitempty"`
	Name                string `json:"name"`
	Quantity            int64  `json:"quantity"`
	UnitPrice           int64  `json:"unit_price"`
	TaxRate             int64  `json:"tax_rate,omitempty"`
	TotalAmount         int64  `json:"total_amount"`
	TotalDiscountAmount int64  `json:"total_discount_amount,omitempty"`
	TotalTaxAmount      int64  `json:"total_tax_amount,omitempty"`
}

type klarnaMerchantURLs struct {
	Notification string `json:"notification,omitempty"`
}

type klarnaSessionRequest struct {
	PurchaseCountry   string              `json:"purchase_country"`
	PurchaseCurrency  string              `json:"purchase_currency"`
	Locale            string              `json:"locale"`
	OrderAmount       int64               `json:"order_amount"`
	OrderTaxAmount    int64               `json:"order_tax_amount,omitempty"`
	OrderLines        []klarnaOrderLine   `json:"order_lines"`
	MerchantReference string              `json:"merchant_reference1,omitempty"`
	MerchantURLs      *klarnaMerchantURLs `json:"merchant_urls,omitempty"`
}

type klarnaOrderRequest struct {
	PurchaseCountry   string              `json:"purchase_country"`
	PurchaseCurrency  string              `json:"purchase_currency"`
	Locale            string              `json:"locale"`
	OrderAmount       int64               `json:"order_amount"`
	OrderTaxAmount    int64               `json:"order_tax_amount,omitempty"`
	OrderLines        []klarnaOrderLine   `json:"order_lines"`
	MerchantReference string              `json:"merchant_reference1,omitempty"`
	MerchantURLs      *klarnaMerchantURLs `json:"merchant_urls,omitempty"`
	AutoCapture       bool                `json:"auto_capture,omitempty"`
}

type klarnaSessionResponse struct {
	SessionID   string `json:"session_id"`
	ClientToken string `json:"client_token"`
}

type klarnaOrderResponse struct {
	OrderID     string `json:"order_id"`
	FraudStatus string `json:"fraud_status"`
	RedirectURL string `json:"redirect_url"`
}

func (d *KlarnaDriver) merchantURLs(meta map[string]string) *klarnaMerchantURLs {
	notif := d.notificationURL
	if meta != nil {
		if u := strings.TrimSpace(meta["notification_url"]); u != "" {
			notif = u
		}
	}
	if notif == "" {
		return nil
	}
	return &klarnaMerchantURLs{Notification: notif}
}

func (d *KlarnaDriver) buildOrderLines(lines []LineItem, fallbackName string, expectedAmt money.Money) ([]klarnaOrderLine, int64, int64, error) {
	if len(lines) == 0 {
		if expectedAmt.Amount <= 0 {
			return nil, 0, 0, fmt.Errorf("%w: Klarna order amount must be positive", ErrInvalidAmount)
		}
		if fallbackName == "" {
			fallbackName = "Order"
		}
		return []klarnaOrderLine{{
			Name:        fallbackName,
			Quantity:    1,
			UnitPrice:   expectedAmt.Amount,
			TotalAmount: expectedAmt.Amount,
		}}, expectedAmt.Amount, 0, nil
	}
	out := make([]klarnaOrderLine, 0, len(lines))
	var sumTotal, totalTax int64
	expectedCur := strings.ToUpper(strings.TrimSpace(expectedAmt.Currency))
	for _, l := range lines {
		if expectedCur != "" {
			for _, cur := range []string{l.Total.Currency, l.UnitPrice.Currency, l.DiscountAmount.Currency, l.TaxAmount.Currency} {
				if c := strings.ToUpper(strings.TrimSpace(cur)); c != "" && c != expectedCur {
					return nil, 0, 0, fmt.Errorf("%w: line %q currency %q does not match order currency %q", ErrInvalidAmount, l.Name, c, expectedCur)
				}
			}
		}
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		disc := l.DiscountAmount.Amount
		if disc < 0 {
			return nil, 0, 0, fmt.Errorf("%w: line %q discount_amount cannot be negative", ErrInvalidAmount, l.Name)
		}
		unit := l.UnitPrice.Amount
		tot := l.Total.Amount
		switch {
		case unit != 0 && tot != 0:
			if qty*unit-disc != tot {
				return nil, 0, 0, fmt.Errorf("%w: line %q totals do not match (%d*%d - %d != %d)", ErrInvalidAmount, l.Name, qty, unit, disc, tot)
			}
		case unit != 0:
			tot = qty*unit - disc
		case tot != 0:
			gross := tot + disc
			if gross%qty == 0 {
				unit = gross / qty
			} else {
				// Klarna requires quantity * unit_price - total_discount_amount == total_amount.
				// When total + discount is not evenly divisible by quantity (for example 3 for 100),
				// express it as a single bundle line rather than truncating unit_price.
				qty = 1
				unit = gross
			}
		}
		lineType := ""
		if tot < 0 {
			lineType = "discount"
			if disc != 0 || qty*unit != tot {
				qty = 1
				unit = tot
				disc = 0
			}
		}
		lineTax := l.TaxAmount.Amount
		if lineTax == 0 && l.TaxRateBP > 0 && tot != 0 {
			// Fallback when caller supplied VAT-inclusive total without explicit TaxAmount.
			den := 10000 + l.TaxRateBP
			if tot > 0 {
				lineTax = (tot*l.TaxRateBP + den/2) / den
			} else {
				lineTax = (tot*l.TaxRateBP - den/2) / den
			}
		}
		sumTotal += tot
		totalTax += lineTax
		out = append(out, klarnaOrderLine{
			Type:                lineType,
			Name:                l.Name,
			Quantity:            qty,
			UnitPrice:           unit,
			TaxRate:             l.TaxRateBP,
			TotalAmount:         tot,
			TotalDiscountAmount: disc,
			TotalTaxAmount:      lineTax,
		})
	}
	if expectedAmt.Amount > 0 && sumTotal != expectedAmt.Amount {
		return nil, 0, 0, fmt.Errorf("%w: Klarna order lines sum to %d, want %d", ErrInvalidAmount, sumTotal, expectedAmt.Amount)
	}
	if sumTotal <= 0 {
		return nil, 0, 0, fmt.Errorf("%w: Klarna order amount must be positive", ErrInvalidAmount)
	}
	return out, sumTotal, totalTax, nil
}

func (d *KlarnaDriver) CreateIntent(ctx context.Context, req CreateIntentRequest, _ string) (ProviderIntent, error) {
	if req.OffSession {
		return ProviderIntent{}, fmt.Errorf("%w: Klarna does not support off-session payments", ErrUnsupported)
	}
	country := d.purchaseCountry
	if c := strings.TrimSpace(req.Metadata["purchase_country"]); c != "" {
		country = strings.ToUpper(c)
	}
	locale := d.locale
	if l := strings.TrimSpace(req.Metadata["locale"]); l != "" {
		locale = l
	}
	orderLines, orderAmt, orderTax, err := d.buildOrderLines(req.Lines, req.Description, req.Amount)
	if err != nil {
		return ProviderIntent{}, err
	}

	payload := klarnaSessionRequest{
		PurchaseCountry:   country,
		PurchaseCurrency:  strings.ToUpper(req.Amount.Currency),
		Locale:            locale,
		OrderAmount:       orderAmt,
		OrderTaxAmount:    orderTax,
		MerchantReference: req.Reference,
		MerchantURLs:      d.merchantURLs(req.Metadata),
		OrderLines:        orderLines,
	}

	var resp klarnaSessionResponse
	if err := d.doJSON(ctx, http.MethodPost, "/payments/v1/sessions", payload, req.IdempotencyKey, &resp); err != nil {
		return ProviderIntent{}, err
	}
	return ProviderIntent{
		ProviderID:   resp.SessionID,
		Status:       StatusRequiresAction,
		ClientSecret: resp.ClientToken,
	}, nil
}

// Confirm places a Klarna order using req.AuthorizationToken returned by
// Klarna's frontend Payments widget and returns the resulting Klarna order_id.
func (d *KlarnaDriver) Confirm(ctx context.Context, _ string, req ConfirmRequest) (ProviderIntent, error) {
	if req.OffSession {
		return ProviderIntent{}, fmt.Errorf("%w: Klarna does not support off-session payments", ErrUnsupported)
	}
	authToken := strings.TrimSpace(req.AuthorizationToken)
	if authToken == "" {
		authToken = strings.TrimSpace(req.MethodID)
	}
	if authToken == "" {
		return ProviderIntent{}, errors.New("payments/klarna: Confirm requires AuthorizationToken")
	}

	country := d.purchaseCountry
	if c := strings.TrimSpace(req.Metadata["purchase_country"]); c != "" {
		country = strings.ToUpper(c)
	}
	locale := d.locale
	if l := strings.TrimSpace(req.Metadata["locale"]); l != "" {
		locale = l
	}
	currency := strings.ToUpper(strings.TrimSpace(req.Amount.Currency))
	if currency == "" {
		currency = strings.ToUpper(strings.TrimSpace(req.Metadata["currency"]))
	}
	if currency == "" && len(req.Lines) > 0 {
		currency = strings.ToUpper(req.Lines[0].Total.Currency)
		if currency == "" {
			currency = strings.ToUpper(req.Lines[0].UnitPrice.Currency)
		}
	}
	if currency == "" {
		return ProviderIntent{}, fmt.Errorf("%w: Klarna Confirm requires currency", ErrInvalidAmount)
	}

	expectedAmt := req.Amount
	if expectedAmt.Currency == "" {
		expectedAmt.Currency = currency
	}
	orderLines, orderAmt, orderTax, err := d.buildOrderLines(req.Lines, req.Description, expectedAmt)
	if err != nil {
		return ProviderIntent{}, err
	}
	autoCapture := req.CaptureMode == "" || req.CaptureMode == CaptureAutomatic
	payload := klarnaOrderRequest{
		PurchaseCountry:   country,
		PurchaseCurrency:  currency,
		Locale:            locale,
		OrderAmount:       orderAmt,
		OrderTaxAmount:    orderTax,
		OrderLines:        orderLines,
		MerchantReference: req.Reference,
		MerchantURLs:      d.merchantURLs(req.Metadata),
		AutoCapture:       autoCapture,
	}

	endpoint := "/payments/v1/authorizations/" + url.PathEscape(authToken) + "/order"
	var orderResp klarnaOrderResponse
	if err := d.doJSON(ctx, http.MethodPost, endpoint, payload, req.IdempotencyKey, &orderResp); err != nil {
		return ProviderIntent{}, err
	}

	var status Status
	var captured int64
	switch strings.ToUpper(orderResp.FraudStatus) {
	case "PENDING":
		status = StatusPending
	case "REJECTED", "STOPPED":
		status = StatusFailed
	default:
		if autoCapture {
			status = StatusSucceeded
			captured = orderAmt
		} else {
			status = StatusAuthorized
		}
	}
	return ProviderIntent{
		ProviderID:        orderResp.OrderID,
		ProviderReference: orderResp.OrderID,
		Status:            status,
		CapturedAmount:    captured,
		RedirectURL:       orderResp.RedirectURL,
	}, nil
}

func (d *KlarnaDriver) fetchSessionStatus(ctx context.Context, sessionID string) (string, error) {
	endpoint := "/payments/v1/sessions/" + url.PathEscape(sessionID)
	var sess struct {
		Status string `json:"status"`
	}
	if err := d.doJSON(ctx, http.MethodGet, endpoint, nil, "", &sess); err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(sess.Status)), nil
}

// FetchIntentState implements intentAwareFetcher. Before Confirm has recorded
// a Klarna order_id in ProviderReference, it queries Klarna Payments
// GET /payments/v1/sessions/{session_id} instead of 404ing on Order Management.
// An "incomplete" session proves no order was placed and clears confirmAttempted
// so the session can be canceled locally; any other status ("complete", none,
// or one Klarna does not document) returns ErrInvalidState instructing the
// caller to retry Confirm to record order_id.
func (d *KlarnaDriver) FetchIntentState(ctx context.Context, intent *Intent) (ProviderIntent, error) {
	if intent != nil && intent.Status == StatusRequiresAction && intent.ProviderReference == "" {
		st, err := d.fetchSessionStatus(ctx, intent.ProviderID)
		if err != nil {
			return ProviderIntent{}, err
		}
		switch st {
		case "incomplete":
			return ProviderIntent{
				ProviderID:            intent.ProviderID,
				Status:                StatusRequiresAction,
				clearConfirmAttempted: true,
			}, nil
		case "complete":
			return ProviderIntent{}, fmt.Errorf("%w: Klarna session %s is complete (order already placed); retry Confirm with the same AuthorizationToken to record order_id", ErrInvalidState, intent.ProviderID)
		default:
			// Only "incomplete" proves no order was placed. Any other status
			// (none, or one Klarna does not document) may hide one: fail
			// closed, as CancelIntent does.
			return ProviderIntent{}, fmt.Errorf("%w: Klarna session %s has status %q, which does not say whether an order was placed; retry Confirm with the same AuthorizationToken to record order_id", ErrInvalidState, intent.ProviderID, st)
		}
	}
	return d.FetchIntent(ctx, intent.ProviderID)
}

func (d *KlarnaDriver) FetchIntent(ctx context.Context, providerIntentID string) (ProviderIntent, error) {
	endpoint := "/ordermanagement/v1/orders/" + url.PathEscape(providerIntentID)
	var ord struct {
		OrderID        string `json:"order_id"`
		Status         string `json:"status"`
		FraudStatus    string `json:"fraud_status"`
		CapturedAmount int64  `json:"captured_amount"`
		RefundedAmount int64  `json:"refunded_amount"`
		Refunds        []struct {
			RefundID       string `json:"refund_id"`
			RefundedAmount int64  `json:"refunded_amount"`
		} `json:"refunds"`
	}
	if err := d.doJSON(ctx, http.MethodGet, endpoint, nil, "", &ord); err != nil {
		return ProviderIntent{}, err
	}
	status := mapKlarnaOrderStatus(ord.Status, ord.FraudStatus)
	out := ProviderIntent{
		ProviderID:     ord.OrderID,
		Status:         status,
		CapturedAmount: ord.CapturedAmount,
	}
	if len(ord.Refunds) > 0 {
		for _, r := range ord.Refunds {
			out.Refunds = append(out.Refunds, WebhookRefund{
				ProviderRefundID: r.RefundID,
				Status:           RefundStatusSucceeded,
				Amount:           r.RefundedAmount,
			})
		}
	} else if ord.RefundedAmount > 0 {
		ref := ord.RefundedAmount
		out.RefundedAmount = &ref
	}
	return out, nil
}

func mapKlarnaOrderStatus(status, fraudStatus string) Status {
	switch strings.ToUpper(fraudStatus) {
	case "PENDING":
		return StatusPending
	case "REJECTED", "STOPPED":
		return StatusFailed
	}
	switch strings.ToUpper(status) {
	case "CAPTURED", "PART_CAPTURED":
		return StatusSucceeded
	case "AUTHORIZED":
		return StatusAuthorized
	case "CANCELLED", "EXPIRED":
		return StatusCanceled
	default:
		return StatusPending
	}
}

func (d *KlarnaDriver) Capture(ctx context.Context, providerIntentID string, amount *money.Money, idempotencyKey string) (ProviderIntent, error) {
	if amount == nil || amount.Amount <= 0 {
		return ProviderIntent{}, fmt.Errorf("%w: Klarna capture requires a positive amount", ErrInvalidAmount)
	}
	endpoint := "/ordermanagement/v1/orders/" + url.PathEscape(providerIntentID) + "/captures"
	body := map[string]any{
		"captured_amount": amount.Amount,
	}
	if err := d.doJSON(ctx, http.MethodPost, endpoint, body, idempotencyKey, nil); err != nil {
		return ProviderIntent{}, err
	}
	return ProviderIntent{
		ProviderID:     providerIntentID,
		Status:         StatusSucceeded,
		CapturedAmount: amount.Amount,
	}, nil
}

func (d *KlarnaDriver) Cancel(ctx context.Context, providerIntentID string, idempotencyKey string) (ProviderIntent, error) {
	endpoint := "/ordermanagement/v1/orders/" + url.PathEscape(providerIntentID) + "/cancel"
	if err := d.doJSON(ctx, http.MethodPost, endpoint, nil, idempotencyKey, nil); err != nil {
		return ProviderIntent{}, err
	}
	return ProviderIntent{
		ProviderID: providerIntentID,
		Status:     StatusCanceled,
	}, nil
}

// CancelIntent implements intentAwareCanceler. An unconfirmed Klarna Payments
// session (StatusRequiresAction with no confirmed order in ProviderReference)
// has no Order Management order yet, so it is canceled locally without posting
// session_id to Order Management (which 404s). Once a Confirm attempt has been
// started whose outcome is unknown (e.g. lost 504 response), CancelIntent
// queries GET /payments/v1/sessions/{session_id}: if Klarna reports "incomplete"
// (no order placed), local cancel proceeds cleanly; if "complete" or unreadable,
// local cancel is refused so a captured Klarna order cannot be orphaned.
func (d *KlarnaDriver) CancelIntent(ctx context.Context, intent *Intent, idempotencyKey string) (ProviderIntent, error) {
	if intent != nil && intent.Status == StatusRequiresAction && intent.ProviderReference == "" {
		if intent.confirmAttempted {
			st, err := d.fetchSessionStatus(ctx, intent.ProviderID)
			if err != nil || st != "incomplete" {
				return ProviderIntent{}, fmt.Errorf("%w: Klarna Confirm outcome is unknown or session is complete; retry Confirm with the same AuthorizationToken to recover the order_id before canceling or refunding", ErrInvalidState)
			}
		}
		return ProviderIntent{
			ProviderID: intent.ProviderID,
			Status:     StatusCanceled,
		}, nil
	}
	return d.Cancel(ctx, intent.ProviderID, idempotencyKey)
}

func (d *KlarnaDriver) Refund(ctx context.Context, providerIntentID string, amount money.Money, reason, idempotencyKey string) (ProviderRefund, error) {
	endpoint := "/ordermanagement/v1/orders/" + url.PathEscape(providerIntentID) + "/refunds"
	body := map[string]any{
		"refunded_amount": amount.Amount,
	}
	if reason != "" {
		body["description"] = reason
	}
	var resp struct {
		RefundID string `json:"refund_id"`
	}
	location, err := d.doJSONWithLocation(ctx, http.MethodPost, endpoint, body, idempotencyKey, &resp)
	if err != nil {
		return ProviderRefund{}, err
	}
	refID := resp.RefundID
	if refID == "" && location != "" {
		parts := strings.Split(strings.TrimRight(location, "/"), "/")
		refID = parts[len(parts)-1]
	}
	return ProviderRefund{
		ProviderRefundID: refID,
		Status:           RefundStatusSucceeded,
		Amount:           amount.Amount,
	}, nil
}

func (d *KlarnaDriver) SaveMethod(context.Context, SaveMethodRequest) (ProviderMethod, error) {
	return ProviderMethod{}, fmt.Errorf("%w: Klarna Payments does not support generic saved payment methods", ErrUnsupported)
}

func (d *KlarnaDriver) DeleteMethod(context.Context, string) error {
	return fmt.Errorf("%w: Klarna Payments does not support generic saved payment methods", ErrUnsupported)
}

func (d *KlarnaDriver) WebhookVerifier() webhook.Verifier {
	if d.customVerifier != nil {
		return d.customVerifier
	}
	if d.notificationToken != "" {
		expected := []byte(d.notificationToken)
		return webhook.VerifierFunc(func(r *http.Request, body []byte, _ time.Time) (webhook.VerifiedEvent, error) {
			cand := r.Header.Get(KlarnaNotificationTokenHeader)
			if cand == "" {
				cand = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(cand), expected) != 1 {
				return webhook.VerifiedEvent{}, webhook.ErrInvalidSignature
			}
			var p klarnaWebhookPayload
			if err := json.Unmarshal(body, &p); err != nil || strings.TrimSpace(p.OrderID) == "" || strings.TrimSpace(p.EventType) == "" {
				return webhook.VerifiedEvent{}, webhook.ErrMissingEventID
			}
			return webhook.VerifiedEvent{
				ID:        p.OrderID + ":" + strings.ToUpper(p.EventType),
				EventType: strings.ToUpper(p.EventType),
			}, nil
		})
	}
	if len(d.webhookSecrets) == 0 {
		return nil
	}
	return webhook.HMACVerifier(d.webhookSecrets...)
}

type klarnaWebhookPayload struct {
	EventType string `json:"event_type"`
	OrderID   string `json:"order_id"`
}

// ParseWebhook handles Klarna's documented pending-order fraud notifications
// (FRAUD_RISK_ACCEPTED, FRAUD_RISK_REJECTED, FRAUD_RISK_STOPPED). Because
// Klarna notifications are unsigned, ParseWebhook never trusts the body and
// always fetches authoritative order state from Klarna Order Management before
// returning a WebhookUpdate. Unknown or invented event types are ignored.
func (d *KlarnaDriver) ParseWebhook(ctx context.Context, ev *webhook.InboundEvent) (WebhookUpdate, error) {
	if ev == nil {
		return WebhookUpdate{}, errors.New("payments/klarna: nil webhook event")
	}
	var p klarnaWebhookPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return WebhookUpdate{}, fmt.Errorf("payments/klarna: decode webhook: %w", err)
	}
	orderID := strings.TrimSpace(p.OrderID)
	if orderID == "" {
		return WebhookUpdate{}, ErrWebhookIgnored
	}
	evType := strings.ToUpper(strings.TrimSpace(p.EventType))
	if evType == "" {
		evType = strings.ToUpper(strings.TrimSpace(ev.EventType))
	}

	switch evType {
	case "FRAUD_RISK_ACCEPTED", "FRAUD_RISK_REJECTED", "FRAUD_RISK_STOPPED":
		pi, err := d.FetchIntent(ctx, orderID)
		if err != nil {
			return WebhookUpdate{}, fmt.Errorf("payments/klarna: verify notification via Order Management: %w", err)
		}
		var capPtr *int64
		if pi.CapturedAmount > 0 {
			c := pi.CapturedAmount
			capPtr = &c
		}
		return WebhookUpdate{
			ProviderIntentID:    orderID,
			Status:              pi.Status,
			CapturedAmount:      capPtr,
			TotalRefundedAmount: pi.RefundedAmount,
			Refunds:             pi.Refunds,
		}, nil
	default:
		return WebhookUpdate{}, ErrWebhookIgnored
	}
}

func (d *KlarnaDriver) doJSON(ctx context.Context, method, path string, body any, idempotencyKey string, out any) error {
	_, err := d.doJSONWithLocation(ctx, method, path, body, idempotencyKey, out)
	return err
}

func (d *KlarnaDriver) doJSONWithLocation(ctx context.Context, method, path string, body any, idempotencyKey string, out any) (string, error) {
	var rawBody []byte
	var err error
	if body != nil {
		rawBody, err = json.Marshal(body)
		if err != nil {
			return "", err
		}
	}
	var reader io.Reader
	if len(rawBody) > 0 {
		reader = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.baseURL+path, reader)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(d.username, d.password)
	if len(rawBody) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("Klarna-Idempotency-Key", idempotencyKey)
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("payments/klarna: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxKlarnaResponse))
	if err != nil {
		return "", fmt.Errorf("payments/klarna: read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errBody struct {
			ErrorCode     string   `json:"error_code"`
			ErrorMessages []string `json:"error_messages"`
			CorrelationID string   `json:"correlation_id"`
		}
		_ = json.Unmarshal(raw, &errBody)
		return "", &KlarnaError{
			HTTPStatus:    resp.StatusCode,
			ErrorCode:     errBody.ErrorCode,
			ErrorMessages: errBody.ErrorMessages,
			CorrelationID: errBody.CorrelationID,
		}
	}

	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return "", fmt.Errorf("payments/klarna: decode response: %w", err)
		}
	}
	loc := resp.Header.Get("Refund-Id")
	if loc == "" {
		loc = resp.Header.Get("Location")
	}
	return loc, nil
}

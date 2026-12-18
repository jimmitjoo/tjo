package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/webhook"
)

const (
	defaultStripeBaseURL = "https://api.stripe.com"
	maxStripeResponse    = 2 << 20 // 2 MiB
)

// StripeError represents an error returned by the Stripe HTTP API.
type StripeError struct {
	HTTPStatus int
	Type       string
	Code       string
	Message    string
}

func (e *StripeError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("payments/stripe: HTTP %d (%s/%s): %s", e.HTTPStatus, e.Type, e.Code, e.Message)
	}
	return fmt.Sprintf("payments/stripe: HTTP %d (%s): %s", e.HTTPStatus, e.Type, e.Message)
}

// StripeOption configures NewStripeDriver.
type StripeOption func(*StripeDriver)

// WithStripeBaseURL overrides the Stripe API base URL (used in httptest suites).
func WithStripeBaseURL(baseURL string) StripeOption {
	return func(d *StripeDriver) {
		if baseURL != "" {
			d.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

// WithStripeHTTPClient overrides the HTTP client (defaults to httpclient.New()).
func WithStripeHTTPClient(c *http.Client) StripeOption {
	return func(d *StripeDriver) {
		if c != nil {
			d.client = c
		}
	}
}

// WithStripeWebhookSecrets configures one or more Stripe endpoint signing
// secrets (whsec_...) for zero-downtime secret rotation.
func WithStripeWebhookSecrets(secrets ...string) StripeOption {
	return func(d *StripeDriver) {
		for _, s := range secrets {
			if strings.TrimSpace(s) != "" {
				d.webhookSecrets = append(d.webhookSecrets, s)
			}
		}
	}
}

// StripeDriver implements Driver against the Stripe REST API v1 using only the
// standard library and Tjo's retrying httpclient (zero third-party SDKs).
type StripeDriver struct {
	apiKey         string
	baseURL        string
	client         *http.Client
	webhookSecrets []string
}

// NewStripeDriver creates a StripeDriver using secretKey (sk_test_... or sk_live_...).
func NewStripeDriver(secretKey string, opts ...StripeOption) (*StripeDriver, error) {
	if strings.TrimSpace(secretKey) == "" {
		return nil, errors.New("payments/stripe: secret key is required")
	}
	d := &StripeDriver{
		apiKey:  secretKey,
		baseURL: defaultStripeBaseURL,
		client:  httpclient.New(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d, nil
}

// Name returns "stripe".
func (d *StripeDriver) Name() string { return "stripe" }

type stripePaymentIntent struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	Amount           int64  `json:"amount"`
	AmountReceived   int64  `json:"amount_received"`
	AmountCapturable int64  `json:"amount_capturable"`
	Currency         string `json:"currency"`
	ClientSecret     string `json:"client_secret"`
	LastPaymentError *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"last_payment_error"`
	NextAction *struct {
		RedirectToURL *struct {
			URL string `json:"url"`
		} `json:"redirect_to_url"`
	} `json:"next_action"`
}

type stripeRefund struct {
	ID            string `json:"id"`
	Amount        int64  `json:"amount"`
	Status        string `json:"status"`
	PaymentIntent string `json:"payment_intent"`
	FailureReason string `json:"failure_reason"`
}

type stripePaymentMethod struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Card *struct {
		Brand    string `json:"brand"`
		Last4    string `json:"last4"`
		ExpMonth int    `json:"exp_month"`
		ExpYear  int    `json:"exp_year"`
	} `json:"card"`
}

func (d *StripeDriver) CreateIntent(ctx context.Context, req CreateIntentRequest, providerMethodID string) (ProviderIntent, error) {
	form := url.Values{}
	form.Set("amount", strconv.FormatInt(req.Amount.Amount, 10))
	form.Set("currency", strings.ToLower(req.Amount.Currency))
	if req.CaptureMode == CaptureManual {
		form.Set("capture_method", "manual")
	} else {
		form.Set("capture_method", "automatic")
	}
	if req.CustomerID != "" {
		form.Set("customer", req.CustomerID)
	}
	if req.Description != "" {
		form.Set("description", req.Description)
	}
	if providerMethodID != "" {
		form.Set("payment_method", providerMethodID)
	}
	if req.Reference != "" {
		form.Set("metadata[reference]", req.Reference)
	}
	for k, v := range req.Metadata {
		form.Set("metadata["+k+"]", v)
	}

	var pi stripePaymentIntent
	if err := d.doForm(ctx, http.MethodPost, "/v1/payment_intents", form, req.IdempotencyKey, &pi); err != nil {
		return ProviderIntent{}, err
	}
	return mapStripeIntent(pi), nil
}

func (d *StripeDriver) Capture(ctx context.Context, providerIntentID string, amount *money.Money, idempotencyKey string) (ProviderIntent, error) {
	form := url.Values{}
	if amount != nil {
		form.Set("amount_to_capture", strconv.FormatInt(amount.Amount, 10))
	}
	var pi stripePaymentIntent
	endpoint := "/v1/payment_intents/" + url.PathEscape(providerIntentID) + "/capture"
	if err := d.doForm(ctx, http.MethodPost, endpoint, form, idempotencyKey, &pi); err != nil {
		return ProviderIntent{}, err
	}
	return mapStripeIntent(pi), nil
}

func (d *StripeDriver) Cancel(ctx context.Context, providerIntentID string, idempotencyKey string) (ProviderIntent, error) {
	var pi stripePaymentIntent
	endpoint := "/v1/payment_intents/" + url.PathEscape(providerIntentID) + "/cancel"
	if err := d.doForm(ctx, http.MethodPost, endpoint, nil, idempotencyKey, &pi); err != nil {
		return ProviderIntent{}, err
	}
	return mapStripeIntent(pi), nil
}

func (d *StripeDriver) Refund(ctx context.Context, providerIntentID string, amount money.Money, reason, idempotencyKey string) (ProviderRefund, error) {
	form := url.Values{}
	form.Set("payment_intent", providerIntentID)
	form.Set("amount", strconv.FormatInt(amount.Amount, 10))
	switch reason {
	case "duplicate", "fraudulent", "requested_by_customer":
		form.Set("reason", reason)
	default:
		if reason != "" {
			form.Set("metadata[reason]", reason)
		}
	}

	var sr stripeRefund
	if err := d.doForm(ctx, http.MethodPost, "/v1/refunds", form, idempotencyKey, &sr); err != nil {
		return ProviderRefund{}, err
	}
	return ProviderRefund{
		ProviderRefundID: sr.ID,
		Status:           mapStripeRefundStatus(sr.Status),
		Amount:           sr.Amount,
		FailureMessage:   sr.FailureReason,
	}, nil
}

func (d *StripeDriver) SaveMethod(ctx context.Context, req SaveMethodRequest) (ProviderMethod, error) {
	if strings.TrimSpace(req.ProviderMethodID) == "" {
		return ProviderMethod{}, errors.New("payments/stripe: SaveMethod requires ProviderMethodID (pm_...)")
	}
	form := url.Values{}
	form.Set("customer", req.CustomerID)
	endpoint := "/v1/payment_methods/" + url.PathEscape(req.ProviderMethodID) + "/attach"

	var pm stripePaymentMethod
	if err := d.doForm(ctx, http.MethodPost, endpoint, form, "", &pm); err != nil {
		return ProviderMethod{}, err
	}
	out := ProviderMethod{
		ProviderMethodID: pm.ID,
		Type:             pm.Type,
	}
	if pm.Card != nil {
		out.Brand = pm.Card.Brand
		out.Last4 = pm.Card.Last4
		out.ExpMonth = pm.Card.ExpMonth
		out.ExpYear = pm.Card.ExpYear
	}
	return out, nil
}

func (d *StripeDriver) DeleteMethod(ctx context.Context, providerMethodID string) error {
	endpoint := "/v1/payment_methods/" + url.PathEscape(providerMethodID) + "/detach"
	return d.doForm(ctx, http.MethodPost, endpoint, nil, "", nil)
}

func (d *StripeDriver) WebhookVerifier() webhook.Verifier {
	if len(d.webhookSecrets) == 0 {
		return nil
	}
	return webhook.StripeVerifier(d.webhookSecrets...)
}

type stripeWebhookEnvelope struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

type stripeChargeObject struct {
	PaymentIntent  string `json:"payment_intent"`
	AmountRefunded int64  `json:"amount_refunded"`
	Refunds        *struct {
		Data []stripeRefund `json:"data"`
	} `json:"refunds"`
}

func (d *StripeDriver) ParseWebhook(ev *webhook.InboundEvent) (WebhookUpdate, error) {
	if ev == nil {
		return WebhookUpdate{}, errors.New("payments/stripe: nil webhook event")
	}
	var env stripeWebhookEnvelope
	if err := json.Unmarshal(ev.Payload, &env); err != nil {
		return WebhookUpdate{}, fmt.Errorf("payments/stripe: decode webhook envelope: %w", err)
	}

	switch env.Type {
	case "payment_intent.succeeded",
		"payment_intent.amount_capturable_updated",
		"payment_intent.requires_action",
		"payment_intent.processing",
		"payment_intent.payment_failed",
		"payment_intent.canceled":
		var pi stripePaymentIntent
		if err := json.Unmarshal(env.Data.Object, &pi); err != nil {
			return WebhookUpdate{}, fmt.Errorf("payments/stripe: decode payment_intent: %w", err)
		}
		mapped := mapStripeIntent(pi)
		upd := WebhookUpdate{
			ProviderIntentID: mapped.ProviderID,
			Status:           mapped.Status,
			FailureCode:      mapped.FailureCode,
			FailureMessage:   mapped.FailureMessage,
		}
		if env.Type == "payment_intent.succeeded" {
			upd.Status = StatusSucceeded
			capAmt := pi.AmountReceived
			if capAmt <= 0 {
				capAmt = pi.Amount
			}
			upd.CapturedAmount = &capAmt
		} else if env.Type == "payment_intent.amount_capturable_updated" {
			upd.Status = StatusAuthorized
		} else if env.Type == "payment_intent.payment_failed" {
			upd.Status = StatusFailed
		} else if env.Type == "payment_intent.canceled" {
			upd.Status = StatusCanceled
		}
		return upd, nil

	case "charge.refunded":
		var ch stripeChargeObject
		if err := json.Unmarshal(env.Data.Object, &ch); err != nil {
			return WebhookUpdate{}, fmt.Errorf("payments/stripe: decode charge: %w", err)
		}
		if ch.PaymentIntent == "" {
			return WebhookUpdate{}, ErrWebhookIgnored
		}
		totalRef := ch.AmountRefunded
		upd := WebhookUpdate{
			ProviderIntentID:    ch.PaymentIntent,
			TotalRefundedAmount: &totalRef,
		}
		if ch.Refunds != nil && len(ch.Refunds.Data) > 0 {
			latest := ch.Refunds.Data[0]
			upd.ProviderRefundID = latest.ID
			upd.RefundStatus = mapStripeRefundStatus(latest.Status)
			upd.RefundAmount = latest.Amount
			upd.RefundFailureMsg = latest.FailureReason
		}
		return upd, nil

	case "refund.updated", "charge.refund.updated":
		var sr stripeRefund
		if err := json.Unmarshal(env.Data.Object, &sr); err != nil {
			return WebhookUpdate{}, fmt.Errorf("payments/stripe: decode refund: %w", err)
		}
		if sr.PaymentIntent == "" {
			return WebhookUpdate{}, ErrWebhookIgnored
		}
		return WebhookUpdate{
			ProviderIntentID: sr.PaymentIntent,
			ProviderRefundID: sr.ID,
			RefundStatus:     mapStripeRefundStatus(sr.Status),
			RefundAmount:     sr.Amount,
			RefundFailureMsg: sr.FailureReason,
		}, nil

	default:
		return WebhookUpdate{}, ErrWebhookIgnored
	}
}

func (d *StripeDriver) doForm(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, d.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.apiKey)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("payments/stripe: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxStripeResponse))
	if err != nil {
		return fmt.Errorf("payments/stripe: read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errEnv struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &errEnv)
		msg := errEnv.Error.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &StripeError{
			HTTPStatus: resp.StatusCode,
			Type:       errEnv.Error.Type,
			Code:       errEnv.Error.Code,
			Message:    msg,
		}
	}

	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("payments/stripe: decode response: %w", err)
		}
	}
	return nil
}

func mapStripeIntent(pi stripePaymentIntent) ProviderIntent {
	out := ProviderIntent{
		ProviderID:     pi.ID,
		Status:         mapStripeStatus(pi.Status),
		CapturedAmount: pi.AmountReceived,
		ClientSecret:   pi.ClientSecret,
	}
	if pi.LastPaymentError != nil {
		out.FailureCode = pi.LastPaymentError.Code
		out.FailureMessage = pi.LastPaymentError.Message
	}
	if pi.NextAction != nil && pi.NextAction.RedirectToURL != nil {
		out.RedirectURL = pi.NextAction.RedirectToURL.URL
	}
	return out
}

func mapStripeStatus(s string) Status {
	switch s {
	case "succeeded":
		return StatusSucceeded
	case "requires_capture":
		return StatusAuthorized
	case "requires_action":
		return StatusRequiresAction
	case "canceled":
		return StatusCanceled
	default:
		// requires_payment_method, requires_confirmation, processing
		return StatusPending
	}
}

func mapStripeRefundStatus(s string) RefundStatus {
	switch s {
	case "succeeded":
		return RefundStatusSucceeded
	case "failed":
		return RefundStatusFailed
	case "canceled":
		return RefundStatusCanceled
	default:
		return RefundStatusPending
	}
}

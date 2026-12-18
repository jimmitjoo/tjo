package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/webhook"
)

const (
	// KlarnaProductionEUURL is Klarna's default European production API base URL.
	KlarnaProductionEUURL = "https://api.klarna.com"
	// KlarnaPlaygroundEUURL is Klarna's European sandbox/playground API base URL.
	KlarnaPlaygroundEUURL = "https://api.playground.klarna.com"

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
// except 408 Request Timeout and 429 Too Many Requests).
func (e *KlarnaError) Permanent() bool {
	return e.HTTPStatus >= 400 && e.HTTPStatus < 500 &&
		e.HTTPStatus != http.StatusRequestTimeout &&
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

// WithKlarnaWebhookSecrets configures one or more HMAC signing secrets used to
// verify inbound Klarna callback/notification requests.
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
//     with order_id and moving the intent to StatusAuthorized.
//  3. Capture, Cancel, Refund, and FetchIntent call Klarna Order Management v1.
type KlarnaDriver struct {
	username        string
	password        string
	baseURL         string
	purchaseCountry string
	locale          string
	client          *http.Client
	webhookSecrets  []string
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
	Name                string `json:"name"`
	Quantity            int64  `json:"quantity"`
	UnitPrice           int64  `json:"unit_price"`
	TaxRate             int64  `json:"tax_rate,omitempty"`
	TotalAmount         int64  `json:"total_amount"`
	TotalDiscountAmount int64  `json:"total_discount_amount,omitempty"`
	TotalTaxAmount      int64  `json:"total_tax_amount,omitempty"`
}

type klarnaSessionRequest struct {
	PurchaseCountry   string            `json:"purchase_country"`
	PurchaseCurrency  string            `json:"purchase_currency"`
	Locale            string            `json:"locale"`
	OrderAmount       int64             `json:"order_amount"`
	OrderTaxAmount    int64             `json:"order_tax_amount,omitempty"`
	OrderLines        []klarnaOrderLine `json:"order_lines"`
	MerchantReference string            `json:"merchant_reference1,omitempty"`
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

func (d *KlarnaDriver) buildOrderLines(lines []LineItem, fallbackName string, fallbackAmt money.Money) ([]klarnaOrderLine, int64) {
	if len(lines) == 0 {
		if fallbackName == "" {
			fallbackName = "Order"
		}
		return []klarnaOrderLine{{
			Name:        fallbackName,
			Quantity:    1,
			UnitPrice:   fallbackAmt.Amount,
			TotalAmount: fallbackAmt.Amount,
		}}, 0
	}
	out := make([]klarnaOrderLine, 0, len(lines))
	var totalTax int64
	for _, l := range lines {
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		disc := l.DiscountAmount.Amount
		tot := l.Total.Amount
		if tot == 0 && l.UnitPrice.Amount != 0 {
			tot = l.UnitPrice.Amount*qty - disc
		}
		unit := l.UnitPrice.Amount
		if unit == 0 && tot != 0 {
			unit = (tot + disc) / qty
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
		totalTax += lineTax
		out = append(out, klarnaOrderLine{
			Name:                l.Name,
			Quantity:            qty,
			UnitPrice:           unit,
			TaxRate:             l.TaxRateBP,
			TotalAmount:         tot,
			TotalDiscountAmount: disc,
			TotalTaxAmount:      lineTax,
		})
	}
	return out, totalTax
}

func (d *KlarnaDriver) CreateIntent(ctx context.Context, req CreateIntentRequest, _ string) (ProviderIntent, error) {
	country := d.purchaseCountry
	if c := strings.TrimSpace(req.Metadata["purchase_country"]); c != "" {
		country = strings.ToUpper(c)
	}
	locale := d.locale
	if l := strings.TrimSpace(req.Metadata["locale"]); l != "" {
		locale = l
	}
	orderLines, orderTax := d.buildOrderLines(req.Lines, req.Description, req.Amount)

	payload := klarnaSessionRequest{
		PurchaseCountry:   country,
		PurchaseCurrency:  strings.ToUpper(req.Amount.Currency),
		Locale:            locale,
		OrderAmount:       req.Amount.Amount,
		OrderTaxAmount:    orderTax,
		MerchantReference: req.Reference,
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
	currency := strings.ToUpper(strings.TrimSpace(req.Metadata["currency"]))
	if currency == "" && len(req.Lines) > 0 {
		currency = strings.ToUpper(req.Lines[0].Total.Currency)
		if currency == "" {
			currency = strings.ToUpper(req.Lines[0].UnitPrice.Currency)
		}
	}
	if currency == "" {
		currency = "SEK"
	}

	var orderAmt int64
	for _, l := range req.Lines {
		if l.Total.Amount != 0 {
			orderAmt += l.Total.Amount
		} else {
			qty := l.Quantity
			if qty <= 0 {
				qty = 1
			}
			orderAmt += l.UnitPrice.Amount * qty
		}
	}
	orderLines, orderTax := d.buildOrderLines(req.Lines, "Order", money.New(orderAmt, currency))
	payload := klarnaSessionRequest{
		PurchaseCountry:  country,
		PurchaseCurrency: currency,
		Locale:           locale,
		OrderAmount:      orderAmt,
		OrderTaxAmount:   orderTax,
		OrderLines:       orderLines,
	}

	endpoint := "/payments/v1/authorizations/" + url.PathEscape(authToken) + "/order"
	var orderResp klarnaOrderResponse
	if err := d.doJSON(ctx, http.MethodPost, endpoint, payload, req.IdempotencyKey, &orderResp); err != nil {
		return ProviderIntent{}, err
	}

	status := StatusAuthorized
	switch strings.ToUpper(orderResp.FraudStatus) {
	case "PENDING":
		status = StatusPending
	case "REJECTED":
		status = StatusFailed
	}
	return ProviderIntent{
		ProviderID:  orderResp.OrderID,
		Status:      status,
		RedirectURL: orderResp.RedirectURL,
	}, nil
}

func (d *KlarnaDriver) FetchIntent(ctx context.Context, providerIntentID string) (ProviderIntent, error) {
	endpoint := "/ordermanagement/v1/orders/" + url.PathEscape(providerIntentID)
	var ord struct {
		OrderID        string `json:"order_id"`
		Status         string `json:"status"`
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
	out := ProviderIntent{
		ProviderID:     ord.OrderID,
		Status:         mapKlarnaOrderStatus(ord.Status),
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

func mapKlarnaOrderStatus(s string) Status {
	switch strings.ToUpper(s) {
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
	if len(d.webhookSecrets) == 0 {
		return nil
	}
	return webhook.HMACVerifier(d.webhookSecrets...)
}

type klarnaWebhookPayload struct {
	EventType      string `json:"event_type"`
	OrderID        string `json:"order_id"`
	SessionID      string `json:"session_id"`
	CapturedAmount *int64 `json:"captured_amount,omitempty"`
	RefundID       string `json:"refund_id,omitempty"`
	RefundAmount   int64  `json:"refunded_amount,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
	ErrorMessage   string `json:"error_message,omitempty"`
}

func (d *KlarnaDriver) ParseWebhook(_ context.Context, ev *webhook.InboundEvent) (WebhookUpdate, error) {
	if ev == nil {
		return WebhookUpdate{}, errors.New("payments/klarna: nil webhook event")
	}
	var p klarnaWebhookPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return WebhookUpdate{}, fmt.Errorf("payments/klarna: decode webhook: %w", err)
	}
	pid := p.OrderID
	if pid == "" {
		pid = p.SessionID
	}
	if pid == "" {
		return WebhookUpdate{}, ErrWebhookIgnored
	}
	evType := strings.ToUpper(p.EventType)
	if evType == "" {
		evType = strings.ToUpper(ev.EventType)
	}

	switch evType {
	case "FRAUD_RISK_ACCEPTED", "ORDER_AUTHORIZED":
		return WebhookUpdate{
			ProviderIntentID: pid,
			Status:           StatusAuthorized,
		}, nil
	case "FRAUD_RISK_REJECTED", "FRAUD_RISK_STOPPED", "ORDER_FAILED":
		return WebhookUpdate{
			ProviderIntentID: pid,
			Status:           StatusFailed,
			FailureCode:      p.ErrorCode,
			FailureMessage:   p.ErrorMessage,
		}, nil
	case "ORDER_CAPTURED":
		return WebhookUpdate{
			ProviderIntentID: pid,
			Status:           StatusSucceeded,
			CapturedAmount:   p.CapturedAmount,
		}, nil
	case "ORDER_CANCELLED":
		return WebhookUpdate{
			ProviderIntentID: pid,
			Status:           StatusCanceled,
		}, nil
	case "REFUND_SUCCEEDED":
		return WebhookUpdate{
			ProviderIntentID: pid,
			Refunds: []WebhookRefund{{
				ProviderRefundID: p.RefundID,
				Status:           RefundStatusSucceeded,
				Amount:           p.RefundAmount,
			}},
		}, nil
	case "REFUND_FAILED":
		return WebhookUpdate{
			ProviderIntentID: pid,
			Refunds: []WebhookRefund{{
				ProviderRefundID: p.RefundID,
				Status:           RefundStatusFailed,
				Amount:           p.RefundAmount,
				FailureMessage:   p.ErrorMessage,
			}},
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

package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/webhook"
)

const (
	defaultStripeBaseURL    = "https://api.stripe.com"
	defaultStripeAPIVersion = "2024-06-20"
	maxStripeResponse       = 2 << 20 // 2 MiB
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

// Permanent reports whether Stripe definitely rejected the request without
// executing it (HTTP 4xx except 408 Request Timeout, 409 Conflict such as
// idempotency_key_in_use, and 429 Too Many Requests).
func (e *StripeError) Permanent() bool {
	return e.HTTPStatus >= 400 && e.HTTPStatus < 500 &&
		e.HTTPStatus != http.StatusRequestTimeout &&
		e.HTTPStatus != http.StatusConflict &&
		e.HTTPStatus != http.StatusTooManyRequests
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

// WithStripeAPIVersion overrides the pinned Stripe-Version header
// (default "2024-06-20").
func WithStripeAPIVersion(version string) StripeOption {
	return func(d *StripeDriver) {
		if strings.TrimSpace(version) != "" {
			d.apiVersion = strings.TrimSpace(version)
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
	apiVersion     string
	client         *http.Client
	webhookSecrets []string
}

// NewStripeDriver creates a StripeDriver using secretKey (sk_test_... or sk_live_...).
func NewStripeDriver(secretKey string, opts ...StripeOption) (*StripeDriver, error) {
	if strings.TrimSpace(secretKey) == "" {
		return nil, errors.New("payments/stripe: secret key is required")
	}
	d := &StripeDriver{
		apiKey:     secretKey,
		baseURL:    defaultStripeBaseURL,
		apiVersion: defaultStripeAPIVersion,
		client:     httpclient.New(),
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

func (*StripeDriver) supportsRefundList() bool { return true }

// stripeAmountMultiplier returns the conversion factor between money.Money's
// ISO 4217 minor units and Stripe's wire amount. Stripe treats ISK and UGX as
// two-decimal currencies ("to charge 5 ISK, provide 500") even though ISO 4217
// and package money give them zero minor units.
func stripeAmountMultiplier(currency string) int64 {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "ISK", "UGX":
		return 100
	default:
		return 1
	}
}

func toStripeAmount(m money.Money) (int64, error) {
	mult := stripeAmountMultiplier(m.Currency)
	if mult == 1 {
		return m.Amount, nil
	}
	if m.Amount > math.MaxInt64/mult || m.Amount < math.MinInt64/mult {
		return 0, money.ErrOverflow
	}
	return m.Amount * mult, nil
}

func fromStripeAmount(stripeAmt int64, currency string) int64 {
	mult := stripeAmountMultiplier(currency)
	return stripeAmt / mult
}

type stripePaymentIntent struct {
	ID               string            `json:"id"`
	Status           string            `json:"status"`
	Created          int64             `json:"created"`
	Amount           int64             `json:"amount"`
	AmountReceived   int64             `json:"amount_received"`
	AmountCapturable int64             `json:"amount_capturable"`
	Currency         string            `json:"currency"`
	ClientSecret     string            `json:"client_secret"`
	PaymentMethod    json.RawMessage   `json:"payment_method"`
	Metadata         map[string]string `json:"metadata"`
	LastPaymentError *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"last_payment_error"`
	NextAction *struct {
		RedirectToURL *struct {
			URL string `json:"url"`
		} `json:"redirect_to_url"`
	} `json:"next_action"`
	LatestCharge json.RawMessage `json:"latest_charge"`
}

func stripeIDField(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var id string
		if err := json.Unmarshal(raw, &id); err == nil {
			return strings.TrimSpace(id)
		}
		return ""
	}
	if trimmed[0] == '{' {
		var obj struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil {
			return strings.TrimSpace(obj.ID)
		}
	}
	return ""
}

type stripeRefund struct {
	ID            string            `json:"id"`
	Amount        int64             `json:"amount"`
	Currency      string            `json:"currency"`
	Status        string            `json:"status"`
	PaymentIntent string            `json:"payment_intent"`
	FailureReason string            `json:"failure_reason"`
	Metadata      map[string]string `json:"metadata"`
}

func stripeRefundIdempotencyKey(meta map[string]string) string {
	raw := strings.TrimSpace(meta["tjo_idempotency_key"])
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "refund:") {
		parts := strings.SplitN(raw, ":", 3)
		if len(parts) == 3 {
			return parts[2]
		}
	}
	return raw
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

// CreateCustomer creates a Stripe Customer (POST /v1/customers) and returns its
// cus_... ID. Pass a stable IdempotencyKey so retries return the same customer.
func (d *StripeDriver) CreateCustomer(ctx context.Context, req CreateCustomerRequest) (string, error) {
	form := url.Values{}
	if req.Email != "" {
		form.Set("email", req.Email)
	}
	if req.Name != "" {
		form.Set("name", req.Name)
	}
	if req.Reference != "" {
		form.Set("metadata[reference]", req.Reference)
	}
	for k, v := range req.Metadata {
		form.Set("metadata["+k+"]", v)
	}
	var cust struct {
		ID string `json:"id"`
	}
	if err := d.doForm(ctx, http.MethodPost, "/v1/customers", form, req.IdempotencyKey, &cust); err != nil {
		return "", err
	}
	if strings.TrimSpace(cust.ID) == "" {
		return "", errors.New("payments/stripe: empty customer id in response")
	}
	return cust.ID, nil
}

func (d *StripeDriver) CreateIntent(ctx context.Context, req CreateIntentRequest, providerMethodID string) (ProviderIntent, error) {
	stripeAmt, err := toStripeAmount(req.Amount)
	if err != nil {
		return ProviderIntent{}, err
	}
	form := url.Values{}
	form.Set("amount", strconv.FormatInt(stripeAmt, 10))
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
	if req.SetupFutureUsage != "" {
		form.Set("setup_future_usage", req.SetupFutureUsage)
	}
	if req.OffSession {
		form.Set("off_session", "true")
		form.Set("confirm", "true")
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

func (d *StripeDriver) Confirm(ctx context.Context, providerIntentID string, req ConfirmRequest) (ProviderIntent, error) {
	form := url.Values{}
	if req.MethodID != "" {
		form.Set("payment_method", req.MethodID)
	}
	if req.ReturnURL != "" {
		form.Set("return_url", req.ReturnURL)
	}
	if req.OffSession {
		form.Set("off_session", "true")
	}
	var pi stripePaymentIntent
	endpoint := "/v1/payment_intents/" + url.PathEscape(providerIntentID) + "/confirm"
	if err := d.doForm(ctx, http.MethodPost, endpoint, form, req.IdempotencyKey, &pi); err != nil {
		return ProviderIntent{}, err
	}
	return mapStripeIntent(pi), nil
}

func (d *StripeDriver) FetchIntent(ctx context.Context, providerIntentID string) (ProviderIntent, error) {
	var pi stripePaymentIntent
	endpoint := "/v1/payment_intents/" + url.PathEscape(providerIntentID) + "?expand[]=latest_charge&expand[]=latest_charge.refunds"
	if err := d.doForm(ctx, http.MethodGet, endpoint, nil, "", &pi); err != nil {
		return ProviderIntent{}, err
	}
	out := mapStripeIntent(pi)
	// When latest_charge is expanded as an object, surface refund state for Reconcile.
	if len(pi.LatestCharge) > 0 && pi.LatestCharge[0] == '{' {
		var ch stripeChargeObject
		if err := json.Unmarshal(pi.LatestCharge, &ch); err == nil {
			cur := ch.Currency
			if cur == "" {
				cur = pi.Currency
			}
			if ch.Refunds != nil && ch.Refunds.HasMore {
				// The expanded list is one page, the newest refunds only. Reconcile
				// and the total-only webhook path treat this list as the provider's
				// whole truth, so an older refund left off it was never recorded and
				// its share of a reported total was lost (#258).
				all, err := d.listStripeRefunds(ctx, providerIntentID)
				if err != nil {
					return ProviderIntent{}, err
				}
				ch.Refunds.Data = all
			}
			if ch.Refunds != nil && len(ch.Refunds.Data) > 0 {
				for _, sr := range ch.Refunds.Data {
					rc := sr.Currency
					if rc == "" {
						rc = cur
					}
					out.Refunds = append(out.Refunds, WebhookRefund{
						ProviderRefundID: sr.ID,
						IdempotencyKey:   stripeRefundIdempotencyKey(sr.Metadata),
						MetadataTracked:  true,
						Status:           mapStripeRefundStatus(sr.Status),
						Amount:           fromStripeAmount(sr.Amount, rc),
						FailureMessage:   sr.FailureReason,
					})
				}
			} else if ch.AmountRefunded > 0 {
				refAmt := fromStripeAmount(ch.AmountRefunded, cur)
				out.RefundedAmount = &refAmt
			}
		}
	}
	return out, nil
}

// maxStripeRefundPages bounds the walk in listStripeRefunds: 50 pages of 100
// is 5000 refunds on one PaymentIntent.
const maxStripeRefundPages = 50

// errStripeRefundListIncomplete reports a refund walk that could not prove it
// reached the end. It is deliberately not a permanent provider error: a caller
// must not fall back to treating what it has as the whole list.
var errStripeRefundListIncomplete = errors.New("payments/stripe: refund list incomplete")

// errStripeRefundListPageCap reports that the refund list exceeded
// maxStripeRefundPages. It wraps errStripeRefundListIncomplete so Reconcile
// and refund-retry reconciliation still fail closed, while webhook
// disambiguation recognizes the failure as deterministic and falls back to the
// webhook payload with a warning instead of retrying forever (#386).
var errStripeRefundListPageCap = fmt.Errorf("%w: page cap exceeded", errStripeRefundListIncomplete)

// listStripeRefunds reads every refund of a PaymentIntent, newest first, from
// GET /v1/refunds?payment_intent=...&limit=100, following starting_after until
// has_more is false. A page that repeats a refund, comes back empty while
// claiming more, or a walk past maxStripeRefundPages is an error, never a
// complete list.
func (d *StripeDriver) listStripeRefunds(ctx context.Context, providerIntentID string) ([]stripeRefund, error) {
	var all []stripeRefund
	seen := make(map[string]bool)
	startingAfter := ""
	for page := 0; page < maxStripeRefundPages; page++ {
		q := url.Values{}
		q.Set("payment_intent", providerIntentID)
		q.Set("limit", "100")
		if startingAfter != "" {
			q.Set("starting_after", startingAfter)
		}
		var list stripeRefundList
		if err := d.doForm(ctx, http.MethodGet, "/v1/refunds?"+q.Encode(), nil, "", &list); err != nil {
			return nil, fmt.Errorf("payments/stripe: list refunds of %s: %w", providerIntentID, err)
		}
		for _, sr := range list.Data {
			if sr.ID == "" {
				return nil, fmt.Errorf("%w: refund without id for %s", errStripeRefundListIncomplete, providerIntentID)
			}
			if seen[sr.ID] {
				return nil, fmt.Errorf("%w: page after %q repeats refund %s for %s", errStripeRefundListIncomplete, startingAfter, sr.ID, providerIntentID)
			}
			seen[sr.ID] = true
			all = append(all, sr)
		}
		if !list.HasMore {
			return all, nil
		}
		if len(list.Data) == 0 {
			return nil, fmt.Errorf("%w: empty page with has_more after %q for %s", errStripeRefundListIncomplete, startingAfter, providerIntentID)
		}
		startingAfter = list.Data[len(list.Data)-1].ID
	}
	return nil, fmt.Errorf("%w: more than %d pages of refunds for %s", errStripeRefundListPageCap, maxStripeRefundPages, providerIntentID)
}

// FindPendingIntent performs a strictly read-only lookup for an unresolved
// off-session pending:<id> intent by listing the customer's PaymentIntents
// (GET /v1/payment_intents?customer=...&limit=100, newest-first, strongly
// consistent, and valid beyond Stripe's 24h idempotency window) and matching
// metadata[tjo_idempotency_key]. It returns confirmedAbsent=true when the list
// ends without a match OR once pagination reaches PaymentIntents created before
// the local reservation minus clock skew (#236 I3).
func (d *StripeDriver) FindPendingIntent(ctx context.Context, intent *Intent) (*ProviderIntent, bool, error) {
	if intent == nil {
		return nil, false, nil
	}
	cusID := strings.TrimSpace(intent.CustomerID)
	key := strings.TrimSpace(intent.IdempotencyKey)
	if cusID == "" || key == "" {
		return nil, false, nil
	}
	const (
		maxPages       = 20
		clockSkewSlack = time.Hour
	)
	var cutoff int64
	if !intent.CreatedAt.IsZero() {
		cutoff = intent.CreatedAt.Add(-clockSkewSlack).Unix()
	}
	startingAfter := ""
	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("customer", cusID)
		q.Set("limit", "100")
		if startingAfter != "" {
			q.Set("starting_after", startingAfter)
		}
		var listResp struct {
			Data    []stripePaymentIntent `json:"data"`
			HasMore bool                  `json:"has_more"`
		}
		if err := d.doForm(ctx, http.MethodGet, "/v1/payment_intents?"+q.Encode(), nil, "", &listResp); err != nil {
			return nil, false, err
		}
		for i := range listResp.Data {
			item := listResp.Data[i]
			if item.Metadata != nil && item.Metadata["tjo_idempotency_key"] == key {
				mapped := mapStripeIntent(item)
				return &mapped, false, nil
			}
		}
		if !listResp.HasMore {
			return nil, true, nil
		}
		if len(listResp.Data) == 0 {
			return nil, false, nil
		}
		last := listResp.Data[len(listResp.Data)-1]
		if cutoff > 0 && last.Created > 0 && last.Created < cutoff {
			// Stripe returns PaymentIntents newest-first; every subsequent page
			// is older than the reservation minus clock skew, so absence is proven.
			return nil, true, nil
		}
		if last.ID == "" || last.ID == startingAfter {
			return nil, false, nil
		}
		startingAfter = last.ID
	}
	return nil, false, nil
}

func (d *StripeDriver) Capture(ctx context.Context, providerIntentID string, amount *money.Money, idempotencyKey string) (ProviderIntent, error) {
	form := url.Values{}
	if amount != nil {
		stripeAmt, err := toStripeAmount(*amount)
		if err != nil {
			return ProviderIntent{}, err
		}
		form.Set("amount_to_capture", strconv.FormatInt(stripeAmt, 10))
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
	stripeAmt, err := toStripeAmount(amount)
	if err != nil {
		return ProviderRefund{}, err
	}
	form := url.Values{}
	form.Set("payment_intent", providerIntentID)
	form.Set("amount", strconv.FormatInt(stripeAmt, 10))
	if idempotencyKey != "" {
		form.Set("metadata[tjo_idempotency_key]", idempotencyKey)
	}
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
	cur := sr.Currency
	if cur == "" {
		cur = amount.Currency
	}
	return ProviderRefund{
		ProviderRefundID: sr.ID,
		Status:           mapStripeRefundStatus(sr.Status),
		Amount:           fromStripeAmount(sr.Amount, cur),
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

// stripeRefundList is a Stripe list object of refunds, both the one expanded
// on a charge and a page of GET /v1/refunds.
type stripeRefundList struct {
	Data    []stripeRefund `json:"data"`
	HasMore bool           `json:"has_more"`
}

type stripeChargeObject struct {
	PaymentIntent  string            `json:"payment_intent"`
	Currency       string            `json:"currency"`
	AmountRefunded int64             `json:"amount_refunded"`
	Refunds        *stripeRefundList `json:"refunds"`
}

func (d *StripeDriver) ParseWebhook(_ context.Context, ev *webhook.InboundEvent) (WebhookUpdate, error) {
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
			IdempotencyKey:   strings.TrimSpace(pi.Metadata["tjo_idempotency_key"]),
			MethodID:         mapped.MethodID,
			Status:           mapped.Status,
			FailureCode:      mapped.FailureCode,
			FailureMessage:   mapped.FailureMessage,
		}
		switch env.Type {
		case "payment_intent.succeeded":
			upd.Status = StatusSucceeded
			rawCap := pi.AmountReceived
			if rawCap <= 0 {
				rawCap = pi.Amount
			}
			capAmt := fromStripeAmount(rawCap, pi.Currency)
			upd.CapturedAmount = &capAmt
		case "payment_intent.amount_capturable_updated":
			upd.Status = StatusAuthorized
		case "payment_intent.payment_failed":
			upd.Status = StatusFailed
		case "payment_intent.canceled":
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
		upd := WebhookUpdate{
			ProviderIntentID: ch.PaymentIntent,
		}
		if ch.Refunds != nil && len(ch.Refunds.Data) > 0 {
			for _, sr := range ch.Refunds.Data {
				cur := sr.Currency
				if cur == "" {
					cur = ch.Currency
				}
				upd.Refunds = append(upd.Refunds, WebhookRefund{
					ProviderRefundID: sr.ID,
					IdempotencyKey:   stripeRefundIdempotencyKey(sr.Metadata),
					MetadataTracked:  true,
					Status:           mapStripeRefundStatus(sr.Status),
					Amount:           fromStripeAmount(sr.Amount, cur),
					FailureMessage:   sr.FailureReason,
				})
			}
			upd.RefundsTruncated = ch.Refunds.HasMore
		} else {
			totalRef := fromStripeAmount(ch.AmountRefunded, ch.Currency)
			upd.TotalRefundedAmount = &totalRef
		}
		return upd, nil

	case "refund.created", "refund.updated", "refund.failed", "charge.refund.updated":
		var sr stripeRefund
		if err := json.Unmarshal(env.Data.Object, &sr); err != nil {
			return WebhookUpdate{}, fmt.Errorf("payments/stripe: decode refund: %w", err)
		}
		if sr.PaymentIntent == "" {
			return WebhookUpdate{}, ErrWebhookIgnored
		}
		st := mapStripeRefundStatus(sr.Status)
		if env.Type == "refund.failed" {
			st = RefundStatusFailed
		}
		return WebhookUpdate{
			ProviderIntentID: sr.PaymentIntent,
			Refunds: []WebhookRefund{{
				ProviderRefundID: sr.ID,
				IdempotencyKey:   stripeRefundIdempotencyKey(sr.Metadata),
				MetadataTracked:  true,
				Status:           st,
				Amount:           fromStripeAmount(sr.Amount, sr.Currency),
				FailureMessage:   sr.FailureReason,
			}},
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
	if d.apiVersion != "" {
		req.Header.Set("Stripe-Version", d.apiVersion)
	}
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
		MethodID:       stripeIDField(pi.PaymentMethod),
		Status:         mapStripeStatus(pi.Status),
		CapturedAmount: fromStripeAmount(pi.AmountReceived, pi.Currency),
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

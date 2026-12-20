package payments

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/webhook"
)

// FakePermanentError simulates a definitive provider rejection (equivalent to
// HTTP 4xx) in tests so Manager releases a refund reservation.
type FakePermanentError struct {
	Msg string
}

func (e *FakePermanentError) Error() string   { return e.Msg }
func (e *FakePermanentError) Permanent() bool { return true }

// FakeWebhookPayload is the JSON payload accepted by FakeDriver's webhook handler.
type FakeWebhookPayload struct {
	ProviderIntentID    string          `json:"provider_intent_id"`
	Status              Status          `json:"status,omitempty"`
	CapturedAmount      *int64          `json:"captured_amount,omitempty"`
	FailureCode         string          `json:"failure_code,omitempty"`
	FailureMessage      string          `json:"failure_message,omitempty"`
	Refunds             []WebhookRefund `json:"refunds,omitempty"`
	TotalRefundedAmount *int64          `json:"total_refunded_amount,omitempty"`
}

// FakeOption configures NewFakeDriver.
type FakeOption func(*FakeDriver)

// WithFakeName overrides the driver name (default "fake").
func WithFakeName(name string) FakeOption {
	return func(d *FakeDriver) {
		if name != "" {
			d.name = name
		}
	}
}

// WithFakeWebhookSecret sets the signing secret verified by WebhookVerifier.
func WithFakeWebhookSecret(secret string) FakeOption {
	return func(d *FakeDriver) {
		if secret != "" {
			d.webhookSecret = secret
		}
	}
}

// WithFakeAutoSucceed makes CreateIntent succeed immediately instead of waiting
// for a webhook confirmation (useful for unit tests).
func WithFakeAutoSucceed(v bool) FakeOption {
	return func(d *FakeDriver) { d.autoSucceed = v }
}

type fakeIntentState struct {
	id           string
	amount       money.Money
	captureMode  CaptureMode
	status       Status
	captured     int64
	refunded     int64
	clientSecret string
}

// FakeDriver is an in-memory payment Driver for deterministic tests. Never
// register FakeDriver in production.
type FakeDriver struct {
	name          string
	webhookSecret string
	instanceID    string
	autoSucceed   bool

	mu                 sync.Mutex
	seq                int
	customers          map[string]string
	intents            map[string]*fakeIntentState
	refunds            map[string]ProviderRefund
	methods            map[string]ProviderMethod
	failNextRefund     error
	failNextCreate     error
	failNextCancel     error
	failNextOffSession *struct {
		code    string
		message string
	}
}

// NewFakeDriver creates a new in-memory FakeDriver with a per-instance random
// webhook signing secret and random ID namespace so multiple instances or
// processes sharing one database do not collide on provider IDs (#303).
func NewFakeDriver(opts ...FakeOption) *FakeDriver {
	var raw [24]byte
	_, _ = rand.Read(raw[:])
	var inst [8]byte
	_, _ = rand.Read(inst[:])
	d := &FakeDriver{
		name:          "fake",
		webhookSecret: "whsec_fake_" + hex.EncodeToString(raw[:]),
		instanceID:    hex.EncodeToString(inst[:]),
		customers:     make(map[string]string),
		intents:       make(map[string]*fakeIntentState),
		refunds:       make(map[string]ProviderRefund),
		methods:       make(map[string]ProviderMethod),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

// nextID mints a provider ID scoped to this FakeDriver instance so a second
// process sharing the same database does not hit unique provider-ID constraints.
// Caller must hold d.mu.
func (d *FakeDriver) nextID(prefix string) string {
	d.seq++
	if d.instanceID == "" {
		return fmt.Sprintf("%s_%d", prefix, d.seq)
	}
	return fmt.Sprintf("%s_%s_%d", prefix, d.instanceID, d.seq)
}

// Name returns the driver's registered provider name.
func (d *FakeDriver) Name() string { return d.name }

// WebhookSecret returns the signing secret expected by WebhookVerifier.
func (d *FakeDriver) WebhookSecret() string { return d.webhookSecret }

// SetNextCreateError makes the next CreateIntent call fail with err.
func (d *FakeDriver) SetNextCreateError(err error) {
	d.mu.Lock()
	d.failNextCreate = err
	d.mu.Unlock()
}

// SetNextRefundError makes the next Refund call fail with err.
func (d *FakeDriver) SetNextRefundError(err error) {
	d.mu.Lock()
	d.failNextRefund = err
	d.mu.Unlock()
}

// SetNextCancelError makes the next Cancel call fail with err.
func (d *FakeDriver) SetNextCancelError(err error) {
	d.mu.Lock()
	d.failNextCancel = err
	d.mu.Unlock()
}

// FailNextOffSession makes the next off-session CreateIntent call return a
// declined/failed ProviderIntent with the given code and message.
func (d *FakeDriver) FailNextOffSession(code, message string) {
	d.mu.Lock()
	d.failNextOffSession = &struct {
		code    string
		message string
	}{code: code, message: message}
	d.mu.Unlock()
}

// SetIntentStatus updates an intent's provider-side state directly (for testing
// Manager.Reconcile when a webhook was missed).
func (d *FakeDriver) SetIntentStatus(providerIntentID string, status Status, captured int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.intents[providerIntentID]; ok {
		st.status = status
		if captured > 0 {
			st.captured = captured
		}
	}
}

func (d *FakeDriver) CreateCustomer(_ context.Context, req CreateCustomerRequest) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if req.IdempotencyKey != "" {
		if id, ok := d.customers[req.IdempotencyKey]; ok {
			return id, nil
		}
	}
	id := d.nextID("cus_fake")
	if req.IdempotencyKey != "" {
		d.customers[req.IdempotencyKey] = id
	}
	return id, nil
}

func (d *FakeDriver) CreateIntent(_ context.Context, req CreateIntentRequest, providerMethodID string) (ProviderIntent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failNextCreate != nil {
		err := d.failNextCreate
		d.failNextCreate = nil
		return ProviderIntent{}, err
	}
	pid := d.nextID("fake_pi")
	secret := fmt.Sprintf("%s_secret_%d", pid, d.seq)
	status := StatusPending
	var captured int64
	if d.autoSucceed || req.OffSession {
		if req.OffSession && d.failNextOffSession != nil {
			f := d.failNextOffSession
			d.failNextOffSession = nil
			d.intents[pid] = &fakeIntentState{
				id:           pid,
				amount:       req.Amount,
				captureMode:  req.CaptureMode,
				status:       StatusFailed,
				clientSecret: secret,
			}
			return ProviderIntent{
				ProviderID:     pid,
				MethodID:       providerMethodID,
				Status:         StatusFailed,
				ClientSecret:   secret,
				FailureCode:    f.code,
				FailureMessage: f.message,
			}, nil
		}
		if req.CaptureMode == CaptureManual {
			status = StatusAuthorized
		} else {
			status = StatusSucceeded
			captured = req.Amount.Amount
		}
	}
	d.intents[pid] = &fakeIntentState{
		id:           pid,
		amount:       req.Amount,
		captureMode:  req.CaptureMode,
		status:       status,
		captured:     captured,
		clientSecret: secret,
	}
	return ProviderIntent{
		ProviderID:     pid,
		MethodID:       providerMethodID,
		Status:         status,
		CapturedAmount: captured,
		ClientSecret:   secret,
	}, nil
}

func (d *FakeDriver) Confirm(_ context.Context, providerIntentID string, _ ConfirmRequest) (ProviderIntent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.intents[providerIntentID]
	if !ok {
		return ProviderIntent{}, ErrNotFound
	}
	if st.captureMode == CaptureManual {
		st.status = StatusAuthorized
	} else {
		st.status = StatusSucceeded
		st.captured = st.amount.Amount
	}
	return ProviderIntent{
		ProviderID:     st.id,
		Status:         st.status,
		CapturedAmount: st.captured,
		ClientSecret:   st.clientSecret,
	}, nil
}

func (d *FakeDriver) FetchIntent(_ context.Context, providerIntentID string) (ProviderIntent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.intents[providerIntentID]
	if !ok {
		return ProviderIntent{}, ErrNotFound
	}
	out := ProviderIntent{
		ProviderID:     st.id,
		Status:         st.status,
		CapturedAmount: st.captured,
		ClientSecret:   st.clientSecret,
	}
	if st.refunded > 0 {
		ref := st.refunded
		out.RefundedAmount = &ref
	}
	return out, nil
}

func (d *FakeDriver) Capture(_ context.Context, providerIntentID string, amount *money.Money, _ string) (ProviderIntent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.intents[providerIntentID]
	if !ok {
		return ProviderIntent{}, ErrNotFound
	}
	capAmt := st.amount.Amount
	if amount != nil {
		capAmt = amount.Amount
	}
	st.captured = capAmt
	st.status = StatusSucceeded
	return ProviderIntent{
		ProviderID:     st.id,
		Status:         st.status,
		CapturedAmount: st.captured,
		ClientSecret:   st.clientSecret,
	}, nil
}

func (d *FakeDriver) Cancel(_ context.Context, providerIntentID string, _ string) (ProviderIntent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failNextCancel != nil {
		err := d.failNextCancel
		d.failNextCancel = nil
		return ProviderIntent{}, err
	}
	st, ok := d.intents[providerIntentID]
	if !ok {
		return ProviderIntent{}, ErrNotFound
	}
	st.status = StatusCanceled
	return ProviderIntent{
		ProviderID:   st.id,
		Status:       st.status,
		ClientSecret: st.clientSecret,
	}, nil
}

func (d *FakeDriver) Refund(_ context.Context, providerIntentID string, amount money.Money, _, idempotencyKey string) (ProviderRefund, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failNextRefund != nil {
		err := d.failNextRefund
		d.failNextRefund = nil
		return ProviderRefund{}, err
	}
	st, ok := d.intents[providerIntentID]
	if !ok {
		return ProviderRefund{}, ErrNotFound
	}
	if idempotencyKey != "" {
		cacheKey := providerIntentID + ":" + idempotencyKey
		if prev, ok := d.refunds[cacheKey]; ok {
			return prev, nil
		}
		pr := ProviderRefund{
			ProviderRefundID: d.nextID("fake_re"),
			Status:           RefundStatusSucceeded,
			Amount:           amount.Amount,
		}
		st.refunded += amount.Amount
		d.refunds[cacheKey] = pr
		return pr, nil
	}
	refID := d.nextID("fake_re")
	st.refunded += amount.Amount
	return ProviderRefund{
		ProviderRefundID: refID,
		Status:           RefundStatusSucceeded,
		Amount:           amount.Amount,
	}, nil
}

func (d *FakeDriver) SaveMethod(_ context.Context, req SaveMethodRequest) (ProviderMethod, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	pid := req.ProviderMethodID
	if pid == "" {
		pid = d.nextID("fake_pm")
	}
	pm := ProviderMethod{
		ProviderMethodID: pid,
		Type:             "card",
		Brand:            "visa",
		Last4:            "4242",
		ExpMonth:         12,
		ExpYear:          2030,
	}
	d.methods[pid] = pm
	return pm, nil
}

func (d *FakeDriver) DeleteMethod(_ context.Context, providerMethodID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.methods, providerMethodID)
	return nil
}

func (d *FakeDriver) WebhookVerifier() webhook.Verifier {
	return webhook.HMACVerifier(d.webhookSecret)
}

func (d *FakeDriver) ParseWebhook(_ context.Context, ev *webhook.InboundEvent) (WebhookUpdate, error) {
	if ev == nil {
		return WebhookUpdate{}, errors.New("payments: nil webhook event")
	}
	var p FakeWebhookPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return WebhookUpdate{}, fmt.Errorf("payments: decode fake webhook: %w", err)
	}
	if p.ProviderIntentID == "" {
		return WebhookUpdate{}, ErrWebhookIgnored
	}
	return WebhookUpdate{
		ProviderIntentID:    p.ProviderIntentID,
		Status:              p.Status,
		CapturedAmount:      p.CapturedAmount,
		FailureCode:         p.FailureCode,
		FailureMessage:      p.FailureMessage,
		Refunds:             p.Refunds,
		TotalRefundedAmount: p.TotalRefundedAmount,
	}, nil
}

// NewWebhookRequest builds a signed HTTP POST request suitable for sending to
// Manager.WebhookHandler("fake", inbound) in tests.
func (d *FakeDriver) NewWebhookRequest(url, eventID, eventType string, payload FakeWebhookPayload, now time.Time) (*http.Request, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(webhook.EventIDHeader, eventID)
	req.Header.Set(webhook.EventTypeHeader, eventType)
	req.Header.Set(webhook.SignatureHeader, webhook.Sign(eventID, body, d.webhookSecret, now))
	return req, nil
}

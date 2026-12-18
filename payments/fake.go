package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/webhook"
)

const defaultFakeWebhookSecret = "whsec_fake_test_secret"

// FakeWebhookPayload is the JSON payload accepted by FakeDriver's webhook handler.
type FakeWebhookPayload struct {
	ProviderIntentID    string       `json:"provider_intent_id"`
	Status              Status       `json:"status,omitempty"`
	CapturedAmount      *int64       `json:"captured_amount,omitempty"`
	FailureCode         string       `json:"failure_code,omitempty"`
	FailureMessage      string       `json:"failure_message,omitempty"`
	ProviderRefundID    string       `json:"provider_refund_id,omitempty"`
	RefundStatus        RefundStatus `json:"refund_status,omitempty"`
	RefundAmount        int64        `json:"refund_amount,omitempty"`
	TotalRefundedAmount *int64       `json:"total_refunded_amount,omitempty"`
	RefundFailureMsg    string       `json:"refund_failure_message,omitempty"`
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
// for a webhook confirmation (useful for simple local development).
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

// FakeDriver is an in-memory payment Driver for deterministic tests and local
// development without live provider credentials.
type FakeDriver struct {
	name          string
	webhookSecret string
	autoSucceed   bool

	mu             sync.Mutex
	seq            int
	intents        map[string]*fakeIntentState
	methods        map[string]ProviderMethod
	failNextRefund error
	failNextCreate error
	failNextCancel error
}

// NewFakeDriver creates a new in-memory FakeDriver.
func NewFakeDriver(opts ...FakeOption) *FakeDriver {
	d := &FakeDriver{
		name:          "fake",
		webhookSecret: defaultFakeWebhookSecret,
		intents:       make(map[string]*fakeIntentState),
		methods:       make(map[string]ProviderMethod),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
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

func (d *FakeDriver) CreateIntent(_ context.Context, req CreateIntentRequest, _ string) (ProviderIntent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failNextCreate != nil {
		err := d.failNextCreate
		d.failNextCreate = nil
		return ProviderIntent{}, err
	}
	d.seq++
	pid := fmt.Sprintf("fake_pi_%d", d.seq)
	secret := fmt.Sprintf("%s_secret_%d", pid, d.seq)
	status := StatusPending
	var captured int64
	if d.autoSucceed {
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
		Status:         status,
		CapturedAmount: captured,
		ClientSecret:   secret,
	}, nil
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

func (d *FakeDriver) Refund(_ context.Context, providerIntentID string, amount money.Money, _, _ string) (ProviderRefund, error) {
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
	d.seq++
	refID := fmt.Sprintf("fake_re_%d", d.seq)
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
		d.seq++
		pid = fmt.Sprintf("fake_pm_%d", d.seq)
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

func (d *FakeDriver) ParseWebhook(ev *webhook.InboundEvent) (WebhookUpdate, error) {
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
		ProviderRefundID:    p.ProviderRefundID,
		RefundStatus:        p.RefundStatus,
		RefundAmount:        p.RefundAmount,
		TotalRefundedAmount: p.TotalRefundedAmount,
		RefundFailureMsg:    p.RefundFailureMsg,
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

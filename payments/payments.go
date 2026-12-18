// Package payments provides a provider-neutral payment workflow (intents,
// capture, cancel, full and partial refunds, saved payment methods, and
// verified inbound webhooks) backed by the application's SQL database.
//
// It is an opt-in package: applications that do not import it do not link it.
package payments

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/webhook"
)

// Status describes the lifecycle state of a payment intent.
type Status string

const (
	StatusPending        Status = "pending"
	StatusRequiresAction Status = "requires_action"
	StatusAuthorized     Status = "authorized"
	StatusSucceeded      Status = "succeeded"
	StatusCanceled       Status = "canceled"
	StatusFailed         Status = "failed"
)

// IsTerminal reports whether s is a final intent status that late out-of-order
// webhooks must not overwrite.
func (s Status) IsTerminal() bool {
	return s == StatusSucceeded || s == StatusCanceled
}

// CaptureMode controls whether funds are captured automatically or held for a
// subsequent Capture call.
type CaptureMode string

const (
	CaptureAutomatic CaptureMode = "automatic"
	CaptureManual    CaptureMode = "manual"
)

// RefundStatus describes the state of a refund record.
type RefundStatus string

const (
	RefundStatusPending   RefundStatus = "pending"
	RefundStatusSucceeded RefundStatus = "succeeded"
	RefundStatusFailed    RefundStatus = "failed"
	RefundStatusCanceled  RefundStatus = "canceled"
)

var (
	// ErrNotFound is returned when an intent, refund, or saved payment method
	// does not exist in the database.
	ErrNotFound = errors.New("payments: not found")

	// ErrUnknownDriver is returned when referencing a provider name that was
	// not registered on Manager.
	ErrUnknownDriver = errors.New("payments: unknown driver")

	// ErrInvalidState is returned when an operation (such as Capture, Cancel,
	// or Refund) is not valid for the intent's current status.
	ErrInvalidState = errors.New("payments: invalid state transition")

	// ErrInvalidAmount is returned when an amount is non-positive or exceeds
	// the allowed maximum (such as capturing more than authorized).
	ErrInvalidAmount = errors.New("payments: invalid amount")

	// ErrRefundExceedsCaptured is returned when a refund would exceed the
	// captured amount remaining on the intent.
	ErrRefundExceedsCaptured = errors.New("payments: refund exceeds captured amount")

	// ErrIdempotencyConflict is returned when an idempotency key is reused with
	// different request parameters.
	ErrIdempotencyConflict = errors.New("payments: idempotency key reused with different parameters")

	// ErrUnsupported is returned by a Driver for an operation the underlying
	// provider does not support (for example, manual capture on Swish).
	ErrUnsupported = errors.New("payments: operation unsupported by driver")

	// ErrWebhookIgnored is returned by Driver.ParseWebhook for verified events
	// that do not correspond to a payment state change (treated as processed).
	ErrWebhookIgnored = errors.New("payments: webhook event ignored")
)

// Intent is the durable local representation of a provider payment intent.
type Intent struct {
	ID             string
	Provider       string
	ProviderID     string
	IdempotencyKey string
	CustomerID     string
	Reference      string // application-defined order, invoice, or team ID
	Amount         money.Money
	CapturedAmount money.Money
	RefundedAmount money.Money
	CaptureMode    CaptureMode
	Status         Status
	ClientSecret   string // frontend token (Stripe client_secret, Klarna client_token, Swish token)
	RedirectURL    string // optional redirect URL for hosted/3DS flows
	MethodID       string // optional saved payment method ID
	Description    string
	FailureCode    string
	FailureMessage string
	Metadata       map[string]string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Refund records one full or partial refund against a succeeded Intent.
type Refund struct {
	ID               string
	IntentID         string
	Provider         string
	ProviderRefundID string
	IdempotencyKey   string
	Amount           money.Money
	Reason           string
	Status           RefundStatus
	FailureMessage   string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// SavedMethod records a reusable customer payment method (such as a Stripe
// PaymentMethod attached to a customer).
type SavedMethod struct {
	ID               string
	Provider         string
	ProviderMethodID string
	CustomerID       string
	Type             string // e.g. "card"
	Brand            string // e.g. "visa", "mastercard"
	Last4            string
	ExpMonth         int
	ExpYear          int
	CreatedAt        time.Time
}

// Event is delivered to Manager's optional OnEvent callback when a payment
// intent or refund changes state (including from verified webhooks).
type Event struct {
	Type   string // "intent.created", "intent.updated", "refund.created", "refund.updated"
	Intent *Intent
	Refund *Refund
}

// CreateIntentRequest configures Manager.CreateIntent.
type CreateIntentRequest struct {
	Amount         money.Money
	CaptureMode    CaptureMode // defaults to CaptureAutomatic
	CustomerID     string
	Reference      string
	Description    string
	MethodID       string // optional local SavedMethod.ID or provider method ID
	IdempotencyKey string
	ReturnURL      string
	Metadata       map[string]string
}

// RefundRequest configures Manager.Refund.
type RefundRequest struct {
	Amount         *money.Money // nil refunds the entire remaining captured amount
	Reason         string
	IdempotencyKey string
}

// SaveMethodRequest configures Manager.SaveMethod.
type SaveMethodRequest struct {
	CustomerID       string
	ProviderMethodID string // e.g. Stripe pm_... returned by Elements
	Metadata         map[string]string
}

// ProviderIntent is the provider-side state returned by Driver methods.
type ProviderIntent struct {
	ProviderID     string
	Status         Status
	CapturedAmount int64 // minor units captured so far (0 if not yet captured)
	ClientSecret   string
	RedirectURL    string
	FailureCode    string
	FailureMessage string
}

// ProviderRefund is the provider-side result of Driver.Refund.
type ProviderRefund struct {
	ProviderRefundID string
	Status           RefundStatus
	Amount           int64
	FailureMessage   string
}

// ProviderMethod is the provider-side result of Driver.SaveMethod.
type ProviderMethod struct {
	ProviderMethodID string
	Type             string
	Brand            string
	Last4            string
	ExpMonth         int
	ExpYear          int
}

// WebhookUpdate is the normalized payment update extracted by Driver.ParseWebhook.
type WebhookUpdate struct {
	ProviderIntentID string
	Status           Status // optional when update is refund-only
	CapturedAmount   *int64 // optional minor units captured
	FailureCode      string
	FailureMessage   string

	// Refund fields (optional).
	ProviderRefundID    string
	RefundStatus        RefundStatus
	RefundAmount        int64
	TotalRefundedAmount *int64 // authoritative cumulative refunded minor units if reported by provider
	RefundFailureMsg    string
}

// Driver is the contract each payment provider (Stripe, Klarna, Swish, Fake)
// implements.
type Driver interface {
	Name() string
	CreateIntent(ctx context.Context, req CreateIntentRequest, providerMethodID string) (ProviderIntent, error)
	Capture(ctx context.Context, providerIntentID string, amount *money.Money, idempotencyKey string) (ProviderIntent, error)
	Cancel(ctx context.Context, providerIntentID string, idempotencyKey string) (ProviderIntent, error)
	Refund(ctx context.Context, providerIntentID string, amount money.Money, reason, idempotencyKey string) (ProviderRefund, error)
	SaveMethod(ctx context.Context, req SaveMethodRequest) (ProviderMethod, error)
	DeleteMethod(ctx context.Context, providerMethodID string) error
	WebhookVerifier() webhook.Verifier
	ParseWebhook(event *webhook.InboundEvent) (WebhookUpdate, error)
}

// Manager coordinates payment drivers, durable SQL state, and verified inbound
// webhook updates.
type Manager struct {
	db      *sql.DB
	dialect jobs.Dialect
	now     func() time.Time
	logger  *slog.Logger
	onEvent func(ctx context.Context, ev Event)

	mu      sync.RWMutex
	drivers map[string]Driver
}

// ManagerOption configures NewManager.
type ManagerOption func(*Manager)

// WithClock overrides the clock used for timestamps.
func WithClock(now func() time.Time) ManagerOption {
	return func(m *Manager) { m.now = now }
}

// WithLogger sets the logger for payment warnings and webhook audit logs.
func WithLogger(l *slog.Logger) ManagerOption {
	return func(m *Manager) {
		if l != nil {
			m.logger = l
		}
	}
}

// WithOnEvent registers a callback invoked after intent or refund state changes.
func WithOnEvent(fn func(ctx context.Context, ev Event)) ManagerOption {
	return func(m *Manager) { m.onEvent = fn }
}

// NewManager creates a payment Manager backed by db. Call Migrate once before
// processing payments and register one or more Drivers with RegisterDriver.
func NewManager(db *sql.DB, dialect jobs.Dialect, opts ...ManagerOption) (*Manager, error) {
	if db == nil {
		return nil, errors.New("payments: Manager requires a non-nil *sql.DB")
	}
	m := &Manager{
		db:      db,
		dialect: dialect,
		logger:  slog.Default(),
		drivers: make(map[string]Driver),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

// RegisterDriver registers d under d.Name().
func (m *Manager) RegisterDriver(d Driver) error {
	if d == nil || strings.TrimSpace(d.Name()) == "" {
		return errors.New("payments: driver must be non-nil with a non-empty Name")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drivers[d.Name()] = d
	return nil
}

func (m *Manager) driver(name string) (Driver, error) {
	m.mu.RLock()
	d, ok := m.drivers[name]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDriver, name)
	}
	return d, nil
}

func (m *Manager) clock() time.Time {
	if m.now != nil {
		return m.now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) emit(ctx context.Context, ev Event) {
	if m.onEvent != nil {
		m.onEvent(ctx, ev)
	}
}

// CreateIntent creates a payment intent with the named driver and persists it.
// If req.IdempotencyKey matches an existing intent for the same provider and
// parameters, the existing intent is returned without creating a duplicate.
func (m *Manager) CreateIntent(ctx context.Context, driverName string, req CreateIntentRequest) (*Intent, error) {
	d, err := m.driver(driverName)
	if err != nil {
		return nil, err
	}
	if req.Amount.Amount <= 0 {
		return nil, fmt.Errorf("%w: amount must be positive", ErrInvalidAmount)
	}
	if strings.TrimSpace(req.Amount.Currency) == "" {
		return nil, fmt.Errorf("%w: currency is required", ErrInvalidAmount)
	}
	if req.CaptureMode == "" {
		req.CaptureMode = CaptureAutomatic
	}
	if req.CaptureMode != CaptureAutomatic && req.CaptureMode != CaptureManual {
		return nil, fmt.Errorf("%w: invalid capture mode %q", ErrInvalidState, req.CaptureMode)
	}
	req.Amount.Currency = strings.ToUpper(strings.TrimSpace(req.Amount.Currency))

	if req.IdempotencyKey != "" {
		existing, err := m.getIntentByIdempotencyKey(ctx, driverName, req.IdempotencyKey)
		if err == nil {
			if existing.Amount != req.Amount || existing.CustomerID != req.CustomerID ||
				existing.Reference != req.Reference || existing.CaptureMode != req.CaptureMode {
				return nil, ErrIdempotencyConflict
			}
			return existing, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	} else {
		req.IdempotencyKey = newID("idem")
	}

	providerMethodID := ""
	if req.MethodID != "" {
		if saved, err := m.getMethod(ctx, req.MethodID); err == nil {
			if saved.Provider != driverName {
				return nil, fmt.Errorf("%w: saved method belongs to %q, not %q", ErrInvalidState, saved.Provider, driverName)
			}
			providerMethodID = saved.ProviderMethodID
		} else if errors.Is(err, ErrNotFound) {
			providerMethodID = req.MethodID
		} else {
			return nil, err
		}
	}

	pi, err := d.CreateIntent(ctx, req, providerMethodID)
	if err != nil {
		return nil, err
	}
	if pi.Status == "" {
		pi.Status = StatusPending
	}

	now := m.clock()
	intent := &Intent{
		ID:             newID("pi"),
		Provider:       driverName,
		ProviderID:     pi.ProviderID,
		IdempotencyKey: req.IdempotencyKey,
		CustomerID:     req.CustomerID,
		Reference:      req.Reference,
		Amount:         req.Amount,
		CapturedAmount: money.New(pi.CapturedAmount, req.Amount.Currency),
		RefundedAmount: money.New(0, req.Amount.Currency),
		CaptureMode:    req.CaptureMode,
		Status:         pi.Status,
		ClientSecret:   pi.ClientSecret,
		RedirectURL:    pi.RedirectURL,
		MethodID:       req.MethodID,
		Description:    req.Description,
		FailureCode:    pi.FailureCode,
		FailureMessage: pi.FailureMessage,
		Metadata:       cloneMap(req.Metadata),
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	if err := m.insertIntent(ctx, intent); err != nil {
		if isUniqueViolation(err) {
			if existing, lookupErr := m.getIntentByIdempotencyKey(ctx, driverName, req.IdempotencyKey); lookupErr == nil {
				return existing, nil
			}
		}
		return nil, err
	}

	m.emit(ctx, Event{Type: "intent.created", Intent: cloneIntent(intent)})
	return intent, nil
}

// GetIntent returns the stored intent by its local ID.
func (m *Manager) GetIntent(ctx context.Context, id string) (*Intent, error) {
	return m.queryOneIntent(ctx, `SELECT `+intentColumns+` FROM tjo_payment_intents WHERE id = ?`, id)
}

// GetIntentByProviderID returns the stored intent by provider name and provider intent ID.
func (m *Manager) GetIntentByProviderID(ctx context.Context, provider, providerID string) (*Intent, error) {
	return m.queryOneIntent(ctx, `SELECT `+intentColumns+` FROM tjo_payment_intents WHERE provider = ? AND provider_id = ?`, provider, providerID)
}

// ListIntentsByCustomer returns recent intents for customerID, newest first.
func (m *Manager) ListIntentsByCustomer(ctx context.Context, customerID string, limit int) ([]Intent, error) {
	if limit <= 0 {
		limit = 50
	}
	return m.queryManyIntents(ctx,
		`SELECT `+intentColumns+` FROM tjo_payment_intents WHERE customer_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		customerID, limit)
}

// ListIntentsByReference returns intents matching an application reference
// (such as an order ID or team slug), newest first.
func (m *Manager) ListIntentsByReference(ctx context.Context, reference string) ([]Intent, error) {
	return m.queryManyIntents(ctx,
		`SELECT `+intentColumns+` FROM tjo_payment_intents WHERE reference = ? ORDER BY created_at DESC, id DESC`,
		reference)
}

// Capture captures an authorized manual-capture intent. Pass amount == nil to
// capture the full authorized amount, or a positive amount <= intent.Amount for
// partial capture.
func (m *Manager) Capture(ctx context.Context, intentID string, amount *money.Money) (*Intent, error) {
	intent, err := m.GetIntent(ctx, intentID)
	if err != nil {
		return nil, err
	}
	if intent.Status != StatusAuthorized {
		return nil, fmt.Errorf("%w: cannot capture intent in status %q", ErrInvalidState, intent.Status)
	}
	captureAmt := intent.Amount
	if amount != nil {
		if amount.Currency != intent.Amount.Currency {
			return nil, fmt.Errorf("%w: %s and %s", money.ErrCurrencyMismatch, intent.Amount.Currency, amount.Currency)
		}
		if amount.Amount <= 0 || amount.Amount > intent.Amount.Amount {
			return nil, fmt.Errorf("%w: capture %d outside (0, %d]", ErrInvalidAmount, amount.Amount, intent.Amount.Amount)
		}
		captureAmt = *amount
	}

	d, err := m.driver(intent.Provider)
	if err != nil {
		return nil, err
	}
	idemKey := fmt.Sprintf("cap-%s-%d", intent.ID, captureAmt.Amount)
	pi, err := d.Capture(ctx, intent.ProviderID, &captureAmt, idemKey)
	if err != nil {
		return nil, err
	}

	captured := pi.CapturedAmount
	if captured <= 0 {
		captured = captureAmt.Amount
	}
	status := pi.Status
	if status == "" {
		status = StatusSucceeded
	}

	now := m.clock()
	res, err := m.db.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET status = ?, captured_amount = ?, failure_code = ?, failure_message = ?, updated_at = ?
		WHERE id = ? AND status = ?`),
		string(status), captured, pi.FailureCode, pi.FailureMessage, now, intent.ID, string(StatusAuthorized),
	)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return m.GetIntent(ctx, intent.ID)
	}

	updated, err := m.GetIntent(ctx, intent.ID)
	if err != nil {
		return nil, err
	}
	m.emit(ctx, Event{Type: "intent.updated", Intent: cloneIntent(updated)})
	return updated, nil
}

// Cancel cancels an uncaptured payment intent.
func (m *Manager) Cancel(ctx context.Context, intentID string) (*Intent, error) {
	intent, err := m.GetIntent(ctx, intentID)
	if err != nil {
		return nil, err
	}
	if intent.Status == StatusCanceled {
		return intent, nil
	}
	if intent.Status == StatusSucceeded {
		return nil, fmt.Errorf("%w: cannot cancel succeeded intent; use Refund", ErrInvalidState)
	}

	d, err := m.driver(intent.Provider)
	if err != nil {
		return nil, err
	}
	if _, err := d.Cancel(ctx, intent.ProviderID, "cancel-"+intent.ID); err != nil {
		return nil, err
	}

	now := m.clock()
	res, err := m.db.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET status = ?, updated_at = ?
		WHERE id = ? AND status <> ?`),
		string(StatusCanceled), now, intent.ID, string(StatusSucceeded),
	)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("%w: intent already succeeded before cancel completed", ErrInvalidState)
	}

	updated, err := m.GetIntent(ctx, intent.ID)
	if err != nil {
		return nil, err
	}
	m.emit(ctx, Event{Type: "intent.updated", Intent: cloneIntent(updated)})
	return updated, nil
}

// Refund issues a full or partial refund against a succeeded intent. The refund
// amount is atomically reserved in SQL before calling the provider so concurrent
// partial refunds can never exceed CapturedAmount.
func (m *Manager) Refund(ctx context.Context, intentID string, req RefundRequest) (*Refund, error) {
	intent, err := m.GetIntent(ctx, intentID)
	if err != nil {
		return nil, err
	}
	if intent.Status != StatusSucceeded {
		return nil, fmt.Errorf("%w: cannot refund intent in status %q", ErrInvalidState, intent.Status)
	}

	if req.IdempotencyKey != "" {
		existing, err := m.getRefundByIdempotencyKey(ctx, intent.ID, req.IdempotencyKey)
		if err == nil {
			if req.Amount != nil && existing.Amount != *req.Amount {
				return nil, ErrIdempotencyConflict
			}
			return existing, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	} else {
		req.IdempotencyKey = newID("refidem")
	}

	refundAmt := money.New(intent.CapturedAmount.Amount-intent.RefundedAmount.Amount, intent.Amount.Currency)
	if req.Amount != nil {
		if req.Amount.Currency != intent.Amount.Currency {
			return nil, fmt.Errorf("%w: %s and %s", money.ErrCurrencyMismatch, intent.Amount.Currency, req.Amount.Currency)
		}
		if req.Amount.Amount <= 0 {
			return nil, fmt.Errorf("%w: refund amount must be positive", ErrInvalidAmount)
		}
		refundAmt = *req.Amount
	}
	if refundAmt.Amount <= 0 {
		return nil, fmt.Errorf("%w: nothing remaining to refund", ErrRefundExceedsCaptured)
	}

	d, err := m.driver(intent.Provider)
	if err != nil {
		return nil, err
	}

	now := m.clock()
	refund := &Refund{
		ID:             newID("re"),
		IntentID:       intent.ID,
		Provider:       intent.Provider,
		IdempotencyKey: req.IdempotencyKey,
		Amount:         refundAmt,
		Reason:         req.Reason,
		Status:         RefundStatusPending,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	// Atomically reserve the refund amount so concurrent partial refunds cannot
	// exceed captured_amount.
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET refunded_amount = refunded_amount + ?, updated_at = ?
		WHERE id = ? AND status = ? AND refunded_amount + ? <= captured_amount`),
		refundAmt.Amount, now, intent.ID, string(StatusSucceeded), refundAmt.Amount,
	)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		_ = tx.Rollback()
		return nil, ErrRefundExceedsCaptured
	}
	_, err = tx.ExecContext(ctx, m.rebind(`
		INSERT INTO tjo_payment_refunds
			(id, intent_id, provider, provider_refund_id, idempotency_key, amount, currency, reason, status, failure_message, created_at, updated_at)
		VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, '', ?, ?)`),
		refund.ID, refund.IntentID, refund.Provider, refund.IdempotencyKey,
		refund.Amount.Amount, refund.Amount.Currency, refund.Reason, string(refund.Status),
		refund.CreatedAt, refund.UpdatedAt,
	)
	if err != nil {
		_ = tx.Rollback()
		if isUniqueViolation(err) {
			if existing, lookupErr := m.getRefundByIdempotencyKey(ctx, intent.ID, req.IdempotencyKey); lookupErr == nil {
				return existing, nil
			}
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	// Call the provider outside the SQL transaction so DB connections are never
	// held across network round-trips.
	pr, err := d.Refund(ctx, intent.ProviderID, refundAmt, req.Reason, req.IdempotencyKey)
	if err != nil {
		// Release the reservation on provider error.
		m.releaseFailedRefund(ctx, refund, err.Error())
		return nil, err
	}

	finalStatus := pr.Status
	if finalStatus == "" {
		finalStatus = RefundStatusSucceeded
	}
	updatedAt := m.clock()
	refund.ProviderRefundID = pr.ProviderRefundID
	refund.Status = finalStatus
	refund.FailureMessage = pr.FailureMessage
	refund.UpdatedAt = updatedAt

	if finalStatus == RefundStatusFailed || finalStatus == RefundStatusCanceled {
		m.releaseFailedRefund(ctx, refund, pr.FailureMessage)
	} else {
		_, err = m.db.ExecContext(ctx, m.rebind(`
			UPDATE tjo_payment_refunds
			SET provider_refund_id = ?, status = ?, failure_message = ?, updated_at = ?
			WHERE id = ?`),
			nullString(refund.ProviderRefundID), string(refund.Status), refund.FailureMessage, refund.UpdatedAt, refund.ID,
		)
		if err != nil {
			if isUniqueViolation(err) && refund.ProviderRefundID != "" {
				// A provider webhook already recorded this provider_refund_id while
				// the HTTP call was returning; drop our placeholder row and return
				// the webhook-recorded refund without double-counting.
				_, _ = m.db.ExecContext(ctx, m.rebind(`DELETE FROM tjo_payment_refunds WHERE id = ?`), refund.ID)
				if existing, lookupErr := m.getRefundByProviderID(ctx, intent.Provider, refund.ProviderRefundID); lookupErr == nil {
					return existing, nil
				}
			}
			return nil, err
		}
	}

	latestIntent, _ := m.GetIntent(ctx, intent.ID)
	m.emit(ctx, Event{Type: "refund.created", Intent: latestIntent, Refund: cloneRefund(refund)})
	return refund, nil
}

func (m *Manager) releaseFailedRefund(ctx context.Context, refund *Refund, reason string) {
	now := m.clock()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	_, _ = tx.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET refunded_amount = CASE WHEN refunded_amount >= ? THEN refunded_amount - ? ELSE 0 END,
		    updated_at = ?
		WHERE id = ?`),
		refund.Amount.Amount, refund.Amount.Amount, now, refund.IntentID,
	)
	_, _ = tx.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_refunds
		SET provider_refund_id = ?, status = ?, failure_message = ?, updated_at = ?
		WHERE id = ?`),
		nullString(refund.ProviderRefundID), string(RefundStatusFailed), reason, now, refund.ID,
	)
	_ = tx.Commit()
}

// ListRefunds returns all refunds recorded for intentID, oldest first.
func (m *Manager) ListRefunds(ctx context.Context, intentID string) ([]Refund, error) {
	rows, err := m.db.QueryContext(ctx, m.rebind(`
		SELECT id, intent_id, provider, provider_refund_id, idempotency_key, amount, currency, reason, status, failure_message, created_at, updated_at
		FROM tjo_payment_refunds
		WHERE intent_id = ?
		ORDER BY created_at ASC, id ASC`), intentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Refund
	for rows.Next() {
		r, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// SaveMethod attaches or records a reusable payment method for a customer.
func (m *Manager) SaveMethod(ctx context.Context, driverName string, req SaveMethodRequest) (*SavedMethod, error) {
	d, err := m.driver(driverName)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.CustomerID) == "" {
		return nil, errors.New("payments: SaveMethod requires CustomerID")
	}
	pm, err := d.SaveMethod(ctx, req)
	if err != nil {
		return nil, err
	}
	now := m.clock()
	saved := &SavedMethod{
		ID:               newID("pm"),
		Provider:         driverName,
		ProviderMethodID: pm.ProviderMethodID,
		CustomerID:       req.CustomerID,
		Type:             pm.Type,
		Brand:            pm.Brand,
		Last4:            pm.Last4,
		ExpMonth:         pm.ExpMonth,
		ExpYear:          pm.ExpYear,
		CreatedAt:        now,
	}
	_, err = m.db.ExecContext(ctx, m.rebind(`
		INSERT INTO tjo_payment_methods
			(id, provider, provider_method_id, customer_id, type, brand, last4, exp_month, exp_year, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		saved.ID, saved.Provider, saved.ProviderMethodID, saved.CustomerID,
		saved.Type, saved.Brand, saved.Last4, saved.ExpMonth, saved.ExpYear, saved.CreatedAt,
	)
	if err != nil {
		if isUniqueViolation(err) {
			if existing, lookupErr := m.getMethodByProviderID(ctx, driverName, saved.ProviderMethodID); lookupErr == nil {
				if existing.CustomerID != req.CustomerID {
					return nil, fmt.Errorf("%w: payment method already belongs to another customer", ErrInvalidState)
				}
				return existing, nil
			}
		}
		return nil, err
	}
	return saved, nil
}

// ListMethods returns saved payment methods for customerID, newest first.
func (m *Manager) ListMethods(ctx context.Context, customerID string) ([]SavedMethod, error) {
	rows, err := m.db.QueryContext(ctx, m.rebind(`
		SELECT id, provider, provider_method_id, customer_id, type, brand, last4, exp_month, exp_year, created_at
		FROM tjo_payment_methods
		WHERE customer_id = ?
		ORDER BY created_at DESC, id DESC`), customerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SavedMethod
	for rows.Next() {
		var sm SavedMethod
		if err := rows.Scan(&sm.ID, &sm.Provider, &sm.ProviderMethodID, &sm.CustomerID,
			&sm.Type, &sm.Brand, &sm.Last4, &sm.ExpMonth, &sm.ExpYear, &sm.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

// DeleteMethod detaches a saved payment method at the provider and removes it locally.
func (m *Manager) DeleteMethod(ctx context.Context, id string) error {
	sm, err := m.getMethod(ctx, id)
	if err != nil {
		return err
	}
	d, err := m.driver(sm.Provider)
	if err != nil {
		return err
	}
	if err := d.DeleteMethod(ctx, sm.ProviderMethodID); err != nil {
		return err
	}
	_, err = m.db.ExecContext(ctx, m.rebind(`DELETE FROM tjo_payment_methods WHERE id = ?`), id)
	return err
}

// WebhookHandler registers driverName on inbound and returns an http.Handler
// that verifies signatures, deduplicates events, and dispatches background updates.
func (m *Manager) WebhookHandler(driverName string, inbound *webhook.Inbound, opts ...webhook.ProviderOption) (http.Handler, error) {
	if inbound == nil {
		return nil, errors.New("payments: WebhookHandler requires a non-nil *webhook.Inbound")
	}
	d, err := m.driver(driverName)
	if err != nil {
		return nil, err
	}
	verifier := d.WebhookVerifier()
	if verifier == nil {
		return nil, fmt.Errorf("payments: driver %q has no webhook verifier configured", driverName)
	}
	return inbound.Handler(driverName, verifier, func(ctx context.Context, ev *webhook.InboundEvent) error {
		return m.ApplyWebhook(ctx, driverName, ev)
	}, opts...)
}

// ApplyWebhook parses a verified inbound webhook event with driverName and
// applies monotonic state and refund updates to the local payment tables.
func (m *Manager) ApplyWebhook(ctx context.Context, driverName string, ev *webhook.InboundEvent) error {
	d, err := m.driver(driverName)
	if err != nil {
		return err
	}
	upd, err := d.ParseWebhook(ev)
	if errors.Is(err, ErrWebhookIgnored) {
		return nil
	}
	if err != nil {
		return err
	}
	if upd.ProviderIntentID == "" {
		return nil
	}

	intent, err := m.GetIntentByProviderID(ctx, driverName, upd.ProviderIntentID)
	if errors.Is(err, ErrNotFound) {
		m.logger.Warn("payments: webhook for unknown intent ignored",
			"provider", driverName, "provider_intent_id", upd.ProviderIntentID, "event_type", ev.EventType)
		return nil
	}
	if err != nil {
		return err
	}

	now := m.clock()
	nextStatus := intent.Status
	nextCaptured := intent.CapturedAmount.Amount
	nextFailCode := intent.FailureCode
	nextFailMsg := intent.FailureMessage
	changedIntent := false

	// Monotonic status transition: never downgrade a terminal intent (succeeded
	// or canceled) when an earlier webhook arrives out of order.
	if upd.Status != "" && !intent.Status.IsTerminal() && upd.Status != intent.Status {
		nextStatus = upd.Status
		if upd.Status == StatusSucceeded || upd.Status == StatusAuthorized {
			nextFailCode = ""
			nextFailMsg = ""
		} else if upd.Status == StatusFailed {
			nextFailCode = upd.FailureCode
			nextFailMsg = upd.FailureMessage
		}
		changedIntent = true
	}

	if upd.CapturedAmount != nil && *upd.CapturedAmount > nextCaptured {
		nextCaptured = *upd.CapturedAmount
		changedIntent = true
	} else if nextStatus == StatusSucceeded && nextCaptured == 0 {
		nextCaptured = intent.Amount.Amount
		changedIntent = true
	}

	var (
		updatedRefund *Refund
		refundDelta   int64
		refundFloor   int64
	)
	if upd.ProviderRefundID != "" {
		existing, rErr := m.getRefundByProviderID(ctx, driverName, upd.ProviderRefundID)
		if errors.Is(rErr, ErrNotFound) {
			refStatus := upd.RefundStatus
			if refStatus == "" {
				refStatus = RefundStatusSucceeded
			}
			refAmt := upd.RefundAmount
			if refAmt <= 0 && upd.TotalRefundedAmount != nil && *upd.TotalRefundedAmount > intent.RefundedAmount.Amount {
				refAmt = *upd.TotalRefundedAmount - intent.RefundedAmount.Amount
			}
			rec := &Refund{
				ID:               newID("re"),
				IntentID:         intent.ID,
				Provider:         driverName,
				ProviderRefundID: upd.ProviderRefundID,
				IdempotencyKey:   "wh-" + upd.ProviderRefundID,
				Amount:           money.New(refAmt, intent.Amount.Currency),
				Status:           refStatus,
				FailureMessage:   upd.RefundFailureMsg,
				CreatedAt:        now,
				UpdatedAt:        now,
			}
			_, insErr := m.db.ExecContext(ctx, m.rebind(`
				INSERT INTO tjo_payment_refunds
					(id, intent_id, provider, provider_refund_id, idempotency_key, amount, currency, reason, status, failure_message, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)`),
				rec.ID, rec.IntentID, rec.Provider, nullString(rec.ProviderRefundID), rec.IdempotencyKey,
				rec.Amount.Amount, rec.Amount.Currency, string(rec.Status), rec.FailureMessage,
				rec.CreatedAt, rec.UpdatedAt,
			)
			if insErr == nil {
				updatedRefund = rec
				if upd.TotalRefundedAmount == nil && refStatus != RefundStatusFailed && refStatus != RefundStatusCanceled {
					refundDelta += refAmt
					changedIntent = true
				}
			} else if !isUniqueViolation(insErr) {
				return insErr
			}
		} else if rErr == nil {
			refStatus := upd.RefundStatus
			if refStatus != "" && existing.Status != refStatus && existing.Status != RefundStatusSucceeded {
				res, err := m.db.ExecContext(ctx, m.rebind(`
					UPDATE tjo_payment_refunds
					SET status = ?, failure_message = ?, updated_at = ?
					WHERE id = ? AND status = ?`),
					string(refStatus), upd.RefundFailureMsg, now, existing.ID, string(existing.Status),
				)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					if (refStatus == RefundStatusFailed || refStatus == RefundStatusCanceled) && existing.Status == RefundStatusPending {
						refundDelta -= existing.Amount.Amount
						changedIntent = true
					}
					existing.Status = refStatus
					existing.FailureMessage = upd.RefundFailureMsg
					existing.UpdatedAt = now
					updatedRefund = existing
				}
			}
		} else {
			return rErr
		}
	}

	if upd.TotalRefundedAmount != nil && *upd.TotalRefundedAmount > intent.RefundedAmount.Amount {
		refundFloor = *upd.TotalRefundedAmount
		changedIntent = true
	}

	if changedIntent {
		// Apply monotonic SQL updates directly against current row values so a
		// concurrent Refund reservation or terminal status transition can never
		// be clobbered by a stale read. failure_code/failure_message appear
		// before status so MySQL/MariaDB evaluate the CASE against the pre-update
		// status column.
		_, err = m.db.ExecContext(ctx, m.rebind(`
			UPDATE tjo_payment_intents
			SET failure_code = CASE WHEN status IN ('succeeded', 'canceled') THEN failure_code ELSE ? END,
			    failure_message = CASE WHEN status IN ('succeeded', 'canceled') THEN failure_message ELSE ? END,
			    status = CASE WHEN status IN ('succeeded', 'canceled') THEN status ELSE ? END,
			    captured_amount = CASE WHEN ? > captured_amount THEN ? ELSE captured_amount END,
			    refunded_amount = CASE
			        WHEN refunded_amount + ? < 0 THEN 0
			        WHEN ? > refunded_amount + ? THEN ?
			        ELSE refunded_amount + ?
			    END,
			    updated_at = ?
			WHERE id = ?`),
			nextFailCode, nextFailMsg, string(nextStatus),
			nextCaptured, nextCaptured,
			refundDelta, refundFloor, refundDelta, refundFloor, refundDelta,
			now, intent.ID,
		)
		if err != nil {
			return err
		}
	}

	latest, err := m.GetIntent(ctx, intent.ID)
	if err != nil {
		return err
	}
	if changedIntent {
		m.emit(ctx, Event{Type: "intent.updated", Intent: cloneIntent(latest), Refund: cloneRefund(updatedRefund)})
	} else if updatedRefund != nil {
		m.emit(ctx, Event{Type: "refund.updated", Intent: cloneIntent(latest), Refund: cloneRefund(updatedRefund)})
	}
	return nil
}

func newID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneIntent(in *Intent) *Intent {
	if in == nil {
		return nil
	}
	cp := *in
	cp.Metadata = cloneMap(in.Metadata)
	return &cp
}

func cloneRefund(in *Refund) *Refund {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

func encodeMetadata(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodeMetadata(raw string) map[string]string {
	if raw == "" || raw == "{}" {
		return nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

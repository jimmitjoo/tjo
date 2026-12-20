// Package payments provides a provider-neutral payment workflow (intents,
// confirmation, reconciliation, capture, cancel, full and partial refunds,
// saved payment methods, and verified inbound webhooks) backed by the
// application's SQL database.
//
// It is an opt-in package: applications that do not import it do not link it.
package payments

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	StatusFailed         Status = "failed"
	StatusAuthorized     Status = "authorized"
	StatusSucceeded      Status = "succeeded"
	StatusCanceled       Status = "canceled"
)

// IsTerminal reports whether s is a final intent status that late out-of-order
// webhooks must not overwrite.
func (s Status) IsTerminal() bool {
	return s == StatusSucceeded || s == StatusCanceled
}

// statusRank imposes a strict forward progression on intent states so a late
// out-of-order webhook (for example requires_action arriving after authorized)
// can never move an intent backwards.
func statusRank(s Status) int {
	switch s {
	case StatusPending:
		return 1
	case StatusRequiresAction:
		return 2
	case StatusFailed:
		return 3
	case StatusAuthorized:
		return 4
	case StatusSucceeded, StatusCanceled:
		return 5
	default:
		return 0
	}
}

func canAdvanceStatus(current, next Status) bool {
	if next == "" || current == next || current.IsTerminal() {
		return false
	}
	return statusRank(next) > statusRank(current)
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

// PermanentError may be implemented by provider errors (for example HTTP 4xx
// validation or card errors, excluding 408/429) to signal that the provider
// definitely rejected the request and did not execute it.
type PermanentError interface {
	error
	Permanent() bool
}

func isPermanentProviderError(err error) bool {
	var pe PermanentError
	return errors.As(err, &pe) && pe.Permanent()
}

// confirmedAbsentError is an internal marker for providers (such as Swish
// after RP09/RF09 + GET /api/v1/refunds/{uuid} == 404) that have positively
// verified via a read API that no refund resource exists for any attempted
// provider instruction UUID, making reservation release safe even on retries.
type confirmedAbsentError interface {
	error
	ConfirmedNotCreated() bool
}

func isConfirmedNotCreatedError(err error) bool {
	var ca confirmedAbsentError
	return errors.As(err, &ca) && ca.ConfirmedNotCreated()
}

var (
	// ErrNotFound is returned when an intent, refund, or saved payment method
	// does not exist in the database.
	ErrNotFound = errors.New("payments: not found")

	// ErrUnknownDriver is returned when referencing a provider name that was
	// not registered on Manager.
	ErrUnknownDriver = errors.New("payments: unknown driver")

	// ErrInvalidState is returned when an operation (such as Confirm, Capture,
	// Cancel, or Refund) is not valid for the intent's current status.
	ErrInvalidState = errors.New("payments: invalid state transition")

	// ErrInvalidAmount is returned when an amount is non-positive or exceeds
	// the allowed maximum (such as capturing more than authorized).
	ErrInvalidAmount = errors.New("payments: invalid amount")

	// ErrRefundExceedsCaptured is returned when a refund would exceed the
	// captured amount remaining on the intent.
	ErrRefundExceedsCaptured = errors.New("payments: refund exceeds captured amount")

	// ErrRefundFailed is returned when retrying a Refund with an idempotency
	// key whose previous attempt failed permanently.
	ErrRefundFailed = errors.New("payments: refund permanently failed")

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

// LineItem describes one optional order line passed to providers that itemize
// checkout sessions (such as Klarna Payments).
type LineItem struct {
	Name           string
	Quantity       int64
	UnitPrice      money.Money
	TaxRateBP      int64       // VAT rate in basis points (e.g. 2500 for 25%)
	TaxAmount      money.Money // exact VAT amount for this line (e.g. from tax.Calculate)
	DiscountAmount money.Money // optional line-level discount amount (positive minor units)
	Total          money.Money
}

// Intent is the durable local representation of a provider payment intent.
type Intent struct {
	ID                string
	Provider          string
	ProviderID        string
	ProviderReference string // provider settlement/bank reference (e.g. Swish paymentReference)
	IdempotencyKey    string
	CustomerID        string
	Reference         string // application-defined order, invoice, or team ID
	Amount            money.Money
	CapturedAmount    money.Money
	RefundedAmount    money.Money
	CaptureMode       CaptureMode
	Status            Status
	ClientSecret      string // frontend token (Stripe client_secret, Klarna client_token, Swish token)
	RedirectURL       string // optional redirect URL for hosted/3DS flows
	MethodID          string // optional saved payment method ID
	Description       string
	FailureCode       string
	FailureMessage    string
	Metadata          map[string]string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	confirmAttempted  bool
}

// refundAttempt records one provider-side refund instruction attempt (such as
// a single-use Swish instructionUUID and the UTC time it was sent).
type refundAttempt struct {
	ID string `json:"id"`
	At int64  `json:"at"` // Unix nanoseconds UTC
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
	providerAttempts []refundAttempt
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
	Type           string // "intent.created", "intent.updated", "refund.created", "refund.updated"
	PreviousStatus Status // populated on "intent.updated"
	Intent         *Intent
	Refund         *Refund
}

// SetupFutureUsage values accepted by CreateIntentRequest.SetupFutureUsage.
const (
	SetupFutureUsageOffSession = "off_session"
	SetupFutureUsageOnSession  = "on_session"
)

// CreateCustomerRequest configures Manager.CreateCustomer.
type CreateCustomerRequest struct {
	Email          string
	Name           string
	Reference      string
	IdempotencyKey string
	Metadata       map[string]string
}

// CustomerDriver is an optional Driver capability for providers that create
// customer objects (such as Stripe Customers for saved payment methods and
// off-session renewals).
type CustomerDriver interface {
	CreateCustomer(ctx context.Context, req CreateCustomerRequest) (string, error)
}

// CreateIntentRequest configures Manager.CreateIntent.
type CreateIntentRequest struct {
	Amount           money.Money
	CaptureMode      CaptureMode // defaults to CaptureAutomatic
	CustomerID       string
	PayerPhone       string // optional payer phone number in E.164 / Swish format (e.g. "46701234567")
	Reference        string
	Description      string
	MethodID         string // optional local SavedMethod.ID or provider method ID
	SetupFutureUsage string // optional: SetupFutureUsageOffSession or SetupFutureUsageOnSession
	OffSession       bool   // when true, confirms immediately off-session using CustomerID + MethodID
	IdempotencyKey   string
	ReturnURL        string
	Lines            []LineItem
	Metadata         map[string]string
}

// ConfirmRequest configures Manager.Confirm (for example, confirming a Stripe
// PaymentIntent server-side or placing a Klarna order with an authorization token).
// When called through Manager.Confirm, zero-valued Amount, CaptureMode,
// Reference, Description, and missing Metadata keys are automatically inherited
// from the stored Intent.
type ConfirmRequest struct {
	MethodID           string // optional local SavedMethod.ID or provider method ID
	AuthorizationToken string // e.g. Klarna Payments authorization_token
	ReturnURL          string
	OffSession         bool // when true, confirms off-session (e.g. Stripe off_session=true)
	IdempotencyKey     string
	Amount             money.Money
	CaptureMode        CaptureMode
	Reference          string
	Description        string
	Lines              []LineItem
	Metadata           map[string]string
}

// intentAwareCanceler is an optional Driver capability for providers whose
// unconfirmed intents exist only as checkout sessions (such as Klarna Payments)
// and have no remote order to cancel before Confirm.
type intentAwareCanceler interface {
	CancelIntent(ctx context.Context, intent *Intent, idempotencyKey string) (ProviderIntent, error)
}

// intentAwareFetcher is an optional Driver capability for providers that need
// the local Intent state (for example Klarna checking GET /payments/v1/sessions
// before an order_id exists in ProviderReference).
type intentAwareFetcher interface {
	FetchIntentState(ctx context.Context, intent *Intent) (ProviderIntent, error)
}

// PendingIntentFinder is an optional read-only Driver capability used by
// Manager.Reconcile to resolve an off-session pending:<id> placeholder whose
// initial CreateIntent call failed with an ambiguous error (429, 5xx, timeout).
// Implementations MUST be strictly read-only (never create or charge an intent)
// and set confirmedAbsent=true only when the provider exhaustively confirms no
// matching intent exists.
type PendingIntentFinder interface {
	FindPendingIntent(ctx context.Context, intent *Intent) (pi *ProviderIntent, confirmedAbsent bool, err error)
}

// DriverUnwrapper may be implemented by Driver decorators (such as logging or
// metrics wrappers) so Manager can discover optional capabilities
// (CustomerDriver, PendingIntentFinder, and internal provider hooks) on the
// underlying driver.
type DriverUnwrapper interface {
	Unwrap() Driver
}

func unwrapDriver[T any](d Driver) (T, bool) {
	const maxUnwrapDepth = 16
	var zero T
	cur := d
	for i := 0; i < maxUnwrapDepth && cur != nil; i++ {
		if target, ok := cur.(T); ok {
			return target, true
		}
		u, ok := cur.(DriverUnwrapper)
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	return zero, false
}

// trackedRefundDriver is an optional Driver capability for providers with
// single-use refund instruction UUIDs (such as Swish) so Manager persists every
// attempted UUID and enforces a settle window before advancing generations or
// confirming absence.
// refundSettleWindowReleasePrefix marks refunds failed solely because our local
// settle window elapsed with 404 for every attempted single-use UUID (as opposed
// to a provider-confirmed rejection). Only rows carrying this prefix may later
// transition failed -> succeeded when a per-refund, provider-verified success
// callback arrives for one of their recorded provider_attempts.
const refundSettleWindowReleasePrefix = "settle_window_released: "

type trackedRefundDriver interface {
	RefundTracked(
		ctx context.Context,
		intent *Intent,
		refund *Refund,
		providerIdemKey string,
		clock func() time.Time,
		recordAttempt func(uuid string, at time.Time) error,
	) (ProviderRefund, error)
	ReconcilePendingRefund(
		ctx context.Context,
		intent *Intent,
		refund *Refund,
		now time.Time,
	) (pr *ProviderRefund, confirmedAbsent bool, err error)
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
	ProviderID            string
	ProviderReference     string // optional provider settlement/bank reference (e.g. Swish paymentReference)
	MethodID              string // optional provider payment method ID (e.g. Stripe pm_...)
	Status                Status
	CapturedAmount        int64           // minor units captured so far (0 if not yet captured)
	RefundedAmount        *int64          // optional authoritative cumulative refunded minor units
	Refunds               []WebhookRefund // optional individual refunds reported by FetchIntent
	ClientSecret          string
	RedirectURL           string
	FailureCode           string
	FailureMessage        string
	clearConfirmAttempted bool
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

// WebhookRefund describes one refund entry reported by a webhook or FetchIntent.
type WebhookRefund struct {
	ProviderRefundID string
	LocalRefundID    string // optional local Refund.ID echoed via provider metadata
	IdempotencyKey   string // optional local Refund.IdempotencyKey echoed via provider metadata
	MetadataTracked  bool   // true when the driver attaches metadata to every locally initiated refund (disables amount-only orphan adoption)
	Status           RefundStatus
	Amount           int64
	FailureMessage   string
}

// pendingIntentPrefix marks a locally pre-reserved off-session intent row
// whose provider-side PaymentIntent ID has not yet been recorded (e.g. while
// the off-session CreateIntent HTTP call is in flight or after an ambiguous
// 5xx/timeout/409 error). A subsequent webhook carrying
// metadata[tjo_idempotency_key] adopts the row by replacing this placeholder
// with the authoritative provider_id.
const pendingIntentPrefix = "pending:"

// pendingAbsenceMinAge is the minimum age a pending:<id> off-session
// reservation must reach before Reconcile may mark it failed on confirmed
// absence or Cancel may locally cancel it without a provider PaymentIntent.
// This covers the window where a client gave up on an ambiguous 5xx/timeout
// while Stripe is still executing the request or updating its list (#236 I1).
const pendingAbsenceMinAge = 5 * time.Minute

// WebhookUpdate is the normalized payment update extracted by Driver.ParseWebhook.
type WebhookUpdate struct {
	ProviderIntentID    string
	ProviderReference   string // optional provider settlement/bank reference (e.g. Swish paymentReference / originalPaymentReference)
	IdempotencyKey      string // optional local Intent.IdempotencyKey echoed via provider metadata
	MethodID            string // optional provider payment method ID (e.g. Stripe pm_...)
	Status              Status // optional when update is refund-only
	CapturedAmount      *int64 // optional minor units captured
	FailureCode         string
	FailureMessage      string
	Refunds             []WebhookRefund // individual refunds reported in the event
	RefundsTruncated    bool            // true when Refunds is only a partial page (e.g. Stripe charge.refunded with refunds.has_more); Manager fetches the full list via FetchIntent, falling back to the embedded page with a warning if the driver does not support listing, returns a permanent error, or hits the deterministic page cap (which may under-count until Reconcile)
	TotalRefundedAmount *int64          // cumulative refunded minor units when no individual Refunds are present
}

// Driver is the contract each payment provider (Stripe, Klarna, Swish, Fake)
// implements.
type Driver interface {
	Name() string
	CreateIntent(ctx context.Context, req CreateIntentRequest, providerMethodID string) (ProviderIntent, error)
	Confirm(ctx context.Context, providerIntentID string, req ConfirmRequest) (ProviderIntent, error)
	FetchIntent(ctx context.Context, providerIntentID string) (ProviderIntent, error)
	Capture(ctx context.Context, providerIntentID string, amount *money.Money, idempotencyKey string) (ProviderIntent, error)
	Cancel(ctx context.Context, providerIntentID string, idempotencyKey string) (ProviderIntent, error)
	Refund(ctx context.Context, providerIntentID string, amount money.Money, reason, idempotencyKey string) (ProviderRefund, error)
	SaveMethod(ctx context.Context, req SaveMethodRequest) (ProviderMethod, error)
	DeleteMethod(ctx context.Context, providerMethodID string) error
	WebhookVerifier() webhook.Verifier
	ParseWebhook(ctx context.Context, event *webhook.InboundEvent) (WebhookUpdate, error)
}

// Manager coordinates payment drivers, durable SQL state, reconciliation, and
// verified inbound webhook updates.
type Manager struct {
	db                   *sql.DB
	dialect              jobs.Dialect
	now                  func() time.Time
	logger               *slog.Logger
	onEvent              func(ctx context.Context, ev Event)
	ignoreUnknownIntents bool

	mu      sync.RWMutex
	drivers map[string]Driver

	confirmMu        sync.Mutex
	inFlightConfirms map[string]int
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

// WithIgnoreUnknownIntents makes ApplyWebhook acknowledge webhooks for intents
// not stored locally (useful when multiple unrelated applications share one
// Stripe account). By default ApplyWebhook returns ErrNotFound so transient
// webhook-before-commit races are retried by webhook.Inbound.
func WithIgnoreUnknownIntents(v bool) ManagerOption {
	return func(m *Manager) { m.ignoreUnknownIntents = v }
}

// NewManager creates a payment Manager backed by db. Call Migrate once before
// processing payments and register one or more Drivers with RegisterDriver.
func NewManager(db *sql.DB, dialect jobs.Dialect, opts ...ManagerOption) (*Manager, error) {
	if db == nil {
		return nil, errors.New("payments: Manager requires a non-nil *sql.DB")
	}
	m := &Manager{
		db:               db,
		dialect:          dialect,
		logger:           slog.Default(),
		drivers:          make(map[string]Driver),
		inFlightConfirms: make(map[string]int),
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

// CreateCustomer creates a customer object at the named driver (for providers
// implementing CustomerDriver, such as Stripe) and returns its provider ID.
func (m *Manager) CreateCustomer(ctx context.Context, driverName string, req CreateCustomerRequest) (string, error) {
	d, err := m.driver(driverName)
	if err != nil {
		return "", err
	}
	cd, ok := unwrapDriver[CustomerDriver](d)
	if !ok {
		return "", fmt.Errorf("%w: driver %q does not support customer creation", ErrUnsupported, driverName)
	}
	driverReq := req
	if driverReq.IdempotencyKey != "" {
		driverReq.IdempotencyKey = "customer:" + driverReq.IdempotencyKey
	}
	return cd.CreateCustomer(ctx, driverReq)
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
	if req.SetupFutureUsage != "" && req.SetupFutureUsage != SetupFutureUsageOffSession && req.SetupFutureUsage != SetupFutureUsageOnSession {
		return nil, fmt.Errorf("%w: invalid setup_future_usage %q", ErrInvalidState, req.SetupFutureUsage)
	}
	if req.OffSession && (strings.TrimSpace(req.CustomerID) == "" || strings.TrimSpace(req.MethodID) == "") {
		return nil, fmt.Errorf("%w: off-session payment requires CustomerID and MethodID", ErrInvalidState)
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

	providerMethodID, err := m.resolveMethodID(ctx, driverName, req.MethodID)
	if err != nil {
		return nil, err
	}

	driverReq := req
	driverReq.IdempotencyKey = "create:" + req.IdempotencyKey
	if req.OffSession {
		// Off-session creates charge the customer during POST /v1/payment_intents.
		// Reserve the local intent row BEFORE the provider call (carrying a unique
		// pending:<id> placeholder and confirm_attempted=1) and echo the local
		// idempotency key in provider metadata so an ambiguous 5xx/timeout/409
		// still leaves a durable local row that a later payment_intent.succeeded
		// webhook can adopt (#236).
		now := m.clock()
		localID := newID("pi")
		placeholderPID := pendingIntentPrefix + localID
		reserved := &Intent{
			ID:               localID,
			Provider:         driverName,
			ProviderID:       placeholderPID,
			IdempotencyKey:   req.IdempotencyKey,
			CustomerID:       req.CustomerID,
			Reference:        req.Reference,
			Amount:           req.Amount,
			CapturedAmount:   money.New(0, req.Amount.Currency),
			RefundedAmount:   money.New(0, req.Amount.Currency),
			CaptureMode:      req.CaptureMode,
			Status:           StatusPending,
			MethodID:         req.MethodID,
			Description:      req.Description,
			Metadata:         cloneMap(req.Metadata),
			CreatedAt:        now,
			UpdatedAt:        now,
			confirmAttempted: true,
		}
		if err := m.insertIntent(ctx, reserved); err != nil {
			if isUniqueViolation(err) {
				if existing, lookupErr := m.getIntentByIdempotencyKey(ctx, driverName, req.IdempotencyKey); lookupErr == nil {
					if existing.Amount != req.Amount || existing.CustomerID != req.CustomerID ||
						existing.Reference != req.Reference || existing.CaptureMode != req.CaptureMode {
						return nil, ErrIdempotencyConflict
					}
					return existing, nil
				}
			}
			return nil, err
		}

		driverReq.Metadata = cloneMap(req.Metadata)
		if driverReq.Metadata == nil {
			driverReq.Metadata = make(map[string]string, 1)
		}
		if _, exists := driverReq.Metadata["tjo_idempotency_key"]; !exists {
			driverReq.Metadata["tjo_idempotency_key"] = req.IdempotencyKey
		}

		m.beginConfirm(reserved.ID)
		pi, err := d.CreateIntent(ctx, driverReq, providerMethodID)
		m.endConfirm(reserved.ID)
		if err != nil {
			if isPermanentProviderError(err) || errors.Is(err, ErrUnsupported) {
				failCtx, failCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_, _ = m.db.ExecContext(failCtx, m.rebind(`
					UPDATE tjo_payment_intents
					SET status = ?, failure_message = ?, updated_at = ?
					WHERE id = ? AND status = 'pending' AND provider_id = ?`),
					string(StatusFailed), err.Error(), m.clock(), reserved.ID, placeholderPID,
				)
				failCancel()
				return nil, err
			}
			// Ambiguous error (5xx, timeout, 429, 409 idempotency_key_in_use):
			// if a fast webhook already adopted and succeeded the reserved row
			// before the error returned, return that authoritative intent.
			// Otherwise keep the pending placeholder and return the latest row
			// alongside err so callers can stage it and webhooks or read-only
			// Reconcile can resolve it safely.
			if cur, getErr := m.GetIntent(context.WithoutCancel(ctx), reserved.ID); getErr == nil && cur != nil {
				if cur.Status == StatusSucceeded {
					return cur, nil
				}
				return cur, err
			}
			return cloneIntent(reserved), err
		}
		updated, upErr := m.completePendingOffSessionIntent(ctx, driverName, reserved, placeholderPID, req.MethodID, pi)
		if upErr != nil {
			return updated, upErr
		}
		m.emit(context.WithoutCancel(ctx), Event{Type: "intent.created", Intent: cloneIntent(updated)})
		return updated, nil
	}

	pi, err := d.CreateIntent(ctx, driverReq, providerMethodID)
	if err != nil {
		return nil, err
	}
	if pi.Status == "" {
		pi.Status = StatusPending
	}

	methodID := req.MethodID
	if methodID == "" && pi.MethodID != "" {
		methodID = pi.MethodID
	}

	now := m.clock()
	intent := &Intent{
		ID:                newID("pi"),
		Provider:          driverName,
		ProviderID:        pi.ProviderID,
		ProviderReference: pi.ProviderReference,
		IdempotencyKey:    req.IdempotencyKey,
		CustomerID:        req.CustomerID,
		Reference:         req.Reference,
		Amount:            req.Amount,
		CapturedAmount:    money.New(pi.CapturedAmount, req.Amount.Currency),
		RefundedAmount:    money.New(0, req.Amount.Currency),
		CaptureMode:       req.CaptureMode,
		Status:            pi.Status,
		ClientSecret:      pi.ClientSecret,
		RedirectURL:       pi.RedirectURL,
		MethodID:          methodID,
		Description:       req.Description,
		FailureCode:       pi.FailureCode,
		FailureMessage:    pi.FailureMessage,
		Metadata:          cloneMap(req.Metadata),
		CreatedAt:         now,
		UpdatedAt:         now,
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

func (m *Manager) completePendingOffSessionIntent(ctx context.Context, driverName string, reserved *Intent, placeholderPID, reqMethodID string, pi ProviderIntent) (*Intent, error) {
	if pi.Status == "" {
		pi.Status = StatusPending
	}
	methodID := reqMethodID
	if methodID == "" && pi.MethodID != "" {
		methodID = pi.MethodID
	}
	bookCtx, bookCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer bookCancel()
	nextRank := statusRank(pi.Status)
	_, upErr := m.db.ExecContext(bookCtx, m.rebind(`
		UPDATE tjo_payment_intents
		SET provider_id = CASE WHEN provider_id = ? THEN ? ELSE provider_id END,
		    provider_reference = CASE WHEN ? <> '' AND provider_reference = '' THEN ? ELSE provider_reference END,
		    method_id = CASE WHEN ? <> '' THEN ? ELSE method_id END,
		    client_secret = CASE WHEN ? <> '' THEN ? ELSE client_secret END,
		    redirect_url = CASE WHEN ? <> '' THEN ? ELSE redirect_url END,
		    failure_code = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN failure_code ELSE ? END,
		    failure_message = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN failure_message ELSE ? END,
		    status = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN status ELSE ? END,
		    captured_amount = CASE WHEN ? > captured_amount THEN ? ELSE captured_amount END,
		    updated_at = ?
		WHERE id = ?`),
		placeholderPID, pi.ProviderID,
		pi.ProviderReference, pi.ProviderReference,
		methodID, methodID,
		pi.ClientSecret, pi.ClientSecret,
		pi.RedirectURL, pi.RedirectURL,
		nextRank, pi.FailureCode,
		nextRank, pi.FailureMessage,
		nextRank, string(pi.Status),
		pi.CapturedAmount, pi.CapturedAmount,
		m.clock(), reserved.ID,
	)
	if upErr != nil {
		if isUniqueViolation(upErr) && pi.ProviderID != "" {
			if existing, lookupErr := m.GetIntentByProviderID(bookCtx, driverName, pi.ProviderID); lookupErr == nil {
				return existing, nil
			}
		}
		return cloneIntent(reserved), upErr
	}
	updated, getErr := m.GetIntent(bookCtx, reserved.ID)
	if getErr != nil {
		return cloneIntent(reserved), getErr
	}
	return updated, nil
}

func (m *Manager) resolveMethodID(ctx context.Context, driverName, methodID string) (string, error) {
	if methodID == "" {
		return "", nil
	}
	saved, err := m.getMethod(ctx, methodID)
	if err == nil {
		if saved.Provider != driverName {
			return "", fmt.Errorf("%w: saved method belongs to %q, not %q", ErrInvalidState, saved.Provider, driverName)
		}
		return saved.ProviderMethodID, nil
	}
	if errors.Is(err, ErrNotFound) {
		return methodID, nil
	}
	return "", err
}

// Confirm confirms an existing intent (for example confirming a Stripe
// PaymentIntent server-side or placing a Klarna order using an authorization
// token). If the provider replaces the session ID with an order ID, ProviderID
// is updated atomically.
func (m *Manager) Confirm(ctx context.Context, intentID string, req ConfirmRequest) (*Intent, error) {
	intent, err := m.GetIntent(ctx, intentID)
	if err != nil {
		return nil, err
	}
	if intent.Status.IsTerminal() {
		return nil, fmt.Errorf("%w: cannot confirm intent in status %q", ErrInvalidState, intent.Status)
	}
	d, err := m.driver(intent.Provider)
	if err != nil {
		return nil, err
	}
	if req.MethodID != "" {
		pmID, err := m.resolveMethodID(ctx, intent.Provider, req.MethodID)
		if err != nil {
			return nil, err
		}
		req.MethodID = pmID
	}
	if req.Amount.Currency == "" && req.Amount.Amount == 0 {
		req.Amount = intent.Amount
	}
	if req.CaptureMode == "" {
		req.CaptureMode = intent.CaptureMode
	}
	if req.Reference == "" {
		req.Reference = intent.Reference
	}
	if req.Description == "" {
		req.Description = intent.Description
	}
	if len(intent.Metadata) > 0 {
		merged := make(map[string]string, len(intent.Metadata)+len(req.Metadata))
		for k, v := range intent.Metadata {
			merged[k] = v
		}
		for k, v := range req.Metadata {
			merged[k] = v
		}
		req.Metadata = merged
	}
	if req.IdempotencyKey == "" {
		if req.AuthorizationToken != "" {
			// Klarna authorization tokens identify one authorization attempt;
			// hashing (intent.ID, AuthorizationToken) keeps retries idempotent
			// without replaying unrelated attempts.
			sum := sha256.Sum256([]byte(intent.ID + "\x00" + req.AuthorizationToken))
			req.IdempotencyKey = "confirm:" + intent.ID + ":" + hex.EncodeToString(sum[:12])
		} else {
			// For card/Stripe confirmations without a caller-supplied key, use
			// a fresh key per attempt so retrying the same card after a decline
			// or abandoned 3DS does not replay Stripe's 24h cached decline.
			req.IdempotencyKey = "confirm:" + intent.ID + ":" + newID("att")
		}
	} else {
		req.IdempotencyKey = "confirm:" + intent.ID + ":" + req.IdempotencyKey
	}

	wasConfirmAttempted := intent.confirmAttempted
	markRes, err := m.db.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET confirm_attempted = 1, updated_at = ?
		WHERE id = ? AND status NOT IN ('succeeded', 'canceled')`),
		m.clock(), intent.ID,
	)
	if err != nil {
		return nil, err
	}
	if n, _ := markRes.RowsAffected(); n == 0 {
		cur, curErr := m.GetIntent(ctx, intent.ID)
		if curErr != nil {
			return nil, curErr
		}
		if cur.Status == StatusSucceeded {
			return cur, nil
		}
		if cur.Status == StatusCanceled {
			return nil, fmt.Errorf("%w: cannot confirm intent in status %q", ErrInvalidState, cur.Status)
		}
	}

	m.beginConfirm(intent.ID)
	defer m.endConfirm(intent.ID)

	pi, err := d.Confirm(ctx, intent.ProviderID, req)
	if err != nil {
		// If the provider definitively rejected the first Confirm attempt
		// (permanent error, e.g. invalid Klarna authorization_token) and no
		// prior ambiguous Confirm occurred, reset confirm_attempted so an
		// unconfirmed session can still be canceled locally.
		if !wasConfirmAttempted && isPermanentProviderError(err) {
			_, _ = m.db.ExecContext(ctx, m.rebind(`
				UPDATE tjo_payment_intents
				SET confirm_attempted = 0, updated_at = ?
				WHERE id = ? AND status = ? AND provider_reference = ''`),
				m.clock(), intent.ID, string(StatusRequiresAction),
			)
		}
		return nil, err
	}

	now := m.clock()
	prevStatus := intent.Status
	nextProviderID := intent.ProviderID
	if pi.ProviderID != "" {
		nextProviderID = pi.ProviderID
	}
	nextProviderRef := intent.ProviderReference
	if pi.ProviderReference != "" {
		nextProviderRef = pi.ProviderReference
	}
	nextStatus := intent.Status
	if canAdvanceStatus(intent.Status, pi.Status) {
		nextStatus = pi.Status
	}
	nextRank := statusRank(nextStatus)
	nextCaptured := intent.CapturedAmount.Amount
	if pi.CapturedAmount > nextCaptured {
		nextCaptured = pi.CapturedAmount
	} else if nextStatus == StatusSucceeded && nextCaptured == 0 {
		nextCaptured = intent.Amount.Amount
	}
	nextRedirect := intent.RedirectURL
	if pi.RedirectURL != "" {
		nextRedirect = pi.RedirectURL
	}
	nextMethodID := intent.MethodID
	if pi.MethodID != "" {
		nextMethodID = pi.MethodID
	} else if req.MethodID != "" {
		nextMethodID = req.MethodID
	}

	// Detach post-Confirm bookkeeping from caller cancellation so a placed or
	// captured provider order cannot be dropped after the provider accepted it.
	bookCtx, bookCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer bookCancel()

	res, err := m.db.ExecContext(bookCtx, m.rebind(`
		UPDATE tjo_payment_intents
		SET provider_id = ?,
		    provider_reference = CASE WHEN ? <> '' THEN ? ELSE provider_reference END,
		    failure_code = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN failure_code ELSE ? END,
		    failure_message = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN failure_message ELSE ? END,
		    status = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN status ELSE ? END,
		    captured_amount = CASE WHEN ? > captured_amount THEN ? ELSE captured_amount END,
		    method_id = CASE WHEN ? <> '' THEN ? ELSE method_id END,
		    redirect_url = ?,
		    updated_at = ?
		WHERE id = ? AND status NOT IN ('succeeded', 'canceled')`),
		nextProviderID,
		nextProviderRef, nextProviderRef,
		nextRank, pi.FailureCode,
		nextRank, pi.FailureMessage,
		nextRank, string(nextStatus),
		nextCaptured, nextCaptured,
		nextMethodID, nextMethodID,
		nextRedirect, now, intent.ID,
	)
	if err != nil {
		return nil, err
	}

	// Cross-process race recovery: if another node locally canceled an
	// unconfirmed session (e.g. Klarna session still "incomplete") while this
	// Confirm call was in flight and the provider actually placed/captured an
	// order (including fraud-PENDING orders where pi.Status is StatusPending
	// and pi.ProviderReference carries order_id), never drop the order_id.
	// Record the authoritative provider state on the intent row and surface
	// ErrInvalidState so callers know a concurrent cancel lost the race and can
	// refund or cancel the placed order.
	placedAtProvider := pi.Status == StatusSucceeded ||
		pi.Status == StatusAuthorized ||
		(pi.ProviderReference != "" && pi.Status != StatusCanceled && pi.Status != StatusFailed)
	if n, _ := res.RowsAffected(); n == 0 {
		cur, curErr := m.GetIntent(bookCtx, intent.ID)
		if curErr != nil {
			return nil, curErr
		}
		if cur.Status == StatusCanceled && placedAtProvider {
			recoveredStatus := nextStatus
			if pi.Status == StatusPending && pi.ProviderReference != "" {
				recoveredStatus = StatusPending
			}
			if _, recErr := m.db.ExecContext(bookCtx, m.rebind(`
				UPDATE tjo_payment_intents
				SET provider_id = ?,
				    provider_reference = CASE WHEN ? <> '' THEN ? ELSE provider_reference END,
				    failure_code = '',
				    failure_message = '',
				    status = ?,
				    captured_amount = CASE WHEN ? > captured_amount THEN ? ELSE captured_amount END,
				    redirect_url = ?,
				    updated_at = ?
				WHERE id = ? AND status = 'canceled'`),
				nextProviderID,
				nextProviderRef, nextProviderRef,
				string(recoveredStatus),
				nextCaptured, nextCaptured,
				nextRedirect, now, intent.ID,
			); recErr != nil {
				return nil, recErr
			}
			m.logger.Warn("payments: Confirm placed provider order while intent was concurrently canceled; recorded authoritative provider state",
				"intent_id", intent.ID, "provider", intent.Provider, "provider_id", nextProviderID, "status", recoveredStatus)
			updated, getErr := m.GetIntent(bookCtx, intent.ID)
			if getErr != nil {
				return nil, getErr
			}
			m.emit(bookCtx, Event{Type: "intent.updated", PreviousStatus: StatusCanceled, Intent: cloneIntent(updated)})
			return updated, fmt.Errorf("%w: intent %s was canceled concurrently while provider placed order %s; recorded authoritative provider state on intent", ErrInvalidState, intent.ID, nextProviderID)
		}
		if cur.Status == StatusCanceled {
			return cur, fmt.Errorf("%w: intent %s was canceled concurrently during Confirm", ErrInvalidState, intent.ID)
		}
	}

	updated, err := m.GetIntent(bookCtx, intent.ID)
	if err != nil {
		return nil, err
	}
	if updated.Status != prevStatus || updated.ProviderID != intent.ProviderID {
		m.emit(bookCtx, Event{Type: "intent.updated", PreviousStatus: prevStatus, Intent: cloneIntent(updated)})
	}
	return updated, nil
}

func (m *Manager) beginConfirm(intentID string) {
	m.confirmMu.Lock()
	m.inFlightConfirms[intentID]++
	m.confirmMu.Unlock()
}

func (m *Manager) endConfirm(intentID string) {
	m.confirmMu.Lock()
	if n := m.inFlightConfirms[intentID]; n <= 1 {
		delete(m.inFlightConfirms, intentID)
	} else {
		m.inFlightConfirms[intentID] = n - 1
	}
	m.confirmMu.Unlock()
}

func (m *Manager) isConfirmInFlight(intentID string) bool {
	m.confirmMu.Lock()
	defer m.confirmMu.Unlock()
	return m.inFlightConfirms[intentID] > 0
}

// Reconcile queries the provider for the authoritative state of intentID and
// applies any missed status, capture, or refund updates monotonically.
func (m *Manager) Reconcile(ctx context.Context, intentID string) (*Intent, error) {
	intent, err := m.GetIntent(ctx, intentID)
	if err != nil {
		return nil, err
	}
	d, err := m.driver(intent.Provider)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(intent.ProviderID, pendingIntentPrefix) {
		// Reconcile is strictly read-only: never replay POST /v1/payment_intents
		// on an unresolved pending:<id> placeholder (which would trigger an
		// off-session charge during Cancel/Switch/GET /billing or double-charge
		// after Stripe's 24h idempotency window). Instead, ask the driver to
		// look up any provider-side intent carrying our tjo_idempotency_key
		// metadata (#236).
		if intent.Status == StatusFailed || intent.Status == StatusCanceled || m.isConfirmInFlight(intent.ID) {
			return intent, nil
		}
		finder, ok := unwrapDriver[PendingIntentFinder](d)
		if !ok {
			return intent, nil
		}
		pi, confirmedAbsent, findErr := finder.FindPendingIntent(ctx, intent)
		if findErr != nil {
			return intent, findErr
		}
		if pi != nil && pi.ProviderID != "" {
			prev := intent.Status
			updated, upErr := m.completePendingOffSessionIntent(ctx, intent.Provider, intent, intent.ProviderID, intent.MethodID, *pi)
			if upErr != nil {
				return updated, upErr
			}
			if updated.Status != prev || updated.ProviderID != intent.ProviderID {
				m.emit(context.WithoutCancel(ctx), Event{Type: "intent.updated", PreviousStatus: prev, Intent: cloneIntent(updated)})
			}
			return updated, nil
		}
		if confirmedAbsent && !m.isConfirmInFlight(intent.ID) && m.clock().Sub(intent.CreatedAt) >= pendingAbsenceMinAge {
			failCtx, failCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer failCancel()
			prev := intent.Status
			res, execErr := m.db.ExecContext(failCtx, m.rebind(`
				UPDATE tjo_payment_intents
				SET status = ?, failure_message = ?, updated_at = ?
				WHERE id = ? AND status = 'pending' AND provider_id = ?`),
				string(StatusFailed), "off-session intent not created at provider", m.clock(), intent.ID, intent.ProviderID,
			)
			updated, getErr := m.GetIntent(failCtx, intent.ID)
			if getErr != nil {
				return nil, getErr
			}
			if execErr == nil {
				if n, _ := res.RowsAffected(); n > 0 && updated.Status != prev {
					m.emit(failCtx, Event{Type: "intent.updated", PreviousStatus: prev, Intent: cloneIntent(updated)})
				}
			}
			return updated, nil
		}
		return intent, nil
	}
	var pi ProviderIntent
	if iaf, ok := unwrapDriver[intentAwareFetcher](d); ok {
		pi, err = iaf.FetchIntentState(ctx, intent)
	} else {
		pi, err = d.FetchIntent(ctx, intent.ProviderID)
	}
	if err != nil {
		return nil, err
	}
	if pi.clearConfirmAttempted && intent.confirmAttempted {
		if _, err := m.db.ExecContext(ctx, m.rebind(`
			UPDATE tjo_payment_intents
			SET confirm_attempted = 0, updated_at = ?
			WHERE id = ? AND status = ? AND provider_reference = ''`),
			m.clock(), intent.ID, string(StatusRequiresAction),
		); err != nil {
			return nil, err
		}
	}

	upd := WebhookUpdate{
		ProviderIntentID:    intent.ProviderID,
		ProviderReference:   pi.ProviderReference,
		MethodID:            pi.MethodID,
		Status:              pi.Status,
		FailureCode:         pi.FailureCode,
		FailureMessage:      pi.FailureMessage,
		Refunds:             pi.Refunds,
		TotalRefundedAmount: pi.RefundedAmount,
	}
	if pi.CapturedAmount > 0 {
		capAmt := pi.CapturedAmount
		upd.CapturedAmount = &capAmt
	}
	if err := m.applyUpdate(ctx, intent, upd); err != nil {
		return nil, err
	}

	// For providers with tracked single-use refund UUIDs (such as Swish),
	// reconcile any pending refund rows whose provider_refund_id is still NULL.
	if trd, ok := unwrapDriver[trackedRefundDriver](d); ok {
		curIntent, getErr := m.GetIntent(ctx, intent.ID)
		if getErr == nil {
			refunds, listErr := m.ListRefunds(ctx, curIntent.ID)
			if listErr == nil {
				now := m.clock()
				for i := range refunds {
					ref := &refunds[i]
					if ref.Status != RefundStatusPending || ref.ProviderRefundID != "" || len(ref.providerAttempts) == 0 {
						continue
					}
					pr, confirmedAbsent, rErr := trd.ReconcilePendingRefund(ctx, curIntent, ref, now)
					if rErr != nil {
						return nil, rErr
					}
					if pr != nil && pr.ProviderRefundID != "" {
						st := pr.Status
						if st == "" {
							st = RefundStatusPending
						}
						if err := m.applyUpdate(ctx, curIntent, WebhookUpdate{
							ProviderIntentID: curIntent.ProviderID,
							Refunds: []WebhookRefund{{
								ProviderRefundID: pr.ProviderRefundID,
								LocalRefundID:    ref.ID,
								Status:           st,
								Amount:           pr.Amount,
								FailureMessage:   pr.FailureMessage,
							}},
						}); err != nil {
							return nil, err
						}
					} else if confirmedAbsent {
						m.releaseFailedRefund(context.WithoutCancel(ctx), ref, refundSettleWindowReleasePrefix+"provider confirmed no refund exists for any attempted UUID after settle window")
					}
				}
			}
		}
	}

	return m.GetIntent(ctx, intent.ID)
}

// GetIntent returns the stored intent by its local ID.
func (m *Manager) GetIntent(ctx context.Context, id string) (*Intent, error) {
	return m.queryOneIntent(ctx, `SELECT `+intentColumns+` FROM tjo_payment_intents WHERE id = ?`, id)
}

// GetIntentByProviderID returns the stored intent by provider name and provider intent ID.
func (m *Manager) GetIntentByProviderID(ctx context.Context, provider, providerID string) (*Intent, error) {
	return m.queryOneIntent(ctx, `SELECT `+intentColumns+` FROM tjo_payment_intents WHERE provider = ? AND provider_id = ?`, provider, providerID)
}

// GetIntentByProviderReference returns the stored intent by provider name and
// provider settlement/bank reference (such as Swish's paymentReference).
func (m *Manager) GetIntentByProviderReference(ctx context.Context, provider, providerRef string) (*Intent, error) {
	return m.queryOneIntent(ctx, `SELECT `+intentColumns+` FROM tjo_payment_intents WHERE provider = ? AND provider_reference = ?`, provider, providerRef)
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

// IntentCursor marks where a listing of intents left off: the CreatedAt and
// ID of the last intent read. The zero cursor starts at the beginning.
type IntentCursor struct {
	CreatedAt time.Time
	ID        string
}

// ListUnsettledIntents returns the intents still pending or requiring action
// that were created in [from, to), in order of creation (ties by ID), after
// the cursor, at most limit. It is for a sweep that reconciles what a lost
// webhook left unsettled: pass the last intent's CreatedAt and ID as after to
// read the next page.
func (m *Manager) ListUnsettledIntents(ctx context.Context, from, to time.Time, after IntentCursor, limit int) ([]Intent, error) {
	if limit <= 0 {
		limit = 50
	}
	from, to = from.UTC(), to.UTC()
	cursorAt := from
	if !after.CreatedAt.IsZero() {
		cursorAt = after.CreatedAt.UTC()
	}
	return m.queryManyIntents(ctx,
		`SELECT `+intentColumns+` FROM tjo_payment_intents
		 WHERE status IN ('pending', 'requires_action')
		   AND created_at >= ? AND created_at < ?
		   AND (created_at > ? OR (created_at = ? AND id > ?))
		 ORDER BY created_at ASC, id ASC
		 LIMIT ?`,
		from, to, cursorAt, cursorAt, after.ID, limit)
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
	idemKey := fmt.Sprintf("capture:%s:%d", intent.ID, captureAmt.Amount)
	pi, err := d.Capture(ctx, intent.ProviderID, &captureAmt, idemKey)
	if err != nil {
		return nil, err
	}

	status := pi.Status
	if status == "" {
		status = StatusSucceeded
	}
	nextStatus := intent.Status
	if canAdvanceStatus(intent.Status, status) {
		nextStatus = status
	}
	nextRank := statusRank(nextStatus)
	captured := pi.CapturedAmount
	if captured <= 0 && nextStatus == StatusSucceeded {
		captured = captureAmt.Amount
	}

	now := m.clock()
	res, err := m.db.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET failure_code = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN failure_code ELSE ? END,
		    failure_message = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN failure_message ELSE ? END,
		    status = CASE WHEN `+sqlStatusRankExpr+` >= ? THEN status ELSE ? END,
		    captured_amount = CASE WHEN ? > captured_amount THEN ? ELSE captured_amount END,
		    updated_at = ?
		WHERE id = ? AND status = ?`),
		nextRank, pi.FailureCode,
		nextRank, pi.FailureMessage,
		nextRank, string(nextStatus),
		captured, captured,
		now, intent.ID, string(StatusAuthorized),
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
	if updated.Status != StatusAuthorized || updated.CapturedAmount.Amount != intent.CapturedAmount.Amount {
		m.emit(ctx, Event{Type: "intent.updated", PreviousStatus: StatusAuthorized, Intent: cloneIntent(updated)})
	}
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
	if m.isConfirmInFlight(intent.ID) {
		return nil, fmt.Errorf("%w: Confirm is currently in flight for intent %s", ErrInvalidState, intent.ID)
	}
	if strings.HasPrefix(intent.ProviderID, pendingIntentPrefix) && intent.Status == StatusPending {
		if m.clock().Sub(intent.CreatedAt) < pendingAbsenceMinAge {
			return nil, fmt.Errorf("%w: cannot cancel unconfirmed off-session intent %s with pending provider state", ErrInvalidState, intent.ID)
		}
		// Past the absence settle window: run a read-only Reconcile check first
		// so we never locally cancel an intent that already exists at the
		// provider. Fail closed on transient provider errors.
		reconciled, recErr := m.Reconcile(ctx, intent.ID)
		if recErr != nil {
			return nil, recErr
		}
		if reconciled != nil {
			intent = reconciled
			if intent.Status == StatusCanceled {
				return intent, nil
			}
			if intent.Status == StatusSucceeded {
				return nil, fmt.Errorf("%w: cannot cancel succeeded intent; use Refund", ErrInvalidState)
			}
		}
	}
	if strings.HasPrefix(intent.ProviderID, pendingIntentPrefix) {
		if intent.Status != StatusFailed && (intent.Status != StatusPending || m.clock().Sub(intent.CreatedAt) < pendingAbsenceMinAge) {
			return nil, fmt.Errorf("%w: cannot cancel unconfirmed off-session intent %s with pending provider state", ErrInvalidState, intent.ID)
		}
		// Either definitively rejected before any provider PaymentIntent existed,
		// or still an unresolved placeholder past pendingAbsenceMinAge after a
		// read-only Reconcile check (for example behind a wrapped driver or
		// exhausted list pagination): cancel locally via CAS without calling
		// d.Cancel on a placeholder ID. ApplyWebhook still adopts any late
		// succeeded webhook onto a locally canceled pending:<id> row so callers
		// can refund it (#236 I1/I3/I5).
		now := m.clock()
		res, err := m.db.ExecContext(ctx, m.rebind(`
			UPDATE tjo_payment_intents
			SET status = ?, updated_at = ?
			WHERE id = ? AND status IN (?, ?) AND provider_id = ?`),
			string(StatusCanceled), now, intent.ID, string(StatusPending), string(StatusFailed), intent.ProviderID,
		)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			cur, curErr := m.GetIntent(ctx, intent.ID)
			if curErr == nil && cur.Status == StatusCanceled {
				return cur, nil
			}
			return nil, fmt.Errorf("%w: intent %s changed state concurrently during cancel", ErrInvalidState, intent.ID)
		}
		updated, err := m.GetIntent(ctx, intent.ID)
		if err != nil {
			return nil, err
		}
		m.emit(ctx, Event{Type: "intent.updated", PreviousStatus: intent.Status, Intent: cloneIntent(updated)})
		return updated, nil
	}

	d, err := m.driver(intent.Provider)
	if err != nil {
		return nil, err
	}
	// Use a fresh idempotency key per Manager.Cancel invocation so transport
	// retries within one call share a key, while a subsequent retry after a
	// provider refusal (for example Stripe caching a 400 while a PaymentIntent
	// is processing) is never stuck behind a 24h cached error (#264).
	cancelKey := "cancel:" + intent.ID + ":" + newID("cn")
	var cancelErr error
	if ic, ok := unwrapDriver[intentAwareCanceler](d); ok {
		_, cancelErr = ic.CancelIntent(ctx, intent, cancelKey)
	} else {
		_, cancelErr = d.Cancel(ctx, intent.ProviderID, cancelKey)
	}
	if cancelErr != nil {
		// If an earlier cancel attempt actually succeeded at the provider (e.g.
		// its response was lost before local bookkeeping committed), retrying
		// with a fresh key may be refused as already canceled. Reconcile
		// read-only so an already-canceled intent succeeds idempotently.
		if reconciled, recErr := m.Reconcile(ctx, intent.ID); recErr == nil && reconciled != nil && reconciled.Status == StatusCanceled {
			return reconciled, nil
		}
		return nil, cancelErr
	}

	now := m.clock()
	// CAS against the snapshot used for CancelIntent/Cancel so a local cancel
	// of an unconfirmed session can never overwrite an order that another node
	// concurrently placed/authorized without canceling it at the provider.
	res, err := m.db.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET status = ?, updated_at = ?
		WHERE id = ? AND status = ? AND provider_reference = ?`),
		string(StatusCanceled), now, intent.ID, string(intent.Status), intent.ProviderReference,
	)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		cur, curErr := m.GetIntent(ctx, intent.ID)
		if curErr == nil && cur.Status == StatusCanceled {
			return cur, nil
		}
		return nil, fmt.Errorf("%w: intent %s changed state concurrently during cancel", ErrInvalidState, intent.ID)
	}

	updated, err := m.GetIntent(ctx, intent.ID)
	if err != nil {
		return nil, err
	}
	m.emit(ctx, Event{Type: "intent.updated", PreviousStatus: intent.Status, Intent: cloneIntent(updated)})
	return updated, nil
}

// Refund issues a full or partial refund against a succeeded intent. The refund
// amount is atomically reserved in SQL before calling the provider so concurrent
// partial refunds can never exceed CapturedAmount.
//
// On a definitive provider rejection (PermanentError, such as HTTP 4xx excluding
// 408/429), the reservation is released immediately. On an ambiguous error (such
// as a network timeout or 5xx), the refund stays pending with its reservation
// held so retrying Refund with the same IdempotencyKey safely asks the provider
// again with the same account-scoped Idempotency-Key.
func (m *Manager) Refund(ctx context.Context, intentID string, req RefundRequest) (*Refund, error) {
	intent, err := m.GetIntent(ctx, intentID)
	if err != nil {
		return nil, err
	}
	if intent.Status != StatusSucceeded {
		return nil, fmt.Errorf("%w: cannot refund intent in status %q", ErrInvalidState, intent.Status)
	}

	d, err := m.driver(intent.Provider)
	if err != nil {
		return nil, err
	}

	var (
		refund            *Refund
		retrying          bool
		reconciledOnRetry bool
	)
	if req.IdempotencyKey != "" {
		existing, err := m.getRefundByIdempotencyKey(ctx, intent.ID, req.IdempotencyKey)
		if err == nil {
			if req.Amount != nil && existing.Amount != *req.Amount {
				return nil, ErrIdempotencyConflict
			}
			// Before retrying an orphan pending row (provider_refund_id IS NULL),
			// reconcile with the provider so a refund that already succeeded
			// (even past Stripe's 24h idempotency window) is adopted instead of
			// issuing a second refund request. If reconciliation fails (except
			// ErrUnsupported), return the error instead of blindly POSTing again.
			if existing.Status == RefundStatusPending && existing.ProviderRefundID == "" {
				if _, recErr := m.Reconcile(ctx, intent.ID); recErr != nil {
					if !errors.Is(recErr, ErrUnsupported) {
						return cloneRefund(existing), fmt.Errorf("payments: reconcile pending refund before retry: %w", recErr)
					}
				} else {
					reconciledOnRetry = true
					if refreshed, rErr := m.getRefundByIdempotencyKey(ctx, intent.ID, req.IdempotencyKey); rErr == nil {
						existing = refreshed
					}
				}
			}
			switch existing.Status {
			case RefundStatusSucceeded:
				return existing, nil
			case RefundStatusFailed, RefundStatusCanceled:
				return existing, fmt.Errorf("%w: %s", ErrRefundFailed, existing.FailureMessage)
			case RefundStatusPending:
				if existing.ProviderRefundID != "" {
					// Already accepted by an asynchronous provider (e.g. Swish).
					return existing, nil
				}
				// Previous attempt hit an ambiguous error before receiving a
				// provider_refund_id: retry the provider call with the exact
				// same idempotency key without reserving a second time.
				refund = existing
				retrying = true
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	} else {
		req.IdempotencyKey = newID("refidem")
	}

	if refund == nil {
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

		now := m.clock()
		refund = &Refund{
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

		// Atomically reserve the refund amount so concurrent partial refunds
		// cannot exceed captured_amount. Lock the intent row first so concurrent
		// webhook recomputations serialize cleanly on PostgreSQL/MySQL.
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		if err := m.lockIntentTx(ctx, tx, intent.ID); err != nil {
			_ = tx.Rollback()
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
	}

	// Call the provider outside the SQL transaction so DB connections are never
	// held across network round-trips. Scope the idempotency key to the intent
	// so keys never collide account-wide at providers such as Stripe.
	providerIdemKey := "refund:" + intent.ID + ":" + refund.IdempotencyKey
	var pr ProviderRefund
	trd, tracked := unwrapDriver[trackedRefundDriver](d)
	if tracked {
		pr, err = trd.RefundTracked(ctx, intent, refund, providerIdemKey, m.clock, func(uuid string, at time.Time) error {
			return m.recordRefundAttempt(context.WithoutCancel(ctx), refund, uuid, at)
		})
	} else {
		pr, err = d.Refund(ctx, intent.ProviderID, refund.Amount, refund.Reason, providerIdemKey)
	}
	if err != nil {
		releaseOnRetry := retrying && reconciledOnRetry && !tracked
		if ((!retrying || releaseOnRetry) && isPermanentProviderError(err)) || isConfirmedNotCreatedError(err) {
			// Release the reservation safely (even if the caller's context is
			// canceled) on:
			//   - a definitive provider rejection on the initial attempt,
			//   - a permanent 4xx on a non-tracked driver retry after pre-retry
			//     Reconcile ran without adopting the orphan row (#230); tracked
			//     drivers (Swish) keep their own proof-of-absence / settle-window
			//     path so verification 4xx or RF08 never bypasses it, or
			//   - a provider-verified absence (e.g. Swish RP09 + GET 404 after
			//     settle window).
			// Never release on an unverified retry error (e.g. when FetchIntent
			// is unsupported or the error is ambiguous like 409/5xx/timeout).
			failMsg := err.Error()
			if isConfirmedNotCreatedError(err) {
				failMsg = refundSettleWindowReleasePrefix + failMsg
			}
			released := m.releaseFailedRefund(context.WithoutCancel(ctx), refund, failMsg)
			if releaseOnRetry && released {
				// Best-effort reconcile after releasing our pending row so
				// total-only FetchIntent responses (Fake, Klarna, or Stripe
				// without expanded refunds.data) immediately recompute
				// reported_refunded_amount instead of temporarily showing 0.
				recCtx, recCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_, _ = m.Reconcile(recCtx, intent.ID)
				recCancel()
			}
			return nil, err
		}
		// On an ambiguous error (timeout, 409 idempotency_key_in_use, 5xx) or
		// any unverified retry error, keep the refund pending and reservation
		// held, and return the pending *Refund alongside err for safe retry.
		return cloneRefund(refund), err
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

	// Once the provider accepted or executed the refund, detach bookkeeping from
	// the caller's request context so a late cancellation cannot lose the refund
	// record or key. Any error from here on returns (cloneRefund(refund), err).
	bookCtx, bookCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer bookCancel()

	if finalStatus == RefundStatusFailed || finalStatus == RefundStatusCanceled {
		m.releaseFailedRefund(bookCtx, refund, pr.FailureMessage)
	} else {
		tx, txErr := m.db.BeginTx(bookCtx, nil)
		if txErr != nil {
			return cloneRefund(refund), txErr
		}
		if lockErr := m.lockIntentTx(bookCtx, tx, intent.ID); lockErr != nil {
			_ = tx.Rollback()
			return cloneRefund(refund), lockErr
		}
		// Guard with status='pending' AND provider_refund_id IS NULL so a
		// concurrent webhook (e.g. refund.failed) that already transitioned the
		// row while the POST was in flight is never overwritten back to pending.
		res, err := tx.ExecContext(bookCtx, m.rebind(`
			UPDATE tjo_payment_refunds
			SET provider_refund_id = ?, status = ?, failure_message = ?, updated_at = ?
			WHERE id = ? AND status = 'pending' AND provider_refund_id IS NULL`),
			nullString(refund.ProviderRefundID), string(refund.Status), refund.FailureMessage, refund.UpdatedAt, refund.ID,
		)
		if err != nil {
			_ = tx.Rollback()
			if isUniqueViolation(err) && refund.ProviderRefundID != "" {
				// A provider webhook already recorded this provider_refund_id while
				// the HTTP call was returning; remove our placeholder row and
				// recompute refunded_amount from tjo_payment_refunds.
				if ctxTx, cErr := m.db.BeginTx(bookCtx, nil); cErr == nil {
					_ = m.lockIntentTx(bookCtx, ctxTx, intent.ID)
					_, _ = ctxTx.ExecContext(bookCtx, m.rebind(`DELETE FROM tjo_payment_refunds WHERE id = ? AND provider_refund_id IS NULL`), refund.ID)
					_ = m.recomputeRefundedTx(bookCtx, ctxTx, intent.ID, m.clock())
					_ = ctxTx.Commit()
				}
				if existing, lookupErr := m.getRefundByProviderID(bookCtx, intent.Provider, refund.ProviderRefundID); lookupErr == nil {
					return existing, nil
				}
			}
			return cloneRefund(refund), err
		}
		rowsAffected, _ := res.RowsAffected()
		if err := m.recomputeRefundedTx(bookCtx, tx, intent.ID, updatedAt); err != nil {
			_ = tx.Rollback()
			return cloneRefund(refund), err
		}
		if err := tx.Commit(); err != nil {
			return cloneRefund(refund), err
		}
		if rowsAffected == 0 {
			if current, rErr := m.getRefundByIdempotencyKey(bookCtx, intent.ID, refund.IdempotencyKey); rErr == nil {
				refund = current
			}
		}
	}

	latestIntent, _ := m.GetIntent(bookCtx, intent.ID)
	m.emit(bookCtx, Event{Type: "refund.created", Intent: latestIntent, Refund: cloneRefund(refund)})
	return refund, nil
}

func (m *Manager) releaseFailedRefund(ctx context.Context, refund *Refund, reason string) bool {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := m.clock()
	tx, err := m.db.BeginTx(cctx, nil)
	if err != nil {
		return false
	}
	if err := m.lockIntentTx(cctx, tx, refund.IntentID); err != nil {
		_ = tx.Rollback()
		return false
	}
	// Guard with provider_refund_id IS NULL (or matching the same provider ID on
	// synchronous failed responses) so a concurrent webhook or Swish CREATED
	// callback that attached a real provider_refund_id while our attempt was in
	// flight is never overwritten to failed.
	res, err := tx.ExecContext(cctx, m.rebind(`
		UPDATE tjo_payment_refunds
		SET provider_refund_id = CASE WHEN provider_refund_id IS NULL THEN ? ELSE provider_refund_id END,
		    status = ?,
		    failure_message = ?,
		    updated_at = ?
		WHERE id = ? AND status = 'pending'
		  AND (provider_refund_id IS NULL OR (? <> '' AND provider_refund_id = ?))`),
		nullString(refund.ProviderRefundID), string(RefundStatusFailed), reason, now,
		refund.ID, refund.ProviderRefundID, refund.ProviderRefundID,
	)
	if err != nil {
		_ = tx.Rollback()
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = tx.Rollback()
		return false
	}
	_ = m.recomputeRefundedTx(cctx, tx, refund.IntentID, now)
	if err := tx.Commit(); err != nil {
		return false
	}
	return true
}

// lockIntentTx serializes refund mutations on the same intent across
// concurrent transactions on PostgreSQL, MySQL, and MariaDB.
func (m *Manager) lockIntentTx(ctx context.Context, tx *sql.Tx, intentID string) error {
	if m.dialect == jobs.DialectSQLite {
		return nil
	}
	var id string
	err := tx.QueryRowContext(ctx, m.rebind(`SELECT id FROM tjo_payment_intents WHERE id = ? FOR UPDATE`), intentID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// recomputeRefundedTx sets tjo_payment_intents.refunded_amount to the sum of
// active (pending or succeeded) rows in tjo_payment_refunds plus
// reported_refunded_amount (untracked out-of-band refunds seen only via
// total-only charge.refunded events).
func (m *Manager) recomputeRefundedTx(ctx context.Context, tx *sql.Tx, intentID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_intents
		SET refunded_amount = (
		        SELECT COALESCE(SUM(amount), 0)
		        FROM tjo_payment_refunds
		        WHERE intent_id = ? AND status IN ('pending', 'succeeded')
		    ) + reported_refunded_amount,
		    updated_at = ?
		WHERE id = ?`),
		intentID, now, intentID,
	)
	return err
}

// ListRefunds returns all refunds recorded for intentID, oldest first.
func (m *Manager) ListRefunds(ctx context.Context, intentID string) ([]Refund, error) {
	rows, err := m.db.QueryContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE intent_id = ?
		ORDER BY created_at ASC, id ASC`), intentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Refund
	for rows.Next() {
		r, err := m.scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ListOrphanPendingRefunds returns up to limit pending refunds that have no
// provider_refund_id yet (for example after a 5xx or timeout on Refund),
// oldest first, so a periodic sweep can retry them safely with the same
// idempotency key. When keyPrefix is non-empty, only refunds whose
// idempotency_key starts with keyPrefix are returned (filtered in SQL so
// unrelated orphans cannot starve the query).
func (m *Manager) ListOrphanPendingRefunds(ctx context.Context, keyPrefix string, limit int) ([]Refund, error) {
	if limit <= 0 {
		limit = 50
	}
	var (
		rows *sql.Rows
		err  error
	)
	if keyPrefix != "" {
		escaped := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(keyPrefix) + "%"
		rows, err = m.db.QueryContext(ctx, m.rebind(`
			SELECT `+refundColumns+`
			FROM tjo_payment_refunds
			WHERE status = 'pending' AND provider_refund_id IS NULL
			  AND idempotency_key LIKE ? ESCAPE '!'
			ORDER BY created_at ASC, id ASC
			LIMIT ?`), escaped, limit)
	} else {
		rows, err = m.db.QueryContext(ctx, m.rebind(`
			SELECT `+refundColumns+`
			FROM tjo_payment_refunds
			WHERE status = 'pending' AND provider_refund_id IS NULL
			ORDER BY created_at ASC, id ASC
			LIMIT ?`), limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Refund
	for rows.Next() {
		r, err := m.scanRefund(rows)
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
	if strings.TrimSpace(req.ProviderMethodID) != "" {
		if existing, lookupErr := m.getMethodByProviderID(ctx, driverName, req.ProviderMethodID); lookupErr == nil {
			if existing.CustomerID != req.CustomerID {
				return nil, fmt.Errorf("%w: payment method already belongs to another customer", ErrInvalidState)
			}
			return existing, nil
		}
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
// If the referenced intent does not yet exist locally, ErrNotFound is returned
// so webhook.Inbound retries with backoff rather than silently acknowledging it.
func (m *Manager) ApplyWebhook(ctx context.Context, driverName string, ev *webhook.InboundEvent) error {
	d, err := m.driver(driverName)
	if err != nil {
		return err
	}
	upd, err := d.ParseWebhook(ctx, ev)
	if errors.Is(err, ErrWebhookIgnored) {
		return nil
	}
	if err != nil {
		return err
	}
	if upd.ProviderIntentID == "" && upd.ProviderReference == "" {
		return nil
	}

	var intent *Intent
	if upd.ProviderIntentID != "" {
		intent, err = m.GetIntentByProviderID(ctx, driverName, upd.ProviderIntentID)
	}
	if (intent == nil || errors.Is(err, ErrNotFound)) && upd.ProviderReference != "" {
		intent, err = m.GetIntentByProviderReference(ctx, driverName, upd.ProviderReference)
	}
	if (intent == nil || errors.Is(err, ErrNotFound)) && upd.IdempotencyKey != "" {
		candidate, kErr := m.getIntentByIdempotencyKey(ctx, driverName, upd.IdempotencyKey)
		if kErr == nil && strings.HasPrefix(candidate.ProviderID, pendingIntentPrefix) {
			intent, err = candidate, nil
		} else if kErr != nil && !errors.Is(kErr, ErrNotFound) {
			return kErr
		}
	}
	if errors.Is(err, ErrNotFound) {
		if m.ignoreUnknownIntents {
			m.logger.Warn("payments: ignoring webhook for unknown intent",
				"provider", driverName, "provider_intent_id", upd.ProviderIntentID, "provider_reference", upd.ProviderReference, "event_type", ev.EventType)
			return nil
		}
		return fmt.Errorf("%w: provider %q intent %q (event %s)", ErrNotFound, driverName, upd.ProviderIntentID, ev.EventType)
	}
	if err != nil {
		return err
	}
	// When a webhook embeds only a partial page of refunds (e.g. Stripe
	// charge.refunded on older API versions with refunds.has_more: true),
	// fetch the authoritative full refund list via FetchIntent outside the SQL
	// transaction so older refunds whose events were lost are not under-counted
	// (#386). Checked before the failing-refund branch so one fetch covers both.
	// If FetchIntent falls back (unsupported driver, permanent provider error,
	// or the deterministic page cap), the embedded page is applied with a
	// warning log and may under-count until a later Reconcile.
	if upd.RefundsTruncated {
		pi, ok, fetchErr := m.fetchIntentForRefundDisambiguation(ctx, d, intent)
		if fetchErr != nil {
			return fmt.Errorf("payments: fetch full refund list for truncated webhook via FetchIntent: %w", fetchErr)
		}
		if ok && len(pi.Refunds) > 0 {
			upd.Refunds = mergeRefundUpdates(pi.Refunds, upd.Refunds)
			upd.TotalRefundedAmount = nil
			upd.RefundsTruncated = false
		}
	} else if len(upd.Refunds) == 0 && upd.TotalRefundedAmount != nil {
		// When a total-only refund snapshot (e.g. Stripe charge.refunded without
		// expanded refunds.data, removed from the charge object in API version
		// 2022-11-15) arrives for an intent that has previously failed/canceled
		// provider refunds, the cumulative total alone cannot distinguish a stale
		// snapshot (N1) from a fresh total after Stripe lowered amount_refunded
		// and a new out-of-band refund occurred (#231). Disambiguate via
		// FetchIntent's authoritative per-refund list outside the SQL transaction.
		hasFailed, fErr := m.hasFailedProviderRefund(ctx, intent.ID)
		if fErr != nil {
			return fErr
		}
		if hasFailed {
			pi, ok, fetchErr := m.fetchIntentForRefundDisambiguation(ctx, d, intent)
			if fetchErr != nil {
				return fmt.Errorf("payments: disambiguate total-only refund webhook via FetchIntent: %w", fetchErr)
			}
			if ok && len(pi.Refunds) > 0 {
				upd.Refunds = pi.Refunds
				upd.TotalRefundedAmount = nil
			}
		}
	} else if hasFailingRefund(upd.Refunds) {
		// Reverse delivery order (#231): a total-only charge.refunded may have
		// been folded against this refund while it was still active locally
		// (either populating reported_refunded_amount or being absorbed by
		// trackedSum). When the refund now transitions to failed/canceled,
		// fetch the provider's per-refund list so any out-of-band refund is
		// recorded as its own row instead of being lost when this refund drops
		// out of trackedSum.
		needsFetch, fErr := m.failingRefundNeedsDisambiguation(ctx, intent.ID, upd.Refunds)
		if fErr != nil {
			return fErr
		}
		if needsFetch {
			pi, ok, fetchErr := m.fetchIntentForRefundDisambiguation(ctx, d, intent)
			if fetchErr != nil {
				return fmt.Errorf("payments: disambiguate failed refund webhook via FetchIntent: %w", fetchErr)
			}
			if ok && len(pi.Refunds) > 0 {
				upd.Refunds = append(upd.Refunds, pi.Refunds...)
			}
		}
	}
	return m.applyUpdate(ctx, intent, upd)
}

type refundListProvider interface {
	supportsRefundList() bool
}

func (m *Manager) fetchIntentForRefundDisambiguation(ctx context.Context, d Driver, intent *Intent) (ProviderIntent, bool, error) {
	if rlp, ok := unwrapDriver[refundListProvider](d); !ok || !rlp.supportsRefundList() {
		return ProviderIntent{}, false, nil
	}
	var (
		pi       ProviderIntent
		fetchErr error
	)
	if iaf, ok := unwrapDriver[intentAwareFetcher](d); ok {
		pi, fetchErr = iaf.FetchIntentState(ctx, intent)
	} else {
		pi, fetchErr = d.FetchIntent(ctx, intent.ProviderID)
	}
	if fetchErr != nil {
		if errors.Is(fetchErr, ErrUnsupported) {
			return ProviderIntent{}, false, nil
		}
		if isPermanentProviderError(fetchErr) || errors.Is(fetchErr, errStripeRefundListPageCap) {
			m.logger.Warn("payments: permanent FetchIntent error while disambiguating refund webhook; falling back to webhook payload",
				"provider", intent.Provider, "intent_id", intent.ID, "error", fetchErr)
			return ProviderIntent{}, false, nil
		}
		return ProviderIntent{}, false, fetchErr
	}
	return pi, true, nil
}

// mergeRefundUpdates combines an authoritative FetchIntent refund list with
// refunds carried in a webhook, deduplicating by ProviderRefundID with the
// fetched entry winning. Any webhook refund whose ProviderRefundID is absent
// from fetched is appended so eventual-consistency lag never drops it.
// Applying both without deduplication would let a stale webhook entry run
// after the fresher fetched status inside applyUpdate (#386).
func mergeRefundUpdates(fetched, embedded []WebhookRefund) []WebhookRefund {
	out := make([]WebhookRefund, 0, len(fetched)+len(embedded))
	seen := make(map[string]struct{}, len(fetched))
	for _, r := range fetched {
		if r.ProviderRefundID != "" {
			if _, dup := seen[r.ProviderRefundID]; dup {
				continue
			}
			seen[r.ProviderRefundID] = struct{}{}
		}
		out = append(out, r)
	}
	for _, r := range embedded {
		if r.ProviderRefundID != "" {
			if _, dup := seen[r.ProviderRefundID]; dup {
				continue
			}
			seen[r.ProviderRefundID] = struct{}{}
		}
		out = append(out, r)
	}
	return out
}

func hasFailingRefund(refunds []WebhookRefund) bool {
	for _, r := range refunds {
		if r.Status == RefundStatusFailed || r.Status == RefundStatusCanceled {
			return true
		}
	}
	return false
}

// failingRefundNeedsDisambiguation returns true when an incoming failed or
// canceled refund webhook may need FetchIntent to surface out-of-band refunds:
// either reported_refunded_amount is non-zero or at least one failing refund
// in the webhook is not yet terminal failed/canceled locally (avoiding extra
// FetchIntent calls on duplicate replays of an already-failed refund).
func (m *Manager) failingRefundNeedsDisambiguation(ctx context.Context, intentID string, refunds []WebhookRefund) (bool, error) {
	var reported int64
	if err := m.db.QueryRowContext(ctx, m.rebind(`
		SELECT reported_refunded_amount FROM tjo_payment_intents WHERE id = ?`),
		intentID,
	).Scan(&reported); err != nil {
		return false, err
	}
	if reported > 0 {
		return true, nil
	}
	for _, wr := range refunds {
		if wr.Status != RefundStatusFailed && wr.Status != RefundStatusCanceled {
			continue
		}
		if wr.ProviderRefundID == "" {
			return true, nil
		}
		var status string
		err := m.db.QueryRowContext(ctx, m.rebind(`
			SELECT status FROM tjo_payment_refunds
			WHERE intent_id = ? AND provider_refund_id = ?
			LIMIT 1`),
			intentID, wr.ProviderRefundID,
		).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if RefundStatus(status) != RefundStatusFailed && RefundStatus(status) != RefundStatusCanceled {
			return true, nil
		}
	}
	return false, nil
}

func (m *Manager) hasFailedProviderRefund(ctx context.Context, intentID string) (bool, error) {
	var one int
	err := m.db.QueryRowContext(ctx, m.rebind(`
		SELECT 1
		FROM tjo_payment_refunds
		WHERE intent_id = ?
		  AND status IN ('failed', 'canceled')
		  AND provider_refund_id IS NOT NULL
		LIMIT 1`),
		intentID,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

const sqlStatusRankExpr = `CASE status
	WHEN 'pending' THEN 1
	WHEN 'requires_action' THEN 2
	WHEN 'failed' THEN 3
	WHEN 'authorized' THEN 4
	WHEN 'succeeded' THEN 5
	WHEN 'canceled' THEN 5
	ELSE 0 END`

func (m *Manager) applyUpdate(ctx context.Context, intent *Intent, upd WebhookUpdate) error {
	now := m.clock()
	prevStatus := intent.Status
	driverName := intent.Provider

	nextStatus := intent.Status
	nextFailCode := intent.FailureCode
	nextFailMsg := intent.FailureMessage
	statusChanged := false

	// Narrowly permit adopting a locally canceled pending:<id> placeholder when
	// the provider authoritatively reports that money was actually captured or
	// authorized (for example a late payment_intent.succeeded webhook after
	// Manager.Cancel canceled a placeholder locally). Real provider-canceled
	// intents remain strictly terminal (#236 I1).
	adoptLocallyCanceled := strings.HasPrefix(intent.ProviderID, pendingIntentPrefix) &&
		intent.Status == StatusCanceled &&
		upd.ProviderIntentID != "" &&
		(upd.Status == StatusSucceeded || upd.Status == StatusAuthorized)
	if canAdvanceStatus(intent.Status, upd.Status) || adoptLocallyCanceled {
		nextStatus = upd.Status
		if upd.Status == StatusSucceeded || upd.Status == StatusAuthorized {
			nextFailCode = ""
			nextFailMsg = ""
		} else if upd.Status == StatusFailed {
			nextFailCode = upd.FailureCode
			nextFailMsg = upd.FailureMessage
		}
		statusChanged = true
	}

	nextCaptured := intent.CapturedAmount.Amount
	capturedChanged := false
	if upd.CapturedAmount != nil && *upd.CapturedAmount > nextCaptured {
		nextCaptured = *upd.CapturedAmount
		capturedChanged = true
	} else if nextStatus == StatusSucceeded && nextCaptured == 0 {
		nextCaptured = intent.Amount.Amount
		capturedChanged = true
	}

	provIDChanged := upd.ProviderIntentID != "" && strings.HasPrefix(intent.ProviderID, pendingIntentPrefix)
	provRefChanged := upd.ProviderReference != "" && intent.ProviderReference == ""
	methodChanged := upd.MethodID != "" && intent.MethodID != upd.MethodID

	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if len(upd.Refunds) > 0 || upd.TotalRefundedAmount != nil {
		if err := m.lockIntentTx(ctx, tx, intent.ID); err != nil {
			return err
		}
	}

	var (
		updatedRefund         *Refund
		refundsTouched        bool
		newlyInsertedRefunded int64
	)

	for _, wr := range upd.Refunds {
		if wr.ProviderRefundID == "" {
			continue
		}
		existing, rErr := m.getRefundByProviderIDTx(ctx, tx, driverName, wr.ProviderRefundID)
		if errors.Is(rErr, ErrNotFound) && wr.LocalRefundID != "" {
			existing, rErr = m.getRefundByIDTx(ctx, tx, wr.LocalRefundID, intent.ID)
		}
		if errors.Is(rErr, ErrNotFound) && wr.IdempotencyKey != "" {
			existing, rErr = m.getRefundByIdempotencyKeyTx(ctx, tx, intent.ID, wr.IdempotencyKey)
		}
		matchedByAttempt := false
		if errors.Is(rErr, ErrNotFound) {
			existing, rErr = m.findRefundByProviderAttemptTx(ctx, tx, intent.ID, wr.ProviderRefundID)
			if rErr == nil {
				matchedByAttempt = true
			}
		}
		if errors.Is(rErr, ErrNotFound) && !wr.MetadataTracked && wr.LocalRefundID == "" && wr.IdempotencyKey == "" {
			// Fallback ONLY for drivers that do not attach per-refund metadata
			// (such as FakeDriver): adopt an orphan pending row matching this
			// intent and amount. Drivers that always send metadata (Stripe) set
			// MetadataTracked=true so a dashboard refund never steals our row.
			existing, rErr = m.findOrphanPendingRefundTx(ctx, tx, intent.ID, wr.Amount)
		}

		if errors.Is(rErr, ErrNotFound) {
			refStatus := wr.Status
			if refStatus == "" {
				refStatus = RefundStatusSucceeded
			}
			rec := &Refund{
				ID:               newID("re"),
				IntentID:         intent.ID,
				Provider:         driverName,
				ProviderRefundID: wr.ProviderRefundID,
				IdempotencyKey:   "wh-" + wr.ProviderRefundID,
				Amount:           money.New(wr.Amount, intent.Amount.Currency),
				Status:           refStatus,
				FailureMessage:   wr.FailureMessage,
				CreatedAt:        now,
				UpdatedAt:        now,
			}
			insertSQL := `
				INSERT INTO tjo_payment_refunds
					(id, intent_id, provider, provider_refund_id, idempotency_key, amount, currency, reason, status, failure_message, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)
				ON CONFLICT DO NOTHING`
			if m.dialect == jobs.DialectMySQL {
				insertSQL = `
					INSERT INTO tjo_payment_refunds
						(id, intent_id, provider, provider_refund_id, idempotency_key, amount, currency, reason, status, failure_message, created_at, updated_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)
					ON DUPLICATE KEY UPDATE id = id`
			}
			insRes, insErr := tx.ExecContext(ctx, m.rebind(insertSQL),
				rec.ID, rec.IntentID, rec.Provider, nullString(rec.ProviderRefundID), rec.IdempotencyKey,
				rec.Amount.Amount, rec.Amount.Currency, string(rec.Status), rec.FailureMessage,
				rec.CreatedAt, rec.UpdatedAt,
			)
			if insErr != nil {
				return insErr
			}
			if n, _ := insRes.RowsAffected(); n > 0 {
				updatedRefund = rec
				refundsTouched = true
				newlyInsertedRefunded += rec.Amount.Amount
			}
		} else if rErr == nil {
			// Narrowly permit failed -> succeeded ONLY when a per-refund,
			// provider-verified success matches a row that was failed solely by
			// our local settle-window release (not by a provider rejection),
			// keeping general failed -> succeeded forbidden so stale aggregate
			// charge.refunded events can never resurrect a failed refund.
			settleWindowResurrect := matchedByAttempt &&
				existing.Status == RefundStatusFailed &&
				existing.ProviderRefundID == "" &&
				strings.HasPrefix(existing.FailureMessage, refundSettleWindowReleasePrefix) &&
				wr.Status == RefundStatusSucceeded
			needAttachID := existing.ProviderRefundID == "" && wr.ProviderRefundID != ""
			needStatus := wr.Status != "" && existing.Status != wr.Status && (canTransitionRefund(existing.Status, wr.Status) || settleWindowResurrect)
			if needAttachID || needStatus {
				newStatus := existing.Status
				if needStatus {
					newStatus = wr.Status
				}
				newProvID := existing.ProviderRefundID
				if needAttachID {
					newProvID = wr.ProviderRefundID
				}
				res, err := tx.ExecContext(ctx, m.rebind(`
					UPDATE tjo_payment_refunds
					SET provider_refund_id = ?, status = ?, failure_message = ?, updated_at = ?
					WHERE id = ? AND status = ?`),
					nullString(newProvID), string(newStatus), wr.FailureMessage, now, existing.ID, string(existing.Status),
				)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					existing.ProviderRefundID = newProvID
					existing.Status = newStatus
					existing.FailureMessage = wr.FailureMessage
					existing.UpdatedAt = now
					updatedRefund = existing
					refundsTouched = true
				}
			}
		} else {
			return rErr
		}
	}

	if statusChanged || capturedChanged || provRefChanged || provIDChanged || methodChanged {
		nextRank := statusRank(nextStatus)
		// Enforce monotonic status rank in SQL as well as Go so racing workers
		// can never move an intent backwards, except adopting a locally canceled
		// pending:<id> placeholder when a real provider succeeded/authorized
		// event arrives. failure_code, failure_message, and status come before
		// provider_id so MySQL/MariaDB evaluate CASE against pre-update columns.
		_, err = tx.ExecContext(ctx, m.rebind(`
			UPDATE tjo_payment_intents
			SET failure_code = CASE WHEN (status = 'canceled' AND provider_id LIKE 'pending:%' AND ? IN ('succeeded', 'authorized') AND ? <> '') OR `+sqlStatusRankExpr+` < ? THEN ? ELSE failure_code END,
			    failure_message = CASE WHEN (status = 'canceled' AND provider_id LIKE 'pending:%' AND ? IN ('succeeded', 'authorized') AND ? <> '') OR `+sqlStatusRankExpr+` < ? THEN ? ELSE failure_message END,
			    status = CASE WHEN (status = 'canceled' AND provider_id LIKE 'pending:%' AND ? IN ('succeeded', 'authorized') AND ? <> '') OR `+sqlStatusRankExpr+` < ? THEN ? ELSE status END,
			    provider_id = CASE WHEN ? <> '' AND provider_id LIKE 'pending:%' THEN ? ELSE provider_id END,
			    provider_reference = CASE WHEN ? <> '' AND provider_reference = '' THEN ? ELSE provider_reference END,
			    method_id = CASE WHEN ? <> '' THEN ? ELSE method_id END,
			    captured_amount = CASE WHEN ? > captured_amount THEN ? ELSE captured_amount END,
			    updated_at = ?
			WHERE id = ?`),
			string(nextStatus), upd.ProviderIntentID, nextRank, nextFailCode,
			string(nextStatus), upd.ProviderIntentID, nextRank, nextFailMsg,
			string(nextStatus), upd.ProviderIntentID, nextRank, string(nextStatus),
			upd.ProviderIntentID, upd.ProviderIntentID,
			upd.ProviderReference, upd.ProviderReference,
			upd.MethodID, upd.MethodID,
			nextCaptured, nextCaptured,
			now, intent.ID,
		)
		if err != nil {
			return err
		}
	}

	// Each newly discovered external refund row moves out of the untracked
	// reported_refunded_amount bucket into tjo_payment_refunds so it is never
	// double-counted against an earlier total-only charge.refunded event.
	if newlyInsertedRefunded > 0 {
		_, err = tx.ExecContext(ctx, m.rebind(`
			UPDATE tjo_payment_intents
			SET reported_refunded_amount = CASE
			        WHEN reported_refunded_amount >= ? THEN reported_refunded_amount - ?
			        ELSE 0
			    END,
			    updated_at = ?
			WHERE id = ?`),
			newlyInsertedRefunded, newlyInsertedRefunded, now, intent.ID,
		)
		if err != nil {
			return err
		}
	}

	if len(upd.Refunds) == 0 && upd.TotalRefundedAmount != nil {
		// Account for both currently active refunds and previously accepted
		// provider refunds that later failed, so a stale total-only
		// charge.refunded snapshot can never resurrect a failed refund, while
		// any genuine untracked (e.g. dashboard) refund is recorded in
		// reported_refunded_amount separately from local refund rows.
		var trackedSum int64
		if err := tx.QueryRowContext(ctx, m.rebind(`
			SELECT COALESCE(SUM(amount), 0)
			FROM tjo_payment_refunds
			WHERE intent_id = ?
			  AND (status IN ('pending', 'succeeded')
			       OR (status IN ('failed', 'canceled') AND provider_refund_id IS NOT NULL))`),
			intent.ID,
		).Scan(&trackedSum); err != nil {
			return err
		}
		untracked := *upd.TotalRefundedAmount - trackedSum
		if untracked < 0 {
			untracked = 0
		}
		_, err = tx.ExecContext(ctx, m.rebind(`
			UPDATE tjo_payment_intents
			SET reported_refunded_amount = CASE
			        WHEN ? > reported_refunded_amount THEN ?
			        ELSE reported_refunded_amount
			    END,
			    updated_at = ?
			WHERE id = ?`),
			untracked, untracked, now, intent.ID,
		)
		if err != nil {
			return err
		}
		refundsTouched = true
	}

	if refundsTouched {
		if err := m.recomputeRefundedTx(ctx, tx, intent.ID, now); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	latest, err := m.GetIntent(ctx, intent.ID)
	if err != nil {
		return err
	}
	if statusChanged || capturedChanged {
		m.emit(ctx, Event{
			Type:           "intent.updated",
			PreviousStatus: prevStatus,
			Intent:         cloneIntent(latest),
			Refund:         cloneRefund(updatedRefund),
		})
	} else if updatedRefund != nil || (len(upd.Refunds) == 0 && upd.TotalRefundedAmount != nil) {
		m.emit(ctx, Event{
			Type:   "refund.updated",
			Intent: cloneIntent(latest),
			Refund: cloneRefund(updatedRefund),
		})
	}
	return nil
}

func canTransitionRefund(current, next RefundStatus) bool {
	if current == next {
		return false
	}
	switch current {
	case RefundStatusPending:
		return next == RefundStatusSucceeded || next == RefundStatusFailed || next == RefundStatusCanceled
	case RefundStatusSucceeded:
		return next == RefundStatusFailed || next == RefundStatusCanceled
	default:
		return false
	}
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

package webhook

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
)

const (
	defaultMaxBodyBytes  = 1 << 20 // 1 MiB
	defaultInboundQueue  = "default"
	maxDedupIDLen        = 191
	inboundDedupIndex    = "tjo_inbound_webhooks_dedup"
	inboundReceivedIndex = "tjo_inbound_webhooks_received"
	inboundJobPrefix     = "webhook.inbound."
	inboundJobKeyPrefix  = "webhook-inbound:"

	// inboundInFlightRetryAfter is the Retry-After, in seconds, of the 503
	// for a redelivery that finds another run of its event in flight.
	inboundInFlightRetryAfter = "60"
)

// InboundStatus describes the processing state of a stored inbound webhook.
type InboundStatus string

const (
	InboundStatusPending   InboundStatus = "pending"
	InboundStatusProcessed InboundStatus = "processed"
	InboundStatusFailed    InboundStatus = "failed"
)

// ErrInboundNotFound is returned by Inbound.Find when no stored event matches.
var ErrInboundNotFound = errors.New("webhook: inbound event not found")

// InboundEvent is one verified webhook stored in tjo_inbound_webhooks and
// delivered to the provider's background handler.
type InboundEvent struct {
	ID              string
	Provider        string
	ProviderEventID string
	EventType       string
	Headers         http.Header
	Payload         []byte
	Status          InboundStatus
	Attempts        int
	LastError       string
	ReceivedAt      time.Time
	ProcessedAt     *time.Time
	UpdatedAt       time.Time
}

// HandlerFunc processes a verified inbound webhook event inside a job worker.
// Returning an error causes the job queue to retry with exponential backoff.
type HandlerFunc func(ctx context.Context, event *InboundEvent) error

// Inbound manages inbound webhook verification, durable storage, deduplication
// and background job dispatch.
type Inbound struct {
	db           *sql.DB
	dialect      jobs.Dialect
	jobs         *jobs.JobManager
	maxBodyBytes int64
	queueName    string
	now          func() time.Time
	logger       *slog.Logger

	mu        sync.Mutex
	providers map[string]bool
}

// InboundOption configures NewInbound.
type InboundOption func(*Inbound)

// WithMaxBodyBytes caps the incoming webhook request body size (default 1 MiB).
func WithMaxBodyBytes(n int64) InboundOption {
	return func(in *Inbound) {
		if n > 0 {
			in.maxBodyBytes = n
		}
	}
}

// WithQueue sets the job queue name used for webhook processing jobs (default "default").
func WithQueue(name string) InboundOption {
	return func(in *Inbound) {
		if name != "" {
			in.queueName = name
		}
	}
}

// WithClock overrides the clock used for timestamp verification and timestamps.
func WithClock(now func() time.Time) InboundOption {
	return func(in *Inbound) {
		in.now = now
	}
}

// WithLogger sets the logger used for rejected/failed webhook warnings.
func WithLogger(l *slog.Logger) InboundOption {
	return func(in *Inbound) {
		if l != nil {
			in.logger = l
		}
	}
}

// NewInbound creates an inbound webhook manager backed by db and jm. Call
// Migrate once before handling requests.
func NewInbound(db *sql.DB, dialect jobs.Dialect, jm *jobs.JobManager, opts ...InboundOption) (*Inbound, error) {
	if db == nil {
		return nil, errors.New("webhook: Inbound requires a non-nil *sql.DB")
	}
	if jm == nil {
		return nil, errors.New("webhook: Inbound requires a non-nil *jobs.JobManager")
	}
	in := &Inbound{
		db:           db,
		dialect:      dialect,
		jobs:         jm,
		maxBodyBytes: defaultMaxBodyBytes,
		queueName:    defaultInboundQueue,
		logger:       slog.Default(),
		providers:    make(map[string]bool),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(in)
		}
	}
	return in, nil
}

func (in *Inbound) clock() time.Time {
	if in.now != nil {
		return in.now().UTC()
	}
	return time.Now().UTC()
}

func (in *Inbound) rebind(query string) string {
	if in.dialect != jobs.DialectPostgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

type ddlObject struct {
	name    string
	indexOn string
	ddl     string
}

// Migrate creates tjo_inbound_webhooks and its indexes when missing. It checks
// the catalogue first so a rows-only production role starts cleanly once the
// table exists, and re-checks after an error so concurrent boots on a fresh
// database all succeed.
func (in *Inbound) Migrate(ctx context.Context) error {
	key, collation, err := keyType(ctx, in.db, in.dialect)
	if err != nil {
		return err
	}
	var table string
	switch in.dialect {
	case jobs.DialectPostgres:
		table = `CREATE TABLE tjo_inbound_webhooks (
			id                TEXT PRIMARY KEY,
			provider          TEXT NOT NULL,
			provider_event_id TEXT NOT NULL,
			event_type        TEXT NOT NULL,
			headers           TEXT NOT NULL,
			payload           BYTEA NOT NULL,
			status            TEXT NOT NULL,
			attempts          INTEGER NOT NULL DEFAULT 0,
			last_error        TEXT,
			received_at       TIMESTAMPTZ NOT NULL,
			processed_at      TIMESTAMPTZ,
			updated_at        TIMESTAMPTZ NOT NULL
		)`
	case jobs.DialectMySQL:
		// An exact collation on provider and provider_event_id prevents case-,
		// accent- or trailing-space-insensitive collisions (e.g. evt_AbC vs
		// evt_abc) on MySQL and MariaDB (#444). LONGBLOB stores arbitrary raw bytes without UTF-8 or NUL errors.
		table = `CREATE TABLE tjo_inbound_webhooks (
			id                VARCHAR(191) PRIMARY KEY,
			provider          ` + key + ` NOT NULL,
			provider_event_id ` + key + ` NOT NULL,
			event_type        TEXT NOT NULL,
			headers           MEDIUMTEXT NOT NULL,
			payload           LONGBLOB NOT NULL,
			status            VARCHAR(32) NOT NULL,
			attempts          INT NOT NULL DEFAULT 0,
			last_error        TEXT NULL,
			received_at       DATETIME(6) NOT NULL,
			processed_at      DATETIME(6) NULL,
			updated_at        DATETIME(6) NOT NULL
		)`
	default:
		table = `CREATE TABLE tjo_inbound_webhooks (
			id                TEXT PRIMARY KEY,
			provider          TEXT NOT NULL,
			provider_event_id TEXT NOT NULL,
			event_type        TEXT NOT NULL,
			headers           TEXT NOT NULL,
			payload           BLOB NOT NULL,
			status            TEXT NOT NULL,
			attempts          INTEGER NOT NULL DEFAULT 0,
			last_error        TEXT,
			received_at       DATETIME NOT NULL,
			processed_at      DATETIME,
			updated_at        DATETIME NOT NULL
		)`
	}

	objects := []ddlObject{
		{name: "tjo_inbound_webhooks", ddl: table},
		{
			name:    inboundDedupIndex,
			indexOn: "tjo_inbound_webhooks",
			ddl:     `CREATE UNIQUE INDEX ` + inboundDedupIndex + ` ON tjo_inbound_webhooks (provider, provider_event_id)`,
		},
		{
			name:    inboundReceivedIndex,
			indexOn: "tjo_inbound_webhooks",
			ddl:     `CREATE INDEX ` + inboundReceivedIndex + ` ON tjo_inbound_webhooks (received_at DESC)`,
		},
	}

	if err := ensureSchema(ctx, in.db, in.dialect, objects); err != nil {
		return err
	}
	// A table made before #444 is said how to convert, never converted.
	return adviseKeys(ctx, in.db, in.dialect, collation,
		sqlkeys.Table{Name: "tjo_inbound_webhooks", Columns: []sqlkeys.Column{{Name: "provider", Size: 191}, {Name: "provider_event_id", Size: 191}}})
}

// keyType is the MySQL type of a key column, and its collation: exact, so
// keys compare as on the other databases (#444). Both are "" elsewhere.
func keyType(ctx context.Context, db *sql.DB, dialect jobs.Dialect) (typ, collation string, err error) {
	if dialect != jobs.DialectMySQL {
		return "", "", nil
	}
	if collation, err = sqlkeys.Collation(ctx, db); err != nil {
		return "", "", fmt.Errorf("webhook: migrate: %w", err)
	}
	return sqlkeys.Type(collation, 191), collation, nil
}

// adviseKeys logs, on MySQL, the ALTER that converts key columns an older
// version made.
func adviseKeys(ctx context.Context, db *sql.DB, dialect jobs.Dialect, collation string, tables ...sqlkeys.Table) error {
	if dialect != jobs.DialectMySQL {
		return nil
	}
	return sqlkeys.Advise(ctx, db, "webhook", collation, tables...)
}

// ensureSchema makes every object exist, for Inbound and Outbound: it looks
// for each, creates what is missing, and looks again when a create fails,
// because another instance starting at the same moment may have made it.
func ensureSchema(ctx context.Context, db *sql.DB, dialect jobs.Dialect, objects []ddlObject) error {
	in := &Inbound{db: db, dialect: dialect}
	create := func(q pglock.Querier) error {
		for _, o := range objects {
			// Looking and creating are tried again when they lose to another
			// instance's DDL: MySQL's 1213 (#508).
			if err := sqlerr.Ensure(ctx, q, o.name, o.ddl, func() (bool, error) { return in.schemaHas(ctx, q, o) }); err != nil {
				var look *sqlerr.LookError
				if errors.As(err, &look) {
					return fmt.Errorf("webhook: migrate: looking for %s: %w", o.name, look.Err)
				}
				return fmt.Errorf("webhook: migrate: %w", err)
			}
		}
		return nil
	}
	if in.dialect != jobs.DialectPostgres {
		return create(db)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing is created one instance at a time.
	return pglock.Ensure(ctx, db, pglock.WebhookSchema, func(q pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := in.schemaHas(ctx, q, o); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

func (in *Inbound) schemaHas(ctx context.Context, q pglock.Querier, o ddlObject) (bool, error) {
	var (
		query string
		args  []any
	)
	switch {
	case in.dialect == jobs.DialectPostgres:
		query = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
		args = []any{o.name}
	case in.dialect == jobs.DialectMySQL && o.indexOn != "":
		query = `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`
		args = []any{o.indexOn, o.name}
	case in.dialect == jobs.DialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		args = []any{o.name}
	case o.indexOn != "":
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`
		args = []any{o.name}
	default:
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`
		args = []any{o.name}
	}
	var n int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ProviderOption configures an individual provider handler.
type ProviderOption func(*providerConfig)

type providerConfig struct {
	queue       string
	maxAttempts int
}

// WithProviderQueue overrides the job queue for one provider.
func WithProviderQueue(name string) ProviderOption {
	return func(c *providerConfig) {
		if name != "" {
			c.queue = name
		}
	}
}

// WithProviderMaxAttempts overrides the max job retry attempts for one provider.
func WithProviderMaxAttempts(n int) ProviderOption {
	return func(c *providerConfig) {
		if n > 0 {
			c.maxAttempts = n
		}
	}
}

type validatableVerifier interface {
	Validate() error
}

// Handler registers a provider's background job processor and returns an
// http.Handler ready to mount under /webhooks/ on the app router (for example
// app.HTTP.Router.Post("/webhooks/stripe", h.ServeHTTP)).
//
// Each request is verified with verifier, stored and deduplicated atomically
// in tjo_inbound_webhooks alongside EnqueueTx in one SQL transaction, and
// answered with 202 Accepted (or 200 OK for duplicates) so slow business logic
// never stalls the provider's delivery timeout. A redelivery of an event that
// has failed for good is run again (202), or answered 503 with Retry-After
// while another run of it is still in flight.
func (in *Inbound) Handler(provider string, verifier Verifier, fn HandlerFunc, opts ...ProviderOption) (http.Handler, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil, errors.New("webhook: provider name cannot be empty")
	}
	if len(provider) > maxDedupIDLen {
		return nil, fmt.Errorf("webhook: provider name exceeds %d bytes", maxDedupIDLen)
	}
	if verifier == nil {
		return nil, errors.New("webhook: verifier cannot be nil")
	}
	if vv, ok := verifier.(validatableVerifier); ok {
		if err := vv.Validate(); err != nil {
			return nil, fmt.Errorf("webhook: provider %q: %w", provider, err)
		}
	}
	if fn == nil {
		return nil, errors.New("webhook: handler function cannot be nil")
	}

	in.mu.Lock()
	if in.providers[provider] {
		in.mu.Unlock()
		return nil, fmt.Errorf("webhook: provider %q is already registered", provider)
	}
	in.providers[provider] = true
	in.mu.Unlock()

	pcfg := providerConfig{
		queue:       in.queueName,
		maxAttempts: 5,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&pcfg)
		}
	}

	jobType := inboundJobPrefix + provider
	in.jobs.RegisterHandlerFunc(jobType, func(ctx context.Context, job *jobs.Job) error {
		return in.processJob(ctx, job, fn)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in.serveInbound(w, r, provider, verifier, jobType, pcfg)
	}), nil
}

func (in *Inbound) serveInbound(w http.ResponseWriter, r *http.Request, provider string, verifier Verifier, jobType string, pcfg providerConfig) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeWebhookJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var body []byte
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, in.maxBodyBytes+1))
		_ = r.Body.Close()
		if err != nil {
			in.logger.Warn("webhook: could not read inbound body", "provider", provider, "error", err)
			writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		if int64(len(raw)) > in.maxBodyBytes {
			in.logger.Warn("webhook: inbound body too large", "provider", provider, "limit", in.maxBodyBytes)
			writeWebhookJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body too large"})
			return
		}
		body = raw
	}

	now := in.clock()
	verified, err := verifier.Verify(r, body, now)
	if err != nil {
		in.logger.Warn("webhook: rejected inbound webhook",
			"provider", provider,
			"remote_addr", r.RemoteAddr,
			"error", err,
		)
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": publicVerifyError(err)})
		return
	}
	if strings.TrimSpace(verified.ID) == "" {
		in.logger.Warn("webhook: rejected inbound webhook without event id", "provider", provider)
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "missing webhook event id"})
		return
	}

	dedupID := normalizeDedupID(verified.ID)
	rowID, err := randomHexID()
	if err != nil {
		in.logger.Error("webhook: id generation failed", "provider", provider, "error", err)
		writeWebhookJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	hdrJSON, err := json.Marshal(sanitizeInboundHeaders(r.Header))
	if err != nil {
		writeWebhookJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	d := delivery{provider: provider, jobType: jobType, pcfg: pcfg, event: verified, dedupID: dedupID}

	// Atomically store the raw event (deduplicating on provider + event ID)
	// and enqueue its processing job inside ONE SQL transaction.
	tx, err := in.beginTx(r.Context())
	if err != nil {
		in.logger.Error("webhook: could not start transaction", "provider", provider, "error", err)
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "storage unavailable"})
		return
	}
	defer tx.Rollback()

	inserted, err := in.insertEventTx(r.Context(), tx, rowID, provider, dedupID, verified.EventType, string(hdrJSON), body, now)
	if err != nil {
		in.logger.Error("webhook: could not store inbound event", "provider", provider, "event_id", dedupID, "error", err)
		writeWebhookJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not store webhook"})
		return
	}
	if !inserted {
		// Ended before the redelivery is looked at. On MySQL the failed
		// INSERT holds a shared lock on the duplicate's index record, and a
		// re-arm asking for an exclusive one in the same transaction
		// deadlocked two concurrent duplicates (1213, #337).
		_ = tx.Rollback()
		in.serveRedelivery(r.Context(), w, d, now)
		return
	}
	in.enqueueAndCommit(r.Context(), w, tx, d, rowID)
}

// delivery is a verified request on its way to the store and the queue.
type delivery struct {
	provider string
	jobType  string
	pcfg     providerConfig
	event    VerifiedEvent
	dedupID  string
}

// serveRedelivery answers a delivery of an event that is stored already. A
// failed event is run again; it used to be answered 200 duplicate like the
// rest, and was lost unless someone pressed Retry in ops (#337).
func (in *Inbound) serveRedelivery(ctx context.Context, w http.ResponseWriter, d delivery, now time.Time) {
	tx, err := in.beginTx(ctx)
	if err != nil {
		in.logger.Error("webhook: could not start transaction", "provider", d.provider, "error", err)
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "storage unavailable"})
		return
	}
	defer tx.Rollback()

	rowID, err := in.rearmFailedTx(ctx, tx, d.provider, d.dedupID, now)
	if err != nil {
		in.logger.Error("webhook: could not re-arm failed inbound event", "provider", d.provider, "event_id", d.dedupID, "error", err)
		writeWebhookJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not store webhook"})
		return
	}
	if rowID == "" {
		// Processed, or pending with its job still to run: answer 200 OK so
		// the provider stops retrying.
		writeWebhookJSON(w, http.StatusOK, map[string]string{
			"status":   "duplicate",
			"event_id": d.event.ID,
		})
		return
	}
	in.enqueueAndCommit(ctx, w, tx, d, rowID)
}

// enqueueAndCommit enqueues the processing job for the stored event rowID in
// tx and commits. 202 means this request enqueued the job that will run.
func (in *Inbound) enqueueAndCommit(ctx context.Context, w http.ResponseWriter, tx *sql.Tx, d delivery, rowID string) {
	job := processingJob(d.jobType, d.pcfg, rowID, d.provider, d.event)
	if err := in.jobs.EnqueueTx(ctx, tx, job); err != nil {
		in.logger.Error("webhook: could not enqueue processing job", "provider", d.provider, "event_id", d.dedupID, "error", err)
		writeWebhookJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not enqueue webhook"})
		return
	}
	if job.Deduplicated {
		// Another job for this event is live: an ops Retry, or the job that
		// has just marked the event failed and not yet been settled by its
		// worker. That job may still fail for good, so 202 here, with the row
		// pending and no job of its own, could lose the event. Leave the row
		// failed and have the provider come back once that job has ended.
		_ = tx.Rollback()
		w.Header().Set("Retry-After", inboundInFlightRetryAfter)
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":    "event is being processed, retry later",
			"event_id": d.event.ID,
		})
		return
	}

	if err := tx.Commit(); err != nil {
		in.logger.Error("webhook: could not commit inbound event", "provider", d.provider, "event_id", d.dedupID, "error", err)
		writeWebhookJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not commit webhook"})
		return
	}

	writeWebhookJSON(w, http.StatusAccepted, map[string]string{
		"status":   "accepted",
		"id":       rowID,
		"event_id": d.event.ID,
	})
}

// processingJob is the job that runs the provider's handler for the stored
// event rowID. Its unique key allows one live job per event, so a redelivery
// and an ops Retry of the event's old job cannot run it twice at once.
func processingJob(jobType string, pcfg providerConfig, rowID, provider string, verified VerifiedEvent) *jobs.Job {
	return jobs.NewJob(jobType, pcfg.queue, map[string]interface{}{
		"webhook_id": rowID,
		"provider":   provider,
		"event_id":   verified.ID,
		"event_type": verified.EventType,
	}).WithMaxAttempts(pcfg.maxAttempts).WithUniqueKey(inboundJobKeyPrefix + rowID)
}

// rearmFailedTx sets a failed event back to pending and returns its id, or ""
// when the event is not failed. The update comes first so that SQLite takes
// its write lock at once, rather than a read lock that two concurrent
// redeliveries then both fail to upgrade. It changes status, so the winner of
// two concurrent redeliveries counts 1 on MySQL with or without
// clientFoundRows, and the loser 0.
func (in *Inbound) rearmFailedTx(ctx context.Context, tx *sql.Tx, provider, eventID string, now time.Time) (string, error) {
	res, err := tx.ExecContext(ctx, in.rebind(
		`UPDATE tjo_inbound_webhooks SET status = ?, last_error = NULL, updated_at = ?
		 WHERE provider = ? AND provider_event_id = ? AND status = ?`),
		string(InboundStatusPending), now, provider, eventID, string(InboundStatusFailed))
	if err != nil {
		return "", err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return "", err
	}
	var id string
	err = tx.QueryRowContext(ctx, in.rebind(
		`SELECT id FROM tjo_inbound_webhooks WHERE provider = ? AND provider_event_id = ?`),
		provider, eventID).Scan(&id)
	return id, err
}

func publicVerifyError(err error) string {
	switch {
	case errors.Is(err, ErrTimestampOutOfRange):
		return "webhook timestamp outside tolerance"
	case errors.Is(err, ErrMissingEventID):
		return "missing webhook event id"
	default:
		return "invalid webhook signature"
	}
}

func (in *Inbound) beginTx(ctx context.Context) (*sql.Tx, error) {
	if in.dialect == jobs.DialectSQLite {
		return in.db.BeginTx(ctx, nil)
	}
	return in.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

func (in *Inbound) insertEventTx(ctx context.Context, tx *sql.Tx, id, provider, eventID, eventType, headers string, payload []byte, now time.Time) (bool, error) {
	const cols = `(id, provider, provider_event_id, event_type, headers, payload, status, attempts, received_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`
	if in.dialect == jobs.DialectMySQL {
		// Use a plain INSERT and catch duplicate-key error 1062 rather than
		// ON DUPLICATE KEY UPDATE id = id, which reports RowsAffected == 1
		// under clientFoundRows=true and would enqueue a duplicate job.
		_, err := tx.ExecContext(ctx, `INSERT INTO tjo_inbound_webhooks `+cols,
			id, provider, eventID, eventType, headers, payload, string(InboundStatusPending), now, now)
		if err != nil {
			var myErr *mysql.MySQLError
			if errors.As(err, &myErr) && myErr.Number == 1062 {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}

	query := in.rebind(`INSERT INTO tjo_inbound_webhooks ` + cols + ` ON CONFLICT (provider, provider_event_id) DO NOTHING`)
	res, err := tx.ExecContext(ctx, query,
		id, provider, eventID, eventType, headers, payload, string(InboundStatusPending), now, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (in *Inbound) processJob(ctx context.Context, job *jobs.Job, fn HandlerFunc) (retErr error) {
	webhookID, _ := job.Payload["webhook_id"].(string)
	if webhookID == "" {
		return errors.New("webhook: job payload missing webhook_id")
	}

	ev, err := in.Find(ctx, webhookID)
	if err != nil {
		return err
	}
	if ev.Status == InboundStatusProcessed {
		// Already processed on an earlier delivery (at-least-once job guard).
		return nil
	}

	defer func() {
		if rec := recover(); rec != nil {
			retErr = fmt.Errorf("webhook: handler panicked: %v", rec)
		}
		now := in.clock()
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if retErr == nil {
			if _, err := in.db.ExecContext(saveCtx, in.rebind(
				`UPDATE tjo_inbound_webhooks
				 SET status = ?, attempts = attempts + 1, last_error = NULL, processed_at = ?, updated_at = ?
				 WHERE id = ?`),
				string(InboundStatusProcessed), now, now, webhookID); err != nil {
				in.logger.Error("webhook: could not mark inbound event processed", "id", webhookID, "error", err)
			}
			return
		}
		nextStatus := InboundStatusPending
		if job.Attempts >= job.MaxAttempts {
			nextStatus = InboundStatusFailed
		}
		// Never over a processed row. A worker that lost its lease can end
		// after another worker has handled the event, and a failed row is
		// one the next redelivery runs again (#337).
		if _, err := in.db.ExecContext(saveCtx, in.rebind(
			`UPDATE tjo_inbound_webhooks
			 SET status = ?, attempts = attempts + 1, last_error = ?, updated_at = ?
			 WHERE id = ? AND status <> ?`),
			string(nextStatus), retErr.Error(), now, webhookID, string(InboundStatusProcessed)); err != nil {
			in.logger.Error("webhook: could not record inbound event failure", "id", webhookID, "error", err)
		}
	}()

	return fn(ctx, ev)
}

// Prune strips payload, headers and last_error from processed inbound webhooks
// received more than olderThan ago while keeping the slim (provider,
// provider_event_id) dedup row intact so timestamp-less providers (such as
// GitHub) remain permanently protected against replays. Pending and failed
// rows are never pruned.
func (in *Inbound) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("webhook: Prune requires a positive duration")
	}
	now := in.clock()
	cutoff := now.Add(-olderThan)
	res, err := in.db.ExecContext(ctx, in.rebind(
		`UPDATE tjo_inbound_webhooks
		 SET payload = ?, headers = '{}', last_error = NULL, updated_at = ?
		 WHERE status = ? AND received_at < ?
		   AND (LENGTH(payload) > 0 OR headers <> '{}')`),
		[]byte{}, now, string(InboundStatusProcessed), cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Find returns one stored inbound webhook by its internal ID, or ErrInboundNotFound.
func (in *Inbound) Find(ctx context.Context, id string) (*InboundEvent, error) {
	row := in.db.QueryRowContext(ctx, in.rebind(
		`SELECT id, provider, provider_event_id, event_type, headers, payload,
		        status, attempts, last_error, received_at, processed_at, updated_at
		 FROM tjo_inbound_webhooks WHERE id = ?`), id)
	ev, err := scanInboundEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInboundNotFound
	}
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// Recent returns the most recently received inbound webhooks, newest first.
func (in *Inbound) Recent(ctx context.Context, limit int) ([]InboundEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := in.db.QueryContext(ctx, in.rebind(
		`SELECT id, provider, provider_event_id, event_type, headers, payload,
		        status, attempts, last_error, received_at, processed_at, updated_at
		 FROM tjo_inbound_webhooks ORDER BY received_at DESC LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []InboundEvent
	for rows.Next() {
		ev, err := scanInboundEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanInboundEvent(s rowScanner) (InboundEvent, error) {
	var (
		ev        InboundEvent
		hdrJSON   string
		payload   []byte
		status    string
		lastErr   sql.NullString
		processed sql.NullTime
	)
	if err := s.Scan(
		&ev.ID, &ev.Provider, &ev.ProviderEventID, &ev.EventType,
		&hdrJSON, &payload, &status, &ev.Attempts, &lastErr,
		&ev.ReceivedAt, &processed, &ev.UpdatedAt,
	); err != nil {
		return InboundEvent{}, err
	}
	ev.Status = InboundStatus(status)
	ev.Payload = payload
	ev.LastError = lastErr.String
	if processed.Valid {
		t := processed.Time
		ev.ProcessedAt = &t
	}
	if hdrJSON != "" {
		_ = json.Unmarshal([]byte(hdrJSON), &ev.Headers)
	}
	return ev, nil
}

func normalizeDedupID(id string) string {
	if len(id) <= maxDedupIDLen {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func randomHexID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

var redactedInboundHeaders = map[string]bool{
	"Authorization":       true,
	"Proxy-Authorization": true,
	"Cookie":              true,
}

func sanitizeInboundHeaders(src http.Header) http.Header {
	out := make(http.Header, len(src))
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		if redactedInboundHeaders[canon] {
			continue
		}
		out[canon] = append([]string(nil), vals...)
	}
	return out
}

func writeWebhookJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

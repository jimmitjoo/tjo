package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/jobs"
)

const (
	defaultOutboundQueue       = "default"
	defaultOutboundMaxAttempts = 5
	defaultDisableAfter        = 5
	defaultOutboundTimeout     = 10 * time.Second
	maxResponseExcerptBytes    = 1024
	outboundJobType            = "webhook.outbound.deliver"

	endpointsSubscriberIndex = "tjo_webhook_endpoints_subscriber"
	deliveriesCreatedIndex   = "tjo_webhook_deliveries_created"
	deliveriesEndpointIndex  = "tjo_webhook_deliveries_endpoint"
)

// DeliveryStatus describes the state of an outbound webhook delivery.
type DeliveryStatus string

const (
	DeliveryStatusPending   DeliveryStatus = "pending"
	DeliveryStatusDelivered DeliveryStatus = "delivered"
	DeliveryStatusFailed    DeliveryStatus = "failed"
	DeliveryStatusDisabled  DeliveryStatus = "disabled"
)

var (
	// ErrEndpointNotFound is returned when no outbound endpoint matches the ID.
	ErrEndpointNotFound = errors.New("webhook: endpoint not found")

	// ErrInvalidEndpointURL is returned when an endpoint URL fails scheme or
	// SSRF host validation.
	ErrInvalidEndpointURL = errors.New("webhook: invalid endpoint URL")
)

// Endpoint is a subscriber's registered outbound webhook target.
type Endpoint struct {
	ID                  string
	SubscriberID        string
	URL                 string
	Secret              string
	Events              []string
	Disabled            bool
	DisabledReason      string
	ConsecutiveFailures int
	DisabledAt          *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// EndpointInput describes a new outbound webhook endpoint to register.
type EndpointInput struct {
	SubscriberID string
	URL          string
	Secret       string
	Events       []string // empty or ["*"] subscribes to all event types
}

// Delivery is one outbound webhook delivery record in tjo_webhook_deliveries.
type Delivery struct {
	ID             string
	EndpointID     string
	EndpointURL    string
	SubscriberID   string
	EventType      string
	Payload        []byte
	Status         DeliveryStatus
	Attempts       int
	ResponseStatus int
	ResponseBody   string
	LastError      string
	DeliveredAt    *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// OutboundEnvelope is the JSON body signed and posted to subscriber endpoints.
type OutboundEnvelope struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Timestamp int64           `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

// GenerateSecret returns a random 256-bit webhook signing secret ("whsec_...").
func GenerateSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "whsec_" + hex.EncodeToString(b[:]), nil
}

// Outbound manages subscriber webhook endpoints, signed delivery via the job
// queue, automatic disabling after repeated failure, and the delivery log.
type Outbound struct {
	db                *sql.DB
	dialect           jobs.Dialect
	jobs              *jobs.JobManager
	client            *http.Client
	queueName         string
	maxAttempts       int
	disableAfter      int
	allowInsecureHTTP bool
	allowPrivateURLs  bool
	now               func() time.Time
	logger            *slog.Logger
}

// OutboundOption configures NewOutbound.
type OutboundOption func(*Outbound)

// WithOutboundHTTPClient injects a custom *http.Client (for example one backed
// by httpclient.NewFake() in tests). Redirects are still disabled so a remote
// endpoint cannot redirect onto internal addresses.
func WithOutboundHTTPClient(c *http.Client) OutboundOption {
	return func(o *Outbound) {
		if c != nil {
			cp := *c
			cp.CheckRedirect = noRedirects
			o.client = &cp
		}
	}
}

// WithOutboundQueue sets the job queue name for delivery jobs (default "default").
func WithOutboundQueue(name string) OutboundOption {
	return func(o *Outbound) {
		if name != "" {
			o.queueName = name
		}
	}
}

// WithOutboundMaxAttempts sets how many attempts each delivery job makes before
// failing permanently (default 5).
func WithOutboundMaxAttempts(n int) OutboundOption {
	return func(o *Outbound) {
		if n > 0 {
			o.maxAttempts = n
		}
	}
}

// WithDisableAfterFailures sets how many consecutive failed delivery attempts
// automatically disable an endpoint (default 5). Pass 0 to disable auto-disable.
func WithDisableAfterFailures(n int) OutboundOption {
	return func(o *Outbound) {
		if n >= 0 {
			o.disableAfter = n
		}
	}
}

// WithAllowInsecureHTTP allows plain http:// endpoint URLs (for local
// development or tests; production endpoints should use https://).
func WithAllowInsecureHTTP() OutboundOption {
	return func(o *Outbound) { o.allowInsecureHTTP = true }
}

// WithAllowPrivateURLs allows loopback and RFC 1918 private endpoint addresses
// (for local development or tests; disabled by default to prevent SSRF).
func WithAllowPrivateURLs() OutboundOption {
	return func(o *Outbound) { o.allowPrivateURLs = true }
}

// WithOutboundClock overrides the clock used for signing timestamps and records.
func WithOutboundClock(now func() time.Time) OutboundOption {
	return func(o *Outbound) { o.now = now }
}

// WithOutboundLogger sets the logger for outbound delivery warnings.
func WithOutboundLogger(l *slog.Logger) OutboundOption {
	return func(o *Outbound) {
		if l != nil {
			o.logger = l
		}
	}
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewOutbound creates an outbound webhook dispatcher wired to db and jm, and
// registers the delivery job handler on jm. Call Migrate once before use.
func NewOutbound(db *sql.DB, dialect jobs.Dialect, jm *jobs.JobManager, opts ...OutboundOption) (*Outbound, error) {
	if db == nil {
		return nil, errors.New("webhook: Outbound requires a non-nil *sql.DB")
	}
	if jm == nil {
		return nil, errors.New("webhook: Outbound requires a non-nil *jobs.JobManager")
	}
	o := &Outbound{
		db:           db,
		dialect:      dialect,
		jobs:         jm,
		queueName:    defaultOutboundQueue,
		maxAttempts:  defaultOutboundMaxAttempts,
		disableAfter: defaultDisableAfter,
		logger:       slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	if o.client == nil {
		// Job retries handle backoff across minutes/hours, so the HTTP client
		// itself does one attempt per job run with SSRF-checked dialing and no
		// redirects.
		rt := newSafeTransport(o.allowPrivateURLs)
		c := httpclient.New(
			httpclient.WithTimeout(defaultOutboundTimeout),
			httpclient.WithRetries(0),
			httpclient.WithTransport(rt),
			httpclient.WithLogger(o.logger),
		)
		c.CheckRedirect = noRedirects
		o.client = c
	}

	jm.RegisterHandlerFunc(outboundJobType, o.deliverJob)
	return o, nil
}

func newSafeTransport(allowPrivate bool) http.RoundTripper {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if allowPrivate {
		tr.DialContext = dialer.DialContext
		return tr
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if isBlockedIP(ip.IP) {
				return nil, fmt.Errorf("%w: resolved to non-public IP %s", ErrInvalidEndpointURL, ip.IP)
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			return nil, fmt.Errorf("%w: no addresses for %s", ErrInvalidEndpointURL, host)
		}
		return nil, lastErr
	}
	return tr
}

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
)

func isBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		cgnatPrefix.Contains(addr) ||
		benchmarkPrefix.Contains(addr)
}

func (o *Outbound) validateURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%w: URL cannot be empty", ErrInvalidEndpointURL)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: malformed URL", ErrInvalidEndpointURL)
	}
	if u.User != nil {
		return fmt.Errorf("%w: userinfo is not allowed in webhook URLs", ErrInvalidEndpointURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !o.allowInsecureHTTP {
			return fmt.Errorf("%w: scheme must be https", ErrInvalidEndpointURL)
		}
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidEndpointURL, u.Scheme)
	}

	if !o.allowPrivateURLs {
		host := strings.ToLower(u.Hostname())
		if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
			strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return fmt.Errorf("%w: local host %q is not allowed", ErrInvalidEndpointURL, host)
		}
		if ip := net.ParseIP(host); ip != nil && isBlockedIP(ip) {
			return fmt.Errorf("%w: non-public IP %q is not allowed", ErrInvalidEndpointURL, host)
		}
	}
	return nil
}

func (o *Outbound) clock() time.Time {
	if o.now != nil {
		return o.now().UTC()
	}
	return time.Now().UTC()
}

func (o *Outbound) rebind(query string) string {
	if o.dialect != jobs.DialectPostgres {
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

// Migrate creates tjo_webhook_endpoints, tjo_webhook_deliveries and their
// indexes when missing. Checks the catalogue first so Postgres rows-only roles
// and concurrent startups succeed cleanly.
func (o *Outbound) Migrate(ctx context.Context) error {
	var endpointsDDL, deliveriesDDL string
	switch o.dialect {
	case jobs.DialectPostgres:
		endpointsDDL = `CREATE TABLE tjo_webhook_endpoints (
			id                   TEXT PRIMARY KEY,
			subscriber_id        TEXT NOT NULL,
			url                  TEXT NOT NULL,
			secret               TEXT NOT NULL,
			events               TEXT NOT NULL,
			disabled             INTEGER NOT NULL DEFAULT 0,
			disabled_reason      TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			disabled_at          TIMESTAMPTZ,
			created_at           TIMESTAMPTZ NOT NULL,
			updated_at           TIMESTAMPTZ NOT NULL
		)`
		deliveriesDDL = `CREATE TABLE tjo_webhook_deliveries (
			id              TEXT PRIMARY KEY,
			endpoint_id     TEXT NOT NULL,
			subscriber_id   TEXT NOT NULL,
			event_type      TEXT NOT NULL,
			payload         BYTEA NOT NULL,
			status          TEXT NOT NULL,
			attempts        INTEGER NOT NULL DEFAULT 0,
			response_status INTEGER NOT NULL DEFAULT 0,
			response_body   TEXT,
			last_error      TEXT,
			delivered_at    TIMESTAMPTZ,
			created_at      TIMESTAMPTZ NOT NULL,
			updated_at      TIMESTAMPTZ NOT NULL
		)`
	case jobs.DialectMySQL:
		endpointsDDL = `CREATE TABLE tjo_webhook_endpoints (
			id                   VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin PRIMARY KEY,
			subscriber_id        VARCHAR(191) NOT NULL,
			url                  TEXT NOT NULL,
			secret               TEXT NOT NULL,
			events               TEXT NOT NULL,
			disabled             INT NOT NULL DEFAULT 0,
			disabled_reason      TEXT NULL,
			consecutive_failures INT NOT NULL DEFAULT 0,
			disabled_at          DATETIME(6) NULL,
			created_at           DATETIME(6) NOT NULL,
			updated_at           DATETIME(6) NOT NULL
		)`
		deliveriesDDL = `CREATE TABLE tjo_webhook_deliveries (
			id              VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin PRIMARY KEY,
			endpoint_id     VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
			subscriber_id   VARCHAR(191) NOT NULL,
			event_type      TEXT NOT NULL,
			payload         LONGBLOB NOT NULL,
			status          VARCHAR(32) NOT NULL,
			attempts        INT NOT NULL DEFAULT 0,
			response_status INT NOT NULL DEFAULT 0,
			response_body   TEXT NULL,
			last_error      TEXT NULL,
			delivered_at    DATETIME(6) NULL,
			created_at      DATETIME(6) NOT NULL,
			updated_at      DATETIME(6) NOT NULL
		)`
	default:
		endpointsDDL = `CREATE TABLE tjo_webhook_endpoints (
			id                   TEXT PRIMARY KEY,
			subscriber_id        TEXT NOT NULL,
			url                  TEXT NOT NULL,
			secret               TEXT NOT NULL,
			events               TEXT NOT NULL,
			disabled             INTEGER NOT NULL DEFAULT 0,
			disabled_reason      TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			disabled_at          DATETIME,
			created_at           DATETIME NOT NULL,
			updated_at           DATETIME NOT NULL
		)`
		deliveriesDDL = `CREATE TABLE tjo_webhook_deliveries (
			id              TEXT PRIMARY KEY,
			endpoint_id     TEXT NOT NULL,
			subscriber_id   TEXT NOT NULL,
			event_type      TEXT NOT NULL,
			payload         BLOB NOT NULL,
			status          TEXT NOT NULL,
			attempts        INTEGER NOT NULL DEFAULT 0,
			response_status INTEGER NOT NULL DEFAULT 0,
			response_body   TEXT,
			last_error      TEXT,
			delivered_at    DATETIME,
			created_at      DATETIME NOT NULL,
			updated_at      DATETIME NOT NULL
		)`
	}

	objects := []ddlObject{
		{name: "tjo_webhook_endpoints", ddl: endpointsDDL},
		{name: "tjo_webhook_deliveries", ddl: deliveriesDDL},
		{
			name:    endpointsSubscriberIndex,
			indexOn: "tjo_webhook_endpoints",
			ddl:     `CREATE INDEX ` + endpointsSubscriberIndex + ` ON tjo_webhook_endpoints (subscriber_id, disabled)`,
		},
		{
			name:    deliveriesCreatedIndex,
			indexOn: "tjo_webhook_deliveries",
			ddl:     `CREATE INDEX ` + deliveriesCreatedIndex + ` ON tjo_webhook_deliveries (created_at DESC)`,
		},
		{
			name:    deliveriesEndpointIndex,
			indexOn: "tjo_webhook_deliveries",
			ddl:     `CREATE INDEX ` + deliveriesEndpointIndex + ` ON tjo_webhook_deliveries (endpoint_id, created_at DESC)`,
		},
	}

	checker := &Inbound{db: o.db, dialect: o.dialect}
	for _, obj := range objects {
		exists, err := checker.schemaHas(ctx, obj)
		if err != nil {
			return fmt.Errorf("webhook: migrate: looking for %s: %w", obj.name, err)
		}
		if exists {
			continue
		}
		if _, err := o.db.ExecContext(ctx, obj.ddl); err != nil {
			if again, checkErr := checker.schemaHas(ctx, obj); checkErr == nil && again {
				continue
			}
			return fmt.Errorf("webhook: migrate: %w", err)
		}
	}
	return nil
}

// CreateEndpoint registers a subscriber's outbound webhook endpoint.
func (o *Outbound) CreateEndpoint(ctx context.Context, in EndpointInput) (*Endpoint, error) {
	sub := strings.TrimSpace(in.SubscriberID)
	if sub == "" {
		return nil, errors.New("webhook: SubscriberID cannot be empty")
	}
	if err := o.validateURL(in.URL); err != nil {
		return nil, err
	}
	if in.Secret == "" {
		return nil, ErrNoSigningSecret
	}

	events := make([]string, 0, len(in.Events))
	for _, ev := range in.Events {
		ev = strings.TrimSpace(ev)
		if ev != "" {
			events = append(events, ev)
		}
	}
	eventsJSON, err := json.Marshal(events)
	if err != nil {
		return nil, err
	}

	id, err := randomHexID()
	if err != nil {
		return nil, err
	}
	now := o.clock()

	if _, err := o.db.ExecContext(ctx, o.rebind(
		`INSERT INTO tjo_webhook_endpoints
		 (id, subscriber_id, url, secret, events, disabled, consecutive_failures, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, 0, 0, ?, ?)`),
		id, sub, strings.TrimSpace(in.URL), in.Secret, string(eventsJSON), now, now); err != nil {
		return nil, err
	}

	return &Endpoint{
		ID:           id,
		SubscriberID: sub,
		URL:          strings.TrimSpace(in.URL),
		Secret:       in.Secret,
		Events:       events,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// FindEndpoint returns an outbound endpoint by ID, or ErrEndpointNotFound.
func (o *Outbound) FindEndpoint(ctx context.Context, id string) (*Endpoint, error) {
	row := o.db.QueryRowContext(ctx, o.rebind(
		`SELECT id, subscriber_id, url, secret, events, disabled, disabled_reason,
		        consecutive_failures, disabled_at, created_at, updated_at
		 FROM tjo_webhook_endpoints WHERE id = ?`), id)
	ep, err := scanEndpoint(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEndpointNotFound
	}
	if err != nil {
		return nil, err
	}
	return &ep, nil
}

func (o *Outbound) endpointExists(ctx context.Context, id string) (bool, error) {
	var one int
	err := o.db.QueryRowContext(ctx, o.rebind(
		`SELECT 1 FROM tjo_webhook_endpoints WHERE id = ?`), id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// DisableEndpoint manually disables an endpoint so no further deliveries are sent to it.
func (o *Outbound) DisableEndpoint(ctx context.Context, id, reason string) error {
	now := o.clock()
	res, err := o.db.ExecContext(ctx, o.rebind(
		`UPDATE tjo_webhook_endpoints
		 SET disabled = 1, disabled_reason = ?, disabled_at = ?, updated_at = ?
		 WHERE id = ?`),
		reason, now, now, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		exists, existsErr := o.endpointExists(ctx, id)
		if existsErr != nil {
			return existsErr
		}
		if !exists {
			return ErrEndpointNotFound
		}
	}
	return nil
}

// EnableEndpoint re-enables a disabled endpoint and resets its failure counter.
func (o *Outbound) EnableEndpoint(ctx context.Context, id string) error {
	now := o.clock()
	res, err := o.db.ExecContext(ctx, o.rebind(
		`UPDATE tjo_webhook_endpoints
		 SET disabled = 0, disabled_reason = NULL, disabled_at = NULL,
		     consecutive_failures = 0, updated_at = ?
		 WHERE id = ?`),
		now, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		exists, existsErr := o.endpointExists(ctx, id)
		if existsErr != nil {
			return existsErr
		}
		if !exists {
			return ErrEndpointNotFound
		}
	}
	return nil
}

// RotateSecret replaces an endpoint's signing secret.
func (o *Outbound) RotateSecret(ctx context.Context, id, newSecret string) error {
	if newSecret == "" {
		return ErrNoSigningSecret
	}
	now := o.clock()
	res, err := o.db.ExecContext(ctx, o.rebind(
		`UPDATE tjo_webhook_endpoints SET secret = ?, updated_at = ? WHERE id = ?`),
		newSecret, now, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		exists, existsErr := o.endpointExists(ctx, id)
		if existsErr != nil {
			return existsErr
		}
		if !exists {
			return ErrEndpointNotFound
		}
	}
	return nil
}

// Dispatch serializes an event and enqueues signed delivery jobs for every
// active endpoint belonging to subscriberID that subscribes to eventType.
func (o *Outbound) Dispatch(ctx context.Context, subscriberID, eventType string, data any) ([]Delivery, error) {
	tx, err := o.beginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	deliveries, err := o.DispatchTx(ctx, tx, subscriberID, eventType, data)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deliveries, nil
}

// DispatchTx creates delivery records and enqueues delivery jobs inside the
// caller's SQL transaction tx, so webhooks are never sent if tx rolls back.
func (o *Outbound) DispatchTx(ctx context.Context, tx *sql.Tx, subscriberID, eventType string, data any) ([]Delivery, error) {
	if tx == nil {
		return nil, errors.New("webhook: DispatchTx requires a non-nil transaction")
	}
	subscriberID = strings.TrimSpace(subscriberID)
	eventType = strings.TrimSpace(eventType)
	if subscriberID == "" {
		return nil, errors.New("webhook: subscriberID cannot be empty")
	}
	if eventType == "" {
		return nil, errors.New("webhook: eventType cannot be empty")
	}

	rawData, err := marshalEventData(data)
	if err != nil {
		return nil, fmt.Errorf("webhook: encode event data: %w", err)
	}

	endpoints, err := o.activeEndpointsTx(ctx, tx, subscriberID)
	if err != nil {
		return nil, err
	}

	now := o.clock()
	var created []Delivery
	for _, ep := range endpoints {
		if !endpointMatchesEvent(ep.Events, eventType) {
			continue
		}
		delivID, err := randomHexID()
		if err != nil {
			return nil, err
		}
		payload, err := json.Marshal(OutboundEnvelope{
			ID:        delivID,
			Type:      eventType,
			Timestamp: now.Unix(),
			Data:      rawData,
		})
		if err != nil {
			return nil, err
		}

		if _, err := tx.ExecContext(ctx, o.rebind(
			`INSERT INTO tjo_webhook_deliveries
			 (id, endpoint_id, subscriber_id, event_type, payload, status, attempts, response_status, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, ?)`),
			delivID, ep.ID, subscriberID, eventType, payload, string(DeliveryStatusPending), now, now); err != nil {
			return nil, err
		}

		job := jobs.NewJob(outboundJobType, o.queueName, map[string]interface{}{
			"delivery_id": delivID,
			"endpoint_id": ep.ID,
			"event_type":  eventType,
		}).WithMaxAttempts(o.maxAttempts)

		if err := o.jobs.EnqueueTx(ctx, tx, job); err != nil {
			return nil, err
		}

		created = append(created, Delivery{
			ID:           delivID,
			EndpointID:   ep.ID,
			EndpointURL:  ep.URL,
			SubscriberID: subscriberID,
			EventType:    eventType,
			Payload:      payload,
			Status:       DeliveryStatusPending,
			CreatedAt:    now,
			UpdatedAt:    now,
		})
	}
	return created, nil
}

func (o *Outbound) beginTx(ctx context.Context) (*sql.Tx, error) {
	if o.dialect == jobs.DialectSQLite {
		return o.db.BeginTx(ctx, nil)
	}
	return o.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

func (o *Outbound) activeEndpointsTx(ctx context.Context, tx *sql.Tx, subscriberID string) ([]Endpoint, error) {
	rows, err := tx.QueryContext(ctx, o.rebind(
		`SELECT id, subscriber_id, url, secret, events, disabled, disabled_reason,
		        consecutive_failures, disabled_at, created_at, updated_at
		 FROM tjo_webhook_endpoints
		 WHERE subscriber_id = ? AND disabled = 0`), subscriberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Endpoint
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

func endpointMatchesEvent(subscribed []string, eventType string) bool {
	if len(subscribed) == 0 {
		return true
	}
	return slices.Contains(subscribed, "*") || slices.Contains(subscribed, eventType)
}

func marshalEventData(data any) (json.RawMessage, error) {
	switch v := data.(type) {
	case nil:
		return json.RawMessage("null"), nil
	case json.RawMessage:
		if !json.Valid(v) {
			return nil, errors.New("invalid raw JSON data")
		}
		return v, nil
	case []byte:
		if !json.Valid(v) {
			return nil, errors.New("invalid JSON byte slice")
		}
		return json.RawMessage(v), nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return json.RawMessage(b), nil
	}
}

func (o *Outbound) deliverJob(ctx context.Context, job *jobs.Job) error {
	delivID, _ := job.Payload["delivery_id"].(string)
	if delivID == "" {
		return errors.New("webhook: delivery job missing delivery_id")
	}

	deliv, err := o.FindDelivery(ctx, delivID)
	if err != nil {
		return err
	}
	if deliv.Status == DeliveryStatusDelivered {
		return nil
	}

	ep, err := o.FindEndpoint(ctx, deliv.EndpointID)
	if err != nil {
		return err
	}
	if ep.Disabled {
		now := o.clock()
		_, _ = o.db.ExecContext(ctx, o.rebind(
			`UPDATE tjo_webhook_deliveries
			 SET status = ?, last_error = ?, updated_at = ?
			 WHERE id = ?`),
			string(DeliveryStatusDisabled), "endpoint disabled", now, deliv.ID)
		return nil
	}

	// Re-validate URL before sending (defense in depth if URL was altered in DB).
	if err := o.validateURL(ep.URL); err != nil {
		now := o.clock()
		_, _ = o.db.ExecContext(ctx, o.rebind(
			`UPDATE tjo_webhook_deliveries
			 SET status = ?, attempts = attempts + 1, last_error = ?, updated_at = ?
			 WHERE id = ?`),
			string(DeliveryStatusFailed), err.Error(), now, deliv.ID)
		return nil
	}

	// Sign with a fresh timestamp on every attempt while keeping the same
	// delivery ID in X-Tjo-Webhook-Id so retries pass timestamp tolerance and
	// still deduplicate cleanly on the receiver.
	attemptTime := o.clock()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.URL, bytes.NewReader(deliv.Payload))
	if err != nil {
		return o.recordFailure(ctx, deliv, ep, job, 0, "", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(EventIDHeader, deliv.ID)
	req.Header.Set(EventTypeHeader, deliv.EventType)
	req.Header.Set(SignatureHeader, Sign(deliv.ID, deliv.Payload, ep.Secret, attemptTime))

	res, err := o.client.Do(req)
	if err != nil {
		return o.recordFailure(ctx, deliv, ep, job, 0, "", err)
	}
	excerpt := readBodyExcerpt(res.Body)
	_ = res.Body.Close()

	if res.StatusCode >= 200 && res.StatusCode < 300 {
		now := o.clock()
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := o.db.ExecContext(saveCtx, o.rebind(
			`UPDATE tjo_webhook_deliveries
			 SET status = ?, attempts = attempts + 1, response_status = ?, response_body = ?,
			     last_error = NULL, delivered_at = ?, updated_at = ?
			 WHERE id = ?`),
			string(DeliveryStatusDelivered), res.StatusCode, excerpt, now, now, deliv.ID); err != nil {
			o.logger.Error("webhook: could not mark delivery succeeded", "delivery", deliv.ID, "error", err)
		}
		if _, err := o.db.ExecContext(saveCtx, o.rebind(
			`UPDATE tjo_webhook_endpoints
			 SET consecutive_failures = 0, updated_at = ?
			 WHERE id = ? AND consecutive_failures > 0`),
			now, ep.ID); err != nil {
			o.logger.Warn("webhook: could not reset endpoint failure counter", "endpoint", ep.ID, "error", err)
		}
		return nil
	}

	return o.recordFailure(ctx, deliv, ep, job, res.StatusCode, excerpt,
		fmt.Errorf("webhook endpoint answered HTTP %d", res.StatusCode))
}

func (o *Outbound) recordFailure(ctx context.Context, deliv *Delivery, ep *Endpoint, job *jobs.Job, respStatus int, excerpt string, cause error) error {
	now := o.clock()
	saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	endpointDisabled := false
	if o.disableAfter > 0 {
		reason := fmt.Sprintf("disabled after %d consecutive failures (last: %s)", o.disableAfter, cause.Error())
		// Put disabled BEFORE consecutive_failures, and disabled_at/disabled_reason
		// BEFORE disabled, so MySQL/MariaDB's left-to-right SET evaluation reads
		// pre-update values just like PostgreSQL and SQLite.
		if _, err := o.db.ExecContext(saveCtx, o.rebind(
			`UPDATE tjo_webhook_endpoints
			 SET disabled_at = CASE WHEN consecutive_failures + 1 >= ? AND disabled = 0 THEN ? ELSE disabled_at END,
			     disabled_reason = CASE WHEN consecutive_failures + 1 >= ? AND disabled = 0 THEN ? ELSE disabled_reason END,
			     disabled = CASE WHEN consecutive_failures + 1 >= ? THEN 1 ELSE disabled END,
			     consecutive_failures = consecutive_failures + 1,
			     updated_at = ?
			 WHERE id = ?`),
			o.disableAfter, now, o.disableAfter, reason, o.disableAfter, now, ep.ID); err != nil {
			o.logger.Error("webhook: could not increment endpoint failure counter", "endpoint", ep.ID, "error", err)
		} else {
			var dis int
			if err := o.db.QueryRowContext(saveCtx, o.rebind(
				`SELECT disabled FROM tjo_webhook_endpoints WHERE id = ?`), ep.ID).Scan(&dis); err == nil && dis != 0 {
				endpointDisabled = true
			}
		}
	}

	nextStatus := DeliveryStatusPending
	if endpointDisabled || job.Attempts >= job.MaxAttempts {
		nextStatus = DeliveryStatusFailed
	}

	if _, err := o.db.ExecContext(saveCtx, o.rebind(
		`UPDATE tjo_webhook_deliveries
		 SET status = ?, attempts = attempts + 1, response_status = ?, response_body = ?,
		     last_error = ?, updated_at = ?
		 WHERE id = ?`),
		string(nextStatus), respStatus, excerpt, cause.Error(), now, deliv.ID); err != nil {
		o.logger.Error("webhook: could not record delivery failure", "delivery", deliv.ID, "error", err)
	}

	if endpointDisabled {
		o.logger.Warn("webhook: disabled endpoint after repeated failures",
			"endpoint", ep.ID, "subscriber", ep.SubscriberID, "url", ep.URL, "error", cause)
		// Stop retrying once the endpoint is auto-disabled.
		return nil
	}
	return cause
}

// FindDelivery returns one delivery record by ID, or sql.ErrNoRows.
func (o *Outbound) FindDelivery(ctx context.Context, id string) (*Delivery, error) {
	row := o.db.QueryRowContext(ctx, o.rebind(
		`SELECT d.id, d.endpoint_id, COALESCE(e.url, ''), d.subscriber_id, d.event_type,
		        d.payload, d.status, d.attempts, d.response_status, d.response_body,
		        d.last_error, d.delivered_at, d.created_at, d.updated_at
		 FROM tjo_webhook_deliveries d
		 LEFT JOIN tjo_webhook_endpoints e ON e.id = d.endpoint_id
		 WHERE d.id = ?`), id)
	d, err := scanDelivery(row)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// RecentDeliveries returns the most recent outbound webhook deliveries, newest
// first (used by ops.Config.Webhooks). Endpoint secrets are never returned.
func (o *Outbound) RecentDeliveries(ctx context.Context, limit int) ([]Delivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := o.db.QueryContext(ctx, o.rebind(
		`SELECT d.id, d.endpoint_id, COALESCE(e.url, ''), d.subscriber_id, d.event_type,
		        d.payload, d.status, d.attempts, d.response_status, d.response_body,
		        d.last_error, d.delivered_at, d.created_at, d.updated_at
		 FROM tjo_webhook_deliveries d
		 LEFT JOIN tjo_webhook_endpoints e ON e.id = d.endpoint_id
		 ORDER BY d.created_at DESC LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeliveriesForEndpoint returns recent deliveries for one endpoint, newest first.
func (o *Outbound) DeliveriesForEndpoint(ctx context.Context, endpointID string, limit int) ([]Delivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := o.db.QueryContext(ctx, o.rebind(
		`SELECT d.id, d.endpoint_id, COALESCE(e.url, ''), d.subscriber_id, d.event_type,
		        d.payload, d.status, d.attempts, d.response_status, d.response_body,
		        d.last_error, d.delivered_at, d.created_at, d.updated_at
		 FROM tjo_webhook_deliveries d
		 LEFT JOIN tjo_webhook_endpoints e ON e.id = d.endpoint_id
		 WHERE d.endpoint_id = ?
		 ORDER BY d.created_at DESC LIMIT ?`), endpointID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PruneDeliveries deletes delivered or disabled delivery logs older than
// olderThan, keeping pending and failed rows for investigation.
func (o *Outbound) PruneDeliveries(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("webhook: PruneDeliveries requires a positive duration")
	}
	cutoff := o.clock().Add(-olderThan)
	res, err := o.db.ExecContext(ctx, o.rebind(
		`DELETE FROM tjo_webhook_deliveries
		 WHERE status IN (?, ?) AND created_at < ?`),
		string(DeliveryStatusDelivered), string(DeliveryStatusDisabled), cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanEndpoint(s rowScanner) (Endpoint, error) {
	var (
		ep          Endpoint
		eventsJSON  string
		disabled    int
		disabledRsn sql.NullString
		disabledAt  sql.NullTime
	)
	if err := s.Scan(
		&ep.ID, &ep.SubscriberID, &ep.URL, &ep.Secret, &eventsJSON,
		&disabled, &disabledRsn, &ep.ConsecutiveFailures,
		&disabledAt, &ep.CreatedAt, &ep.UpdatedAt,
	); err != nil {
		return Endpoint{}, err
	}
	ep.Disabled = disabled != 0
	ep.DisabledReason = disabledRsn.String
	if disabledAt.Valid {
		t := disabledAt.Time
		ep.DisabledAt = &t
	}
	if eventsJSON != "" {
		_ = json.Unmarshal([]byte(eventsJSON), &ep.Events)
	}
	return ep, nil
}

func scanDelivery(s rowScanner) (Delivery, error) {
	var (
		d         Delivery
		statusStr string
		respBody  sql.NullString
		lastErr   sql.NullString
		delivered sql.NullTime
	)
	if err := s.Scan(
		&d.ID, &d.EndpointID, &d.EndpointURL, &d.SubscriberID, &d.EventType,
		&d.Payload, &statusStr, &d.Attempts, &d.ResponseStatus,
		&respBody, &lastErr, &delivered, &d.CreatedAt, &d.UpdatedAt,
	); err != nil {
		return Delivery{}, err
	}
	d.Status = DeliveryStatus(statusStr)
	d.ResponseBody = respBody.String
	d.LastError = lastErr.String
	if delivered.Valid {
		t := delivered.Time
		d.DeliveredAt = &t
	}
	return d, nil
}

func readBodyExcerpt(r io.Reader) string {
	if r == nil {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(r, maxResponseExcerptBytes))
	_, _ = io.Copy(io.Discard, io.LimitReader(r, 64<<10))
	if len(raw) == 0 {
		return ""
	}
	// Strip NUL bytes and invalid UTF-8 so PostgreSQL TEXT and strict MySQL
	// always accept the excerpt cleanly.
	raw = bytes.ReplaceAll(raw, []byte{0}, nil)
	s := string(raw)
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	return s
}

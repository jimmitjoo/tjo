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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/jobs"
)

const (
	defaultOutboundQueue     = "default"
	defaultDisableAfter      = 24 * time.Hour
	defaultOutboundTimeout   = 10 * time.Second
	maxResponseExcerptBytes  = 1024
	outboundJobType          = "webhook.outbound.deliver"
	deliveryJobCrashAttempts = 3

	endpointsSubscriberIndex = "tjo_webhook_endpoints_subscriber"
	deliveriesCreatedIndex   = "tjo_webhook_deliveries_created"
	deliveriesEndpointIndex  = "tjo_webhook_deliveries_endpoint"
)

// defaultRetryDelays spans more than 22 hours across 8 total attempts (1 initial
// attempt + 7 scheduled retries) so brief outages recover without giving up.
var defaultRetryDelays = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	1 * time.Hour,
	3 * time.Hour,
	6 * time.Hour,
	12 * time.Hour,
}

// DeliveryStatus describes the state of an outbound webhook delivery.
type DeliveryStatus string

const (
	DeliveryStatusPending   DeliveryStatus = "pending"
	DeliveryStatusDelivered DeliveryStatus = "delivered"
	DeliveryStatusFailed    DeliveryStatus = "failed"
	DeliveryStatusHeld      DeliveryStatus = "held"
)

var (
	// ErrEndpointNotFound is returned when no outbound endpoint matches the ID.
	ErrEndpointNotFound = errors.New("webhook: endpoint not found")

	// ErrInvalidEndpointURL is returned when an endpoint URL fails scheme,
	// port, or SSRF host validation.
	ErrInvalidEndpointURL = errors.New("webhook: invalid endpoint URL")

	// ErrEndpointDisabled is returned when Redeliver is called for a delivery
	// whose endpoint is still disabled.
	ErrEndpointDisabled = errors.New("webhook: endpoint is disabled")
)

// Endpoint is a subscriber's registered outbound webhook target.
// Secret fields carry json:"-" so accidental JSON marshaling never leaks them.
type Endpoint struct {
	ID                      string     `json:"id"`
	SubscriberID            string     `json:"subscriber_id"`
	URL                     string     `json:"url"`
	Secret                  string     `json:"-"`
	PreviousSecret          string     `json:"-"`
	PreviousSecretExpiresAt *time.Time `json:"previous_secret_expires_at,omitempty"`
	Events                  []string   `json:"events"`
	Disabled                bool       `json:"disabled"`
	DisabledReason          string     `json:"disabled_reason,omitempty"`
	FailingSince            *time.Time `json:"failing_since,omitempty"`
	DisabledAt              *time.Time `json:"disabled_at,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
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
	EndpointURL    string // redacted (no query string or fragment) in RecentDeliveries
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
// queue, time-based auto-disabling with held backlog replay, and the delivery log.
type Outbound struct {
	db                *sql.DB
	dialect           jobs.Dialect
	jobs              *jobs.JobManager
	client            *http.Client
	customClient      *http.Client
	queueName         string
	retryDelays       []time.Duration
	disableAfter      time.Duration
	allowInsecureHTTP bool
	allowPrivateURLs  bool
	allowedPorts      []int
	lookupIP          func(ctx context.Context, host string) ([]net.IPAddr, error)
	now               func() time.Time
	logger            *slog.Logger
}

// OutboundOption configures NewOutbound.
type OutboundOption func(*Outbound)

// WithOutboundHTTPClient injects a custom *http.Client (for example one backed
// by httpclient.NewFake() in tests). Redirects are always disabled. When the
// client uses nil or *http.Transport and private URLs are not allowed, its
// transport is cloned with Proxy cleared and the SSRF-checking dialer installed.
// Custom non-*http.Transport RoundTrippers (such as httpclient.Fake) bypass the
// dial-time IP check and are intended for tests.
func WithOutboundHTTPClient(c *http.Client) OutboundOption {
	return func(o *Outbound) {
		if c != nil {
			o.customClient = c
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

// WithRetryDelays overrides the delay schedule between failed delivery attempts.
// The default schedule spans more than 22 hours (1m, 5m, 15m, 1h, 3h, 6h, 12h).
// Pass no arguments to disable retries (single attempt only).
func WithRetryDelays(delays ...time.Duration) OutboundOption {
	return func(o *Outbound) {
		o.retryDelays = slices.Clone(delays)
	}
}

// WithDisableAfter sets how long an endpoint must fail continuously (without
// any 2xx response) before it is automatically disabled (default 24h).
// Pass 0 to disable automatic disabling.
func WithDisableAfter(d time.Duration) OutboundOption {
	return func(o *Outbound) {
		if d >= 0 {
			o.disableAfter = d
		}
	}
}

// WithAllowInsecureHTTP allows plain http:// endpoint URLs (for local
// development or tests; production endpoints should use https://).
func WithAllowInsecureHTTP() OutboundOption {
	return func(o *Outbound) { o.allowInsecureHTTP = true }
}

// WithAllowPrivateURLs allows loopback and private endpoint addresses as well
// as ephemeral ports (for local development or tests; disabled by default to
// prevent SSRF).
func WithAllowPrivateURLs() OutboundOption {
	return func(o *Outbound) { o.allowPrivateURLs = true }
}

// WithAllowedPorts overrides the set of destination ports allowed when private
// URLs are disallowed (defaults to 443, plus 80 when WithAllowInsecureHTTP is set).
func WithAllowedPorts(ports ...int) OutboundOption {
	return func(o *Outbound) {
		out := make([]int, 0, len(ports))
		for _, p := range ports {
			if p > 0 && p <= 65535 {
				out = append(out, p)
			}
		}
		o.allowedPorts = out
	}
}

// WithOutboundClock overrides the clock used for signing timestamps, failing
// windows, secret rotation grace periods, and records.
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

// withOutboundResolver overrides DNS resolution in tests for dial-time SSRF checks.
func withOutboundResolver(fn func(ctx context.Context, host string) ([]net.IPAddr, error)) OutboundOption {
	return func(o *Outbound) { o.lookupIP = fn }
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
		retryDelays:  slices.Clone(defaultRetryDelays),
		disableAfter: defaultDisableAfter,
		logger:       slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}

	if o.customClient != nil {
		cp := *o.customClient
		cp.CheckRedirect = noRedirects
		if !o.allowPrivateURLs {
			switch tr := cp.Transport.(type) {
			case nil:
				cp.Transport = newSafeTransport(nil, false, o.lookupIP)
			case *http.Transport:
				cp.Transport = newSafeTransport(tr, false, o.lookupIP)
			}
		}
		o.client = &cp
	} else {
		// Scheduled retry jobs handle backoff across hours, so the HTTP client
		// itself does one attempt per job run with SSRF-checked dialing, no
		// proxy bypass, and no redirects.
		rt := newSafeTransport(nil, o.allowPrivateURLs, o.lookupIP)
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

func newSafeTransport(base *http.Transport, allowPrivate bool, lookup func(ctx context.Context, host string) ([]net.IPAddr, error)) *http.Transport {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	var tr *http.Transport
	if base != nil {
		tr = base.Clone()
	} else {
		tr = http.DefaultTransport.(*http.Transport).Clone()
	}
	if allowPrivate {
		tr.DialContext = dialer.DialContext
		return tr
	}
	// Never inherit ProxyFromEnvironment: an HTTP(S)_PROXY bypasses the dialer
	// IP check because the proxy resolves the target host itself.
	tr.Proxy = nil
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := lookup(ctx, host)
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
	thisNetPrefix        = netip.MustParsePrefix("0.0.0.0/8")
	cgnatPrefix          = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix      = netip.MustParsePrefix("198.18.0.0/15")
	reservedV4Prefix     = netip.MustParsePrefix("240.0.0.0/4")
	nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalPrefix     = netip.MustParsePrefix("64:ff9b:1::/48")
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
		thisNetPrefix.Contains(addr) ||
		cgnatPrefix.Contains(addr) ||
		benchmarkPrefix.Contains(addr) ||
		reservedV4Prefix.Contains(addr) ||
		nat64WellKnownPrefix.Contains(addr) ||
		nat64LocalPrefix.Contains(addr)
}

func (o *Outbound) isPortAllowed(scheme string, port int) bool {
	if o.allowPrivateURLs {
		return true
	}
	if len(o.allowedPorts) > 0 {
		return slices.Contains(o.allowedPorts, port)
	}
	if port == 443 {
		return true
	}
	if port == 80 && o.allowInsecureHTTP && scheme == "http" {
		return true
	}
	return false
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
	scheme := strings.ToLower(u.Scheme)
	var defaultPort int
	switch scheme {
	case "https":
		defaultPort = 443
	case "http":
		if !o.allowInsecureHTTP {
			return fmt.Errorf("%w: scheme must be https", ErrInvalidEndpointURL)
		}
		defaultPort = 80
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidEndpointURL, u.Scheme)
	}

	port := defaultPort
	if ps := u.Port(); ps != "" {
		p, err := strconv.Atoi(ps)
		if err != nil || p <= 0 || p > 65535 {
			return fmt.Errorf("%w: invalid port %q", ErrInvalidEndpointURL, ps)
		}
		port = p
	}
	if !o.isPortAllowed(scheme, port) {
		return fmt.Errorf("%w: port %d is not allowed", ErrInvalidEndpointURL, port)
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

// redactURL keeps only scheme and host so path tokens (such as Slack-style
// webhook URLs), query parameters, and fragments never reach logs, errors, or ops.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Scheme + "://" + u.Host
}

func sanitizeTransportError(err error, endpointURL string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	redacted := redactURL(endpointURL)
	if endpointURL != "" && endpointURL != redacted {
		msg = strings.ReplaceAll(msg, endpointURL, redacted)
	}
	// Also strip any query string embedded in net/http *url.Error wrappers.
	var ue *url.Error
	if errors.As(err, &ue) && ue.URL != "" {
		ueRedacted := redactURL(ue.URL)
		if ue.URL != ueRedacted {
			msg = strings.ReplaceAll(msg, ue.URL, ueRedacted)
		}
	}
	return msg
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
			id                         TEXT PRIMARY KEY,
			subscriber_id              TEXT NOT NULL,
			url                        TEXT NOT NULL,
			secret                     TEXT NOT NULL,
			previous_secret            TEXT,
			previous_secret_expires_at TIMESTAMPTZ,
			events                     TEXT NOT NULL,
			disabled                   INTEGER NOT NULL DEFAULT 0,
			disabled_reason            TEXT,
			failing_since              TIMESTAMPTZ,
			disabled_at                TIMESTAMPTZ,
			created_at                 TIMESTAMPTZ NOT NULL,
			updated_at                 TIMESTAMPTZ NOT NULL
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
			id                         VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin PRIMARY KEY,
			subscriber_id              VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
			url                        TEXT NOT NULL,
			secret                     TEXT NOT NULL,
			previous_secret            TEXT NULL,
			previous_secret_expires_at DATETIME(6) NULL,
			events                     TEXT NOT NULL,
			disabled                   INT NOT NULL DEFAULT 0,
			disabled_reason            TEXT NULL,
			failing_since              DATETIME(6) NULL,
			disabled_at                DATETIME(6) NULL,
			created_at                 DATETIME(6) NOT NULL,
			updated_at                 DATETIME(6) NOT NULL
		)`
		deliveriesDDL = `CREATE TABLE tjo_webhook_deliveries (
			id              VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin PRIMARY KEY,
			endpoint_id     VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
			subscriber_id   VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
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
			id                         TEXT PRIMARY KEY,
			subscriber_id              TEXT NOT NULL,
			url                        TEXT NOT NULL,
			secret                     TEXT NOT NULL,
			previous_secret            TEXT,
			previous_secret_expires_at DATETIME,
			events                     TEXT NOT NULL,
			disabled                   INTEGER NOT NULL DEFAULT 0,
			disabled_reason            TEXT,
			failing_since              DATETIME,
			disabled_at                DATETIME,
			created_at                 DATETIME NOT NULL,
			updated_at                 DATETIME NOT NULL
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
		 (id, subscriber_id, url, secret, events, disabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, 0, ?, ?)`),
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
		`SELECT id, subscriber_id, url, secret, previous_secret, previous_secret_expires_at,
		        events, disabled, disabled_reason, failing_since, disabled_at, created_at, updated_at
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

// DisableEndpoint manually disables an endpoint. Events dispatched while an
// endpoint is disabled are recorded as held and replayed on EnableEndpoint.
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

// EnableEndpoint re-enables a disabled endpoint, clears its failing window,
// and atomically requeues every held delivery in chronological order so the
// recovering endpoint receives its backlog.
func (o *Outbound) EnableEndpoint(ctx context.Context, id string) error {
	tx, err := o.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := o.clock()
	res, err := tx.ExecContext(ctx, o.rebind(
		`UPDATE tjo_webhook_endpoints
		 SET disabled = 0, disabled_reason = NULL, disabled_at = NULL,
		     failing_since = NULL, updated_at = ?
		 WHERE id = ?`),
		now, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		var one int
		err := tx.QueryRowContext(ctx, o.rebind(
			`SELECT 1 FROM tjo_webhook_endpoints WHERE id = ?`), id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEndpointNotFound
		}
		if err != nil {
			return err
		}
	}

	rows, err := tx.QueryContext(ctx, o.rebind(
		`SELECT id, event_type
		 FROM tjo_webhook_deliveries
		 WHERE endpoint_id = ? AND status = ?
		 ORDER BY created_at ASC, id ASC`),
		id, string(DeliveryStatusHeld))
	if err != nil {
		return err
	}
	type heldItem struct {
		id        string
		eventType string
	}
	var held []heldItem
	for rows.Next() {
		var h heldItem
		if err := rows.Scan(&h.id, &h.eventType); err != nil {
			rows.Close()
			return err
		}
		held = append(held, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, h := range held {
		if _, err := tx.ExecContext(ctx, o.rebind(
			`UPDATE tjo_webhook_deliveries
			 SET status = ?, last_error = NULL, updated_at = ?
			 WHERE id = ? AND status = ?`),
			string(DeliveryStatusPending), now, h.id, string(DeliveryStatusHeld)); err != nil {
			return err
		}
		if err := o.jobs.EnqueueTx(ctx, tx, o.newDeliveryJob(h.id, id, h.eventType, 0)); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// Redeliver manually requeues a single failed or held delivery for an active
// endpoint. Returns ErrEndpointDisabled if the endpoint is still disabled.
func (o *Outbound) Redeliver(ctx context.Context, deliveryID string) error {
	tx, err := o.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var (
		endpointID string
		eventType  string
		status     string
		disabled   int
	)
	err = tx.QueryRowContext(ctx, o.rebind(
		`SELECT d.endpoint_id, d.event_type, d.status, e.disabled
		 FROM tjo_webhook_deliveries d
		 JOIN tjo_webhook_endpoints e ON e.id = d.endpoint_id
		 WHERE d.id = ?`), deliveryID).Scan(&endpointID, &eventType, &status, &disabled)
	if err != nil {
		return err
	}
	if disabled != 0 {
		return ErrEndpointDisabled
	}
	if DeliveryStatus(status) != DeliveryStatusFailed && DeliveryStatus(status) != DeliveryStatusHeld {
		return nil
	}

	now := o.clock()
	res, err := tx.ExecContext(ctx, o.rebind(
		`UPDATE tjo_webhook_deliveries
		 SET status = ?, last_error = NULL, updated_at = ?
		 WHERE id = ? AND status IN (?, ?)`),
		string(DeliveryStatusPending), now, deliveryID,
		string(DeliveryStatusFailed), string(DeliveryStatusHeld))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return nil
	}
	if err := o.jobs.EnqueueTx(ctx, tx, o.newDeliveryJob(deliveryID, endpointID, eventType, 0)); err != nil {
		return err
	}
	return tx.Commit()
}

// RotateSecret replaces an endpoint's signing secret. When grace > 0, the
// previous secret is retained until now + grace and deliveries are dual-signed
// with SignMulti during the window so in-flight retries verify under either key.
func (o *Outbound) RotateSecret(ctx context.Context, id, newSecret string, grace time.Duration) error {
	if newSecret == "" {
		return ErrNoSigningSecret
	}
	now := o.clock()
	var (
		res sql.Result
		err error
	)
	if grace > 0 {
		expiresAt := now.Add(grace)
		// Put previous_secret = secret BEFORE secret = ? so MySQL/MariaDB
		// left-to-right SET evaluation preserves the old secret.
		res, err = o.db.ExecContext(ctx, o.rebind(
			`UPDATE tjo_webhook_endpoints
			 SET previous_secret = secret,
			     previous_secret_expires_at = ?,
			     secret = ?,
			     updated_at = ?
			 WHERE id = ?`),
			expiresAt, newSecret, now, id)
	} else {
		res, err = o.db.ExecContext(ctx, o.rebind(
			`UPDATE tjo_webhook_endpoints
			 SET previous_secret = NULL,
			     previous_secret_expires_at = NULL,
			     secret = ?,
			     updated_at = ?
			 WHERE id = ?`),
			newSecret, now, id)
	}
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

// Dispatch serializes an event and records deliveries for every endpoint
// belonging to subscriberID that subscribes to eventType. Active endpoints are
// queued for immediate delivery; disabled endpoints hold the delivery until
// EnableEndpoint is called.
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

	endpoints, err := o.subscriberEndpointsTx(ctx, tx, subscriberID)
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

		status := DeliveryStatusPending
		if ep.Disabled {
			status = DeliveryStatusHeld
		}

		if _, err := tx.ExecContext(ctx, o.rebind(
			`INSERT INTO tjo_webhook_deliveries
			 (id, endpoint_id, subscriber_id, event_type, payload, status, attempts, response_status, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, ?)`),
			delivID, ep.ID, subscriberID, eventType, payload, string(status), now, now); err != nil {
			return nil, err
		}

		if !ep.Disabled {
			if err := o.jobs.EnqueueTx(ctx, tx, o.newDeliveryJob(delivID, ep.ID, eventType, 0)); err != nil {
				return nil, err
			}
		}

		created = append(created, Delivery{
			ID:           delivID,
			EndpointID:   ep.ID,
			EndpointURL:  redactURL(ep.URL),
			SubscriberID: subscriberID,
			EventType:    eventType,
			Payload:      payload,
			Status:       status,
			CreatedAt:    now,
			UpdatedAt:    now,
		})
	}
	return created, nil
}

func (o *Outbound) newDeliveryJob(delivID, endpointID, eventType string, retryIndex int) *jobs.Job {
	return jobs.NewJob(outboundJobType, o.queueName, map[string]interface{}{
		"delivery_id": delivID,
		"endpoint_id": endpointID,
		"event_type":  eventType,
		"retry_index": retryIndex,
	}).WithMaxAttempts(deliveryJobCrashAttempts)
}

func (o *Outbound) beginTx(ctx context.Context) (*sql.Tx, error) {
	if o.dialect == jobs.DialectSQLite {
		return o.db.BeginTx(ctx, nil)
	}
	return o.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

func (o *Outbound) subscriberEndpointsTx(ctx context.Context, tx *sql.Tx, subscriberID string) ([]Endpoint, error) {
	rows, err := tx.QueryContext(ctx, o.rebind(
		`SELECT id, subscriber_id, url, secret, previous_secret, previous_secret_expires_at,
		        events, disabled, disabled_reason, failing_since, disabled_at, created_at, updated_at
		 FROM tjo_webhook_endpoints
		 WHERE subscriber_id = ?`), subscriberID)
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

func payloadInt(payload map[string]interface{}, key string) int {
	switch v := payload[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

func (o *Outbound) deliverJob(ctx context.Context, job *jobs.Job) error {
	delivID, _ := job.Payload["delivery_id"].(string)
	if delivID == "" {
		return errors.New("webhook: delivery job missing delivery_id")
	}
	retryIndex := payloadInt(job.Payload, "retry_index")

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
		// Hold conditionally on the endpoint still being disabled so a
		// concurrent EnableEndpoint never leaves this delivery stranded as held.
		res, err := o.db.ExecContext(ctx, o.rebind(
			`UPDATE tjo_webhook_deliveries
			 SET status = ?, updated_at = ?
			 WHERE id = ? AND status != ?
			   AND EXISTS (SELECT 1 FROM tjo_webhook_endpoints WHERE id = ? AND disabled = 1)`),
			string(DeliveryStatusHeld), now, deliv.ID, string(DeliveryStatusDelivered), ep.ID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			return nil
		}
		// Endpoint may have been re-enabled concurrently; re-read before deciding.
		ep, err = o.FindEndpoint(ctx, deliv.EndpointID)
		if err != nil {
			return err
		}
		if ep.Disabled {
			return nil
		}
	}

	// Re-validate URL before sending (defense in depth if URL was altered in DB).
	if err := o.validateURL(ep.URL); err != nil {
		now := o.clock()
		_, updateErr := o.db.ExecContext(ctx, o.rebind(
			`UPDATE tjo_webhook_deliveries
			 SET status = ?, attempts = attempts + 1, last_error = ?, updated_at = ?
			 WHERE id = ?`),
			string(DeliveryStatusFailed), sanitizeTransportError(err, ep.URL), now, deliv.ID)
		return updateErr
	}

	// Sign with a fresh timestamp on every attempt while keeping the same
	// delivery ID in X-Tjo-Webhook-Id so retries pass timestamp tolerance and
	// still deduplicate cleanly on the receiver. During a rotation grace period,
	// sign with both current and previous secrets via SignMulti.
	attemptTime := o.clock()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.URL, bytes.NewReader(deliv.Payload))
	if err != nil {
		return o.recordFailure(ctx, deliv, ep, retryIndex, 0, "", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(EventIDHeader, deliv.ID)
	req.Header.Set(EventTypeHeader, deliv.EventType)
	req.Header.Set(SignatureHeader, signForEndpoint(deliv.ID, deliv.Payload, ep, attemptTime))

	res, err := o.client.Do(req)
	if err != nil {
		// Shutdown or lease loss cancels the handler context: do not blame the
		// endpoint or advance its failing window. Return ctx.Err() so the job
		// queue can re-deliver once another worker takes over; if this was the
		// final infrastructure attempt, mark the delivery failed so it is never
		// left pending with no job.
		if ctx.Err() != nil {
			if job.MaxAttempts > 0 && job.Attempts >= job.MaxAttempts {
				saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _ = o.db.ExecContext(saveCtx, o.rebind(
					`UPDATE tjo_webhook_deliveries
					 SET status = ?, last_error = ?, updated_at = ?
					 WHERE id = ? AND status = ?`),
					string(DeliveryStatusFailed), "delivery aborted: "+ctx.Err().Error(),
					o.clock(), deliv.ID, string(DeliveryStatusPending))
				cancel()
			}
			return ctx.Err()
		}
		return o.recordFailure(ctx, deliv, ep, retryIndex, 0, "", err)
	}
	excerpt := readBodyExcerpt(res.Body)
	_ = res.Body.Close()

	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return o.recordSuccess(deliv.ID, ep.ID, res.StatusCode, excerpt)
	}

	return o.recordFailure(ctx, deliv, ep, retryIndex, res.StatusCode, excerpt,
		fmt.Errorf("webhook endpoint answered HTTP %d", res.StatusCode))
}

func signForEndpoint(deliveryID string, payload []byte, ep *Endpoint, attemptTime time.Time) string {
	if ep.PreviousSecret != "" && ep.PreviousSecretExpiresAt != nil && attemptTime.Before(*ep.PreviousSecretExpiresAt) {
		return SignMulti(deliveryID, payload, attemptTime, ep.Secret, ep.PreviousSecret)
	}
	return Sign(deliveryID, payload, ep.Secret, attemptTime)
}

// recordSuccess persists a 2xx delivery outcome with brief in-process retries
// so transient DB errors retry only the bookkeeping and never leave a delivered
// row stuck in pending.
func (o *Outbound) recordSuccess(deliveryID, endpointID string, respStatus int, excerpt string) error {
	now := o.clock()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		}
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := o.commitSuccessTx(saveCtx, deliveryID, endpointID, respStatus, excerpt, now)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("webhook: mark delivery %s succeeded: %w", deliveryID, lastErr)
}

func (o *Outbound) commitSuccessTx(ctx context.Context, deliveryID, endpointID string, respStatus int, excerpt string, now time.Time) error {
	tx, err := o.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, o.rebind(
		`UPDATE tjo_webhook_deliveries
		 SET status = ?, attempts = attempts + 1, response_status = ?, response_body = ?,
		     last_error = NULL, delivered_at = ?, updated_at = ?
		 WHERE id = ?`),
		string(DeliveryStatusDelivered), respStatus, excerpt, now, now, deliveryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, o.rebind(
		`UPDATE tjo_webhook_endpoints
		 SET failing_since = NULL, updated_at = ?
		 WHERE id = ? AND failing_since IS NOT NULL`),
		now, endpointID); err != nil {
		return err
	}
	return tx.Commit()
}

func (o *Outbound) recordFailure(ctx context.Context, deliv *Delivery, ep *Endpoint, retryIndex int, respStatus int, excerpt string, cause error) error {
	now := o.clock()
	cleanCause := sanitizeTransportError(cause, ep.URL)
	redacted := redactURL(ep.URL)

	saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tx, err := o.beginTx(saveCtx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	endpointDisabled := false
	if _, err := tx.ExecContext(saveCtx, o.rebind(
		`UPDATE tjo_webhook_endpoints
		 SET failing_since = COALESCE(failing_since, ?), updated_at = ?
		 WHERE id = ?`),
		now, now, ep.ID); err != nil {
		return err
	}

	if o.disableAfter > 0 {
		var (
			failingSince sql.NullTime
			dis          int
		)
		if err := tx.QueryRowContext(saveCtx, o.rebind(
			`SELECT failing_since, disabled FROM tjo_webhook_endpoints WHERE id = ?`),
			ep.ID).Scan(&failingSince, &dis); err != nil {
			return err
		}
		if dis != 0 {
			endpointDisabled = true
		} else if failingSince.Valid && now.Sub(failingSince.Time.UTC()) >= o.disableAfter {
			reason := fmt.Sprintf("disabled after failing continuously for %s (last: %s)", o.disableAfter, cleanCause)
			if _, err := tx.ExecContext(saveCtx, o.rebind(
				`UPDATE tjo_webhook_endpoints
				 SET disabled_at = CASE WHEN disabled = 0 THEN ? ELSE disabled_at END,
				     disabled_reason = CASE WHEN disabled = 0 THEN ? ELSE disabled_reason END,
				     disabled = 1,
				     updated_at = ?
				 WHERE id = ?`),
				now, reason, now, ep.ID); err != nil {
				return err
			}
			endpointDisabled = true
		}
	}

	var nextStatus DeliveryStatus
	scheduleRetry := false
	switch {
	case endpointDisabled:
		// Hold the delivery so EnableEndpoint replays it once the endpoint recovers.
		nextStatus = DeliveryStatusHeld
	case retryIndex < len(o.retryDelays):
		nextStatus = DeliveryStatusPending
		scheduleRetry = true
	default:
		nextStatus = DeliveryStatusFailed
	}

	if _, err := tx.ExecContext(saveCtx, o.rebind(
		`UPDATE tjo_webhook_deliveries
		 SET status = ?, attempts = attempts + 1, response_status = ?, response_body = ?,
		     last_error = ?, updated_at = ?
		 WHERE id = ?`),
		string(nextStatus), respStatus, excerpt, cleanCause, now, deliv.ID); err != nil {
		return err
	}

	if scheduleRetry {
		nextJob := o.newDeliveryJob(deliv.ID, ep.ID, deliv.EventType, retryIndex+1)
		if delay := o.retryDelays[retryIndex]; delay > 0 {
			nextJob = nextJob.WithScheduledAt(time.Now().UTC().Add(delay))
		}
		if err := o.jobs.EnqueueTx(saveCtx, tx, nextJob); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	if endpointDisabled {
		o.logger.Warn("webhook: disabled endpoint after continuous failures",
			"endpoint", ep.ID, "subscriber", ep.SubscriberID, "url", redacted, "error", cleanCause)
	}
	return nil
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
	d, err := scanDelivery(row, true)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// RecentDeliveries returns the most recent outbound webhook deliveries, newest
// first (used by ops.Config.Webhooks). Endpoint secrets, raw payloads, and URL
// query strings are never returned.
func (o *Outbound) RecentDeliveries(ctx context.Context, limit int) ([]Delivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := o.db.QueryContext(ctx, o.rebind(
		`SELECT d.id, d.endpoint_id, COALESCE(e.url, ''), d.subscriber_id, d.event_type,
		        d.status, d.attempts, d.response_status, d.response_body,
		        d.last_error, d.delivered_at, d.created_at, d.updated_at
		 FROM tjo_webhook_deliveries d
		 LEFT JOIN tjo_webhook_endpoints e ON e.id = d.endpoint_id
		 ORDER BY d.created_at DESC, d.id DESC
		 LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows, false)
		if err != nil {
			return nil, err
		}
		d.EndpointURL = redactURL(d.EndpointURL)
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
		 ORDER BY d.created_at DESC, d.id DESC
		 LIMIT ?`), endpointID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows, true)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PruneDeliveries deletes completed/failed delivery log entries older than
// olderThan, and abandons held deliveries older than max(olderThan, 30 days)
// so permanently disabled endpoints do not grow the table without bound.
// Pending deliveries are never pruned.
func (o *Outbound) PruneDeliveries(ctx context.Context, olderThan time.Duration) (int64, error) {
	now := o.clock()
	cutoff := now.Add(-olderThan)
	heldAge := olderThan
	const minHeldRetention = 30 * 24 * time.Hour
	if heldAge < minHeldRetention {
		heldAge = minHeldRetention
	}
	heldCutoff := now.Add(-heldAge)

	res, err := o.db.ExecContext(ctx, o.rebind(
		`DELETE FROM tjo_webhook_deliveries
		 WHERE (status IN (?, ?) AND created_at < ?)
		    OR (status = ? AND created_at < ?)`),
		string(DeliveryStatusDelivered), string(DeliveryStatusFailed), cutoff,
		string(DeliveryStatusHeld), heldCutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanEndpoint(s rowScanner) (Endpoint, error) {
	var (
		ep           Endpoint
		prevSecret   sql.NullString
		prevExp      sql.NullTime
		eventsRaw    string
		disabled     int
		reason       sql.NullString
		failingSince sql.NullTime
		disabledAt   sql.NullTime
	)
	if err := s.Scan(
		&ep.ID, &ep.SubscriberID, &ep.URL, &ep.Secret, &prevSecret, &prevExp,
		&eventsRaw, &disabled, &reason, &failingSince, &disabledAt, &ep.CreatedAt, &ep.UpdatedAt,
	); err != nil {
		return Endpoint{}, err
	}
	ep.Disabled = disabled != 0
	if prevSecret.Valid {
		ep.PreviousSecret = prevSecret.String
	}
	if prevExp.Valid {
		t := prevExp.Time.UTC()
		ep.PreviousSecretExpiresAt = &t
	}
	if reason.Valid {
		ep.DisabledReason = reason.String
	}
	if failingSince.Valid {
		t := failingSince.Time.UTC()
		ep.FailingSince = &t
	}
	if disabledAt.Valid {
		t := disabledAt.Time.UTC()
		ep.DisabledAt = &t
	}
	ep.CreatedAt = ep.CreatedAt.UTC()
	ep.UpdatedAt = ep.UpdatedAt.UTC()
	if eventsRaw != "" {
		_ = json.Unmarshal([]byte(eventsRaw), &ep.Events)
	}
	return ep, nil
}

func scanDelivery(s rowScanner, withPayload bool) (Delivery, error) {
	var (
		d           Delivery
		status      string
		respBody    sql.NullString
		lastErr     sql.NullString
		deliveredAt sql.NullTime
		err         error
	)
	if withPayload {
		err = s.Scan(
			&d.ID, &d.EndpointID, &d.EndpointURL, &d.SubscriberID, &d.EventType,
			&d.Payload, &status, &d.Attempts, &d.ResponseStatus, &respBody,
			&lastErr, &deliveredAt, &d.CreatedAt, &d.UpdatedAt,
		)
	} else {
		err = s.Scan(
			&d.ID, &d.EndpointID, &d.EndpointURL, &d.SubscriberID, &d.EventType,
			&status, &d.Attempts, &d.ResponseStatus, &respBody,
			&lastErr, &deliveredAt, &d.CreatedAt, &d.UpdatedAt,
		)
	}
	if err != nil {
		return Delivery{}, err
	}
	d.Status = DeliveryStatus(status)
	if respBody.Valid {
		d.ResponseBody = respBody.String
	}
	if lastErr.Valid {
		d.LastError = lastErr.String
	}
	if deliveredAt.Valid {
		t := deliveredAt.Time.UTC()
		d.DeliveredAt = &t
	}
	d.CreatedAt = d.CreatedAt.UTC()
	d.UpdatedAt = d.UpdatedAt.UTC()
	return d, nil
}

func readBodyExcerpt(r io.Reader) string {
	if r == nil {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(r, maxResponseExcerptBytes))
	if len(raw) == 0 {
		return ""
	}
	// Trim trailing partial UTF-8 bytes and strip NULs so PostgreSQL TEXT accepts it.
	for len(raw) > 0 && !utf8.Valid(raw) {
		raw = raw[:len(raw)-1]
	}
	return strings.ReplaceAll(string(raw), "\x00", "")
}

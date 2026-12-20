// Package notify sends one notification over several channels: mail, SMS,
// the database (for an in-app list) and a webhook.
//
//	type OrderShipped struct{ OrderID string }
//
//	func (o OrderShipped) Channels(notify.Recipient) []string {
//	    return []string{notify.Mail, notify.Database}
//	}
//	func (o OrderShipped) ToMail(ctx context.Context, to notify.Recipient) tjo.MailMessage { ... }
//	func (o OrderShipped) ToDatabase(ctx context.Context, to notify.Recipient) map[string]any { ... }
//
//	n := notify.New(app)
//	n.Send(ctx, recipient, OrderShipped{OrderID: "42"})   // now
//	n.Queue(ctx, recipient, OrderShipped{OrderID: "42"})  // as jobs, one per channel
//
// Each channel a notification names needs its method (ToMail, ToSMS,
// ToDatabase, ToWebhook); a missing one is an error, not a silent skip. Text
// is rendered in the recipient's locale.
package notify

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
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/safehttp"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/sms"
	"golang.org/x/text/language"
)

// Channel names.
const (
	Mail     = "mail"
	SMS      = "sms"
	Database = "database"
	Webhook  = "webhook"
)

// Recipient is who a notification goes to.
type Recipient struct {
	ID     string `json:"id"`     // the database channel's owner
	Email  string `json:"email"`  // the mail channel's address
	Phone  string `json:"phone"`  // the SMS channel's number
	Locale string `json:"locale"` // BCP 47; empty means the fallback language
}

// Notification names its channels for a recipient.
type Notification interface {
	Channels(to Recipient) []string
}

// The method a notification implements for each channel it names.
type (
	MailNotification interface {
		ToMail(ctx context.Context, to Recipient) tjo.MailMessage
	}
	SMSNotification interface {
		ToSMS(ctx context.Context, to Recipient) string
	}
	DatabaseNotification interface {
		ToDatabase(ctx context.Context, to Recipient) map[string]any
	}
	WebhookNotification interface {
		ToWebhook(ctx context.Context, to Recipient) (url string, body any)
	}
)

// Stored is a notification kept by the database channel.
type Stored struct {
	ID        string
	Type      string
	Data      map[string]any
	ReadAt    *time.Time
	CreatedAt time.Time
}

// Notifier delivers notifications.
type Notifier struct {
	app     *tjo.Tjo
	db      *sql.DB
	dialect string
	client  *http.Client

	mu    sync.RWMutex
	types map[string]func() Notification
}

const jobType = "notify.deliver"

// Option configures a Notifier.
type Option func(*options)

type options struct {
	allowPrivateURLs bool
}

// WithAllowPrivateURLs lets the webhook channel reach loopback and private
// addresses (for local development and tests). Without it, a webhook to
// such an address is refused.
func WithAllowPrivateURLs() Option {
	return func(o *options) { o.allowPrivateURLs = true }
}

// New returns a Notifier for app, using its database for the database channel
// and its job manager for Queue.
func New(app *tjo.Tjo, opts ...Option) *Notifier {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	n := &Notifier{
		app: app,
		// The webhook URL may come from a user, so the client is the one
		// webhook.Outbound uses: no redirects, and no dial to a loopback,
		// private or other non-public address unless allowed (#356).
		client: &http.Client{
			Timeout:       10 * time.Second,
			Transport:     safehttp.NewTransport(nil, o.allowPrivateURLs, nil),
			CheckRedirect: safehttp.NoRedirects,
		},
		types: map[string]func() Notification{},
	}
	if app.Data != nil && app.Data.DB.Pool != nil {
		n.db, n.dialect = app.Data.DB.Pool, app.Config.Database.Type
	}
	if app.Background != nil && app.Background.Jobs != nil {
		app.Background.Jobs.RegisterHandlerFunc(jobType, n.deliverJob)
	}
	return n
}

// Register makes T known to the workers that deliver queued notifications.
// It must be JSON-encodable; Queue refuses an unregistered type.
func Register[T Notification](n *Notifier) {
	name := typeName((*T)(nil))
	n.mu.Lock()
	n.types[name] = func() Notification { var v T; return v }
	n.mu.Unlock()
}

// typeName names a notification type by what a pointer points at, so *T and
// T share a name and two pointer types do not share an empty one.
func typeName(v any) string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() + "." + t.Name()
}

// Send delivers note on every channel it names, now. All channels are tried,
// and their errors are joined.
func (n *Notifier) Send(ctx context.Context, to Recipient, note Notification) error {
	if note == nil {
		return errors.New("notify: nil notification")
	}
	var errs []error
	for _, ch := range note.Channels(to) {
		key, err := randomKey()
		if err != nil {
			return err
		}
		if err := n.deliver(ctx, ch, to, note, key); err != nil {
			errs = append(errs, fmt.Errorf("notify: %s: %w", ch, err))
		}
	}
	return errors.Join(errs...)
}

// Queue enqueues one job per channel, so a channel that fails is retried on
// its own and the ones that succeeded are not sent again.
func (n *Notifier) Queue(ctx context.Context, to Recipient, note Notification) error {
	if note == nil {
		return errors.New("notify: nil notification")
	}
	if n.app.Background == nil || n.app.Background.Jobs == nil {
		return errors.New("notify: no job manager to queue on")
	}
	name := typeName(note)
	n.mu.RLock()
	_, known := n.types[name]
	n.mu.RUnlock()
	if !known {
		return fmt.Errorf("notify: %s is not registered (notify.Register)", name)
	}
	body, err := json.Marshal(note)
	if err != nil {
		return fmt.Errorf("notify: encoding %s: %w", name, err)
	}
	recipient, err := json.Marshal(to)
	if err != nil {
		return err
	}
	for _, ch := range note.Channels(to) {
		// Empty queue lets JobManager.Enqueue route to its configured
		// DefaultQueue instead of hardcoding "default" (#494).
		job := jobs.NewJob(jobType, "", map[string]interface{}{
			"channel":      ch,
			"type":         name,
			"notification": string(body),
			"recipient":    string(recipient),
		})
		if err := n.app.Background.Jobs.Enqueue(job); err != nil {
			return fmt.Errorf("notify: enqueue %s: %w", ch, err)
		}
	}
	return nil
}

func (n *Notifier) deliverJob(ctx context.Context, job *jobs.Job) error {
	str := func(k string) string { s, _ := job.Payload[k].(string); return s }
	n.mu.RLock()
	factory, ok := n.types[str("type")]
	n.mu.RUnlock()
	if !ok {
		return fmt.Errorf("notify: %s is not registered in this process", str("type"))
	}
	note := factory()
	ptr := reflect.New(reflect.TypeOf(note))
	if err := json.Unmarshal([]byte(str("notification")), ptr.Interface()); err != nil {
		return err
	}
	var to Recipient
	if err := json.Unmarshal([]byte(str("recipient")), &to); err != nil {
		return err
	}
	// The job's id survives its retries, in the memory queue and in SQLQueue,
	// so a receiver sees the same key on each attempt of one delivery.
	ch := str("channel")
	key := job.ID + ":" + ch
	if job.ID == "" {
		// Not ":webhook" for every job without an id: a receiver would drop
		// all but the first.
		var err error
		if key, err = randomKey(); err != nil {
			return err
		}
	}
	err := n.deliver(ctx, ch, to, ptr.Elem().Interface().(Notification), key)
	if ch == SMS && errors.Is(err, sms.ErrOutcomeUnknown) {
		// The provider may have sent it, and has no idempotency key: a retry
		// may send the customer the same text twice. Not the number or the
		// text in the log.
		slog.Warn("notify: SMS outcome unknown, not retried",
			"job", job.ID, "type", str("type"), "error", err)
		return nil
	}
	return err
}

// randomKey is 32 hex characters from crypto/rand: a stored notification's
// id, and the Idempotency-Key of a delivery that has no job.
func randomKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// deliver sends one channel, with text rendered in the recipient's language.
// key is the delivery's Idempotency-Key, sent with a webhook.
func (n *Notifier) deliver(ctx context.Context, ch string, to Recipient, note Notification, key string) error {
	// Always the recipient's language, never the request's: a Swedish admin
	// shipping an English customer's order sends English, and Send and Queue
	// (whose worker has no request) agree. A missing or malformed locale is
	// the fallback language.
	tag, err := language.Parse(to.Locale)
	if err != nil {
		tag = language.Und
	}
	ctx = i18n.WithPrinter(ctx, i18n.Default().Printer(tag))
	switch ch {
	case Mail:
		m, ok := note.(MailNotification)
		if !ok {
			return missing(note, "ToMail")
		}
		return n.app.SendMail(ctx, m.ToMail(ctx, to))
	case SMS:
		m, ok := note.(SMSNotification)
		if !ok {
			return missing(note, "ToSMS")
		}
		if n.app.Background == nil || n.app.Background.SMS == nil {
			return errors.New("no SMS module")
		}
		if to.Phone == "" {
			return errors.New("the recipient has no phone number")
		}
		return n.app.Background.SMS.Send(to.Phone, m.ToSMS(ctx, to), true)
	case Database:
		m, ok := note.(DatabaseNotification)
		if !ok {
			return missing(note, "ToDatabase")
		}
		return n.store(ctx, to, typeName(note), m.ToDatabase(ctx, to))
	case Webhook:
		m, ok := note.(WebhookNotification)
		if !ok {
			return missing(note, "ToWebhook")
		}
		url, body := m.ToWebhook(ctx, to)
		return n.post(ctx, url, body, key)
	default:
		return fmt.Errorf("unknown channel %q", ch)
	}
}

func missing(note Notification, method string) error {
	return fmt.Errorf("%T names the channel but has no %s method", note, method)
}

func (n *Notifier) post(ctx context.Context, url string, body any, key string) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	res, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		// Drained so the connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		res.Body.Close()
	}()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("webhook answered %d", res.StatusCode)
	}
	return nil
}

// Migrate creates the table the database channel writes to, and its index.
//
// It looks in the catalogue first and runs DDL only for what is missing, so
// an application running as a role that may only read and write rows starts
// fine once the table exists (on Postgres even CREATE ... IF NOT EXISTS needs
// CREATE on the schema). A failed CREATE is checked again, because another
// instance starting at the same moment may have made it.
func (n *Notifier) Migrate(ctx context.Context) error {
	if n.db == nil {
		return errors.New("notify: no database")
	}
	type object struct{ name, ddl string }
	var objects []object
	switch n.dialect {
	case "postgres", "postgresql", "pgx":
		objects = []object{
			{"tjo_notifications", `CREATE TABLE IF NOT EXISTS tjo_notifications (id VARCHAR(32) PRIMARY KEY, recipient_id VARCHAR(255) NOT NULL, type VARCHAR(255) NOT NULL, data TEXT NOT NULL, read_at TIMESTAMPTZ NULL, created_at TIMESTAMPTZ NOT NULL)`},
			{"tjo_notifications_unread", `CREATE INDEX IF NOT EXISTS tjo_notifications_unread ON tjo_notifications (recipient_id, read_at, created_at DESC)`},
		}
	case "mysql", "mariadb":
		// No CREATE INDEX IF NOT EXISTS here, so the index is part of the table.
		objects = []object{
			{"tjo_notifications", `CREATE TABLE IF NOT EXISTS tjo_notifications (id VARCHAR(32) PRIMARY KEY, recipient_id VARCHAR(255) NOT NULL, type VARCHAR(255) NOT NULL, data TEXT NOT NULL, read_at DATETIME(6) NULL, created_at DATETIME(6) NOT NULL, INDEX tjo_notifications_unread (recipient_id, read_at, created_at DESC))`},
		}
	default:
		objects = []object{
			{"tjo_notifications", `CREATE TABLE IF NOT EXISTS tjo_notifications (id TEXT PRIMARY KEY, recipient_id TEXT NOT NULL, type TEXT NOT NULL, data TEXT NOT NULL, read_at DATETIME NULL, created_at DATETIME NOT NULL)`},
			{"tjo_notifications_unread", `CREATE INDEX IF NOT EXISTS tjo_notifications_unread ON tjo_notifications (recipient_id, read_at, created_at DESC)`},
		}
	}
	create := func(q pglock.Querier) error {
		for _, o := range objects {
			// Looking and creating are tried again when they lose to another
			// instance's DDL: MySQL's 1213 (#508).
			if err := sqlerr.Ensure(ctx, q, o.name, o.ddl, func() (bool, error) { return n.exists(ctx, q, o.name) }); err != nil {
				var look *sqlerr.LookError
				if errors.As(err, &look) {
					return fmt.Errorf("notify: migrate: looking for %s: %w", o.name, look.Err)
				}
				return fmt.Errorf("notify: migrate: %w", err)
			}
		}
		return nil
	}
	switch n.dialect {
	case "postgres", "postgresql", "pgx":
	default:
		return create(n.db)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing is created one instance at a time.
	return pglock.Ensure(ctx, n.db, pglock.NotifySchema, func(q pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := n.exists(ctx, q, o.name); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

// exists reports whether a table or index of that name is in the catalogue.
func (n *Notifier) exists(ctx context.Context, q pglock.Querier, name string) (bool, error) {
	var query string
	switch n.dialect {
	case "postgres", "postgresql", "pgx":
		query = `SELECT to_regclass($1) IS NOT NULL`
	case "mysql", "mariadb":
		query = `SELECT COUNT(*) > 0 FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
	default:
		query = `SELECT COUNT(*) > 0 FROM sqlite_master WHERE name = ?`
	}
	var found bool
	err := q.QueryRowContext(ctx, query, name).Scan(&found)
	return found, err
}

func (n *Notifier) store(ctx context.Context, to Recipient, typ string, data map[string]any) error {
	if n.db == nil {
		return errors.New("no database")
	}
	if to.ID == "" {
		return errors.New("the recipient has no ID")
	}
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	id, err := randomKey()
	if err != nil {
		return err
	}
	_, err = n.db.ExecContext(ctx, n.rebind(
		`INSERT INTO tjo_notifications (id, recipient_id, type, data, created_at) VALUES (?, ?, ?, ?, ?)`),
		id, to.ID, typ, string(body), time.Now().UTC())
	return err
}

// Unread returns the recipient's unread notifications, newest first.
func (n *Notifier) Unread(ctx context.Context, recipientID string) ([]Stored, error) {
	if n.db == nil {
		return nil, errors.New("notify: no database")
	}
	rows, err := n.db.QueryContext(ctx, n.rebind(
		`SELECT id, type, data, created_at FROM tjo_notifications WHERE recipient_id = ? AND read_at IS NULL ORDER BY created_at DESC`),
		recipientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Stored
	for rows.Next() {
		var s Stored
		var data string
		if err := rows.Scan(&s.ID, &s.Type, &data, &s.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &s.Data); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// MarkRead marks one of the recipient's notifications read. The recipient is
// part of the condition, so one user cannot mark another's.
func (n *Notifier) MarkRead(ctx context.Context, recipientID, id string) error {
	if n.db == nil {
		return errors.New("notify: no database")
	}
	_, err := n.db.ExecContext(ctx, n.rebind(
		`UPDATE tjo_notifications SET read_at = ? WHERE id = ? AND recipient_id = ? AND read_at IS NULL`),
		time.Now().UTC(), id, recipientID)
	return err
}

// All returns every notification stored for recipientID, read or not,
// newest first: what a data-access request (GDPR article 15) is answered
// with for this table.
func (n *Notifier) All(ctx context.Context, recipientID string) ([]Stored, error) {
	if n.db == nil {
		return nil, errors.New("notify: no database")
	}
	rows, err := n.db.QueryContext(ctx, n.rebind(
		`SELECT id, type, data, read_at, created_at FROM tjo_notifications WHERE recipient_id = ? ORDER BY created_at DESC`),
		recipientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Stored
	for rows.Next() {
		var (
			s    Stored
			data string
			read sql.NullTime
		)
		if err := rows.Scan(&s.ID, &s.Type, &data, &read, &s.CreatedAt); err != nil {
			return nil, err
		}
		if read.Valid {
			s.ReadAt = &read.Time
		}
		if err := json.Unmarshal([]byte(data), &s.Data); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Forget deletes every notification stored for recipientID, for an erasure
// (GDPR article 17). Forgetting a recipient with none is not an error.
func (n *Notifier) Forget(ctx context.Context, recipientID string) error {
	if n.db == nil {
		return errors.New("notify: no database")
	}
	_, err := n.db.ExecContext(ctx, n.rebind(`DELETE FROM tjo_notifications WHERE recipient_id = ?`), recipientID)
	return err
}

func (n *Notifier) rebind(q string) string {
	switch n.dialect {
	case "postgres", "postgresql", "pgx":
		var b strings.Builder
		i := 0
		for _, r := range q {
			if r == '?' {
				i++
				fmt.Fprintf(&b, "$%d", i)
				continue
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	return q
}

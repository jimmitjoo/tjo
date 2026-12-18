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
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/jobs"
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
	MailNotification     interface{ ToMail(ctx context.Context, to Recipient) tjo.MailMessage }
	SMSNotification      interface{ ToSMS(ctx context.Context, to Recipient) string }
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

// New returns a Notifier for app, using its database for the database channel
// and its job manager for Queue.
func New(app *tjo.Tjo) *Notifier {
	n := &Notifier{
		app:    app,
		client: &http.Client{Timeout: 10 * time.Second},
		types:  map[string]func() Notification{},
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
	var zero T
	n.mu.Lock()
	n.types[typeName(zero)] = func() Notification { var v T; return v }
	n.mu.Unlock()
}

func typeName(v any) string {
	t := reflect.TypeOf(v)
	return t.PkgPath() + "." + t.Name()
}

// Send delivers note on every channel it names, now. All channels are tried,
// and their errors are joined.
func (n *Notifier) Send(ctx context.Context, to Recipient, note Notification) error {
	var errs []error
	for _, ch := range note.Channels(to) {
		if err := n.deliver(ctx, ch, to, note); err != nil {
			errs = append(errs, fmt.Errorf("notify: %s: %w", ch, err))
		}
	}
	return errors.Join(errs...)
}

// Queue enqueues one job per channel, so a channel that fails is retried on
// its own and the ones that succeeded are not sent again.
func (n *Notifier) Queue(ctx context.Context, to Recipient, note Notification) error {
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
		job := jobs.NewJob(jobType, "default", map[string]interface{}{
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
	return n.deliver(ctx, str("channel"), to, ptr.Elem().Interface().(Notification))
}

// deliver sends one channel, with text rendered in the recipient's language.
func (n *Notifier) deliver(ctx context.Context, ch string, to Recipient, note Notification) error {
	if to.Locale != "" {
		ctx = i18n.WithPrinter(ctx, i18n.Default().Printer(language.Make(to.Locale)))
	}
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
		return n.post(ctx, url, body)
	default:
		return fmt.Errorf("unknown channel %q", ch)
	}
}

func missing(note Notification, method string) error {
	return fmt.Errorf("%T names the channel but has no %s method", note, method)
}

func (n *Notifier) post(ctx context.Context, url string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("webhook answered %d", res.StatusCode)
	}
	return nil
}

// Migrate creates the table the database channel writes to.
func (n *Notifier) Migrate(ctx context.Context) error {
	if n.db == nil {
		return errors.New("notify: no database")
	}
	var ddl []string
	switch n.dialect {
	case "postgres", "postgresql", "pgx":
		ddl = []string{
			`CREATE TABLE IF NOT EXISTS tjo_notifications (id VARCHAR(32) PRIMARY KEY, recipient_id VARCHAR(255) NOT NULL, type VARCHAR(255) NOT NULL, data TEXT NOT NULL, read_at TIMESTAMPTZ NULL, created_at TIMESTAMPTZ NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS tjo_notifications_recipient ON tjo_notifications (recipient_id, read_at)`,
		}
	case "mysql", "mariadb":
		// MySQL has no CREATE INDEX IF NOT EXISTS, so the index is part of
		// the table.
		ddl = []string{
			`CREATE TABLE IF NOT EXISTS tjo_notifications (id VARCHAR(32) PRIMARY KEY, recipient_id VARCHAR(255) NOT NULL, type VARCHAR(255) NOT NULL, data TEXT NOT NULL, read_at DATETIME(6) NULL, created_at DATETIME(6) NOT NULL, INDEX tjo_notifications_recipient (recipient_id, read_at))`,
		}
	default:
		ddl = []string{
			`CREATE TABLE IF NOT EXISTS tjo_notifications (id TEXT PRIMARY KEY, recipient_id TEXT NOT NULL, type TEXT NOT NULL, data TEXT NOT NULL, read_at DATETIME NULL, created_at DATETIME NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS tjo_notifications_recipient ON tjo_notifications (recipient_id, read_at)`,
		}
	}
	for _, q := range ddl {
		if _, err := n.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("notify: migrate: %w", err)
		}
	}
	return nil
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
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	_, err = n.db.ExecContext(ctx, n.rebind(
		`INSERT INTO tjo_notifications (id, recipient_id, type, data, created_at) VALUES (?, ?, ?, ?, ?)`),
		hex.EncodeToString(b[:]), to.ID, typ, string(body), time.Now().UTC())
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

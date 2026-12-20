package gdpr

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
)

// The kinds of request.
const (
	KindExport = "export"
	KindErase  = "erase"
)

// The states of a request. A request is requested until a job claims it,
// running while one has it, and done or failed after; a failed request is
// claimed again by the job's retry.
const (
	StatusRequested = "requested"
	StatusRunning   = "running"
	StatusDone      = "done"
	StatusFailed    = "failed"
)

// ErrLostClaim is returned by a job whose request another delivery took
// over after its lease ran out: its outcome is not recorded, because the
// request is no longer its own.
var ErrLostClaim = errors.New("gdpr: the request was taken over by another delivery")

// Request is a row of tjo_gdpr_requests: that a person asked, and what came
// of it. It holds the subject's ID, an opaque key, and never an email or a
// name, so the record that a request was answered outlives the erasure it
// records.
type Request struct {
	ID          string
	Kind        string
	SubjectID   string
	Status      string
	Error       string
	ExportKey   string // where an export was stored
	RequestedAt time.Time
	CompletedAt time.Time // zero until done
}

// Requests is tjo_gdpr_requests.
type Requests struct {
	db      *sql.DB
	dialect jobs.Dialect
	now     func() time.Time
}

// NewRequests returns the requests stored in db.
func NewRequests(db *sql.DB, dialect jobs.Dialect) (*Requests, error) {
	if db == nil {
		return nil, errors.New("gdpr: NewRequests needs a database")
	}
	return &Requests{db: db, dialect: dialect, now: time.Now}, nil
}

// SetClock sets the clock requests are timed by. Nil is time.Now.
func (q *Requests) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	q.now = now
}

// Migrate creates tjo_gdpr_requests if it is missing. Times are Unix
// milliseconds, 0 for not yet.
func (q *Requests) Migrate(ctx context.Context) error {
	key, text := "VARCHAR(191)", "VARCHAR(191)"
	if q.dialect == jobs.DialectMySQL {
		// Exact, so keys compare as on the other databases (#444).
		collation, err := sqlkeys.Collation(ctx, q.db)
		if err != nil {
			return fmt.Errorf("gdpr: migrate: %w", err)
		}
		key, text = sqlkeys.Type(collation, 32), sqlkeys.Type(collation, 191)
	}
	ddl := `CREATE TABLE tjo_gdpr_requests (
		id ` + key + ` NOT NULL PRIMARY KEY,
		kind VARCHAR(16) NOT NULL,
		subject_id ` + text + ` NOT NULL,
		status VARCHAR(16) NOT NULL,
		requested_at BIGINT NOT NULL,
		claimed_at BIGINT NOT NULL DEFAULT 0,
		completed_at BIGINT NOT NULL DEFAULT 0,
		error TEXT,
		export_key VARCHAR(255))`
	create := func(db pglock.Querier) error {
		// Another instance may be creating it at the same moment (#508).
		if err := sqlerr.Ensure(ctx, db, "tjo_gdpr_requests", ddl, func() (bool, error) { return q.exists(ctx, db) }); err != nil {
			return fmt.Errorf("gdpr: migrate: %w", err)
		}
		return nil
	}
	if q.dialect != jobs.DialectPostgres {
		return create(q.db)
	}
	// On PostgreSQL the loser of the race fails and does not find the
	// winner's table (#486), so the table is created under a lock.
	return pglock.Ensure(ctx, q.db, pglock.GDPRSchema, func(db pglock.Querier) bool {
		ok, err := q.exists(ctx, db)
		return err != nil || !ok
	}, create)
}

func (q *Requests) exists(ctx context.Context, db pglock.Querier) (bool, error) {
	query := `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`
	switch q.dialect {
	case jobs.DialectPostgres:
		query = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
	case jobs.DialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
	}
	var n int
	err := db.QueryRowContext(ctx, query, "tjo_gdpr_requests").Scan(&n)
	return n > 0, err
}

func (q *Requests) rebind(query string) string {
	if q.dialect != jobs.DialectPostgres {
		return query
	}
	return rebindPostgres(query)
}

// create stores a new request and returns its ID: 128 random bits in hex,
// which is also the name of its export, so it must not be guessable.
func (q *Requests) create(ctx context.Context, kind, subjectID string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	_, err := q.db.ExecContext(ctx, q.rebind(`INSERT INTO tjo_gdpr_requests (id, kind, subject_id, status, requested_at) VALUES (?, ?, ?, ?, ?)`),
		id, kind, subjectID, StatusRequested, q.now().UnixMilli())
	return id, err
}

// Get returns the request with id, or sql.ErrNoRows.
func (q *Requests) Get(ctx context.Context, id string) (Request, error) {
	var (
		r                    Request
		requested, completed int64
		errText, key         sql.NullString
	)
	err := q.db.QueryRowContext(ctx, q.rebind(`SELECT id, kind, subject_id, status, error, export_key, requested_at, completed_at FROM tjo_gdpr_requests WHERE id = ?`), id).
		Scan(&r.ID, &r.Kind, &r.SubjectID, &r.Status, &errText, &key, &requested, &completed)
	if err != nil {
		return Request{}, err
	}
	r.Error, r.ExportKey = errText.String, key.String
	r.RequestedAt = time.UnixMilli(requested).UTC()
	if completed > 0 {
		r.CompletedAt = time.UnixMilli(completed).UTC()
	}
	return r, nil
}

// claim moves the request to running for this delivery of its job. It
// does if the request is requested or failed, or running for longer than
// lease (the worker that had it died); the WHERE is the compare, so two
// deliveries at once cannot both match. It returns the claim: the
// claimed_at it wrote, which finish is fenced by. A takeover is at least a
// lease later than the claim it replaces, so the two never match.
func (q *Requests) claim(ctx context.Context, id, kind string, lease time.Duration) (claim int64, ok bool, err error) {
	now := q.now()
	res, err := q.db.ExecContext(ctx, q.rebind(`UPDATE tjo_gdpr_requests SET status = ?, claimed_at = ?
		WHERE id = ? AND kind = ? AND (status IN (?, ?) OR (status = ? AND claimed_at < ?))`),
		StatusRunning, now.UnixMilli(), id, kind, StatusRequested, StatusFailed, StatusRunning, now.Add(-lease).UnixMilli())
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	return now.UnixMilli(), n == 1, err
}

// finish records the outcome of the claim: done (with where an export was
// stored), or failed with the error. A claim another delivery has taken
// over matches no row, and is ErrLostClaim. Every outcome changes the
// status, so the row is counted with and without MySQL's found rows.
func (q *Requests) finish(ctx context.Context, id string, claim int64, exportKey string, failure error) error {
	var res sql.Result
	var err error
	if failure != nil {
		res, err = q.db.ExecContext(ctx, q.rebind(`UPDATE tjo_gdpr_requests SET status = ?, error = ? WHERE id = ? AND status = ? AND claimed_at = ?`),
			StatusFailed, failure.Error(), id, StatusRunning, claim)
	} else {
		var key any
		if exportKey != "" {
			key = exportKey
		}
		res, err = q.db.ExecContext(ctx, q.rebind(`UPDATE tjo_gdpr_requests SET status = ?, error = NULL, export_key = ?, completed_at = ? WHERE id = ? AND status = ? AND claimed_at = ?`),
			StatusDone, key, q.now().UnixMilli(), id, StatusRunning, claim)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrLostClaim, err)
	}
	return nil
}

// notQueued records that a request's job could not be enqueued: failed,
// with why, from requested, which no job will move it out of.
func (q *Requests) notQueued(ctx context.Context, id string, why error) error {
	_, err := q.db.ExecContext(ctx, q.rebind(`UPDATE tjo_gdpr_requests SET status = ?, error = ? WHERE id = ? AND status = ?`),
		StatusFailed, why.Error(), id, StatusRequested)
	return err
}

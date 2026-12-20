package gdpr

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
)

// Consents is the record of what each person agreed to, in tjo_consents.
// It is history and only appended to: every answer is a row, and the
// latest row for a purpose is the person's answer. "What did this person
// agree to, and when" is what it answers (GDPR article 7(1)).
//
// Consents is also the Source for that history: an export includes it, and
// an erasure keeps it under the request's Pseudonym, because the proof
// that consent was given is the reason it is kept.
type Consents struct {
	db      *sql.DB
	dialect jobs.Dialect
	now     func() time.Time
}

// Consent is one answer.
type Consent struct {
	Purpose    string    `json:"purpose"`
	Version    int       `json:"version"`
	Granted    bool      `json:"granted"`
	RecordedAt time.Time `json:"recorded_at"`
	Source     string    `json:"source"`
}

// NewConsents returns the consent record in db.
func NewConsents(db *sql.DB, dialect jobs.Dialect) (*Consents, error) {
	if db == nil {
		return nil, errors.New("gdpr: NewConsents needs a database")
	}
	return &Consents{db: db, dialect: dialect, now: time.Now}, nil
}

// SetClock sets the clock answers are timed by. Nil is time.Now.
func (c *Consents) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	c.now = now
}

// Migrate creates tjo_consents and its index if they are missing.
func (c *Consents) Migrate(ctx context.Context) error {
	id, text, name := "INTEGER PRIMARY KEY AUTOINCREMENT", "VARCHAR(191)", "VARCHAR(64)"
	switch c.dialect {
	case jobs.DialectPostgres:
		id = "BIGSERIAL PRIMARY KEY"
	case jobs.DialectMySQL:
		id = "BIGINT AUTO_INCREMENT PRIMARY KEY"
		// Exact, so ids and names compare as on the other databases (#444).
		collation, err := sqlkeys.Collation(ctx, c.db)
		if err != nil {
			return fmt.Errorf("gdpr: migrate consents: %w", err)
		}
		text, name = sqlkeys.Type(collation, 191), sqlkeys.Type(collation, 64)
	}
	objects := []struct{ name, ddl string }{
		{"tjo_consents", `CREATE TABLE tjo_consents (
			id ` + id + `,
			subject_id ` + text + ` NOT NULL,
			purpose ` + name + ` NOT NULL,
			version INTEGER NOT NULL,
			granted BOOLEAN NOT NULL,
			recorded_at BIGINT NOT NULL,
			source ` + name + ` NOT NULL)`},
		// The question asked is always one person's answer for a purpose.
		{"tjo_consents_subject", `CREATE INDEX tjo_consents_subject ON tjo_consents (subject_id, purpose, id)`},
	}
	create := func(db pglock.Querier) error {
		for _, o := range objects {
			// Another instance may be creating it at the same moment (#508).
			if err := sqlerr.Ensure(ctx, db, o.name, o.ddl, func() (bool, error) {
				return schemaHas(ctx, db, c.dialect, o.name)
			}); err != nil {
				return fmt.Errorf("gdpr: migrate consents: %w", err)
			}
		}
		return nil
	}
	if c.dialect != jobs.DialectPostgres {
		return create(c.db)
	}
	return pglock.Ensure(ctx, c.db, pglock.GDPRSchema, func(db pglock.Querier) bool {
		for _, o := range objects {
			if ok, err := schemaHas(ctx, db, c.dialect, o.name); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

// Record appends an answer: subjectID granted or refused purpose, in the
// version of its terms, through source (where it was asked, such as
// "banner" or "signup"). A purpose and a source are names as a Source's
// are; a version is 1 or more.
func (c *Consents) Record(ctx context.Context, subjectID, purpose string, version int, granted bool, source string) error {
	switch {
	case subjectID == "":
		return errors.New("gdpr: a consent needs a subject")
	case !validName.MatchString(purpose):
		return fmt.Errorf("gdpr: purpose %q is not a name (a-z, 0-9, _ and -, at most 64)", purpose)
	case !validName.MatchString(source):
		return fmt.Errorf("gdpr: source %q is not a name (a-z, 0-9, _ and -, at most 64)", source)
	case version < 1:
		return fmt.Errorf("gdpr: version %d of %s, want 1 or more", version, purpose)
	}
	_, err := c.db.ExecContext(ctx, c.rebind(`INSERT INTO tjo_consents (subject_id, purpose, version, granted, recorded_at, source) VALUES (?, ?, ?, ?, ?, ?)`),
		subjectID, purpose, version, granted, c.now().UnixMilli(), source)
	return err
}

// Current returns subjectID's latest answer for purpose, and false if
// there is none.
func (c *Consents) Current(ctx context.Context, subjectID, purpose string) (Consent, bool, error) {
	all, err := c.query(ctx, `WHERE subject_id = ? AND purpose = ? ORDER BY id DESC LIMIT 1`, subjectID, purpose)
	if err != nil || len(all) == 0 {
		return Consent{}, false, err
	}
	return all[0], true, nil
}

// Given reports whether subjectID's latest answer for purpose grants it,
// in minVersion of its terms or later. A newer version than the person
// answered is not given: they are asked again.
func (c *Consents) Given(ctx context.Context, subjectID, purpose string, minVersion int) (bool, error) {
	cur, ok, err := c.Current(ctx, subjectID, purpose)
	return ok && cur.Granted && cur.Version >= minVersion, err
}

// History returns every answer subjectID gave, oldest first.
func (c *Consents) History(ctx context.Context, subjectID string) ([]Consent, error) {
	return c.query(ctx, `WHERE subject_id = ? ORDER BY id`, subjectID)
}

func (c *Consents) query(ctx context.Context, rest string, args ...any) ([]Consent, error) {
	rows, err := c.db.QueryContext(ctx, c.rebind(`SELECT purpose, version, granted, recorded_at, source FROM tjo_consents `+rest), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Consent{}
	for rows.Next() {
		var (
			k  Consent
			at int64
		)
		if err := rows.Scan(&k.Purpose, &k.Version, &k.Granted, &at, &k.Source); err != nil {
			return nil, err
		}
		k.RecordedAt = time.UnixMilli(at).UTC()
		out = append(out, k)
	}
	return out, rows.Err()
}

// Name is the consent history's file in an export.
func (c *Consents) Name() string { return "consents" }

// Export returns the subject's answers, oldest first.
func (c *Consents) Export(ctx context.Context, s Subject) (any, error) {
	return c.History(ctx, s.ID)
}

// Erase keeps the subject's answers under the request's Pseudonym.
func (c *Consents) Erase(ctx context.Context, s Subject) error {
	_, err := c.db.ExecContext(ctx, c.rebind(`UPDATE tjo_consents SET subject_id = ? WHERE subject_id = ?`), Pseudonym(ctx), s.ID)
	return err
}

func (c *Consents) rebind(q string) string {
	if c.dialect == jobs.DialectPostgres {
		return rebindPostgres(q)
	}
	return q
}

// schemaHas reports whether the table or index name exists.
func schemaHas(ctx context.Context, db pglock.Querier, dialect jobs.Dialect, name string) (bool, error) {
	query := `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`
	args := []any{name}
	switch dialect {
	case jobs.DialectPostgres:
		query = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
	case jobs.DialectMySQL:
		query = `SELECT (SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?)
			+ (SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND index_name = ?)`
		args = append(args, name)
	}
	var n int
	err := db.QueryRowContext(ctx, query, args...).Scan(&n)
	return n > 0, err
}

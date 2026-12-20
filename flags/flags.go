// Package flags turns features on per user, per tenant or for a share of
// them, and keeps each user's answer the same from request to request.
//
// A flag is defined in code, with a default. A rule stored in tjo_flags
// replaces that default: a share of subjects (sticky, so the same users keep
// it), lists of users and tenants that always get it, and a kill switch that
// turns it off for everyone and keeps the rest. A name that is not defined is
// never on. A database that cannot be read gives every flag its default, so
// an outage neither turns on a flag that is off by default nor turns off a
// launched one whose default is on; a kill switch on a flag whose default is
// on does not hold through an outage.
//
//	set, err := flags.New(db, jobs.DialectPostgres,
//		flags.Flag{Name: "new-checkout", Description: "The new checkout"})
//	err = set.Migrate(ctx)
//	err = set.SetRule(ctx, "new-checkout", flags.Rule{Percent: 10})
//
//	r.Use(set.Middleware(flags.ActorSubject))
//	if flags.Enabled(r.Context(), "new-checkout") { ... }
//
// See docs/feature-flags.md.
package flags

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
)

// Flag is a feature defined in code. Default is its answer until a rule is
// stored for it.
type Flag struct {
	// Name is one to 100 of a-z, 0-9, - and _: "new-checkout".
	Name        string
	Description string
	Default     bool
}

// BucketBy is what a percentage rollout keeps each answer on.
type BucketBy string

const (
	// ByUser gives each user the same answer, whatever tenant they are in.
	ByUser BucketBy = "user"
	// ByTenant gives every user of a tenant the same answer.
	ByTenant BucketBy = "tenant"
)

// Rule is what is stored for a flag. It replaces the flag's default.
//
// A subject gets the flag when the rule is not Disabled and the subject's
// user is in Users, its tenant is in Tenants, or its bucket is below
// Percent. The bucket is the subject's user, or its tenant with ByTenant,
// hashed with the flag's name to 0..99: the same subject always lands in
// the same bucket, so raising Percent only adds subjects, and each flag has
// buckets of its own. A subject without that key gets a rollout only at
// 100 percent.
type Rule struct {
	// Disabled turns the flag off for everyone, lists included, and keeps
	// the rest of the rule for when it is turned on again.
	Disabled bool
	// Percent is 0 to 100.
	Percent int
	// BucketBy is ByUser when empty.
	BucketBy BucketBy
	Users    []string
	Tenants  []string
}

// Subject is who a flag is asked about. Either may be empty.
type Subject struct {
	User   string
	Tenant string
}

// on reports whether r gives flag name to who.
func (r Rule) on(name string, who Subject) bool {
	switch {
	case r.Disabled:
		return false
	case who.User != "" && slices.Contains(r.Users, who.User),
		who.Tenant != "" && slices.Contains(r.Tenants, who.Tenant):
		return true
	case r.Percent >= 100:
		return true
	}
	var key string
	switch r.BucketBy {
	case ByUser, "":
		key = who.User
	case ByTenant:
		key = who.Tenant
	default:
		return false // a BucketBy stored outside SetRule: nobody by percentage
	}
	return key != "" && bucket(name, key) < r.Percent
}

// bucket is where key lands for flag name, 0 to 99. It is FNV-1a 64 over
// name, a zero byte and key: stored rollouts depend on it, so it must not
// change between versions (TestTheBucketIsPinned).
func bucket(name, key string) int {
	h := fnv.New64a()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write([]byte(key))
	return int(h.Sum64() % 100)
}

// Set is the flags an application defines, and their rules in tjo_flags.
type Set struct {
	db      *sql.DB
	dialect jobs.Dialect
	now     func() time.Time
	defined map[string]Flag
	warned  sync.Map // a name logged once: undefined, or unreadable rules
}

var validName = regexp.MustCompile(`^[a-z0-9_-]{1,100}$`)

// New returns the set of defined flags, with their rules in db. A name that
// is not valid, or defined twice, is refused.
func New(db *sql.DB, dialect jobs.Dialect, defined ...Flag) (*Set, error) {
	if db == nil {
		return nil, errors.New("flags: New needs a database")
	}
	s := &Set{db: db, dialect: dialect, now: time.Now, defined: make(map[string]Flag, len(defined))}
	for _, f := range defined {
		if !validName.MatchString(f.Name) {
			return nil, fmt.Errorf("flags: %q is not a flag name: use 1 to 100 of a-z, 0-9, - and _", f.Name)
		}
		if _, twice := s.defined[f.Name]; twice {
			return nil, fmt.Errorf("flags: %q is defined twice", f.Name)
		}
		s.defined[f.Name] = f
	}
	return s, nil
}

// SetClock sets the clock rule changes are dated by. Nil is time.Now, so
// SetClock(app.Clock) is safe in production.
func (s *Set) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.now = now
}

// Migrate creates tjo_flags if it is missing.
func (s *Set) Migrate(ctx context.Context) error {
	key, collation := "VARCHAR(191)", ""
	if s.dialect == jobs.DialectMySQL {
		// Exact, so names compare as on the other databases (#444).
		var err error
		if collation, err = sqlkeys.Collation(ctx, s.db); err != nil {
			return fmt.Errorf("flags: migrate: %w", err)
		}
		key = sqlkeys.Type(collation, 191)
	}
	ddl := `CREATE TABLE tjo_flags (
		name ` + key + ` NOT NULL PRIMARY KEY,
		disabled BOOLEAN NOT NULL DEFAULT FALSE,
		percent INTEGER NOT NULL DEFAULT 0,
		bucket_by VARCHAR(16) NOT NULL DEFAULT 'user',
		users TEXT,
		tenants TEXT,
		updated_at BIGINT NOT NULL,
		CONSTRAINT tjo_flags_percent CHECK (percent >= 0 AND percent <= 100))`
	create := func(q pglock.Querier) error {
		// Another instance may be creating it at the same moment (#508).
		if err := sqlerr.Ensure(ctx, q, "tjo_flags", ddl, func() (bool, error) { return s.exists(ctx, q) }); err != nil {
			return fmt.Errorf("flags: migrate: %w", err)
		}
		return nil
	}
	if s.dialect == jobs.DialectMySQL {
		if err := create(s.db); err != nil {
			return err
		}
		// A table made before #444 is said how to convert, never converted.
		return sqlkeys.Advise(ctx, s.db, "flags", collation,
			sqlkeys.Table{Name: "tjo_flags", Columns: []sqlkeys.Column{{Name: "name", Size: 191}}})
	}
	if s.dialect != jobs.DialectPostgres {
		return create(s.db)
	}
	// On PostgreSQL the loser of the race fails and does not find the
	// winner's table (#486), so the table is created under a lock.
	return pglock.Ensure(ctx, s.db, pglock.FlagsSchema, func(q pglock.Querier) bool {
		ok, err := s.exists(ctx, q)
		return err != nil || !ok
	}, create)
}

func (s *Set) exists(ctx context.Context, q pglock.Querier) (bool, error) {
	query := `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`
	switch s.dialect {
	case jobs.DialectPostgres:
		query = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`
	case jobs.DialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
	}
	var n int
	err := q.QueryRowContext(ctx, query, "tjo_flags").Scan(&n)
	return n > 0, err
}

// SetRule stores the rule for a defined flag, replacing any rule it had.
func (s *Set) SetRule(ctx context.Context, name string, r Rule) error {
	if _, ok := s.defined[name]; !ok {
		return fmt.Errorf("flags: %q is not a defined flag", name)
	}
	if r.Percent < 0 || r.Percent > 100 {
		return fmt.Errorf("flags: %q: percent %d is not 0 to 100", name, r.Percent)
	}
	if r.BucketBy == "" {
		r.BucketBy = ByUser
	}
	if r.BucketBy != ByUser && r.BucketBy != ByTenant {
		return fmt.Errorf("flags: %q: BucketBy %q is not ByUser or ByTenant", name, r.BucketBy)
	}
	users, err := joinIDs(name, r.Users)
	if err != nil {
		return err
	}
	tenants, err := joinIDs(name, r.Tenants)
	if err != nil {
		return err
	}
	args := []any{name, r.Disabled, r.Percent, string(r.BucketBy), users, tenants, s.now().UnixMilli()}
	query := `INSERT INTO tjo_flags (name, disabled, percent, bucket_by, users, tenants, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET disabled = excluded.disabled, percent = excluded.percent,
			bucket_by = excluded.bucket_by, users = excluded.users, tenants = excluded.tenants,
			updated_at = excluded.updated_at`
	switch s.dialect {
	case jobs.DialectMySQL:
		query = `INSERT INTO tjo_flags (name, disabled, percent, bucket_by, users, tenants, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE disabled = ?, percent = ?, bucket_by = ?, users = ?, tenants = ?, updated_at = ?`
		args = append(args, args[1:]...)
	case jobs.DialectPostgres:
		query = rebindPostgres(query)
	}
	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("flags: %q: %w", name, err)
	}
	return nil
}

// joinIDs is the stored form of a list: one ID per line.
func joinIDs(name string, ids []string) (string, error) {
	for _, id := range ids {
		if id == "" || strings.ContainsAny(id, "\r\n") {
			return "", fmt.Errorf("flags: %q: %q is not an ID: it is empty or holds a line break", name, id)
		}
	}
	return strings.Join(ids, "\n"), nil
}

// splitIDs reads a stored list. A list edited outside SetRule (an admin
// text area sends CRLF and a trailing line) splits the same: spaces around
// an ID and blank lines are dropped, so no entry is ever empty.
func splitIDs(stored string) []string {
	var ids []string
	for _, line := range strings.Split(stored, "\n") {
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// Rule returns the rule stored for name, and whether there is one.
func (s *Set) Rule(ctx context.Context, name string) (Rule, bool, error) {
	rules, err := s.rules(ctx, name)
	if err != nil {
		return Rule{}, false, err
	}
	r, ok := rules[name]
	return r, ok, nil
}

// Row is a rule as tjo_flags stores it, for registering the table in the
// admin panel; flags does not import admin:
//
//	panel.Register(admin.Resource{Model: flags.Row{}, Table: "tjo_flags", Name: "flags", PrimaryKey: "name"})
//
// Call Sync at start so every defined flag has a row to edit. The panel
// cannot create one, because the name is the key and a key is never
// edited, and a name that is not defined would answer nothing. Deleting a
// row there gives the flag back its default until the next Sync writes it
// again. The lists are text areas, one ID per line.
type Row struct {
	Name      string `db:"name"`
	Disabled  bool   `db:"disabled"`
	Percent   int    `db:"percent" admin:"required"`
	BucketBy  string `db:"bucket_by" admin:"required,choices=user|tenant"`
	Users     string `db:"users" admin:"widget=longtext"`
	Tenants   string `db:"tenants" admin:"widget=longtext"`
	UpdatedAt int64  `db:"updated_at" admin:"readonly"`
}

// Sync gives every defined flag that has no rule a row that answers as its
// default (everyone at 100 percent for a flag that is on by default, and
// nobody for one that is off), and leaves every rule that is there alone.
// It is for the admin panel, which edits rows and cannot create them; see
// Row.
func (s *Set) Sync(ctx context.Context) error {
	query := `INSERT INTO tjo_flags (name, disabled, percent, bucket_by, users, tenants, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	switch s.dialect {
	case jobs.DialectMySQL:
		query += ` ON DUPLICATE KEY UPDATE name = name`
	case jobs.DialectPostgres:
		query = rebindPostgres(query + ` ON CONFLICT (name) DO NOTHING`)
	default:
		query += ` ON CONFLICT (name) DO NOTHING`
	}
	now := s.now().UnixMilli()
	names := make([]string, 0, len(s.defined))
	for name := range s.defined {
		names = append(names, name)
	}
	slices.Sort(names) // one order, so instances syncing at once take row locks alike
	for _, name := range names {
		percent := 0
		if s.defined[name].Default {
			percent = 100
		}
		if _, err := s.db.ExecContext(ctx, query, name, false, percent, string(ByUser), "", "", now); err != nil {
			return fmt.Errorf("flags: sync %q: %w", name, err)
		}
	}
	return nil
}

// rules reads the stored rules: the one for name, or every rule when name
// is empty.
func (s *Set) rules(ctx context.Context, name string) (map[string]Rule, error) {
	query := `SELECT name, disabled, percent, bucket_by, users, tenants FROM tjo_flags`
	var args []any
	if name != "" {
		query += ` WHERE name = ?`
		args = append(args, name)
		if s.dialect == jobs.DialectPostgres {
			query = rebindPostgres(query)
		}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Rule{}
	for rows.Next() {
		var (
			n, by          string
			users, tenants sql.NullString // NULL is an emptied admin text area
			disabled       bool
			percent        int
		)
		if err := rows.Scan(&n, &disabled, &percent, &by, &users, &tenants); err != nil {
			return nil, err
		}
		out[n] = Rule{Disabled: disabled, Percent: percent, BucketBy: BucketBy(by), Users: splitIDs(users.String), Tenants: splitIDs(tenants.String)}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Enabled reports whether flag name is on for who. It reads the flag's rule
// from the database each time: in a request, flags.Enabled under Middleware
// reads every rule once instead.
func (s *Set) Enabled(ctx context.Context, name string, who Subject) bool {
	f, ok := s.flag(name)
	if !ok {
		return false
	}
	rules, err := s.rules(ctx, name)
	if err != nil {
		s.unreadable(err)
		return f.Default
	}
	return answer(f, rules, who)
}

func answer(f Flag, rules map[string]Rule, who Subject) bool {
	r, ok := rules[f.Name]
	if !ok {
		return f.Default
	}
	return r.on(f.Name, who)
}

// flag is the defined flag name. An undefined name is logged, once.
func (s *Set) flag(name string) (Flag, bool) {
	f, ok := s.defined[name]
	if !ok {
		if _, seen := s.warned.LoadOrStore("undefined:"+name, true); !seen {
			slog.Warn("flags: a flag that is not defined was asked for; it is off", "flag", name)
		}
	}
	return f, ok
}

// unreadable logs, once, that the rules could not be read and the defaults
// are answered.
func (s *Set) unreadable(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	if _, seen := s.warned.LoadOrStore("unreadable", true); !seen {
		slog.Error("flags: the rules could not be read; every flag is its default", "error", err)
	}
}

// rebindPostgres numbers the ? placeholders as $1, $2, ...
func rebindPostgres(q string) string {
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

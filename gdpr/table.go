package gdpr

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/jobs"
)

// identifier is a table or column name a Table puts in SQL. It is checked,
// not quoted: names are the application's, and one that is not this plain
// is a mistake to refuse.
var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// Erasure is what erasing does to a table's rows: Delete, or Anonymize.
type Erasure struct {
	anonymize func(Subject) map[string]any
}

// Delete deletes the subject's rows.
var Delete = Erasure{}

// Anonymize overwrites columns of the subject's rows instead of deleting
// them, for a row that other records refer to or must keep: the users row,
// which orders point at. fn gives the values for a subject, so a unique
// column can be given a value of its own ("erased-<id>@invalid").
func Anonymize(fn func(Subject) map[string]any) Erasure {
	return Erasure{anonymize: fn}
}

// TableConfig describes a table of the application's that holds personal
// data.
type TableConfig struct {
	// Name is the source's name, and its file in the export.
	Name string
	// Table is the table, and Key its column that holds the subject's ID.
	Table string
	Key   string
	// Columns are what the export includes. Empty is every column but those
	// that hold credentials: password, secret, private_key, recovery_codes,
	// token, and any name ending in _hash, _secret or _token or starting
	// with password.
	Columns []string
	// Erasure is Delete (the zero value) or Anonymize.
	Erasure Erasure
}

// Table is a Source over one table of the application's own.
type Table struct {
	db      *sql.DB
	dialect jobs.Dialect
	cfg     TableConfig
}

// NewTable returns the source for cfg. Every name in cfg must be a plain
// identifier, and the source name a valid one; anything else is refused
// here, before any SQL is made from it.
func NewTable(db *sql.DB, dialect jobs.Dialect, cfg TableConfig) (*Table, error) {
	if db == nil {
		return nil, errors.New("gdpr: NewTable needs a database")
	}
	if !validName.MatchString(cfg.Name) || cfg.Name == "manifest" {
		return nil, fmt.Errorf("gdpr: %q is not a source name", cfg.Name)
	}
	for _, name := range append([]string{cfg.Table, cfg.Key}, cfg.Columns...) {
		if !identifier.MatchString(name) {
			return nil, fmt.Errorf("gdpr: %s: %q is not a table or column name", cfg.Name, name)
		}
	}
	cfg.Columns = slices.Clone(cfg.Columns)
	return &Table{db: db, dialect: dialect, cfg: cfg}, nil
}

// Name is the source's name.
func (t *Table) Name() string { return t.cfg.Name }

// credential reports whether an exported column is left out of an export
// that names no columns.
func credential(column string) bool {
	c := strings.ToLower(column)
	switch c {
	case "password", "secret", "private_key", "recovery_codes", "token":
		return true
	}
	return strings.HasPrefix(c, "password") || strings.HasSuffix(c, "_hash") ||
		strings.HasSuffix(c, "_secret") || strings.HasSuffix(c, "_token")
}

// Export returns the subject's rows, each a map from column to value.
func (t *Table) Export(ctx context.Context, s Subject) (any, error) {
	columns := "*"
	if len(t.cfg.Columns) > 0 {
		columns = strings.Join(t.cfg.Columns, ", ")
	}
	rows, err := t.db.QueryContext(ctx, t.rebind(`SELECT `+columns+` FROM `+t.cfg.Table+` WHERE `+t.cfg.Key+` = ?`), s.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for rows.Next() {
		values := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(names))
		for i, name := range names {
			if len(t.cfg.Columns) == 0 && credential(name) {
				continue
			}
			// MySQL returns text as bytes; JSON would make it base64.
			if b, ok := values[i].([]byte); ok && utf8.Valid(b) {
				values[i] = string(b)
			}
			row[name] = values[i]
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Erase deletes the subject's rows, or anonymizes them.
func (t *Table) Erase(ctx context.Context, s Subject) error {
	if t.cfg.Erasure.anonymize == nil {
		_, err := t.db.ExecContext(ctx, t.rebind(`DELETE FROM `+t.cfg.Table+` WHERE `+t.cfg.Key+` = ?`), s.ID)
		return err
	}
	values := t.cfg.Erasure.anonymize(s)
	if len(values) == 0 {
		return fmt.Errorf("gdpr: %s: Anonymize gave no columns", t.cfg.Name)
	}
	columns := make([]string, 0, len(values))
	for c := range values {
		if !identifier.MatchString(c) {
			return fmt.Errorf("gdpr: %s: %q is not a column name", t.cfg.Name, c)
		}
		columns = append(columns, c)
	}
	slices.Sort(columns)
	set := make([]string, len(columns))
	args := make([]any, 0, len(columns)+1)
	for i, c := range columns {
		set[i] = c + " = ?"
		args = append(args, values[c])
	}
	args = append(args, s.ID)
	_, err := t.db.ExecContext(ctx, t.rebind(`UPDATE `+t.cfg.Table+` SET `+strings.Join(set, ", ")+` WHERE `+t.cfg.Key+` = ?`), args...)
	return err
}

func (t *Table) rebind(q string) string {
	if t.dialect != jobs.DialectPostgres {
		return q
	}
	return rebindPostgres(q)
}

// rebindPostgres numbers the ? placeholders of q as PostgreSQL's $n. The
// queries here hold no literal question mark.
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

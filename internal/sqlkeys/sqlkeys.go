// Package sqlkeys is the one place tjo's stores choose the MySQL and MariaDB
// type of a column rows are looked up by: a key, an id, a name (#444).
//
// Such a column compares byte for byte, as it does on Postgres and SQLite.
// The server's default collation ignores case and accents (#351, #353), and
// utf8mb4_bin, which tjo used before, is PAD SPACE: it ignores trailing
// spaces, so "s" and "s " were one key. The collations here are NO PAD.
//
// Converting a column into one of them cannot merge two rows: rows that are
// equal byte for byte were equal under any older collation too, so its keys
// already kept them apart.
package sqlkeys

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
)

// The NO PAD binary collations, in the order they are preferred.
// utf8mb4_0900_bin is MySQL 8.0's, and newer MariaDB has it by the same name;
// utf8mb4_nopad_bin is MariaDB's from 10.2. A column in either is exact, so a
// MariaDB upgraded from one to having both finds its columns already right.
var exact = []string{"utf8mb4_0900_bin", "utf8mb4_nopad_bin"}

// ErrNoTable is returned by Inexact for a table that is not there, so a
// store with an optional table can skip it.
var ErrNoTable = errors.New("sqlkeys: no such table")

// ErrNoExactCollation is returned by Collation from a server with no NO PAD
// binary collation: one older than MySQL 8.0 or MariaDB 10.2.
var ErrNoExactCollation = errors.New("sqlkeys: the server has no NO PAD binary collation (utf8mb4_0900_bin or utf8mb4_nopad_bin): tjo needs MySQL 8.0 or MariaDB 10.2 or newer")

// Querier is what Collation and Inexact read with: a *sql.DB, a *sql.Tx or
// a *sql.Conn.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Collation is the collation a key column is made with on the server q
// reaches: utf8mb4_0900_bin when it has it, else utf8mb4_nopad_bin.
func Collation(ctx context.Context, q Querier) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT collation_name FROM information_schema.collations
		WHERE collation_name IN (?, ?)`, exact[0], exact[1])
	if err != nil {
		return "", fmt.Errorf("sqlkeys: listing collations: %w", err)
	}
	defer rows.Close()
	var have []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return "", err
		}
		have = append(have, c)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return choose(have)
}

func choose(have []string) (string, error) {
	for _, c := range exact {
		if slices.ContainsFunc(have, func(h string) bool { return strings.EqualFold(h, c) }) {
			return c, nil
		}
	}
	return "", ErrNoExactCollation
}

// Exacts is the NO PAD binary collations, lowercase, in the order Collation
// prefers them: for a store that checks them in SQL.
func Exacts() []string { return slices.Clone(exact) }

// Exact reports whether collation compares byte for byte with no padding.
func Exact(collation string) bool {
	return slices.ContainsFunc(exact, func(c string) bool { return strings.EqualFold(c, collation) })
}

// Type is the column type of a key of up to size characters.
func Type(collation string, size int) string {
	return fmt.Sprintf("VARCHAR(%d) CHARACTER SET utf8mb4 COLLATE %s", size, collation)
}

// Column is a key column, for Modify. MODIFY restates the whole column, so
// a NULL or a DEFAULT left out is dropped.
type Column struct {
	Name    string
	Size    int
	Null    bool
	Default string // the DEFAULT as SQL, such as '' (two quotes); empty for none
}

// Modify is the ALTER TABLE that converts columns to collation, in one
// statement, so it applies whole or not at all. The columns are sorted by
// name, so the statement a store logs is the same on every start.
func Modify(table, collation string, columns ...Column) string {
	cols := slices.Clone(columns)
	sort.Slice(cols, func(i, j int) bool { return cols[i].Name < cols[j].Name })
	modify := make([]string, len(cols))
	for i, c := range cols {
		null := " NOT NULL"
		if c.Null {
			null = " NULL"
		}
		def := ""
		if c.Default != "" {
			def = " DEFAULT " + c.Default
		}
		modify[i] = "MODIFY " + c.Name + " " + Type(collation, c.Size) + null + def
	}
	return "ALTER TABLE " + table + " " + strings.Join(modify, ", ")
}

// Inexact is those of columns, lowercased and sorted, that table in the
// current database has with a collation that is not exact: made by an older
// version. A table that is not there is ErrNoTable; a column that is not
// there is an error too, so a typo in a store cannot pass as converted. It
// only reads information_schema, so a role with rights to the rows alone can
// run it.
func Inexact(ctx context.Context, q Querier, table string, columns ...string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT column_name, COALESCE(collation_name, '')
		FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ?`, table)
	if err != nil {
		return nil, fmt.Errorf("sqlkeys: reading the columns of %s: %w", table, err)
	}
	defer rows.Close()
	found := map[string]string{}
	for rows.Next() {
		var name, collation string
		if err := rows.Scan(&name, &collation); err != nil {
			return nil, err
		}
		found[strings.ToLower(name)] = strings.ToLower(collation)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	var bad []string
	for _, c := range columns {
		c = strings.ToLower(c)
		collation, ok := found[c]
		if !ok {
			return nil, fmt.Errorf("sqlkeys: %s has no column %s", table, c)
		}
		if !Exact(collation) {
			bad = append(bad, c)
		}
	}
	sort.Strings(bad)
	return bad, nil
}

// Table is a table's key columns, for Advise.
type Table struct {
	Name    string
	Columns []Column
}

// Advise logs, for each table whose key columns an older version made in
// another collation, the ALTER TABLE that converts them, and never runs it.
// Changing a column's collation rebuilds the table with ALGORITHM=COPY, which
// blocks writes to it until the copy is done, and Migrate runs at start. The
// ALTER cannot collide (see the package comment). A table that is not there
// is skipped; only information_schema is read, so a role with rights to the
// rows alone can run it.
func Advise(ctx context.Context, q Querier, store, collation string, tables ...Table) error {
	return advise(ctx, q, collation, func(table, ddl string) {
		slog.Warn(store+": the key columns of this table compare without case and accents, or without trailing spaces, so different keys can be taken for one; run the ddl once, at a quiet moment",
			"table", table, "ddl", ddl)
	}, tables...)
}

func advise(ctx context.Context, q Querier, collation string, say func(table, ddl string), tables ...Table) error {
	for _, t := range tables {
		names := make([]string, len(t.Columns))
		for i, c := range t.Columns {
			names[i] = c.Name
		}
		bad, err := Inexact(ctx, q, t.Name, names...)
		if errors.Is(err, ErrNoTable) {
			continue
		}
		if err != nil {
			return err
		}
		if len(bad) == 0 {
			continue
		}
		var cols []Column
		for _, c := range t.Columns {
			if slices.Contains(bad, strings.ToLower(c.Name)) {
				cols = append(cols, c)
			}
		}
		say(t.Name, Modify(t.Name, collation, cols...))
	}
	return nil
}

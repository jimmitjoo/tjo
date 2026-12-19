package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// SQLiteTimeFormat is the text OpenDB has SQLite store a time.Time as: UTC,
// trailing fraction zeros trimmed. Its text order is its time order, which is
// what WHERE expiry > ? and ORDER BY created_at compare on SQLite (#389).
const SQLiteTimeFormat = "2006-01-02 15:04:05.999999999-07:00"

// sqliteOldTimeLayouts are the texts a SQLite time column may hold from
// before #389: what OpenDB writes now, time.Time.String() with a zone name
// and with a fixed offset (which prints the offset twice), RFC 3339, and
// CURRENT_TIMESTAMP's. A layout without an offset is UTC.
var sqliteOldTimeLayouts = []string{
	SQLiteTimeFormat,
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999 -0700 -0700",
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
}

// RewriteSQLiteTimes rewrites the given time columns of table into
// SQLiteTimeFormat, row by row by its key column, and returns how many values
// it wrote. It is the one-off upgrade step for a SQLite database written
// before #389: rows from then hold the writer's local zone, and they compare
// wrongly against rows written since, until rewritten.
//
// It reads every value before it writes any, in one transaction: NULLs are
// left alone, a value that is not a time stops it with nothing written, and a
// second run writes the same text again. Run it before serving traffic, and
// on the tables whose times guard something (tokens, resets) first.
func RewriteSQLiteTimes(ctx context.Context, db *sql.DB, table, key string, columns ...string) (int, error) {
	if err := validateTableName(table); err != nil {
		return 0, err
	}
	for _, name := range append([]string{key}, columns...) {
		if !isValidIdentifier(name) {
			return 0, fmt.Errorf("database: invalid column name: %q", name)
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	type value struct {
		column, at string
		key        any
	}
	var values []value
	for _, column := range columns {
		// As text: the driver parses a DATETIME column itself, and an
		// offset-less value (CURRENT_TIMESTAMP's) in the DSN's _timezone,
		// while that text is UTC whatever the connection says.
		rows, err := tx.QueryContext(ctx,
			"SELECT "+key+", CAST("+column+" AS TEXT) FROM "+table+" WHERE "+column+" IS NOT NULL")
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var k, v any
			if err := rows.Scan(&k, &v); err != nil {
				rows.Close()
				return 0, err
			}
			at, err := sqliteTime(v)
			if err != nil {
				rows.Close()
				return 0, fmt.Errorf("database: %s.%s at %s = %v: %w", table, column, key, k, err)
			}
			values = append(values, value{column, at.UTC().Format(SQLiteTimeFormat), k})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}

	for _, v := range values {
		if _, err := tx.ExecContext(ctx,
			"UPDATE "+table+" SET "+v.column+" = ? WHERE "+key+" = ?", v.at, v.key); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(values), nil
}

// sqliteTime is the instant a SQLite time column's text holds, in one of
// sqliteOldTimeLayouts, with time.Time.String()'s monotonic reading cut off.
func sqliteTime(v any) (time.Time, error) {
	var s string
	switch v := v.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return time.Time{}, fmt.Errorf("not a time: %T", v)
	}
	s, _, _ = strings.Cut(s, " m=")
	for _, layout := range sqliteOldTimeLayouts {
		if at, err := time.Parse(layout, s); err == nil {
			return at, nil
		}
	}
	return time.Time{}, fmt.Errorf("not a time: %q", s)
}

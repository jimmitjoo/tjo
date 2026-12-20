package tjo

import (
	"context"
	"database/sql"
	"strings"

	// Only stdlib performs the sql.Register call, so pgconn and pgx itself do
	// not need blank-importing alongside it. pgx v4 was a dead end: GO-2026-5004
	// is a SQL injection with no fix in the v4 line, and pgproto3/v2 carries
	// GO-2026-4518 on the same terms. v5/stdlib registers under the same "pgx"
	// driver name, so the string dispatch elsewhere is unaffected.
	_ "github.com/jackc/pgx/v5/stdlib"

	// modernc.org/sqlite rather than mattn/go-sqlite3: pure Go, no cgo.
	//
	// This costs measurable performance. Benchmarked on darwin/arm64, one write
	// connection, WAL, synchronous=NORMAL:
	//
	//	insert   mattn  6699 ns/op   modernc   8273 ns/op   1.2x slower
	//	select   mattn 32388 ns/op   modernc 100475 ns/op   3.1x slower
	//
	// It is bought deliberately. cgo makes `GOOS=linux CGO_ENABLED=0 go build`
	// impossible, and that cross-compile is not a convenience -- it is what
	// `tjo deploy` does, and what lets the release matrix be one runner instead
	// of five with a native builder per target. It also makes reproducible
	// builds nearly free: -trimpath plus a fixed build date, with no C toolchain
	// varying underneath.
	//
	// For a request doing a handful of point lookups the difference is tens of
	// microseconds against template rendering and network. If that stops being
	// true for someone, the answer is Postgres, which this framework supports
	// and which is the right call at that point anyway.
	_ "modernc.org/sqlite"
)

// OpenDB opens a pool for the database type, postgres, mysql, mariadb or
// sqlite, and pings it under ctx. A ctx that is already done opens nothing.
// The pool is closed when the ping fails.
func (g *Tjo) OpenDB(ctx context.Context, dbType, dsn string) (*sql.DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dbType == "postgres" || dbType == "postgresql" {
		dbType = "pgx"
	} else if dbType == "mysql" || dbType == "mariadb" {
		dbType = "mysql"
	} else if dbType == "sqlite" || dbType == "sqlite3" {
		// modernc registers as "sqlite"; mattn registered as "sqlite3". Both
		// spellings are accepted from configuration and normalised here, so
		// SQLITE_* settings written against either keep working.
		dbType = "sqlite"
	}

	if dbType == "sqlite" {
		dsn = withTimeFormat(withForeignKeys(withBusyTimeout(dsn)))
	}

	db, err := sql.Open(dbType, dsn)
	if err != nil {
		return nil, err
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	return db, nil
}

// withBusyTimeout makes a SQLite connection wait up to five seconds for the
// write lock instead of failing at once with SQLITE_BUSY. Without it, any two
// goroutines writing at the same moment fail, and the job queue's workers do
// exactly that: a worker that cannot record a completed job leaves it claimed,
// and it runs again when the lock goes stale. A DSN that sets its own timeout
// keeps it.
func withBusyTimeout(dsn string) string {
	if strings.Contains(dsn, "busy_timeout") || strings.Contains(dsn, "_timeout=") {
		return dsn
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&_pragma=busy_timeout(5000)"
	}
	return dsn + "?_pragma=busy_timeout(5000)"
}

// withForeignKeys enables SQLite's per-connection foreign-key enforcement.
// SQLite starts every new connection with foreign_keys=OFF, so ON DELETE
// CASCADE and REFERENCES constraints in migrations never ran on the
// application's pool (#339). A DSN that already sets foreign_keys keeps its
// setting.
func withForeignKeys(dsn string) string {
	if strings.Contains(dsn, "foreign_keys") || strings.Contains(dsn, "_fk=") {
		return dsn
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&_pragma=foreign_keys(1)"
	}
	return dsn + "?_pragma=foreign_keys(1)"
}

// withTimeFormat makes SQLite store every time.Time as UTC text in one
// sortable format, "2006-01-02 15:04:05.999999999+00:00". SQLite has no time
// type, so WHERE expiry > ? and ORDER BY created_at compare that text; the
// driver's default, t.String(), carries the writer's zone and a monotonic
// reading, and two instants in different zones (or either side of a DST
// change) then compare as the wrong way round (#389). Values read back come
// back in UTC. A DSN that sets either parameter keeps its own setting for it.
func withTimeFormat(dsn string) string {
	for _, p := range []string{"_time_format=sqlite", "_timezone=UTC"} {
		name, _, _ := strings.Cut(p, "=")
		if strings.Contains(dsn, name+"=") {
			continue
		}
		if strings.Contains(dsn, "?") {
			dsn += "&" + p
		} else {
			dsn += "?" + p
		}
	}
	return dsn
}

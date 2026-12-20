package otel

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	_ "modernc.org/sqlite"
)

func openTestSQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	return db
}

// Fail-first regression (#597): database spans emit stable OTel semconv v1.43
// attributes by default (db.system.name, db.namespace, db.query.text,
// db.operation.name) and emit legacy v1.24 names alongside them only when
// OTEL_SEMCONV_STABILITY_OPT_IN includes database/dup.
func TestTracedDB_SemconvAttributesAndDupOptIn(t *testing.T) {
	runAllOps := func(t *testing.T, optIn, dbType, dbName string) map[string]map[string]attribute.Value {
		t.Helper()
		t.Setenv("OTEL_SEMCONV_STABILITY_OPT_IN", optIn)

		db := openTestSQLite(t)
		recorder := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		defer tp.Shutdown(context.Background())

		tdb := WrapDBWithTracer(db, tp.Tracer("tjo/database"), dbType, dbName)
		ctx := context.Background()

		if err := tdb.Ping(ctx); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		if _, err := tdb.Exec(ctx, "INSERT INTO items (name) VALUES (?)", "alpha"); err != nil {
			t.Fatalf("Exec: %v", err)
		}
		rows, err := tdb.Query(ctx, "SELECT id, name FROM items")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		_ = rows.Close()

		var count int
		if err := tdb.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil {
			t.Fatalf("QueryRow: %v", err)
		}

		stmt, err := tdb.Prepare(ctx, "SELECT name FROM items WHERE id = ?")
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		srows, err := stmt.Query(ctx, 1)
		if err != nil {
			t.Fatalf("Stmt.Query: %v", err)
		}
		_ = srows.Close()
		_ = stmt.Close()

		insStmt, err := tdb.Prepare(ctx, "INSERT INTO items (name) VALUES (?)")
		if err != nil {
			t.Fatalf("Prepare insert: %v", err)
		}
		if _, err := insStmt.Exec(ctx, "beta"); err != nil {
			t.Fatalf("Stmt.Exec: %v", err)
		}
		_ = insStmt.Close()

		tx, err := tdb.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if _, err := tx.Exec(ctx, "UPDATE items SET name = ? WHERE id = ?", "gamma", 1); err != nil {
			t.Fatalf("Tx.Exec: %v", err)
		}
		trows, err := tx.Query(ctx, "SELECT id FROM items")
		if err != nil {
			t.Fatalf("Tx.Query: %v", err)
		}
		_ = trows.Close()
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit: %v", err)
		}

		byName := make(map[string]map[string]attribute.Value)
		for _, s := range recorder.Ended() {
			byName[s.Name()] = attrMap(s.Attributes())
		}
		return byName
	}

	t.Run("default emits stable v1.43 attributes only", func(t *testing.T) {
		spans := runAllOps(t, "", "postgres", "myapp")

		for _, spanName := range []string{
			"db.ping", "db.insert", "db.query", "db.query_row",
			"db.prepare", "db.stmt.query", "db.stmt.exec",
			"db.transaction", "db.tx.update", "db.tx.query",
		} {
			attrs, ok := spans[spanName]
			if !ok {
				t.Fatalf("missing span %q", spanName)
			}
			if v, ok := attrs["db.system.name"]; !ok || v.AsString() != "postgresql" {
				t.Errorf("%s: db.system.name = %q (ok=%v), want postgresql", spanName, v.String(), ok)
			}
			if v, ok := attrs["db.namespace"]; !ok || v.AsString() != "myapp" {
				t.Errorf("%s: db.namespace = %q (ok=%v), want myapp", spanName, v.String(), ok)
			}
			for _, legacy := range []string{"db.system", "db.name", "db.statement", "db.operation"} {
				if _, exists := attrs[legacy]; exists {
					t.Errorf("%s: default mode must not emit legacy %s", spanName, legacy)
				}
			}
		}

		// Query text and operation name on representative spans.
		execAttrs := spans["db.insert"]
		if v, ok := execAttrs["db.query.text"]; !ok || !strings.HasPrefix(v.AsString(), "INSERT INTO items") {
			t.Errorf("db.insert: db.query.text = %q (ok=%v)", v.String(), ok)
		}
		if v, ok := execAttrs["db.operation.name"]; !ok || v.AsString() != "INSERT" {
			t.Errorf("db.insert: db.operation.name = %q (ok=%v), want INSERT", v.String(), ok)
		}
		if v, ok := execAttrs["db.rows_affected"]; !ok || v.AsInt64() != 1 {
			t.Errorf("db.insert: db.rows_affected = %v (ok=%v), want 1", v.String(), ok)
		}

		for _, withText := range []string{"db.query", "db.query_row", "db.prepare", "db.stmt.query", "db.stmt.exec", "db.tx.query", "db.tx.update"} {
			if _, ok := spans[withText]["db.query.text"]; !ok {
				t.Errorf("%s: missing db.query.text", withText)
			}
		}
		for spanName, wantOp := range map[string]string{
			"db.query":      "SELECT",
			"db.query_row":  "SELECT",
			"db.insert":     "INSERT",
			"db.prepare":    "INSERT", // second Prepare in runAllOps overwrites map key
			"db.stmt.query": "SELECT",
			"db.stmt.exec":  "INSERT",
			"db.tx.query":   "SELECT",
			"db.tx.update":  "UPDATE",
		} {
			if v, ok := spans[spanName]["db.operation.name"]; !ok || v.AsString() != wantOp {
				t.Errorf("%s: db.operation.name = %q (ok=%v), want %q", spanName, v.String(), ok, wantOp)
			}
		}
		if v, ok := spans["db.transaction"]["db.operation.name"]; ok {
			t.Errorf("db.transaction: unexpected db.operation.name = %q, want omitted", v.AsString())
		}
		if v, ok := spans["db.transaction"]["db.transaction.status"]; !ok || v.AsString() != "commit" {
			t.Errorf("db.transaction: db.transaction.status = %q (ok=%v), want commit", v.String(), ok)
		}
	})

	t.Run("OTEL_SEMCONV_STABILITY_OPT_IN=http/dup, database/dup emits both stable and legacy", func(t *testing.T) {
		spans := runAllOps(t, "http/dup, database/dup", "postgres", "myapp")

		for _, spanName := range []string{
			"db.ping", "db.insert", "db.query", "db.query_row",
			"db.prepare", "db.stmt.query", "db.stmt.exec",
			"db.transaction", "db.tx.update", "db.tx.query",
		} {
			attrs := spans[spanName]
			if v, ok := attrs["db.system.name"]; !ok || v.AsString() != "postgresql" {
				t.Errorf("%s: db.system.name = %q (ok=%v), want postgresql", spanName, v.String(), ok)
			}
			if v, ok := attrs["db.system"]; !ok || v.AsString() != "postgres" {
				t.Errorf("%s: legacy db.system = %q (ok=%v), want postgres", spanName, v.String(), ok)
			}
			if v, ok := attrs["db.namespace"]; !ok || v.AsString() != "myapp" {
				t.Errorf("%s: db.namespace = %q (ok=%v), want myapp", spanName, v.String(), ok)
			}
			if v, ok := attrs["db.name"]; !ok || v.AsString() != "myapp" {
				t.Errorf("%s: legacy db.name = %q (ok=%v), want myapp", spanName, v.String(), ok)
			}
		}

		for _, withText := range []string{"db.query", "db.query_row", "db.insert", "db.prepare", "db.stmt.query", "db.stmt.exec", "db.tx.query", "db.tx.update"} {
			attrs := spans[withText]
			if _, ok := attrs["db.query.text"]; !ok {
				t.Errorf("%s: missing db.query.text", withText)
			}
			if _, ok := attrs["db.statement"]; !ok {
				t.Errorf("%s: missing legacy db.statement", withText)
			}
		}

		for spanName, want := range map[string]struct {
			stable string
			legacy string
		}{
			"db.query":       {stable: "SELECT", legacy: "query"},
			"db.query_row":   {stable: "SELECT", legacy: "query_row"},
			"db.insert":      {stable: "INSERT", legacy: "insert"},
			"db.prepare":     {stable: "INSERT", legacy: "prepare"},
			"db.transaction": {stable: "", legacy: "begin"},
			"db.tx.update":   {stable: "UPDATE", legacy: "update"},
		} {
			attrs := spans[spanName]
			if want.stable == "" {
				if v, ok := attrs["db.operation.name"]; ok {
					t.Errorf("%s: unexpected db.operation.name = %q, want omitted", spanName, v.AsString())
				}
			} else if v, ok := attrs["db.operation.name"]; !ok || v.AsString() != want.stable {
				t.Errorf("%s: db.operation.name = %q (ok=%v), want %q", spanName, v.String(), ok, want.stable)
			}
			if v, ok := attrs["db.operation"]; !ok || v.AsString() != want.legacy {
				t.Errorf("%s: legacy db.operation = %q (ok=%v), want %q", spanName, v.String(), ok, want.legacy)
			}
		}
	})

	t.Run("normalizes database system names and omits empty namespace", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want string
		}{
			{"postgres", "postgresql"},
			{"Postgres", "postgresql"},
			{"postgresql", "postgresql"},
			{"PGX", "postgresql"},
			{"mysql", "mysql"},
			{"mariadb", "mariadb"},
			{"sqlite", "sqlite"},
			{"SQLITE3", "sqlite"},
			{"customdb", "other_sql"},
		} {
			t.Setenv("OTEL_SEMCONV_STABILITY_OPT_IN", "database/dup")
			db := openTestSQLite(t)
			recorder := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			tdb := WrapDBWithTracer(db, tp.Tracer("tjo/database"), tc.in, "")
			if err := tdb.Ping(context.Background()); err != nil {
				t.Fatalf("Ping(%s): %v", tc.in, err)
			}
			_ = tp.Shutdown(context.Background())

			attrs := attrMap(recorder.Ended()[0].Attributes())
			if v, ok := attrs["db.system.name"]; !ok || v.AsString() != tc.want {
				t.Errorf("dbType=%q: db.system.name = %q (ok=%v), want %q", tc.in, v.String(), ok, tc.want)
			}
			if v, ok := attrs["db.system"]; !ok || v.AsString() != tc.in {
				t.Errorf("dbType=%q: legacy db.system = %q (ok=%v), want %q", tc.in, v.String(), ok, tc.in)
			}
			if _, ok := attrs["db.namespace"]; ok {
				t.Errorf("dbType=%q with empty dbName must not emit db.namespace", tc.in)
			}
			if _, ok := attrs["db.name"]; ok {
				t.Errorf("dbType=%q with empty dbName must not emit legacy db.name", tc.in)
			}
		}
	})

	t.Run("preserves SQL operation keyword casing and omits unrecognized commands", func(t *testing.T) {
		t.Setenv("OTEL_SEMCONV_STABILITY_OPT_IN", "database/dup")
		db := openTestSQLite(t)
		recorder := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		defer tp.Shutdown(context.Background())

		tdb := WrapDBWithTracer(db, tp.Tracer("tjo/database"), "sqlite", "app")
		ctx := context.Background()

		rows, err := tdb.Query(ctx, "select 1")
		if err != nil {
			t.Fatalf("lowercase Query: %v", err)
		}
		_ = rows.Close()

		if _, err := tdb.Exec(ctx, "PRAGMA user_version = 1"); err != nil {
			t.Fatalf("PRAGMA Exec: %v", err)
		}
		if _, err := tdb.Exec(ctx, "INSERT INTO items (name) VALUES ('m1'); UPDATE items SET name = 'm2'"); err != nil {
			t.Fatalf("multi-statement Exec: %v", err)
		}

		byName := make(map[string]map[string]attribute.Value)
		for _, s := range recorder.Ended() {
			byName[s.Name()] = attrMap(s.Attributes())
		}
		qAttrs := byName["db.query"]
		if v, ok := qAttrs["db.operation.name"]; !ok || v.AsString() != "select" {
			t.Errorf("lowercase query: db.operation.name = %q (ok=%v), want select", v.String(), ok)
		}
		if v, ok := qAttrs["db.operation"]; !ok || v.AsString() != "query" {
			t.Errorf("lowercase query: legacy db.operation = %q (ok=%v), want query", v.String(), ok)
		}

		eAttrs := byName["db.exec"]
		if v, ok := eAttrs["db.operation.name"]; ok {
			t.Errorf("PRAGMA exec: unexpected db.operation.name = %q, want omitted", v.AsString())
		}
		if v, ok := eAttrs["db.operation"]; !ok || v.AsString() != "exec" {
			t.Errorf("PRAGMA exec: legacy db.operation = %q (ok=%v), want exec", v.String(), ok)
		}

		mAttrs := byName["db.insert"]
		if v, ok := mAttrs["db.operation.name"]; ok {
			t.Errorf("multi-statement exec: unexpected db.operation.name = %q, want omitted", v.AsString())
		}
	})

	t.Run("http/dup alone does not enable database/dup", func(t *testing.T) {
		spans := runAllOps(t, "http/dup", "mysql", "shop")
		attrs := spans["db.query"]
		if v, ok := attrs["db.system.name"]; !ok || v.AsString() != "mysql" {
			t.Errorf("db.system.name = %q (ok=%v), want mysql", v.String(), ok)
		}
		for _, legacy := range []string{"db.system", "db.name", "db.statement", "db.operation"} {
			if _, exists := attrs[legacy]; exists {
				t.Errorf("http/dup alone must not emit legacy %s", legacy)
			}
		}
	})

	t.Run("truncates long query text and records rollback and prepare errors", func(t *testing.T) {
		t.Setenv("OTEL_SEMCONV_STABILITY_OPT_IN", "database/dup")
		db := openTestSQLite(t)
		recorder := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		defer tp.Shutdown(context.Background())

		tdb := WrapDBWithTracer(db, tp.Tracer("tjo/database"), "sqlite3", "app")
		ctx := context.Background()

		longQuery := "SELECT /* " + strings.Repeat("x", maxQueryLength+100) + " */ 1"
		rows, err := tdb.Query(ctx, longQuery)
		if err != nil {
			t.Fatalf("long Query: %v", err)
		}
		_ = rows.Close()

		tx, err := tdb.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}

		// Multi-byte UTF-8 rune straddling maxQueryLength must not produce invalid UTF-8.
		utf8Query := "SELECT /* " + strings.Repeat("a", maxQueryLength-11) + "ö */ 1"
		if got := truncateQuery(utf8Query); !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
			t.Errorf("truncateQuery split UTF-8 rune: valid=%v len=%d", utf8.ValidString(got), len(got))
		}

		if _, err := tdb.Prepare(ctx, "SELECT * FROM nonexistent_table"); err == nil {
			t.Fatal("Prepare on missing table should fail")
		}

		// Begin error path records sanitized error and ends span with Error status.
		closedDB := openTestSQLite(t)
		_ = closedDB.Close()
		closedTDB := WrapDBWithTracer(closedDB, tp.Tracer("tjo/database"), "sqlite3", "app")
		if _, err := closedTDB.Begin(ctx); err == nil {
			t.Fatal("Begin on closed DB should fail")
		}

		byName := make(map[string]sdktrace.ReadOnlySpan)
		var txStatuses []string
		for _, s := range recorder.Ended() {
			if s.Name() == "db.transaction" {
				txStatuses = append(txStatuses, s.Status().Code.String())
			}
			byName[s.Name()] = s
		}
		qAttrs := attrMap(byName["db.query"].Attributes())
		gotText := qAttrs["db.query.text"].AsString()
		gotStmt := qAttrs["db.statement"].AsString()
		if len(gotText) != maxQueryLength+3 || !strings.HasSuffix(gotText, "...") {
			t.Errorf("db.query.text not truncated: len=%d", len(gotText))
		}
		if gotStmt != gotText {
			t.Errorf("db.statement (%d) != db.query.text (%d)", len(gotStmt), len(gotText))
		}
		if len(txStatuses) != 2 || txStatuses[1] != "Error" {
			t.Errorf("db.transaction statuses = %v, want second (closed DB Begin) to be Error", txStatuses)
		}
		if byName["db.prepare"].Status().Code.String() != "Error" {
			t.Errorf("failed Prepare span status = %v, want Error", byName["db.prepare"].Status())
		}
	})
}

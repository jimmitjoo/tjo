package otel

import (
	"context"
	"database/sql"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// TracedDB wraps a sql.DB to add tracing to all database operations.
type TracedDB struct {
	db     *sql.DB
	tracer trace.Tracer
	dbName string
	dbType string
}

// WrapDB wraps a sql.DB with tracing capabilities.
func WrapDB(db *sql.DB, dbType, dbName string) *TracedDB {
	return &TracedDB{
		db:     db,
		tracer: otel.Tracer("tjo/database"),
		dbName: dbName,
		dbType: dbType,
	}
}

// WrapDBWithTracer wraps a sql.DB with a specific tracer.
func WrapDBWithTracer(db *sql.DB, tracer trace.Tracer, dbType, dbName string) *TracedDB {
	return &TracedDB{
		db:     db,
		tracer: tracer,
		dbName: dbName,
		dbType: dbType,
	}
}

// DB returns the underlying sql.DB.
func (t *TracedDB) DB() *sql.DB {
	return t.db
}

// normalizeDBSystemName maps common tjo database driver names to OpenTelemetry
// stable db.system.name values (v1.43.0). Unknown values pass through unchanged.
func normalizeDBSystemName(dbType string) string {
	switch strings.ToLower(strings.TrimSpace(dbType)) {
	case "postgres", "postgresql", "pgx":
		return semconv.DBSystemNamePostgreSQL.Value.AsString()
	case "mysql":
		return semconv.DBSystemNameMySQL.Value.AsString()
	case "mariadb":
		return semconv.DBSystemNameMariaDB.Value.AsString()
	case "sqlite", "sqlite3":
		return semconv.DBSystemNameSQLite.Value.AsString()
	default:
		return dbType
	}
}

// dbBaseAttributes returns common database span attributes following OTel
// semconv v1.43, plus legacy v1.24 attributes when emitLegacy is true.
func dbBaseAttributes(dbType, dbName string, emitLegacy bool) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		semconv.DBSystemNameKey.String(normalizeDBSystemName(dbType)),
	}
	if dbName != "" {
		attrs = append(attrs, semconv.DBNamespace(dbName))
	}
	if emitLegacy {
		attrs = append(attrs, attribute.String("db.system", dbType))
		if dbName != "" {
			attrs = append(attrs, attribute.String("db.name", dbName))
		}
	}
	return attrs
}

// dbQueryAttributes returns query text and operation attributes following OTel
// semconv v1.43, plus legacy v1.24 attributes when emitLegacy is true.
func dbQueryAttributes(query, operation string, emitLegacy bool) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if query != "" {
		truncated := truncateQuery(query)
		attrs = append(attrs, semconv.DBQueryText(truncated))
		if emitLegacy {
			attrs = append(attrs, attribute.String("db.statement", truncated))
		}
	}
	if operation != "" {
		attrs = append(attrs, semconv.DBOperationName(operation))
		if emitLegacy {
			attrs = append(attrs, attribute.String("db.operation", operation))
		}
	}
	return attrs
}

// Query executes a query and traces it.
func (t *TracedDB) Query(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := t.tracer.Start(ctx, "db.query",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(query, "query", emitLegacy)...),
	)
	defer span.End()

	rows, err := t.db.QueryContext(ctx, query, args...)
	if err != nil {
		recordSanitizedError(span, err)
	}
	return rows, err
}

// QueryRow executes a query that returns a single row and traces it.
func (t *TracedDB) QueryRow(ctx context.Context, query string, args ...interface{}) *sql.Row {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := t.tracer.Start(ctx, "db.query_row",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(query, "query_row", emitLegacy)...),
	)
	defer span.End()

	return t.db.QueryRowContext(ctx, query, args...)
}

// Exec executes a statement and traces it.
func (t *TracedDB) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	operation := detectOperation(query)
	emitLegacy := semconvDatabaseDupEnabled()

	ctx, span := t.tracer.Start(ctx, "db."+operation,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(query, operation, emitLegacy)...),
	)
	defer span.End()

	result, err := t.db.ExecContext(ctx, query, args...)
	if err != nil {
		recordSanitizedError(span, err)
	} else if result != nil {
		if rowsAffected, err := result.RowsAffected(); err == nil {
			span.SetAttributes(attribute.Int64("db.rows_affected", rowsAffected))
		}
	}
	return result, err
}

// Prepare creates a prepared statement and traces it.
func (t *TracedDB) Prepare(ctx context.Context, query string) (*TracedStmt, error) {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := t.tracer.Start(ctx, "db.prepare",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(query, "prepare", emitLegacy)...),
	)
	defer span.End()

	stmt, err := t.db.PrepareContext(ctx, query)
	if err != nil {
		recordSanitizedError(span, err)
		return nil, err
	}

	return &TracedStmt{
		stmt:   stmt,
		tracer: t.tracer,
		query:  query,
		dbType: t.dbType,
		dbName: t.dbName,
	}, nil
}

// Begin starts a transaction and traces it.
func (t *TracedDB) Begin(ctx context.Context) (*TracedTx, error) {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := t.tracer.Start(ctx, "db.transaction",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes("", "begin", emitLegacy)...),
	)

	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		recordSanitizedError(span, err)
		span.End()
		return nil, err
	}

	return &TracedTx{
		tx:     tx,
		tracer: t.tracer,
		span:   span,
		dbType: t.dbType,
		dbName: t.dbName,
	}, nil
}

// Ping verifies the database connection.
func (t *TracedDB) Ping(ctx context.Context) error {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := t.tracer.Start(ctx, "db.ping",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
	)
	defer span.End()

	err := t.db.PingContext(ctx)
	if err != nil {
		recordSanitizedError(span, err)
	}
	return err
}

// Close closes the database connection.
func (t *TracedDB) Close() error {
	return t.db.Close()
}

// TracedStmt is a traced prepared statement.
type TracedStmt struct {
	stmt   *sql.Stmt
	tracer trace.Tracer
	query  string
	dbType string
	dbName string
}

// Query executes the prepared statement with tracing.
func (s *TracedStmt) Query(ctx context.Context, args ...interface{}) (*sql.Rows, error) {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := s.tracer.Start(ctx, "db.stmt.query",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(s.dbType, s.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(s.query, "", emitLegacy)...),
	)
	defer span.End()

	rows, err := s.stmt.QueryContext(ctx, args...)
	if err != nil {
		recordSanitizedError(span, err)
	}
	return rows, err
}

// Exec executes the prepared statement with tracing.
func (s *TracedStmt) Exec(ctx context.Context, args ...interface{}) (sql.Result, error) {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := s.tracer.Start(ctx, "db.stmt.exec",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(s.dbType, s.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(s.query, "", emitLegacy)...),
	)
	defer span.End()

	result, err := s.stmt.ExecContext(ctx, args...)
	if err != nil {
		recordSanitizedError(span, err)
	}
	return result, err
}

// Close closes the prepared statement.
func (s *TracedStmt) Close() error {
	return s.stmt.Close()
}

// TracedTx is a traced transaction.
type TracedTx struct {
	tx     *sql.Tx
	tracer trace.Tracer
	span   trace.Span
	dbType string
	dbName string
}

// Query executes a query within the transaction.
func (t *TracedTx) Query(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	emitLegacy := semconvDatabaseDupEnabled()
	ctx, span := t.tracer.Start(ctx, "db.tx.query",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(query, "", emitLegacy)...),
	)
	defer span.End()

	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		recordSanitizedError(span, err)
	}
	return rows, err
}

// Exec executes a statement within the transaction.
func (t *TracedTx) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	operation := detectOperation(query)
	emitLegacy := semconvDatabaseDupEnabled()

	ctx, span := t.tracer.Start(ctx, "db.tx."+operation,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(dbBaseAttributes(t.dbType, t.dbName, emitLegacy)...),
		trace.WithAttributes(dbQueryAttributes(query, operation, emitLegacy)...),
	)
	defer span.End()

	result, err := t.tx.ExecContext(ctx, query, args...)
	if err != nil {
		recordSanitizedError(span, err)
	}
	return result, err
}

// Commit commits the transaction.
func (t *TracedTx) Commit() error {
	t.span.SetAttributes(attribute.String("db.transaction.status", "commit"))
	err := t.tx.Commit()
	if err != nil {
		recordSanitizedError(t.span, err)
	}
	t.span.End()
	return err
}

// Rollback rolls back the transaction.
func (t *TracedTx) Rollback() error {
	t.span.SetAttributes(attribute.String("db.transaction.status", "rollback"))
	err := t.tx.Rollback()
	if err != nil {
		recordSanitizedError(t.span, err)
	}
	t.span.End()
	return err
}

// truncateQuery limits query length to avoid huge spans.
const maxQueryLength = 2048

func truncateQuery(query string) string {
	if len(query) <= maxQueryLength {
		return query
	}
	return query[:maxQueryLength] + "..."
}

// detectOperation detects the SQL operation type from the query.
func detectOperation(query string) string {
	// Simple detection based on first word
	for i := 0; i < len(query); i++ {
		if query[i] != ' ' && query[i] != '\t' && query[i] != '\n' {
			// Found first non-whitespace
			end := i
			for end < len(query) && query[end] != ' ' && query[end] != '\t' && query[end] != '\n' {
				end++
			}
			word := query[i:end]
			switch {
			case len(word) >= 6 && (word[:6] == "SELECT" || word[:6] == "select"):
				return "select"
			case len(word) >= 6 && (word[:6] == "INSERT" || word[:6] == "insert"):
				return "insert"
			case len(word) >= 6 && (word[:6] == "UPDATE" || word[:6] == "update"):
				return "update"
			case len(word) >= 6 && (word[:6] == "DELETE" || word[:6] == "delete"):
				return "delete"
			default:
				return "exec"
			}
		}
	}
	return "exec"
}

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/internal/sqlarg"
)

// DB is what both *sql.DB and *sql.Tx implement, so a QueryBuilder runs the
// same way inside and outside a transaction.
//
// Only the context-taking methods: a builder that could reach Query or Exec
// would have a way to run a statement the request can no longer cancel.
type DB interface {
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

// ErrNoConnection is returned by a builder created without a database.
var ErrNoConnection = errors.New("database: no connection")

// validIdentifier matches unquoted SQL identifiers (letters, digits, underscores)
// and optional table.column qualification.
var validIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?$`)

// validBareIdentifier matches a single unquoted SQL identifier (no dot).
var validBareIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// validOrderDirection matches valid ORDER BY directions
var validOrderDirection = regexp.MustCompile(`^(ASC|DESC)$`)

// validAggregate matches aggregate function expressions like COUNT(*), SUM(column), etc.
var validAggregate = regexp.MustCompile(`(?i)^(COUNT|SUM|AVG|MIN|MAX|GROUP_CONCAT)\s*\([^)]+\)(\s+AS\s+[a-zA-Z_][a-zA-Z0-9_]*)?$`)

// validAliasPattern matches column AS alias syntax
var validAliasPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?\s+(?i)AS\s+[a-zA-Z_][a-zA-Z0-9_]*$`)

// isValidIdentifier reports whether s is a safe unquoted SQL identifier
// (column or table.column). Use isValidIdentifierFor when a dialect is known
// and reserved words may be quoted with the dialect's own quote character.
func isValidIdentifier(s string) bool {
	return validIdentifier.MatchString(s)
}

// isValidIdentifierFor reports whether s is a valid SQL identifier for dialect d.
// Plain unquoted identifiers (column or table.column) are valid on every dialect.
// Quoted forms are accepted only with the dialect's own quote character around a
// single bare identifier ("col" on DialectDollar, `col` on DialectQuestion):
// without ANSI_QUOTES, MySQL and MariaDB read "col" as a string literal, SQLite
// falls back to a string literal for an unknown "col", PostgreSQL rejects
// backticks, and requiring a bare identifier inside quotes keeps '?' out of
// DialectDollar.rebind (#376).
func isValidIdentifierFor(d Dialect, s string) bool {
	if validIdentifier.MatchString(s) {
		return true
	}
	if len(s) < 3 {
		return false
	}
	switch d {
	case DialectDollar:
		return s[0] == '"' && s[len(s)-1] == '"' && validBareIdentifier.MatchString(s[1:len(s)-1])
	case DialectQuestion:
		return s[0] == '`' && s[len(s)-1] == '`' && validBareIdentifier.MatchString(s[1:len(s)-1])
	default:
		return false
	}
}

func (qb *QueryBuilder) validIdent(s string) bool {
	return isValidIdentifierFor(qb.dialect, s)
}

// isValidOperator checks if a string is a valid SQL operator
func isValidOperator(op string) bool {
	validOps := map[string]bool{
		"=": true, "!=": true, "<>": true, "<": true, ">": true,
		"<=": true, ">=": true, "LIKE": true, "NOT LIKE": true,
		"IN": true, "NOT IN": true, "BETWEEN": true, "IS NULL": true,
		"IS NOT NULL": true, "REGEXP": true,
	}
	return validOps[strings.ToUpper(op)]
}

// QueryBuilder provides a fluent interface for building SQL queries
type QueryBuilder struct {
	db             DB
	rawDB          *sql.DB // Keep reference for transactions
	table          string
	selectCols     []string
	whereConds     []whereCondition
	requiredConds  []whereCondition // Require: ANDed outside whereConds
	orderBy        []string
	orderByParams  []interface{}
	groupBy        []string
	having         []whereCondition
	joins          []joinClause
	limitCount     int
	offsetCount    int
	unionQuery     *QueryBuilder
	unionAll       bool
	err            error // Stores validation errors
	includeTrashed bool  // For soft delete support
	dialect        Dialect

	tenancy  *tenancy        // tenant-owned tables (#171); shared, never changed
	override *tenantOverride // this statement's ForTenant or AllTenants
}

// Dialect selects the placeholder syntax the builder emits.
type Dialect int

const (
	// DialectQuestion uses ? placeholders: MySQL, MariaDB, SQLite.
	DialectQuestion Dialect = iota
	// DialectDollar uses $1, $2, ... placeholders: PostgreSQL.
	DialectDollar
)

// DialectFor maps a DATABASE_TYPE value to the placeholder syntax its driver
// expects. Unknown values get ? -- the majority of drivers -- rather than an
// error, so an unrecognised name degrades to the previous behaviour.
func DialectFor(databaseType string) Dialect {
	switch strings.ToLower(databaseType) {
	case "postgres", "postgresql", "pgx":
		return DialectDollar
	default:
		return DialectQuestion
	}
}

// rebind rewrites ? placeholders into the dialect's own syntax.
//
// The builder always emits ?, and this converts at the end. That is safe here
// because every ? it writes is a placeholder: values are never interpolated
// into the SQL, and identifiers go through isValidIdentifier, which rejects a
// literal question mark. Raw() bypasses the builder and is not rewritten.
func (d Dialect) rebind(query string) string {
	if d != DialectDollar {
		return query
	}

	var b strings.Builder
	b.Grow(len(query) + 8)

	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteString("$")
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(query[i])
	}

	return b.String()
}

type whereCondition struct {
	column   string
	operator string
	value    interface{}
	logic    string        // AND or OR
	params   []interface{} // For complex conditions like BETWEEN and IN

	// placeholders is the right-hand side of IN, NOT IN and BETWEEN, "(?, ?)"
	// or "? AND ?", whose values are in params. Only this package writes it,
	// from a count of values, so what a caller passes is never SQL text.
	placeholders string

	// raw is a complete expression carrying its own placeholders, for
	// conditions that are not "column operator value" -- vector distance, for
	// one. It is never built from caller input: the only writers are methods
	// on this type that validate their identifiers first.
	raw string
}

type joinClause struct {
	joinType string // INNER, LEFT, RIGHT, FULL
	table    string
	on       string
	params   []interface{} // for the placeholders in on: the tenant's (#171)
}

// NewQueryBuilder creates a new query builder emitting ? placeholders.
//
// Use WithDialect for PostgreSQL: its wire protocol only accepts $1, $2, ...
// and rejects ? outright.
//
// A nil db builds SQL (ToSQL) and fails every query with ErrNoConnection. It
// used to be a nil-pointer panic on the first query, which is why the project
// skeleton treated a failed database setup as fatal.
func NewQueryBuilder(db *sql.DB) *QueryBuilder {
	qb := &QueryBuilder{
		selectCols: []string{},
		whereConds: []whereCondition{},
		orderBy:    []string{},
		groupBy:    []string{},
		having:     []whereCondition{},
		joins:      []joinClause{},
	}
	// Assigned only when non-nil: a nil *sql.DB stored in the DB interface is
	// a non-nil interface, and the checks below would miss it.
	if db != nil {
		qb.db, qb.rawDB = db, db
	}
	return qb
}

// WithTx returns a copy of the builder that runs against tx instead of the
// pool, so model writes and events.DispatchTx / jobs.EnqueueTx can share one
// SQL transaction. When tx is nil, qb is returned unchanged.
func (qb *QueryBuilder) WithTx(tx *sql.Tx) *QueryBuilder {
	if tx == nil {
		return qb
	}
	clone := *qb
	clone.db = tx
	return &clone
}

// query, exec and scanRow are the only places the builder reaches the
// database, so the missing-connection check lives here once.
func (qb *QueryBuilder) query(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	if qb.db == nil {
		return nil, ErrNoConnection
	}
	return qb.db.QueryContext(ctx, query, args...)
}

func (qb *QueryBuilder) exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	if qb.db == nil {
		return nil, ErrNoConnection
	}
	return qb.db.ExecContext(ctx, query, args...)
}

func (qb *QueryBuilder) scanRow(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	if qb.db == nil {
		return ErrNoConnection
	}
	return qb.db.QueryRowContext(ctx, query, args...).Scan(dest)
}

// newQueryBuilderWithDB creates a query builder with a DB interface (for transactions)
func newQueryBuilderWithDB(db DB, rawDB *sql.DB) *QueryBuilder {
	return &QueryBuilder{
		db:         db,
		rawDB:      rawDB,
		selectCols: []string{},
		whereConds: []whereCondition{},
		orderBy:    []string{},
		groupBy:    []string{},
		having:     []whereCondition{},
		joins:      []joinClause{},
	}
}

// clone returns a copy of the builder whose condition and ordering slices
// are its own, so appending to the copy cannot write into qb's.
func (qb *QueryBuilder) clone() *QueryBuilder {
	c := *qb
	c.selectCols = append([]string(nil), qb.selectCols...)
	c.whereConds = append([]whereCondition(nil), qb.whereConds...)
	c.requiredConds = append([]whereCondition(nil), qb.requiredConds...)
	c.orderBy = append([]string(nil), qb.orderBy...)
	c.orderByParams = append([]interface{}(nil), qb.orderByParams...)
	c.groupBy = append([]string(nil), qb.groupBy...)
	c.having = append([]whereCondition(nil), qb.having...)
	c.joins = append([]joinClause(nil), qb.joins...)
	return &c
}

// WithDialect sets the placeholder syntax and identifier quoting rules for
// this builder and returns it.
func (qb *QueryBuilder) WithDialect(dialect Dialect) *QueryBuilder {
	qb.dialect = dialect
	if qb.err == nil {
		qb.err = qb.checkDialectIdentifiers()
	}
	return qb
}

// checkDialectIdentifiers re-checks identifiers already recorded on qb when
// WithDialect changes the dialect after clauses were added, so a backtick
// accepted under the default DialectQuestion cannot reach DialectDollar.
func (qb *QueryBuilder) checkDialectIdentifiers() error {
	if qb.table != "" && !qb.validIdent(qb.table) {
		return fmt.Errorf("invalid table name: %q", qb.table)
	}
	for _, col := range qb.selectCols {
		if col == "*" || isValidSelectExpression(col) {
			continue
		}
		if !qb.validIdent(col) {
			return fmt.Errorf("invalid column name: %q", col)
		}
	}
	for _, j := range qb.joins {
		if !qb.validIdent(j.table) {
			return fmt.Errorf("invalid table name in Join: %q", j.table)
		}
	}
	for _, c := range qb.whereConds {
		if c.raw == "" && !qb.validIdent(c.column) {
			return fmt.Errorf("invalid column name in WHERE: %q", c.column)
		}
	}
	for _, c := range qb.requiredConds {
		if c.raw == "" && !qb.validIdent(c.column) {
			return fmt.Errorf("invalid column name in Require: %q", c.column)
		}
	}
	for _, col := range qb.groupBy {
		if !qb.validIdent(col) {
			return fmt.Errorf("invalid column name in GroupBy: %q", col)
		}
	}
	for _, h := range qb.having {
		if h.raw == "" && !qb.validIdent(h.column) && !isValidSelectExpression(h.column) {
			return fmt.Errorf("invalid column/expression in Having: %q", h.column)
		}
	}
	for _, o := range qb.orderBy {
		fields := strings.Fields(o)
		if len(fields) == 2 && validOrderDirection.MatchString(fields[1]) && !qb.validIdent(fields[0]) {
			return fmt.Errorf("invalid column name in OrderBy: %q", fields[0])
		}
	}
	return nil
}

// Transaction executes a function within a database transaction.
// If the function returns an error, the transaction is rolled back.
// If the function returns nil, the transaction is committed.
//
// The transaction is bound to ctx: if it is cancelled before Commit,
// database/sql rolls the transaction back.
func (qb *QueryBuilder) Transaction(ctx context.Context, fn func(tx *QueryBuilder) error) error {
	if qb.rawDB == nil {
		return fmt.Errorf("cannot start transaction: %w", ErrNoConnection)
	}

	tx, err := qb.rawDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}

	// Create a new QueryBuilder that uses the transaction
	txQB := newQueryBuilderWithDB(tx, qb.rawDB).WithDialect(qb.dialect)
	txQB.tenancy = qb.tenancy

	// Execute the function
	if err := fn(txQB); err != nil {
		// Rollback on error
		if rbErr := tx.Rollback(); rbErr != nil {
			return fmt.Errorf("rollback failed: %v (original error: %w)", rbErr, err)
		}
		return err
	}

	// Commit on success
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// Table names the table, and on a builder that already has one it starts a new
// statement: the conditions, columns, joins, ordering and limits of the last
// one are dropped, and the connection and dialect are kept.
//
// The builder used to keep everything. Inside Transaction there is one builder
// for the whole callback, so the second tx.Table("accounts").Where(...) of a
// transfer read "WHERE id = 1 AND id = 2", updated nothing and returned no
// error. What is set before the first Table still applies to it.
func (qb *QueryBuilder) Table(table string) *QueryBuilder {
	if qb.table != "" {
		// The tenancy is the builder's; a statement's ForTenant or
		// AllTenants is the statement's, and ends with it.
		*qb = QueryBuilder{db: qb.db, rawDB: qb.rawDB, dialect: qb.dialect, tenancy: qb.tenancy}
	}
	if !qb.validIdent(table) {
		qb.err = fmt.Errorf("invalid table name: %q", table)
		return qb
	}
	qb.table = table
	return qb
}

// Select specifies the columns to select
func (qb *QueryBuilder) Select(columns ...string) *QueryBuilder {
	for _, col := range columns {
		// Allow * and aggregate functions like COUNT(*), SUM(column), etc.
		if col == "*" || isValidSelectExpression(col) {
			continue
		}
		if !qb.validIdent(col) {
			qb.err = fmt.Errorf("invalid column name: %q", col)
			return qb
		}
	}
	qb.selectCols = columns
	return qb
}

// isValidSelectExpression checks if a string is a valid SELECT expression
// (like COUNT(*), SUM(column), column AS alias, etc.)
func isValidSelectExpression(s string) bool {
	// Allow common aggregate functions (using pre-compiled regex for performance)
	if validAggregate.MatchString(s) {
		return true
	}
	// Allow column AS alias syntax (using pre-compiled regex for performance)
	return validAliasPattern.MatchString(s)
}

// Where adds a WHERE condition.
//
// The value is a bound parameter. With IN and NOT IN it is a list of them, a
// slice or an array, and with BETWEEN a list of two: Where("id", "IN",
// []int{1, 2}) is "id IN (?, ?)". Any other value with those operators is an
// error, before any SQL is run. WhereIn and WhereBetween say the same.
func (qb *QueryBuilder) Where(column, operator string, value interface{}) *QueryBuilder {
	return qb.addWhere("WHERE", column, operator, value, "AND")
}

// OrWhere adds an OR WHERE condition. Its value is taken as Where takes it.
func (qb *QueryBuilder) OrWhere(column, operator string, value interface{}) *QueryBuilder {
	return qb.addWhere("OrWhere", column, operator, value, "OR")
}

// addWhere validates and adds one condition of Where or OrWhere.
func (qb *QueryBuilder) addWhere(method, column, operator string, value interface{}, logic string) *QueryBuilder {
	if !qb.validIdent(column) {
		qb.err = fmt.Errorf("invalid column name in %s: %q", method, column)
		return qb
	}
	if !isValidOperator(operator) {
		qb.err = fmt.Errorf("invalid operator in %s: %q", method, operator)
		return qb
	}
	op := strings.ToUpper(operator)
	cond := whereCondition{column: column, operator: op, value: value, logic: logic}

	switch op {
	case "IN", "NOT IN", "BETWEEN":
		values, ok := listValues(value)
		if !ok {
			qb.err = fmt.Errorf("%s with %s takes a list of values, a slice or an array, not %T (WhereIn and WhereBetween take them too)", method, op, value)
			return qb
		}
		switch {
		case op == "BETWEEN" && len(values) != 2:
			qb.err = fmt.Errorf("%s with BETWEEN takes a list of two values, not %d", method, len(values))
			return qb
		case op == "BETWEEN":
			cond.placeholders = "? AND ?"
		case len(values) == 0:
			// "IN ()" is a syntax error on PostgreSQL, MySQL and MariaDB
			// (#375): no value is in an empty list, and every value is not.
			cond = whereCondition{logic: logic, raw: map[string]string{"IN": "1 = 0", "NOT IN": "1 = 1"}[op]}
			qb.whereConds = append(qb.whereConds, cond)
			return qb
		default:
			cond.placeholders = "(" + strings.TrimSuffix(strings.Repeat("?, ", len(values)), ", ") + ")"
		}
		cond.value = nil
		cond.params = values
	}

	qb.whereConds = append(qb.whereConds, cond)
	return qb
}

// listValues returns the elements of a slice or an array. []byte is one
// value to a database driver, not a list of bytes, so it is not a list here.
func listValues(value interface{}) ([]interface{}, bool) {
	if value == nil {
		return nil, false
	}
	if _, isBytes := value.([]byte); isBytes {
		return nil, false
	}
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil, false
	}
	values := make([]interface{}, v.Len())
	for i := range values {
		values[i] = v.Index(i).Interface()
	}
	return values, true
}

// Require adds a condition that every row the statement touches must meet,
// whatever else the query says. It is what a tenancy scope is made of
// (auth.ScopeTo uses it), and what Where cannot be, because the builder's
// other conditions are one flat chain: after an OrWhere,
// "org = ? AND a = ? OR b = ?" is "(org = ? AND a = ?) OR b = ?", and the
// rows of every org with b come back, or are updated, or deleted.
//
// So the required conditions are rendered first, ANDed, and the rest of the
// WHERE goes after them in parentheses:
//
//	qb.Table("invoices").Require("org", "=", org).
//	    Where("status", "=", "draft").OrWhere("status", "=", "unpaid")
//	// ... WHERE org = ? AND (status = ? OR status = ?)
//
// The same holds for every statement the builder renders a WHERE for: the
// selects behind Get, All, One, Count, Exists, Chunk and ChunkByID, and
// Update, Delete, SoftDelete and Restore. Where in the chain it is called
// does not matter, and several are all ANDed. Without any, the WHERE is
// rendered exactly as before.
//
// It takes a comparison against one bound value, so IN, NOT IN and BETWEEN,
// which take a list, are refused here, as are IS NULL and IS NOT NULL, which
// take none.
func (qb *QueryBuilder) Require(column, operator string, value interface{}) *QueryBuilder {
	if !qb.validIdent(column) {
		qb.err = fmt.Errorf("invalid column name in Require: %q", column)
		return qb
	}
	if !isValidOperator(operator) {
		qb.err = fmt.Errorf("invalid operator in Require: %q", operator)
		return qb
	}
	switch strings.ToUpper(operator) {
	case "IN", "NOT IN", "BETWEEN", "IS NULL", "IS NOT NULL":
		qb.err = fmt.Errorf("Require takes a comparison against one bound value, not %q", operator)
		return qb
	}
	qb.requiredConds = append(qb.requiredConds, whereCondition{
		column:   column,
		operator: operator,
		value:    value,
		logic:    "AND",
	})
	return qb
}

// WhereIn adds a WHERE IN condition. A nil or empty slice matches no rows
// (1 = 0) rather than emitting "IN ()", which PostgreSQL, MySQL and MariaDB
// reject as a syntax error (#375).
func (qb *QueryBuilder) WhereIn(column string, values []interface{}) *QueryBuilder {
	if !qb.validIdent(column) {
		qb.err = fmt.Errorf("invalid column name in WhereIn: %q", column)
		return qb
	}
	if len(values) == 0 {
		qb.whereConds = append(qb.whereConds, whereCondition{logic: "AND", raw: "1 = 0"})
		return qb
	}
	placeholders := make([]string, len(values))
	for i := range values {
		placeholders[i] = "?"
	}
	qb.whereConds = append(qb.whereConds, whereCondition{
		column:       column,
		operator:     "IN",
		placeholders: "(" + strings.Join(placeholders, ", ") + ")",
		params:       values,
		logic:        "AND",
	})
	return qb
}

// WhereContainsAny keeps the rows where any of columns contains needle, in
// any letter case: a search box over several columns.
//
// It is one group, (LOWER(a) LIKE LOWER(?) ESCAPE '!' OR LOWER(b) ...),
// ANDed onto the conditions before it. Those are a flat chain, so after an
// OrWhere the group binds to the last condition only: Where(x).OrWhere(y).
// WhereContainsAny(...) is "x OR (y AND group)", and x's rows come back
// whatever the needle. The builder has no grouping for OrWhere, so a query
// that needs "(x OR y) AND group" is not built from OrWhere. (Require is
// the exception: it is ANDed outside the whole chain.)
//
// That flat chain is also why this exists: a search built from Where and
// OrWhere is "filter AND a LIKE ? OR b LIKE ?", which drops the filter for
// every row that matches b. Both sides are lowered by the database rather
// than one by Go, because LIKE is case-sensitive on PostgreSQL and SQLite's
// LOWER only folds ASCII: lowering the needle in Go would make "Å" miss an
// "Å" stored in SQLite.
//
// The needle's %, _ and ! are escaped with !, so they match themselves. !
// rather than backslash, because backslash is already an escape inside
// MySQL string literals and is not on PostgreSQL and SQLite.
//
// No columns matches no rows (of what the group is ANDed onto, as above).
// An empty needle matches every row. A NUL byte in the needle is an error on
// PostgreSQL, which cannot store one in text.
func (qb *QueryBuilder) WhereContainsAny(columns []string, needle string) *QueryBuilder {
	if len(columns) == 0 {
		qb.whereConds = append(qb.whereConds, whereCondition{logic: "AND", raw: "1 = 0"})
		return qb
	}

	pattern := "%" + likeEscaper.Replace(needle) + "%"
	parts := make([]string, 0, len(columns))
	params := make([]interface{}, 0, len(columns))
	for _, column := range columns {
		if !qb.validIdent(column) {
			qb.err = fmt.Errorf("invalid column name in WhereContainsAny: %q", column)
			return qb
		}
		parts = append(parts, "LOWER("+column+") LIKE LOWER(?) ESCAPE '!'")
		params = append(params, pattern)
	}

	qb.whereConds = append(qb.whereConds, whereCondition{
		logic:  "AND",
		raw:    "(" + strings.Join(parts, " OR ") + ")",
		params: params,
	})
	return qb
}

// likeEscaper escapes LIKE's wildcards, and its escape character, with !.
var likeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// WhereBetween adds a BETWEEN condition
func (qb *QueryBuilder) WhereBetween(column string, start, end interface{}) *QueryBuilder {
	if !qb.validIdent(column) {
		qb.err = fmt.Errorf("invalid column name in WhereBetween: %q", column)
		return qb
	}
	qb.whereConds = append(qb.whereConds, whereCondition{
		column:       column,
		operator:     "BETWEEN",
		placeholders: "? AND ?",
		params:       []interface{}{start, end},
		logic:        "AND",
	})
	return qb
}

// WhereNull adds a WHERE column IS NULL condition
func (qb *QueryBuilder) WhereNull(column string) *QueryBuilder {
	if !qb.validIdent(column) {
		qb.err = fmt.Errorf("invalid column name in WhereNull: %q", column)
		return qb
	}
	qb.whereConds = append(qb.whereConds, whereCondition{
		column:   column,
		operator: "IS NULL",
		value:    "",
		logic:    "AND",
	})
	return qb
}

// WhereNotNull adds a WHERE column IS NOT NULL condition
func (qb *QueryBuilder) WhereNotNull(column string) *QueryBuilder {
	if !qb.validIdent(column) {
		qb.err = fmt.Errorf("invalid column name in WhereNotNull: %q", column)
		return qb
	}
	qb.whereConds = append(qb.whereConds, whereCondition{
		column:   column,
		operator: "IS NOT NULL",
		value:    "",
		logic:    "AND",
	})
	return qb
}

// validJoinCondition is identifier.identifier = identifier.identifier, joined
// by AND or OR. It is compiled once: compiling it on every Join was about a
// quarter of a simple join lookup (#295).
var validJoinCondition = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*\.[a-zA-Z_][a-zA-Z0-9_]*\s*=\s*[a-zA-Z_][a-zA-Z0-9_]*\.[a-zA-Z_][a-zA-Z0-9_]*(\s+(AND|OR)\s+[a-zA-Z_][a-zA-Z0-9_]*\.[a-zA-Z_][a-zA-Z0-9_]*\s*=\s*[a-zA-Z_][a-zA-Z0-9_]*\.[a-zA-Z_][a-zA-Z0-9_]*)*$`)

// isValidJoinCondition validates a JOIN ON condition
// Allows patterns like "table1.col = table2.col" or "t1.id = t2.foreign_id"
func isValidJoinCondition(on string) bool {
	return validJoinCondition.MatchString(on)
}

// Join adds an INNER JOIN
func (qb *QueryBuilder) Join(table, on string) *QueryBuilder {
	if !qb.validIdent(table) {
		qb.err = fmt.Errorf("invalid table name in Join: %q", table)
		return qb
	}
	if !isValidJoinCondition(on) {
		qb.err = fmt.Errorf("invalid JOIN condition: %q", on)
		return qb
	}
	qb.joins = append(qb.joins, joinClause{
		joinType: "INNER",
		table:    table,
		on:       on,
	})
	return qb
}

// LeftJoin adds a LEFT JOIN
func (qb *QueryBuilder) LeftJoin(table, on string) *QueryBuilder {
	if !qb.validIdent(table) {
		qb.err = fmt.Errorf("invalid table name in LeftJoin: %q", table)
		return qb
	}
	if !isValidJoinCondition(on) {
		qb.err = fmt.Errorf("invalid LEFT JOIN condition: %q", on)
		return qb
	}
	qb.joins = append(qb.joins, joinClause{
		joinType: "LEFT",
		table:    table,
		on:       on,
	})
	return qb
}

// RightJoin adds a RIGHT JOIN
func (qb *QueryBuilder) RightJoin(table, on string) *QueryBuilder {
	if !qb.validIdent(table) {
		qb.err = fmt.Errorf("invalid table name in RightJoin: %q", table)
		return qb
	}
	if !isValidJoinCondition(on) {
		qb.err = fmt.Errorf("invalid RIGHT JOIN condition: %q", on)
		return qb
	}
	qb.joins = append(qb.joins, joinClause{
		joinType: "RIGHT",
		table:    table,
		on:       on,
	})
	return qb
}

// OrderBy adds an ORDER BY clause
func (qb *QueryBuilder) OrderBy(column, direction string) *QueryBuilder {
	if !qb.validIdent(column) {
		qb.err = fmt.Errorf("invalid column name in OrderBy: %q", column)
		return qb
	}
	if direction == "" {
		direction = "ASC"
	}
	dir := strings.ToUpper(direction)
	if !validOrderDirection.MatchString(dir) {
		qb.err = fmt.Errorf("invalid ORDER BY direction: %q", direction)
		return qb
	}
	qb.orderBy = append(qb.orderBy, fmt.Sprintf("%s %s", column, dir))
	return qb
}

// GroupBy adds a GROUP BY clause
func (qb *QueryBuilder) GroupBy(columns ...string) *QueryBuilder {
	for _, col := range columns {
		if !qb.validIdent(col) {
			qb.err = fmt.Errorf("invalid column name in GroupBy: %q", col)
			return qb
		}
	}
	qb.groupBy = append(qb.groupBy, columns...)
	return qb
}

// Having adds a HAVING condition
func (qb *QueryBuilder) Having(column, operator string, value interface{}) *QueryBuilder {
	// Having can use aggregate functions like COUNT(*), SUM(column), etc.
	if !qb.validIdent(column) && !isValidSelectExpression(column) {
		qb.err = fmt.Errorf("invalid column/expression in Having: %q", column)
		return qb
	}
	if !isValidOperator(operator) {
		qb.err = fmt.Errorf("invalid operator in Having: %q", operator)
		return qb
	}
	qb.having = append(qb.having, whereCondition{
		column:   column,
		operator: operator,
		value:    value,
		logic:    "AND",
	})
	return qb
}

// Limit sets the LIMIT clause
func (qb *QueryBuilder) Limit(count int) *QueryBuilder {
	qb.limitCount = count
	return qb
}

// Offset sets the OFFSET clause
func (qb *QueryBuilder) Offset(count int) *QueryBuilder {
	qb.offsetCount = count
	return qb
}

// Union adds a UNION clause
func (qb *QueryBuilder) Union(query *QueryBuilder) *QueryBuilder {
	qb.unionQuery = query
	qb.unionAll = false
	return qb
}

// UnionAll adds a UNION ALL clause
func (qb *QueryBuilder) UnionAll(query *QueryBuilder) *QueryBuilder {
	qb.unionQuery = query
	qb.unionAll = true
	return qb
}

// ToSQL builds the SQL query string and returns it with parameters
//
// On a tenant-owned table it has no context to find the tenant in, so it is
// ErrNoTenant unless the statement says ForTenant or AllTenants: use
// ToSQLContext for what a statement would run.
func (qb *QueryBuilder) ToSQL() (string, []interface{}, error) {
	return qb.ToSQLContext(context.Background())
}

// ToSQLContext is the SELECT the builder runs for ctx: scoped to ctx's
// tenant when it reaches a tenant-owned table (#171).
func (qb *QueryBuilder) ToSQLContext(ctx context.Context) (string, []interface{}, error) {
	s, _, err := qb.scoped(ctx)
	if err != nil {
		return "", nil, err
	}
	query, params, err := s.selectSQL()
	if err != nil {
		return "", nil, err
	}
	// Rebound once, here: a UNION side's placeholders are numbered on from
	// this side's, not from $1 again.
	return qb.dialect.rebind(query), params, nil
}

// selectSQL is the SELECT with ? placeholders.
func (qb *QueryBuilder) selectSQL() (string, []interface{}, error) {
	if qb.err != nil {
		return "", nil, qb.err
	}
	if qb.table == "" {
		return "", nil, fmt.Errorf("table name is required")
	}

	var query strings.Builder
	var params []interface{}

	// SELECT clause
	query.WriteString("SELECT ")
	if len(qb.selectCols) == 0 {
		query.WriteString("*")
	} else {
		query.WriteString(strings.Join(qb.selectCols, ", "))
	}

	// FROM clause
	query.WriteString(fmt.Sprintf(" FROM %s", qb.table))

	// JOIN clauses
	for _, join := range qb.joins {
		query.WriteString(fmt.Sprintf(" %s JOIN %s ON %s", join.joinType, join.table, join.on))
		params = append(params, join.params...)
	}

	// WHERE clauses
	where, whereParams := qb.whereSQL()
	query.WriteString(where)
	params = append(params, whereParams...)

	// GROUP BY clause
	if len(qb.groupBy) > 0 {
		query.WriteString(fmt.Sprintf(" GROUP BY %s", strings.Join(qb.groupBy, ", ")))
	}

	// HAVING clause
	if len(qb.having) > 0 {
		query.WriteString(" HAVING ")
		for i, cond := range qb.having {
			if i > 0 {
				query.WriteString(fmt.Sprintf(" %s ", cond.logic))
			}
			query.WriteString(fmt.Sprintf("%s %s %s", cond.column, cond.operator, placeholderOf(cond.value, qb.dialect)))
			params = append(params, argOf(cond.value))
		}
	}

	// ORDER BY clause
	//
	// Its parameters go on after WHERE's and HAVING's, matching the order the
	// placeholders appear in the text -- which is what the dialect's rebind
	// numbers them by.
	if len(qb.orderBy) > 0 {
		query.WriteString(fmt.Sprintf(" ORDER BY %s", strings.Join(qb.orderBy, ", ")))
		params = append(params, qb.orderByParams...)
	}

	// LIMIT clause
	if qb.limitCount > 0 {
		query.WriteString(fmt.Sprintf(" LIMIT %d", qb.limitCount))
	}

	// OFFSET clause
	if qb.offsetCount > 0 {
		query.WriteString(fmt.Sprintf(" OFFSET %d", qb.offsetCount))
	}

	// UNION clause
	if qb.unionQuery != nil {
		unionSQL, unionParams, err := qb.unionQuery.selectSQL()
		if err != nil {
			return "", nil, err
		}

		unionType := "UNION"
		if qb.unionAll {
			unionType = "UNION ALL"
		}

		query.WriteString(fmt.Sprintf(" %s %s", unionType, unionSQL))
		params = append(params, unionParams...)
	}

	return query.String(), params, nil
}

// whereSQL renders the WHERE clause, with its leading space, and its
// parameters in the order of their placeholders. It is the one place a
// statement's conditions become SQL: the select of ToSQL, Update and Delete
// all use it, so none of them can render Require differently.
//
// Without a required condition it is the flat chain the builder has always
// written. With one, it is "r1 AND r2 AND (chain)": the chain's own AND and
// OR stay inside the parentheses and cannot widen the required ones.
func (qb *QueryBuilder) whereSQL() (string, []interface{}) {
	if len(qb.whereConds) == 0 && len(qb.requiredConds) == 0 {
		return "", nil
	}

	var b strings.Builder
	var params []interface{}
	b.WriteString(" WHERE ")
	for i, cond := range qb.requiredConds {
		if i > 0 {
			b.WriteString(" AND ")
		}
		params = writeCondition(&b, cond, params, qb.dialect)
	}
	if len(qb.whereConds) > 0 {
		grouped := len(qb.requiredConds) > 0
		if grouped {
			b.WriteString(" AND (")
		}
		for i, cond := range qb.whereConds {
			if i > 0 {
				b.WriteString(" " + cond.logic + " ")
			}
			params = writeCondition(&b, cond, params, qb.dialect)
		}
		if grouped {
			b.WriteString(")")
		}
	}
	return b.String(), params
}

// writeCondition writes one condition and appends its parameters.
func writeCondition(b *strings.Builder, cond whereCondition, params []interface{}, d Dialect) []interface{} {
	if cond.raw != "" {
		b.WriteString(cond.raw)
		return append(params, cond.params...)
	}

	switch cond.operator {
	case "IS NULL", "IS NOT NULL":
		fmt.Fprintf(b, "%s %s", cond.column, cond.operator)
	case "IN", "NOT IN", "BETWEEN":
		fmt.Fprintf(b, "%s %s %s", cond.column, cond.operator, castPlaceholders(cond.placeholders, cond.params, d))
		for _, p := range cond.params {
			params = append(params, argOf(p))
		}
	default:
		fmt.Fprintf(b, "%s %s %s", cond.column, cond.operator, placeholderOf(cond.value, d))
		params = append(params, argOf(cond.value))
	}
	return params
}

// placeholderOf is the placeholder v is bound with: ?::bigint for a
// sqlarg.BigInt on PostgreSQL, ? otherwise.
func placeholderOf(v interface{}, d Dialect) string {
	if _, ok := v.(sqlarg.BigInt); ok && d == DialectDollar {
		return "?::bigint"
	}
	return "?"
}

// argOf is v as the driver binds it.
func argOf(v interface{}) interface{} {
	if n, ok := v.(sqlarg.BigInt); ok {
		return int64(n)
	}
	return v
}

// castPlaceholders gives each ? of an IN list or a BETWEEN the placeholder
// of the parameter it binds. Without a sqlarg.BigInt on PostgreSQL it is
// sql unchanged.
func castPlaceholders(sql string, params []interface{}, d Dialect) string {
	if d != DialectDollar || !slices.ContainsFunc(params, func(p interface{}) bool { _, ok := p.(sqlarg.BigInt); return ok }) {
		return sql
	}
	var b strings.Builder
	i := 0
	for _, c := range sql {
		if c == '?' && i < len(params) {
			b.WriteString(placeholderOf(params[i], d))
			i++
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Get executes the query and returns the rows unscanned. Most callers want
// All or One, which scan into a struct; Get is for the ones that do not know
// the columns ahead of time.
func (qb *QueryBuilder) Get(ctx context.Context) (*sql.Rows, error) {
	query, params, err := qb.ToSQLContext(ctx)
	if err != nil {
		return nil, err
	}

	return qb.query(ctx, query, params...)
}

// Count returns the count of rows matching the query, ignoring ORDER BY,
// LIMIT and OFFSET so callers can count a paginated or ordered builder
// without mutating it.
func (qb *QueryBuilder) Count(ctx context.Context) (int64, error) {
	// On a copy, so the builder's own clauses are never changed, even when
	// building fails (#374).
	c := qb.clone()
	c.orderBy = nil
	c.orderByParams = nil
	c.limitCount = 0
	c.offsetCount = 0

	var (
		query  string
		params []interface{}
		err    error
	)
	if len(c.groupBy) > 0 || len(c.having) > 0 || c.unionQuery != nil {
		if len(c.selectCols) == 0 && c.unionQuery == nil {
			c.selectCols = []string{"1"}
		}
		query, params, err = c.ToSQLContext(ctx)
		if err != nil {
			return 0, err
		}
		query = "SELECT COUNT(*) FROM (" + query + ") AS t"
	} else {
		c.selectCols = []string{"COUNT(*)"}
		query, params, err = c.ToSQLContext(ctx)
		if err != nil {
			return 0, err
		}
	}

	var count int64
	err = qb.scanRow(ctx, &count, query, params...)
	return count, err
}

// Exists checks if any rows exist
func (qb *QueryBuilder) Exists(ctx context.Context) (bool, error) {
	count, err := qb.Count(ctx)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// Paginate adds pagination to the query
func (qb *QueryBuilder) Paginate(page, perPage int) *QueryBuilder {
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 15
	}

	offset := (page - 1) * perPage
	return qb.Limit(perPage).Offset(offset)
}

// Insert builds and executes an INSERT query
func (qb *QueryBuilder) Insert(ctx context.Context, data map[string]interface{}) (sql.Result, error) {
	query, values, err := qb.insertSQL(ctx, data)
	if err != nil {
		return nil, err
	}
	return qb.exec(ctx, query, values...)
}

// InsertGetID inserts a row and returns the value of its id column.
//
// sql.Result.LastInsertId is not implemented by the PostgreSQL drivers, so on
// that dialect the id comes back from the INSERT itself with RETURNING. For a
// table keyed on another integer column, use InsertGetKey.
func (qb *QueryBuilder) InsertGetID(ctx context.Context, data map[string]interface{}) (int64, error) {
	return qb.InsertGetKey(ctx, "id", data)
}

// InsertGetKey inserts a row and returns the value of its integer key
// column: RETURNING key on PostgreSQL, LastInsertId elsewhere (where the
// driver returns the auto-increment value whatever the column is named).
// LastInsertId is the generated value only: on SQLite it is the rowid,
// which is the key for an INTEGER PRIMARY KEY only, and on MySQL it is 0
// for a table without AUTO_INCREMENT. InsertReturning reads the key as
// written where the database has RETURNING.
func (qb *QueryBuilder) InsertGetKey(ctx context.Context, key string, data map[string]interface{}) (int64, error) {
	if !qb.validIdent(key) {
		return 0, fmt.Errorf("invalid key column in InsertGetKey: %q", key)
	}
	query, values, err := qb.insertSQL(ctx, data)
	if err != nil {
		return 0, err
	}

	if qb.dialect == DialectDollar {
		var id int64
		err := qb.scanRow(ctx, &id, query+" RETURNING "+key, values...)
		return id, err
	}

	res, err := qb.exec(ctx, query, values...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// InsertReturning inserts a row and scans one column of the row as written
// into dest, with INSERT ... RETURNING: the key a default or a trigger
// gave it, which LastInsertId does not report (on SQLite it is the rowid,
// on MySQL 0, for a key that is not an auto-increment). PostgreSQL, SQLite
// 3.35 and later and MariaDB 10.5 and later have RETURNING; MySQL does not,
// and the statement is an error there, with nothing written.
func (qb *QueryBuilder) InsertReturning(ctx context.Context, column string, dest any, data map[string]interface{}) error {
	if !qb.validIdent(column) {
		return fmt.Errorf("invalid column in InsertReturning: %q", column)
	}
	query, values, err := qb.insertSQL(ctx, data)
	if err != nil {
		return err
	}
	return qb.scanRow(ctx, dest, query+" RETURNING "+column, values...)
}

func (qb *QueryBuilder) insertSQL(ctx context.Context, data map[string]interface{}) (string, []interface{}, error) {
	if qb.err != nil {
		return "", nil, qb.err
	}
	m, err := qb.mode(ctx)
	if err != nil {
		return "", nil, err
	}
	if data, err = qb.tenantData(m, data); err != nil {
		return "", nil, err
	}
	if qb.table == "" {
		return "", nil, fmt.Errorf("table name is required")
	}

	// MySQL accepts INSERT INTO t () VALUES () and writes a row of defaults,
	// so an empty map from a nil model must stop here and not there.
	if len(data) == 0 {
		return "", nil, fmt.Errorf("Insert needs at least one column")
	}

	var columns []string
	var placeholders []string
	var values []interface{}

	for col, val := range data {
		if !qb.validIdent(col) {
			return "", nil, fmt.Errorf("invalid column name in Insert: %q", col)
		}
		columns = append(columns, col)
		placeholders = append(placeholders, "?")
		values = append(values, val)
	}

	query := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
		qb.table,
		strings.Join(columns, ", "),
		strings.Join(placeholders, ", "))

	// Insert, Update and Delete build their SQL directly rather than going
	// through ToSQL, so each needs its own rebind.
	return qb.dialect.rebind(query), values, nil
}

// Update builds and executes an UPDATE query
func (qb *QueryBuilder) Update(ctx context.Context, data map[string]interface{}) (sql.Result, error) {
	if qb.err != nil {
		return nil, qb.err
	}
	if qb.table == "" {
		return nil, fmt.Errorf("table name is required")
	}

	if len(data) == 0 {
		return nil, fmt.Errorf("Update needs at least one column")
	}
	s, m, err := qb.scoped(ctx)
	if err != nil {
		return nil, err
	}
	if err := qb.checkTenantUpdate(m, data); err != nil {
		return nil, err
	}

	var setParts []string
	var params []interface{}

	for col, val := range data {
		if !qb.validIdent(col) {
			return nil, fmt.Errorf("invalid column name in Update: %q", col)
		}
		setParts = append(setParts, fmt.Sprintf("%s = ?", col))
		params = append(params, val)
	}

	query := fmt.Sprintf("UPDATE %s SET %s", qb.table, strings.Join(setParts, ", "))

	where, whereParams := s.whereSQL()
	query += where
	params = append(params, whereParams...)

	return qb.exec(ctx, qb.dialect.rebind(query), params...)
}

// Delete builds and executes a DELETE query
func (qb *QueryBuilder) Delete(ctx context.Context) (sql.Result, error) {
	if qb.err != nil {
		return nil, qb.err
	}
	if qb.table == "" {
		return nil, fmt.Errorf("table name is required")
	}

	s, _, err := qb.scoped(ctx)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf("DELETE FROM %s", qb.table)
	var params []interface{}

	where, whereParams := s.whereSQL()
	query += where
	params = append(params, whereParams...)

	return qb.exec(ctx, qb.dialect.rebind(query), params...)
}

// Raw executes a raw SQL query. It is not scoped to a tenant (#171): SQL it
// runs on a tenant-owned table names the tenant itself.
func (qb *QueryBuilder) Raw(ctx context.Context, query string, params ...interface{}) (*sql.Rows, error) {
	return qb.query(ctx, query, params...)
}

// RawExec executes a raw SQL statement, not scoped to a tenant, as Raw.
func (qb *QueryBuilder) RawExec(ctx context.Context, query string, params ...interface{}) (sql.Result, error) {
	return qb.exec(ctx, query, params...)
}

// ============================================================================
// SOFT DELETE METHODS
// ============================================================================

// SoftDelete sets deleted_at to the current UTC timestamp instead of deleting
// the row. This is useful for preserving data while marking it as deleted.
func (qb *QueryBuilder) SoftDelete(ctx context.Context) (sql.Result, error) {
	return qb.Update(ctx, map[string]interface{}{
		"deleted_at": time.Now().UTC(),
	})
}

// Restore clears the deleted_at timestamp, effectively "undeleting" the row.
func (qb *QueryBuilder) Restore(ctx context.Context) (sql.Result, error) {
	return qb.Update(ctx, map[string]interface{}{
		"deleted_at": nil,
	})
}

// ForceDelete permanently deletes rows, ignoring soft delete.
// This is an alias for Delete() but makes the intent explicit.
func (qb *QueryBuilder) ForceDelete(ctx context.Context) (sql.Result, error) {
	return qb.Delete(ctx)
}

// WithTrashed includes soft-deleted records in the query results.
// Use this when you need to access deleted records.
func (qb *QueryBuilder) WithTrashed() *QueryBuilder {
	qb.includeTrashed = true
	return qb
}

// OnlyTrashed returns only soft-deleted records.
func (qb *QueryBuilder) OnlyTrashed() *QueryBuilder {
	return qb.WhereNotNull("deleted_at")
}

// ============================================================================
// RELATION HELPERS
// ============================================================================

// HasMany returns a query builder for a one-to-many relationship.
// Example: user.HasMany("posts", "user_id", userID) returns all posts for a user.
func (qb *QueryBuilder) HasMany(relatedTable, foreignKey string, id interface{}) *QueryBuilder {
	related := newQueryBuilderWithDB(qb.db, qb.rawDB).WithDialect(qb.dialect)
	related.tenancy = qb.tenancy
	return related.Table(relatedTable).Where(foreignKey, "=", id)
}

// BelongsTo returns a query builder for the parent in a one-to-many relationship.
// Example: post.BelongsTo("users", "user_id", post.UserID) returns the user for a post.
func (qb *QueryBuilder) BelongsTo(relatedTable, foreignKey string, fkValue interface{}) *QueryBuilder {
	related := newQueryBuilderWithDB(qb.db, qb.rawDB).WithDialect(qb.dialect)
	related.tenancy = qb.tenancy
	return related.Table(relatedTable).Where("id", "=", fkValue)
}

// ============================================================================
// UTILITY METHODS
// ============================================================================

// Scope is a function that modifies a QueryBuilder.
// Use scopes to create reusable query constraints.
type Scope func(*QueryBuilder) *QueryBuilder

// Scope applies one or more scopes to the query builder.
// Scopes are reusable query modifications.
//
// Example:
//
//	Active := func(qb *QueryBuilder) *QueryBuilder {
//	    return qb.Where("active", "=", true)
//	}
//	users, _ := database.All[User](ctx, qb.Table("users").Scope(Active))
func (qb *QueryBuilder) Scope(scopes ...Scope) *QueryBuilder {
	for _, scope := range scopes {
		qb = scope(qb)
	}
	return qb
}

// Chunk processes query results in chunks of the specified size.
// The callback function receives each chunk of rows.
// Return false from the callback to stop processing.
//
// Example:
//
//	qb.Table("users").Chunk(ctx, 100, func(rows *sql.Rows) bool {
//	    for rows.Next() {
//	        // process row
//	    }
//	    return true // continue processing
//	})
func (qb *QueryBuilder) Chunk(ctx context.Context, size int, fn func(rows *sql.Rows) bool) error {
	if size <= 0 {
		return fmt.Errorf("chunk size must be positive")
	}

	offset := 0
	for {
		// A copy of the whole builder for this chunk, so nothing it was
		// given is dropped: a field-by-field copy here used to lose the
		// dialect, and would have lost Require.
		chunkQB := qb.clone()
		chunkQB.limitCount = size
		chunkQB.offsetCount = offset

		rows, err := chunkQB.Get(ctx)
		if err != nil {
			return err
		}

		// Check if we got any rows. Next is also false for rows that ended
		// on an error, which is not the end of the table.
		hasRows := rows.Next()
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if !hasRows {
			break
		}

		// Re-execute the query so the callback iterates from the start
		rows, err = chunkQB.Get(ctx)
		if err != nil {
			return err
		}
		shouldContinue := fn(rows)
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}

		if !shouldContinue {
			break
		}

		offset += size
	}

	return nil
}

// ChunkByID processes query results by ID in batches.
// This is more efficient for large tables as it uses indexed ID lookups.
func (qb *QueryBuilder) ChunkByID(ctx context.Context, size int, column string, fn func(rows *sql.Rows) bool) error {
	if size <= 0 {
		return fmt.Errorf("chunk size must be positive")
	}
	if !qb.validIdent(column) {
		return fmt.Errorf("invalid column name: %q", column)
	}

	var (
		lastID    any
		hasLastID bool
	)

	for {
		// A query for this chunk. On the first chunk there is no lower bound so
		// non-positive integer keys and string/UUID keys are not skipped or
		// compared against 0 (#373). From the second chunk onward, the id bound
		// is required rather than one more Where, so an OrWhere in qb cannot
		// step around it.
		chunkQB := qb.clone()
		if hasLastID {
			chunkQB.requiredConds = append(chunkQB.requiredConds, whereCondition{column: column, operator: ">", value: lastID, logic: "AND"})
		}
		chunkQB.orderBy = []string{column + " ASC"}
		chunkQB.orderByParams = nil
		chunkQB.limitCount = size
		chunkQB.offsetCount = 0

		rows, err := chunkQB.Get(ctx)
		if err != nil {
			return err
		}

		// The chunk's last id is where the next one starts. Without it
		// every chunk was the first (#333, #373).
		last, count, err := lastValue(rows, column)
		if err != nil {
			return err
		}
		if count == 0 {
			break
		}

		// Re-execute for callback, bounded to the key range the probe saw
		// (lastID, last] with no LIMIT so concurrent inserts below last cannot
		// push a row past the page boundary and concurrent deletes cannot pull
		// the next chunk's rows into this page (#373).
		cbQB := chunkQB.clone()
		cbQB.requiredConds = append(cbQB.requiredConds, whereCondition{column: column, operator: "<=", value: last, logic: "AND"})
		cbQB.limitCount = 0
		rows, err = cbQB.Get(ctx)
		if err != nil {
			return err
		}

		shouldContinue := fn(rows)
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}

		if !shouldContinue || count < size {
			break
		}
		lastID, hasLastID = last, true
	}

	return nil
}

// lastValue reads rows to the end and returns column's value in the last
// row, how many rows were read, and the error that ended the rows if any. It
// closes rows.
func lastValue(rows *sql.Rows, column string) (any, int, error) {
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, 0, err
	}
	// rows.Columns gives the bare name: "id" for users.id, "id", `id`.
	bare := column
	if i := strings.LastIndexByte(bare, '.'); i >= 0 && !isQuoted(bare) {
		bare = bare[i+1:]
	}
	if isQuoted(bare) {
		bare = bare[1 : len(bare)-1]
	}
	at := -1
	for i, name := range names {
		if strings.EqualFold(name, bare) {
			at = i
			break
		}
	}
	if at < 0 {
		return nil, 0, fmt.Errorf("ChunkByID: column %q is not selected", column)
	}
	vals := make([]any, len(names))
	dest := make([]any, len(names))
	for i := range vals {
		dest[i] = &vals[i]
	}
	var last any
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, 0, err
		}
		last = vals[at]
		count++
		if b, ok := last.([]byte); ok {
			last = string(b) // MySQL's text protocol; a copy, as Scan's bytes are reused
		}
	}
	return last, count, rows.Err()
}

// ============================================================================
// COMMON SCOPES
// ============================================================================

// Active is a predefined scope that filters for active records.
func Active(qb *QueryBuilder) *QueryBuilder {
	return qb.Where("active", "=", true)
}

// Recent is a predefined scope that orders by created_at DESC.
func Recent(qb *QueryBuilder) *QueryBuilder {
	return qb.OrderBy("created_at", "DESC")
}

// Oldest is a predefined scope that orders by created_at ASC.
func Oldest(qb *QueryBuilder) *QueryBuilder {
	return qb.OrderBy("created_at", "ASC")
}

// Published is a predefined scope for published content.
func Published(qb *QueryBuilder) *QueryBuilder {
	return qb.Where("published", "=", true).WhereNotNull("published_at")
}

// Draft is a predefined scope for draft/unpublished content.
func Draft(qb *QueryBuilder) *QueryBuilder {
	return qb.Where("published", "=", false)
}

// isQuoted reports whether s is one identifier in double quotes or backticks.
func isQuoted(s string) bool {
	return len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '`' && s[len(s)-1] == '`')
}

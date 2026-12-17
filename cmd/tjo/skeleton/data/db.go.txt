package data

import (
	"database/sql"

	"github.com/jimmitjoo/tjo/database"
)

// DB is the connection every model queries through.
//
// New hands it to each model rather than keeping it in a package variable.
// The upper/db session this replaces was a global that every generated model
// dereferenced, so a failed setup became a nil-pointer panic on the first
// query, and bootstrap had to treat it as fatal.
type DB struct {
	pool    *sql.DB
	dialect database.Dialect
}

// NewDB wraps a connection pool. databaseType is the framework's resolved
// DATABASE_TYPE rather than a second reading of the environment: two readings
// is how a driver alias added upstream silently stops working here. It picks
// the placeholder syntax, since PostgreSQL rejects ?.
func NewDB(pool *sql.DB, databaseType string) DB {
	return DB{pool: pool, dialect: database.DialectFor(databaseType)}
}

// Table starts a query on one table. A builder collects one query and is then
// spent, so every query starts here.
func (db DB) Table(name string) *database.QueryBuilder {
	return database.NewQueryBuilder(db.pool).WithDialect(db.dialect).Table(name)
}

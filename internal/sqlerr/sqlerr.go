// Package sqlerr classifies database errors once, for every package that
// retries them, so that a code added for one driver is not missing from
// another package's copy of the list.
package sqlerr

import (
	"database/sql/driver"
	"errors"
	"strings"
)

// Transient reports an error a database raises to break a conflict with
// another session, or a connection that was bad before the statement was
// sent: the statement did not apply, and trying it again may succeed.
//
//   - MySQL and MariaDB 1213 (deadlock), 1205 (lock wait timeout) and 1020
//     (record changed since it was read: MariaDB 11 under snapshot isolation,
//     its serialization failure);
//   - PostgreSQL SQLSTATE 40P01 (deadlock) and 40001 (serialization failure);
//   - SQLite busy or locked, past busy_timeout;
//   - driver.ErrBadConn, which a driver may only return when the server
//     cannot have run the statement.
//
// Anything else is not transient: an outage, a missing table, a cancelled
// context, a constraint violation.
func Transient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) {
		return true
	}
	var st interface{ SQLState() string } // pgconn.PgError
	if errors.As(err, &st) {
		code := st.SQLState()
		return code == "40P01" || code == "40001"
	}
	msg := err.Error()
	return mysqlNumber(msg, "1213", "1205", "1020") || sqliteBusy(msg)
}

// UniqueViolation reports an insert or update refused because a row with the
// same key exists: MySQL and MariaDB 1062, PostgreSQL SQLSTATE 23505, and
// SQLite's UNIQUE or PRIMARY KEY constraint. Other constraints (foreign key,
// not null, check) are not one.
//
// A store that deletes a key and then inserts it gets one when a concurrent
// call committed the same key in between, and trying it again then replaces
// that row, as the call would have done had it run alone.
func UniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var st interface{ SQLState() string } // pgconn.PgError
	if errors.As(err, &st) {
		return st.SQLState() == "23505"
	}
	msg := err.Error()
	return mysqlNumber(msg, "1062") ||
		strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "PRIMARY KEY must be unique")
}

// mysqlNumber reports whether msg carries one of the error numbers, as
// go-sql-driver/mysql writes them: "Error 1213 (40001): ..." or, without a
// SQLSTATE, "Error 1213: ...". Matching the text keeps the driver out of
// every binary that imports this package.
func mysqlNumber(msg string, numbers ...string) bool {
	for _, n := range numbers {
		if strings.Contains(msg, "Error "+n+" (") || strings.Contains(msg, "Error "+n+":") {
			return true
		}
	}
	return false
}

// sqliteBusy matches modernc.org/sqlite ("database is locked (5)
// (SQLITE_BUSY)") and mattn/go-sqlite3 ("database is locked").
func sqliteBusy(msg string) bool {
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "SQLITE_LOCKED")
}

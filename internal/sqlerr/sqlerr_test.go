package sqlerr

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

func mysqlErr(number uint16, state string) error {
	e := &mysql.MySQLError{Number: number, Message: "from the server"}
	copy(e.SQLState[:], state)
	return e
}

func TestTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"mysql deadlock", mysqlErr(1213, "40001"), true},
		{"mysql lock wait timeout", mysqlErr(1205, "HY000"), true},
		{"mariadb record changed since read", mysqlErr(1020, "HY000"), true},
		{"mysql deadlock without sqlstate", mysqlErr(1213, ""), true},
		{"mysql deadlock wrapped", fmt.Errorf("inventory: reserve: %w", mysqlErr(1213, "40001")), true},
		{"postgres deadlock", &pgconn.PgError{Code: "40P01"}, true},
		{"postgres serialization failure", &pgconn.PgError{Code: "40001"}, true},
		{"postgres wrapped", fmt.Errorf("cache: %w", &pgconn.PgError{Code: "40P01"}), true},
		{"modernc sqlite busy", errors.New("database is locked (5) (SQLITE_BUSY)"), true},
		{"modernc sqlite locked", errors.New("database table is locked (6) (SQLITE_LOCKED)"), true},
		{"mattn sqlite busy", errors.New("database is locked"), true},
		{"bad conn", driver.ErrBadConn, true},
		{"bad conn wrapped", fmt.Errorf("query: %w", driver.ErrBadConn), true},

		{"nil", nil, false},
		{"plain error", errors.New("boom"), false},
		{"mysql duplicate key", mysqlErr(1062, "23000"), false},
		{"mysql missing table", mysqlErr(1146, "42S02"), false},
		{"mysql number that only starts with 1213", mysqlErr(12130, "HY000"), false},
		{"mysql invalid connection", mysql.ErrInvalidConn, false},
		{"postgres unique violation", &pgconn.PgError{Code: "23505"}, false},
		{"postgres missing table", &pgconn.PgError{Code: "42P01"}, false},
		{"postgres deadlock text without the code", &pgconn.PgError{Code: "XX000", Message: "Error 1213 (40001)"}, false},
		{"sqlite constraint", errors.New("constraint failed: UNIQUE constraint failed (2067)"), false},
		{"conn done", sql.ErrConnDone, false},
		{"tx done", sql.ErrTxDone, false},
		{"no rows", sql.ErrNoRows, false},
		{"cancelled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Transient(tc.err); got != tc.want {
				t.Errorf("Transient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestUniqueViolation(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"mysql duplicate key", mysqlErr(1062, "23000"), true},
		{"mysql duplicate key wrapped", fmt.Errorf("auth: %w", mysqlErr(1062, "23000")), true},
		{"postgres unique violation", &pgconn.PgError{Code: "23505"}, true},
		{"postgres wrapped", fmt.Errorf("auth: %w", &pgconn.PgError{Code: "23505"}), true},
		{"modernc sqlite unique", errors.New("constraint failed: UNIQUE constraint failed: t.a (2067)"), true},
		{"modernc sqlite primary key", errors.New("constraint failed: UNIQUE constraint failed: t.a, t.b (1555)"), true},
		{"old sqlite primary key", errors.New("PRIMARY KEY must be unique"), true},

		{"nil", nil, false},
		{"plain error", errors.New("boom"), false},
		{"mysql deadlock", mysqlErr(1213, "40001"), false},
		{"mysql number that only starts with 1062", mysqlErr(10620, "HY000"), false},
		{"mysql foreign key", mysqlErr(1452, "23000"), false},
		{"postgres foreign key", &pgconn.PgError{Code: "23503"}, false},
		{"postgres not null", &pgconn.PgError{Code: "23502"}, false},
		{"postgres text without the code", &pgconn.PgError{Code: "XX000", Message: "duplicate key value violates unique constraint"}, false},
		{"sqlite not null", errors.New("constraint failed: NOT NULL constraint failed: t.a (1299)"), false},
		{"sqlite foreign key", errors.New("constraint failed: FOREIGN KEY constraint failed (787)"), false},
		{"cancelled", context.Canceled, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := UniqueViolation(tc.err); got != tc.want {
				t.Errorf("UniqueViolation(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

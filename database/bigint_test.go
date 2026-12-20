package database

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlarg"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// A sqlarg.BigInt is bound as ?::bigint on PostgreSQL, in a comparison, an
// IN list, a BETWEEN and a HAVING, and as a plain int64 everywhere, so the
// driver never sees the type (#305).
func TestABigIntIsCastOnPostgreSQLOnly(t *testing.T) {
	build := func(d Dialect) *QueryBuilder {
		return NewQueryBuilder(nil).WithDialect(d).Table("t").
			Where("a", ">=", sqlarg.BigInt(3000000000)).
			Where("b", "=", "text").
			WhereIn("c", []any{sqlarg.BigInt(1), "x", sqlarg.BigInt(2)}).
			WhereBetween("d", sqlarg.BigInt(4), 5).
			GroupBy("a").Having("COUNT(*)", ">", sqlarg.BigInt(6))
	}
	wantArgs := []any{int64(3000000000), "text", int64(1), "x", int64(2), int64(4), 5, int64(6)}

	sql, args, err := build(DialectDollar).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a >= $1::bigint", "b = $2 ", "c IN ($3::bigint, $4, $5::bigint)", "d BETWEEN $6::bigint AND $7", "COUNT(*) > $8::bigint"} {
		if !strings.Contains(sql+" ", want) {
			t.Errorf("PostgreSQL: %q lacks %q", sql, want)
		}
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("PostgreSQL args %#v, want %#v", args, wantArgs)
	}

	sql, args, err = build(DialectQuestion).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql, "::") || !strings.Contains(sql, "c IN (?, ?, ?)") || !strings.Contains(sql, "d BETWEEN ? AND ?") {
		t.Errorf("MySQL and SQLite: %q", sql)
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("MySQL and SQLite args %#v, want %#v", args, wantArgs)
	}
}

// Against an INT column, a sqlarg.BigInt past its range matches no row
// instead of failing on PostgreSQL, and every engine still uses the
// column's index: the parameter is cast, not the column (#305).
func TestABigIntPastAnIntColumnMatchesNoRowAndKeepsTheIndex(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		dialect := DialectQuestion
		if e.Kind == testdb.KindPostgres {
			dialect = DialectDollar
		}
		ctx := context.Background()
		for _, ddl := range []string{
			`CREATE TABLE tjo_qb_bigint (id INT PRIMARY KEY, n INT NOT NULL)`,
			`CREATE INDEX tjo_qb_bigint_n ON tjo_qb_bigint (n)`,
		} {
			if _, err := db.ExecContext(ctx, ddl); err != nil {
				t.Fatal(err)
			}
		}
		for i := 1; i <= 3; i++ {
			if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_bigint").
				Insert(ctx, map[string]any{"id": i, "n": i * 10}); err != nil {
				t.Fatal(err)
			}
		}
		q := func() *QueryBuilder { return NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_bigint") }

		for _, c := range []struct {
			qb   *QueryBuilder
			want int64
		}{
			{q().Where("n", "=", sqlarg.BigInt(3000000000)), 0},
			{q().Where("n", ">=", sqlarg.BigInt(3000000000)), 0},
			{q().Where("n", "<", sqlarg.BigInt(3000000000)), 3},
			{q().Where("n", ">", sqlarg.BigInt(-3000000000)), 3},
			{q().WhereIn("n", []any{sqlarg.BigInt(3000000000), sqlarg.BigInt(20)}), 1},
		} {
			got, err := c.qb.Count(ctx)
			if err != nil || got != c.want {
				sql, _, _ := c.qb.ToSQL()
				t.Errorf("%s: %d rows, %v; want %d", sql, got, err, c.want)
			}
		}

		if e.Kind != testdb.KindPostgres {
			return
		}
		// With sequential scans priced out, a plan that can use the index
		// does; one that cannot is still a Seq Scan.
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `SET enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		sql, args, err := q().Select("id").Where("n", "=", sqlarg.BigInt(3000000000)).ToSQL()
		if err != nil {
			t.Fatal(err)
		}
		rows, err := conn.QueryContext(ctx, "EXPLAIN "+sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan.String(), "tjo_qb_bigint_n") || strings.Contains(plan.String(), "Seq Scan") {
			t.Errorf("%s does not use the index on n:\n%s", sql, plan.String())
		}
	})
}

package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/internal/testdb"
	_ "modernc.org/sqlite"
)

// containsDatabases runs fn on SQLite and, when their DSNs are set, on
// PostgreSQL, MySQL and MariaDB, with a table of four names in it.
func containsDatabases(t *testing.T, fn func(t *testing.T, db *sql.DB, dialect Dialect)) {
	t.Helper()
	cases := []struct{ name, env, driver string }{
		{"sqlite", "", "sqlite"},
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var db *sql.DB
			if c.env == "" {
				var err error
				if db, err = sql.Open(c.driver, filepath.Join(t.TempDir(), "contains.db")); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
			} else {
				dsn := os.Getenv(c.env)
				if dsn == "" {
					t.Skip(c.env + " is not set")
				}
				db = testdb.Open(t, c.driver, dsn)
			}
			if _, err := db.Exec(`CREATE TABLE tjo_qb_contains (id INT PRIMARY KEY, name VARCHAR(100) NOT NULL, note VARCHAR(100) NOT NULL, kept INT NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			dialect := DialectFor(c.name)
			for _, r := range []struct {
				id         int
				name, note string
				kept       int
			}{
				{1, "Ada Lovelace", "first programmer", 1},
				{2, "Grace Hopper", "100% compiler", 1},
				{3, "Alan Turing", "under_score", 0},
				{4, "Edsger Dijkstra", "shortest! path", 1},
			} {
				if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains").Insert(context.Background(),
					map[string]any{"id": r.id, "name": r.name, "note": r.note, "kept": r.kept}); err != nil {
					t.Fatal(err)
				}
			}
			fn(t, db, dialect)
		})
	}
}

func containsIDs(t *testing.T, qb *QueryBuilder) []int {
	t.Helper()
	rows, err := qb.OrderBy("id", "ASC").Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var ids []int
	for rows.Next() {
		cells := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		var id int
		switch v := cells[0].(type) {
		case int64:
			id = int(v)
		case int32:
			id = int(v)
		case []byte:
			for _, b := range v {
				id = id*10 + int(b-'0')
			}
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// WhereContainsAny is a search box: any of the columns contains the needle,
// in any case, on every database, with the needle's % and _ taken as text,
// and the whole group ANDed with the rest of the query rather than OR'd
// into it.
func TestWhereContainsAnyOnEveryDatabase(t *testing.T) {
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		table := func() *QueryBuilder { return NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains") }

		for _, c := range []struct {
			needle string
			want   []int
		}{
			{"ada", []int{1}},        // lower case finds "Ada"
			{"HOPPER", []int{2}},     // upper case finds "Hopper"
			{"a", []int{1, 2, 3, 4}}, // in name or note
			{"programmer", []int{1}}, // only in note
			{"%", []int{2}},          // a literal percent
			{"_", []int{3}},          // a literal underscore
			{"!", []int{4}},          // the escape character itself
			{"o_e", nil},             // _ does not match any one character ("ove" in Lovelace)
			{"100%", []int{2}},       // percent at the end
			{"nobody", nil},          // no match
		} {
			got := containsIDs(t, table().WhereContainsAny([]string{"name", "note"}, c.needle))
			if !sameInts(got, c.want) {
				t.Errorf("WhereContainsAny(%q) = %v, want %v", c.needle, got, c.want)
			}
		}

		// ANDed with what came before and after.
		got := containsIDs(t, table().Where("kept", "=", 1).WhereContainsAny([]string{"name", "note"}, "a").Where("id", "<", 4))
		if !sameInts(got, []int{1, 2}) {
			t.Errorf("kept = 1 AND contains a AND id < 4 = %v, want [1 2]", got)
		}
		if n, err := table().Where("kept", "=", 0).WhereContainsAny([]string{"name", "note"}, "a").Count(context.Background()); err != nil || n != 1 {
			t.Errorf("Count with the group = %d, %v; want 1", n, err)
		}

		// No columns match nothing, rather than everything.
		if got := containsIDs(t, table().WhereContainsAny(nil, "a")); len(got) != 0 {
			t.Errorf("no columns = %v, want nothing", got)
		}
	})
}

func TestWhereContainsAnyRefusesAnUnusableColumn(t *testing.T) {
	_, _, err := NewQueryBuilder(nil).Table("t").WhereContainsAny([]string{"name", "x; DROP TABLE t"}, "a").ToSQL()
	if err == nil {
		t.Fatal("an unusable column name was accepted")
	}
}

func TestWhereContainsAnySQL(t *testing.T) {
	query, params, err := NewQueryBuilder(nil).WithDialect(DialectDollar).Table("t").
		Where("a", "=", 1).WhereContainsAny([]string{"b", "c"}, "x%_!y").ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT * FROM t WHERE a = $1 AND (LOWER(b) LIKE LOWER($2) ESCAPE '!' OR LOWER(c) LIKE LOWER($3) ESCAPE '!')"
	if query != want {
		t.Errorf("SQL =\n%s\nwant\n%s", query, want)
	}
	if len(params) != 3 || params[1] != "%x!%!_!!y%" || params[2] != "%x!%!_!!y%" {
		t.Errorf("params = %#v", params)
	}
}

// InsertGetKey returns the generated key on every database, whatever the
// key column is named.
func TestInsertGetKeyOnEveryDatabase(t *testing.T) {
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		ctx := context.Background()
		db.Exec(`DROP TABLE IF EXISTS tjo_qb_tags`)
		create := `CREATE TABLE tjo_qb_tags (tag_id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50))`
		switch dialect {
		case DialectDollar:
			create = `CREATE TABLE tjo_qb_tags (tag_id SERIAL PRIMARY KEY, name TEXT)`
		case DialectQuestion:
			if _, err := db.Exec(`SELECT sqlite_version()`); err == nil {
				create = `CREATE TABLE tjo_qb_tags (tag_id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)`
			}
		}
		if _, err := db.Exec(create); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS tjo_qb_tags`) })

		for want := int64(1); want <= 2; want++ {
			got, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_tags").InsertGetKey(ctx, "tag_id", map[string]any{"name": "x"})
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("InsertGetKey = %d, want %d", got, want)
			}
		}
	})
}

// InsertReturning reads a column of the row just written, which a key the
// database did not generate (a default, no sequence) needs: LastInsertId on
// SQLite is the rowid, and on MySQL 0, for such a key. MySQL has no
// RETURNING and says so.
func TestInsertReturningOnEveryDatabase(t *testing.T) {
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		ctx := context.Background()
		db.Exec(`DROP TABLE IF EXISTS tjo_qb_codes`)
		if _, err := db.Exec(`CREATE TABLE tjo_qb_codes (num INT NOT NULL DEFAULT 7 PRIMARY KEY, name VARCHAR(20))`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS tjo_qb_codes`) })

		var got any
		err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_codes").InsertReturning(ctx, "num", &got, map[string]any{"name": "x"})
		// MySQL, with and without clientFoundRows; MariaDB has RETURNING.
		if strings.Contains(t.Name(), "/mysql") {
			if err == nil {
				t.Fatalf("MySQL has no RETURNING, and InsertReturning gave %v", got)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(got) != "7" {
			t.Errorf("InsertReturning = %v (%T), want 7", got, got)
		}
	})
}

// A column InsertReturning cannot vouch for is refused before anything is
// written, on every database: "id, name" and "*" are SQL RETURNING would
// run, and "id; DROP TABLE" is the reason the check exists.
func TestInsertReturningRefusesAnUnusableColumnOnEveryDatabase(t *testing.T) {
	containsDatabases(t, func(t *testing.T, db *sql.DB, dialect Dialect) {
		ctx := context.Background()
		count := func() (n int) {
			db.QueryRow(`SELECT COUNT(*) FROM tjo_qb_contains`).Scan(&n)
			return n
		}
		before := count()
		for i, column := range []string{"id, name", "*", "(SELECT 1)", "id; DROP TABLE tjo_qb_contains", ""} {
			var got any
			err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_qb_contains").
				InsertReturning(ctx, column, &got, map[string]any{"id": 100 + i, "name": "x", "note": "x", "kept": 1})
			if err == nil {
				t.Errorf("InsertReturning(%q) was accepted: %v", column, got)
			}
		}
		if after := count(); after != before {
			t.Errorf("rows %d -> %d: a refused InsertReturning wrote", before, after)
		}
	})
}

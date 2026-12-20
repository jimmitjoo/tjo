package sqlkeys

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

func TestChoose(t *testing.T) {
	for name, c := range map[string]struct {
		have []string
		want string
		err  error
	}{
		"mysql 8":        {[]string{"utf8mb4_bin", "utf8mb4_0900_bin"}, "utf8mb4_0900_bin", nil},
		"mariadb 11.8":   {[]string{"utf8mb4_nopad_bin", "utf8mb4_0900_bin", "utf8mb4_bin"}, "utf8mb4_0900_bin", nil},
		"mariadb 10.11":  {[]string{"utf8mb4_bin", "utf8mb4_nopad_bin"}, "utf8mb4_nopad_bin", nil},
		"mysql 5.7":      {[]string{"utf8mb4_bin", "utf8mb4_general_ci"}, "", ErrNoExactCollation},
		"nothing listed": {nil, "", ErrNoExactCollation},
	} {
		got, err := choose(c.have)
		if got != c.want || !errors.Is(err, c.err) {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestExact(t *testing.T) {
	for c, want := range map[string]bool{
		"utf8mb4_0900_bin": true, "UTF8MB4_0900_BIN": true, "utf8mb4_nopad_bin": true,
		"utf8mb4_bin": false, "utf8mb4_0900_ai_ci": false, "utf8mb4_uca1400_ai_ci": false, "": false,
	} {
		if Exact(c) != want {
			t.Errorf("Exact(%q) = %v", c, !want)
		}
	}
}

func TestTypeAndModify(t *testing.T) {
	if got := Type("utf8mb4_0900_bin", 191); got != "VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin" {
		t.Error(got)
	}
	got := Modify("t", "utf8mb4_nopad_bin", Column{Name: "b", Size: 64, Default: "''"}, Column{Name: "a", Size: 191, Null: true})
	if got != "ALTER TABLE t MODIFY a VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_nopad_bin NULL, MODIFY b VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_nopad_bin NOT NULL DEFAULT ''" {
		t.Error(got)
	}
}

// On a real server: the collation found keeps two keys that differ in a
// trailing space apart, Inexact finds the columns an older version made, and
// converting them keeps every row, even a MySQL 8 table that holds 'x' and
// 'x ' (#444).
func TestOnTheServer(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindMySQL {
			return
		}
		db := e.Open(t)
		ctx := context.Background()
		c, err := Collation(ctx, db)
		if err != nil || !Exact(c) {
			t.Fatalf("Collation: %q, %v", c, err)
		}

		if _, err := db.Exec(`CREATE TABLE keys444 (k ` + Type(c, 191) + ` NOT NULL PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO keys444 (k) VALUES ('s'), ('s ')`); err != nil {
			t.Fatalf("two keys a trailing space apart: %v", err)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM keys444 WHERE k = 's'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("'s' matches %d rows, %v", n, err)
		}
		if bad, err := Inexact(ctx, db, "keys444", "k"); err != nil || len(bad) != 0 {
			t.Errorf("a new table: %v, %v", bad, err)
		}

		// A table from before: the server's default collation and utf8mb4_bin.
		if _, err := db.Exec(`CREATE TABLE old444 (a VARCHAR(191) NOT NULL PRIMARY KEY, b VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '', n VARCHAR(10) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NULL)`); err != nil {
			t.Fatal(err)
		}
		bad, err := Inexact(ctx, db, "old444", "A", "b")
		if err != nil || strings.Join(bad, ",") != "a,b" {
			t.Fatalf("an old table: %v, %v", bad, err)
		}
		// MySQL 8's default is NO PAD, so it can hold both; MariaDB's is
		// PAD SPACE and cannot.
		rows := []string{"('x', 'p')", "('y', 'q')"}
		if strings.Contains(e.Name, "mysql") {
			rows = append(rows, "('x ', 'r')")
		}
		if _, err := db.Exec(`INSERT INTO old444 (a, b) VALUES ` + strings.Join(rows, ", ")); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(Modify("old444", c, Column{Name: "a", Size: 191}, Column{Name: "b", Size: 64, Default: "''"}, Column{Name: "n", Size: 10, Null: true})); err != nil {
			t.Fatalf("converting: %v", err)
		}
		// The conversion keeps the default and the NULL.
		if _, err := db.Exec(`INSERT INTO old444 (a) VALUES ('z')`); err != nil {
			t.Errorf("the default was lost: %v", err)
		}
		var nullable string
		if err := db.QueryRow(`SELECT is_nullable FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'old444' AND column_name = 'n'`).Scan(&nullable); err != nil || nullable != "YES" {
			t.Errorf("n is_nullable %q, %v", nullable, err)
		}
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM old444`).Scan(&count); err != nil || count != len(rows)+1 {
			t.Errorf("after converting: %d rows of %d, %v", count, len(rows)+1, err)
		}
		if bad, err := Inexact(ctx, db, "old444", "a", "b"); err != nil || len(bad) != 0 {
			t.Errorf("after converting: %v, %v", bad, err)
		}
		// A table that is not there is ErrNoTable, which a store with an
		// optional table can skip; a column that is not there is another error.
		if _, err := Inexact(ctx, db, "missing444", "a"); !errors.Is(err, ErrNoTable) {
			t.Errorf("a table that is not there: %v", err)
		}
		if _, err := Inexact(ctx, db, "old444", "a", "nope"); err == nil || errors.Is(err, ErrNoTable) {
			t.Errorf("a column that is not there: %v", err)
		}
	})
}

// Advise says the ALTER for an old table, says nothing for a converted one or
// one that is not there, and changes nothing itself.
func TestAdvise(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if e.Kind != testdb.KindMySQL {
			return
		}
		db := e.Open(t)
		ctx := context.Background()
		c, err := Collation(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE adv (k VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL PRIMARY KEY, n VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NULL)`); err != nil {
			t.Fatal(err)
		}
		tables := []Table{
			{Name: "adv", Columns: []Column{{Name: "k", Size: 191}, {Name: "n", Size: 64, Null: true}}},
			{Name: "missing_adv", Columns: []Column{{Name: "k", Size: 191}}},
		}
		var said []string
		say := func(table, ddl string) { said = append(said, table+": "+ddl) }
		if err := advise(ctx, db, c, say, tables...); err != nil {
			t.Fatal(err)
		}
		want := "adv: " + Modify("adv", c, Column{Name: "k", Size: 191}, Column{Name: "n", Size: 64, Null: true})
		if len(said) != 1 || said[0] != want {
			t.Fatalf("said %q, want %q", said, want)
		}
		if bad, _ := Inexact(ctx, db, "adv", "k", "n"); len(bad) != 2 {
			t.Errorf("Advise changed the table: %v", bad)
		}
		if _, err := db.Exec(Modify("adv", c, Column{Name: "k", Size: 191}, Column{Name: "n", Size: 64, Null: true})); err != nil {
			t.Fatal(err)
		}
		said = nil
		if err := advise(ctx, db, c, say, tables...); err != nil || len(said) != 0 {
			t.Errorf("a converted table: said %q, %v", said, err)
		}
		// A column that is not there is an error, not silence.
		if err := advise(ctx, db, c, say, Table{Name: "adv", Columns: []Column{{Name: "nope", Size: 1}}}); err == nil {
			t.Error("a column that is not there: no error")
		}
	})
}

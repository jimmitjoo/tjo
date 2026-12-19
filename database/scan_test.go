package database

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

type scanThing struct {
	ID       int64  `db:"id,omitempty"`
	Name     string `db:"name"`
	Note     string `db:"note"`
	Skipped  string `db:"-"`
	Untagged string
	hidden   string `db:"name"`
}

func TestAllScansIntoStructsByTag(t *testing.T) {
	db := openMemory(t)
	ctx := context.Background()
	if _, err := db.Exec(`INSERT INTO things (name, note) VALUES ('b', 'second')`); err != nil {
		t.Fatal(err)
	}

	got, err := All[scanThing](ctx, NewQueryBuilder(db).Table("things").OrderBy("id", "ASC"))
	if err != nil {
		t.Fatal(err)
	}

	// SELECT * returns deleted_at, which scanThing has no field for. It is
	// ignored rather than an error: a column added by a migration must not
	// break the binary that was deployed before it.
	//
	// The first row's note is NULL, and becomes the zero value rather than a
	// scan error; the auth tables have nullable columns the generated models
	// read as plain strings and times.
	want := []scanThing{
		{ID: 1, Name: "a"},
		{ID: 2, Name: "b", Note: "second"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestAllScansIntoPointers(t *testing.T) {
	db := openMemory(t)

	got, err := All[*scanThing](context.Background(), NewQueryBuilder(db).Table("things"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] == nil || got[0].Name != "a" {
		t.Fatalf("got %+v", got)
	}
}

func TestAllScansASingleColumnIntoAScalar(t *testing.T) {
	db := openMemory(t)

	names, err := All[string](context.Background(), NewQueryBuilder(db).Table("things").Select("name"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"a"}) {
		t.Fatalf("got %v", names)
	}

	if _, err := All[string](context.Background(), NewQueryBuilder(db).Table("things")); err == nil {
		t.Fatal("scanning four columns into a string should be an error, not the first column")
	}
}

// An empty result is an empty slice, not nil, so a JSON response says [] and
// not null.
func TestAllReturnsAnEmptySlice(t *testing.T) {
	db := openMemory(t)

	got, err := All[scanThing](context.Background(), NewQueryBuilder(db).Table("things").Where("id", "=", 99))
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("got %#v, want an empty non-nil slice", got)
	}
}

func TestOne(t *testing.T) {
	db := openMemory(t)
	ctx := context.Background()

	got, err := One[scanThing](ctx, NewQueryBuilder(db).Table("things").Where("id", "=", 1))
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "a" {
		t.Fatalf("got %+v", got)
	}

	_, err = One[scanThing](ctx, NewQueryBuilder(db).Table("things").Where("id", "=", 99))
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("no row: got %v, want sql.ErrNoRows", err)
	}
}

// First used to discard the builder's validation error and run whatever SQL
// was left, so a rejected identifier surfaced as a confusing driver error or
// not at all. One reports it.
func TestOneReportsTheBuildersError(t *testing.T) {
	db := openMemory(t)

	_, err := One[scanThing](context.Background(), NewQueryBuilder(db).Table("things").Where("id; DROP TABLE things", "=", 1))
	if err == nil || !strings.Contains(err.Error(), "invalid column name") {
		t.Fatalf("got %v, want the validation error", err)
	}
}

func TestScanSupportsTimesAndBytes(t *testing.T) {
	db := openMemory(t)
	ctx := context.Background()
	if _, err := db.Exec(`CREATE TABLE stamps (id INTEGER PRIMARY KEY, at DATETIME, hash BLOB)`); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := NewQueryBuilder(db).Table("stamps").Insert(ctx, map[string]any{"id": 1, "at": at, "hash": []byte{1, 2}}); err != nil {
		t.Fatal(err)
	}

	type stamp struct {
		ID   int       `db:"id"`
		At   time.Time `db:"at"`
		Hash []byte    `db:"hash"`
	}
	got, err := One[stamp](ctx, NewQueryBuilder(db).Table("stamps"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.At.Equal(at) || !reflect.DeepEqual(got.Hash, []byte{1, 2}) {
		t.Fatalf("got %+v", got)
	}
}

func TestValues(t *testing.T) {
	got := Values(&scanThing{Name: "a", Skipped: "x", Untagged: "y", hidden: "z"})

	// id is omitempty and zero, so an insert leaves it to the database. note
	// has no omitempty and is written as the empty string.
	want := map[string]any{"name": "a", "note": ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	if got := Values(scanThing{ID: 7}); got["id"] != int64(7) {
		t.Fatalf("a set omitempty field is written: got %v", got)
	}
}

func TestInsertGetID(t *testing.T) {
	db := openMemory(t)

	id, err := NewQueryBuilder(db).Table("things").InsertGetID(context.Background(), map[string]any{"name": "b"})
	if err != nil {
		t.Fatal(err)
	}
	if id != 2 {
		t.Fatalf("got id %d, want 2", id)
	}
}

// PostgreSQL drivers do not implement LastInsertId, so on that dialect the id
// has to come back from the INSERT itself. upper/db did this for generated
// models; without it, registering a user on PostgreSQL fails after the row is
// written.
func TestInsertGetIDUsesReturningOnPostgres(t *testing.T) {
	rec := &recordingDB{db: openMemory(t)}
	qb := newQueryBuilderWithDB(rec, nil).WithDialect(DialectDollar).Table("things")

	_, _ = qb.InsertGetID(context.Background(), map[string]any{"name": "b"})

	if rec.queryRow != "INSERT INTO things (name) VALUES ($1) RETURNING id" {
		t.Fatalf("got %q", rec.queryRow)
	}
}

// A table keyed on another integer column asks for that column back:
// RETURNING id on a table without one is an error, and an empty key in the
// admin audit trail.
func TestInsertGetKeyReturnsTheNamedColumnOnPostgres(t *testing.T) {
	rec := &recordingDB{db: openMemory(t)}
	qb := newQueryBuilderWithDB(rec, nil).WithDialect(DialectDollar).Table("tags")

	_, _ = qb.InsertGetKey(context.Background(), "tag_id", map[string]any{"name": "b"})

	if rec.queryRow != "INSERT INTO tags (name) VALUES ($1) RETURNING tag_id" {
		t.Fatalf("got %q", rec.queryRow)
	}
}

func TestInsertReturningSQL(t *testing.T) {
	rec := &recordingDB{db: openMemory(t)}
	var v any
	_ = newQueryBuilderWithDB(rec, nil).WithDialect(DialectDollar).Table("codes").InsertReturning(context.Background(), "num", &v, map[string]any{"name": "b"})
	if rec.queryRow != "INSERT INTO codes (name) VALUES ($1) RETURNING num" {
		t.Fatalf("got %q", rec.queryRow)
	}
	if err := NewQueryBuilder(openMemory(t)).Table("things").InsertReturning(context.Background(), "id)", &v, map[string]any{"name": "b"}); err == nil {
		t.Error("an unusable column was accepted")
	}
}

func TestInsertGetKeyRefusesAnUnusableColumn(t *testing.T) {
	db := openMemory(t)
	for _, key := range []string{"", "id; DROP TABLE things", "id)"} {
		if _, err := NewQueryBuilder(db).Table("things").InsertGetKey(context.Background(), key, map[string]any{"name": "b"}); err == nil {
			t.Errorf("InsertGetKey(%q) was accepted", key)
		}
	}
}

// A builder with no connection used to panic on its first query, which is
// why the skeleton had to treat a failed database setup as fatal.
func TestNilConnectionIsAnError(t *testing.T) {
	ctx := context.Background()

	if _, err := NewQueryBuilder(nil).Table("things").Count(ctx); err == nil {
		t.Fatal("Count with no connection: want an error")
	}
	if _, err := All[scanThing](ctx, NewQueryBuilder(nil).Table("things")); err == nil {
		t.Fatal("All with no connection: want an error")
	}
	if _, err := NewQueryBuilder(nil).RawExec(ctx, "SELECT 1"); err == nil {
		t.Fatal("RawExec with no connection: want an error")
	}
}

// recordingDB keeps the SQL it was given and runs none of it, answering
// QueryRow with a harmless row from a real connection since a *sql.Row cannot
// be built outside database/sql.
type recordingDB struct {
	db       *sql.DB
	queryRow string
}

func (r *recordingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return nil, errors.New("not implemented")
}

func (r *recordingDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.queryRow = query
	return r.db.QueryRowContext(ctx, "SELECT 0")
}

func (r *recordingDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return nil, errors.New("not implemented")
}

// TestAllRefusesAColumnThatAppearsTwice: a JOIN without aliases returns two
// columns called id. Both were scanned into the same field and the last one
// won, so a post came back carrying its author's id and nothing said so.
func TestAllRefusesAColumnThatAppearsTwice(t *testing.T) {
	db := openMemory(t)
	ctx := context.Background()
	if _, err := db.Exec(`CREATE TABLE owners (id INTEGER PRIMARY KEY, thing_id INTEGER, label TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO owners (id, thing_id, label) VALUES (40, 1, 'x')`); err != nil {
		t.Fatal(err)
	}

	joined := func() *QueryBuilder {
		return NewQueryBuilder(db).Table("things").Join("owners", "owners.thing_id = things.id")
	}

	got, err := All[scanThing](ctx, joined())
	if err == nil {
		t.Fatalf("two id columns were scanned into one field without an error: %+v", got)
	}
	if !strings.Contains(err.Error(), "id") {
		t.Errorf("the error does not name the column: %v", err)
	}

	// Naming the columns is the way out, and a duplicate nothing asks for is
	// not an error: label has no field in scanThing, and neither would a second
	// one.
	got, err = All[scanThing](ctx, joined().Select("things.id", "things.name", "owners.label", "owners.label"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != 1 || got[0].Name != "a" {
		t.Errorf("got %+v, want the thing with its own id", got)
	}
}

type untagged struct {
	ID   int64
	Name string
}

// TestAllRefusesAStructThatCanReceiveNothing: without a single db tag no
// column has anywhere to go. Every row came back as a zero value, with a nil
// error, which reads as "the table is full of empty rows".
func TestAllRefusesAStructThatCanReceiveNothing(t *testing.T) {
	db := openMemory(t)

	got, err := All[untagged](context.Background(), NewQueryBuilder(db).Table("things"))
	if err == nil {
		t.Fatalf("a struct with no db tags was filled with zero values: %+v", got)
	}
	if !strings.Contains(err.Error(), "db tag") {
		t.Errorf("the error does not say what is missing: %v", err)
	}
}

// Base is what a model embeds to share its key.
type Base struct {
	ID int64 `db:"id,omitempty"`
}

type embedsPointer struct {
	*Base
	Name string `db:"name"`
}

type hidden struct {
	ID int64 `db:"id"`
}

type embedsUnexportedPointer struct {
	*hidden
	Name string `db:"name"`
}

// TestAllFillsAnEmbeddedPointer: a model that embeds *Base failed every scan
// with reflect's "indirection through nil pointer to embedded struct", because
// nothing allocated the embedded struct before its field was addressed.
func TestAllFillsAnEmbeddedPointer(t *testing.T) {
	db := openMemory(t)
	ctx := context.Background()

	got, err := All[embedsPointer](ctx, NewQueryBuilder(db).Table("things"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Base == nil || got[0].ID != 1 || got[0].Name != "a" {
		t.Fatalf("got %+v", got)
	}

	// An embedded pointer to an unexported type cannot be allocated from
	// outside its package. That is reported as what it is, not as a panic.
	if _, err := All[embedsUnexportedPointer](ctx, NewQueryBuilder(db).Table("things")); err == nil {
		t.Error("expected an error for an embedded pointer that cannot be set")
	}

	// Values reads the same struct without one: there is nothing to write.
	if got := Values(embedsPointer{Name: "a"}); !reflect.DeepEqual(got, map[string]any{"name": "a"}) {
		t.Errorf("Values with a nil embedded pointer = %v", got)
	}
}

// TestValuesOfNothingIsRefusedByTheStatement: Values(nil) and Values of a nil
// pointer panicked inside reflect. Values has no error to return, so it gives
// an empty map, and the statement that would have been built from it refuses:
// an INSERT with no columns is a row of defaults on MySQL, and an UPDATE with
// none is not SQL.
func TestValuesOfNothingIsRefusedByTheStatement(t *testing.T) {
	db := openMemory(t)
	ctx := context.Background()

	for name, v := range map[string]any{"nil": nil, "nil pointer": (*scanThing)(nil), "not a struct": 42} {
		t.Run(name, func(t *testing.T) {
			got := Values(v)
			if len(got) != 0 {
				t.Fatalf("Values = %v, want nothing", got)
			}
			if _, err := NewQueryBuilder(db).Table("things").Insert(ctx, got); err == nil {
				t.Error("Insert accepted a row with no columns")
			}
			if _, err := NewQueryBuilder(db).Table("things").InsertGetID(ctx, got); err == nil {
				t.Error("InsertGetID accepted a row with no columns")
			}
			if _, err := NewQueryBuilder(db).Table("things").Where("id", "=", 1).Update(ctx, got); err == nil {
				t.Error("Update accepted a change with no columns")
			}
		})
	}
}

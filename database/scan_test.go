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

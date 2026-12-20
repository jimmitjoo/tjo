package migratectx_test

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jimmitjoo/tjo/internal/migratectx"
	_ "modernc.org/sqlite"
)

func threeMigrations() fstest.MapFS {
	fsys := fstest.MapFS{}
	for _, name := range []string{"1_a", "2_b", "3_c"} {
		table := strings.SplitN(name, "_", 2)[1]
		fsys[name+".up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE " + table + " (id INTEGER);")}
		fsys[name+".down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE " + table + ";")}
	}
	return fsys
}

// hookFS calls onOpen before it opens a migration file.
type hookFS struct {
	fstest.MapFS
	onOpen func(name string)
}

func (h hookFS) Open(name string) (fs.File, error) {
	h.onOpen(name)
	return h.MapFS.Open(name)
}

func newMigrate(t *testing.T, fsys fs.FS) (*migrate.Migrate, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.db")
	source, err := iofs.New(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", source, "sqlite://"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m, path
}

func version(t *testing.T, m *migrate.Migrate) uint {
	t.Helper()
	v, _, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A context that is done before the call runs nothing, and says so.
func TestACancelledContextRunsNothing(t *testing.T) {
	m, path := newMigrate(t, threeMigrations())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := migratectx.Up(ctx, m); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('a', 'b', 'c')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d migration tables (%v): the cancelled call ran migrations", n, err)
	}
	if v := version(t, m); v != 0 {
		t.Errorf("version %d after a cancelled call", v)
	}
}

// A context done while migrations run stops them before the next one, and
// the call returns the context's error: golang-migrate returns nil when it
// is stopped, which reported a partial migration as success.
func TestACancelledContextStopsBetweenMigrations(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fsys := hookFS{MapFS: threeMigrations(), onOpen: func(name string) {
		switch name {
		case "1_a.up.sql":
			cancel()
		}
	}}
	m, _ := newMigrate(t, fsys)

	err := migratectx.Up(ctx, m)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
	if v := version(t, m); v != 1 {
		t.Errorf("version %d, want 1: the migration running when the context was cancelled, and no further", v)
	}
	if !strings.Contains(err.Error(), "stopped") {
		t.Errorf("error %q does not say the migration stopped", err)
	}
}

// A context that is done after the migrations finished, or never, changes
// nothing about the result.
func TestAContextThatIsNotDoneChangesNothing(t *testing.T) {
	m, _ := newMigrate(t, threeMigrations())
	if err := migratectx.Up(context.Background(), m); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v := version(t, m); v != 3 {
		t.Errorf("version %d, want 3", v)
	}
	if err := migratectx.Up(context.Background(), m); !errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("second Run = %v, want migrate.ErrNoChange as golang-migrate returns it", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	err := migratectx.Steps(ctx, m, -1)
	cancel()
	if err != nil || version(t, m) != 2 {
		t.Errorf("Steps(-1) = %v at version %d, want nil at 2", err, version(t, m))
	}
}

// The error a migration returns is the error Run returns.
func TestRunReturnsTheMigrationsError(t *testing.T) {
	fsys := threeMigrations()
	fsys["2_b.up.sql"] = &fstest.MapFile{Data: []byte("NOT SQL;")}
	m, _ := newMigrate(t, fsys)
	err := migratectx.Up(context.Background(), m)
	if err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want the migration's error", err)
	}
}

// Down and Steps keep m.Down's and m.Steps's results.
func TestDownAndStepsKeepGolangMigratesResults(t *testing.T) {
	ctx := context.Background()
	m, _ := newMigrate(t, threeMigrations())
	if err := migratectx.Down(ctx, m); !errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("Down with nothing applied = %v, want ErrNoChange", err)
	}
	if err := migratectx.Steps(ctx, m, 2); err != nil || version(t, m) != 2 {
		t.Errorf("Steps(2) = %v at version %d", err, version(t, m))
	}
	var short migrate.ErrShortLimit
	if err := migratectx.Steps(ctx, m, 3); !errors.As(err, &short) || short.Short != 2 || version(t, m) != 3 {
		t.Errorf("Steps(3) from 2 = %v at version %d, want ErrShortLimit{2} at 3", err, version(t, m))
	}
	if err := migratectx.Steps(ctx, m, 1); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Steps(1) at the end = %v, want os.ErrNotExist as m.Steps gives", err)
	}
	if err := migratectx.Steps(ctx, m, 0); !errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("Steps(0) = %v, want ErrNoChange", err)
	}
	if err := migratectx.Down(ctx, m); err != nil || version(t, m) != 0 {
		t.Errorf("Down = %v at version %d, want nil and no version", err, version(t, m))
	}
}

// A database at a version the source does not have is an error, not "no
// change": the first step's os.ErrNotExist is handed to m.Up.
func TestAVersionMissingFromTheSourceIsStillAnError(t *testing.T) {
	m, path := newMigrate(t, threeMigrations())
	if err := migratectx.Up(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE schema_migrations SET version = 9`); err != nil {
		t.Fatal(err)
	}
	if err := migratectx.Up(context.Background(), m); err == nil || errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("Up at a version the source lacks = %v, want an error", err)
	}
}

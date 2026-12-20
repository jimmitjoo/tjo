package tjo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func threeMigrationsFS() fstest.MapFS {
	fsys := fstest.MapFS{}
	for _, name := range []string{"1_a", "2_b", "3_c"} {
		table := strings.SplitN(name, "_", 2)[1]
		fsys[name+".up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE " + table + " (id INTEGER);")}
		fsys[name+".down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE " + table + ";")}
	}
	return fsys
}

// cancelOnOpen cancels when the named migration is opened.
type cancelOnOpen struct {
	fstest.MapFS
	name   string
	cancel context.CancelFunc
}

func (c cancelOnOpen) Open(name string) (fs.File, error) {
	if name == c.name {
		c.cancel()
	}
	return c.MapFS.Open(name)
}

// readLog records every read of a migrations file system.
type readLog struct {
	fstest.MapFS
	reads *[]string
}

func (r readLog) Open(name string) (fs.File, error) {
	*r.reads = append(*r.reads, "open "+name)
	return r.MapFS.Open(name)
}

func (r readLog) ReadDir(name string) ([]fs.DirEntry, error) {
	*r.reads = append(*r.reads, "readdir "+name)
	return r.MapFS.ReadDir(name)
}

func tableCount(t *testing.T, g *Tjo, names ...string) int {
	t.Helper()
	var n int
	q := `SELECT count(*) FROM sqlite_master WHERE name IN ('` + strings.Join(names, "', '") + `')`
	if err := g.Data.DB.Pool.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Migrate takes a context (#178 C). One that is already done touches
// nothing: no schema_migrations, and no lock file.
func TestMigrateWithACancelledContextTouchesNothing(t *testing.T) {
	g := newWithMigrations(t, threeMigrationsFS())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := g.Migrate(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Migrate = %v, want context.Canceled", err)
	}
	if n := tableCount(t, g, "schema_migrations", "a"); n != 0 {
		t.Errorf("%d tables: the cancelled Migrate touched the database", n)
	}
	if _, err := os.Stat(g.Config.Database.Name + ".migrate.lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("lock file: %v, want none", err)
	}

	// Nor does it read the migrations, which on another database comes
	// before a connection is opened.
	var reads []string
	g.Migrations = readLog{MapFS: threeMigrationsFS(), reads: &reads}
	if err := g.Migrate(ctx); !errors.Is(err, context.Canceled) || len(reads) > 0 {
		t.Errorf("Migrate = %v after reading %v, want context.Canceled and no reads", err, reads)
	}
}

// A cancelled context takes no SQLite migrate lock and creates no lock file.
func TestTheSQLiteLockWithACancelledContextCreatesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lockSQLiteMigrate(ctx, path, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("lockSQLiteMigrate = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(path + ".migrate.lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("lock file: %v, want none", err)
	}
}

// A context cancelled while Migrate runs stops it before the next migration,
// and Migrate says so: it does not report a partial migration as done.
func TestMigrateStopsBetweenMigrationsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newWithMigrations(t, cancelOnOpen{MapFS: threeMigrationsFS(), name: "1_a.up.sql", cancel: cancel})

	err := g.Migrate(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Migrate = %v, want context.Canceled", err)
	}
	if n := tableCount(t, g, "a", "b", "c"); n != 1 {
		t.Errorf("%d of the 3 migrations ran, want 1: the one running when ctx was cancelled", n)
	}
	// The next run, with a live context, finishes the job.
	if err := g.Migrate(context.Background()); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if n := tableCount(t, g, "a", "b", "c"); n != 3 {
		t.Errorf("%d tables after the second run", n)
	}
}

// Waiting for another process's SQLite migrate lock can be cancelled: it
// used to block in flock(2) until the lock was released.
func TestMigrateWaitingForTheSQLiteLockCanBeCancelled(t *testing.T) {
	g := newWithMigrations(t, threeMigrationsFS())
	unlock, err := lockSQLiteMigrate(context.Background(), g.Config.Database.DSN(g.RootPath), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- g.Migrate(ctx) }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Migrate = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Migrate is still waiting for the lock after its context ended")
	}
	if n := tableCount(t, g, "a"); n != 0 {
		t.Error("Migrate ran a migration without the lock")
	}
}

// MigrateUp, MigrateSteps and MigrateDownAll take a context too, and
// MigrateSteps is what Steps was called.
func TestTheMigrateMethodsTakeAContext(t *testing.T) {
	g := newWithMigrations(t, threeMigrationsFS())
	url := "sqlite://" + g.Config.Database.Name
	ctx := context.Background()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for name, call := range map[string]func(context.Context) error{
		"MigrateUp":      func(c context.Context) error { return g.MigrateUp(c, url) },
		"MigrateSteps":   func(c context.Context) error { return g.MigrateSteps(c, 1, url) },
		"MigrateDownAll": func(c context.Context) error { return g.MigrateDownAll(c, url) },
		"MigrateForce":   func(c context.Context) error { return g.MigrateForce(c, url) },
	} {
		if err := call(cancelled); !errors.Is(err, context.Canceled) {
			t.Errorf("%s(cancelled) = %v, want context.Canceled", name, err)
		}
	}

	if err := g.MigrateSteps(ctx, 2, url); err != nil || tableCount(t, g, "a", "b", "c") != 2 {
		t.Fatalf("MigrateSteps(2) = %v", err)
	}
	if err := g.MigrateUp(ctx, url); err != nil || tableCount(t, g, "a", "b", "c") != 3 {
		t.Fatalf("MigrateUp = %v", err)
	}
	if err := g.MigrateSteps(ctx, -1, url); err != nil || tableCount(t, g, "a", "b", "c") != 2 {
		t.Fatalf("MigrateSteps(-1) = %v", err)
	}
	if err := g.MigrateDownAll(ctx, url); err != nil || tableCount(t, g, "a", "b", "c") != 0 {
		t.Fatalf("MigrateDownAll = %v", err)
	}
}

// OpenDB takes a context, and one that is done opens nothing.
func TestOpenDBTakesAContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := filepath.Join(t.TempDir(), "x.db")
	if db, err := (&Tjo{}).OpenDB(ctx, "sqlite", path); !errors.Is(err, context.Canceled) {
		if db != nil {
			db.Close()
		}
		t.Fatalf("OpenDB(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the database file exists (%v): a cancelled OpenDB connected", err)
	}
}

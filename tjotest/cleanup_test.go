package tjotest_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/tjotest"
)

// TestCleanupReturnsToTheGoroutineBaseline covers issue #96's review: every
// application tjotest built left six goroutines behind, five job workers and
// a session sweep, so a test binary with a few hundred tests ran a few
// thousand of them by the end.
func TestCleanupReturnsToTheGoroutineBaseline(t *testing.T) {
	build := func() { t.Run("app", func(t *testing.T) { tjotest.New(t) }) }

	// The first application pays for what the process starts once: the
	// SQLite driver, and the session manager every later one is copied from.
	build()
	baseline := settle()

	const apps = 10
	for i := 0; i < apps; i++ {
		build()
	}

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			pprof.Lookup("goroutine").WriteTo(os.Stderr, 1)
			t.Fatalf("%d goroutines after %d applications were cleaned up, %d before them", runtime.NumGoroutine(), apps, baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// settle waits for the goroutine count to stop falling and returns it.
func settle() int {
	n := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		time.Sleep(10 * time.Millisecond)
		if now := runtime.NumGoroutine(); now < n {
			n, i = now, 0
		}
	}
	return n
}

// recorder stands in for the *testing.T tjotest reports to, so that a test
// can see what New's cleanup would have done to it.
type recorder struct {
	testing.TB
	cleanups []func()
	errors   []string
}

func (r *recorder) Cleanup(f func()) { r.cleanups = append(r.cleanups, f) }

func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recorder) runCleanups() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
}

// failingModule is a subsystem of the application that cannot stop cleanly.
type failingModule struct{}

func (failingModule) Name() string                   { return "failing" }
func (failingModule) Initialize(*tjo.Tjo) error      { return nil }
func (failingModule) Shutdown(context.Context) error { return errors.New("could not flush") }

// TestAFailedShutdownFailsTheTest: the cleanup discarded Shutdown's error. It
// had to, because Shutdown returned "job manager is not running" for every
// application that had not served, which is all of them here. With that fixed
// in the job manager, an error from Shutdown is the application's own.
func TestAFailedShutdownFailsTheTest(t *testing.T) {
	rec := &recorder{TB: t}
	app := tjotest.New(rec)
	if err := app.Modules.Register(failingModule{}); err != nil {
		t.Fatal(err)
	}

	rec.runCleanups()

	if len(rec.errors) != 1 || !strings.Contains(rec.errors[0], "could not flush") {
		t.Errorf("the cleanup reported %q, want the module's error", rec.errors)
	}
}

// TestACleanShutdownReportsNothing is the other half: the error above must
// not be one that every application produces.
func TestACleanShutdownReportsNothing(t *testing.T) {
	rec := &recorder{TB: t}
	tjotest.New(rec)

	rec.runCleanups()

	if len(rec.errors) != 0 {
		t.Errorf("the cleanup of an untouched application reported %q", rec.errors)
	}
}

// TestShuttingDownInTheTestIsNotAnError: a test that stops the application
// itself, to assert on what happens after, must not then fail in cleanup
// because the application was already stopped.
func TestShuttingDownInTheTestIsNotAnError(t *testing.T) {
	rec := &recorder{TB: t}
	app := tjotest.New(rec)

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	rec.runCleanups()

	if len(rec.errors) != 0 {
		t.Errorf("the cleanup after an explicit Shutdown reported %q", rec.errors)
	}
}

package tjo

import (
	"bytes"
	"context"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

// sessionSweeps counts the goroutines that are a session store's sweep. By
// name, and not by runtime.NumGoroutine: other tests in this package leave
// goroutines of their own. It waits first, because a goroutine that has been
// created and not yet scheduled is in the profile without the frame.
func sessionSweeps(t *testing.T) int {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 2); err != nil {
		t.Fatal(err)
	}
	return strings.Count(buf.String(), "session.(*memoryStore).sweep(")
}

// TestShutdownStopsTheSessionStore: the in-memory session store sweeps expired
// sessions from a goroutine of its own, and Shutdown stopped everything but
// that. An application that was shut down was still running (issue #96).
func TestShutdownStopsTheSessionStore(t *testing.T) {
	setEnvOnly(t)
	before := sessionSweeps(t)

	// A module named "email" keeps New from starting the default mail
	// listener, which this test is not about.
	g := &Tjo{}
	if err := g.New(t.TempDir(), &testModule{name: "email"}); err != nil {
		t.Fatal(err)
	}
	if got := sessionSweeps(t); got != before+1 {
		t.Fatalf("%d sweeps after New, want %d: this test no longer measures the store New builds", got, before+1)
	}

	// An application that never served has nothing that should fail to stop.
	if err := g.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
	if got := sessionSweeps(t); got != before {
		t.Errorf("%d sweeps after Shutdown, want %d", got, before)
	}
}

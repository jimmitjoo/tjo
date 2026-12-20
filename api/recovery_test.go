package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jimmitjoo/tjo/logging"
)

// lockedBuffer is a buffer the server's goroutine writes and the test
// reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs sends the default logger to a buffer for the test.
func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	old := logging.GetDefaultLogger()
	logging.SetDefaultLogger(logging.New(logging.Config{Level: logging.InfoLevel, Writer: buf, EnableJSON: true}))
	t.Cleanup(func() { logging.SetDefaultLogger(old) })
	return buf
}

// A panic before the response has begun is the JSON 500, and it is logged
// with its stack, as the framework's own recoverer logs one (#305).
func TestAnAPIPanicBeforeTheResponseIsAJSON500AndLogged(t *testing.T) {
	logs := captureLogs(t)
	a := New(nil)
	a.Router.Get("/boom", func(w http.ResponseWriter, r *http.Request) { panic("boom before") })

	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, httptest.NewRequest("GET", "/boom", nil))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "INTERNAL_ERROR") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "boom before") || !strings.Contains(logs.String(), "stack") {
		t.Errorf("the panic was not logged with its stack: %q", logs.String())
	}
}

// A panic after the response has begun is broken off, not answered with a
// JSON 500 written into a body that has begun: the client would otherwise
// keep a half response that looks whole (#305).
func TestAnAPIPanicAfterTheResponseBeganIsBrokenOff(t *testing.T) {
	logs := captureLogs(t)
	a := New(nil)
	a.Router.Get("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("partial"))
		http.NewResponseController(w).Flush()
		panic("boom midway")
	})
	srv := httptest.NewServer(a.Router)
	defer srv.Close()

	res, err := http.Get(srv.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err == nil {
		t.Errorf("the response ended cleanly (%d, %q); want it broken off", res.StatusCode, body)
	}
	if strings.Contains(string(body), "INTERNAL_ERROR") {
		t.Errorf("a JSON error was written into the started body: %q", body)
	}
	if !strings.Contains(logs.String(), "boom midway") {
		t.Errorf("the panic was not logged: %q", logs.String())
	}
}

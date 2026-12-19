package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A handler that panics with http.ErrAbortHandler asks the server to break
// the connection off: a download it has begun must not end as if complete.
// The middleware lets that panic through, and does not log it as a panic.
func TestRecoveryMiddlewareLetsAnAbortThrough(t *testing.T) {
	var logs bytes.Buffer
	h := RecoveryMiddleware(New(Config{Level: InfoLevel, Writer: &logs, EnableJSON: true}))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		io.WriteString(w, "id\n1\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))

	var got any
	func() {
		defer func() { got = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/export", nil))
	}()
	if got != http.ErrAbortHandler {
		t.Errorf("recovered %v, want http.ErrAbortHandler through", got)
	}
	if strings.Contains(logs.String(), "Panic recovered") {
		t.Errorf("an abort is logged as a panic: %s", logs.String())
	}

	// Through a real server the client's read fails, rather than ending
	// cleanly with "Internal Server Error" after the rows.
	srv := httptest.NewServer(h)
	defer srv.Close()
	body, err := fetch(srv.URL)
	if err == nil {
		t.Errorf("the aborted response ended cleanly: %q", body)
	}
	if strings.Contains(string(body), "Internal Server Error") {
		t.Errorf("the aborted body has a 500 written into it: %q", body)
	}
}

// A panic after the handler has begun its response is logged, and nothing
// more is written into the body: the status is sent, and an error page
// after the first bytes would only make the body look whole. The
// connection is broken off instead, so the client knows.
func TestRecoveryMiddlewareWritesNo500AfterTheResponseBegan(t *testing.T) {
	var logs bytes.Buffer
	h := RecoveryMiddleware(New(Config{Level: InfoLevel, Writer: &logs, EnableJSON: true}))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "half a page")
		panic(errors.New("boom"))
	}))

	srv := httptest.NewServer(h)
	defer srv.Close()
	body, err := fetch(srv.URL)
	if strings.Contains(string(body), "Internal Server Error") {
		t.Errorf("a 500 is written after the body began: %q", body)
	}
	if err == nil {
		t.Errorf("the response the handler panicked in ended cleanly: %q", body)
	}
	srv.Close() // waits for the handler, and its log line
	if !strings.Contains(logs.String(), "Panic recovered") || !strings.Contains(logs.String(), "boom") {
		t.Errorf("the panic is not logged: %s", logs.String())
	}

	// Before anything is written, it is still a 500.
	rec := httptest.NewRecorder()
	RecoveryMiddleware(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("early") })).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("a panic before the response = %d, want 500", rec.Code)
	}
}

// The middleware's writer keeps what the handler's writer could do:
// flushing a stream, and http.ResponseController's deadlines.
func TestRecoveryMiddlewareKeepsTheWritersAbilities(t *testing.T) {
	var flushed, deadline bool
	srv := httptest.NewServer(RecoveryMiddleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, flushed = w.(http.Flusher)
		deadline = http.NewResponseController(w).SetWriteDeadline(timeNowPlusMinute()) == nil
	})))
	defer srv.Close()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if !flushed || !deadline {
		t.Errorf("flusher %v, write deadline %v", flushed, deadline)
	}
}

func timeNowPlusMinute() time.Time { return time.Now().Add(time.Minute) }

// fetch reads a response whole, and says whether it ended cleanly: an error
// is a connection broken off, before the headers or after.
func fetch(url string) ([]byte, error) {
	res, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return io.ReadAll(res.Body)
}

// A stream that flushed before it wrote anything has begun too: its late
// panic breaks the connection off rather than writing a 500 into it. And
// a handler that only flushed, then panicked, has begun as well.
func TestRecoveryMiddlewareCountsAFlushAsBegun(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"flush, write, panic": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			io.WriteString(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			panic("stream bug")
		},
		"flush, panic": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			panic("stream bug")
		},
	} {
		srv := httptest.NewServer(RecoveryMiddleware(New(Config{Writer: io.Discard}))(handler))
		body, err := fetch(srv.URL)
		srv.Close()
		if err == nil || strings.Contains(string(body), "Internal Server Error") {
			t.Errorf("%s: ended cleanly (%v) with %q", name, err, body)
		}
	}
}

// The writer the middleware hands on still does what the server's could:
// hijack, full duplex, read from, and an informational 1xx is not the
// response beginning.
func TestRecoveryMiddlewareWriterKeepsHijackAndDuplex(t *testing.T) {
	mw := RecoveryMiddleware(New(Config{Writer: io.Discard}))
	mux := http.NewServeMux()
	mux.Handle("/hijack", mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer c.Close()
		buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 8\r\nConnection: close\r\n\r\nhijacked")
		buf.Flush()
	})))
	mux.Handle("/duplex", mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, readsFrom := w.(io.ReaderFrom)
		io.WriteString(w, fmt.Sprintf("duplex=%v readfrom=%v", http.NewResponseController(w).EnableFullDuplex(), readsFrom))
	})))
	mux.Handle("/early-hints", mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		panic("after a 103")
	})))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if body, err := fetch(srv.URL + "/hijack"); err != nil || string(body) != "hijacked" {
		t.Errorf("hijack: %q %v", body, err)
	}
	if body, _ := fetch(srv.URL + "/duplex"); string(body) != "duplex=<nil> readfrom=true" {
		t.Errorf("duplex: %q", body)
	}
	res, err := http.Get(srv.URL + "/early-hints")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusInternalServerError {
		t.Errorf("a panic after a 103 = %d, want 500", res.StatusCode)
	}
}

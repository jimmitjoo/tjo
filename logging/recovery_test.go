package logging

import (
	"bytes"
	"encoding/json"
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

// Each way a handler begins its response counts: a final status (101
// too, which ends the HTTP exchange), a write, a flush with or without its
// error, a ReadFrom and a hijack. An informational status does not.
func TestStartedWriterCountsEveryWayAResponseBegins(t *testing.T) {
	for name, begin := range map[string]func(*startedWriter){
		"200":        func(w *startedWriter) { w.WriteHeader(http.StatusOK) },
		"101":        func(w *startedWriter) { w.WriteHeader(http.StatusSwitchingProtocols) },
		"write":      func(w *startedWriter) { w.Write([]byte("x")) },
		"flush":      func(w *startedWriter) { w.Flush() },
		"flushError": func(w *startedWriter) { w.FlushError() },
		"readFrom":   func(w *startedWriter) { w.ReadFrom(strings.NewReader("x")) },
		"hijack":     func(w *startedWriter) { w.Hijack() },
	} {
		w := &startedWriter{ResponseWriter: httptest.NewRecorder()}
		begin(w)
		if !w.started {
			t.Errorf("%s: not counted as begun", name)
		}
	}
	w := &startedWriter{ResponseWriter: httptest.NewRecorder()}
	w.WriteHeader(http.StatusEarlyHints)
	if w.started {
		t.Error("a 103 counted as begun")
	}
}

// A flush reaches the connection: an event stream's first event is sent
// when the handler flushes, not when it returns.
func TestStartedWriterFlushes(t *testing.T) {
	for name, flush := range map[string]func(*startedWriter){
		"Flush":      func(w *startedWriter) { w.Flush() },
		"FlushError": func(w *startedWriter) { w.FlushError() },
	} {
		rec := httptest.NewRecorder()
		flush(&startedWriter{ResponseWriter: rec})
		if !rec.Flushed {
			t.Errorf("%s did not flush", name)
		}
	}
}

// A status alone, then a panic, is broken off: the 200 is on the wire, and
// a 500 after it is not seen.
func TestRecoveryMiddlewareBreaksOffAfterAStatusAlone(t *testing.T) {
	h := RecoveryMiddleware(New(Config{Level: InfoLevel, Writer: io.Discard, EnableJSON: true}))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic("after the status")
	}))
	var got any
	func() {
		defer func() { got = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}()
	if got != http.ErrAbortHandler {
		t.Errorf("recovered %v, want http.ErrAbortHandler", got)
	}
}

// The log entry has the stack, naming the function that panicked: with
// chi's Recoverer gone it is the only place the stack is.
func TestRecoveryMiddlewareLogsTheStack(t *testing.T) {
	var logs bytes.Buffer
	h := RecoveryMiddleware(New(Config{Level: InfoLevel, Writer: &logs, EnableJSON: true}))(http.HandlerFunc(panickingHandler))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	var entry struct {
		Message string `json:"message"`
		Msg     string `json:"msg"`
		Stack   string `json:"stack"`
		Fields  struct {
			Stack string `json:"stack"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry); err != nil {
		t.Fatalf("%v: %s", err, logs.String())
	}
	stack := entry.Stack + entry.Fields.Stack
	if !strings.Contains(stack, "logging.panickingHandler") {
		t.Errorf("the stack does not name the panicking function: %q", logs.String())
	}
}

func panickingHandler(http.ResponseWriter, *http.Request) { panic("in panickingHandler") }

type pusher struct {
	http.ResponseWriter
	pushed string
}

func (p *pusher) Push(target string, _ *http.PushOptions) error {
	p.pushed = target
	return nil
}

// A server push reaches the connection's own Push, and is
// http.ErrNotSupported where there is none.
func TestStartedWriterPushes(t *testing.T) {
	p := &pusher{ResponseWriter: httptest.NewRecorder()}
	w := &startedWriter{ResponseWriter: p}
	if err := w.Push("/app.css", nil); err != nil || p.pushed != "/app.css" {
		t.Errorf("Push = %v, pushed %q", err, p.pushed)
	}
	if w.started {
		t.Error("a push counted as the response begun")
	}
	w = &startedWriter{ResponseWriter: httptest.NewRecorder()}
	if err := w.Push("/app.css", nil); !errors.Is(err, http.ErrNotSupported) {
		t.Errorf("Push without a pusher = %v", err)
	}
}

package httpwrap

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStatusIsWhatTheClientGets(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(w http.ResponseWriter)
		want  int
	}{
		{"nothing written", func(w http.ResponseWriter) {}, http.StatusOK},
		{"a body only", func(w http.ResponseWriter) { _, _ = io.WriteString(w, "hi") }, http.StatusOK},
		{"a status", func(w http.ResponseWriter) { w.WriteHeader(http.StatusTeapot) }, http.StatusTeapot},
		{"the first status counts", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
			w.WriteHeader(http.StatusInternalServerError)
		}, http.StatusNotFound},
		{"an informational status first", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusCreated)
		}, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ww := Wrap(rec)
			tc.write(ww)
			if got := ww.Status(); got != tc.want {
				t.Errorf("Status = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestBytesWrittenCountsTheBody(t *testing.T) {
	ww := Wrap(httptest.NewRecorder())
	_, _ = io.WriteString(ww, "hello, ")
	_, _ = io.Copy(ww, strings.NewReader("world"))
	if got := ww.BytesWritten(); got != 12 {
		t.Errorf("BytesWritten = %d, want 12", got)
	}
}

// readerFromWriter is a ResponseWriter that, like net/http's, can take a
// whole reader (sendfile for a file).
type readerFromWriter struct {
	*httptest.ResponseRecorder
	readFrom bool
}

func (w *readerFromWriter) ReadFrom(r io.Reader) (int64, error) {
	w.readFrom = true
	return io.Copy(w.ResponseRecorder, r)
}

func TestReadFromReachesTheInnerWriter(t *testing.T) {
	inner := &readerFromWriter{ResponseRecorder: httptest.NewRecorder()}
	ww := Wrap(inner)
	// A reader without WriteTo, so io.Copy asks the writer to ReadFrom it.
	n, err := io.Copy(ww, struct{ io.Reader }{strings.NewReader("a file")})
	if err != nil || n != 6 {
		t.Fatalf("io.Copy = %d, %v", n, err)
	}
	if !inner.readFrom {
		t.Error("io.Copy did not reach the inner writer's ReadFrom")
	}
	if ww.BytesWritten() != 6 || ww.Status() != http.StatusOK || inner.Code != http.StatusOK {
		t.Errorf("BytesWritten %d, Status %d, inner %d", ww.BytesWritten(), ww.Status(), inner.Code)
	}
}

func TestFlushReachesTheInnerWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	ww := Wrap(rec)
	f, ok := ww.(http.Flusher)
	if !ok {
		t.Fatal("the wrapped writer is not an http.Flusher")
	}
	f.Flush()
	if !rec.Flushed {
		t.Error("Flush did not reach the inner writer")
	}
	if err := http.NewResponseController(ww).Flush(); err != nil {
		t.Errorf("ResponseController.Flush: %v", err)
	}
}

type plainWriter struct{ h http.Header }

func (w *plainWriter) Header() http.Header         { return w.h }
func (w *plainWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *plainWriter) WriteHeader(int)             {}

func TestHijackIsNotSupportedWhenTheInnerWriterCannot(t *testing.T) {
	ww := Wrap(&plainWriter{h: http.Header{}})
	h, ok := ww.(http.Hijacker)
	if !ok {
		t.Fatal("the wrapped writer is not an http.Hijacker")
	}
	if _, _, err := h.Hijack(); !errors.Is(err, http.ErrNotSupported) {
		t.Errorf("Hijack = %v, want http.ErrNotSupported", err)
	}
	ww.(http.Flusher).Flush() // a no-op, not a panic
}

type hijackWriter struct {
	plainWriter
	hijacked bool
}

func (w *hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	return nil, nil, nil
}

func TestHijackReachesTheInnerWriter(t *testing.T) {
	inner := &hijackWriter{plainWriter: plainWriter{h: http.Header{}}}
	if _, _, err := Wrap(inner).(http.Hijacker).Hijack(); err != nil || !inner.hijacked {
		t.Errorf("Hijack = %v, hijacked %v", err, inner.hijacked)
	}
}

func TestUnwrapGivesTheInnerWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	if got := Wrap(rec).(interface{ Unwrap() http.ResponseWriter }).Unwrap(); got != rec {
		t.Errorf("Unwrap = %v, want the recorder", got)
	}
}

// unwrapOnly is a ResponseWriter that has only Unwrap, as many middleware's
// are: http.ResponseController finds Flush and Hijack beneath it.
type unwrapOnly struct{ http.ResponseWriter }

func (w unwrapOnly) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush and Hijack reach an inner writer that has them only beneath a
// writer with Unwrap, both called directly and through
// http.ResponseController (#596).
func TestFlushAndHijackReachThroughUnwrap(t *testing.T) {
	rec := httptest.NewRecorder()
	ww := Wrap(unwrapOnly{rec})
	ww.Flush()
	if !rec.Flushed {
		t.Error("Flush did not reach the writer beneath Unwrap")
	}
	rec.Flushed = false
	if err := http.NewResponseController(ww).Flush(); err != nil || !rec.Flushed {
		t.Errorf("ResponseController.Flush = %v, flushed %v", err, rec.Flushed)
	}

	for name, hijack := range map[string]func(http.ResponseWriter) error{
		"directly": func(w http.ResponseWriter) error { _, _, err := w.(http.Hijacker).Hijack(); return err },
		"through ResponseController": func(w http.ResponseWriter) error {
			_, _, err := http.NewResponseController(w).Hijack()
			return err
		},
	} {
		inner := &hijackWriter{plainWriter: plainWriter{h: http.Header{}}}
		if err := hijack(Wrap(unwrapOnly{inner})); err != nil || !inner.hijacked {
			t.Errorf("Hijack %s = %v, hijacked %v", name, err, inner.hijacked)
		}
	}
}

// A writer that cannot flush says so: http.ResponseController's Flush is
// http.ErrNotSupported, not a nil that a stream would take for a flush.
func TestFlushIsNotSupportedWhenTheInnerWriterCannot(t *testing.T) {
	ww := Wrap(&plainWriter{h: http.Header{}})
	if err := http.NewResponseController(ww).Flush(); !errors.Is(err, http.ErrNotSupported) {
		t.Errorf("ResponseController.Flush = %v, want http.ErrNotSupported", err)
	}
	// A flush that did not happen did not begin the response either.
	ww.Flush()
	ww.WriteHeader(http.StatusInternalServerError)
	if got := ww.Status(); got != http.StatusInternalServerError {
		t.Errorf("Status after a flush that failed and a 500 = %d, want 500", got)
	}
}

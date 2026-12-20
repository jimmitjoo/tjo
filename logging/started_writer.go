package logging

import (
	"bufio"
	"io"
	"net"
	"net/http"
)

// startedWriter is the ResponseWriter RecoveryMiddleware hands on: the
// server's, which it marks as started once the response has begun (a
// status other than 1xx, a byte, a flush, a hijack), so that a late panic
// is broken off rather than answered with a 500 into it. Everything else
// is the server's writer's: Unwrap lets http.ResponseController reach its
// deadlines and full duplex.
type startedWriter struct {
	http.ResponseWriter
	started bool
}

func (w *startedWriter) WriteHeader(code int) {
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.started = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *startedWriter) Write(b []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(b)
}

func (w *startedWriter) Flush() {
	w.started = true
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *startedWriter) FlushError() error {
	w.started = true
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *startedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.started = true
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *startedWriter) ReadFrom(r io.Reader) (int64, error) {
	w.started = true
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}

// Push is the connection's server push, which does not begin the
// response, and http.ErrNotSupported where there is none.
func (w *startedWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

func (w *startedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// TrackStart wraps w as RecoveryMiddleware does and reports, through
// started, whether the response has begun: for a recoverer of its own,
// such as api.ErrorHandler, which must break a begun response off rather
// than write an error into it.
func TrackStart(w http.ResponseWriter) (tracked http.ResponseWriter, started func() bool) {
	sw := &startedWriter{ResponseWriter: w}
	return sw, func() bool { return sw.started }
}

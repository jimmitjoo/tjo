// Package httpwrap wraps an http.ResponseWriter to see the status and the
// size of the response, as chi's middleware.NewWrapResponseWriter did for
// tjo's logging and metrics. It is here so that the packages every
// application links do not import chi's middleware package, which links
// net/http/pprof and registers /debug/pprof/ on http.DefaultServeMux (#596).
package httpwrap

import (
	"bufio"
	"io"
	"net"
	"net/http"
)

// Writer is a wrapped ResponseWriter. Flush, Hijack and ReadFrom reach the
// inner writer when it has them, also beneath writers that have only
// Unwrap, so a stream, a websocket upgrade and sendfile work through it.
// Without them FlushError and Hijack return http.ErrNotSupported, and Flush
// does nothing. Unwrap serves http.ResponseController.
type Writer interface {
	http.ResponseWriter
	http.Flusher
	FlushError() error
	http.Hijacker
	io.ReaderFrom
	// Status is the status the client gets: 200 when the handler wrote
	// none.
	Status() int
	// BytesWritten is the size of the body written.
	BytesWritten() int
	Unwrap() http.ResponseWriter
}

// Wrap wraps w.
func Wrap(w http.ResponseWriter) Writer {
	return &writer{ResponseWriter: w}
}

type writer struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *writer) WriteHeader(code int) {
	if w.status == 0 && (code < 100 || code > 199 || code == http.StatusSwitchingProtocols) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *writer) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

func (w *writer) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	var n int64
	var err error
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(r)
	} else {
		n, err = io.Copy(struct{ io.Writer }{w.ResponseWriter}, r)
	}
	w.bytes += int(n)
	return n, err
}

// Flush, FlushError and Hijack go through http.ResponseController, which
// finds them beneath a writer that has only Unwrap, as many middleware's
// are. A type assertion on the inner writer would stop there.
func (w *writer) Flush() { _ = w.FlushError() }

func (w *writer) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err == nil && w.status == 0 {
		w.status = http.StatusOK
	}
	return err
}

func (w *writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *writer) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *writer) BytesWritten() int { return w.bytes }

func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }

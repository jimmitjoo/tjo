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
// inner writer when it has them, so a stream, a websocket upgrade and
// sendfile work through it; without them Flush does nothing and Hijack
// returns http.ErrNotSupported. Unwrap serves http.ResponseController.
type Writer interface {
	http.ResponseWriter
	http.Flusher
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

func (w *writer) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		f.Flush()
	}
}

func (w *writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *writer) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *writer) BytesWritten() int { return w.bytes }

func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }

package tjo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/logging"
)

// syncBuffer is a bytes.Buffer the server's goroutines and the test can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The root router wraps every response writer to record its status (#596:
// tjo's own wrapper, where it used to be chi's). A stream and an upgrade
// still work through it: server-sent events reach the client as they are
// flushed, a websocket library can take the connection over, and the
// request's log line carries its request ID.
func TestRoutesKeepStreamsUpgradesAndRequestIDs(t *testing.T) {
	var logs syncBuffer
	g := newRoutableApp(false)
	g.Config = &config.Config{}
	g.Logging = &LoggingService{
		Logger: logging.New(logging.Config{Level: logging.InfoLevel, Writer: &logs, Service: "test", EnableJSON: true}),
		App:    logging.NewApplicationMetrics(),
	}
	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	mux.Get("/events", func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no Flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: one\n\n"))
		f.Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("data: two\n\n"))
	})
	mux.Get("/upgrade", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no Hijacker", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = rw.WriteString(line)
		_ = rw.Flush()
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	t.Run("an event reaches the client when it is flushed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/events", nil)
		req.Header.Set("X-Request-Id", "stream-test-1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %d", res.StatusCode)
		}
		// The handler holds the second event until the first has arrived,
		// so a writer that buffered the first would time out here.
		line, err := bufio.NewReader(res.Body).ReadString('\n')
		if err != nil || line != "data: one\n" {
			t.Fatalf("first line %q, %v; want the first event before the handler returns", line, err)
		}
		close(release)
	})

	t.Run("a websocket library can take the connection over", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", strings.TrimPrefix(srv.URL, "http://"), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("GET /upgrade HTTP/1.1\r\nHost: test\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n"))
		br := bufio.NewReader(conn)
		status, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(status, "HTTP/1.1 101") {
			t.Fatalf("status line %q, %v; want 101", status, err)
		}
		for {
			h, err := br.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if h == "\r\n" {
				break
			}
		}
		_, _ = conn.Write([]byte("ping\n"))
		if echo, err := br.ReadString('\n'); err != nil || echo != "ping\n" {
			t.Fatalf("echo %q, %v; want ping", echo, err)
		}
	})

	t.Run("the request's log line carries its request ID", func(t *testing.T) {
		deadline := time.Now().Add(5 * time.Second)
		for {
			for _, line := range strings.Split(logs.String(), "\n") {
				var entry struct {
					Message   string                 `json:"message"`
					RequestID string                 `json:"request_id"`
					Fields    map[string]interface{} `json:"fields"`
				}
				if json.Unmarshal([]byte(line), &entry) != nil || entry.Fields["path"] != "/events" {
					continue
				}
				if entry.RequestID != "stream-test-1" {
					t.Fatalf("request_id %q, want the incoming stream-test-1", entry.RequestID)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no log line for /events in:\n%s", logs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

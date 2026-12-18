package httpclient_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/httpclient"
)

// server answers each request with the next status in order, and counts.
func server(t *testing.T, statuses ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i < len(statuses) {
			if statuses[i] == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "0")
			}
			w.WriteHeader(statuses[i])
		}
		io.Copy(io.Discard, r.Body)
		w.Write([]byte("body"))
	}))
	t.Cleanup(s.Close)
	return s, &calls
}

func fast() *http.Client {
	return httpclient.New(httpclient.WithRetries(3), httpclient.WithBackoff(time.Millisecond, 5*time.Millisecond))
}

func TestAGETIsRetriedOnServerErrorsAnd429(t *testing.T) {
	s, calls := server(t, 503, 429, 502, 200)
	res, err := fast().Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || calls.Load() != 4 {
		t.Fatalf("status %d after %d calls", res.StatusCode, calls.Load())
	}
}

// Retrying a POST can charge a card twice. Without an Idempotency-Key it is
// sent once and its answer returned.
func TestAPOSTIsNotRetriedWithoutAnIdempotencyKey(t *testing.T) {
	s, calls := server(t, 503, 200)
	res, err := fast().Post(s.URL, "application/json", strings.NewReader(`{"amount":100}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 503 || calls.Load() != 1 {
		t.Fatalf("status %d after %d calls", res.StatusCode, calls.Load())
	}
}

func TestAPOSTWithAnIdempotencyKeyIsRetriedWithItsBody(t *testing.T) {
	var bodies []string
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
		}
	}))
	defer s.Close()

	req, _ := http.NewRequest(http.MethodPost, s.URL, bytes.NewReader([]byte(`{"amount":100}`)))
	req.Header.Set("Idempotency-Key", "order-42")
	res, err := fast().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || len(bodies) != 2 || bodies[1] != `{"amount":100}` {
		t.Fatalf("status %d, bodies %q", res.StatusCode, bodies)
	}
}

func TestA4xxOtherThan429IsNotRetried(t *testing.T) {
	s, calls := server(t, 404, 200)
	res, err := fast().Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 404 || calls.Load() != 1 {
		t.Fatalf("status %d after %d calls", res.StatusCode, calls.Load())
	}
}

// When retries run out, the last answer is returned as it is.
func TestTheLastAnswerIsReturnedWhenRetriesRunOut(t *testing.T) {
	s, calls := server(t, 503, 503, 503, 503, 503)
	res, err := fast().Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 503 || calls.Load() != 4 {
		t.Fatalf("status %d after %d calls, want 503 after 1 + 3 retries", res.StatusCode, calls.Load())
	}
}

func TestACancelledContextStopsRetrying(t *testing.T) {
	s, calls := server(t, 503, 503, 503, 503)
	c := httpclient.New(httpclient.WithRetries(3), httpclient.WithBackoff(time.Second, time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	_, err := c.Do(req)
	if !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 {
		t.Fatalf("err = %v after %d calls", err, calls.Load())
	}
}

// http.DefaultClient has no timeout: a server that never answers holds the
// goroutine forever. This one has a default.
func TestThereIsADefaultTimeout(t *testing.T) {
	if c := httpclient.New(); c.Timeout <= 0 {
		t.Fatal("no timeout")
	}
}

// The debug log of a request never contains credentials.
func TestCredentialsAreRedactedInTheLog(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, _ := server(t, 200)
	c := httpclient.New(httpclient.WithLogger(logger))
	req, _ := http.NewRequest(http.MethodGet, s.URL+"?api_key=secret-in-query", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("X-Api-Key", "secret-key")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if strings.Contains(logs.String(), "secret") {
		t.Fatalf("a secret reached the log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "status=200") {
		t.Fatalf("the request was not logged:\n%s", logs.String())
	}
}

func TestTheFakeRecordsRequestsAndAnswers(t *testing.T) {
	fake := httpclient.NewFake()
	fake.On(http.MethodPost, "https://api.example.com/charges").Respond(201, `{"id":"ch_1"}`)
	c := httpclient.New(httpclient.WithTransport(fake))

	res, err := c.Post("https://api.example.com/charges", "application/json", strings.NewReader(`{"amount":5}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 201 || string(body) != `{"id":"ch_1"}` {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	reqs := fake.Requests()
	if len(reqs) != 1 || reqs[0].Body != `{"amount":5}` || reqs[0].Method != http.MethodPost {
		t.Fatalf("recorded %+v", reqs)
	}

	// Anything not set up is an error, not a silent empty 200.
	if _, err := c.Get("https://api.example.com/unexpected"); err == nil {
		t.Fatal("an unexpected request was answered")
	}
}

// A route can be changed while requests are in flight, such as an endpoint
// that recovers mid-test.
func TestAFakeRouteCanChangeWhileInUse(t *testing.T) {
	fake := httpclient.NewFake()
	route := fake.On(http.MethodGet, "https://api.example.com/health").Respond(503, "")
	c := httpclient.New(httpclient.WithTransport(fake), httpclient.WithRetries(0))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			if res, err := c.Get("https://api.example.com/health"); err == nil {
				res.Body.Close()
			}
		}
	}()
	route.Respond(200, "ok")
	<-done
}

// A request the fake was not told about is a mistake in the test; retrying it
// only hides that behind backoff and duplicate records.
func TestAnUnexpectedFakeRequestIsNotRetried(t *testing.T) {
	fake := httpclient.NewFake()
	c := httpclient.New(httpclient.WithTransport(fake), httpclient.WithRetries(3), httpclient.WithBackoff(time.Second, time.Second))
	start := time.Now()
	if _, err := c.Get("https://api.example.com/nope"); !errors.Is(err, httpclient.ErrUnexpected) {
		t.Fatalf("err = %v", err)
	}
	if len(fake.Requests()) != 1 || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("%d requests in %s", len(fake.Requests()), time.Since(start))
	}
}

// Cookie and URL credentials are redacted too, and a body that cannot be sent
// again is not retried.
func TestMoreRedactionAndUnreplayableBodies(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, calls := server(t, 503, 200)
	u := strings.Replace(s.URL, "http://", "http://user:secret-pass@", 1)
	req, _ := http.NewRequest(http.MethodPut, u, io.NopCloser(strings.NewReader("x")))
	req.Header.Set("Cookie", "session=secret-cookie")
	req.GetBody = nil
	res, err := httpclient.New(httpclient.WithLogger(logger), httpclient.WithRetries(3), httpclient.WithBackoff(time.Millisecond, time.Millisecond)).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if strings.Contains(logs.String(), "secret") {
		t.Fatalf("a secret reached the log:\n%s", logs.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("an unreplayable body was sent %d times", calls.Load())
	}
}

// Package httpclient makes the *http.Client every integration should use:
// a timeout, retries with backoff where retrying is safe, and a request log
// without credentials. It is a plain *http.Client, so anything that takes one
// (payment SDKs, generated API clients) takes this.
//
//	client := httpclient.New()
//	res, err := client.Get("https://api.example.com/orders")
//
// Retried: network errors and 429, 502, 503 and 504 answers, for GET, HEAD,
// OPTIONS, PUT and DELETE, and for any request carrying an Idempotency-Key
// header. A POST without one is sent once, because retrying it can charge a
// card twice. Retry-After is honoured, capped at the backoff's maximum.
//
// For tracing, wrap the transport: httpclient.WithTransport(otelhttp.NewTransport(http.DefaultTransport)).
// For tests, httpclient.NewFake records requests and answers them.
package httpclient

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Option configures New.
type Option func(*config)

type config struct {
	timeout   time.Duration
	retries   int
	base, max time.Duration
	transport http.RoundTripper
	logger    *slog.Logger
}

// WithTimeout bounds a whole request, retries included. Default 30 s.
func WithTimeout(d time.Duration) Option { return func(c *config) { c.timeout = d } }

// WithRetries sets how many times a request may be retried. Default 2.
func WithRetries(n int) Option { return func(c *config) { c.retries = n } }

// WithBackoff sets the first wait and the largest. Default 200 ms and 5 s;
// each wait doubles, with jitter.
func WithBackoff(base, max time.Duration) Option {
	return func(c *config) { c.base, c.max = base, max }
}

// WithTransport sends through rt, such as an otelhttp transport or a Fake.
func WithTransport(rt http.RoundTripper) Option { return func(c *config) { c.transport = rt } }

// WithLogger logs each attempt at debug level. Default slog.Default().
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.logger = l } }

// New returns a client with a timeout and a retrying, logging transport.
func New(opts ...Option) *http.Client {
	c := config{timeout: 30 * time.Second, retries: 2, base: 200 * time.Millisecond, max: 5 * time.Second}
	for _, o := range opts {
		o(&c)
	}
	if c.transport == nil {
		c.transport = http.DefaultTransport
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	return &http.Client{Timeout: c.timeout, Transport: &transport{config: c}}
}

type transport struct{ config }

// method is the request's method; empty means GET, as net/http reads it.
func method(r *http.Request) string {
	if r.Method == "" {
		return http.MethodGet
	}
	return r.Method
}

var idempotent = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodOptions: true,
	http.MethodPut: true, http.MethodDelete: true,
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	canRetry := idempotent[method(req)] || req.Header.Get("Idempotency-Key") != ""
	// A body has to be sent again on a retry; without GetBody it cannot be.
	if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
		canRetry = false
	}

	for attempt := 0; ; attempt++ {
		if attempt > 0 && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = body
		}
		start := time.Now()
		res, err := t.transport.RoundTrip(req)
		t.log(req, res, err, attempt, time.Since(start))

		// A fake's "no route" is a mistake in the test, not a flaky network.
		last := !canRetry || attempt >= t.retries || errors.Is(err, ErrUnexpected)
		switch {
		case err != nil && (last || req.Context().Err() != nil):
			return nil, err
		case err == nil && (last || !retryable(res.StatusCode)):
			return res, nil
		}

		wait := t.backoff(attempt)
		if res != nil {
			if after, ok := retryAfter(res.Header.Get("Retry-After")); ok {
				wait = min(after, t.max)
			}
			// Drained so the connection is reused for the retry.
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
			res.Body.Close()
		}
		timer := time.NewTimer(wait)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return nil, req.Context().Err()
		case <-timer.C:
		}
	}
}

func (t *transport) backoff(attempt int) time.Duration {
	if t.max <= 0 || t.base <= 0 {
		return 0
	}
	d := t.max
	if attempt < 30 { // beyond that the shift can wrap
		d = min(t.base<<attempt, t.max)
	}
	// Jitter, so clients that failed together do not retry together.
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

func retryAfter(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second, true
	}
	if when, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(when)), true
	}
	return 0, false
}

// secret headers and query parameters are never logged.
var secretHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie", "X-Api-Key", "Api-Key"}

func (t *transport) log(req *http.Request, res *http.Response, err error, attempt int, took time.Duration) {
	if !t.logger.Enabled(req.Context(), slog.LevelDebug) {
		return
	}
	attrs := []any{"method", req.Method, "url", redactURL(req.URL), "attempt", attempt + 1, "took", took.String()}
	for _, h := range secretHeaders {
		if req.Header.Get(h) != "" {
			attrs = append(attrs, strings.ToLower(h), "[redacted]")
		}
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	} else {
		attrs = append(attrs, "status", res.StatusCode)
	}
	t.logger.DebugContext(req.Context(), "httpclient: request", attrs...)
}

func redactURL(u *url.URL) string {
	c := *u
	c.User = nil
	if c.RawQuery != "" {
		q := c.Query()
		for k := range q {
			q.Set(k, "[redacted]")
		}
		c.RawQuery = q.Encode()
	}
	return c.String()
}

// Fake answers requests it was told about and records every request. Anything
// else is an error, so a test cannot pass by accident against an empty 200.
type Fake struct {
	mu       sync.Mutex
	routes   []*Route
	requests []Recorded
}

// Recorded is one request the Fake received.
type Recorded struct {
	Method string
	URL    string
	Header http.Header
	Body   string
}

// Route is one URL a Fake answers.
type Route struct {
	fake        *Fake
	method, url string
	status      int
	body        string
}

// NewFake returns a Fake with no routes.
func NewFake() *Fake { return &Fake{} }

// On starts a route for method and exact URL, answering 200 until Respond.
func (f *Fake) On(method, url string) *Route {
	r := &Route{fake: f, method: method, url: url, status: http.StatusOK}
	f.mu.Lock()
	f.routes = append(f.routes, r)
	f.mu.Unlock()
	return r
}

// Respond sets the route's answer. It may be called again while requests are
// in flight, to make an endpoint fail and then recover.
func (r *Route) Respond(status int, body string) *Route {
	r.fake.mu.Lock()
	r.status, r.body = status, body
	r.fake.mu.Unlock()
	return r
}

// Requests returns what was received, in order.
func (f *Fake) Requests() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Recorded(nil), f.requests...)
}

// ErrUnexpected is returned for a request no route matches.
var ErrUnexpected = errors.New("httpclient: fake has no route for this request")

func (f *Fake) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	f.mu.Lock()
	f.requests = append(f.requests, Recorded{Method: method(req), URL: req.URL.String(), Header: req.Header.Clone(), Body: string(body)})
	found, status, answer := false, 0, ""
	for _, r := range f.routes {
		if r.method == method(req) && r.url == req.URL.String() {
			found, status, answer = true, r.status, r.body
		}
	}
	f.mu.Unlock()
	if !found {
		return nil, ErrUnexpected
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(answer))),
		Request:    req,
	}, nil
}

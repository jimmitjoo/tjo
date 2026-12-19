package security

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func newCapturedSecurityLogger(t *testing.T) (*SecurityLogger, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	l := log.New(&buf, "", 0)
	return NewSecurityLogger(l), &buf
}

func parseLoggedEvent(t *testing.T, line string) SecurityEvent {
	t.Helper()
	_, raw, ok := strings.Cut(strings.TrimSpace(line), "[SECURITY] ")
	if !ok {
		t.Fatalf("log line missing [SECURITY] prefix: %q", line)
	}
	var ev SecurityEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatalf("unmarshal security event %q: %v", raw, err)
	}
	return ev
}

func TestSecurityLoggerOmitsQueryStringAcrossAllMethods(t *testing.T) {
	const (
		path        = "/webhooks/klarna"
		tokenVal    = "klarna-secret-token-42"
		codeVal     = "oauth-code-secret-99"
		stateVal    = "oauth-state-secret-77"
		refererTok  = "reset-password-secret-88"
		fullTarget  = path + "?token=" + tokenVal + "&code=" + codeVal + "&state=" + stateVal
		refererFull = "https://user:pass@shop.example/reset-password?token=" + refererTok + "#frag"
	)
	secrets := []string{tokenVal, codeVal, stateVal, refererTok, "user:pass", "#frag"}

	cases := []struct {
		name string
		call func(sl *SecurityLogger, r *http.Request)
	}{
		{"RateLimitExceeded", func(sl *SecurityLogger, r *http.Request) { sl.LogRateLimitExceeded(r, 10, time.Minute) }},
		{"CSRFFailure", func(sl *SecurityLogger, r *http.Request) { sl.LogCSRFFailure(r, "bad token") }},
		{"SuspiciousRequest", func(sl *SecurityLogger, r *http.Request) { sl.LogSuspiciousRequest(r, "probe", "high") }},
		{"InvalidOrigin", func(sl *SecurityLogger, r *http.Request) { sl.LogInvalidOrigin(r, "https://evil.example") }},
		{"IPBlocked", func(sl *SecurityLogger, r *http.Request) { sl.LogIPBlocked(r, "blacklist") }},
		{"AuthFailure", func(sl *SecurityLogger, r *http.Request) { sl.LogAuthFailure(r, "user-1", "bad password") }},
		{"SQLInjectionAttempt", func(sl *SecurityLogger, r *http.Request) { sl.LogSQLInjectionAttempt(r, "union_select") }},
		{"XSSAttempt", func(sl *SecurityLogger, r *http.Request) { sl.LogXSSAttempt(r, "script_tag") }},
		{"PathTraversal", func(sl *SecurityLogger, r *http.Request) { sl.LogPathTraversal(r, "file") }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sl, buf := newCapturedSecurityLogger(t)
			req := httptest.NewRequest(http.MethodPost, fullTarget, nil)
			req.RequestURI = fullTarget
			req.Header.Set("Referer", refererFull)

			tc.call(sl, req)

			out := buf.String()
			for _, secret := range secrets {
				if strings.Contains(out, secret) {
					t.Errorf("%s leaked secret %q into log output: %s", tc.name, secret, out)
				}
			}
			if strings.Contains(out, "?") {
				t.Errorf("%s log output still contains query separator '?': %s", tc.name, out)
			}
			ev := parseLoggedEvent(t, out)
			if ev.RequestURI != path {
				t.Errorf("%s request_uri = %q, want %q", tc.name, ev.RequestURI, path)
			}
			if len(ev.QueryKeys) != 0 {
				t.Errorf("%s query_keys = %v, want empty by default", tc.name, ev.QueryKeys)
			}
			if tc.name == "CSRFFailure" {
				if got := ev.Details["referer"]; got != "https://shop.example/reset-password" {
					t.Errorf("CSRFFailure referer = %q, want %q", got, "https://shop.example/reset-password")
				}
			}
		})
	}
}

func TestSecurityLoggerOptInQueryKeys(t *testing.T) {
	sl, buf := newCapturedSecurityLogger(t)
	sl.SetLogQueryKeys(true)

	const target = "/oauth/callback?state=st-secret-1&code=code-secret-2&token=tok-secret-3&code=code-secret-4"
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RequestURI = target

	sl.LogAuthFailure(req, "u1", "invalid state")

	out := buf.String()
	for _, secret := range []string{"st-secret-1", "code-secret-2", "tok-secret-3", "code-secret-4"} {
		if strings.Contains(out, secret) {
			t.Errorf("opt-in query keys leaked value %q: %s", secret, out)
		}
	}
	ev := parseLoggedEvent(t, out)
	if ev.RequestURI != "/oauth/callback" {
		t.Errorf("request_uri = %q, want /oauth/callback", ev.RequestURI)
	}
	wantKeys := []string{"code", "state", "token"}
	if !reflect.DeepEqual(ev.QueryKeys, wantKeys) {
		t.Errorf("query_keys = %v, want %v", ev.QueryKeys, wantKeys)
	}
}

func TestSecurityLoggerDirectLogEventAndEdgeCases(t *testing.T) {
	sl, buf := newCapturedSecurityLogger(t)
	sl.LogEvent(SecurityEvent{
		EventType:  EventSuspiciousRequest,
		Severity:   "low",
		RequestURI: "/download/invoice.pdf?sig=super-secret-sig&expires=99999#top",
		Message:    "direct event",
	})
	out := buf.String()
	if strings.Contains(out, "super-secret-sig") || strings.Contains(out, "?") {
		t.Fatalf("direct LogEvent leaked query string: %s", out)
	}
	ev := parseLoggedEvent(t, out)
	if ev.RequestURI != "/download/invoice.pdf" {
		t.Fatalf("direct LogEvent request_uri = %q, want /download/invoice.pdf", ev.RequestURI)
	}

	// Request with nil URL falls back to stripped RequestURI without panicking.
	buf.Reset()
	sl.LogRateLimitExceeded(&http.Request{
		Method:     http.MethodGet,
		RequestURI: "/reset?token=nil-url-secret",
	}, 5, time.Minute)
	if strings.Contains(buf.String(), "nil-url-secret") {
		t.Fatalf("nil URL request leaked secret: %s", buf.String())
	}
	if ev := parseLoggedEvent(t, buf.String()); ev.RequestURI != "/reset" {
		t.Fatalf("nil URL request_uri = %q, want /reset", ev.RequestURI)
	}

	// Percent-encoded '?' inside a path segment is preserved while query string is dropped.
	buf.Reset()
	encReq := httptest.NewRequest(http.MethodGet, "/files/a%3Fb?token=encoded-path-secret", nil)
	encReq.RequestURI = "/files/a%3Fb?token=encoded-path-secret"
	sl.LogAuthFailure(encReq, "u", "denied")
	if strings.Contains(buf.String(), "encoded-path-secret") {
		t.Fatalf("encoded path request leaked query value: %s", buf.String())
	}
	if ev := parseLoggedEvent(t, buf.String()); ev.RequestURI != "/files/a%3Fb" {
		t.Fatalf("encoded path request_uri = %q, want /files/a%%3Fb", ev.RequestURI)
	}

	// Concurrent SetLogQueryKeys + logging must be race-free.
	var muBuf bytes.Buffer
	raceLogger := NewSecurityLogger(log.New(&synchronizedWriter{w: &muBuf}, "", 0))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			raceLogger.SetLogQueryKeys(i%2 == 0)
			r := httptest.NewRequest(http.MethodGet, "/race?token=race-secret", nil)
			raceLogger.LogAuthFailure(r, "u", "bad")
		}(i)
	}
	wg.Wait()
	if strings.Contains(muBuf.String(), "race-secret") {
		t.Fatalf("concurrent security logs leaked query value: %s", muBuf.String())
	}
}

type synchronizedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *synchronizedWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func TestSecurityMiddlewareLogsNeverLeakQueryString(t *testing.T) {
	const (
		secretToken = "middleware-secret-token-123"
		target      = "/oauth/callback?code=" + secretToken + "&state=secret-state-456"
	)

	var buf bytes.Buffer
	origDefault := DefaultSecurityLogger
	DefaultSecurityLogger = NewSecurityLogger(log.New(&buf, "", 0))
	t.Cleanup(func() { DefaultSecurityLogger = origDefault })

	// 1. CORS invalid origin path through CORSMiddleware.
	cfg := DefaultSecurityConfig()
	cfg.AllowedOrigins = []string{"https://allowed.example"}
	h := CORSMiddleware(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RequestURI = target
	req.Header.Set("Origin", "https://evil.example")
	h.ServeHTTP(httptest.NewRecorder(), req)

	// 2. CSRF middleware failure path with secret in both request URL and Referer.
	csrfCfg := DefaultCSRFConfig()
	csrfCfg.ExemptPaths = nil
	csrfH := DoubleSubmitCSRFMiddleware(csrfCfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	csrfReq := httptest.NewRequest(http.MethodPost, target, nil)
	csrfReq.RequestURI = target
	csrfReq.AddCookie(&http.Cookie{Name: csrfCfg.CookieName, Value: "expected-csrf-token"})
	csrfReq.Header.Set("Referer", "https://app.example/reset?token=referer-secret-789")
	csrfH.ServeHTTP(httptest.NewRecorder(), csrfReq)

	// 3. IP blacklist middleware path.
	bl := IPBlacklistMiddleware([]string{"192.0.2.55"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	blReq := httptest.NewRequest(http.MethodGet, target, nil)
	blReq.RequestURI = target
	blReq.RemoteAddr = "192.0.2.55:12345"
	bl.ServeHTTP(httptest.NewRecorder(), blReq)

	out := buf.String()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 security log lines (CORS, CSRF, IP blacklist), got %d:\n%s", len(lines), out)
	}
	for _, secret := range []string{secretToken, "secret-state-456", "referer-secret-789"} {
		if strings.Contains(out, secret) {
			t.Errorf("middleware security log leaked secret %q: %s", secret, out)
		}
	}
}

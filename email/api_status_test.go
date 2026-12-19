package email

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// statusAPI answers every request with one status, the way SendGrid answers
// a rejected send: a JSON error body, and Retry-After on a 429.
type statusAPI struct {
	status     int
	retryAfter string
	body       string
}

func (s statusAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	h := http.Header{"Content-Type": {"application/json"}}
	if s.retryAfter != "" {
		h.Set("Retry-After", s.retryAfter)
	}
	return &http.Response{StatusCode: s.status, Header: h, Body: io.NopCloser(strings.NewReader(s.body)), Request: r}, nil
}

func sendGridAnswering(t *testing.T, api statusAPI) error {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = api
	t.Cleanup(func() { http.DefaultTransport = old })

	m := &Mail{Templates: "./testdata/email", Domain: "example.com", From: "shop@example.com", FromName: "Shop", API: "sendgrid", APIKey: "SG.secret-key", APIUrl: "https://api.sendgrid.com"}
	return m.Send(Message{To: "ada@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi"})
}

const sendGridRejection = `{"errors":[{"message":"The provided authorization grant is invalid, expired, or revoked","field":null,"help":null}]}`

// sendgrid-go hands back a 4xx or 5xx as a response with a nil error, so a
// revoked key, a rejected message, rate limiting and an outage were all
// reported as sent (#318).
func TestASendGridErrorStatusIsAnError(t *testing.T) {
	for _, tc := range []struct {
		status    int
		retryable bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusForbidden, false},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusServiceUnavailable, true},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			err := sendGridAnswering(t, statusAPI{status: tc.status, body: sendGridRejection})
			if err == nil {
				t.Fatalf("SendGrid answered %d and Send returned nil: the mail is reported as sent", tc.status)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error %v (%T) is not an *APIError", err, err)
			}
			if apiErr.StatusCode != tc.status || apiErr.API != "sendgrid" {
				t.Fatalf("APIError = %+v, want sendgrid %d", apiErr, tc.status)
			}
			if apiErr.Retryable() != tc.retryable {
				t.Fatalf("Retryable() = %v for %d, want %v", apiErr.Retryable(), tc.status, tc.retryable)
			}
			msg := err.Error()
			if !strings.Contains(msg, strconv.Itoa(tc.status)) || !strings.Contains(msg, "authorization grant is invalid") {
				t.Fatalf("error %q should name the status and the provider's reason", msg)
			}
			if strings.Contains(msg, "SG.secret-key") {
				t.Fatalf("error %q carries the API key", msg)
			}
		})
	}
}

func TestASendGrid429CarriesRetryAfter(t *testing.T) {
	err := sendGridAnswering(t, statusAPI{status: http.StatusTooManyRequests, retryAfter: "30", body: sendGridRejection})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error %v is not an *APIError", err)
	}
	if apiErr.RetryAfter != 30*time.Second {
		t.Fatalf("RetryAfter = %v, want 30s", apiErr.RetryAfter)
	}
}

// A provider's error body is attacker- or outage-sized; the error keeps a
// short, readable piece of it.
func TestASendGridErrorBodyIsCut(t *testing.T) {
	err := sendGridAnswering(t, statusAPI{status: http.StatusBadGateway, body: strings.Repeat("x", 100_000)})
	if err == nil {
		t.Fatal("502 reported as sent")
	}
	if n := len(err.Error()); n > 1024 {
		t.Fatalf("error is %d bytes long; the body should be cut", n)
	}
}

func TestASendGrid202IsSent(t *testing.T) {
	if err := sendGridAnswering(t, statusAPI{status: http.StatusAccepted}); err != nil {
		t.Fatalf("SendGrid accepted the mail and Send returned %v", err)
	}
}

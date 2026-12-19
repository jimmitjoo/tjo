package sms

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// dropsAfterReading reads the whole request, counts it, and closes the
// connection without an answer: the provider did the work and the answer was
// lost.
func dropsAfterReading(got *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		got.Add(1)
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		c.Close()
	}
}

func answers(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// truncatedBody answers 200 with a Content-Length longer than what it
// writes, so reading the body fails.
func truncatedBody(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	w.Header().Set("Content-Length", "100")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"messages":[`)
	w.(http.Flusher).Flush()
	c, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	c.Close()
}

// closedPort is an address nothing listens on: the dial fails and the
// request is never written.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

type provider struct {
	name string
	send func(base string) error
}

func providers() []provider {
	return []provider{
		{"twilio", func(base string) error {
			tw := &Twilio{AccountSid: "AC1", APIKey: "k", APISecret: "s", FromNumber: "+46700000001", apiBase: base}
			return tw.Send("+46700000000", "Your code is 1234", true)
		}},
		{"vonage", func(base string) error {
			v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: base}
			return v.Send("+46700000000", "Your code is 1234", true)
		}},
	}
}

// A send whose request reached the provider but whose answer was lost may
// have gone out: Twilio's and Vonage's APIs have no idempotency key, so a
// caller that retries it may send the text twice. Such a failure says so with
// ErrOutcomeUnknown; one where the provider surely did not send it does not.
func TestASendWhoseAnswerIsLostHasAnUnknownOutcome(t *testing.T) {
	for _, p := range providers() {
		t.Run(p.name, func(t *testing.T) {
			t.Run("dropped after the request", func(t *testing.T) {
				var got atomic.Int32
				srv := httptest.NewServer(dropsAfterReading(&got))
				defer srv.Close()
				err := p.send(srv.URL)
				if !errors.Is(err, ErrOutcomeUnknown) {
					t.Errorf("err = %v, want ErrOutcomeUnknown", err)
				}
				if got.Load() != 1 {
					t.Errorf("the provider got %d requests, want 1", got.Load())
				}
			})
			t.Run("gateway timeout", func(t *testing.T) {
				srv := httptest.NewServer(answers(http.StatusGatewayTimeout, "upstream timed out"))
				defer srv.Close()
				if err := p.send(srv.URL); !errors.Is(err, ErrOutcomeUnknown) {
					t.Errorf("err = %v, want ErrOutcomeUnknown", err)
				}
			})
			for _, tc := range []struct {
				name   string
				status int
			}{
				{"refused", http.StatusBadRequest},
				{"server error", http.StatusInternalServerError},
			} {
				t.Run(tc.name, func(t *testing.T) {
					srv := httptest.NewServer(answers(tc.status, `{"code":21211,"message":"invalid"}`))
					defer srv.Close()
					err := p.send(srv.URL)
					if err == nil {
						t.Fatal("a refused send returned nil")
					}
					if errors.Is(err, ErrOutcomeUnknown) {
						t.Errorf("an answer from the provider is not an unknown outcome: %v", err)
					}
				})
			}
			t.Run("never reached the provider", func(t *testing.T) {
				err := p.send(closedPort(t))
				if err == nil {
					t.Fatal("a send to a closed port returned nil")
				}
				if errors.Is(err, ErrOutcomeUnknown) {
					t.Errorf("a failed dial is not an unknown outcome: %v", err)
				}
			})
		})
	}
}

// Vonage says per message, in the body, whether it sent it: a 200 whose body
// is cut off has an unknown outcome.
func TestVonageTruncatedAnswerHasAnUnknownOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(truncatedBody))
	defer srv.Close()
	v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: srv.URL}
	if err := v.Send("+46700000000", "hi", false); !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("err = %v, want ErrOutcomeUnknown", err)
	}
}

// A 2xx whose JSON cannot be read is unknown too, and the error does not
// carry the raw body, which holds the recipient's number.
func TestVonageUnreadableAnswerHasAnUnknownOutcome(t *testing.T) {
	srv := httptest.NewServer(answers(http.StatusOK, `{"message-count":"1","messages":[{"to":"46700000000","status":"0"`))
	defer srv.Close()
	v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: srv.URL}
	err := v.Send("+46700000000", "hi", false)
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("err = %v, want ErrOutcomeUnknown", err)
	}
	if err != nil && strings.Contains(err.Error(), "46700000000") {
		t.Errorf("the error carries the recipient's number: %v", err)
	}
}

// The cause stays in the chain under ErrOutcomeUnknown.
func TestAnUnknownOutcomeKeepsItsCause(t *testing.T) {
	var got atomic.Int32
	srv := httptest.NewServer(dropsAfterReading(&got))
	defer srv.Close()
	tw := &Twilio{AccountSid: "AC1", APIKey: "k", APISecret: "s", FromNumber: "+46700000001", apiBase: srv.URL}
	err := tw.Send("+46700000000", "hi", false)
	var ue *url.Error
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.As(err, &ue) {
		t.Errorf("err = %v, want ErrOutcomeUnknown with the client's *url.Error kept under it", err)
	}
}

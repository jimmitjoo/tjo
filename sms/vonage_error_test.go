package sms

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Regression (#355): a text longer than one segment is split by Vonage into
// several messages, and the response has one entry per part. Vonage.Send used
// to inspect only messages[0], so a rejected later part reported success.
func TestVonageReportsAFailedLaterPart(t *testing.T) {
	t.Run("second of two parts rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message-count":"2","messages":[
				{"to":"46700000000","message-id":"a1","status":"0","remaining-balance":"1.0","message-price":"0.05","network":"24001"},
				{"status":"9","error-text":"Partner quota exceeded"}]}`)
		}))
		defer srv.Close()

		v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: srv.URL}
		err := v.Send("+46700000000", strings.Repeat("a", 300), false)
		if err == nil {
			t.Fatal("part 2 of 2 was rejected and Send returned nil")
		}
		for _, want := range []string{"part 2 of 2", "status 9", "Partner quota exceeded"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err.Error(), want)
			}
		}
	})

	t.Run("multiple failed parts are all named", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message-count":"3","messages":[
				{"status":"0","message-id":"a1"},
				{"status":"9","error-text":"Partner quota exceeded"},
				{"status":"5"}]}`)
		}))
		defer srv.Close()

		v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: srv.URL}
		err := v.Send("+46700000000", strings.Repeat("a", 450), false)
		if err == nil {
			t.Fatal("parts 2 and 3 were rejected and Send returned nil")
		}
		for _, want := range []string{"part 2 of 3", "Partner quota exceeded", "part 3 of 3", "status 5"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err.Error(), want)
			}
		}
	})

	t.Run("all parts accepted succeeds", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message-count":"2","messages":[{"status":"0"},{"status":"0"}]}`)
		}))
		defer srv.Close()

		v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: srv.URL}
		if err := v.Send("+46700000000", strings.Repeat("a", 300), false); err != nil {
			t.Fatalf("all parts succeeded, got error: %v", err)
		}
	})
}

// Regression (#355): a non-2xx HTTP status or a 200 response with zero
// messages must return an error, surfacing title or error-text when present.
func TestVonageNon2xxAndEmptyMessagesAreErrors(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantContain []string
	}{
		{
			name:        "401 with title",
			status:      http.StatusUnauthorized,
			body:        `{"type":"https://developer.nexmo.com/api-errors#unauthorized","title":"Invalid credentials supplied"}`,
			wantContain: []string{"401", "Invalid credentials supplied"},
		},
		{
			name:        "429 with title",
			status:      http.StatusTooManyRequests,
			body:        `{"title":"Too Many Requests"}`,
			wantContain: []string{"429", "Too Many Requests"},
		},
		{
			name:        "500 with empty JSON object",
			status:      http.StatusInternalServerError,
			body:        `{}`,
			wantContain: []string{"500"},
		},
		{
			name:        "502 with plain text proxy error",
			status:      http.StatusBadGateway,
			body:        "Bad Gateway",
			wantContain: []string{"502", "Bad Gateway"},
		},
		{
			name:        "401 with messages error-text",
			status:      http.StatusUnauthorized,
			body:        `{"message-count":"1","messages":[{"status":"4","error-text":"Invalid credentials"}]}`,
			wantContain: []string{"401", "Invalid credentials"},
		},
		{
			name:        "200 with zero messages",
			status:      http.StatusOK,
			body:        `{"message-count":"0","messages":[]}`,
			wantContain: []string{"no messages"},
		},
		{
			name:        "200 with empty JSON object",
			status:      http.StatusOK,
			body:        `{}`,
			wantContain: []string{"no messages"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: srv.URL}
			err := v.Send("+46700000000", "hi", false)
			if err == nil {
				t.Fatalf("Vonage answered %d %s and Send returned nil", tc.status, tc.body)
			}
			for _, want := range tc.wantContain {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			}
		})
	}

	t.Run("huge proxy error body is truncated in the returned error", func(t *testing.T) {
		big := "<html>" + strings.Repeat("A", 100*1024) + "</html>"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, big)
		}))
		defer srv.Close()

		v := &Vonage{APIKey: "k", APISecret: "s", FromNumber: "Shop", apiBase: srv.URL}
		err := v.Send("+46700000000", "hi", false)
		if err == nil {
			t.Fatal("expected error for 502 HTML page")
		}
		if len(err.Error()) > 600 {
			t.Fatalf("error length = %d, want <= 600 (body must be truncated to 512 bytes)", len(err.Error()))
		}
		if !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "<html>") {
			t.Errorf("error %q missing status or prefix", err.Error())
		}
	})
}

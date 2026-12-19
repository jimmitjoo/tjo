package email

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	apimail "github.com/ainsleyclark/go-mail"
)

// maxAPIErrorBody is how much of a provider's error body an APIError keeps:
// enough for the reason it gives, not a whole outage page.
const maxAPIErrorBody = 512

// APIError is a mail API answering a send with a status outside 2xx.
//
// sendgrid-go returns such an answer as a response with a nil error, so
// without this a revoked key, a rejected message, rate limiting and an outage
// were all reported as sent (#318). Retryable tells a caller, or a queue,
// whether trying again later can help.
type APIError struct {
	API        string        // the MAILER_API, e.g. "sendgrid"
	StatusCode int           // the HTTP status the provider answered
	Body       string        // the start of the provider's answer, cut to 512 bytes
	RetryAfter time.Duration // the provider's Retry-After, when it sent one in seconds
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("email: %s answered %d %s", e.API, e.StatusCode, http.StatusText(e.StatusCode))
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// Retryable reports whether the provider may accept the same mail later: on
// rate limiting (429) and on its own errors (5xx). Anything else, a bad key
// or a message it refuses, will be refused again.
func (e *APIError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// checkAPIResponse turns a provider's non-2xx answer into an *APIError.
func checkAPIResponse(api string, resp apimail.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return &APIError{
		API:        api,
		StatusCode: resp.StatusCode,
		Body:       cutBody(resp.Body),
		RetryAfter: retryAfter(resp.Headers),
	}
}

func cutBody(body string) string {
	body = strings.TrimSpace(body)
	if len(body) <= maxAPIErrorBody {
		return body
	}
	cut := body[:maxAPIErrorBody]
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "..."
}

func retryAfter(headers map[string][]string) time.Duration {
	v := http.Header(headers).Get("Retry-After")
	if v == "" {
		return 0
	}
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

package email

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// maxAPIErrorBody is how much of a provider's error body an APIError keeps:
// enough for the reason it gives, not a whole outage page.
const maxAPIErrorBody = 512

// ErrOutcomeUnknown is wrapped when an API request reached the provider
// (WroteRequest succeeded) but the answer did not come back (a timeout,
// cancelled context, or dropped connection), or when a 2xx response body could
// not be read or parsed to confirm acceptance. None of SendGrid, SparkPost, or
// Mailgun accept an idempotency key on send, so retrying blindly may send the
// same email twice.
var ErrOutcomeUnknown = errors.New("the provider's answer was lost, the message may have been sent")

// APIError is a mail API answering a send with a status outside 2xx, or a 2xx
// response that reports the recipient was rejected (such as SparkPost with
// total_accepted_recipients != 1).
//
// Any occurrence of the API key or recipient address in the provider's response
// body is replaced with [redacted] before truncating, so logging the error
// never leaks credentials or recipient addresses (#383).
type APIError struct {
	API        string        // the MAILER_API, e.g. "sendgrid"
	StatusCode int           // the HTTP status the provider answered
	Body       string        // the redacted start of the provider's answer, cut to 512 bytes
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
//
// Note that a 5xx response can still be ambiguous: a 502 or 504 from a proxy
// in front of the provider may arrive after the provider already accepted the
// mail, and none of the mail APIs take an idempotency key.
func (e *APIError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// newAPIError builds an *APIError from a provider response, redacting secrets
// and recipient addresses before truncating the body.
func newAPIError(api string, statusCode int, body []byte, headers http.Header, exactSecrets []string, caseInsensitiveSecrets ...string) *APIError {
	cleaned := redactBody(string(body), exactSecrets, caseInsensitiveSecrets)
	return &APIError{
		API:        api,
		StatusCode: statusCode,
		Body:       cutBody(cleaned),
		RetryAfter: retryAfter(headers),
	}
}

// redactBody replaces every occurrence of exactSecrets (API keys, encoded auth
// tokens) and caseInsensitiveSecrets (recipient addresses and display-name
// encodings) with "[redacted]", longest values first so composite forms (like
// RFC 5322 headers or encoded names) are matched before shorter substrings.
func redactBody(body string, exactSecrets, caseInsensitiveSecrets []string) string {
	out := body
	sortedExact := sortLongestFirst(exactSecrets)
	for _, s := range sortedExact {
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, "[redacted]")
	}
	sortedFold := sortLongestFirst(caseInsensitiveSecrets)
	for _, s := range sortedFold {
		if s == "" {
			continue
		}
		out = replaceAllFold(out, s, "[redacted]")
	}
	return out
}

func sortLongestFirst(in []string) []string {
	out := append([]string(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		return len(out[i]) > len(out[j])
	})
	return out
}

// replaceAllFold replaces every ASCII case-insensitive match of target in s
// with repl.
func replaceAllFold(s, target, repl string) string {
	if target == "" || len(s) < len(target) {
		return s
	}
	lowerS := strings.ToLower(s)
	lowerTarget := strings.ToLower(target)
	if len(lowerS) != len(s) {
		// Fall back to exact match if multi-byte case folding shifted byte offsets.
		return strings.ReplaceAll(s, target, repl)
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; ; {
		idx := strings.Index(lowerS[i:], lowerTarget)
		if idx < 0 {
			b.WriteString(s[i:])
			return b.String()
		}
		b.WriteString(s[i : i+idx])
		b.WriteString(repl)
		i += idx + len(lowerTarget)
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

func retryAfter(headers http.Header) time.Duration {
	v := headers.Get("Retry-After")
	if v == "" {
		return 0
	}
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// Package webhook provides inbound webhook verification, durable deduplication
// and background processing (#157), plus outbound signed webhook delivery (#158).
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// SignatureHeader is the default header carrying Tjo's signed webhook
	// timestamp and HMAC-SHA256 digest(s): "t=<unix>,v1=<hex>".
	SignatureHeader = "X-Tjo-Signature"

	// EventIDHeader is the default header carrying the stable delivery/event ID
	// for Tjo's native webhook scheme.
	EventIDHeader = "X-Tjo-Webhook-Id"

	// EventTypeHeader is the default header carrying the event type for Tjo's
	// native webhook scheme.
	EventTypeHeader = "X-Tjo-Event"

	// DefaultTimestampTolerance is the default replay window for signed
	// timestamps (5 minutes in either direction).
	DefaultTimestampTolerance = 5 * time.Minute
)

var (
	// ErrInvalidSignature is returned when a webhook signature header is
	// missing, malformed or does not match any active secret.
	ErrInvalidSignature = errors.New("webhook: invalid signature")

	// ErrTimestampOutOfRange is returned when a webhook timestamp falls outside
	// the configured tolerance window around now.
	ErrTimestampOutOfRange = errors.New("webhook: timestamp outside tolerance")

	// ErrMissingEventID is returned when a verified webhook carries no stable
	// provider event ID to deduplicate on.
	ErrMissingEventID = errors.New("webhook: missing provider event id")

	// ErrNoSigningSecret is returned when a verifier is constructed without
	// any non-empty signing secret.
	ErrNoSigningSecret = errors.New("webhook: at least one non-empty signing secret is required")
)

// VerifiedEvent carries the stable provider event ID and event type extracted
// after signature verification succeeds.
type VerifiedEvent struct {
	ID        string
	EventType string
}

// Verifier checks the authenticity of an inbound webhook request and returns
// its provider event ID and event type.
type Verifier interface {
	Verify(r *http.Request, body []byte, now time.Time) (VerifiedEvent, error)
}

// VerifierFunc adapts a plain function to Verifier for custom providers.
type VerifierFunc func(r *http.Request, body []byte, now time.Time) (VerifiedEvent, error)

func (f VerifierFunc) Verify(r *http.Request, body []byte, now time.Time) (VerifiedEvent, error) {
	return f(r, body, now)
}

// Sign computes Tjo's canonical SignatureHeader value ("t=<unix>,v1=<hex>")
// over "<id>.<unix>.<payload>" (Standard Webhooks style, binding the delivery
// ID, timestamp and raw body together). Both inbound verification and outbound
// delivery (#158) use this exact format.
func Sign(id string, payload []byte, secret string, now time.Time) string {
	ts := strconv.FormatInt(now.UTC().Unix(), 10)
	sig := computeIDTimestampHMAC(id, ts, payload, secret)
	return "t=" + ts + ",v1=" + sig
}

// SignMulti signs "<id>.<unix>.<payload>" with every non-empty secret for
// zero-downtime secret rotation.
func SignMulti(id string, payload []byte, now time.Time, secrets ...string) string {
	ts := strconv.FormatInt(now.UTC().Unix(), 10)
	parts := make([]string, 0, 1+len(secrets))
	parts = append(parts, "t="+ts)
	for _, s := range secrets {
		if s == "" {
			continue
		}
		parts = append(parts, "v1="+computeIDTimestampHMAC(id, ts, payload, s))
	}
	return strings.Join(parts, ",")
}

// SignStripe computes a Stripe-compatible "t=<unix>,v1=<hex>" signature over
// "<unix>.<payload>" (Stripe's wire format, where the event ID lives inside the
// signed JSON body).
func SignStripe(payload []byte, secret string, now time.Time) string {
	ts := strconv.FormatInt(now.UTC().Unix(), 10)
	sig := computeTimestampHMAC(ts, payload, secret)
	return "t=" + ts + ",v1=" + sig
}

func computeIDTimestampHMAC(id, ts string, payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(id))
	mac.Write([]byte("."))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func computeTimestampHMAC(ts string, payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature verifies Tjo's canonical "t=<unix>,v1=<hex>" signature over
// "<id>.<unix>.<payload>" against tolerance and one or more active secrets
// using constant-time HMAC comparison.
func VerifySignature(id string, payload []byte, header string, tolerance time.Duration, now time.Time, secrets ...string) error {
	if strings.TrimSpace(id) == "" {
		return ErrMissingEventID
	}
	return verifyHMACHeader(header, tolerance, now, secrets, func(ts, secret string) string {
		return computeIDTimestampHMAC(id, ts, payload, secret)
	})
}

func verifyHMACHeader(header string, tolerance time.Duration, now time.Time, secrets []string, compute func(ts, secret string) string) error {
	if header == "" {
		return ErrInvalidSignature
	}
	validSecrets := nonEmptyStrings(secrets)
	if len(validSecrets) == 0 {
		return ErrNoSigningSecret
	}

	tsStr, sigs, err := parseTimestampedSignature(header)
	if err != nil {
		return err
	}
	tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: invalid timestamp", ErrInvalidSignature)
	}

	if tolerance > 0 {
		diff := now.UTC().Sub(time.Unix(tsUnix, 0).UTC())
		if diff < -tolerance || diff > tolerance {
			return ErrTimestampOutOfRange
		}
	}

	for _, secret := range validSecrets {
		expectedBytes, err := hex.DecodeString(compute(tsStr, secret))
		if err != nil {
			continue
		}
		for _, candidate := range sigs {
			candBytes, err := hex.DecodeString(candidate)
			if err != nil {
				continue
			}
			if hmac.Equal(candBytes, expectedBytes) {
				return nil
			}
		}
	}
	return ErrInvalidSignature
}

func parseTimestampedSignature(header string) (string, []string, error) {
	var (
		ts   string
		sigs []string
	)
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "t":
			if ts == "" && v != "" {
				ts = v
			}
		case "v1":
			if v != "" {
				sigs = append(sigs, v)
			}
		}
	}
	if ts == "" || len(sigs) == 0 {
		return "", nil, ErrInvalidSignature
	}
	return ts, sigs, nil
}

func nonEmptyStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// HMACConfig configures an HMACVerifier.
type HMACConfig struct {
	Secrets    []string
	Header     string
	IDHeader   string
	TypeHeader string
	Tolerance  time.Duration
}

// HMACOption configures HMACVerifierWithOptions.
type HMACOption func(*HMACConfig)

// WithSignatureHeader overrides the signature header name (default X-Tjo-Signature).
func WithSignatureHeader(name string) HMACOption {
	return func(c *HMACConfig) {
		if name != "" {
			c.Header = name
		}
	}
}

// WithTimestampTolerance overrides the replay window (default 5 minutes).
// Pass 0 to disable timestamp checking.
func WithTimestampTolerance(d time.Duration) HMACOption {
	return func(c *HMACConfig) {
		if d >= 0 {
			c.Tolerance = d
		}
	}
}

// WithEventHeaders overrides the event ID and type headers (defaults
// X-Tjo-Webhook-Id and X-Tjo-Event; JSON fields "id" and "type"/"event" are
// used as fallback when headers are absent).
func WithEventHeaders(idHeader, typeHeader string) HMACOption {
	return func(c *HMACConfig) {
		if idHeader != "" {
			c.IDHeader = idHeader
		}
		if typeHeader != "" {
			c.TypeHeader = typeHeader
		}
	}
}

type hmacVerifier struct {
	cfg HMACConfig
}

// HMACVerifier returns a Verifier for Tjo's canonical HMAC-SHA256 signature
// scheme ("t=<unix>,v1=<hex>" over "<id>.<unix>.<raw_body>"). Because the event
// ID is part of the HMAC input, altering X-Tjo-Webhook-Id invalidates the
// signature. Multiple secrets may be supplied for zero-downtime key rotation.
func HMACVerifier(secrets ...string) Verifier {
	return HMACVerifierWithOptions(secrets)
}

// HMACVerifierWithOptions returns a customized HMAC-SHA256 Verifier.
func HMACVerifierWithOptions(secrets []string, opts ...HMACOption) Verifier {
	cfg := HMACConfig{
		Secrets:    nonEmptyStrings(secrets),
		Header:     SignatureHeader,
		IDHeader:   EventIDHeader,
		TypeHeader: EventTypeHeader,
		Tolerance:  DefaultTimestampTolerance,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &hmacVerifier{cfg: cfg}
}

func (v *hmacVerifier) Validate() error {
	if len(v.cfg.Secrets) == 0 {
		return ErrNoSigningSecret
	}
	return nil
}

func (v *hmacVerifier) Verify(r *http.Request, body []byte, now time.Time) (VerifiedEvent, error) {
	id := ""
	if v.cfg.IDHeader != "" {
		id = strings.TrimSpace(r.Header.Get(v.cfg.IDHeader))
	}
	jsonID, jsonType := extractJSONEventMeta(body)
	if id == "" {
		id = jsonID
	}
	if id == "" {
		return VerifiedEvent{}, ErrMissingEventID
	}
	if err := VerifySignature(id, body, r.Header.Get(v.cfg.Header), v.cfg.Tolerance, now, v.cfg.Secrets...); err != nil {
		return VerifiedEvent{}, err
	}
	evType := jsonType
	if evType == "" && v.cfg.TypeHeader != "" {
		evType = strings.TrimSpace(r.Header.Get(v.cfg.TypeHeader))
	}
	return VerifiedEvent{ID: id, EventType: evType}, nil
}

type stripeVerifier struct {
	secrets   []string
	tolerance time.Duration
}

// StripeVerifier returns a Verifier for Stripe webhooks ("Stripe-Signature"
// header with t=<unix>,v1=<hex> over "<unix>.<raw_body>", 5m tolerance, and
// "id"/"type" strictly read from the signed JSON body).
func StripeVerifier(secrets ...string) Verifier {
	return &stripeVerifier{
		secrets:   nonEmptyStrings(secrets),
		tolerance: DefaultTimestampTolerance,
	}
}

func (v *stripeVerifier) Validate() error {
	if len(v.secrets) == 0 {
		return ErrNoSigningSecret
	}
	return nil
}

func (v *stripeVerifier) Verify(r *http.Request, body []byte, now time.Time) (VerifiedEvent, error) {
	if err := verifyHMACHeader(r.Header.Get("Stripe-Signature"), v.tolerance, now, v.secrets, func(ts, secret string) string {
		return computeTimestampHMAC(ts, body, secret)
	}); err != nil {
		return VerifiedEvent{}, err
	}
	id, evType := extractJSONEventMeta(body)
	if id == "" {
		return VerifiedEvent{}, ErrMissingEventID
	}
	return VerifiedEvent{ID: id, EventType: evType}, nil
}

type githubVerifier struct {
	secrets []string
}

// GitHubVerifier returns a Verifier for GitHub webhooks ("X-Hub-Signature-256:
// sha256=<hex>"). Because GitHub signs only the raw body with no timestamp and
// X-GitHub-Delivery is unsigned, this verifier deduplicates on "sha256:" +
// sha256(body) so a captured delivery cannot be replayed by swapping headers
// (X-GitHub-Delivery remains preserved in the stored request headers).
func GitHubVerifier(secrets ...string) Verifier {
	return &githubVerifier{secrets: nonEmptyStrings(secrets)}
}

func (v *githubVerifier) Validate() error {
	if len(v.secrets) == 0 {
		return ErrNoSigningSecret
	}
	return nil
}

func (v *githubVerifier) Verify(r *http.Request, body []byte, _ time.Time) (VerifiedEvent, error) {
	if len(v.secrets) == 0 {
		return VerifiedEvent{}, ErrNoSigningSecret
	}
	hdr := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	hexSig, ok := strings.CutPrefix(hdr, "sha256=")
	if !ok || hexSig == "" {
		return VerifiedEvent{}, ErrInvalidSignature
	}
	candBytes, err := hex.DecodeString(hexSig)
	if err != nil {
		return VerifiedEvent{}, ErrInvalidSignature
	}
	matched := false
	for _, secret := range v.secrets {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		if hmac.Equal(candBytes, mac.Sum(nil)) {
			matched = true
			break
		}
	}
	if !matched {
		return VerifiedEvent{}, ErrInvalidSignature
	}
	sum := sha256.Sum256(body)
	return VerifiedEvent{
		ID:        "sha256:" + hex.EncodeToString(sum[:]),
		EventType: strings.TrimSpace(r.Header.Get("X-GitHub-Event")),
	}, nil
}

func extractJSONEventMeta(body []byte) (id, evType string) {
	var envelope struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		Event string `json:"event"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", ""
	}
	evType = envelope.Type
	if evType == "" {
		evType = envelope.Event
	}
	return strings.TrimSpace(envelope.ID), strings.TrimSpace(evType)
}

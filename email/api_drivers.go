package email

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptrace"
	netmail "net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// defaultAPITimeout bounds an API mail send (including uploading any
// attachments and reading the provider's response) when no MAILER_TIMEOUT or
// Mail.Timeout is configured.
const defaultAPITimeout = 10 * time.Second

// maxAPIResponseBytes caps how much of a provider's HTTP response body we read.
const maxAPIResponseBytes = 1 << 20

type apiAttachment struct {
	Filename string
	Bytes    []byte
	MIMEType string
}

type apiTransmission struct {
	From        string
	FromName    string
	To          string
	ToName      string
	Subject     string
	HTML        string
	PlainText   string
	Attachments []apiAttachment
}

func expectedURLForms(provider string) string {
	switch provider {
	case "sendgrid":
		return "https://api.sendgrid.com, https://api.eu.sendgrid.com, .../v3, or .../v3/mail/send"
	case "sparkpost":
		return "https://api.sparkpost.com, https://api.eu.sparkpost.com, .../api/v1, or .../api/v1/transmissions"
	case "mailgun":
		return "https://api.mailgun.net/v3, https://api.eu.mailgun.net/v3, or the base host without /v3"
	default:
		return "a valid https provider URL"
	}
}

// parseRecipient parses a single recipient address (bare or "Name <addr>"),
// rejecting empty values or group syntax so the bare address and display name
// can be sent in each provider's native fields and redacted independently.
func parseRecipient(raw string) (addr, name string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("email: recipient address is empty")
	}
	if isGroup(raw) {
		return "", "", fmt.Errorf("email: recipient must be a single address")
	}
	parsed, err := netmail.ParseAddress(raw)
	if err != nil {
		return "", "", fmt.Errorf("email: invalid recipient address: %w", err)
	}
	return parsed.Address, strings.TrimSpace(parsed.Name), nil
}

// recipientRedactValues returns every wire form of the recipient address and
// display name that a provider or proxy might echo back in an error body: bare
// address, display name, JSON-escaped and double-JSON-escaped forms (for & < >),
// RFC 2047 Q/B-encoded display name (used by Mailgun), and RFC 5322 header form.
func recipientRedactValues(rawTo, toAddr, toName string) []string {
	vals := []string{toAddr}
	addJSONForms := func(s string) {
		if b, err := json.Marshal(s); err == nil && len(b) >= 2 {
			esc := string(b[1 : len(b)-1])
			vals = append(vals, esc)
			if b2, err := json.Marshal(esc); err == nil && len(b2) >= 2 {
				vals = append(vals, string(b2[1:len(b2)-1]))
			}
		}
	}
	addJSONForms(toAddr)
	if toName != "" {
		vals = append(vals,
			toName,
			mime.QEncoding.Encode("utf-8", toName),
			mime.BEncoding.Encode("utf-8", toName),
			(&netmail.Address{Name: toName, Address: toAddr}).String(),
		)
		addJSONForms(toName)
		addJSONForms(mime.QEncoding.Encode("utf-8", toName))
	}
	if raw := strings.TrimSpace(rawTo); raw != "" {
		vals = append(vals, raw)
		addJSONForms(raw)
	}
	return vals
}

// normalizeAPIURL validates MAILER_URL and returns the full send endpoint URL
// for provider. Only https URLs (and http URLs pointing at a loopback host for
// tests) without userinfo, query parameters, or fragments are accepted, and
// only the documented base paths for each provider are allowed (#383, #385).
func normalizeAPIURL(provider, rawURL, domain string) (string, error) {
	switch provider {
	case "sendgrid", "sparkpost", "mailgun":
	default:
		return "", fmt.Errorf("API %s is not supported", provider)
	}
	forms := expectedURLForms(provider)
	if rawURL == "" {
		return "", fmt.Errorf("email: %s requires MAILER_URL (use %s)", provider, forms)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("email: invalid MAILER_URL for %s (use %s): %w", provider, forms, err)
	}
	if u.User != nil {
		return "", fmt.Errorf("email: MAILER_URL for %s must not contain userinfo (use %s)", provider, forms)
	}
	if u.Host == "" {
		return "", fmt.Errorf("email: MAILER_URL for %s must include a host (use %s)", provider, forms)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("email: MAILER_URL for %s must not include query parameters or a fragment (use %s)", provider, forms)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("email: MAILER_URL for %s must use https (http is allowed only for loopback test servers; use %s)", provider, forms)
		}
	default:
		return "", fmt.Errorf("email: MAILER_URL for %s must use https (use %s)", provider, forms)
	}

	origin := strings.ToLower(u.Scheme) + "://" + u.Host
	path := strings.TrimRight(u.Path, "/")

	switch provider {
	case "sendgrid":
		switch path {
		case "", "/v3", "/v3/mail/send":
			return origin + "/v3/mail/send", nil
		default:
			return "", fmt.Errorf("email: unsupported MAILER_URL path %q for sendgrid (use %s)", u.Path, forms)
		}
	case "sparkpost":
		switch path {
		case "", "/api/v1", "/api/v1/transmissions":
			return origin + "/api/v1/transmissions", nil
		default:
			return "", fmt.Errorf("email: unsupported MAILER_URL path %q for sparkpost (use %s)", u.Path, forms)
		}
	case "mailgun":
		if strings.TrimSpace(domain) == "" {
			return "", fmt.Errorf("email: mailgun requires MAIL_DOMAIN")
		}
		switch path {
		case "", "/v3":
			return origin + "/v3/" + url.PathEscape(domain) + "/messages", nil
		default:
			return "", fmt.Errorf("email: unsupported MAILER_URL path %q for mailgun (use %s)", u.Path, forms)
		}
	default:
		return "", fmt.Errorf("API %s is not supported", provider)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func readAPIAttachments(paths []string) ([]apiAttachment, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]apiAttachment, 0, len(paths))
	for _, p := range paths {
		content, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		filename := filepath.Base(p)
		mimeType := mime.TypeByExtension(filepath.Ext(filename))
		if mimeType == "" {
			mimeType = http.DetectContentType(content)
		} else if mediaType, _, err := mime.ParseMediaType(mimeType); err == nil {
			mimeType = mediaType
		}
		out = append(out, apiAttachment{
			Filename: filename,
			Bytes:    content,
			MIMEType: mimeType,
		})
	}
	return out, nil
}

// buildAPIRequest constructs the HTTP POST request for transport.
//
// Invariant: NEVER set an Idempotency-Key header on these requests. None of
// SendGrid, SparkPost, or Mailgun honors one on send, and setting it would
// enable httpclient's automatic POST retries and risk duplicate emails.
func buildAPIRequest(ctx context.Context, transport, endpoint, apiKey string, tx *apiTransmission) (*http.Request, error) {
	switch transport {
	case "sendgrid":
		return buildSendGridRequest(ctx, endpoint, apiKey, tx)
	case "sparkpost":
		return buildSparkPostRequest(ctx, endpoint, apiKey, tx)
	case "mailgun":
		return buildMailgunRequest(ctx, endpoint, apiKey, tx)
	default:
		return nil, fmt.Errorf("API %s is not supported", transport)
	}
}

func buildSendGridRequest(ctx context.Context, endpoint, apiKey string, tx *apiTransmission) (*http.Request, error) {
	type sgEmail struct {
		Email string `json:"email"`
		Name  string `json:"name,omitempty"`
	}
	type sgPersonalization struct {
		To []sgEmail `json:"to"`
	}
	type sgContent struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	type sgAttachment struct {
		Content     string `json:"content"`
		Type        string `json:"type,omitempty"`
		Filename    string `json:"filename"`
		Disposition string `json:"disposition"`
	}
	type sgPayload struct {
		Personalizations []sgPersonalization `json:"personalizations"`
		From             sgEmail             `json:"from"`
		Subject          string              `json:"subject"`
		Content          []sgContent         `json:"content"`
		Attachments      []sgAttachment      `json:"attachments,omitempty"`
	}

	// SendGrid v3 requires text/plain before text/html when both are present.
	var content []sgContent
	if tx.PlainText != "" {
		content = append(content, sgContent{Type: "text/plain", Value: tx.PlainText})
	}
	if tx.HTML != "" {
		content = append(content, sgContent{Type: "text/html", Value: tx.HTML})
	}

	var attachments []sgAttachment
	for _, a := range tx.Attachments {
		attachments = append(attachments, sgAttachment{
			Content:     base64.StdEncoding.EncodeToString(a.Bytes),
			Type:        a.MIMEType,
			Filename:    a.Filename,
			Disposition: "attachment",
		})
	}

	body, err := json.Marshal(sgPayload{
		Personalizations: []sgPersonalization{{To: []sgEmail{{Email: tx.To, Name: tx.ToName}}}},
		From:             sgEmail{Email: tx.From, Name: tx.FromName},
		Subject:          tx.Subject,
		Content:          content,
		Attachments:      attachments,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

func buildSparkPostRequest(ctx context.Context, endpoint, apiKey string, tx *apiTransmission) (*http.Request, error) {
	type spAddress struct {
		Email string `json:"email"`
		Name  string `json:"name,omitempty"`
	}
	type spRecipient struct {
		Address spAddress `json:"address"`
	}
	type spFrom struct {
		Email string `json:"email"`
		Name  string `json:"name,omitempty"`
	}
	type spAttachment struct {
		Type string `json:"type"`
		Name string `json:"name"`
		Data string `json:"data"`
	}
	type spContent struct {
		From        spFrom         `json:"from"`
		Subject     string         `json:"subject"`
		HTML        string         `json:"html,omitempty"`
		Text        string         `json:"text,omitempty"`
		Attachments []spAttachment `json:"attachments,omitempty"`
	}
	type spPayload struct {
		Recipients []spRecipient `json:"recipients"`
		Content    spContent     `json:"content"`
	}

	var attachments []spAttachment
	for _, a := range tx.Attachments {
		attachments = append(attachments, spAttachment{
			Type: a.MIMEType,
			Name: a.Filename,
			Data: base64.StdEncoding.EncodeToString(a.Bytes),
		})
	}

	body, err := json.Marshal(spPayload{
		Recipients: []spRecipient{{Address: spAddress{Email: tx.To, Name: tx.ToName}}},
		Content: spContent{
			From:        spFrom{Email: tx.From, Name: tx.FromName},
			Subject:     tx.Subject,
			HTML:        tx.HTML,
			Text:        tx.PlainText,
			Attachments: attachments,
		},
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// SparkPost expects the raw API key in Authorization without a Bearer prefix.
	req.Header.Set("Authorization", apiKey)
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

func buildMailgunRequest(ctx context.Context, endpoint, apiKey string, tx *apiTransmission) (*http.Request, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	// Mailgun takes From and To as RFC 5322 header values.
	fromHeader := (&netmail.Address{Name: tx.FromName, Address: tx.From}).String()
	toHeader := tx.To
	if tx.ToName != "" {
		toHeader = (&netmail.Address{Name: tx.ToName, Address: tx.To}).String()
	}
	fields := [][2]string{
		{"from", fromHeader},
		{"to", toHeader},
		{"subject", tx.Subject},
	}
	if tx.HTML != "" {
		fields = append(fields, [2]string{"html", tx.HTML})
	}
	if tx.PlainText != "" {
		fields = append(fields, [2]string{"text", tx.PlainText})
	}
	for _, kv := range fields {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return nil, err
		}
	}
	for _, a := range tx.Attachments {
		part, err := mw.CreateFormFile("attachment", a.Filename)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(a.Bytes); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("api", apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req, nil
}

// doAPIRequest executes req with client, wrapping post-write transport errors
// in ErrOutcomeUnknown and turning non-2xx (or SparkPost rejected-recipient)
// responses into redacted *APIError values.
func doAPIRequest(ctx context.Context, client *http.Client, transport, apiKey string, redactValues []string, req *http.Request) error {
	// WroteRequest runs on the transport's write goroutine.
	var wrote atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wrote.Store(true)
			}
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))

	resp, err := client.Do(req)
	if err != nil {
		if wrote.Load() {
			return fmt.Errorf("email: %s: %w: %w", transport, ErrOutcomeUnknown, err)
		}
		return fmt.Errorf("email: %s: %w", transport, err)
	}
	defer resp.Body.Close()

	exactSecrets := []string{apiKey}
	if transport == "mailgun" && apiKey != "" {
		exactSecrets = append(exactSecrets, base64.StdEncoding.EncodeToString([]byte("api:"+apiKey)))
	}

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if readErr != nil {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return fmt.Errorf("email: %s: %w: reading the answer: %w", transport, ErrOutcomeUnknown, readErr)
		}
		return newAPIError(transport, resp.StatusCode, body, resp.Header, exactSecrets, redactValues...)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newAPIError(transport, resp.StatusCode, body, resp.Header, exactSecrets, redactValues...)
	}

	if transport == "sparkpost" {
		// SparkPost can return 200 OK even when the recipient was rejected
		// (e.g. suppression list); check results.total_accepted_recipients.
		var spResp struct {
			Results struct {
				TotalAcceptedRecipients int `json:"total_accepted_recipients"`
				TotalRejectedRecipients int `json:"total_rejected_recipients"`
			} `json:"results"`
		}
		if err := json.Unmarshal(body, &spResp); err != nil {
			// Do not include raw 2xx body in the error.
			return fmt.Errorf("email: sparkpost: %w: unreadable answer: %w", ErrOutcomeUnknown, err)
		}
		if spResp.Results.TotalAcceptedRecipients != 1 || spResp.Results.TotalRejectedRecipients > 0 {
			return newAPIError("sparkpost", resp.StatusCode, body, resp.Header, exactSecrets, redactValues...)
		}
	}

	return nil
}

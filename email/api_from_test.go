package email

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	netmail "net/mail"
	"strings"
	"sync"
	"testing"
)

// apiCapture stands in for the mail APIs. The go-mail drivers post with
// http.DefaultClient (mailgun, sparkpost) or a client of their own with no
// transport (sendgrid), so both go through http.DefaultTransport, which the
// test replaces with this: every request is answered here and nothing
// leaves the machine. It records the sender each driver was given.
type apiCapture struct {
	mu         sync.Mutex
	hits       int
	from       string // mailgun's form field, a whole header value
	name, addr string // sendgrid's and sparkpost's JSON fields
}

func (c *apiCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hits++
	respond := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	switch {
	case strings.Contains(r.URL.Host, "mailgun"):
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if b := params["boundary"]; b != "" {
			mr := multipart.NewReader(r.Body, b)
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				if p.FormName() == "from" {
					v, _ := io.ReadAll(p)
					c.from = string(v)
				}
			}
		} else if err := r.ParseForm(); err == nil {
			c.from = r.PostForm.Get("from")
		}
		return respond(200, `{"id":"<1@example.com>","message":"Queued"}`)
	case strings.Contains(r.URL.Host, "sendgrid"):
		var body struct {
			From struct{ Email, Name string } `json:"from"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		c.name, c.addr = body.From.Name, body.From.Email
		return respond(202, "")
	default: // sparkpost, at APIUrl
		var body struct {
			Content struct {
				From struct{ Email, Name string } `json:"from"`
			} `json:"content"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		c.name, c.addr = body.Content.From.Name, body.Content.From.Email
		return respond(200, `{"results":{"total_rejected_recipients":0,"total_accepted_recipients":1,"id":"1"}}`)
	}
}

// The API path starts with withSender too, and each driver must be given
// the sender's name once. mailgun takes no name of its own, only the whole
// From value: since withSender reduces the From to its address, mailgun lost
// the name in MAIL_FROM_ADDRESS="Shop <shop@example.com>" that it had sent
// on main, and never had MAIL_FROM_NAME.
func TestTheAPIDriversSendTheSenderWithItsName(t *testing.T) {
	cases := []struct {
		name               string
		defFrom, defName   string
		msgFrom, msgName   string
		wantAddr, wantName string
	}{
		{name: "defaults", defFrom: "shop@example.com", defName: "Kopp och Honung", wantAddr: "shop@example.com", wantName: "Kopp och Honung"},
		{name: "MAIL_FROM_ADDRESS in name-addr form", defFrom: "Kopp och Honung <shop@example.com>", wantAddr: "shop@example.com", wantName: "Kopp och Honung"},
		{name: "the same and MAIL_FROM_NAME", defFrom: "Kopp och Honung <shop@example.com>", defName: "Kopp och Honung", wantAddr: "shop@example.com", wantName: "Kopp och Honung"},
		{name: "an explicit From and FromName", defFrom: "shop@example.com", defName: "Kopp och Honung", msgFrom: "orders@example.com", msgName: "Orders", wantAddr: "orders@example.com", wantName: "Orders"},
		{name: "a From in name-addr form", defFrom: "shop@example.com", defName: "Kopp och Honung", msgFrom: "Orders <orders@example.com>", wantAddr: "orders@example.com", wantName: "Orders"},
		{name: "a non-ASCII name", defFrom: "asa@example.com", defName: "Åsa Öberg", wantAddr: "asa@example.com", wantName: "Åsa Öberg"},
	}
	for _, driver := range []string{"mailgun", "sendgrid", "sparkpost"} {
		for _, tc := range cases {
			t.Run(driver+"/"+tc.name, func(t *testing.T) {
				capture := &apiCapture{}
				saved := http.DefaultTransport
				http.DefaultTransport = capture // nothing in this package runs in parallel
				defer func() { http.DefaultTransport = saved }()

				apiURL := map[string]string{
					"mailgun":   "https://api.mailgun.test/v3",
					"sendgrid":  "https://api.sendgrid.test",
					"sparkpost": "https://api.sparkpost.test",
				}[driver]
				m := &Mail{
					Templates: "./testdata/email", Domain: "example.com",
					From: tc.defFrom, FromName: tc.defName,
					API: driver, APIKey: "test-key", APIUrl: apiURL,
				}
				err := m.Send(Message{From: tc.msgFrom, FromName: tc.msgName, To: "customer@example.com", Subject: "Kvitto", HTML: "<p>Tack</p>", Text: "Tack"})
				if err != nil {
					t.Fatalf("Send: %v", err)
				}
				capture.mu.Lock()
				defer capture.mu.Unlock()
				if capture.hits != 1 {
					t.Fatalf("the API was called %d times, want 1", capture.hits)
				}
				name, addr := capture.name, capture.addr
				if driver == "mailgun" {
					a, err := netmail.ParseAddress(capture.from)
					if err != nil {
						t.Fatalf("mailgun was sent from=%q, not one address: %v", capture.from, err)
					}
					name, addr = a.Name, a.Address
				}
				if addr != tc.wantAddr || name != tc.wantName {
					t.Errorf("%s was sent From %q <%s> (mailgun from=%q), want %q <%s>", driver, name, addr, capture.from, tc.wantName, tc.wantAddr)
				}
			})
		}
	}
}

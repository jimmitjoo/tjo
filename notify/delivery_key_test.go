package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/tjotest"
)

type keyedHook struct{ URL string }

func (keyedHook) Channels(Recipient) []string { return []string{Webhook} }
func (h keyedHook) ToWebhook(context.Context, Recipient) (string, any) {
	return h.URL, map[string]any{"event": "x"}
}

// A job without an id (one built by hand, or by a queue that does not set
// it) must not send every such delivery the same key ":webhook": the
// receiver would drop all but the first as duplicates.
func TestAJobWithoutAnIDGetsAKeyOfItsOwn(t *testing.T) {
	app := tjotest.New(t)
	n := New(app.Tjo, WithAllowPrivateURLs())
	Register[keyedHook](n)
	var keys []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
	}))
	defer hook.Close()

	body, _ := json.Marshal(keyedHook{URL: hook.URL})
	recipient, _ := json.Marshal(Recipient{ID: "u1"})
	for i := 0; i < 2; i++ {
		job := &jobs.Job{Payload: map[string]interface{}{
			"channel": Webhook, "type": typeName(keyedHook{}),
			"notification": string(body), "recipient": string(recipient),
		}}
		if err := n.deliverJob(context.Background(), job); err != nil {
			t.Fatal(err)
		}
	}
	if len(keys) != 2 || keys[0] == keys[1] || keys[0] == ":"+Webhook || keys[0] == "" {
		t.Errorf("keys of two jobs without ids = %q, want two different keys", keys)
	}
}

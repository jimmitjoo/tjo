package payments_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/payments"
)

// Only a session Klarna reports as incomplete proves that no order was
// placed with it. Any other status (complete, one Klarna does not
// document, or none) is an order that may exist: the driver says it cannot
// tell, never that the session is still open to pay.
func TestKlarnaASessionStatusOtherThanIncompleteIsNotNothingPlaced(t *testing.T) {
	for _, status := range []string{"incomplete", "complete", "", "expired", "something_new"} {
		t.Run("status="+status, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"status": status})
			}))
			defer api.Close()
			d, err := payments.NewKlarnaDriver("u", "p", payments.WithKlarnaBaseURL(api.URL), payments.WithKlarnaHTTPClient(&http.Client{}))
			if err != nil {
				t.Fatal(err)
			}
			pi, err := d.FetchIntentState(context.Background(), &payments.Intent{Provider: "klarna", ProviderID: "sess_1", Status: payments.StatusRequiresAction})
			if status == "incomplete" {
				if err != nil || pi.Status != payments.StatusRequiresAction {
					t.Fatalf("an incomplete session: %+v, %v, want requires_action", pi, err)
				}
				return
			}
			if !errors.Is(err, payments.ErrInvalidState) {
				t.Fatalf("a session %q: %+v, %v, want ErrInvalidState (an order may have been placed)", status, pi, err)
			}
		})
	}
}

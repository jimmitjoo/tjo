package httpheader_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/jimmitjoo/tjo/internal/httpheader"
)

func TestAddVary(t *testing.T) {
	h := make(http.Header)
	httpheader.AddVary(h, "X-Inertia")
	httpheader.AddVary(h, "x-inertia")
	if got := h.Values("Vary"); !slices.Equal(got, []string{"X-Inertia"}) {
		t.Fatalf("Vary = %v, want [X-Inertia]", got)
	}

	h.Set("Vary", "Accept-Encoding, X-Inertia")
	httpheader.AddVary(h, "X-Inertia")
	httpheader.AddVary(h, "HX-Request")
	if got := h.Values("Vary"); !slices.Equal(got, []string{"Accept-Encoding, X-Inertia", "HX-Request"}) {
		t.Fatalf("Vary = %v, want preserved existing values plus HX-Request", got)
	}
}

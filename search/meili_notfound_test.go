package search

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Any 404 was read as Meilisearch's index_not_found. A 404 from something
// else (a wrong base path in MEILISEARCH_URL, a proxy, an ingress without the
// route) made Delete and DeleteIndex report success for documents that were
// still searchable, Search return no hits instead of an error, and Index
// take the failed settings read for an empty list (#379).
func TestAForeign404IsAnError(t *testing.T) {
	page := "<html><body>404 page not found" + strings.Repeat(" padding", 100_000) + "</body></html>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, page)
	}))
	defer srv.Close()
	m, err := NewMeilisearch(srv.URL+"/meili-typo", "key")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	for name, call := range map[string]func() error{
		"Delete":      func() error { return m.Delete(ctx, "products", "42") },
		"DeleteIndex": func() error { return m.DeleteIndex(ctx, "products") },
		"Search": func() error {
			_, err := m.Search(ctx, "products", Query{Text: "shoe"})
			return err
		},
		"Index": func() error {
			return m.Index(ctx, "products", Document{ID: "1", Attributes: map[string]string{"color": "red"}})
		},
	} {
		err := call()
		if err == nil {
			t.Errorf("%s returned nil for a 404 that is not Meilisearch's index_not_found", name)
			continue
		}
		// Now that it is reported, it must not carry the whole page.
		if n := len(err.Error()); n > 1024 {
			t.Errorf("%s: the error is %d bytes; a body that is not Meilisearch's is cut", name, n)
		}
	}
}

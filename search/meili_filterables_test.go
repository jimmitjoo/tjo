package search

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// filterableServer keeps one index's filterable-attributes setting the way
// Meilisearch does: GET returns the list as it was set, objects included,
// and PUT replaces the whole list. Every write is a task that has succeeded
// by the time anyone asks. A search answers invalid_search_filter while
// unfilterable is set.
type filterableServer struct {
	mu           sync.Mutex
	setting      []json.RawMessage
	puts         int
	gets         int
	unfilterable bool
}

func (f *filterableServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/settings/filterable-attributes") && r.Method == http.MethodGet:
		f.gets++
		if f.setting == nil {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		_ = json.NewEncoder(w).Encode(f.setting)
	case strings.HasSuffix(r.URL.Path, "/settings/filterable-attributes") && r.Method == http.MethodPut:
		f.puts++
		var list []json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&list)
		f.setting = list
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"taskUid":2}`)
	case strings.HasSuffix(r.URL.Path, "/search"):
		if f.unfilterable {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"Attribute attributes.size is not filterable","code":"invalid_search_filter"}`)
			return
		}
		_, _ = io.WriteString(w, `{"hits":[],"estimatedTotalHits":0}`)
	case strings.HasSuffix(r.URL.Path, "/documents"):
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"taskUid":1}`)
	case strings.HasPrefix(r.URL.Path, "/tasks/"):
		_, _ = io.WriteString(w, `{"uid":1,"status":"succeeded"}`)
	default:
		http.NotFound(w, r)
	}
}

// entries returns the setting as compact JSON strings, in order.
func (f *filterableServer) entries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.setting))
	for i, e := range f.setting {
		var v any
		_ = json.Unmarshal(e, &v)
		b, _ := json.Marshal(v)
		out[i] = string(b)
	}
	return out
}

func (f *filterableServer) set(t *testing.T, raw string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := json.Unmarshal([]byte(raw), &f.setting); err != nil {
		t.Fatal(err)
	}
}

func indexWith(t *testing.T, m *Meilisearch, id string, attrs map[string]string) {
	t.Helper()
	if err := m.Index(context.Background(), "products", Document{ID: id, Attributes: attrs}); err != nil {
		t.Fatalf("Index %s: %v", id, err)
	}
}

func containsAll(have []string, want ...string) bool {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}

// Each instance read the setting once and then PUT what it knew plus what
// was new. Meilisearch replaces the list on PUT, so the instance that wrote
// last removed what another had added, and a filter on that attribute found
// nothing, without an error (#378).
func TestFilterablesAddedByAnotherInstanceSurvive(t *testing.T) {
	srv := &filterableServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	a, _ := NewMeilisearch(ts.URL, "")
	b, _ := NewMeilisearch(ts.URL, "")

	indexWith(t, a, "1", map[string]string{"color": "red"})
	indexWith(t, b, "2", map[string]string{"color": "blue"})
	indexWith(t, b, "3", map[string]string{"size": "L"})
	indexWith(t, a, "4", map[string]string{"brand": "acme"})

	got := srv.entries()
	if !containsAll(got, `"attributes.brand"`, `"attributes.color"`, `"attributes.size"`) || len(got) != 3 {
		t.Errorf("setting = %v, want brand, color and size once each", got)
	}
}

// Since Meilisearch v1.14 an entry may be an object rule. Decoding the
// setting into []string failed, so once anyone set one, every Index with an
// attribute failed. Entries this package did not write (object rules, and
// attributes outside "attributes.") are kept as they are and where they are.
func TestFilterableEntriesThisPackageDidNotWriteAreKept(t *testing.T) {
	srv := &filterableServer{}
	srv.set(t, `["title",{"attributePatterns":["attributes.size"],"features":{"facetSearch":false,"filter":{"equality":true,"comparison":false}}},"attributes.color"]`)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	m, _ := NewMeilisearch(ts.URL, "")

	indexWith(t, m, "1", map[string]string{"brand": "acme"})

	got := srv.entries()
	want := []string{
		`"title"`,
		`{"attributePatterns":["attributes.size"],"features":{"facetSearch":false,"filter":{"comparison":false,"equality":true}}}`,
		`"attributes.color"`,
		`"attributes.brand"`,
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("setting =\n  %v\nwant\n  %v", got, want)
	}
}

// An attribute a rule already covers, by name or by a pattern, is not added
// again: the rule someone set for it (equality only, say) stays the one that
// applies.
func TestAnAttributeARuleCoversIsNotAddedAgain(t *testing.T) {
	srv := &filterableServer{}
	srv.set(t, `[{"attributePatterns":["attributes.size"],"features":{"filter":{"equality":true}}},"attributes.c*"]`)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	m, _ := NewMeilisearch(ts.URL, "")

	indexWith(t, m, "1", map[string]string{"size": "L", "color": "red", "category": "shoes"})
	if srv.puts != 0 {
		t.Errorf("%d PUTs for attributes the setting already covers, want 0: %v", srv.puts, srv.entries())
	}
	indexWith(t, m, "2", map[string]string{"size": "M"})
	if srv.gets != 1 {
		t.Errorf("%d GETs, want 1: covered attributes are remembered", srv.gets)
	}
}

// A search that answers invalid_search_filter means the setting no longer
// has an attribute this instance thought it had (someone removed it). The
// next Index reads the setting again and puts it back.
func TestAnUnfilterableSearchMakesTheNextIndexLookAgain(t *testing.T) {
	srv := &filterableServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	m, _ := NewMeilisearch(ts.URL, "")
	ctx := context.Background()

	indexWith(t, m, "1", map[string]string{"size": "L"})
	srv.set(t, `[]`) // removed by someone else
	srv.mu.Lock()
	srv.unfilterable = true
	srv.mu.Unlock()

	if _, err := m.Search(ctx, "products", Query{Filters: map[string][]string{"size": {"L"}}}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	srv.mu.Lock()
	srv.unfilterable = false
	srv.mu.Unlock()

	indexWith(t, m, "2", map[string]string{"size": "M"})
	if got := srv.entries(); !containsAll(got, `"attributes.size"`) {
		t.Errorf("setting = %v after an unfilterable search and a new Index, want attributes.size back", got)
	}
}

package htmx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestHeaders(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if IsRequest(r) || IsBoosted(r) || IsHistoryRestore(r) {
		t.Fatal("a plain request reads as htmx's")
	}
	r.Header.Set("HX-Request", "true")
	r.Header.Set("HX-Boosted", "true")
	r.Header.Set("HX-History-Restore-Request", "true")
	r.Header.Set("HX-Target", "rows")
	r.Header.Set("HX-Trigger", "search")
	r.Header.Set("HX-Trigger-Name", "q")
	r.Header.Set("HX-Current-URL", "https://shop.example/contacts")
	if !IsRequest(r) || !IsBoosted(r) || !IsHistoryRestore(r) {
		t.Error("htmx's headers are not read")
	}
	if Target(r) != "rows" || TriggerID(r) != "search" || TriggerName(r) != "q" || CurrentURL(r) != "https://shop.example/contacts" {
		t.Errorf("target %q, trigger %q/%q, url %q", Target(r), TriggerID(r), TriggerName(r), CurrentURL(r))
	}
	r.Header.Set("HX-Request", "1")
	if IsRequest(r) {
		t.Error(`HX-Request "1" read as htmx's: htmx sends "true"`)
	}
}

func TestResponseHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	for _, err := range []error{
		Redirect(w, "/login"),
		Location(w, "/contacts"),
		PushURL(w, "/contacts?page=2"),
		ReplaceURL(w, "false"),
		Retarget(w, "#errors"),
		Reswap(w, "outerHTML"),
		Reselect(w, "#rows"),
		Trigger(w, map[string]any{"saved": map[string]int{"id": 7}, "closeModal": nil}),
		TriggerAfterSwap(w, map[string]any{"focus": "q"}),
		TriggerAfterSettle(w, map[string]any{"done": true}),
		Trigger(httptest.NewRecorder(), nil),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	Refresh(w)
	want := map[string]string{
		"HX-Redirect":             "/login",
		"HX-Location":             "/contacts",
		"HX-Push-Url":             "/contacts?page=2",
		"HX-Replace-Url":          "false",
		"HX-Retarget":             "#errors",
		"HX-Reswap":               "outerHTML",
		"HX-Reselect":             "#rows",
		"HX-Trigger":              `{"closeModal":null,"saved":{"id":7}}`,
		"HX-Trigger-After-Swap":   `{"focus":"q"}`,
		"HX-Trigger-After-Settle": `{"done":true}`,
		"HX-Refresh":              "true",
	}
	for name, v := range want {
		if got := w.Header().Get(name); got != v {
			t.Errorf("%s = %q, want %q", name, got, v)
		}
	}
}

// A value with a line break would be dropped by net/http without a word,
// or split the header: it is refused.
func TestResponseHeadersRefuseLineBreaks(t *testing.T) {
	w := httptest.NewRecorder()
	for name, err := range map[string]error{
		"Redirect": Redirect(w, "/a\r\nSet-Cookie: x=1"),
		"PushURL":  PushURL(w, "/a\n"),
		"Retarget": Retarget(w, "#a\x00"),
		"Trigger":  Trigger(w, map[string]any{"a\nb": nil}),
	} {
		if name == "Trigger" {
			// JSON escapes the line break: the header is safe as it is.
			if err != nil || w.Header().Get("HX-Trigger") != `{"a\nb":null}` {
				t.Errorf("Trigger with an escaped line break: %v, %q", err, w.Header().Get("HX-Trigger"))
			}
			continue
		}
		if !errors.Is(err, ErrBadHeaderValue) {
			t.Errorf("%s with a line break: %v, want ErrBadHeaderValue", name, err)
		}
	}
	if w.Header().Get("HX-Redirect") != "" || w.Header().Get("HX-Push-Url") != "" {
		t.Error("a refused value was set")
	}
}

func TestVaryIsAddedOnce(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Add("Vary", "Accept-Encoding")
	Vary(w)
	Vary(w)
	w.Header().Add("Vary", "Cookie, hx-request")
	Vary(w)
	if got := w.Header().Values("Vary"); len(got) != 3 || got[1] != "HX-Request" {
		t.Errorf("Vary %q, want HX-Request added once", got)
	}
}

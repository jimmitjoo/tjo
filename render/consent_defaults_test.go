package render

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// A layout that shows gdpr's cookie banner renders where the banner is not
// mounted, such as in a handler's test, and shows no banner there; where it
// is mounted, its RequestFuncs answer.
func TestTheConsentBannerFuncsDefaultToNoBanner(t *testing.T) {
	views := fstest.MapFS{"page.html": {Data: []byte(
		`{{if not consentAsked}}BANNER {{range consentPurposes}}{{.}} {{end}}{{consentReturnTo}}{{end}}page`)}}
	page := func(g *Render) string {
		rec := httptest.NewRecorder()
		if err := g.Page(rec, httptest.NewRequest("GET", "/x?y=1", nil), "page", nil); err != nil {
			t.Fatal(err)
		}
		return rec.Body.String()
	}
	if got := page(&Render{Views: views}); got != "page" {
		t.Errorf("without the banner mounted: %q", got)
	}
	mounted := &Render{Views: views, RequestFuncs: map[string]func(*http.Request) any{
		"consentAsked":    func(*http.Request) any { return func() bool { return false } },
		"consentPurposes": func(*http.Request) any { return func() []string { return []string{"analytics"} } },
		"consentReturnTo": func(r *http.Request) any { return func() string { return r.URL.RequestURI() } },
	}}
	if got := page(mounted); !strings.HasPrefix(got, "BANNER analytics /x?y=1") {
		t.Errorf("with the banner mounted: %q", got)
	}
}

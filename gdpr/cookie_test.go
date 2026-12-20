package gdpr_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

var cookieSecret = []byte("0123456789abcdef0123456789abcdef")

func newCookieConsent(t *testing.T, version int, mutate ...func(*gdpr.CookieConfig)) *gdpr.CookieConsent {
	t.Helper()
	cfg := gdpr.CookieConfig{Purposes: []string{"analytics", "marketing"}, Version: version, Secret: cookieSecret}
	for _, m := range mutate {
		m(&cfg)
	}
	cc, err := gdpr.NewCookieConsent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return cc
}

// answer posts the banner's form and returns the response.
func answer(t *testing.T, cc *gdpr.CookieConsent, form url.Values) *http.Response {
	t.Helper()
	r := httptest.NewRequest("POST", "/consent", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	cc.Handler().ServeHTTP(rec, r)
	return rec.Result()
}

// state runs a request with the cookies through the middleware and reports
// what a handler would see.
func state(cc *gdpr.CookieConsent, cookies []*http.Cookie) (asked bool, allowed map[string]bool) {
	allowed = map[string]bool{}
	h := cc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = gdpr.Asked(r.Context())
		for _, p := range []string{"analytics", "marketing", "unknown"} {
			allowed[p] = gdpr.Allowed(r.Context(), p)
		}
	}))
	r := httptest.NewRequest("GET", "/", nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	h.ServeHTTP(httptest.NewRecorder(), r)
	return asked, allowed
}

// A visitor who has not answered is asked, and nothing is allowed; their
// answer is a signed cookie that the next request reads.
func TestCookieConsentRemembersTheAnswer(t *testing.T) {
	cc := newCookieConsent(t, 1)
	if asked, allowed := state(cc, nil); asked || allowed["analytics"] {
		t.Fatalf("before answering: asked=%v allowed=%v", asked, allowed)
	}

	for _, c := range []struct {
		form url.Values
		want map[string]bool
	}{
		{url.Values{"choice": {"all"}}, map[string]bool{"analytics": true, "marketing": true}},
		{url.Values{"choice": {"none"}}, map[string]bool{}},
		{url.Values{"choice": {"custom"}, "purpose": {"analytics", "unknown"}}, map[string]bool{"analytics": true}},
	} {
		res := answer(t, cc, c.form)
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("%v: status %d", c.form, res.StatusCode)
		}
		var cookie *http.Cookie
		for _, k := range res.Cookies() {
			if k.Name == "tjo_consent" {
				cookie = k
			}
		}
		if cookie == nil || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.MaxAge <= 0 {
			t.Fatalf("%v: cookie %+v", c.form, cookie)
		}
		asked, allowed := state(cc, []*http.Cookie{cookie})
		if !asked {
			t.Errorf("%v: still asked after answering", c.form)
		}
		for _, p := range []string{"analytics", "marketing", "unknown"} {
			if allowed[p] != c.want[p] {
				t.Errorf("%v: Allowed(%s) = %v, want %v", c.form, p, allowed[p], c.want[p])
			}
		}
	}
}

// A cookie that was changed, signed with another secret, or answered an
// older version of the terms counts as no answer: the visitor is asked
// again and nothing is allowed.
func TestCookieConsentAsksAgain(t *testing.T) {
	cc := newCookieConsent(t, 1)
	res := answer(t, cc, url.Values{"choice": {"all"}})
	var good *http.Cookie
	for _, k := range res.Cookies() {
		good = k
	}

	tampered := *good
	tampered.Value = strings.Replace(good.Value, ".", "x.", 1)
	other := newCookieConsent(t, 1, func(c *gdpr.CookieConfig) { c.Secret = []byte("another secret of at least 32 bytes!") })
	newer := newCookieConsent(t, 2)

	for name, c := range map[string]struct {
		cc     *gdpr.CookieConsent
		cookie *http.Cookie
	}{
		"tampered":      {cc, &tampered},
		"other secret":  {other, good},
		"older version": {newer, good},
		"garbage":       {cc, &http.Cookie{Name: "tjo_consent", Value: "not a cookie"}},
	} {
		if asked, allowed := state(c.cc, []*http.Cookie{c.cookie}); asked || allowed["analytics"] {
			t.Errorf("%s: asked=%v allowed=%v; want asked again, nothing allowed", name, asked, allowed)
		}
	}

	expired := newCookieConsent(t, 1, func(c *gdpr.CookieConfig) {
		c.MaxAge = time.Hour
		c.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	})
	if asked, _ := state(expired, []*http.Cookie{good}); asked {
		t.Error("an answer older than MaxAge still counts")
	}
}

// The answer returns the visitor to the page they were on, and only to a
// page of this site.
func TestCookieConsentReturnsOnlyToThisSite(t *testing.T) {
	cc := newCookieConsent(t, 1)
	for target, want := range map[string]string{
		"/shop?page=2":          "/shop?page=2",
		"":                      "/",
		"//evil.example/":       "/",
		"///evil.example/":      "/",
		"/\\evil.example/":      "/",
		"https://evil.example/": "/",
		"/ok\\x":                "/",
		"javascript:alert(1)":   "/",
		"/\t/evil.example":      "/",
		"shop":                  "/",
	} {
		res := answer(t, cc, url.Values{"choice": {"all"}, "return_to": {target}})
		if got := res.Header.Get("Location"); got != want {
			t.Errorf("return_to %q: Location %q, want %q", target, got, want)
		}
	}
}

// The banner's form is a POST, and an unknown choice is a bad request.
func TestCookieConsentRefusesWhatIsNotAnAnswer(t *testing.T) {
	cc := newCookieConsent(t, 1)
	rec := httptest.NewRecorder()
	cc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/consent", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", rec.Code)
	}
	if res := answer(t, cc, url.Values{"choice": {"maybe"}}); res.StatusCode != http.StatusBadRequest || len(res.Cookies()) != 0 {
		t.Errorf("an unknown choice: %d, cookies %v", res.StatusCode, res.Cookies())
	}
}

func TestNewCookieConsentRefusesABadConfig(t *testing.T) {
	for name, cfg := range map[string]gdpr.CookieConfig{
		"short secret":  {Purposes: []string{"analytics"}, Version: 1, Secret: []byte("short")},
		"bad purpose":   {Purposes: []string{"Analytics Cookies"}, Version: 1, Secret: cookieSecret},
		"twice":         {Purposes: []string{"analytics", "analytics"}, Version: 1, Secret: cookieSecret},
		"zero version":  {Purposes: []string{"analytics"}, Secret: cookieSecret},
		"subject alone": {Purposes: []string{"analytics"}, Version: 1, Secret: cookieSecret, Subject: func(*http.Request) string { return "7" }},
	} {
		if _, err := gdpr.NewCookieConsent(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// With no optional purpose there is nothing to ask: the banner is not
// shown, and nothing is allowed. A new project starts so, and its banner
// appears once the application adds a purpose (#175).
func TestCookieConsentWithNoPurposeAsksNothing(t *testing.T) {
	cc, err := gdpr.NewCookieConsent(gdpr.CookieConfig{Version: 1, Secret: cookieSecret})
	if err != nil {
		t.Fatal(err)
	}
	var asked, allowed, shown bool
	cc.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked = gdpr.Asked(r.Context())
		allowed = gdpr.Allowed(r.Context(), "analytics")
		shown = !cc.RequestFuncs()["consentAsked"](r).(func() bool)()
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if !asked || allowed || shown {
		t.Errorf("asked %v, allowed %v, banner shown %v; want asked, nothing allowed, no banner", asked, allowed, shown)
	}
}

// Outside the middleware nothing is allowed.
func TestAllowedOutsideTheMiddleware(t *testing.T) {
	if gdpr.Allowed(context.Background(), "analytics") || gdpr.Asked(context.Background()) {
		t.Error("a context without an answer allows something")
	}
}

// A signed-in visitor's answer is also kept in Consents, as proof; a
// visitor who is not signed in has only the cookie.
func TestCookieConsentRecordsASignedInVisitor(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		consents, err := gdpr.NewConsents(e.Open(t), dialects[e.Kind])
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if err := consents.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		cc := newCookieConsent(t, 3, func(c *gdpr.CookieConfig) {
			c.Consents = consents
			c.Subject = func(r *http.Request) string { return r.Header.Get("X-User") }
		})
		post := func(user string, form url.Values) {
			r := httptest.NewRequest("POST", "/consent", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("X-User", user)
			rec := httptest.NewRecorder()
			cc.Handler().ServeHTTP(rec, r)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("status %d", rec.Code)
			}
		}
		post("7", url.Values{"choice": {"custom"}, "purpose": {"marketing"}})
		post("", url.Values{"choice": {"all"}})

		for purpose, want := range map[string]bool{"analytics": false, "marketing": true} {
			c, ok, err := consents.Current(ctx, "7", purpose)
			if err != nil || !ok || c.Granted != want || c.Version != 3 || c.Source != "cookie_banner" {
				t.Errorf("%s: %+v, %v, %v", purpose, c, ok, err)
			}
		}
		if h, _ := consents.History(ctx, ""); len(h) != 0 {
			t.Errorf("a visitor who is not signed in was recorded: %+v", h)
		}
	})
}

// The banner's template functions read the request's answer.
func TestCookieConsentTemplateFuncs(t *testing.T) {
	cc := newCookieConsent(t, 1)
	funcs := cc.RequestFuncs()
	var good *http.Cookie
	for _, k := range answer(t, cc, url.Values{"choice": {"none"}}).Cookies() {
		good = k
	}
	for _, c := range []struct {
		cookies []*http.Cookie
		asked   bool
	}{{nil, false}, {[]*http.Cookie{good}, true}} {
		h := cc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := funcs["consentAsked"](r).(func() bool)(); got != c.asked {
				t.Errorf("consentAsked = %v, want %v", got, c.asked)
			}
			if got := funcs["consentPurposes"](r).(func() []string)(); strings.Join(got, ",") != "analytics,marketing" {
				t.Errorf("consentPurposes = %v", got)
			}
			if got := funcs["consentReturnTo"](r).(func() string)(); got != "/shop?page=2" {
				t.Errorf("consentReturnTo = %q", got)
			}
		}))
		r := httptest.NewRequest("GET", "/shop?page=2", nil)
		for _, k := range c.cookies {
			r.AddCookie(k)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
}

// A purpose the application no longer asks about is not allowed, even by
// an answer that allowed it.
func TestCookieConsentAllowsOnlyWhatItAsksAbout(t *testing.T) {
	var all *http.Cookie
	for _, k := range answer(t, newCookieConsent(t, 1), url.Values{"choice": {"all"}}).Cookies() {
		all = k
	}
	fewer := newCookieConsent(t, 1, func(c *gdpr.CookieConfig) { c.Purposes = []string{"analytics"} })
	if asked, allowed := state(fewer, []*http.Cookie{all}); !asked || !allowed["analytics"] || allowed["marketing"] {
		t.Errorf("asked=%v allowed=%v; want analytics only", asked, allowed)
	}
}

// Insecure drops Secure from the cookie, for development over plain HTTP,
// where a browser that does not count the host as secure would drop it.
func TestCookieConsentInsecureForPlainHTTP(t *testing.T) {
	cc := newCookieConsent(t, 1, func(c *gdpr.CookieConfig) { c.Insecure = true })
	cookies := answer(t, cc, url.Values{"choice": {"all"}}).Cookies()
	if len(cookies) != 1 || cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("cookies %+v; want one HttpOnly cookie without Secure", cookies)
	}
}

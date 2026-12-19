package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/authz"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/internal/csphtml"
	"golang.org/x/text/language"
)

// The dashboard's metric cards. None of these touch a database: a card's
// Value is the application's, and what is tested here is what the panel
// does around it (who sees it, how long the page waits, what is cached,
// what is shown when it fails). The shop starter's tests run real counts on
// the four databases.

// metricsPanel is a panel with articles, authors and a page, and metrics.
func metricsPanel(t *testing.T, authorizer Authorizer, metrics ...Metric) *Panel {
	t.Helper()
	panel := New(Config{Authorizer: authorizer, Title: "Test Admin"})
	panel.Register(
		Resource{Model: Article{}, Table: "articles", Filters: []Filter{{Field: "published"}, {Field: "title"}, {Field: "views"}}},
		Resource{Model: Author{}, Table: "authors"},
	)
	panel.AddPage(Page{Path: "hello", Title: "Hello", Body: func(Context) (Content, error) { return "hi", nil }})
	panel.AddMetric(metrics...)
	return panel
}

func metricsHandler(t *testing.T, authorizer Authorizer, metrics ...Metric) (*Panel, http.Handler) {
	t.Helper()
	panel := metricsPanel(t, authorizer, metrics...)
	if err := panel.Err(); err != nil {
		t.Fatal(err)
	}
	return panel, panel.Handler("/admin")
}

// getAs is a GET by the user named in the X-User header, which byUser reads.
func getAs(t *testing.T, h http.Handler, user, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("X-User", user)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// byUser authorizes by the X-User header: rules[user] refuses the queries
// it returns true for, and anybody without rules is anonymous.
func byUser(rules map[string]func(q Query) bool) Authorizer {
	return AuthorizerFunc(func(ctx Context, q Query) error {
		refuse, ok := rules[ctx.Request.Header.Get("X-User")]
		if !ok {
			return ErrUnauthenticated
		}
		if refuse != nil && refuse(q) {
			return ErrForbidden
		}
		return nil
	})
}

var metricCardHTML = regexp.MustCompile(`(?s)<section class="metric">.*?</section>`)

// cards are the dashboard's metric cards, by their label, each its HTML.
func cards(body string) map[string]string {
	out := map[string]string{}
	label := regexp.MustCompile(`(?s)<h3>(?:<a href="[^"]*">)?(.*?)(?:</a>)?</h3>`)
	for _, card := range metricCardHTML.FindAllString(body, -1) {
		if m := label.FindStringSubmatch(card); m != nil {
			out[m[1]] = card
		}
	}
	return out
}

func constant(v string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return v, nil }
}

// counting is a Value that returns v and counts its calls.
func counting(calls *atomic.Int32, v string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		calls.Add(1)
		return v, nil
	}
}

func TestTheDashboardShowsTheMetricCards(t *testing.T) {
	_, h := metricsHandler(t, AllowAll,
		Metric{Name: "articles", Label: "Articles", Resource: "articles", Value: constant("42")},
		Metric{Name: "authors", Resource: "authors", Value: constant("7 <b>")},
	)
	rec := get(t, h, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<div class="metrics">`) {
		t.Fatalf("no metrics grid on the dashboard:\n%s", body)
	}
	got := cards(body)
	if !strings.Contains(got["Articles"], ">42<") {
		t.Errorf("the articles card is %q, want 42", got["Articles"])
	}
	// The label defaults to the name, and the value is text, escaped.
	if !strings.Contains(got["Authors"], "7 &lt;b&gt;") {
		t.Errorf("the authors card is %q, want the value escaped", got["Authors"])
	}
}

// A card is shown to who may take its Action on its Resource, and may read
// each of its Fields; anybody else sees nothing of it, not a placeholder.
// Nor is its Value asked for anybody who does not see it.
func TestAMetricIsShownOnlyToWhoMayReadWhatItCounts(t *testing.T) {
	var listed, viewed, revenue atomic.Int32
	_, h := metricsHandler(t, byUser(map[string]func(Query) bool{
		"admin": nil,
		// May list articles but not read their views, and not see revenue.
		"clerk": func(q Query) bool {
			return (q.Field == "views" && q.Action == ActionView) || q.Action == "revenue"
		},
		// May list authors only.
		"guest": func(q Query) bool { return q.Resource == "articles" },
		// May do anything to articles but list them.
		"nolist": func(q Query) bool { return q.Resource == "articles" && q.Action == ActionList },
	}),
		Metric{Name: "listed", Label: "Listed", Resource: "articles", Value: counting(&listed, "3")},
		Metric{Name: "viewed", Label: "Viewed", Resource: "articles", Fields: []string{"title", "views"}, Value: counting(&viewed, "views-99")},
		Metric{Name: "revenue", Label: "Revenue", Resource: "articles", Action: "revenue", Value: counting(&revenue, "1 000 kr")},
	)

	for user, want := range map[string][]string{
		"admin":  {"Listed", "Viewed", "Revenue"},
		"clerk":  {"Listed"},
		"nolist": {"Revenue"},
	} {
		rec := getAs(t, h, user, "/")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: GET / = %d", user, rec.Code)
		}
		got := cards(rec.Body.String())
		if len(got) != len(want) {
			t.Errorf("%s sees %d cards, want %v", user, len(got), want)
		}
		for _, label := range want {
			if got[label] == "" {
				t.Errorf("%s does not see %s", user, label)
			}
		}
		if user == "clerk" && (strings.Contains(rec.Body.String(), "views-99") || strings.Contains(rec.Body.String(), "Viewed") || strings.Contains(rec.Body.String(), "1 000 kr")) {
			t.Errorf("the clerk's dashboard has something of a card it may not see:\n%s", rec.Body.String())
		}
	}
	if listed.Load() != 2 || viewed.Load() != 1 || revenue.Load() != 2 {
		t.Errorf("values asked: listed %d, viewed %d, revenue %d; want 2, 1, 2 (only for who sees them)", listed.Load(), viewed.Load(), revenue.Load())
	}

	// Who may list nothing the cards count gets no grid at all.
	rec := getAs(t, h, "guest", "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("guest: GET / = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `class="metrics"`) || strings.Contains(rec.Body.String(), `class="metric"`) {
		t.Errorf("the guest's dashboard has a metrics grid:\n%s", rec.Body.String())
	}
	if code := getAs(t, h, "", "/").Code; code != http.StatusNotFound {
		t.Errorf("anonymous: GET / = %d, want 404", code)
	}
}

// A card that does not answer within its Timeout is unavailable, and the
// page is sent after about that long, not when the card is done: also when
// the Value ignores its context.
func TestASlowMetricIsUnavailableAndThePageDoesNotWaitForIt(t *testing.T) {
	const timeout = 150 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	for name, value := range map[string]func(context.Context) (string, error){
		"heeds its context": func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "late", ctx.Err()
		},
		"ignores its context": func(context.Context) (string, error) {
			<-release
			return "late", nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureSlog(t)
			_, h := metricsHandler(t, AllowAll,
				Metric{Name: "slow", Label: "Slow", Resource: "articles", Timeout: timeout, Value: value},
				Metric{Name: "fast", Label: "Fast", Resource: "articles", Value: constant("42")},
			)
			start := time.Now()
			rec := get(t, h, "/")
			took := time.Since(start)

			if took < timeout || took > timeout+time.Second {
				t.Errorf("the page took %s, want about %s", took, timeout)
			}
			got := cards(rec.Body.String())
			if !strings.Contains(got["Slow"], "Unavailable") || strings.Contains(got["Slow"], "late") {
				t.Errorf("the slow card is %q, want it unavailable", got["Slow"])
			}
			if !strings.Contains(got["Fast"], ">42<") {
				t.Errorf("the fast card is %q, want 42", got["Fast"])
			}
			waitFor(t, func() bool { return strings.Contains(logs.String(), "metric=slow") })
		})
	}
}

// A Value that ignores its context is still running when its card is
// given up on. The next request does not call it again on top: one call
// per card at a time, so a hung query is one goroutine, not one per visit.
// When it returns, nothing the panel started is left running.
func TestAHungMetricIsCalledOnceAtATimeAndLeavesNothingRunning(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	_, h := metricsHandler(t, AllowAll, Metric{
		Name: "hung", Label: "Hung", Resource: "articles", Timeout: 50 * time.Millisecond,
		Value: func(context.Context) (string, error) {
			calls.Add(1)
			<-release
			return "late", nil
		},
	})
	for range 3 {
		if got := cards(get(t, h, "/").Body.String()); !strings.Contains(got["Hung"], "Unavailable") {
			t.Fatalf("the hung card is %q, want it unavailable", got["Hung"])
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the hung Value was called %d times, want once while it has not returned", n)
	}

	if n := metricGoroutines(); n == 0 {
		t.Error("no goroutine of the hung call: the test does not see them")
	}
	close(release)
	waitFor(t, func() bool { return metricGoroutines() == 0 })

	// Returned, it is called again.
	get(t, h, "/")
	if n := calls.Load(); n != 2 {
		t.Errorf("after it returned the Value was called %d times in all, want 2", n)
	}
}

// A request that goes away is answered then, not when its cards are done,
// and leaves nothing behind once the call it started has had its Timeout:
// that call is not cancelled, as other requests may be waiting on it.
func TestAnAbandonedDashboardLeavesNothingRunning(t *testing.T) {
	_, h := metricsHandler(t, AllowAll, Metric{
		Name: "slow", Resource: "articles", Timeout: time.Second,
		Value: func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() },
	})
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), r)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("the dashboard did not return when its request went away")
	}
	waitFor(t, func() bool { return metricGoroutines() == 0 })
}

func TestAPanickingMetricIsRecoveredAndTheOthersRender(t *testing.T) {
	logs := captureSlog(t)
	_, h := metricsHandler(t, AllowAll,
		Metric{Name: "broken", Label: "Broken", Resource: "articles", Value: func(context.Context) (string, error) {
			panic("nil map in the revenue query")
		}},
		Metric{Name: "fine", Label: "Fine", Resource: "articles", Value: constant("42")},
	)
	rec := get(t, h, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	got := cards(rec.Body.String())
	if !strings.Contains(got["Broken"], "Unavailable") || !strings.Contains(got["Fine"], ">42<") {
		t.Errorf("cards: broken %q, fine %q", got["Broken"], got["Fine"])
	}
	if strings.Contains(rec.Body.String(), "nil map") || strings.Contains(rec.Body.String(), "panic") {
		t.Errorf("the panic is on the page:\n%s", rec.Body.String())
	}
	if !strings.Contains(logs.String(), "nil map in the revenue query") || !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("the panic is not logged as an error:\n%s", logs.String())
	}
}

// What went wrong is for the log: a database's words on the dashboard
// tell whoever reads it the schema.
func TestAMetricsErrorIsLoggedAndNotShown(t *testing.T) {
	logs := captureSlog(t)
	_, h := metricsHandler(t, AllowAll, Metric{Name: "orders", Label: "Orders", Resource: "articles",
		Value: func(context.Context) (string, error) {
			return "12", errors.New(`pq: relation "orders_secret" does not exist`)
		}})
	body := get(t, h, "/").Body.String()
	if got := cards(body)["Orders"]; !strings.Contains(got, "Unavailable") || strings.Contains(got, "12") {
		t.Errorf("the failed card is %q, want unavailable and no value", got)
	}
	if strings.Contains(body, "orders_secret") || strings.Contains(body, "pq:") {
		t.Errorf("the error text is on the page:\n%s", body)
	}
	if log := logs.String(); !strings.Contains(log, "orders_secret") || !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "metric=orders") {
		t.Errorf("the error is not logged as an error with its metric:\n%s", log)
	}
}

// A value is kept for CacheFor by the panel's clock, and asked again after.
func TestAMetricIsCachedForItsCacheFor(t *testing.T) {
	var calls atomic.Int32
	panel, h := metricsHandler(t, AllowAll, Metric{Name: "n", Label: "N", Resource: "articles", CacheFor: time.Minute,
		Value: func(context.Context) (string, error) { return fmt.Sprint(calls.Add(1)), nil }})
	clock := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	panel.now = func() time.Time { return clock }

	value := func() string {
		got := cards(get(t, h, "/").Body.String())["N"]
		m := regexp.MustCompile(`<p class="metric-value">(.*?)</p>`).FindStringSubmatch(got)
		if m == nil {
			t.Fatalf("no value in %q", got)
		}
		return m[1]
	}
	if v := value(); v != "1" {
		t.Fatalf("first: %s", v)
	}
	clock = clock.Add(59 * time.Second)
	if v := value(); v != "1" || calls.Load() != 1 {
		t.Errorf("within CacheFor: %s after %d calls, want the cached 1", v, calls.Load())
	}
	clock = clock.Add(time.Second)
	if v := value(); v != "2" {
		t.Errorf("at CacheFor: %s, want a new value", v)
	}
}

// Requests at once for a card share one call to its Value, cached or not.
func TestConcurrentRequestsShareOneCall(t *testing.T) {
	for _, cacheFor := range []time.Duration{0, time.Minute} {
		t.Run(fmt.Sprint("CacheFor=", cacheFor), func(t *testing.T) {
			var calls atomic.Int32
			release := make(chan struct{})
			panel, h := metricsHandler(t, AllowAll, Metric{Name: "n", Label: "N", Resource: "articles", CacheFor: cacheFor,
				Value: func(context.Context) (string, error) {
					calls.Add(1)
					<-release
					return "42", nil
				}})

			const n = 20
			var wg sync.WaitGroup
			bodies := make([]string, n)
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					bodies[i] = get(t, h, "/").Body.String()
				}()
			}
			// Every request is waiting on the one call before it returns.
			waitFor(t, func() bool { return panel.metricJoined("n") == n-1 })
			close(release)
			wg.Wait()

			if c := calls.Load(); c != 1 {
				t.Errorf("%d requests made %d calls, want 1", n, c)
			}
			for i, body := range bodies {
				if !strings.Contains(cards(body)["N"], ">42<") {
					t.Errorf("request %d: %q", i, cards(body)["N"])
				}
			}
		})
	}
}

// A failure is not kept: the next request asks again.
func TestAFailedMetricIsNotCached(t *testing.T) {
	var calls atomic.Int32
	captureSlog(t)
	_, h := metricsHandler(t, AllowAll, Metric{Name: "n", Label: "N", Resource: "articles", CacheFor: time.Hour,
		Value: func(context.Context) (string, error) {
			if calls.Add(1) == 1 {
				return "", errors.New("database is down")
			}
			return "42", nil
		}})
	if got := cards(get(t, h, "/").Body.String())["N"]; !strings.Contains(got, "Unavailable") {
		t.Fatalf("first: %q", got)
	}
	for range 2 {
		if got := cards(get(t, h, "/").Body.String())["N"]; !strings.Contains(got, ">42<") {
			t.Errorf("after a failure: %q, want 42", got)
		}
	}
	if c := calls.Load(); c != 2 {
		t.Errorf("%d calls, want 2: the failure asked again, the success cached", c)
	}
}

// The cache keeps a value, not a decision: who sees the card is asked on
// every request, a cached one included.
func TestTheCacheDoesNotSkipThePermissionCheck(t *testing.T) {
	var asked atomic.Int32
	refuseClerk := false
	authorizer := AuthorizerFunc(func(ctx Context, q Query) error {
		if ctx.Request.Header.Get("X-User") == "" {
			return ErrUnauthenticated
		}
		if q.Resource == "articles" && q.Field == "views" {
			asked.Add(1)
			if refuseClerk && ctx.Request.Header.Get("X-User") == "clerk" {
				return ErrForbidden
			}
		}
		return nil
	})
	_, h := metricsHandler(t, authorizer, Metric{Name: "views", Label: "Views", Resource: "articles", Fields: []string{"views"},
		CacheFor: time.Hour, Value: constant("12 345")})

	if got := cards(getAs(t, h, "clerk", "/").Body.String())["Views"]; !strings.Contains(got, "12 345") {
		t.Fatalf("first: %q", got)
	}
	refuseClerk = true
	before := asked.Load()
	body := getAs(t, h, "clerk", "/").Body.String()
	if strings.Contains(body, "12 345") || cards(body)["Views"] != "" {
		t.Errorf("a refused viewer gets the cached card:\n%s", body)
	}
	if asked.Load() == before {
		t.Error("the field was not asked about on the cached request")
	}
	if got := cards(getAs(t, h, "admin", "/").Body.String())["Views"]; !strings.Contains(got, "12 345") {
		t.Errorf("another viewer: %q", got)
	}
}

// A card's Link is a list or a page of this panel, built under its mount:
// never a URL somebody else's server answers.
func TestAMetricLinkStaysInsideThePanel(t *testing.T) {
	for _, link := range []string{
		"https://evil.example/", "//evil.example/r/articles", "/r/articles", "javascript:alert(1)",
		"r/../../x", "r/articles/../x", "r/articles/1", "r/", "p/", "x/articles", `r\articles`,
		"r/articles#top", "r/%2e%2e", "r/nope", "p/nope", "r/articles?f_nope=1", "r/articles?f_secret=1",
		"r/articles?evil=1", "r/articles?sort=nope", "r/articles?f_published=maybe", "r/articles?f_views=x",
		"r/articles?f_title=a#top", "r/articles?f_title=a b", "r/articles?f_title=a%zz",
		// A card's link is a filter: not a search, a direction or a page.
		"r/articles?q=draft", "r/articles?sort=views&dir=desc", "r/articles?page=2", "r/articles?per_page=100",
		"p/hello?x=1", "r/articles?f_title.from=a", "r/articles\n", " r/articles",
	} {
		panel := metricsPanel(t, AllowAll, Metric{Name: "n", Resource: "articles", Link: link, Value: constant("1")})
		if panel.Err() == nil {
			t.Errorf("Link %q is accepted", link)
		}
	}

	for link, want := range map[string]string{
		"r/articles":                           `/admin/r/articles`,
		"r/articles?f_published=1&sort=views":  `/admin/r/articles?f_published=1&amp;sort=views`,
		"r/articles?f_views.from=2&f_title=ab": `/admin/r/articles?f_title=ab&amp;f_views.from=2`,
		"p/hello":                              `/admin/p/hello`,
	} {
		_, h := metricsHandler(t, AllowAll, Metric{Name: "n", Label: "N", Resource: "articles", Link: link, Value: constant("1")})
		if got := cards(get(t, h, "/").Body.String())["N"]; !strings.Contains(got, `href="`+want+`"`) {
			t.Errorf("Link %q is %q, want href %s", link, got, want)
		}
	}
}

// The link is shown to who may follow it: list its resource and read the
// columns it filters or sorts by, or open its page.
func TestAMetricLinkIsShownOnlyToWhoMayFollowIt(t *testing.T) {
	_, h := metricsHandler(t, byUser(map[string]func(Query) bool{
		"admin": nil,
		"clerk": func(q Query) bool {
			return q.Resource == "authors" || q.Resource == "hello" ||
				((q.Field == "published" || q.Field == "views") && q.Action == ActionView)
		},
	}),
		Metric{Name: "authors", Label: "Authors", Resource: "articles", Link: "r/authors", Value: constant("1")},
		Metric{Name: "page", Label: "Page", Resource: "articles", Link: "p/hello", Value: constant("2")},
		Metric{Name: "published", Label: "Published", Resource: "articles", Link: "r/articles?f_published=1", Value: constant("3")},
		Metric{Name: "all", Label: "All", Resource: "articles", Link: "r/articles", Value: constant("4")},
		Metric{Name: "sorted", Label: "Sorted", Resource: "articles", Link: "r/articles?sort=views", Value: constant("5")},
	)
	for user, linked := range map[string]map[string]bool{
		"admin": {"Authors": true, "Page": true, "Published": true, "All": true, "Sorted": true},
		"clerk": {"Authors": false, "Page": false, "Published": false, "All": true, "Sorted": false},
	} {
		got := cards(getAs(t, h, user, "/").Body.String())
		for label, want := range linked {
			card, ok := got[label]
			if !ok {
				t.Errorf("%s does not see %s", user, label)
				continue
			}
			if has := strings.Contains(card, "<a "); has != want {
				t.Errorf("%s: %s has a link %v, want %v: %s", user, label, has, want, card)
			}
		}
	}
}

func TestMetricConfigurationErrorsComeFromErr(t *testing.T) {
	value := constant("1")
	for name, metrics := range map[string][]Metric{
		"no name":            {{Resource: "articles", Value: value}},
		"a name with spaces": {{Name: "orders today", Resource: "articles", Value: value}},
		"no resource":        {{Name: "n", Value: value}},
		"unknown resource":   {{Name: "n", Resource: "nope", Value: value}},
		"no value":           {{Name: "n", Resource: "articles"}},
		"two of one name":    {{Name: "n", Resource: "articles", Value: value}, {Name: "n", Resource: "authors", Value: value}},
		"unknown field":      {{Name: "n", Resource: "articles", Fields: []string{"nope"}, Value: value}},
		"hidden field":       {{Name: "n", Resource: "articles", Fields: []string{"secret"}, Value: value}},
		"negative timeout":   {{Name: "n", Resource: "articles", Timeout: -time.Second, Value: value}},
		"negative cache":     {{Name: "n", Resource: "articles", CacheFor: -time.Second, Value: value}},
		"bad link":           {{Name: "n", Resource: "articles", Link: "https://evil.example", Value: value}},
	} {
		panel := metricsPanel(t, AllowAll, metrics...)
		err := panel.Err()
		if err == nil {
			t.Errorf("%s: Err() is nil", name)
			continue
		}
		if !strings.HasPrefix(err.Error(), "admin: ") {
			t.Errorf("%s: %v", name, err)
		}
		// And the panel does not serve.
		if code := get(t, panel.Handler("/admin"), "/").Code; code != http.StatusInternalServerError {
			t.Errorf("%s: GET / = %d, want 500", name, code)
		}
	}

	// A metric may be added before the resource it counts is registered.
	panel := New(Config{Authorizer: AllowAll})
	panel.AddMetric(Metric{Name: "n", Resource: "articles", Link: "r/articles?f_published=1", Value: value})
	panel.Register(Resource{Model: Article{}, Table: "articles", Filters: []Filter{{Field: "published"}}})
	if err := panel.Err(); err != nil {
		t.Errorf("a metric added before its resource: %v", err)
	}
}

// The cards are plain markup the panel's stylesheet lays out: no style
// attribute, nothing inline.
func TestTheMetricCardsPassProductionCSP(t *testing.T) {
	captureSlog(t)
	_, h := metricsHandler(t, AllowAll,
		Metric{Name: "a", Label: `A"<x>`, Resource: "articles", Link: "r/articles?f_published=1", Value: constant(`"><script>alert(1)</script>`)},
		Metric{Name: "b", Resource: "articles", Value: func(context.Context) (string, error) { return "", errors.New("down") }},
	)
	body := get(t, h, "/").Body.String()
	for _, v := range csphtml.Check(body) {
		t.Errorf("the dashboard violates production CSP: %s", v)
	}
	if strings.Contains(body, "<script>alert") {
		t.Error("a value is rendered as markup")
	}
	css := get(t, h, "/_static/panel.css").Body.String()
	for _, rule := range []string{".metrics {", ".metric {", ".metric-value {"} {
		if !strings.Contains(css, rule) {
			t.Errorf("panel.css has no %s rule", rule)
		}
	}
	// A figure is one word: "12 345 678,00 kr" broken as "12 345 678,00 k"
	// and "r" is a wrong amount at a glance. It is sized to its card.
	value := css[strings.Index(css, ".metric-value {"):]
	value = value[:strings.Index(value, "}")]
	if strings.Contains(value, "anywhere") || !strings.Contains(value, "nowrap") || !strings.Contains(value, "clamp(") {
		t.Errorf("the figure may break inside, or is not sized to its card: %s", value)
	}
}

// A card's label and the unavailable notice translate.
func TestMetricCardsTranslate(t *testing.T) {
	captureSlog(t)
	catalogue := i18n.NewWithFramework(language.English)
	catalogue.SetString(language.Swedish, "admin.metric.orders_today", "Ordrar i dag")
	catalogue.SetString(language.Swedish, "admin.metric_unavailable", "Inte tillgänglig")
	_, inner := metricsHandler(t, AllowAll,
		Metric{Name: "orders_today", Label: "Orders today", Resource: "articles", Value: constant("3")},
		Metric{Name: "down", Label: "Down", Resource: "articles", Value: func(context.Context) (string, error) { return "", errors.New("x") }},
	)
	h := catalogue.Middleware(inner)
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Language", "sv")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	got := cards(rec.Body.String())
	if !strings.Contains(got["Ordrar i dag"], ">3<") {
		t.Errorf("the label is not translated: %v", got)
	}
	if !strings.Contains(got["Down"], "Inte tillgänglig") {
		t.Errorf("unavailable is not translated: %q", got["Down"])
	}
}

// metricGoroutines counts the goroutines in the panel's metric code: the
// cards' waits, the calls and the Values they run.
func metricGoroutines() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "admin.(*Panel).runMetric") || strings.Contains(g, "admin.(*Panel).fillMetrics") ||
			strings.Contains(g, "admin.(*metricState).call") || strings.Contains(g, "admin.(*Panel).metricValue") {
			n++
		}
	}
	return n
}

// waitFor polls cond for up to two seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A Value that leaves by runtime.Goexit (t.FailNow in a helper) is a
// failed call like any other: the card is asked again on the next visit,
// not "still running" for the life of the process.
func TestAValueThatExitsItsGoroutineIsAskedAgain(t *testing.T) {
	captureSlog(t)
	var calls atomic.Int32
	_, h := metricsHandler(t, AllowAll, Metric{Name: "g", Label: "G", Resource: "articles", Timeout: time.Second,
		Value: func(context.Context) (string, error) {
			if calls.Add(1) == 1 {
				runtime.Goexit()
			}
			return "fine", nil
		}})
	if got := cards(get(t, h, "/").Body.String())["G"]; !strings.Contains(got, "Unavailable") {
		t.Fatalf("first: %q", got)
	}
	if got := cards(get(t, h, "/").Body.String())["G"]; !strings.Contains(got, ">fine<") {
		t.Errorf("after a Goexit: %q after %d calls, want it asked again", got, calls.Load())
	}
}

type requestValueKey struct{}

// A Value gets no request's values at all: not a value the application put
// on the request, and not its authz actor. The call is shared and cached,
// so whatever it read of the first request would be shown to everybody
// after: organization B shown organization A's figure. A Value that looks
// for an actor finds none and fails closed.
func TestAValueSeesNothingOfTheRequests(t *testing.T) {
	captureSlog(t)
	var seen atomic.Value
	panel := metricsPanel(t, AllowAll,
		Metric{Name: "org", Label: "Org", Resource: "articles", CacheFor: time.Minute,
			Value: func(ctx context.Context) (string, error) {
				if v, ok := ctx.Value(requestValueKey{}).(string); ok {
					seen.Store(v)
				}
				a, ok := authz.ActorFrom(ctx)
				if !ok {
					return "", errors.New("no actor")
				}
				return "orders-of-" + a.OrganizationID, nil
			}},
		Metric{Name: "global", Label: "Global", Resource: "articles", Value: constant("42")},
	)
	inner := panel.Handler("")
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		org := r.Header.Get("X-User")
		ctx := authz.WithActor(r.Context(), authz.Actor{ID: "u-" + org, OrganizationID: org})
		inner.ServeHTTP(w, r.WithContext(context.WithValue(ctx, requestValueKey{}, org)))
	})
	for _, org := range []string{"org-a", "org-b"} {
		got := cards(getAs(t, h, org, "/").Body.String())
		if strings.Contains(got["Org"], "orders-of-") || !strings.Contains(got["Org"], "Unavailable") {
			t.Errorf("%s: the actor card is %q, want it unavailable", org, got["Org"])
		}
		if !strings.Contains(got["Global"], ">42<") {
			t.Errorf("%s: %q", org, got["Global"])
		}
	}
	if v := seen.Load(); v != nil {
		t.Errorf("a Value read the request's value %q", v)
	}
}

// The first request going away does not cancel the call the others
// share: B, who joined A's call, gets its value after A has left.
func TestTheFirstRequestLeavingDoesNotCancelTheSharedCall(t *testing.T) {
	gate := make(chan struct{})
	panel, h := metricsHandler(t, AllowAll, Metric{Name: "s", Label: "S", Resource: "articles", Timeout: 2 * time.Second,
		Value: func(ctx context.Context) (string, error) {
			select {
			case <-gate:
				return "shared", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}})
	ctx, cancel := context.WithCancel(context.Background())
	aDone := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil).WithContext(ctx))
		close(aDone)
	}()
	waitFor(t, func() bool { return metricGoroutines() >= 3 })
	bOut := make(chan string, 1)
	go func() { bOut <- cards(get(t, h, "/").Body.String())["S"] }()
	waitFor(t, func() bool { return panel.metricJoined("s") == 1 })
	cancel()
	<-aDone
	close(gate)
	if got := <-bOut; !strings.Contains(got, ">shared<") {
		t.Errorf("B, who joined A's call, got %q after A left", got)
	}
}

// The cards are computed at once, not one after the other: three that
// each take 300ms make a page of about 300ms.
func TestTheCardsAreComputedConcurrently(t *testing.T) {
	slow := func(context.Context) (string, error) { time.Sleep(300 * time.Millisecond); return "done", nil }
	_, h := metricsHandler(t, AllowAll,
		Metric{Name: "a", Label: "A", Resource: "articles", Value: slow},
		Metric{Name: "b", Label: "B", Resource: "articles", Value: slow},
		Metric{Name: "c", Label: "C", Resource: "articles", Value: slow},
	)
	start := time.Now()
	body := get(t, h, "/").Body.String()
	if took := time.Since(start); took > 750*time.Millisecond {
		t.Errorf("three 300ms cards took %s: computed one after the other", took)
	}
	if n := strings.Count(body, ">done<"); n != 3 {
		t.Errorf("%d cards done, want 3", n)
	}
}

// Somebody whose only grant is a card's own Action gets the dashboard
// with that card, though they may open no list or page.
func TestACardsOwnActionIsEnoughForTheDashboard(t *testing.T) {
	_, h := metricsHandler(t, byUser(map[string]func(Query) bool{
		"cfo": func(q Query) bool { return q.Action != "revenue" },
	}), Metric{Name: "revenue", Label: "Revenue", Resource: "articles", Action: "revenue", Value: constant("1 000 kr")})
	rec := getAs(t, h, "cfo", "/")
	if rec.Code != http.StatusOK || !strings.Contains(cards(rec.Body.String())["Revenue"], "1 000 kr") {
		t.Errorf("GET / = %d, cards %v", rec.Code, cards(rec.Body.String()))
	}
}

// Without a Timeout a Value has DefaultMetricTimeout, two seconds.
func TestTheDefaultTimeoutIsTwoSeconds(t *testing.T) {
	if DefaultMetricTimeout != 2*time.Second {
		t.Fatalf("DefaultMetricTimeout = %s", DefaultMetricTimeout)
	}
	var left atomic.Int64
	_, h := metricsHandler(t, AllowAll, Metric{Name: "n", Label: "N", Resource: "articles",
		Value: func(ctx context.Context) (string, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				return "", errors.New("no deadline")
			}
			left.Store(int64(time.Until(deadline)))
			return "1", nil
		}})
	get(t, h, "/")
	if d := time.Duration(left.Load()); d < 1500*time.Millisecond || d > 2*time.Second {
		t.Errorf("the Value had %s left, want about 2s", d)
	}
}

// A call still running past its Timeout is logged once, not on every
// visit that finds it so.
func TestAStuckCallIsLoggedOnce(t *testing.T) {
	logs := captureSlog(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	_, h := metricsHandler(t, AllowAll, Metric{Name: "hung", Label: "Hung", Resource: "articles", Timeout: 20 * time.Millisecond,
		Value: func(context.Context) (string, error) { <-release; return "", nil }})
	for range 5 {
		get(t, h, "/")
	}
	if n := strings.Count(logs.String(), "previous call has not returned"); n != 1 {
		t.Errorf("the stuck call is logged %d times, want once:\n%s", n, logs.String())
	}
}

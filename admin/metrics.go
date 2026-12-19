package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jimmitjoo/tjo/i18n"
)

// DefaultMetricTimeout is how long a dashboard card's Value has when its
// Timeout is zero.
const DefaultMetricTimeout = 2 * time.Second

// Metric is a card on the dashboard: one figure, such as the orders placed
// today, with a link to the list behind it.
//
// Who sees it is who may take Action on Resource (for any record: Record
// is nil) and read each of Fields, asked on every request. Anybody else
// sees nothing of it, not an empty card: a card that is there and blank
// says what is counted. Its Value is not asked for them either.
//
// A Value must not depend on who is asking. Requests at once share one
// call, and with CacheFor every request until it runs out is given the
// value the first one got, whoever they are; the permission check is not
// cached. A figure that differs by person (my open tickets) is a custom
// page's, not a card's.
type Metric struct {
	// Name identifies the card: a-z, 0-9 and _, unique in the panel. It
	// keys the cache, and a catalogue translates the label under
	// "admin.metric.<name>".
	Name string

	// Label is the card's heading. Defaults to the name, humanised.
	Label string

	// Resource is the registered resource the card counts, whose
	// permissions decide who sees it. Required: a figure about the orders
	// is the orders' data.
	Resource string

	// Action is what the viewer must be allowed on Resource. Defaults to
	// ActionList. An application with a figure only some may see (revenue)
	// gives it an action of its own and grants that.
	Action Action

	// Fields are the columns the figure is made of: the viewer must be
	// allowed to read each one, as on the list. A revenue card is made of
	// the totals, and somebody who may not read a total may not read their
	// sum. Each must be a column the resource shows.
	Fields []string

	// Link is where the card leads, inside the panel: "r/<resource>" with
	// the list's query (filters, sort, search), or "p/<page>". Anything
	// else is refused by Err, so a card never links out of the panel. A
	// list link's filters must be the resource's and their values ones it
	// accepts, or the list would not be what the card counts. The link is
	// shown only to who may follow it: list the resource and use each of
	// its filters and its sort, or open the page.
	Link string

	// Value computes the figure, as it is shown: formatted by the
	// application ("12", "1 234,00 kr"). ctx ends after Timeout and
	// carries nothing of any request: no value an application or a
	// middleware put there, no authz actor. Requests share the call and
	// its value is cached, so anything it read of the first request would
	// be shown to all of them; the first going away does not cancel it
	// for the rest either. A figure that depends on who is asking is a
	// custom page's.
	//
	// An error, a panic or no answer within Timeout shows the card as
	// unavailable, and is logged with slog.Error; the error's text is
	// never on the page.
	Value func(ctx context.Context) (string, error)

	// CacheFor keeps a value for that long, by Name, for every viewer.
	// Zero asks Value on every request (requests at once still share one
	// call). Failures are not kept.
	CacheFor time.Duration

	// Timeout is how long the dashboard waits for Value. Defaults to
	// DefaultMetricTimeout. The page waits for its slowest card, at most
	// the longest Timeout. A Value that ignores ctx and is still running
	// is not called again until it returns: its card is unavailable
	// meanwhile, so a query that hangs is one goroutine, not one a visit.
	Timeout time.Duration
}

// metricState is a metric with its cache and the call under way.
type metricState struct {
	Metric

	mu      sync.Mutex
	value   string
	expires time.Time
	cached  bool
	flight  *metricFlight
	running bool
	// stuckLogged: the running call's being stuck has been logged.
	stuckLogged bool

	// joined counts the requests that shared a call another started, for
	// the tests.
	joined atomic.Int32
}

// metricFlight is one call to a Value, shared by the requests that came
// while it ran.
type metricFlight struct {
	done  chan struct{}
	value string
	err   error
}

// errMetricBusy is a card whose previous call has not returned.
var errMetricBusy = errors.New("admin: the metric's previous call has not returned")

// errMetricExited is a Value that ended its goroutine (runtime.Goexit)
// instead of returning.
var errMetricExited = errors.New("admin: the metric's Value exited its goroutine without returning")

// AddMetric adds cards to the dashboard, in order. A card that cannot
// work is reported by Err, as a resource is; one naming a resource or a
// page registered later is fine.
func (p *Panel) AddMetric(metrics ...Metric) *Panel {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, m := range metrics {
		if err := m.validate(); err != nil {
			if p.registerErr == nil {
				p.registerErr = err
			}
			continue
		}
		if p.metricByName[m.Name] != nil {
			if p.registerErr == nil {
				p.registerErr = fmt.Errorf("admin: two metrics are both called %q", m.Name)
			}
			continue
		}
		if m.Action == "" {
			m.Action = ActionList
		}
		if m.Timeout == 0 {
			m.Timeout = DefaultMetricTimeout
		}
		if m.Label == "" {
			m.Label = humanise(m.Name)
		}
		st := &metricState{Metric: m}
		p.metrics = append(p.metrics, st)
		p.metricByName[m.Name] = st
	}
	return p
}

// validate reports what is wrong with the metric on its own.
func (m Metric) validate() error {
	switch {
	case !validActionName(m.Name):
		return fmt.Errorf("admin: a metric's name %q must be 1 to %d of a-z, 0-9 and _", m.Name, MaxActionName)
	case m.Resource == "":
		return fmt.Errorf("admin: the metric %q needs a Resource, whose permissions decide who sees it", m.Name)
	case m.Value == nil:
		return fmt.Errorf("admin: the metric %q has no Value", m.Name)
	case m.Timeout < 0:
		return fmt.Errorf("admin: the metric %q has a negative Timeout", m.Name)
	case m.CacheFor < 0:
		return fmt.Errorf("admin: the metric %q has a negative CacheFor", m.Name)
	}
	if m.Link != "" {
		if _, _, _, err := splitMetricLink(m.Link); err != nil {
			return fmt.Errorf("admin: the metric %q: %w", m.Name, err)
		}
	}
	return nil
}

// splitMetricLink reads a Link as its kind ("r" or "p"), the resource or
// page it names and its query. The URL shown is built again from these,
// under the panel's mount, so nothing in the Link can lead elsewhere: it
// is one segment of letters, digits, _ and -, after r/ or p/.
func splitMetricLink(link string) (kind, name string, query url.Values, err error) {
	bad := func(why string) (string, string, url.Values, error) {
		return "", "", nil, fmt.Errorf("the Link %q %s", link, why)
	}
	path, rawQuery, _ := strings.Cut(link, "?")
	kind, name, ok := strings.Cut(path, "/")
	if !ok || (kind != "r" && kind != "p") {
		return bad(`must be "r/<resource>" or "p/<page>", inside the panel`)
	}
	if name == "" {
		return bad("names no resource or page")
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return bad("must name one resource or page, nothing below it")
		}
	}
	if strings.ContainsAny(rawQuery, "#\\ \t\r\n") {
		return bad("has a fragment or a character a URL cannot carry")
	}
	if query, err = url.ParseQuery(rawQuery); err != nil {
		return bad("has a query that cannot be read")
	}
	if kind == "p" && len(query) > 0 {
		return bad("is a page with a query")
	}
	return kind, name, query, nil
}

// metricListKeys are the list's own parameters a Link may carry, besides
// its filters.
//
// Only its sort: a card's link is the list filtered to what the card
// counts. A search (q) reaches columns per viewer, so whether the list
// honours it is not one answer, and a direction or a page is not a filter.
var metricListKeys = map[string]bool{"sort": true}

// checkMetricsLocked reports a metric naming what the panel does not
// have: a resource, a column it shows, a page, a filter.
func (p *Panel) checkMetricsLocked() error {
	for _, m := range p.metrics {
		r := p.byName[m.Resource]
		if r == nil {
			return fmt.Errorf("admin: the metric %q counts %q, which is not a registered resource", m.Name, m.Resource)
		}
		for _, f := range m.Fields {
			if !visibleField(r, f) {
				return fmt.Errorf("admin: the metric %q is made of %q, which %s does not show", m.Name, f, r.slug())
			}
		}
		if m.Link == "" {
			continue
		}
		kind, name, query, _ := splitMetricLink(m.Link)
		if kind == "p" {
			if p.byPath[name] == nil {
				return fmt.Errorf("admin: the metric %q links to the page %q, which the panel does not have", m.Name, name)
			}
			continue
		}
		linked := p.byName[name]
		if linked == nil {
			return fmt.Errorf("admin: the metric %q links to %q, which is not a registered resource", m.Name, name)
		}
		if err := checkListLink(linked, query); err != nil {
			return fmt.Errorf("admin: the metric %q: %w", m.Name, err)
		}
	}
	return nil
}

// checkListLink reports a list query that would not be the list it says:
// a parameter the list does not read, a filter the resource does not have
// or a value it would drop, a sort by a column it does not list.
func checkListLink(r *Resource, query url.Values) error {
	filters := map[string]Filter{}
	for _, flt := range r.filters() {
		filters[flt.Field] = flt
	}
	for key := range query {
		if metricListKeys[key] {
			continue
		}
		column, ok := strings.CutPrefix(key, "f_")
		if !ok {
			return fmt.Errorf("the Link's %q is not a parameter of the list", key)
		}
		base, bound := column, false
		if b, cut := strings.CutSuffix(column, ".from"); cut {
			base, bound = b, true
		} else if b, cut := strings.CutSuffix(column, ".to"); cut {
			base, bound = b, true
		}
		flt, ok := filters[base]
		if !ok {
			return fmt.Errorf("the Link filters by %q, which %s has no filter for", base, r.slug())
		}
		if bound && flt.Kind != FilterRange {
			return fmt.Errorf("the Link gives %q a bound, and its filter is not a range", base)
		}
	}
	if _, ignored := r.parseFilters(query, r.filters(), time.UTC); len(ignored) > 0 {
		return fmt.Errorf("the Link's value for %q is one its filter drops", ignored[0].Field)
	}
	if sort := query.Get("sort"); sort != "" && !listed(r, sort) {
		return fmt.Errorf("the Link sorts by %q, which %s does not list", sort, r.slug())
	}
	return nil
}

// listed reports whether r's list shows the column.
func listed(r *Resource, column string) bool {
	for _, f := range r.ListFields() {
		if f.Name == column {
			return true
		}
	}
	return false
}

// metricCard is a card as the dashboard shows it.
type metricCard struct {
	Label       string
	Value       string
	Unavailable bool
	URL         string

	state *metricState
}

// fillMetrics gives the cards their values: each computed in a goroutine
// of its own, the page waiting for the slowest, at most the longest
// Timeout, or until the request goes away.
func (p *Panel) fillMetrics(ctx Context, cards []metricCard) {
	var wg sync.WaitGroup
	for i := range cards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := p.metricValue(ctx, cards[i].state)
			if err != nil {
				cards[i].Unavailable = true
				return
			}
			cards[i].Value = value
		}()
	}
	wg.Wait()
}

// visibleMetrics are the cards this viewer may see, with their links where
// they may follow them, and no values yet. Asked on every request: the
// cache keeps values, never this.
func (p *Panel) visibleMetrics(ctx Context) []metricCard {
	p.mu.RLock()
	metrics := append([]*metricState(nil), p.metrics...)
	p.mu.RUnlock()
	if len(metrics) == 0 {
		return nil
	}

	// One answer to which columns this person may read, per resource, as
	// on every other surface.
	colsOf := map[string]columns{}
	readable := func(r *Resource) columns {
		cols, ok := colsOf[r.slug()]
		if !ok {
			cols = p.columnsFor(ctx, r, "", nil)
			colsOf[r.slug()] = cols
		}
		return cols
	}

	printer := i18n.From(ctx)
	var out []metricCard
	for _, m := range metrics {
		r := p.resource(m.Resource)
		if r == nil || p.allow(ctx, Query{Action: m.Action, Resource: r.slug()}) != nil {
			continue
		}
		cols := readable(r)
		allowed := true
		for _, f := range m.Fields {
			if !cols.read[f] {
				allowed = false
				break
			}
		}
		if !allowed {
			continue
		}

		label := m.Label
		if key := "admin.metric." + m.Name; printer.Has(key) {
			label = printer.T(key)
		}
		out = append(out, metricCard{Label: label, URL: p.metricLink(ctx, m.Link, readable), state: m})
	}
	return out
}

// metricLink is the card's link under the panel's mount, or "" when there
// is none or this person may not follow it.
func (p *Panel) metricLink(ctx Context, link string, readable func(*Resource) columns) string {
	if link == "" {
		return ""
	}
	kind, name, query, err := splitMetricLink(link)
	if err != nil {
		return ""
	}
	if kind == "p" {
		page := p.page(name)
		if page == nil || p.allow(ctx, Query{Action: page.Action, Resource: page.Path}) != nil {
			return ""
		}
		return p.url("p", url.PathEscape(page.Path))
	}

	r := p.resource(name)
	if r == nil || p.allow(ctx, Query{Action: ActionList, Resource: r.slug()}) != nil {
		return ""
	}
	cols := readable(r)
	usable := map[string]bool{}
	for _, flt := range p.filtersFor(ctx, r, cols) {
		usable[flt.Field] = true
	}
	for key := range query {
		column, isFilter := strings.CutPrefix(key, "f_")
		if !isFilter {
			continue
		}
		column, _ = strings.CutSuffix(column, ".from")
		column, _ = strings.CutSuffix(column, ".to")
		// A filter this person cannot use is dropped from their list, which
		// would then not be what the card counts.
		if !usable[column] {
			return ""
		}
	}
	if sort := query.Get("sort"); sort != "" && !cols.read[sort] {
		return ""
	}

	out := p.url("r", url.PathEscape(r.slug()))
	if len(query) > 0 {
		out += "?" + query.Encode()
	}
	return out
}

// metricValue is the metric's value: cached, or from the call under way,
// or from a new one. It returns when the call does, at most the metric's
// Timeout after it began, or when ctx ends.
func (p *Panel) metricValue(ctx context.Context, m *metricState) (string, error) {
	m.mu.Lock()
	if m.cached && p.now().Before(m.expires) {
		value := m.value
		m.mu.Unlock()
		return value, nil
	}
	f := m.flight
	switch {
	case f != nil:
		m.joined.Add(1)
	case m.running:
		// Logged once a stuck call, not on every visit that finds it so.
		logIt := !m.stuckLogged
		m.stuckLogged = true
		m.mu.Unlock()
		if logIt {
			slog.ErrorContext(ctx, "admin: a metric is unavailable: its previous call has not returned, so its Value ignores its context", "metric", m.Name, "timeout", m.Timeout)
		}
		return "", errMetricBusy
	default:
		f = &metricFlight{done: make(chan struct{})}
		m.flight = f
		m.running = true
		m.stuckLogged = false
		// The request's context is kept for the panel's own log lines
		// only; the Value gets one of its own (runMetric).
		go p.runMetric(context.WithoutCancel(ctx), m, f)
	}
	m.mu.Unlock()

	select {
	case <-f.done:
		return f.value, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// runMetric makes one call to the metric's Value, for every request that
// waits on f: it ends when the Value returns or its Timeout is up,
// whichever is first, and keeps a success for CacheFor. logCtx is for the
// panel's log lines: the Value's context is a new one, with none of the
// request's values (see Metric.Value).
func (p *Panel) runMetric(logCtx context.Context, m *metricState, f *metricFlight) {
	ctx, cancel := context.WithTimeout(context.Background(), m.Timeout)
	defer cancel()

	type result struct {
		value string
		err   error
	}
	// Buffered: a Value that returns after its Timeout must not block,
	// with nobody left to receive.
	answer := make(chan result, 1)
	go func() {
		// Deferred, so a Value that leaves by runtime.Goexit (t.FailNow
		// in a helper), which no recover sees, is a failed call too and
		// does not leave the card running for good. Not running before
		// the answer is sent, so a request that comes after it may call
		// again.
		r := result{err: errMetricExited}
		defer func() {
			m.mu.Lock()
			m.running = false
			m.mu.Unlock()
			answer <- r
		}()
		r.value, r.err = m.call(ctx)
	}()

	var r result
	select {
	case r = <-answer:
	case <-ctx.Done():
		r.err = fmt.Errorf("no answer within %s: %w", m.Timeout, ctx.Err())
	}
	if r.err != nil {
		slog.ErrorContext(logCtx, "admin: a metric could not be computed", "metric", m.Name, "error", r.err)
	}

	m.mu.Lock()
	if r.err == nil && m.CacheFor > 0 {
		m.value, m.expires, m.cached = r.value, p.now().Add(m.CacheFor), true
	}
	m.flight = nil
	m.mu.Unlock()

	f.value, f.err = r.value, r.err
	close(f.done)
}

// call is the Value, with a panic as an error: one card's bug is that card
// unavailable, not the dashboard a 500.
func (m *metricState) call(ctx context.Context) (value string, err error) {
	defer func() {
		if v := recover(); v != nil {
			value, err = "", fmt.Errorf("panic: %v\n%s", v, debug.Stack())
		}
	}()
	return m.Value(ctx)
}

// metricJoined is how many requests have shared a call another started.
func (p *Panel) metricJoined(name string) int {
	p.mu.RLock()
	m := p.metricByName[name]
	p.mu.RUnlock()
	if m == nil {
		return 0
	}
	return int(m.joined.Load())
}

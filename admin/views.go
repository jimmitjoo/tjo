package admin

import (
	"embed"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/i18n"
)

//go:embed templates/*.html
var templateFiles embed.FS

// Content is HTML a custom page produced. It is inserted without escaping, so
// a page that renders user input must escape it -- html/template is right there.
type Content = template.HTML

var templates = template.Must(template.New("admin").Funcs(template.FuncMap{
	"display": display,
	"inputValue": func(f Field, v any) string {
		if t, ok := v.(time.Time); ok && f.Kind == KindTime {
			return t.Format("2006-01-02T15:04")
		}
		return display(v)
	},
	"add":  func(a, b int) int { return a + b },
	"itoa": strconv.Itoa,
	"sortURL": func(l listPage, column string) string {
		dir := "asc"
		if l.Params.Sort == column && !l.Params.Desc {
			dir = "desc"
		}
		return l.BaseURL + l.queryString(map[string]string{"sort": column, "dir": dir, "page": ""})
	},
	"pageURL": func(l listPage, page int) string {
		return l.BaseURL + l.queryString(map[string]string{"page": strconv.Itoa(page)})
	},
	"sortIndicator": func(l listPage, column string) string {
		if l.Params.Sort != column {
			return ""
		}
		if l.Params.Desc {
			return "▾"
		}
		return "▴"
	},
	"pageNumbers": pageNumbers,
	"isChecked":   func(v any) bool { return parseBool(display(v)) },
}).ParseFS(templateFiles, "templates/*.html"))

// localised gives a template the request's language.
//
// Embedded in every page struct rather than reached through a function in the
// FuncMap, because html/template binds its FuncMap at parse time and the
// language is per request. `{{.T "admin.new"}}` in a template is a method call
// on the data, which is the shape that works without cloning the template set
// on every request.
type localised struct {
	p *i18n.Printer
}

// T translates a key.
func (l localised) T(key string, args ...any) string { return l.p.T(key, args...) }

// N translates a key with a count, choosing the locale's plural form.
//
// The count is any integer type rather than int, because html/template does
// not convert between them: a page holding a row count as int64 would
// otherwise fail to render with "wrong type for value", at runtime, in the
// template.
func (l localised) N(key string, count any, args ...any) string {
	return l.p.N(key, toInt(count), args...)
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int8:
		return int(n)
	case int16:
		return int(n)
	case int32:
		return int(n)
	case int64:
		return int(n)
	case uint:
		return int(n)
	case uint8:
		return int(n)
	case uint16:
		return int(n)
	case uint32:
		return int(n)
	case uint64:
		return int(n)
	case float32:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

// Label translates a field's heading.
//
// Reflection derives labels with humanise(), which is an English word-splitter:
// `first_name` becomes "First Name" whatever language the operator reads. So
// the derived label is a fallback, and a catalogue may override it per table or
// across the application:
//
//	"admin.field.users.first_name": "Förnamn"
//	"admin.field.email":            "E-post"
//
// The specific key wins, so two tables with a `status` column can disagree
// about what status means without either of them being wrong.
func (l localised) Label(r *Resource, f Field) string {
	for _, key := range []string{
		"admin.field." + r.slug() + "." + f.Name,
		"admin.field." + f.Name,
	} {
		if l.p.Has(key) {
			return l.p.T(key)
		}
	}
	return f.Label
}

// Plural and Singular translate a resource's name, falling back to the one
// derived from the table.
func (l localised) Plural(r *Resource) string {
	if key := "admin.resource." + r.slug(); l.p.Has(key) {
		return l.p.T(key)
	}
	return r.title()
}

func (l localised) Singular(r *Resource) string {
	if key := "admin.resource." + r.slug() + ".singular"; l.p.Has(key) {
		return l.p.T(key)
	}
	return r.singular()
}

// Lang is the BCP 47 tag, for the html lang attribute.
func (l localised) Lang() string { return l.p.Tag().String() }

// Dir is "ltr" or "rtl", for the html dir attribute. An Arabic or Hebrew
// operator gets a mirrored layout rather than a translated left-to-right one.
func (l localised) Dir() string { return string(l.p.Dir()) }

// nav is the sidebar.
type nav struct {
	localised

	Title string
	Mount string
	CSRF  string

	// Stylesheet and Script are the panel's own files, under Mount.
	Stylesheet string
	Script     string

	Resources []navItem
	Pages     []navItem
}

type navItem struct {
	Label string
	URL   string
}

type dashboardPage struct {
	localised

	Nav nav

	// Metrics are the cards this person may see, with their values.
	Metrics []metricCard
}

type listRow struct {
	ID        string
	Cells     []string
	CanUpdate bool
	CanDelete bool

	// Selectable is a row something in the bulk bar may be done to.
	Selectable bool
}

// actionButton is an action offered as a button: a row action on a
// record's screen, posting to URL, or a bulk action in the list's bar,
// sent as action=Name. Question is asked first when it is set.
type actionButton struct {
	Name     string
	Label    string
	URL      string
	Question string
	Danger   bool

	// Confirm is the action's own setting, which Question carries out once
	// the default question is filled in.
	Confirm bool
}

type listPage struct {
	localised

	Nav      nav
	Resource *Resource
	Fields   []Field
	// Search is the columns the search box reaches for this person.
	Search   []Field
	Rows     []listRow
	Params   listParams
	Total    int64
	Pages    int
	CanWrite bool
	BaseURL  string
	NewURL   string
	BulkURL  string

	// FilterInputs are the filter form, Chips the filters applied, and
	// FilterNotice what was ignored of them. SortDir keeps the sort's
	// direction on the form.
	FilterInputs []filterInput
	Chips        []filterChip
	FilterNotice string
	SortDir      string

	// CanExport shows the export form, which posts the list's query to
	// ExportURL.
	CanExport bool
	ExportURL string

	// Selectable: some row has a checkbox, so the bulk bar is shown, with
	// delete when CanDelete and the actions in Bulk.
	Selectable bool
	CanDelete  bool
	Bulk       []actionButton

	// Notice reports the bulk action just run, from ?ran=, and NoticeFailed
	// that some of it failed.
	Notice       string
	NoticeFailed bool
}

type input struct {
	Field   Field
	Value   any
	Choices []Choice

	// Display is the value as a field shown read only renders it: its
	// Format, or for a belongs-to the related row's label.
	Display string

	// Current is the related row's label beside a key input, when the
	// person may read it.
	Current string
}

type relatedBlock struct {
	Title   string
	Headers []string
	Rows    []relatedRow

	// AddURL opens the related resource's create form for this record,
	// labelled AddLabel. Empty for no Add button.
	AddURL   string
	AddLabel string
}

// relatedRow is one row of a has-many block: its cells as they are shown,
// and its screen when the block is a registered resource's.
type relatedRow struct {
	Cells     []string
	URL       string
	CanUpdate bool
}

type formPage struct {
	localised

	Nav       nav
	Resource  *Resource
	ID        string
	Creating  bool
	Inputs    []input
	Problems  map[string]string
	Related   []relatedBlock
	History   []Entry
	CanDelete bool
	Action    string
	BackURL   string
	HasFiles  bool

	// DeleteAction is where the delete form posts: a URL of its own, never
	// Action with "/delete" on the end, which after a return parameter is
	// the update route.
	DeleteAction string

	// Actions are the row actions this person may run on this record now.
	Actions []actionButton

	// Notice reports the row action just run, from ?ran=.
	Notice string

	// Status is the resource's Status line for the record.
	Status string
}

type customPage struct {
	localised

	Nav   nav
	Title string
	Body  Content
}

func (dashboardPage) templateName() string { return "dashboard.html" }
func (listPage) templateName() string      { return "list.html" }
func (formPage) templateName() string      { return "form.html" }
func (customPage) templateName() string    { return "page.html" }

type page interface{ templateName() string }

func (p *Panel) render(w http.ResponseWriter, r *http.Request, data page) {
	p.renderStatus(w, r, http.StatusOK, data)
}

// renderStatus is render with a status other than 200. The headers are set
// before it is written: after WriteHeader they would be dropped, and the
// page would go out without its framing and referrer rules.
func (p *Panel) renderStatus(w http.ResponseWriter, r *http.Request, status int, data page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	// An admin panel has no business being framed or indexed.
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.WriteHeader(status)

	if err := templates.ExecuteTemplate(w, data.templateName(), data); err != nil {
		// The response has already begun, so this cannot become a 500. Saying
		// so in the body beats a silently truncated page.
		w.Write([]byte("\n<!-- admin: " + template.HTMLEscapeString(err.Error()) + " -->"))
	}
}

// navFor lists what this visitor may open.
func (p *Panel) navFor(ctx Context) nav {
	out := nav{
		localised:  localised{p: i18n.From(ctx)},
		Title:      p.title,
		Mount:      p.mount,
		CSRF:       CSRFToken(ctx),
		Stylesheet: staticURL(p.mount, "panel.css"),
		Script:     staticURL(p.mount, "panel.js"),
	}

	for _, r := range p.Resources() {
		if p.allow(ctx, Query{Action: ActionList, Resource: r.slug()}) != nil {
			continue
		}
		out.Resources = append(out.Resources, navItem{Label: r.title(), URL: p.url("r", r.slug())})
	}

	p.mu.RLock()
	pages := append([]*Page(nil), p.pages...)
	p.mu.RUnlock()

	for _, page := range pages {
		if p.allow(ctx, Query{Action: page.Action, Resource: page.Path}) != nil {
			continue
		}
		out.Pages = append(out.Pages, navItem{Label: page.Title, URL: p.url("p", page.Path)})
	}

	return out
}

// formPage assembles the create or edit screen.
func (p *Panel) formPage(ctx Context, resource *Resource, record map[string]any, id string, values map[string]any, problems map[string]string) (formPage, error) {
	creating := id == ""

	action := ActionUpdate
	if creating {
		action = ActionCreate
	}

	navigation := p.navFor(ctx)

	out := formPage{
		localised: navigation.localised,
		Nav:       navigation,
		Resource:  resource,
		ID:        id,
		Creating:  creating,
		Problems:  problems,
		BackURL:   p.url("r", resource.slug()),
		CanDelete: !creating && !resource.ReadOnly && p.allow(ctx, Query{Action: ActionDelete, Resource: resource.slug(), Record: record}) == nil,
	}

	if creating {
		out.Action = p.url("r", resource.slug())
	} else {
		out.Action = p.url("r", resource.slug(), id)
		out.DeleteAction = p.url("r", resource.slug(), id, "delete")
	}

	// One answer to which columns this person may read and write on this
	// record, for the inputs, the history and what readForm accepts back.
	cols := p.columnsFor(ctx, resource, action, record)

	for _, field := range resource.VisibleFields() {
		if !cols.read[field.Name] {
			continue
		}

		// A field this person may not write is shown as it is: readable, not
		// editable. Rendered as text, never as an input, so the form never
		// posts a column readForm would refuse.
		if !cols.write[field.Name] {
			field.ReadOnly = true
		}

		in := input{Field: field}

		switch {
		case values != nil:
			in.Value = values[field.Name]
		case record != nil:
			in.Value = record[field.Name]
		}

		if field.Kind == KindFile && !field.ReadOnly {
			out.HasFiles = true
		}

		switch {
		case field.ReadOnly || field.PrimaryKey:
			// Shown, not offered: no choices to load. A belongs-to shows
			// the related row's label, when the person may read it.
			in.Display = formatted(field, in.Value)
			if field.Relation != nil && in.Value != nil {
				if label := p.labelOf(ctx, field.Relation, in.Value); label != "" {
					in.Display = label
				}
			}

		case field.Relation != nil:
			choices, state, err := p.options(ctx, field.Relation)
			if err != nil {
				return out, err
			}
			switch state {
			case optionsNotListable:
				// The related resource may not be listed: no dropdown of its
				// rows, a plain input for the key instead.
				in.Field.Kind = KindText
				in.Field.Relation = nil
			case optionsOverLimit:
				// Too many rows for a dropdown: an input for the key, and
				// the label of the row it names now.
				in.Field.Kind = KindText
				in.Field.Relation = nil
				if in.Value != nil {
					if label := p.labelOf(ctx, field.Relation, in.Value); label != "" {
						in.Current = out.T("admin.current_label", "label", label)
					}
				}
			default:
				// The current value stays selectable when it is not among
				// the choices (a row this person may not see, or past the
				// limit), or saving the form would unlink it. readForm does
				// not check a value that did not change.
				current := display(in.Value)
				if current != "" && !slices.ContainsFunc(choices, func(c Choice) bool { return c.Value == current }) {
					choices = append(choices, Choice{Value: current, Label: current})
				}
				in.Choices = choices
			}

		case len(field.Choices) > 0:
			in.Choices = field.Choices
		}

		out.Inputs = append(out.Inputs, in)
	}

	if !creating {
		if resource.Status != nil {
			out.Status = resource.Status(ctx, record)
		}

		for i := range resource.RowActions {
			a := &resource.RowActions[i]
			if p.allow(ctx, Query{Action: RunAction(a.Name), Resource: resource.slug(), Record: record}) != nil || !a.applies(ctx, record) {
				continue
			}
			button := actionButton{Name: a.Name, Label: a.label(), Danger: a.Danger, Confirm: a.Confirm,
				URL: p.url("r", resource.slug(), url.PathEscape(id), "run", a.Name)}
			if a.Confirm {
				button.Question = a.Question
				if button.Question == "" {
					button.Question = out.T("admin.action_confirm", "label", button.Label, "resource", out.Singular(resource))
				}
			}
			out.Actions = append(out.Actions, button)
		}

		for _, h := range resource.HasMany {
			block, ok, err := p.related(ctx, resource, h, id)
			if err != nil {
				return out, err
			}
			if ok {
				out.Related = append(out.Related, block)
			}
		}

		if p.audit != nil {
			history, err := p.audit.For(ctx, resource.slug(), id, 10)
			if err == nil {
				out.History = readableHistory(history, cols)
			}
		}
	}

	return out, nil
}

// renderFormWithProblems redraws a form the person just submitted, keeping what
// they typed.
func (p *Panel) renderFormWithProblems(w http.ResponseWriter, r *http.Request, ctx Context, resource *Resource, values map[string]any, id string, problems map[string]string) {
	var record map[string]any
	if id != "" {
		record, _ = p.find(ctx, resource, id)
	}

	page, err := p.formPage(ctx, resource, record, id, values, problems)
	if err != nil {
		p.fail(w, err)
		return
	}
	page.withReturn(p.returnTo(r))

	p.renderStatus(w, r, http.StatusUnprocessableEntity, page)
}

// pageNumbers returns the pagination window: the first, the last, and a few
// either side of the current one.
func pageNumbers(current, total int) []int {
	if total <= 1 {
		return nil
	}

	want := map[int]bool{1: true, total: true, current: true}
	for i := 1; i <= 2; i++ {
		if current-i >= 1 {
			want[current-i] = true
		}
		if current+i <= total {
			want[current+i] = true
		}
	}

	var out []int
	for i := 1; i <= total; i++ {
		if want[i] {
			out = append(out, i)
		}
	}
	return out
}

// changeSummary renders an audit entry's changes for the history list.
func (e Entry) Summary() string {
	if len(e.Changes) == 0 {
		return ""
	}

	parts := make([]string, 0, len(e.Changes))
	for column, change := range e.Changes {
		pair, ok := change.([]any)
		if !ok || len(pair) != 2 {
			// An action's result, or a bulk delete's mark: a value, not a
			// change from one to another.
			if v, isValue := change.(string); isValue {
				parts = append(parts, column+": "+v)
				continue
			}
			parts = append(parts, column)
			continue
		}
		parts = append(parts, column+": "+display(pair[0])+" → "+display(pair[1]))
	}

	return strings.Join(parts, ", ")
}

// labelOf is the label of one related key, or "" where the person may not
// read it, or where the key is not one the column can hold: a key typed into
// a create form's URL ("abc" for an integer is an error on PostgreSQL) is no
// reason for the form to fail, and the label beside it is only a help.
func (p *Panel) labelOf(ctx Context, rel *BelongsTo, key any) string {
	labels, err := p.labels(ctx, rel, []any{key})
	if err != nil {
		return ""
	}
	return labels[display(key)]
}

// withReturn makes the form go back to target, the record a return
// parameter named (see returnTo): its actions, the save and the delete,
// carry the parameter to the POST, and its back and cancel links lead there.
func (f *formPage) withReturn(target, param string) {
	if target == "" {
		return
	}
	query := "?" + url.Values{"return": {param}}.Encode()
	f.Action += query
	if f.DeleteAction != "" {
		f.DeleteAction += query
	}
	for i := range f.Actions {
		f.Actions[i].URL += query
	}
	f.BackURL = target
}

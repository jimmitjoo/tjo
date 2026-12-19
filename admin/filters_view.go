package admin

import (
	"slices"
	"strings"
)

// filterInput is one filter on the list's filter form.
type filterInput struct {
	Name  string
	Label string
	Kind  FilterKind

	// Value is a contains, bool or relation filter's value now.
	Value string

	// From and To are a range's, with each input's type (number, date or
	// datetime-local) and step: its own value's, since a date does not fit
	// a datetime-local input, which a browser then shows and sends empty.
	From, To         string
	FromType, ToType string
	FromStep, ToStep string

	// Choices are a choice filter's checkboxes, and Options a relation's
	// dropdown; a relation without Options is an input for the key.
	Choices []filterChoice
	Options []filterChoice
}

type filterChoice struct {
	Value   string
	Label   string
	Checked bool
}

// filterChip is an active filter as the list shows it, with a link to the
// list without it.
type filterChip struct {
	Text      string
	RemoveURL string
}

// filterLabel is what a filter is called: its Label, or its column's,
// translated.
func (l localised) filterLabel(r *Resource, f Filter) string {
	if f.Label != "" {
		return f.Label
	}
	field, _ := r.Field(f.Field)
	return l.Label(r, field)
}

// timeInput is the input a time bound is drawn in: a date for a day, a
// datetime-local for a minute, and one with a step of a second for a
// second (or the browser refuses the value its own form would send).
func timeInput(value string) (kind, step string) {
	switch {
	case !strings.Contains(value, "T"):
		return "date", ""
	case strings.Count(value, ":") == 2:
		return "datetime-local", "1"
	}
	return "datetime-local", ""
}

func choiceLabel(c Choice) string {
	if c.Label != "" {
		return c.Label
	}
	return c.Value
}

// filterScreen fills in what the list draws of its filters: the form, the
// active filters with their remove links, the notice of what was ignored,
// and the export form, which posts the same query.
func (l *listPage) filterScreen(p *Panel, ctx Context, r *Resource, cols columns) {
	active := map[string]activeFilter{}
	for _, a := range l.Params.Filters {
		active[a.Field] = a
	}

	for _, flt := range p.filtersFor(ctx, r, cols) {
		field, _ := r.Field(flt.Field)
		a := active[flt.Field]
		in := filterInput{Name: "f_" + flt.Field, Label: l.filterLabel(r, flt), Kind: flt.Kind, From: a.From, To: a.To}
		if len(a.Values) > 0 {
			in.Value = a.Values[0]
		}
		switch flt.Kind {
		case FilterChoice:
			for _, c := range flt.Choices {
				in.Choices = append(in.Choices, filterChoice{Value: c.Value, Label: choiceLabel(c), Checked: slices.Contains(a.Values, c.Value)})
			}
		case FilterRelation:
			options, state, err := p.options(ctx, field.Relation)
			if err == nil && state == optionsDropdown {
				for _, o := range options {
					in.Options = append(in.Options, filterChoice{Value: o.Value, Label: o.Label, Checked: o.Value == in.Value})
				}
				if in.Value != "" && !slices.ContainsFunc(options, func(c Choice) bool { return c.Value == in.Value }) {
					in.Options = append(in.Options, filterChoice{Value: in.Value, Label: in.Value, Checked: true})
				}
			}
		case FilterRange:
			switch r.comparedKind(field) {
			case KindTime:
				in.FromType, in.FromStep = timeInput(a.From)
				in.ToType, in.ToStep = timeInput(a.To)
			case KindDecimal:
				in.FromType, in.FromStep = "number", "any"
				in.ToType, in.ToStep = "number", "any"
			default:
				in.FromType, in.FromStep = "number", "1"
				in.ToType, in.ToStep = "number", "1"
			}
		}
		l.FilterInputs = append(l.FilterInputs, in)
	}

	for _, a := range l.Params.Filters {
		q := l.Params.values()
		key := "f_" + a.Field
		q.Del(key)
		q.Del(key + ".from")
		q.Del(key + ".to")
		q.Del("page")
		remove := l.BaseURL
		if len(q) > 0 {
			remove += "?" + q.Encode()
		}
		l.Chips = append(l.Chips, filterChip{Text: l.filterLabel(r, a.Filter) + ": " + l.chipValue(p, ctx, a), RemoveURL: remove})
	}

	if len(l.Params.Ignored) > 0 || l.Params.SearchIgnored {
		var labels []string
		if l.Params.SearchIgnored {
			labels = append(labels, l.T("admin.search"))
		}
		for _, f := range l.Params.Ignored {
			labels = append(labels, l.filterLabel(r, f))
		}
		l.FilterNotice = l.T("admin.filter_ignored", "filters", strings.Join(labels, ", "))
	}

	q := l.Params.values()
	q.Del("page")
	q.Del("per_page")
	l.ExportURL = p.url("export", r.slug())
	if len(q) > 0 {
		l.ExportURL += "?" + q.Encode()
	}
	if l.Params.Desc {
		l.SortDir = "desc"
	} else {
		l.SortDir = "asc"
	}
}

// chipValue says what an active filter keeps: the text, the choices'
// labels, the related rows' labels where this person may read them (their
// keys where not), yes or no, or the range.
func (l listPage) chipValue(p *Panel, ctx Context, a activeFilter) string {
	switch a.Kind {
	case FilterChoice:
		var out []string
		for _, v := range a.Values {
			text := v
			for _, c := range a.Choices {
				if c.Value == v {
					text = choiceLabel(c)
				}
			}
			out = append(out, text)
		}
		return strings.Join(out, ", ")
	case FilterRelation:
		labels, _ := p.labels(ctx, a.field.Relation, a.in)
		var out []string
		for _, v := range a.Values {
			if label, ok := labels[v]; ok {
				out = append(out, label)
			} else {
				out = append(out, v)
			}
		}
		return strings.Join(out, ", ")
	case FilterBool:
		if a.Values[0] == "1" {
			return l.T("admin.yes")
		}
		return l.T("admin.no")
	case FilterRange:
		switch {
		case a.From == a.To:
			return a.From
		case a.To == "":
			return l.T("admin.filter_from", "from", a.From)
		case a.From == "":
			return l.T("admin.filter_to", "to", a.To)
		}
		return l.T("admin.filter_between", "from", a.From, "to", a.To)
	}
	return strings.Join(a.Values, ", ")
}

// Package redact masks secrets and personal data before they reach a log or
// a stored change set (#173): values under sensitive keys, card numbers that
// pass Luhn, Swedish personnummer and samordningsnummer, and, when asked for,
// e-mail addresses. It depends on nothing but the standard library.
//
// The framework's logger redacts with the defaults; an application with its
// own slog handler wraps it:
//
//	log := slog.New(redact.New(redact.Options{}).Handler(myHandler))
package redact

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Redacted replaces the whole value under a sensitive key.
const Redacted = "[REDACTED]"

// Options adds to the defaults.
type Options struct {
	// Keys are more sensitive keys, matched as the defaults are.
	Keys []string
	// Emails masks e-mail addresses too. Off by default: an address is often
	// what a log line is about.
	Emails bool
}

// Redactor masks values. Its methods are safe for concurrent use. The zero
// value and a nil *Redactor redact nothing.
type Redactor struct {
	on      bool
	words   map[string]bool // one word that makes a key sensitive
	phrases [][]string      // words in a row that do: "api key", "bank account number"
	emails  bool
}

// defaultWords are sensitive on their own, as any word of a key: password,
// user.password, refresh_token, clientSecret.
var defaultWords = []string{"password", "passwd", "passphrase", "secret", "token", "authorization",
	"cookie", "cvc", "cvv", "pan", "ssn", "personnummer", "samordningsnummer", "apikey", "pin"}

// defaultPhrases are sensitive as words in a row: api_key, cardNumber. Each
// is also sensitive written as one word: apikey, user.cardnumber.
var defaultPhrases = []string{"api key", "card number", "private key", "access key"}

// New returns a Redactor with the defaults and opts.
func New(opts Options) *Redactor {
	r := &Redactor{on: true, words: map[string]bool{}, emails: opts.Emails}
	for _, w := range defaultWords {
		r.words[w] = true
	}
	for _, k := range append(append([]string{}, defaultPhrases...), opts.Keys...) {
		ws := words(k)
		switch len(ws) {
		case 0:
		case 1:
			r.words[ws[0]] = true
		default:
			r.phrases = append(r.phrases, ws)
			r.words[strings.Join(ws, "")] = true
		}
	}
	return r
}

// Off redacts nothing, for an application that masks in its own way.
func Off() *Redactor { return &Redactor{} }

// words splits a key into lower-case words at separators and camelCase:
// "user.refresh_token" and "refreshToken" both give "refresh", "token".
func words(key string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(key)
	for i, c := range rs {
		switch {
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			flush()
		case unicode.IsUpper(c) && i > 0 && (unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]) && unicode.IsUpper(rs[i-1]))):
			flush()
			cur = append(cur, c)
		default:
			cur = append(cur, c)
		}
	}
	flush()
	return out
}

// Sensitive reports whether key's value is redacted whole.
func (r *Redactor) Sensitive(key string) bool {
	if r == nil || !r.on {
		return false
	}
	ws := words(key)
	for i, w := range ws {
		if r.words[w] {
			return true
		}
		for _, p := range r.phrases {
			if i+len(p) <= len(ws) && slices.Equal(ws[i:i+len(p)], p) {
				return true
			}
		}
	}
	return false
}

// Value is what may be logged for key = v: Redacted under a sensitive key,
// a string or an error's text with its PII masked, and anything else as it
// is.
func (r *Redactor) Value(key string, v any) any {
	if r == nil || !r.on {
		return v
	}
	if r.Sensitive(key) {
		return Redacted
	}
	switch x := v.(type) {
	case string:
		return r.String(x)
	case error:
		return r.String(x.Error())
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = r.Value(k, e)
		}
		return out
	}
	return v
}

var (
	digitRun  = regexp.MustCompile(`\d+(?:[ -]\d+)*`)
	pnrRun    = regexp.MustCompile(`(?:19|20)?\d{6}[-+]?\d{4}`)
	emailAddr = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
)

// String masks the card numbers, personnummer and, with Emails, e-mail
// addresses in s.
func (r *Redactor) String(s string) string {
	if r == nil || !r.on || s == "" {
		return s
	}
	// Personnummer first: one after another number would otherwise make a
	// span that passes Luhn as a card, which keeps its last four digits.
	s = replaceBounded(s, pnrRun, func(m string) (string, bool) {
		if !personnummer(m) {
			return "", false
		}
		return "[PERSONNUMMER]", true
	})
	s = replaceBounded(s, digitRun, maskCards)
	if r.emails {
		s = emailAddr.ReplaceAllStringFunc(s, func(m string) string {
			at := strings.IndexByte(m, '@')
			return m[:1] + "***" + m[at:]
		})
	}
	return s
}

// replaceBounded replaces the matches of re that fn accepts and that no
// digit touches on either side, so a run inside a longer number is left.
func replaceBounded(s string, re *regexp.Regexp, fn func(string) (string, bool)) string {
	idx := re.FindAllStringIndex(s, -1)
	if idx == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range idx {
		start, end := m[0], m[1]
		if (start > 0 && isDigit(s[start-1])) || (end < len(s) && isDigit(s[end])) {
			continue
		}
		repl, ok := fn(s[start:end])
		if !ok {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(repl)
		last = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// maskCards masks the card numbers in a run of digit groups separated by a
// space or a dash. A card is the longest span of whole groups, leftmost
// first, with 13 to 19 digits that pass Luhn: a span ends between groups, so
// "4242424242424242 2026" is a card and an expiry, while a card's digits
// inside a longer group are not a card.
func maskCards(run string) (string, bool) {
	type group struct{ start, end int }
	var groups []group
	for i := 0; i < len(run); {
		j := i
		for j < len(run) && isDigit(run[j]) {
			j++
		}
		groups = append(groups, group{i, j})
		i = j + 1
	}
	var b strings.Builder
	last, masked := 0, false
	for i := 0; i < len(groups); {
		found := 0
		for j := len(groups); j > i; j-- {
			span := run[groups[i].start:groups[j-1].end]
			if digits := onlyDigits(span); len(digits) >= 13 && len(digits) <= 19 && luhn(digits) {
				b.WriteString(run[last:groups[i].start])
				b.WriteString("[CARD ****" + digits[len(digits)-4:] + "]")
				last, masked, found = groups[j-1].end, true, j
				break
			}
		}
		if found > 0 {
			i = found
		} else {
			i++
		}
	}
	if !masked {
		return "", false
	}
	b.WriteString(run[last:])
	return b.String(), true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func onlyDigits(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if isDigit(s[i]) {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func luhn(digits string) bool {
	sum := 0
	for i := 0; i < len(digits); i++ {
		d := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return len(digits) > 0 && sum%10 == 0
}

// personnummer reports whether m is a personnummer or samordningsnummer:
// YYMMDD or YYYYMMDD, an optional - or +, four digits, a real date (the day
// plus 60 for a samordningsnummer) and a Luhn check over the last ten digits.
func personnummer(m string) bool {
	digits := onlyDigits(m)
	century := ""
	if len(digits) == 12 {
		century, digits = digits[:2], digits[2:]
	}
	if len(digits) != 10 || !luhn(digits) {
		return false
	}
	yy := int(digits[0]-'0')*10 + int(digits[1]-'0')
	month := int(digits[2]-'0')*10 + int(digits[3]-'0')
	day := int(digits[4]-'0')*10 + int(digits[5]-'0')
	if day > 60 {
		day -= 60
	}
	if month < 1 || month > 12 || day < 1 {
		return false
	}
	// Without a century, either may be meant; a day that exists in one of
	// them is a date.
	years := []int{1900 + yy, 2000 + yy}
	switch century {
	case "19":
		years = years[:1]
	case "20":
		years = years[1:]
	}
	for _, y := range years {
		if day <= time.Date(y, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day() {
			return true
		}
	}
	return false
}

// Handler wraps next so every record is redacted before next sees it: the
// message, each attribute (resolved, through groups) and the attributes
// added with With.
func (r *Redactor) Handler(next slog.Handler) slog.Handler {
	if r == nil || !r.on {
		return next
	}
	return &handler{r: r, next: next}
}

// handler keeps the open groups' names, "a.b." inside WithGroup("a") and
// WithGroup("b"), because a key under them is that key: password.raw.
type handler struct {
	r      *Redactor
	next   slog.Handler
	prefix string
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *handler) Handle(ctx context.Context, rec slog.Record) error {
	out := slog.NewRecord(rec.Time, rec.Level, h.r.String(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.r.attr(h.prefix, a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	red := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		red[i] = h.r.attr(h.prefix, a)
	}
	return &handler{r: h.r, next: h.next.WithAttrs(red), prefix: h.prefix}
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &handler{r: h.r, next: h.next.WithGroup(name), prefix: h.prefix + name + "."}
}

// Attr is a with its value redacted, through groups and LogValuers.
func (r *Redactor) Attr(a slog.Attr) slog.Attr { return r.attr("", a) }

// attr redacts a under the open groups in prefix: a key is sensitive with
// the names of the groups it is in.
func (r *Redactor) attr(prefix string, a slog.Attr) slog.Attr {
	if r == nil || !r.on {
		return a
	}
	if r.Sensitive(prefix + a.Key) {
		return slog.String(a.Key, Redacted)
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindGroup:
		group := v.Group()
		inner := prefix
		if a.Key != "" {
			inner += a.Key + "."
		}
		red := make([]slog.Attr, len(group))
		for i, g := range group {
			red[i] = r.attr(inner, g)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(red...)}
	case slog.KindString:
		return slog.String(a.Key, r.String(v.String()))
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return slog.String(a.Key, r.String(err.Error()))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}

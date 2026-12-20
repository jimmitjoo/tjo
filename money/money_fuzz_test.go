package money

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// plainDecimal is the grammar Parse documents, once ',' is read as '.': an
// optional '-', ASCII digits, and at most one '.' followed by digits. The
// oracle below reads only text in it, so a parser that took any syntax
// big.Rat takes ("5e3", "1/2", "+5") would not agree with it.
var plainDecimal = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// minorUnits is decimal, a plain "-123.45", in minor units of a currency
// with digits decimals, worked out with big.Rat and so apart from the
// parser. ok is false when decimal is not a whole number of minor units.
func minorUnits(decimal string, digits int) (int64, bool) {
	if !plainDecimal.MatchString(decimal) {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(decimal)
	if !ok {
		return 0, false
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil)))
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	return r.Num().Int64(), true
}

// numberOf is the number in what Format wrote, without the sign, the symbol
// or the code, so ParseLocale can read it.
func numberOf(formatted string, suffix bool) (string, bool) {
	neg := strings.HasPrefix(formatted, "\u2212")
	s := strings.TrimPrefix(formatted, "\u2212")
	if suffix {
		i := strings.LastIndex(s, "\u00a0")
		if i < 0 {
			return "", false
		}
		s = s[:i]
	} else {
		i := strings.IndexAny(s, "0123456789")
		if i < 0 {
			return "", false
		}
		s = s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s, true
}

// An amount typed into a form is the client's to choose, and it becomes
// money. Whatever the text, Parse and ParseLocale read exactly the amount it
// says or refuse it, and every amount comes back from what String, Format,
// JSON and the database column write for it (#181).
func FuzzParse(f *testing.F) {
	codes := make([]string, 0, len(currencies))
	for code := range currencies {
		codes = append(codes, code)
	}
	slices.Sort(codes)
	locales := []string{"sv-SE", "en-US", "de-DE", "fr-FR", "da", "ja", "pl", "xx"}

	for _, seed := range []string{
		"199.50", "199,5", "-0.01", "1,000", "1.000", "0.500", "1000.000",
		"1 234,50", "1\u00a0234,50", "1\u202f234,50", "1.234,50", "1,234.50",
		"\u22125", "--5", "+5", "5e3", "0x10", "9223372036854775807",
		"-92233720368547758.08", "92233720368547758.08", "", ".5", "5.", "1/2",
		"٣", "1,2,3", "0,500", "01.000",
	} {
		f.Add(seed, int64(19950), uint8(0), uint8(0))
	}
	f.Add("1.000", int64(math.MinInt64), uint8(slices.Index(codes, "KWD")), uint8(1))
	f.Add("1 000", int64(math.MaxInt64), uint8(slices.Index(codes, "ISK")), uint8(0))

	f.Fuzz(func(t *testing.T, s string, amount int64, codeAt, localeAt uint8) {
		code := codes[int(codeAt)%len(codes)]
		locale := locales[int(localeAt)%len(locales)]
		digits := currencies[code].digits
		_, conv := conventionFor(locale)

		if m, err := Parse(s, code); err == nil {
			plain := strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
			if want, ok := minorUnits(plain, digits); !ok || m.Amount != want || m.Currency != code {
				t.Fatalf("Parse(%q, %s) = %d, but the text says %d (%t)", s, code, m.Amount, want, ok)
			}
		}

		if m, err := ParseLocale(s, code, locale); err == nil {
			plain := strings.TrimSpace(s)
			for _, group := range []string{conv.group, "\u00a0", "\u202f", " "} {
				if group != conv.decimal {
					plain = strings.ReplaceAll(plain, group, "")
				}
			}
			plain = strings.NewReplacer(conv.decimal, ".", "\u2212", "-").Replace(plain)
			if want, ok := minorUnits(plain, digits); !ok || m.Amount != want || m.Currency != code {
				t.Fatalf("ParseLocale(%q, %s, %s) = %d, but the text says %d (%t)", s, code, locale, m.Amount, want, ok)
			}
			// Grouping, when written, is written as Format writes it: "1,23"
			// is not 123 in English.
			spaces := strings.NewReplacer("\u00a0", " ", "\u202f", " ")
			whole, _, _ := strings.Cut(spaces.Replace(strings.TrimSpace(s)), conv.decimal)
			whole = strings.TrimLeft(whole, "-\u2212")
			if strings.Contains(whole, spaces.Replace(conv.group)) {
				number, _ := numberOf(m.Format(locale), conv.suffix)
				formatted, _, _ := strings.Cut(spaces.Replace(strings.TrimLeft(number, "-")), conv.decimal)
				if whole != formatted {
					t.Fatalf("ParseLocale(%q, %s, %s) = %d, but Format groups it as %q", s, code, locale, m.Amount, formatted)
				}
			}
		}

		m := New(amount, code)
		if got, err := Parse(strings.TrimSuffix(m.String(), " "+code), code); err != nil {
			if !errors.Is(err, ErrAmbiguous) {
				t.Fatalf("Parse of String() %q: %v", m.String(), err)
			}
		} else if got != m {
			t.Fatalf("Parse of String() %q = %v, want %v", m.String(), got, m)
		}

		formatted := m.Format(locale)
		number, ok := numberOf(formatted, conv.suffix)
		if !ok {
			t.Fatalf("no number in Format(%s) = %q", locale, formatted)
		}
		if got, err := ParseLocale(number, code, locale); err != nil || got != m {
			t.Fatalf("ParseLocale of Format(%s) %q = %v, %v; want %v", locale, formatted, got, err, m)
		}

		var fromJSON Money
		if b, err := json.Marshal(m); err != nil {
			t.Fatal(err)
		} else if err := json.Unmarshal(b, &fromJSON); err != nil || fromJSON != m {
			t.Fatalf("JSON %s reads back as %v, %v; want %v", b, fromJSON, err, m)
		}

		var fromColumn Money
		if v, err := m.Value(); err != nil {
			t.Fatal(err)
		} else if err := fromColumn.Scan(v); err != nil || fromColumn != m {
			t.Fatalf("column value %v reads back as %v, %v; want %v", v, fromColumn, err, m)
		}
	})
}

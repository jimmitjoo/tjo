// Package money holds amounts as integer minor units with their currency, so
// an öre is never lost to floating point, two currencies are never added, and
// a discount split over order lines adds up to the discount.
//
//	price, _ := money.Parse("199.50", "SEK")  // 19950 öre
//	vat, _ := price.Percent(2500, money.HalfUp) // 25 %
//	total, _ := price.Add(vat)
//	total.Format("sv-SE")                     // "249,38 kr"
//	parts, _ := discount.Allocate(3, 1)       // three quarters and a quarter, summing exactly
//
// Only the standard library is imported, so a price links nothing else.
package money

import (
	"cmp"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

// Money is an amount in the currency's minor unit (öre, cent; yen have none).
// The zero value is no amount in no currency, and Add and Sub give it the
// other operand's currency, so a sum can start from var total money.Money.
type Money struct {
	Amount   int64
	Currency string
}

// ErrCurrencyMismatch is returned by arithmetic on two currencies.
var ErrCurrencyMismatch = errors.New("money: different currencies")

// ErrOverflow is returned when a result does not fit in int64 minor units,
// rather than wrapping into a wrong (perhaps negative) amount.
var ErrOverflow = errors.New("money: amount out of range")

// ErrUnknownCurrency is returned for a code this package does not know.
var ErrUnknownCurrency = errors.New("money: unknown currency")

// ErrAmbiguous is returned by Parse when a currency with at least three
// minor-unit digits receives an input whose only separator could be either a
// decimal point or a thousands separator (1 to 3 non-zero-leading digits
// followed by 3 digits, such as "1,000" or "1.255").
var ErrAmbiguous = errors.New("money: ambiguous amount")

// currency is what the package knows about an ISO 4217 code.
type currency struct {
	digits int    // minor-unit digits
	symbol string // as written next to the amount in the currency's own countries
}

var currencies = map[string]currency{
	"SEK": {2, "kr"}, "NOK": {2, "kr"}, "DKK": {2, "kr."}, "ISK": {0, "kr"},
	"EUR": {2, "€"}, "USD": {2, "$"}, "GBP": {2, "£"}, "CHF": {2, "CHF"},
	"PLN": {2, "zł"}, "CZK": {2, "Kč"}, "JPY": {0, "¥"}, "CNY": {2, "¥"},
	"CAD": {2, "$"}, "AUD": {2, "$"}, "NZD": {2, "$"}, "KWD": {3, "KD"},
}

// home is where a currency's symbol is unambiguous: elsewhere its code is
// written, so "$" in Stockholm is not mistaken for kronor or Canadian dollars.
var home = map[string][]string{
	"SEK": {"sv"}, "NOK": {"nb", "nn", "no"}, "DKK": {"da"}, "ISK": {"is"},
	"USD": {"en"}, "GBP": {"en"}, "PLN": {"pl"}, "CZK": {"cs"}, "JPY": {"ja", "en"},
	"EUR": {"de", "fr", "fi", "nl", "es", "it", "pt", "sv", "en", "da", "nb", "pl"},
}

// New returns minor units of currency. An unknown currency is caught by Parse,
// JSON and Scan; New trusts its caller, as a constant does.
func New(minor int64, currency string) Money { return Money{Amount: minor, Currency: currency} }

// Parse reads a decimal amount such as "199.50" or "199,5" without grouping.
// More decimals than the currency has is an error rather than a rounding.
//
// For a currency with at least three minor-unit digits (such as KWD), an input
// whose only separator could be thousands grouping (1 to 3 non-zero-leading
// digits followed by 3 digits, such as "1,000" or "1.000") is rejected with
// ErrAmbiguous: write the amount without grouping or use ParseLocale. Inputs
// that cannot be grouped thousands (such as "0.500" or "1000.000") parse as
// decimals.
func Parse(s, code string) (Money, error) {
	c, ok := currencies[code]
	if !ok {
		return Money{}, fmt.Errorf("%w: %q", ErrUnknownCurrency, code)
	}
	raw := strings.TrimSpace(s)
	norm := strings.ReplaceAll(raw, ",", ".")
	neg := strings.HasPrefix(norm, "-")
	norm = strings.TrimPrefix(norm, "-")
	whole, frac, dot := strings.Cut(norm, ".")
	if whole == "" || (dot && frac == "") || !isASCIIUint(whole) || !isASCIIUint(frac) || len(frac) > c.digits {
		return Money{}, fmt.Errorf("money: %q is not an amount in %s", raw, code)
	}
	if c.digits >= 3 && dot && len(frac) == 3 && isLeadingGroup(whole) {
		return Money{}, fmt.Errorf("%w: %q in %s (could be grouped thousands or three decimals: write without grouping or use ParseLocale with a locale)", ErrAmbiguous, raw, code)
	}
	return parseMinorUnits(raw, code, whole, frac, neg, c.digits)
}

// ParseLocale reads a numeric amount (without a currency symbol or code)
// formatted for locale, accepting only that locale's decimal separator and
// optional thousands grouping (so "1,000" in en-US is 1000 KWD while "1.000"
// is 1 KWD, and vice versa in de-DE). Uses the same locale conventions as
// Format; an unknown language reads as English.
func ParseLocale(s, code, locale string) (Money, error) {
	c, ok := currencies[code]
	if !ok {
		return Money{}, fmt.Errorf("%w: %q", ErrUnknownCurrency, code)
	}
	_, conv := conventionFor(locale)
	raw := strings.TrimSpace(s)
	rest := raw
	neg := false
	switch {
	case strings.HasPrefix(rest, "-"):
		neg = true
		rest = strings.TrimPrefix(rest, "-")
	case strings.HasPrefix(rest, "\u2212"):
		neg = true
		rest = strings.TrimPrefix(rest, "\u2212")
	}
	whole, frac, dot := strings.Cut(rest, conv.decimal)
	if whole == "" || (dot && frac == "") || !isASCIIUint(frac) || len(frac) > c.digits {
		return Money{}, fmt.Errorf("money: %q is not an amount in %s (%s)", raw, code, locale)
	}
	wholeDigits, ok := stripLocaleGrouping(whole, conv.group)
	if !ok {
		return Money{}, fmt.Errorf("money: %q is not an amount in %s (%s)", raw, code, locale)
	}
	return parseMinorUnits(raw, code, wholeDigits, frac, neg, c.digits)
}

func parseMinorUnits(raw, code, whole, frac string, neg bool, digits int) (Money, error) {
	padded := whole + frac + strings.Repeat("0", digits-len(frac))
	if neg {
		padded = "-" + padded
	}
	n, err := strconv.ParseInt(padded, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return Money{}, fmt.Errorf("%w: %q in %s", ErrOverflow, raw, code)
		}
		return Money{}, fmt.Errorf("money: %q is not an amount in %s", raw, code)
	}
	return Money{Amount: n, Currency: code}, nil
}

func stripLocaleGrouping(whole, group string) (string, bool) {
	norm := whole
	if group == "\u00a0" || group == "\u202f" {
		norm = strings.ReplaceAll(norm, "\u00a0", " ")
		norm = strings.ReplaceAll(norm, "\u202f", " ")
		group = " "
	}
	if !strings.Contains(norm, group) {
		if !isASCIIUint(norm) {
			return "", false
		}
		return norm, true
	}
	parts := strings.Split(norm, group)
	// First group must be 1..3 digits and non-zero so a misplaced decimal
	// like "0,500" in en-US is rejected instead of read as 500.
	if !isLeadingGroup(parts[0]) || !isASCIIUint(parts[0]) {
		return "", false
	}
	var b strings.Builder
	b.WriteString(parts[0])
	for _, p := range parts[1:] {
		if len(p) != 3 || !isASCIIUint(p) {
			return "", false
		}
		b.WriteString(p)
	}
	return b.String(), true
}

// isLeadingGroup reports whether s can be the first group before a thousands
// separator: 1 to 3 digits and not starting with '0'.
func isLeadingGroup(s string) bool {
	return len(s) >= 1 && len(s) <= 3 && s[0] != '0'
}

func isASCIIUint(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Add returns m + o.
func (m Money) Add(o Money) (Money, error) {
	code, err := common(m, o)
	if err != nil {
		return Money{}, err
	}
	r := m.Amount + o.Amount
	if (o.Amount > 0 && r < m.Amount) || (o.Amount < 0 && r > m.Amount) {
		return Money{}, ErrOverflow
	}
	return Money{Amount: r, Currency: code}, nil
}

// Sub returns m - o.
func (m Money) Sub(o Money) (Money, error) {
	code, err := common(m, o)
	if err != nil {
		return Money{}, err
	}
	r := m.Amount - o.Amount
	if (o.Amount > 0 && r > m.Amount) || (o.Amount < 0 && r < m.Amount) {
		return Money{}, ErrOverflow
	}
	return Money{Amount: r, Currency: code}, nil
}

// common is the currency of m and o; the zero value takes the other's.
func common(m, o Money) (string, error) {
	switch {
	case m == Money{}:
		return o.Currency, nil
	case o == Money{} || m.Currency == o.Currency:
		return m.Currency, nil
	}
	return "", fmt.Errorf("%w: %s and %s", ErrCurrencyMismatch, m.Currency, o.Currency)
}

// Mul returns m times n, as for a quantity.
func (m Money) Mul(n int64) (Money, error) {
	r := new(big.Int).Mul(big.NewInt(m.Amount), big.NewInt(n))
	if !r.IsInt64() {
		return Money{}, ErrOverflow
	}
	return Money{Amount: r.Int64(), Currency: m.Currency}, nil
}

// Rounding decides where a result between two minor units goes.
type Rounding int

const (
	HalfUp   Rounding = iota // half away from zero: 2.5 -> 3, -2.5 -> -3
	HalfEven                 // banker's: 2.5 -> 2, 3.5 -> 4
	Down                     // toward zero
	Up                       // away from zero
)

// Percent returns bp basis points of m (2500 is 25 %), rounded with r.
func (m Money) Percent(bp int64, r Rounding) (Money, error) {
	n, ok := divRound(m.Amount, bp, 10000, r)
	if !ok {
		return Money{}, ErrOverflow
	}
	return Money{Amount: n, Currency: m.Currency}, nil
}

// Ratio returns m*num/den rounded once with r, exactly: VAT included in a
// gross price is gross.Ratio(2500, 12500, r) at 25 %.
func (m Money) Ratio(num, den int64, r Rounding) (Money, error) {
	if den == 0 {
		return Money{}, errors.New("money: division by zero")
	}
	n, ok := divRound(m.Amount, num, den, r)
	if !ok {
		return Money{}, ErrOverflow
	}
	return Money{Amount: n, Currency: m.Currency}, nil
}

// divRound returns a*b/d rounded with r, exactly, and whether it fits int64.
func divRound(a, b, d int64, r Rounding) (int64, bool) {
	num := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	q, rem := new(big.Int).QuoRem(num, big.NewInt(d), new(big.Int)) // truncated toward zero
	if rem.Sign() == 0 {
		return q.Int64(), q.IsInt64()
	}
	away := num.Sign() * sign(d) // the direction away from zero
	twice := new(big.Int).Abs(new(big.Int).Mul(rem, big.NewInt(2)))
	cmp := twice.Cmp(new(big.Int).Abs(big.NewInt(d)))
	bump := false
	switch r {
	case Up:
		bump = true
	case HalfUp:
		bump = cmp >= 0
	case HalfEven:
		bump = cmp > 0 || (cmp == 0 && q.Bit(0) == 1)
	}
	if bump {
		q.Add(q, big.NewInt(int64(away)))
	}
	return q.Int64(), q.IsInt64()
}

// Allocate splits m by ratios without losing a minor unit using the
// largest-remainder method: each part is rounded toward zero and the remaining
// units go one at a time to the parts with the largest fractional remainder
// (|amount * ratio mod total|), breaking ties in order and skipping zero
// ratios. Every part stays strictly within one minor unit of its exact share.
// Use it to spread a discount or shipping over order lines.
func (m Money) Allocate(ratios ...int64) ([]Money, error) {
	var total int64
	for _, r := range ratios {
		if r < 0 {
			return nil, errors.New("money: a negative ratio")
		}
		if total > math.MaxInt64-r {
			return nil, ErrOverflow
		}
		total += r
	}
	if total == 0 {
		return nil, errors.New("money: ratios sum to zero")
	}

	type partRemainder struct {
		index int
		rem   *big.Int // |amount * ratio mod total|, strictly positive
	}

	bigAmount := big.NewInt(m.Amount)
	bigTotal := big.NewInt(total)
	parts := make([]Money, len(ratios))
	order := make([]partRemainder, 0, len(ratios))
	var given int64

	for i, r := range ratios {
		if r == 0 {
			parts[i] = Money{Amount: 0, Currency: m.Currency}
			continue
		}
		num := new(big.Int).Mul(bigAmount, big.NewInt(r))
		q, rem := new(big.Int).QuoRem(num, bigTotal, new(big.Int))
		share := q.Int64() // |share| <= |m.Amount|, always fits int64
		parts[i] = Money{Amount: share, Currency: m.Currency}
		given += share
		if rem.Sign() != 0 {
			rem.Abs(rem)
			order = append(order, partRemainder{index: i, rem: rem})
		}
	}

	left := m.Amount - given
	if left == 0 {
		return parts, nil
	}

	slices.SortFunc(order, func(a, b partRemainder) int {
		if c := b.rem.Cmp(a.rem); c != 0 {
			return c
		}
		return cmp.Compare(a.index, b.index)
	})

	step := int64(1)
	count := int(left)
	if left < 0 {
		step = -1
		count = int(-left)
	}
	// |left| = |sum(rem_i)| / total < len(order), so count <= len(order) holds
	// unconditionally and every bumped part receives at most one unit.
	for i := 0; i < count; i++ {
		parts[order[i].index].Amount += step
	}
	return parts, nil
}

// conventions per language: separators and where the symbol goes.
type convention struct {
	decimal, group string
	suffix         bool // "1 234,50 kr" rather than "$1,234.50"
}

var conventions = map[string]convention{
	"sv": {",", "\u00a0", true}, "nb": {",", "\u00a0", true}, "nn": {",", "\u00a0", true}, "no": {",", "\u00a0", true},
	"da": {",", ".", true}, "fi": {",", "\u00a0", true}, "de": {",", ".", true}, "fr": {",", "\u202f", true},
	"es": {",", ".", true}, "it": {",", ".", true}, "nl": {",", ".", true}, "pl": {",", "\u00a0", true},
	"cs": {",", "\u00a0", true}, "is": {",", ".", true}, "pt": {",", ".", true},
	"en": {".", ",", false}, "ja": {".", ",", false},
}

func conventionFor(locale string) (string, convention) {
	b, _, _ := strings.Cut(strings.ToLower(strings.ReplaceAll(locale, "_", "-")), "-")
	if conv, ok := conventions[b]; ok {
		return b, conv
	}
	return "en", conventions["en"]
}

// Format writes m the way readers of locale ("sv-SE", "en", the tag of an
// i18n.Printer) expect: "1 234,50 kr" in Swedish, "$1,234.50" in English. A
// currency foreign to the language is written with its code ("SEK 1,234.50"),
// so "$" in Stockholm is not mistaken for anything. Spaces are non-breaking,
// so an amount never wraps across lines. An unknown language reads as English.
func (m Money) Format(locale string) string {
	b, conv := conventionFor(locale)
	c, known := currencies[m.Currency]
	if !known {
		c = currency{digits: 2, symbol: m.Currency}
	}

	abs := uint64(m.Amount) // as uint64, so -MinInt64 does not overflow
	sign := ""
	if m.Amount < 0 {
		abs, sign = -abs, "\u2212" // a minus sign, not a hyphen
	}
	digits := strconv.FormatUint(abs, 10)
	if len(digits) <= c.digits {
		digits = strings.Repeat("0", c.digits-len(digits)+1) + digits
	}
	whole, frac := digits[:len(digits)-c.digits], digits[len(digits)-c.digits:]
	var g strings.Builder
	for i, d := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			g.WriteString(conv.group)
		}
		g.WriteRune(d)
	}
	number := g.String()
	if c.digits > 0 {
		number += conv.decimal + frac
	}

	symbol, local := m.Currency, false
	for _, l := range home[m.Currency] {
		if l == b {
			symbol, local = c.symbol, true
		}
	}
	switch {
	case conv.suffix:
		return sign + number + "\u00a0" + symbol
	case local:
		return sign + symbol + number
	default:
		return sign + symbol + "\u00a0" + number
	}
}

// String is the amount with its code, for logs: "199.50 SEK".
func (m Money) String() string {
	c, ok := currencies[m.Currency]
	if !ok || c.digits == 0 {
		return strconv.FormatInt(m.Amount, 10) + " " + m.Currency
	}
	p := new(big.Rat).SetFrac64(m.Amount, pow10(c.digits))
	return p.FloatString(c.digits) + " " + m.Currency
}

func pow10(n int) int64 {
	p := int64(1)
	for i := 0; i < n; i++ {
		p *= 10
	}
	return p
}

type jsonMoney struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// MarshalJSON writes {"amount": minor units, "currency": code}. An unknown
// currency is refused here, where it was made, rather than by the reader.
func (m Money) MarshalJSON() ([]byte, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	return json.Marshal(jsonMoney(m))
}

// check refuses an unknown currency; the zero value is allowed, so that
// everything written can be read back.
func (m Money) check() error {
	if _, ok := currencies[m.Currency]; !ok && m != (Money{}) {
		return fmt.Errorf("%w: %q", ErrUnknownCurrency, m.Currency)
	}
	return nil
}

// UnmarshalJSON reads what MarshalJSON writes and refuses unknown currencies.
func (m *Money) UnmarshalJSON(b []byte) error {
	var j jsonMoney
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	v := Money(j)
	if err := v.check(); err != nil {
		return err
	}
	*m = v
	return nil
}

// Value stores m in one text column as "SEK:19950". Two columns (an integer
// amount and a currency code) are better for sums and ranges in SQL; this is
// for a single field that is only read back whole. The zero value is NULL.
func (m Money) Value() (driver.Value, error) {
	if m == (Money{}) {
		return nil, nil
	}
	if err := m.check(); err != nil {
		return nil, err
	}
	return m.Currency + ":" + strconv.FormatInt(m.Amount, 10), nil
}

// Scan reads what Value stores; NULL is the zero value.
func (m *Money) Scan(src any) error {
	var s string
	switch v := src.(type) {
	case nil:
		*m = Money{}
		return nil
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("money: cannot scan %T", src)
	}
	code, amount, ok := strings.Cut(s, ":")
	n, err := strconv.ParseInt(amount, 10, 64)
	if !ok || err != nil {
		return fmt.Errorf("money: %q is not a stored amount", s)
	}
	if _, known := currencies[code]; !known {
		return fmt.Errorf("%w: %q", ErrUnknownCurrency, code)
	}
	*m = Money{n, code}
	return nil
}

func sign(n int64) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

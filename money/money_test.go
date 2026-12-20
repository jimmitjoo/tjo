package money_test

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"math/rand/v2"
	"os/exec"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/money"
)

func sek(minor int64) money.Money { return money.New(minor, "SEK") }

func TestParseIsExact(t *testing.T) {
	for in, want := range map[string]int64{"199.50": 19950, "199,5": 19950, "0.01": 1, "-12.30": -1230, "1000": 100000} {
		m, err := money.Parse(in, "SEK")
		if err != nil || m.Amount != want {
			t.Errorf("Parse(%q) = %v, %v; want %d", in, m.Amount, err, want)
		}
	}
	for _, bad := range []string{"199.", "1.005", "", "-", ".5", "1.2.3", "1 000", "+5"} {
		if _, err := money.Parse(bad, "SEK"); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
	if _, err := money.Parse("1.005", "SEK"); err == nil {
		t.Error("three decimals in SEK parsed: öre would be lost")
	}
	if m, err := money.Parse("1500", "JPY"); err != nil || m.Amount != 1500 {
		t.Errorf("JPY has no minor unit: %v %v", m, err)
	}
	if _, err := money.Parse("12", "XXX"); err == nil {
		t.Error("an unknown currency parsed")
	}
}

// Regression (#361): money.Parse must round-trip math.MinInt64 (as formatted by
// String) across 0-, 2-, and 3-decimal currencies, and quote negative inputs
// with their minus sign intact in error messages.
func TestParseMinInt64RoundTripAndErrorQuoting(t *testing.T) {
	for _, code := range []string{"JPY", "SEK", "KWD"} {
		for _, amount := range []int64{math.MinInt64, math.MinInt64 + 1, math.MaxInt64 - 1, math.MaxInt64} {
			want := money.New(amount, code)
			num, _, _ := strings.Cut(want.String(), " ")
			got, err := money.Parse(num, code)
			if err != nil || got != want {
				t.Errorf("%s (%d): Parse(%q) = %v, %v; want %v", code, amount, num, got, err, want)
			}
		}
	}

	overflowCases := []struct {
		in, code string
	}{
		{"-9223372036854775809", "JPY"},
		{"-92233720368547758.09", "SEK"},
		{"-9223372036854775.809", "KWD"},
		{"9223372036854775808", "JPY"},
		{"92233720368547758.08", "SEK"},
		{"9223372036854775.808", "KWD"},
	}
	for _, tc := range overflowCases {
		_, err := money.Parse(tc.in, tc.code)
		if !errors.Is(err, money.ErrOverflow) {
			t.Errorf("Parse(%q, %s) err = %v; want ErrOverflow", tc.in, tc.code, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.in) {
			t.Errorf("Parse(%q, %s) err = %q; want original signed input quoted", tc.in, tc.code, err.Error())
		}
	}

	if _, err := money.Parse("-1.005", "SEK"); err == nil || !strings.Contains(err.Error(), `"-1.005"`) {
		t.Errorf("Parse(\"-1.005\", SEK) err = %v; want error quoting \"-1.005\"", err)
	}
}

func TestParseThreeDecimalCurrencyRejectsAmbiguous(t *testing.T) {
	for _, in := range []string{"1,000", "1.000", "12,500", "123,456", "-1,000", "-1.000", "1.255"} {
		if _, err := money.Parse(in, "SEK"); err == nil {
			t.Fatalf("SEK %q accepted; expected precision error", in)
		}
		m, err := money.Parse(in, "KWD")
		if err == nil {
			t.Errorf("Parse(%q, KWD) = %s (%d fils); want ambiguous error", in, m, m.Amount)
			continue
		}
		if !errors.Is(err, money.ErrAmbiguous) {
			t.Errorf("Parse(%q, KWD) err = %v; want ErrAmbiguous", in, err)
		}
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "ambiguous") {
			t.Errorf("Parse(%q, KWD) err = %q; want error mentioning ambiguous", in, err)
		}
		if !strings.Contains(msg, "grouping") || !strings.Contains(msg, "locale") {
			t.Errorf("Parse(%q, KWD) err = %q; want guidance about grouping and locale", in, err)
		}
	}

	// Unambiguous three-decimal inputs still parse (including amounts whose
	// whole part cannot be a leading thousands group, such as 0.* or 4+ digits).
	for in, want := range map[string]int64{
		"1000":      1_000_000,
		"1000.000":  1_000_000,
		"12345.500": 12_345_500,
		"1000.5":    1_000_500,
		"1000.50":   1_000_500,
		"1000,5":    1_000_500,
		"1.5":       1_500,
		"1.25":      1_250,
		"-1.5":      -1_500,
		"0":         0,
		"0.5":       500,
		"0.05":      50,
		"0.500":     500,
		"0,750":     750,
		"-0.500":    -500,
	} {
		m, err := money.Parse(in, "KWD")
		if err != nil || m.Amount != want {
			t.Errorf("Parse(%q, KWD) = %v, %v; want %d", in, m, err, want)
		}
	}

	// Malformed inputs fail as invalid amounts, not as ambiguous.
	for _, bad := range []string{"1.23a", "abc.123", "1.2.3", "1,234.500", "1.0000", "", "-"} {
		_, err := money.Parse(bad, "KWD")
		if err == nil {
			t.Errorf("Parse(%q, KWD) accepted", bad)
			continue
		}
		if errors.Is(err, money.ErrAmbiguous) || strings.Contains(strings.ToLower(err.Error()), "ambiguous") {
			t.Errorf("Parse(%q, KWD) err = %q; malformed input should not be reported as ambiguous", bad, err)
		}
	}
}

func TestParseLocale(t *testing.T) {
	valid := []struct {
		in, code, locale string
		want             int64
	}{
		{"1,000", "KWD", "en-US", 1_000_000},
		{"1.000", "KWD", "en-US", 1_000},
		{"1,234.567", "KWD", "en-US", 1_234_567},
		{"-1,234.567", "KWD", "en-US", -1_234_567},
		{"\u22121,234.567", "KWD", "en-US", -1_234_567},
		{"0.500", "KWD", "en-US", 500},
		{"1000.5", "KWD", "en-US", 1_000_500},
		{"1,000", "JPY", "en-US", 1_000},
		{"1,234,567.89", "USD", "en-US", 123_456_789},

		{"1.000", "KWD", "de-DE", 1_000_000},
		{"1,000", "KWD", "de-DE", 1_000},
		{"1.234,567", "KWD", "de-DE", 1_234_567},
		{"1.000", "JPY", "de-DE", 1_000},
		{"0,500", "KWD", "de-DE", 500},

		{"1 000,500", "KWD", "sv-SE", 1_000_500},
		{"1\u00a0000,500", "KWD", "sv-SE", 1_000_500},
		{"1,255", "KWD", "sv-SE", 1_255},
		{"1000,5", "SEK", "sv-SE", 100_050},

		{"1\u202f234,500", "KWD", "fr-FR", 1_234_500},
		{"1 234,500", "KWD", "fr-FR", 1_234_500},

		// Unknown and empty locales fall back to English, matching Format.
		{"1,000.500", "KWD", "", 1_000_500},
		{"1,000.500", "KWD", "zz-ZZ", 1_000_500},

		// Exact int64 boundary.
		{"-92233720368547758.08", "SEK", "en-US", math.MinInt64},
	}
	for _, tc := range valid {
		m, err := money.ParseLocale(tc.in, tc.code, tc.locale)
		if err != nil || m.Amount != tc.want || m.Currency != tc.code {
			t.Errorf("ParseLocale(%q, %q, %q) = %v, %v; want %d %s", tc.in, tc.code, tc.locale, m, err, tc.want, tc.code)
		}
	}

	invalid := []struct {
		in, code, locale string
	}{
		{"199,50", "SEK", "en-US"},     // comma is grouping, not decimal, in en-US
		{"0,500", "KWD", "en-US"},      // leading zero in grouped integer
		{"1234,000", "KWD", "en-US"},   // four digits before first group separator
		{"1,23", "KWD", "en-US"},       // short group
		{"1,2345.00", "USD", "en-US"},  // four-digit group
		{"1,,000", "KWD", "en-US"},     // empty group
		{",000", "KWD", "en-US"},       // missing leading group
		{"1.000", "JPY", "en-US"},      // decimal in zero-decimal currency
		{"1.234,50", "EUR", "en-US"},   // German separators under en-US
		{"1,234.5678", "KWD", "en-US"}, // too many decimals
		{"199.50", "EUR", "de-DE"},     // dot is grouping, not decimal, in de-DE
		{"0.500", "KWD", "de-DE"},      // leading zero in grouped integer
		{"1,000", "JPY", "de-DE"},      // decimal in zero-decimal currency
		{"1,234.50", "EUR", "de-DE"},   // English separators under de-DE
		{"1.000", "KWD", "sv-SE"},      // dot is neither decimal nor group in sv-SE
		{"1 00", "KWD", "sv-SE"},       // short space group
		{"1,000.50", "KWD", "sv-SE"},   // dot in fractional part
		{"", "KWD", "en-US"},
		{"-", "KWD", "en-US"},
		{".5", "KWD", "en-US"},
		{"1.", "KWD", "en-US"},
		{"$1,000.00", "USD", "en-US"},   // currency symbols are not accepted
		{"1 000,00 kr", "SEK", "sv-SE"}, // currency symbols are not accepted
	}
	for _, tc := range invalid {
		if m, err := money.ParseLocale(tc.in, tc.code, tc.locale); err == nil {
			t.Errorf("ParseLocale(%q, %q, %q) = %v; want error", tc.in, tc.code, tc.locale, m)
		}
	}

	if _, err := money.ParseLocale("1,000", "XXX", "en-US"); !errors.Is(err, money.ErrUnknownCurrency) {
		t.Errorf("unknown currency err = %v; want ErrUnknownCurrency", err)
	}
	if _, err := money.ParseLocale("99999999999999999999", "SEK", "en-US"); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("overflow err = %v; want ErrOverflow", err)
	}
}

func TestArithmeticRefusesMixedCurrencies(t *testing.T) {
	var cart money.Money // a sum may start from the zero value
	cart, err := cart.Add(sek(100))
	if err != nil || cart != sek(100) {
		t.Fatalf("zero + 1 kr = %v, %v", cart, err)
	}
	sum, err := sek(100).Add(sek(250))
	if err != nil || sum.Amount != 350 {
		t.Fatalf("Add = %v, %v", sum, err)
	}
	if _, err := sek(100).Add(money.New(100, "EUR")); !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Fatalf("SEK + EUR: err = %v", err)
	}
	if _, err := sek(100).Sub(money.New(100, "EUR")); !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Fatalf("SEK - EUR: err = %v", err)
	}
}

// A quantity from a request must not wrap a total into a negative price.
func TestOverflowIsAnError(t *testing.T) {
	if _, err := sek(math.MaxInt64 / 2).Mul(3); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("Mul: err = %v", err)
	}
	if _, err := sek(math.MaxInt64).Add(sek(1)); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("Add: err = %v", err)
	}
	if _, err := sek(math.MinInt64).Sub(sek(1)); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("Sub: err = %v", err)
	}
	if _, err := sek(math.MaxInt64).Percent(20000, money.HalfUp); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("Percent: err = %v", err)
	}
	if _, err := sek(100).Allocate(math.MaxInt64, 1); err == nil {
		t.Error("ratios summing past int64 allocated")
	}
	if m, err := sek(1999).Mul(3); err != nil || m.Amount != 5997 {
		t.Errorf("Mul(3) = %v, %v", m, err)
	}
}

// Allocation never loses or invents a minor unit, whatever the split.
func TestAllocationAlwaysSumsToTheOriginal(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 5000; i++ {
		total := sek(r.Int64N(10_000_000) - 1_000_000)
		ratios := make([]int64, 1+r.IntN(7))
		for j := range ratios {
			ratios[j] = r.Int64N(100)
		}
		ratios[0]++ // at least one non-zero
		parts, err := total.Allocate(ratios...)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, p := range parts {
			sum += p.Amount
		}
		if sum != total.Amount {
			t.Fatalf("%d split %v = %v sums to %d", total.Amount, ratios, parts, sum)
		}
	}
	parts, _ := sek(1000).Allocate(1, 1, 1)
	if parts[0].Amount != 334 || parts[1].Amount != 333 || parts[2].Amount != 333 {
		t.Fatalf("10 kr in three = %v", parts)
	}
}

// Regression (#360): Allocate uses the largest-remainder method so remaining
// minor units go to the parts with the largest fractional remainder (ties in
// order, skipping zero ratios and exact shares).
func TestAllocateRemainderGoesToLargestFraction(t *testing.T) {
	parts, err := sek(3).Allocate(2, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	got := []int64{parts[0].Amount, parts[1].Amount, parts[2].Amount}
	if got[0] != 1 || got[1] != 1 || got[2] != 1 {
		t.Errorf("Allocate(3; 2, 1, 1) = %v, want [1 1 1]", got)
	}

	// Symmetric for negative amounts (refunds).
	negParts, err := sek(-3).Allocate(2, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	negGot := []int64{negParts[0].Amount, negParts[1].Amount, negParts[2].Amount}
	if negGot[0] != -1 || negGot[1] != -1 || negGot[2] != -1 {
		t.Errorf("Allocate(-3; 2, 1, 1) = %v, want [-1 -1 -1]", negGot)
	}

	// A part whose exact share is a whole number must never receive an extra unit.
	parts, err = sek(-609615).Allocate(93640, 26408, 83179, 64456, 0, 70992)
	if err != nil {
		t.Fatal(err)
	}
	if parts[0].Amount != -168552 {
		t.Errorf("part with exact share -168552 got %d", parts[0].Amount)
	}
	if parts[4].Amount != 0 {
		t.Errorf("zero-ratio part got %d, want 0", parts[4].Amount)
	}

	// Extreme int64 amounts with large ratios must not overflow.
	for _, amount := range []int64{math.MaxInt64, math.MinInt64, math.MaxInt64 - 1, math.MinInt64 + 1} {
		ratios := []int64{1 << 40, (1 << 40) + 1, 0, (1 << 40) + 2}
		ext, err := sek(amount).Allocate(ratios...)
		if err != nil {
			t.Fatalf("Allocate(%d, %v): %v", amount, ratios, err)
		}
		assertAllocationProperties(t, amount, ratios, ext)
	}
}

// Property (#360): for every split, Allocate sums exactly to m.Amount, gives 0
// to zero ratios, keeps every part strictly within 1 minor unit of its exact
// rational share, and awards remainder units strictly by largest remainder
// (ties broken by index).
func TestAllocatePropertyLargestRemainderAndExactSum(t *testing.T) {
	r := rand.New(rand.NewPCG(360, 42))
	for i := 0; i < 5000; i++ {
		var amount int64
		switch i % 5 {
		case 0:
			amount = r.Int64N(200) - 100
		case 1:
			amount = r.Int64N(10_000_000) - 5_000_000
		case 2:
			amount = math.MaxInt64 - r.Int64N(1000)
		case 3:
			amount = math.MinInt64 + r.Int64N(1000)
		default:
			amount = 0
		}
		ratios := make([]int64, 1+r.IntN(8))
		for j := range ratios {
			if i%5 == 2 || i%5 == 3 {
				ratios[j] = r.Int64N(1 << 40)
			} else {
				ratios[j] = r.Int64N(100_000)
			}
		}
		ratios[r.IntN(len(ratios))]++ // ensure total > 0

		parts, err := sek(amount).Allocate(ratios...)
		if err != nil {
			t.Fatalf("case %d (%d, %v): %v", i, amount, ratios, err)
		}
		assertAllocationProperties(t, amount, ratios, parts)
	}
}

func assertAllocationProperties(t *testing.T, amount int64, ratios []int64, parts []money.Money) {
	t.Helper()
	if len(parts) != len(ratios) {
		t.Fatalf("len(parts) = %d, want %d", len(parts), len(ratios))
	}
	var total int64
	for _, r := range ratios {
		total += r
	}
	bigTotal := big.NewInt(total)
	bigAmount := big.NewInt(amount)

	sum := new(big.Int)
	type info struct {
		idx    int
		rem    *big.Int
		bumped bool
	}
	var nonZero []info
	for i, r := range ratios {
		sum.Add(sum, big.NewInt(parts[i].Amount))
		if r == 0 && parts[i].Amount != 0 {
			t.Fatalf("amount=%d ratios=%v: zero-ratio part[%d]=%d, want 0", amount, ratios, i, parts[i].Amount)
		}
		num := new(big.Int).Mul(bigAmount, big.NewInt(r))
		q, rem := new(big.Int).QuoRem(num, bigTotal, new(big.Int))
		rem.Abs(rem)

		// Strict < 1 minor unit distance: |part*total - amount*ratio| < total.
		scaled := new(big.Int).Mul(big.NewInt(parts[i].Amount), bigTotal)
		diff := new(big.Int).Abs(new(big.Int).Sub(scaled, num))
		if diff.Cmp(bigTotal) >= 0 {
			t.Fatalf("amount=%d ratios=%v: part[%d]=%d is >= 1 unit from exact share (|diff|=%s >= total=%d)",
				amount, ratios, i, parts[i].Amount, diff, total)
		}
		if rem.Sign() == 0 {
			if parts[i].Amount != q.Int64() {
				t.Fatalf("amount=%d ratios=%v: exact part[%d]=%d, want %d", amount, ratios, i, parts[i].Amount, q.Int64())
			}
		} else {
			nonZero = append(nonZero, info{
				idx:    i,
				rem:    rem,
				bumped: parts[i].Amount != q.Int64(),
			})
		}
	}
	if sum.Cmp(bigAmount) != 0 {
		t.Fatalf("amount=%d ratios=%v: sum=%s, want %d", amount, ratios, sum, amount)
	}
	// Every bumped part must have a remainder >= every unbumped part (ties by index).
	for _, a := range nonZero {
		if !a.bumped {
			continue
		}
		for _, b := range nonZero {
			if b.bumped {
				continue
			}
			c := a.rem.Cmp(b.rem)
			if c < 0 || (c == 0 && a.idx > b.idx) {
				t.Fatalf("amount=%d ratios=%v: bumped part[%d] (rem=%s) ahead of unbumped part[%d] (rem=%s)",
					amount, ratios, a.idx, a.rem, b.idx, b.rem)
			}
		}
	}
}

// A percentage in basis points (2500 = 25 %), rounded as asked.
func TestPercentAndRounding(t *testing.T) {
	for _, c := range []struct {
		amount, bp int64
		mode       money.Rounding
		want       int64
	}{
		{1999, 2500, money.HalfUp, 500},   // 499.75 öre
		{1999, 2500, money.Down, 499},     //
		{250, 1000, money.HalfEven, 25},   // 25.0
		{5, 5000, money.HalfEven, 2},      // 2.5 -> 2
		{15, 1000, money.HalfEven, 2},     // 1.5 -> 2
		{-1999, 2500, money.HalfUp, -500}, // symmetric for refunds
	} {
		if got, _ := sek(c.amount).Percent(c.bp, c.mode); got.Amount != c.want {
			t.Errorf("%d * %d bp (%v) = %d, want %d", c.amount, c.bp, c.mode, got.Amount, c.want)
		}
	}
}

func TestFormatting(t *testing.T) {
	for _, c := range []struct {
		m    money.Money
		tag  string
		want string // "_" is a non-breaking space, so an amount never wraps
	}{
		{sek(123450), "sv-SE", "1_234,50_kr"},
		{sek(-123450), "sv-SE", "−1_234,50_kr"},
		{sek(5), "sv", "0,05_kr"},
		{money.New(123450, "EUR"), "sv-SE", "1_234,50_€"},
		{money.New(123450, "USD"), "sv-SE", "1_234,50_USD"},
		{money.New(123450, "USD"), "en-US", "$1,234.50"},
		{money.New(-123450, "USD"), "en-US", "−$1,234.50"},
		{sek(123450), "en-US", "SEK_1,234.50"},
		{money.New(1235, "JPY"), "en-US", "¥1,235"},
		{money.New(123450, "EUR"), "de-DE", "1.234,50_€"},
		{sek(123450), "de-DE", "1.234,50_SEK"},
		{money.New(123450, "EUR"), "de_AT", "1.234,50_€"},
		{money.New(123450, "EUR"), "", "€1,234.50"},
		{sek(math.MinInt64), "sv", "−92_233_720_368_547_758,08_kr"},
	} {
		want := strings.ReplaceAll(c.want, "_", "\u00a0")
		if got := c.m.Format(c.tag); got != want {
			t.Errorf("%v in %s = %q, want %q", c.m, c.tag, got, want)
		}
	}
}

func TestJSONAndDatabaseRoundTrip(t *testing.T) {
	m := sek(19950)
	b, err := json.Marshal(m)
	if err != nil || string(b) != `{"amount":19950,"currency":"SEK"}` {
		t.Fatalf("json = %s, %v", b, err)
	}
	var back money.Money
	if err := json.Unmarshal(b, &back); err != nil || back != m {
		t.Fatalf("back = %v, %v", back, err)
	}
	if err := json.Unmarshal([]byte(`{"amount":1,"currency":"XXX"}`), &back); err == nil {
		t.Fatal("an unknown currency decoded")
	}

	// What is written can be read back: the zero value included, and an
	// unknown currency refused on the way in, not discovered on the way out.
	var zero money.Money
	if b, err := json.Marshal(zero); err != nil || json.Unmarshal(b, &back) != nil || back != zero {
		t.Fatalf("zero value through JSON: %s, %v -> %v", b, err, back)
	}
	if v, err := zero.Value(); err != nil || v != nil {
		t.Fatalf("zero value stored as %v, %v; want NULL", v, err)
	}
	back = sek(1)
	if err := back.Scan(nil); err != nil || back != zero {
		t.Fatalf("NULL scanned as %v, %v", back, err)
	}
	if _, err := money.New(100, "XXX").Value(); !errors.Is(err, money.ErrUnknownCurrency) {
		t.Fatalf("an unknown currency stored: %v", err)
	}
	if _, err := json.Marshal(money.New(100, "XXX")); err == nil {
		t.Fatal("an unknown currency encoded")
	}

	v, err := m.Value()
	if err != nil {
		t.Fatal(err)
	}
	var scanned money.Money
	if err := scanned.Scan(v); err != nil || scanned != m {
		t.Fatalf("scanned = %v, %v (stored %v)", scanned, err, v)
	}
}

// The issue's constraint: an opt-in package with nothing beyond the standard
// library, so a shop that only wants prices links nothing else.
func TestOnlyTheStandardLibrary(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}
	out, err := exec.Command(gobin, "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep != "github.com/jimmitjoo/tjo/money" {
			t.Errorf("money links %s", dep)
		}
	}
}

// Ratio is a*num/den rounded once: inclusive VAT is gross*25/125.
func TestRatio(t *testing.T) {
	if m, err := sek(19900).Ratio(2500, 12500, money.HalfUp); err != nil || m.Amount != 3980 {
		t.Fatalf("199 kr * 25/125 = %v, %v", m, err)
	}
	// The sign of the denominator counts: 5 * 1/-2 = -2.5, away from zero -3.
	for _, c := range []struct{ amount, num, den, want int64 }{
		{5, 1, -2, -3}, {-5, 1, -2, 3}, {5, -1, 2, -3}, {-5, -1, -2, -3},
	} {
		if m, _ := sek(c.amount).Ratio(c.num, c.den, money.HalfUp); m.Amount != c.want {
			t.Errorf("%d * %d/%d = %d, want %d", c.amount, c.num, c.den, m.Amount, c.want)
		}
	}
	if _, err := sek(1).Ratio(1, 0, money.HalfUp); err == nil {
		t.Fatal("division by zero")
	}
}

package money_test

import (
	"encoding/json"
	"errors"
	"math"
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

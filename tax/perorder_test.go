package tax_test

import (
	"math/big"
	"math/rand/v2"
	"testing"

	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/tax"
)

// exactVAT is the VAT a base carries at rate, unrounded.
func exactVAT(base int64, rate tax.Rate, inclusive bool) *big.Rat {
	if inclusive {
		return big.NewRat(base*rate, 10000+rate)
	}
	return big.NewRat(base*rate, 10000)
}

// offByAUnitOrMore reports whether vat is a whole minor unit or more from
// exact, or on the other side of zero from it.
func offByAUnitOrMore(vat int64, exact *big.Rat) bool {
	v := new(big.Rat).SetInt64(vat)
	if v.Sign()*exact.Sign() < 0 {
		return true
	}
	diff := new(big.Rat).Sub(v, exact)
	return diff.Abs(diff).Cmp(big.NewRat(1, 1)) >= 0
}

// Rounded once per rate, an order's VAT is shared out over its lines so that
// every line stays within a minor unit of its own exact VAT. It used to go
// whole onto the largest line: 40 lines of 0,50 kr excl. gave the first
// -0,07 kr VAT on a positive line, and an invoice the same article at two
// prices (#341).
func TestPerOrderLineVATStaysWithinAUnitOfExact(t *testing.T) {
	for _, tc := range []struct {
		name      string
		price     int64
		n         int
		inclusive bool
	}{
		{"40 lines at 4,50 excl", 450, 40, false},
		{"40 lines at 0,50 excl", 50, 40, false},
		{"30 lines at 1,10 excl", 110, 30, false},
		{"25 lines at 2,98 incl", 298, 25, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := make([]tax.Line, tc.n)
			for i := range lines {
				lines[i] = tax.Line{Price: sek(tc.price), Quantity: 1, Rate: 2500}
			}
			b, err := tax.Calculate(lines, tax.Options{PerOrder: true, Inclusive: tc.inclusive})
			if err != nil {
				t.Fatal(err)
			}
			exact := exactVAT(tc.price, 2500, tc.inclusive)
			for k, l := range b.Lines {
				if offByAUnitOrMore(l.VAT.Amount, exact) {
					t.Errorf("line %d: VAT %v, exact %s öre; order VAT %v", k, l.VAT, exact.FloatString(2), b.VAT)
				}
			}
		})
	}
}

// The same for any order: lines of either sign, every rate, every rounding,
// prices with and without VAT. Each line is within a unit of its exact VAT and
// on its side of zero, and each rate's lines sum to the VAT rounded once over
// the rate.
func TestPerOrderSharesAreLargestRemainder(t *testing.T) {
	r := rand.New(rand.NewPCG(341, 1))
	rates := []int64{2500, 1200, 600, 0}
	roundings := []money.Rounding{money.HalfUp, money.HalfEven, money.Down, money.Up}
	for i := 0; i < 5000; i++ {
		lines := make([]tax.Line, 1+r.IntN(40))
		for j := range lines {
			lines[j] = tax.Line{Price: sek(r.Int64N(2000) - 400), Quantity: 1 + r.Int64N(3), Rate: rates[r.IntN(len(rates))]}
		}
		opt := tax.Options{PerOrder: true, Inclusive: r.IntN(2) == 0, Rounding: roundings[r.IntN(len(roundings))]}
		b, err := tax.Calculate(lines, opt)
		if err != nil {
			t.Fatal(err)
		}
		sums := map[tax.Rate]money.Money{}
		for j, l := range b.Lines {
			base := lines[j].Price.Amount * lines[j].Quantity
			if exact := exactVAT(base, lines[j].Rate, opt.Inclusive); offByAUnitOrMore(l.VAT.Amount, exact) {
				t.Fatalf("line %d of %+v: VAT %v, exact %s (%+v)", j, lines, l.VAT, exact.FloatString(3), opt)
			}
			s, err := sums[l.Rate].Add(sek(base))
			if err != nil {
				t.Fatal(err)
			}
			sums[l.Rate] = s
		}
		if a, c, ok := outOfOrder(lines, b, opt); !ok {
			t.Fatalf("line %d got an öre over its exact VAT ahead of line %d, which rounding took as much or more from and comes first (%+v, %+v)", a, c, lines, opt)
		}
		for _, g := range b.Rates {
			want := onceOver(t, sums[g.Rate], g.Rate, opt)
			if g.VAT.Amount != want {
				t.Fatalf("rate %d: VAT %v, rounded once over the rate %d (%+v)", g.Rate, g.VAT, want, opt)
			}
		}
	}
}

// onceOver is the VAT of base at rate, rounded once with opt's rounding.
func onceOver(t *testing.T, base money.Money, rate tax.Rate, opt tax.Options) int64 {
	t.Helper()
	var v money.Money
	var err error
	if opt.Inclusive {
		v, err = base.Ratio(rate, 10000+rate, opt.Rounding)
	} else {
		v, err = base.Percent(rate, opt.Rounding)
	}
	if err != nil {
		t.Fatal(err)
	}
	return v.Amount
}

// outOfOrder checks that the öre went to the right lines: within a rate, a
// line rounded up never has a smaller remainder than one rounded down, nor an
// equal one and a later place. It returns the first pair that breaks this.
func outOfOrder(lines []tax.Line, b tax.Breakdown, opt tax.Options) (up, down int, ok bool) {
	type share struct {
		rem *big.Rat
		up  bool
	}
	shares := make([]share, len(lines))
	for i, l := range lines {
		exact := exactVAT(l.Price.Amount*l.Quantity, l.Rate, opt.Inclusive)
		floor := new(big.Int).Div(exact.Num(), exact.Denom()) // Euclidean: rounds down
		rem := new(big.Rat).Sub(exact, new(big.Rat).SetInt(floor))
		shares[i] = share{rem: rem, up: b.Lines[i].VAT.Amount > floor.Int64()}
	}
	for a := range lines {
		for c := range lines {
			if lines[a].Rate != lines[c].Rate || !shares[a].up || shares[c].up {
				continue
			}
			if cmp := shares[a].rem.Cmp(shares[c].rem); cmp < 0 || (cmp == 0 && a > c) {
				return a, c, false
			}
		}
	}
	return 0, 0, true
}

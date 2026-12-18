package tax_test

import (
	"errors"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/tax"
)

func sek(minor int64) money.Money { return money.New(minor, "SEK") }

func TestSwedishRatesExclusive(t *testing.T) {
	b, err := tax.Calculate([]tax.Line{
		{Price: sek(10000), Quantity: 1, Rate: 2500},
		{Price: sek(10000), Quantity: 1, Rate: 1200},
		{Price: sek(10000), Quantity: 1, Rate: 600},
	}, tax.Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{2500, 1200, 600}
	for i, l := range b.Lines {
		if l.Net.Amount != 10000 || l.VAT.Amount != want[i] || l.Gross.Amount != 10000+want[i] {
			t.Errorf("line %d = %+v", i, l)
		}
	}
	if b.Net.Amount != 30000 || b.VAT.Amount != 4300 || b.Gross.Amount != 34300 {
		t.Errorf("totals = %v %v %v", b.Net, b.VAT, b.Gross)
	}
	if len(b.Rates) != 3 || b.Rates[0].Rate != 2500 || b.Rates[2].Rate != 600 || b.Rates[1].VAT.Amount != 1200 {
		t.Errorf("per rate = %+v", b.Rates)
	}
}

// Consumers see prices with VAT; the VAT is the part of the price it makes up.
func TestSwedishRatesInclusive(t *testing.T) {
	for _, c := range []struct{ gross, rate, vat int64 }{
		{12500, 2500, 2500}, {11200, 1200, 1200}, {10600, 600, 600},
		{19900, 2500, 3980}, // 199 kr: 39.80 kr VAT
		{4990, 1200, 535},   // 49.90 kr: 5.346... -> 5.35 kr
	} {
		b, err := tax.Calculate([]tax.Line{{Price: sek(c.gross), Quantity: 1, Rate: c.rate}}, tax.Options{Inclusive: true})
		if err != nil {
			t.Fatal(err)
		}
		if b.VAT.Amount != c.vat || b.Gross.Amount != c.gross || b.Net.Amount != c.gross-c.vat {
			t.Errorf("%d öre incl. %d bp: net %v vat %v gross %v", c.gross, c.rate, b.Net, b.VAT, b.Gross)
		}
	}
}

// Three 10-öre lines at 25 %: rounded per line each VAT is 2.5 -> 3 öre (9
// in all); rounded once per order it is 7.5 -> 8.
func TestRoundingPerLineAndPerOrder(t *testing.T) {
	lines := []tax.Line{{Price: sek(10), Quantity: 1, Rate: 2500}, {Price: sek(10), Quantity: 1, Rate: 2500}, {Price: sek(10), Quantity: 1, Rate: 2500}}
	perLine, _ := tax.Calculate(lines, tax.Options{})
	perOrder, _ := tax.Calculate(lines, tax.Options{PerOrder: true})
	if perLine.VAT.Amount != 9 || perOrder.VAT.Amount != 8 {
		t.Fatalf("per line %v, per order %v", perLine.VAT, perOrder.VAT)
	}
	var sum int64
	for _, l := range perOrder.Lines {
		sum += l.VAT.Amount
	}
	if sum != 8 {
		t.Fatalf("per-order line VATs sum to %d, not the order's 8", sum)
	}
}

func TestReverseCharge(t *testing.T) {
	b, err := tax.Calculate([]tax.Line{{Price: sek(10000), Quantity: 2, Rate: 2500}}, tax.Options{ReverseCharge: true})
	if err != nil {
		t.Fatal(err)
	}
	if !b.ReverseCharge || b.VAT.Amount != 0 || b.Net.Amount != 20000 || b.Gross.Amount != 20000 {
		t.Fatalf("reverse charge = %+v", b)
	}
	// Prices shown with VAT: the business pays the price without it.
	b, _ = tax.Calculate([]tax.Line{{Price: sek(12500), Quantity: 1, Rate: 2500}}, tax.Options{ReverseCharge: true, Inclusive: true})
	if b.Net.Amount != 10000 || b.VAT.Amount != 0 || b.Gross.Amount != 10000 {
		t.Fatalf("reverse charge on an inclusive price = %+v", b)
	}
}

// Whatever the lines, net + VAT is gross on every line, every rate and the
// order, and the lines add up to the totals: a receipt never disagrees with
// itself by an öre.
func TestBreakdownAlwaysAddsUp(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	rates := []int64{2500, 1200, 600, 0}
	for i := 0; i < 3000; i++ {
		lines := make([]tax.Line, 1+r.IntN(8))
		for j := range lines {
			lines[j] = tax.Line{Price: sek(r.Int64N(200000) - 20000), Quantity: 1 + r.Int64N(5), Rate: rates[r.IntN(4)]}
		}
		opt := tax.Options{Inclusive: r.IntN(2) == 0, PerOrder: r.IntN(2) == 0}
		b, err := tax.Calculate(lines, opt)
		if err != nil {
			t.Fatal(err)
		}
		var net, vat, gross int64
		for _, l := range b.Lines {
			if l.Net.Amount+l.VAT.Amount != l.Gross.Amount {
				t.Fatalf("line %+v does not add up (%+v)", l, opt)
			}
			net, vat, gross = net+l.Net.Amount, vat+l.VAT.Amount, gross+l.Gross.Amount
		}
		var rnet, rvat int64
		for _, g := range b.Rates {
			if g.Net.Amount+g.VAT.Amount != g.Gross.Amount {
				t.Fatalf("rate %+v does not add up", g)
			}
			rnet, rvat = rnet+g.Net.Amount, rvat+g.VAT.Amount
		}
		if net != b.Net.Amount || vat != b.VAT.Amount || gross != b.Gross.Amount || rnet != net || rvat != vat {
			t.Fatalf("totals %v/%v/%v, lines %d/%d/%d, rates %d/%d (%+v)", b.Net, b.VAT, b.Gross, net, vat, gross, rnet, rvat, opt)
		}
	}
}

func TestErrors(t *testing.T) {
	if _, err := tax.Calculate([]tax.Line{{Price: sek(100), Quantity: 1, Rate: 2500}, {Price: money.New(100, "EUR"), Quantity: 1, Rate: 2500}}, tax.Options{}); !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Errorf("mixed currencies: %v", err)
	}
	if _, err := tax.Calculate([]tax.Line{{Price: sek(1 << 62), Quantity: 4, Rate: 2500}}, tax.Options{}); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("overflow: %v", err)
	}
	// The line fits, its VAT fits, and net + VAT does not: an error, not a
	// wrapped negative gross.
	if _, err := tax.Calculate([]tax.Line{{Price: sek(math.MaxInt64 / 10 * 9), Quantity: 1, Rate: 2500}}, tax.Options{}); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("gross overflow: %v", err)
	}
	for _, rate := range []tax.Rate{-1, 10001, math.MaxInt64} {
		if _, err := tax.Calculate([]tax.Line{{Price: sek(100), Quantity: 1, Rate: rate}}, tax.Options{Inclusive: true}); err == nil {
			t.Errorf("rate %d calculated", rate)
		}
	}
}

// Rates are the application's data: looked up by country and category.
func TestRateLookup(t *testing.T) {
	rates := tax.Rates{
		{Country: "SE", Category: "standard", Rate: 2500},
		{Country: "SE", Category: "food", Rate: 1200},
		{Country: "DE", Category: "standard", Rate: 1900},
	}
	if r, err := rates.Find("se", "food"); err != nil || r != 1200 {
		t.Errorf("SE food = %d, %v", r, err)
	}
	if _, err := rates.Find("FI", "standard"); !errors.Is(err, tax.ErrNoRate) {
		t.Errorf("missing rate: %v", err)
	}
}

// Package tax computes VAT on money.Money: rates per country and category as
// data the application owns, prices with or without VAT, rounding per line or
// once per order, reverse charge, and a breakdown per rate for receipts.
//
// It does arithmetic, not law: which rate applies to what, when OSS or
// reverse charge applies, and what a receipt must say are the application's
// (and its accountant's) decisions. See docs/tax.md.
package tax

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/jimmitjoo/tjo/money"
)

// Rate is a VAT rate in basis points: 2500 is 25 %, 600 is 6 %.
type Rate = int64

// ErrNoRate is returned by Find when no rate is configured.
var ErrNoRate = errors.New("tax: no rate for country and category")

// RateEntry is one configured rate.
type RateEntry struct {
	Country  string // ISO 3166-1 alpha-2, "SE"
	Category string // the application's own names: "standard", "food", "books"
	Rate     Rate
}

// Rates is the application's table of rates, from config or a seeded table.
type Rates []RateEntry

// Find returns the rate for a country (case-insensitive) and category.
func (rs Rates) Find(country, category string) (Rate, error) {
	for _, r := range rs {
		if strings.EqualFold(r.Country, country) && r.Category == category {
			return r.Rate, nil
		}
	}
	return 0, fmt.Errorf("%w: %s %q", ErrNoRate, country, category)
}

// Line is one order line: a unit price, a quantity and its rate.
type Line struct {
	Price    money.Money
	Quantity int64
	Rate     Rate
}

// Options says how prices are given and how VAT is rounded.
type Options struct {
	// Inclusive means prices include VAT, as shown to consumers. Otherwise
	// they exclude it, as shown to businesses.
	Inclusive bool
	// PerOrder rounds VAT once per rate over the whole order instead of once
	// per line; line VATs are then shares that sum to the order's.
	PerOrder bool
	// ReverseCharge charges no VAT: the buyer accounts for it. With
	// Inclusive prices, the VAT they contain is removed.
	ReverseCharge bool
	// Rounding defaults to money.HalfUp.
	Rounding money.Rounding
}

// Amounts are net (without VAT), VAT and gross (with VAT).
type Amounts struct {
	Net, VAT, Gross money.Money
}

// LineResult is a line's amounts at its rate.
type LineResult struct {
	Rate Rate
	Amounts
}

// RateTotal is one rate's share of the order, for the receipt's VAT table.
type RateTotal struct {
	Rate Rate
	Amounts
}

// Breakdown is a computed order. Net + VAT = Gross holds on every line, every
// rate and the order, and the lines sum to the totals.
type Breakdown struct {
	Lines         []LineResult
	Rates         []RateTotal // highest rate first
	ReverseCharge bool
	Amounts
}

// Calculate computes VAT for lines in one currency.
func Calculate(lines []Line, opt Options) (Breakdown, error) {
	b := Breakdown{Lines: make([]LineResult, len(lines)), ReverseCharge: opt.ReverseCharge}
	groups := map[Rate][]int{} // line indexes per rate
	bases := make([]money.Money, len(lines))
	for i, l := range lines {
		if l.Rate < 0 || l.Rate > 10000 {
			return Breakdown{}, fmt.Errorf("tax: rate %d is not between 0 and 10000 basis points", l.Rate)
		}
		base, err := l.Price.Mul(l.Quantity)
		if err != nil {
			return Breakdown{}, err
		}
		if i > 0 && base.Currency != bases[0].Currency {
			return Breakdown{}, fmt.Errorf("%w: %s and %s", money.ErrCurrencyMismatch, bases[0].Currency, base.Currency)
		}
		bases[i] = base
		groups[l.Rate] = append(groups[l.Rate], i)
	}

	rates := make([]Rate, 0, len(groups))
	for r := range groups {
		rates = append(rates, r)
	}
	sort.Slice(rates, func(i, j int) bool { return rates[i] > rates[j] })

	for _, rate := range rates {
		idx := groups[rate]
		vats, err := lineVATs(bases, idx, rate, opt)
		if err != nil {
			return Breakdown{}, err
		}

		g := RateTotal{Rate: rate}
		for k, i := range idx {
			a, err := amounts(bases[i], vats[k], opt)
			if err != nil {
				return Breakdown{}, err
			}
			b.Lines[i] = LineResult{Rate: rate, Amounts: a}
			if err := add(&g.Amounts, a); err != nil {
				return Breakdown{}, err
			}
		}
		b.Rates = append(b.Rates, g)
		if err := add(&b.Amounts, g.Amounts); err != nil {
			return Breakdown{}, err
		}
	}
	return b, nil
}

// vatOf is the VAT a base carries at rate: base*rate on a net price, the part
// base*rate/(1+rate) of a gross one.
func vatOf(base money.Money, rate Rate, opt Options) (money.Money, error) {
	if opt.Inclusive {
		return base.Ratio(rate, 10000+rate, opt.Rounding)
	}
	return base.Percent(rate, opt.Rounding)
}

// lineVATs is the VAT of each line in idx at rate: rounded line by line, or
// with PerOrder the VAT rounded once over the rate, shared out over them.
func lineVATs(bases []money.Money, idx []int, rate Rate, opt Options) ([]money.Money, error) {
	vats := make([]money.Money, len(idx))
	if !opt.PerOrder {
		for k, i := range idx {
			v, err := vatOf(bases[i], rate, opt)
			if err != nil {
				return nil, err
			}
			vats[k] = v
		}
		return vats, nil
	}

	var sum money.Money
	for _, i := range idx {
		var err error
		if sum, err = sum.Add(bases[i]); err != nil {
			return nil, err
		}
	}
	total, err := vatOf(sum, rate, opt)
	if err != nil {
		return nil, err
	}

	// Largest remainder. Each line gets its exact VAT rounded down, and the
	// units still missing from total go one each to the lines that rounding
	// took the most from, the first line on a tie. Every line then stays
	// within a unit of its exact VAT and on its side of zero. The whole
	// difference used to go onto the largest line, which could give a
	// positive line negative VAT (#341).
	den := big.NewInt(10000)
	if opt.Inclusive {
		den.SetInt64(10000 + rate)
	}
	rems := make([]int64, len(idx))
	left := total.Amount
	for k, i := range idx {
		exact := new(big.Int).Mul(big.NewInt(bases[i].Amount), big.NewInt(rate))
		q, m := exact.DivMod(exact, den, new(big.Int))    // floor, and 0 <= m < den
		vats[k] = money.New(q.Int64(), bases[i].Currency) // |q| <= |base|
		rems[k] = m.Int64()
		left -= q.Int64()
	}
	if left < 0 || left > int64(len(idx)) {
		return nil, fmt.Errorf("tax: %d units to share over %d lines", left, len(idx))
	}
	order := make([]int, len(idx))
	for k := range order {
		order[k] = k
	}
	sort.SliceStable(order, func(a, b int) bool { return rems[order[a]] > rems[order[b]] })
	for _, k := range order[:left] {
		vats[k].Amount++
	}
	return vats, nil
}

// amounts turns a base and its VAT into net, VAT and gross. Under reverse
// charge no VAT is charged, and an inclusive price loses the VAT it held.
func amounts(base, vat money.Money, opt Options) (Amounts, error) {
	net, gross := base, base
	var err error
	if opt.Inclusive {
		net, err = base.Sub(vat)
	} else {
		gross, err = base.Add(vat)
	}
	if err != nil {
		return Amounts{}, err
	}
	if opt.ReverseCharge {
		return Amounts{Net: net, VAT: money.New(0, base.Currency), Gross: net}, nil
	}
	return Amounts{Net: net, VAT: vat, Gross: gross}, nil
}

func add(to *Amounts, a Amounts) error {
	var err error
	if to.Net, err = to.Net.Add(a.Net); err != nil {
		return err
	}
	if to.VAT, err = to.VAT.Add(a.VAT); err != nil {
		return err
	}
	to.Gross, err = to.Gross.Add(a.Gross)
	return err
}

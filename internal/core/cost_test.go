package core

import (
	"testing"
	"time"
)

func price(e, ti, flat, vat int64, es, ts int) CDRTariff {
	return CDRTariff{ID: "T", EnergyPrice: e, TimePrice: ti, FlatFee: flat, VAT: vat, EnergyStepSize: es, TimeStepSize: ts}
}

func TestCost(t *testing.T) {
	t.Parallel()

	const (
		min = time.Minute
	)
	tests := []struct {
		name     string
		tariff   CDRTariff
		energyWh int
		duration time.Duration
		// before and tax are total_cost's; energy, timeCost and fixed the components'
		// before_taxes, -1 where the component must be absent.
		before, tax, energy, timeCost, fixed int64
		timeE4                               int64
	}{
		// mod_tariffs.asciidoc, "Simple Tariff example € 0.25 per kWh": "10% VAT.
		// Billed per 1 Wh. This tariff will result in costs of € 5.00 (excl.
		// VAT) or € 5.50 (incl. VAT) when 20 kWh are charged."
		{name: "spec example 0.25 per kWh, 20 kWh, 10% VAT", tariff: price(2500, 0, 0, 100000, 1, 1),
			energyWh: 20000, duration: 30 * min, before: 50000, tax: 5000, energy: 50000, timeCost: -1, fixed: -1, timeE4: 5000},
		// PriceComponent, step_size: "If someone charges their EV with 115.2 Wh,
		// then they are billed for 116 Wh, resulting in total cost of € 0.029."
		// Our register is whole Wh, so 115 Wh: 0.25 * 115 / 1000 = 0.02875 -> 0.0288.
		{name: "whole Wh at 0.25 per kWh", tariff: price(2500, 0, 0, 0, 1, 1),
			energyWh: 115, duration: min, before: 288, energy: 288, timeCost: -1, fixed: -1, timeE4: 167},
		// "When step_size = 25 ... billed for 101 to 125 Wh: € 0.031." 115 Wh
		// is billed as 125 Wh.
		{name: "energy step 25 Wh", tariff: price(2500, 0, 0, 0, 25, 1),
			energyWh: 115, duration: min, before: 313, energy: 313, timeCost: -1, fixed: -1, timeE4: 167},
		// "When step_size = 500, then the same amount will be billed for 1 to
		// 500 Wh: € 0.125."
		{name: "energy step 500 Wh", tariff: price(2500, 0, 0, 0, 500, 1),
			energyWh: 115, duration: min, before: 1250, energy: 1250, timeCost: -1, fixed: -1, timeE4: 167},
		// mod_cdrs.asciidoc, step_size: "a total of 5.4 kWh is charged. The
		// step_size rounds this up to 5.5 kWh total." at step 500 Wh, 0.20/kWh.
		{name: "5.4 kWh in steps of 500 Wh", tariff: price(2000, 0, 0, 0, 500, 1),
			energyWh: 5400, duration: time.Hour, before: 11000, energy: 11000, timeCost: -1, fixed: -1, timeE4: 10000},
		// An exact multiple is not rounded up.
		{name: "exact multiple of the step", tariff: price(2000, 0, 0, 0, 500, 1),
			energyWh: 5500, duration: time.Hour, before: 11000, energy: 11000, timeCost: -1, fixed: -1, timeE4: 10000},
		// mod_tariffs.asciidoc, "Tariff example 2 euro per hour": per hour, step 60 s:
		// 25 minutes are 25 steps of 60 s, 2.00 * 1500 / 3600 = 0.8333.
		{name: "time price per hour", tariff: price(0, 20000, 0, 0, 1, 60),
			energyWh: 0, duration: 25 * min, before: 8333, energy: -1, timeCost: 8333, fixed: -1, timeE4: 4167},
		// PriceComponent: "if type is TIME and step_size has a value of 300 ...
		// If 6 minutes were consumed, 10 minutes (2 blocks) will be billed."
		{name: "time in steps of 300 s", tariff: price(0, 60000, 0, 0, 1, 300),
			energyWh: 0, duration: 6 * min, before: 10000, energy: -1, timeCost: 10000, fixed: -1, timeE4: 1000},
		// One second over a step bills the next one.
		{name: "one second over a step", tariff: price(0, 60000, 0, 0, 1, 300),
			energyWh: 0, duration: 5*min + time.Second, before: 10000, energy: -1, timeCost: 10000, fixed: -1, timeE4: 836},
		{name: "exactly on a step", tariff: price(0, 60000, 0, 0, 1, 300),
			energyWh: 0, duration: 5 * min, before: 5000, energy: -1, timeCost: 5000, fixed: -1, timeE4: 833},
		{name: "flat fee only, with VAT", tariff: price(0, 0, 10000, 190000, 1, 1),
			energyWh: 500, duration: min, before: 10000, tax: 1900, energy: -1, timeCost: -1, fixed: 10000, timeE4: 167},
		// Awkward decimals: 0.3333 per kWh * 1.234 kWh = 0.41131... -> 0.4113,
		// VAT 7.7 % of 0.4113 = 0.031670 -> 0.0317.
		{name: "awkward decimals", tariff: price(3333, 0, 0, 77000, 1, 1),
			energyWh: 1234, duration: min, before: 4113, tax: 317, energy: 4113, timeCost: -1, fixed: -1, timeE4: 167},
		// Half rounds up: 0.0001 * 5 Wh / 1000 = 0.0000005 -> 0; 5000 Wh at 0.0001 is 0.0005.
		{name: "below the unit rounds down", tariff: price(1, 0, 0, 0, 1, 1),
			energyWh: 5, duration: min, before: 0, energy: 0, timeCost: -1, fixed: -1, timeE4: 167},
		{name: "exactly half rounds up", tariff: price(1, 0, 0, 0, 1, 1),
			energyWh: 5000, duration: min, before: 5, energy: 5, timeCost: -1, fixed: -1, timeE4: 167},
		{name: "zero energy", tariff: price(3500, 0, 0, 190000, 1, 1),
			energyWh: 0, duration: 2 * time.Second, before: 0, energy: 0, timeCost: -1, fixed: -1, timeE4: 6},
		{name: "zero duration", tariff: price(0, 20000, 0, 0, 1, 1),
			energyWh: 0, duration: 0, before: 0, energy: -1, timeCost: 0, fixed: -1, timeE4: 0},
		{name: "free of charge", tariff: price(0, 0, 0, 0, 1, 1),
			energyWh: 12345, duration: time.Hour, before: 0, energy: -1, timeCost: -1, fixed: -1, timeE4: 10000},
		{name: "all three components", tariff: price(3000, 12000, 5000, 190000, 100, 60),
			// 7.3 kWh billed 7.3 (step 100 Wh); 61 s billed as 120 s.
			// energy 0.30*7.3 = 2.19; time 1.20 * 120/3600 = 0.04; fixed 0.50.
			energyWh: 7300, duration: 61 * time.Second, before: 27300, tax: 5187, energy: 21900, timeCost: 400, fixed: 5000, timeE4: 169},
		// A step size left at 0 in a hand-built config is 1.
		{name: "step size zero is one", tariff: price(2500, 0, 0, 0, 0, 0),
			energyWh: 115, duration: min, before: 288, energy: 288, timeCost: -1, fixed: -1, timeE4: 167},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := tc.tariff.Cost(tc.energyWh, tc.duration)
			if c.Total.BeforeTaxes != tc.before {
				t.Errorf("total before taxes = %d, want %d", c.Total.BeforeTaxes, tc.before)
			}
			var tax int64
			for _, x := range c.Total.Taxes {
				tax += x.Amount
			}
			if tax != tc.tax {
				t.Errorf("total tax = %d, want %d", tax, tc.tax)
			}
			if c.TimeE4 != tc.timeE4 {
				t.Errorf("total_time = %d, want %d", c.TimeE4, tc.timeE4)
			}
			for name, got := range map[string]struct {
				p    *Price
				want int64
			}{"energy": {c.Energy, tc.energy}, "time": {c.Time, tc.timeCost}, "fixed": {c.Fixed, tc.fixed}} {
				switch {
				case got.want < 0 && got.p != nil:
					t.Errorf("%s cost is %+v, want none", name, *got.p)
				case got.want >= 0 && got.p == nil:
					t.Errorf("%s cost is missing, want %d", name, got.want)
				case got.p != nil && got.p.BeforeTaxes != got.want:
					t.Errorf("%s cost = %d, want %d", name, got.p.BeforeTaxes, got.want)
				}
			}
			// total_cost is the sum of the components, exactly.
			var sum int64
			for _, p := range []*Price{c.Energy, c.Time, c.Fixed} {
				if p != nil {
					sum += p.BeforeTaxes
				}
			}
			if sum != c.Total.BeforeTaxes {
				t.Errorf("components add up to %d, total is %d", sum, c.Total.BeforeTaxes)
			}
		})
	}
}

// Every Price is the tax of its own before_taxes, rounded once, however many
// components there are.
func TestPriceTaxIsOfItsOwnBeforeTaxes(t *testing.T) {
	t.Parallel()
	tariff := price(3333, 7777, 1111, 190000, 1, 1)
	c := tariff.Cost(12345, 4321*time.Second)
	for name, p := range map[string]*Price{"energy": c.Energy, "time": c.Time, "fixed": c.Fixed, "total": &c.Total} {
		if want := roundDiv(p.BeforeTaxes, 190000, 1_000_000); p.Taxes[0].Amount != want {
			t.Errorf("%s: tax = %d, want %d", name, p.Taxes[0].Amount, want)
		}
	}
}

func TestPriceNegated(t *testing.T) {
	t.Parallel()
	p := Price{BeforeTaxes: 1000, Taxes: []Tax{{Name: "VAT", Percentage: 190000, Amount: 190}}}
	n := p.Negated()
	if n.BeforeTaxes != -1000 || n.Taxes[0].Amount != -190 || n.Taxes[0].Percentage != 190000 {
		t.Errorf("negated = %+v", n)
	}
	if p.Taxes[0].Amount != 190 {
		t.Error("Negated changed the original")
	}
	if p.Total() != 1190 || n.Total() != -1190 {
		t.Errorf("totals = %d, %d", p.Total(), n.Total())
	}
}

func TestRoundDiv(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ a, b, c, want int64 }{
		{1, 1, 2, 1}, {1, 1, 3, 0}, {2, 1, 3, 1}, {-1, 1, 2, -1}, {-1, 1, 3, 0}, {7, 3, 1, 21},
		{1 << 40, 1 << 20, 1 << 10, 1 << 50},
	} {
		if got := roundDiv(tc.a, tc.b, tc.c); got != tc.want {
			t.Errorf("roundDiv(%d, %d, %d) = %d, want %d", tc.a, tc.b, tc.c, got, tc.want)
		}
	}
}

func TestSplitTimeAddsUp(t *testing.T) {
	t.Parallel()
	for _, ms := range [][]int64{{1000, 1000, 1000}, {123456, 7, 99999}, {500}, {0, 0}, {360, 359, 361, 1}} {
		var sum int64
		for _, d := range ms {
			sum += d
		}
		total := roundDiv(sum, 1, 360)
		got := splitTime(total, ms)
		var s int64
		for i, g := range got {
			s += g
			if exact := ms[i] / 360; g < exact || g > exact+1 {
				t.Errorf("%v: share %d = %d, exact %d", ms, i, g, exact)
			}
		}
		if s != total {
			t.Errorf("%v: shares add up to %d, want %d", ms, s, total)
		}
	}
}

package core

import (
	"math/big"
	"time"
)

// The arithmetic of a CDR's costs.
//
// OCPI leaves price rounding to the parties ("Nor does the specification text
// of this module give any requirements about how to do price rounding",
// mod_tariffs.asciidoc, Tariff Object), and says numbers "use 4 decimals"
// (types.asciidoc, number type). So everything here is integers, in
// ten-thousandths of a unit, and every division rounds half away from zero
// (half up for the amounts here, which are never negative) exactly once:
//
//   - a component's cost is its price times the billed quantity, rounded to 4
//     decimals;
//   - the tax of a Price is its before_taxes times the VAT percentage,
//     rounded to 4 decimals, so each Price agrees with itself;
//   - total_cost.before_taxes is the sum of the components' before_taxes,
//     which is exact, and its tax is computed from that sum like any other.
//
// No float touches an amount, so the same session always gives the same CDR.

// amountScale is the unit of an amount: ten-thousandths, OCPI's 4 decimals.
const amountScale = 10_000

// Tax is OCPI's TaxAmount (types.asciidoc, "TaxAmount class"): a tax on a
// Price, in ten-thousandths of the currency.
type Tax struct {
	Name string
	// Percentage is in ten-thousandths of a percent: 19 % is 190000.
	Percentage int64
	Amount     int64
}

// Price is OCPI's Price (types.asciidoc, "Price class"): before_taxes and the
// taxes on it, both in ten-thousandths of the currency.
type Price struct {
	BeforeTaxes int64
	Taxes       []Tax
}

// Total is the price with its taxes, as the receiver adds them up.
func (p Price) Total() int64 {
	sum := p.BeforeTaxes
	for _, t := range p.Taxes {
		sum += t.Amount
	}
	return sum
}

// Negated is the price with the sign of every amount reversed, as a credit
// CDR's total_cost (mod_cdrs.asciidoc, "Credit CDRs").
func (p Price) Negated() Price {
	out := Price{BeforeTaxes: -p.BeforeTaxes}
	for _, t := range p.Taxes {
		t.Amount = -t.Amount
		out.Taxes = append(out.Taxes, t)
	}
	return out
}

func (p Price) clone() Price {
	p.Taxes = append([]Tax(nil), p.Taxes...)
	return p
}

// FreeTariffID is the id of the Free of Charge tariff a CDR carries when no
// tariff is configured.
const FreeTariffID = "FREE"

// CDRTariff is the tariff a CDR was billed with, as sealed at the start of the
// session (mod_cdrs.asciidoc: "The CDR object shall always contain
// information like Location, EVSE, Tariffs and Token as they were at the
// start of the charging session"). Prices are per unit, exclude VAT, and are
// in ten-thousandths of the currency; a price of zero means the dimension is
// not priced, and a tariff with no price at all is Free of Charge.
type CDRTariff struct {
	ID string
	// EnergyPrice is per kWh, TimePrice per hour, FlatFee per session.
	EnergyPrice, TimePrice, FlatFee int64
	// VAT is a percentage in ten-thousandths of a percent; zero is no VAT.
	VAT int64
	// EnergyStepSize is step_size of the energy price in Wh, TimeStepSize of
	// the time price in seconds; both are at least 1.
	EnergyStepSize, TimeStepSize int
	// LastUpdated is Tariff.last_updated. The configured tariff has no date of
	// its own, so it is the start of the session: the tariff in force then
	// was not changed after it.
	LastUpdated time.Time
}

// Free reports whether the tariff prices nothing: OCPI's Free of Charge tariff
// (mod_tariffs.asciidoc: one element without restrictions with one FLAT
// component of price 0.00).
func (t CDRTariff) Free() bool { return t.EnergyPrice == 0 && t.TimePrice == 0 && t.FlatFee == 0 }

// HasEnergy reports whether the tariff has an ENERGY price component.
func (t CDRTariff) HasEnergy() bool { return t.EnergyPrice > 0 }

// HasTime reports whether the tariff has a TIME price component.
func (t CDRTariff) HasTime() bool { return t.TimePrice > 0 }

// HasFlat reports whether the tariff has a FLAT price component.
func (t CDRTariff) HasFlat() bool { return t.FlatFee > 0 }

// Cost is what a tariff makes of a session.
type Cost struct {
	// Energy, Time and Fixed are the cost of each component, nil when the
	// tariff has no such component.
	Energy, Time, Fixed *Price
	Total               Price
	// TimeE4 is the session's duration in hours, in ten-thousandths:
	// total_time.
	TimeE4 int64
}

// Cost prices a session of energyWh Wh that lasted duration, which is end
// minus start with both at the millisecond.
//
// step_size is applied as mod_cdrs.asciidoc ("step_size") says: once per
// session, on the total of the dimension. The energy is rounded up to a
// multiple of the energy step in Wh (ENERGY's step_size multiplier is 1 Wh),
// and the duration to a multiple of the time step in seconds (TIME's is 1
// second). The energy cost is the price per kWh times the billed Wh
// (mod_tariffs.asciidoc, PriceComponent: 115.2 Wh at step 1 are billed 116 Wh).
// A session's time is all time charging: cpms has no measure of parking time,
// so PARKING_TIME is never priced.
func (t CDRTariff) Cost(energyWh int, duration time.Duration) Cost {
	ms := max(duration.Milliseconds(), 0)
	c := Cost{TimeE4: roundDiv(ms, 1, 360)} // ms / 3_600_000 h * 10_000

	var parts []Price
	add := func(before int64) *Price {
		p := t.priced(before)
		parts = append(parts, p)
		return &p
	}
	if t.HasEnergy() {
		billed := ceilTo(int64(max(energyWh, 0)), int64(max(t.EnergyStepSize, 1)))
		c.Energy = add(roundDiv(t.EnergyPrice, billed, 1000))
	}
	if t.HasTime() {
		step := int64(max(t.TimeStepSize, 1))
		billedSeconds := ceilTo(ms, step*1000) / 1000
		c.Time = add(roundDiv(t.TimePrice, billedSeconds, 3600))
	}
	if t.HasFlat() {
		c.Fixed = add(t.FlatFee)
	}

	var before int64
	for _, p := range parts {
		before += p.BeforeTaxes
	}
	c.Total = t.priced(before)
	return c
}

// priced is a Price of before, with the tariff's VAT on it.
func (t CDRTariff) priced(before int64) Price {
	p := Price{BeforeTaxes: before}
	if t.VAT > 0 {
		p.Taxes = []Tax{{Name: "VAT", Percentage: t.VAT, Amount: roundDiv(before, t.VAT, 100*amountScale)}}
	}
	return p
}

// ceilTo rounds n up to a multiple of step.
func ceilTo(n, step int64) int64 {
	if step <= 1 {
		return n
	}
	return (n + step - 1) / step * step
}

// roundDiv is a*b/c rounded half away from zero, without overflow.
func roundDiv(a, b, c int64) int64 {
	num := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	den := big.NewInt(c)
	neg := num.Sign() < 0
	num.Abs(num)
	// (2n + d) / 2d is n/d rounded half up.
	num.Lsh(num, 1)
	num.Add(num, den)
	num.Quo(num, new(big.Int).Lsh(den, 1))
	if neg {
		num.Neg(num)
	}
	return num.Int64()
}

// splitTime shares total (hours in ten-thousandths) among periods of the given
// lengths in milliseconds, so that the shares add up to total exactly: each
// gets its exact share rounded down, and the leftover units go one by one to
// the largest remainders, earliest first. total is the rounded sum of the
// exact shares, so the leftover is smaller than the number of periods.
func splitTime(total int64, ms []int64) []int64 {
	out := make([]int64, len(ms))
	rem := make([]int64, len(ms))
	var used int64
	for i, d := range ms {
		out[i], rem[i] = d/360, d%360
		used += out[i]
	}
	for left := total - used; left > 0; left-- {
		best := -1
		for i := range ms {
			if best < 0 || rem[i] > rem[best] {
				best = i
			}
		}
		out[best]++
		rem[best] = -1
	}
	return out
}

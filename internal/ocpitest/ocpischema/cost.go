package ocpischema

import (
	"fmt"
	"math"
)

// CostTolerance is how far a cost may be from the one the tariff gives. The
// spec leaves rounding out: "There are no parameters related to price
// rounding in the Tariff object ... The OCPI specification stays out of these
// matters." (mod_tariffs.asciidoc § Tariff Object). One cent per amount is the
// reading taken here.
const CostTolerance = 0.01

// Cost is what a tariff makes of a CDR's totals.
type Cost struct {
	BeforeTaxes float64
	Taxes       float64
}

// TariffCost prices a CDR's totals (kWh and hours) with one tariff, following
// mod_tariffs.asciidoc and mod_cdrs.asciidoc § CDR Object (step_size). It
// handles tariffs whose elements have no restrictions, which is all a static
// tariff needs; for anything else it returns ok=false and the reason, and the
// caller cannot verify the cost.
//
// Per dimension "the first Tariff Element with a Price Component for that
// dimension" is used. step_size: ENERGY in Wh; TIME and PARKING_TIME in
// seconds, "taken into account once ... for PARKING_TIME and TIME combined",
// and when both are used "step_size is only taken into account for the total
// parking duration".
func TariffCost(tariff map[string]any, energyKWh, timeH, parkingH float64) (Cost, bool, string) {
	elements, _ := tariff["elements"].([]any)
	comps := map[string]map[string]any{}
	for _, e := range elements {
		el, _ := e.(map[string]any)
		if r, ok := el["restrictions"].(map[string]any); ok && len(r) > 0 {
			return Cost{}, false, "the tariff has restrictions"
		}
		pcs, _ := el["price_components"].([]any)
		for _, p := range pcs {
			pc, _ := p.(map[string]any)
			t, _ := pc["type"].(string)
			if _, seen := comps[t]; !seen {
				comps[t] = pc
			}
		}
	}
	taxMode, _ := tariff["tax_included"].(string)

	chargingH := math.Max(timeH-parkingH, 0)
	_, hasParking := comps["PARKING_TIME"]
	var cost Cost
	add := func(pc map[string]any, amount float64) {
		price, _ := NumberValue(pc["price"])
		gross := amount * price
		vat, hasVAT := NumberValue(pc["vat"])
		switch {
		case taxMode == "YES" && hasVAT:
			net := gross / (1 + vat/100)
			cost.BeforeTaxes += net
			cost.Taxes += gross - net
		case taxMode != "N/A" && hasVAT:
			cost.BeforeTaxes += gross
			cost.Taxes += gross * vat / 100
		default:
			cost.BeforeTaxes += gross
		}
	}
	if pc, ok := comps["FLAT"]; ok {
		add(pc, 1)
	}
	if pc, ok := comps["ENERGY"]; ok {
		add(pc, stepped(energyKWh*1000, pc)/1000)
	}
	if pc, ok := comps["TIME"]; ok {
		secs := chargingH * 3600
		if !hasParking || parkingH <= 0 {
			secs = stepped(secs, pc)
		}
		add(pc, secs/3600)
	}
	if pc, ok := comps["PARKING_TIME"]; ok && parkingH > 0 {
		add(pc, stepped(parkingH*3600, pc)/3600)
	}

	if lim, ok := tariff["min_price"].(map[string]any); ok {
		if f, ok := NumberValue(lim["before_taxes"]); ok && cost.BeforeTaxes < f {
			cost.BeforeTaxes = f
		}
	}
	if lim, ok := tariff["max_price"].(map[string]any); ok {
		if f, ok := NumberValue(lim["before_taxes"]); ok && cost.BeforeTaxes > f {
			cost.BeforeTaxes = f
		}
	}
	return cost, true, ""
}

// stepped rounds amount up to a whole number of the component's step_size:
// "Consumed amounts are rounded up to the smallest multiple of step_size
// that is greater than the consumed amount."
func stepped(amount float64, pc map[string]any) float64 {
	step, ok := NumberValue(pc["step_size"])
	if !ok || step <= 0 {
		return amount
	}
	// The epsilon keeps a float like 7200.0000001 seconds in its step.
	return math.Ceil(amount/step-1e-9) * step
}

// PriceTotal adds up a Price's taxes.
func PriceTotal(p map[string]any) (beforeTaxes, taxes float64, ok bool) {
	beforeTaxes, ok = NumberValue(p["before_taxes"])
	list, _ := p["taxes"].([]any)
	for _, e := range list {
		t, _ := e.(map[string]any)
		if f, isNum := NumberValue(t["amount"]); isNum {
			taxes += f
		}
	}
	return beforeTaxes, taxes, ok
}

// cdrCostMatchesTariffs checks total_cost against the CDR's own tariffs:
// "tariffs: List of relevant Tariffs" and "total_cost: Total sum of all the
// costs of this transaction". With one tariff the mock can price, the cost
// must be what the tariff gives, taxes included; with several, or one it
// cannot price, a Note says so. The partial totals (energy, time, fixed,
// parking, reservation) are parts of total_cost, so their sum is not more.
//
// A credit CDR negates the totals of the original, so it is checked against
// the negated price.
func cdrCostMatchesTariffs(c *Checker, m map[string]any) {
	total, _ := m["total_cost"].(map[string]any)
	before, taxes, ok := PriceTotal(total)
	if !ok {
		return
	}
	sign := 1.0
	if credit, _ := m["credit"].(bool); credit {
		sign = -1
	}

	var parts float64
	for _, k := range []string{"total_fixed_cost", "total_energy_cost", "total_time_cost", "total_parking_cost", "total_reservation_cost"} {
		if p, ok := m[k].(map[string]any); ok {
			if f, ok := NumberValue(p["before_taxes"]); ok {
				parts += f
			}
		}
	}
	if sign*parts > sign*before+CostTolerance {
		c.Fail("total_cost.before_taxes", fmt.Sprintf("the partial costs add up to %.4f, more than total_cost", parts), RefCDR, total["before_taxes"])
	}

	tariffs, _ := m["tariffs"].([]any)
	switch len(tariffs) {
	case 0:
		return
	case 1:
	default:
		c.Notef("total_cost", "total_cost not verified: %d tariffs", len(tariffs))
		return
	}
	tariff, _ := tariffs[0].(map[string]any)
	// A total that is not a number is a problem of its own, reported where it
	// is; a cost computed from it would only report that problem a second time.
	energy, okE := NumberValue(m["total_energy"])
	hours, okH := NumberValue(m["total_time"])
	parking, okP := NumberValue(m["total_parking_time"])
	if _, given := m["total_parking_time"]; !okE || !okH || (given && !okP) {
		return
	}
	want, priced, why := TariffCost(tariff, energy, hours, parking)
	if !priced {
		c.Notef("total_cost", "total_cost not verified: %s", why)
		return
	}
	if math.Abs(sign*want.BeforeTaxes-before) > CostTolerance {
		c.Fail("total_cost.before_taxes", fmt.Sprintf("the CDR's tariff gives %.4f before taxes for its totals", sign*want.BeforeTaxes), RefCDR+" / "+RefTariff, total["before_taxes"])
	}
	if math.Abs(sign*want.Taxes-taxes) > CostTolerance {
		c.Fail("total_cost.taxes", fmt.Sprintf("the CDR's tariff gives %.4f in taxes (PriceComponent vat) for its totals", sign*want.Taxes), RefPriceComponent+" / "+refPrice, total["taxes"])
	}
}

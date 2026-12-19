package ocpischema

import (
	"fmt"
	"math"
	"time"
)

// timeField reads a DateTime field, strictly.
func timeField(m map[string]any, key string) (time.Time, error) {
	s, ok := m[key].(string)
	if !ok {
		return time.Time{}, fmt.Errorf("%s is not a string", key)
	}
	return ParseDateTime(s)
}

// startBeforeEnd: an end_date_time before its start_date_time describes no
// session. Session: "end_date_time: The timestamp when the session was
// completed/finished"; CDR likewise.
func startBeforeEnd(ref string) Rule {
	return func(c *Checker, m map[string]any) {
		start, err1 := timeField(m, "start_date_time")
		end, err2 := timeField(m, "end_date_time")
		if err1 == nil && err2 == nil && end.Before(start) {
			c.Fail("end_date_time", "end_date_time is before start_date_time", ref, m["end_date_time"])
		}
	}
}

// periodsInOrder: "Start timestamp of the charging period. A period ends
// when the next period starts. The last period ends when the session ends."
// So the periods are in order, each starting after the one before, and none
// starts before the session or after its end.
func periodsInOrder(ref string) Rule {
	return func(c *Checker, m map[string]any) {
		periods, _ := m["charging_periods"].([]any)
		start, errStart := timeField(m, "start_date_time")
		end, errEnd := timeField(m, "end_date_time")
		var prev time.Time
		for i, e := range periods {
			p, _ := e.(map[string]any)
			at, err := timeField(p, "start_date_time")
			if err != nil {
				continue
			}
			path := fmt.Sprintf("charging_periods[%d].start_date_time", i)
			if i > 0 && !at.After(prev) {
				c.Fail(path, "charging periods must start in order: a period ends when the next one starts", ref, p["start_date_time"])
			}
			if errStart == nil && at.Before(start.Truncate(time.Second)) {
				c.Fail(path, "a charging period starts before the session's start_date_time", ref, p["start_date_time"])
			}
			if errEnd == nil && at.After(end) {
				c.Fail(path, "a charging period starts after the session's end_date_time", ref, p["start_date_time"])
			}
			prev = at
		}
	}
}

func nonNegative(key, ref string) Rule {
	return func(c *Checker, m map[string]any) {
		if f, ok := NumberValue(m[key]); ok && f < 0 {
			c.Fail(key, key+" cannot be negative", ref, m[key])
		}
	}
}

// cdrCreditRules are mod_cdrs.asciidoc § Credit CDRs and the CDR table:
//   - credit: "When set to true, this is a Credit CDR, and the field
//     credit_reference_id needs to be set as well."
//   - credit_reference_id: "Is required to be set for a Credit CDR."; a
//     non-credit CDR has it omitted: "the CPO can send a new CDR ... and the
//     fields: credit and credit_reference_id omitted."
//   - id: "Normal (non-credit) CDRs SHALL only have an ID with a maximum length
//     of 36."; a credit CDR "SHALL have a different CDR.id".
//   - "Only the values in the total_cost field SHALL contain the negative
//     amounts of the original CDR": a credit's total is not positive. The
//     comparison with the original is the receiver's (see the mock's store).
func cdrCreditRules(c *Checker, m map[string]any) {
	credit, _ := m["credit"].(bool)
	ref, hasRef := m["credit_reference_id"].(string)
	id, _ := m["id"].(string)
	switch {
	case credit && !hasRef:
		c.Missing("credit_reference_id", "a Credit CDR needs credit_reference_id", RefCreditCDR)
	case !credit && hasRef:
		c.Fail("credit_reference_id", "credit_reference_id is set on a CDR whose credit is not true", RefCreditCDR, ref)
	}
	if !credit && len(id) > 36 {
		c.Fail("id", "a normal (non-credit) CDR id is at most 36 characters", RefCDR, id)
	}
	if credit && hasRef && ref == id {
		c.Fail("id", "a Credit CDR SHALL have a different CDR.id than the CDR it credits", RefCreditCDR, id)
	}
	if credit {
		if tc, _ := m["total_cost"].(map[string]any); tc != nil {
			if f, ok := NumberValue(tc["before_taxes"]); ok && f > 0 {
				c.Fail("total_cost.before_taxes", "a Credit CDR's total_cost holds the negative amounts of the original", RefCreditCDR, tc["before_taxes"])
			}
		}
	}
}

// sessionOnly are the CdrDimensionTypes marked "Session Only": "Some of these
// values are not useful for CDRs, and SHALL therefor only be used in
// Sessions".
var sessionOnly = map[string]bool{
	"CURRENT": true, "ENERGY_EXPORT": true, "ENERGY_IMPORT": true, "POWER": true, "STATE_OF_CHARGE": true,
}

func cdrNoSessionOnlyDimensions(c *Checker, m map[string]any) {
	periods, _ := m["charging_periods"].([]any)
	for i, e := range periods {
		p, _ := e.(map[string]any)
		dims, _ := p["dimensions"].([]any)
		for j, d := range dims {
			dim, _ := d.(map[string]any)
			if t, _ := dim["type"].(string); sessionOnly[t] {
				c.Fail(fmt.Sprintf("charging_periods[%d].dimensions[%d].type", i, j),
					t+" is a Session Only dimension and SHALL only be used in Sessions", RefCdrDimensionType, t)
			}
		}
	}
}

// SumDimension adds up one dimension over a list of charging periods.
func SumDimension(periods []any, typ string) (sum float64, found bool) {
	for _, e := range periods {
		p, _ := e.(map[string]any)
		dims, _ := p["dimensions"].([]any)
		for _, d := range dims {
			dim, _ := d.(map[string]any)
			if dim["type"] == typ {
				if f, ok := NumberValue(dim["volume"]); ok {
					sum += f
					found = true
				}
			}
		}
	}
	return sum, found
}

// energyTolerance allows for each period's ENERGY being rounded to four
// decimals.
const energyTolerance = 0.001

// cdrEnergyAddsUp: total_energy is "Total energy charged, in kWh", and ENERGY
// is the "Total amount of energy (dis-)charged during this ChargingPeriod:
// defined in kWh", over "Charging Periods that make up this charging
// session". So when the periods carry ENERGY, it adds up to total_energy.
// The spec states the two definitions, not the sum; reading them together is
// ours.
func cdrEnergyAddsUp(c *Checker, m map[string]any) {
	periods, _ := m["charging_periods"].([]any)
	sum, found := SumDimension(periods, "ENERGY")
	total, ok := NumberValue(m["total_energy"])
	if found && ok && math.Abs(sum-total) > energyTolerance {
		c.Fail("total_energy", fmt.Sprintf("the ENERGY of the charging periods adds up to %.4f kWh, not total_energy", sum),
			RefCdrDimensionType+" / "+RefCDR, m["total_energy"])
	}
}

// timeTolerance is two seconds in hours: the DateTimes may be cut to whole
// seconds and total_time to four decimals.
const timeTolerance = 2.0 / 3600

// cdrTimes: total_time is the "Total duration of the charging session
// (including the duration of charging and not charging), in hours", which is
// end_date_time minus start_date_time; total_parking_time is the part of it
// "where the EV was not charging", so it cannot be longer.
func cdrTimes(c *Checker, m map[string]any) {
	total, okT := NumberValue(m["total_time"])
	if parking, ok := NumberValue(m["total_parking_time"]); ok && okT && parking > total+timeTolerance {
		c.Fail("total_parking_time", "total_parking_time is longer than total_time", RefCDR, m["total_parking_time"])
	}
	start, err1 := timeField(m, "start_date_time")
	end, err2 := timeField(m, "end_date_time")
	if okT && err1 == nil && err2 == nil {
		if want := end.Sub(start).Hours(); math.Abs(want-total) > timeTolerance {
			c.Fail("total_time", fmt.Sprintf("total_time is the session's duration, end_date_time - start_date_time = %.4f h", want), RefCDR, m["total_time"])
		}
	}
}

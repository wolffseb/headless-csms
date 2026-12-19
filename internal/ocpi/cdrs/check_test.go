package cdrs_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

// What the specification says a CDR is, as a checker. It reads the body the
// way a strict receiver does, from JSON, and reports every rule it breaks.
// Each rule quotes OCPI 2.3.0 (mod_cdrs.asciidoc unless it says otherwise).

var (
	ciStringRe = regexp.MustCompile(`^[\x20-\x7e]+$`)
	dateRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z?$`)
	// types.asciidoc, number: "numbers use 4 decimals".
	numberRe = regexp.MustCompile(`^-?\d+(\.\d{1,4})?$`)
)

type checker struct {
	problems []string
}

func (c *checker) fail(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

func (c *checker) ciString(path string, v any, max int) {
	s, ok := v.(string)
	if !ok || s == "" || len(s) > max || !ciStringRe.MatchString(s) {
		c.fail("%s = %v: not a CiString(%d)", path, v, max)
	}
}

func (c *checker) str(path string, v any, max int) {
	s, ok := v.(string)
	if !ok || s == "" || len([]rune(s)) > max {
		c.fail("%s = %v: not a string(%d)", path, v, max)
	}
}

// dateTime: "All timestamps are formatted as string(25) following RFC 3339 ...
// SHALL be in UTC."
func (c *checker) dateTime(path string, v any) time.Time {
	s, ok := v.(string)
	if !ok || len(s) > 25 || !dateRe.MatchString(s) {
		c.fail("%s = %v: not a DateTime", path, v)
		return time.Time{}
	}
	t, err := ocpi.ParseDateTime(s)
	if err != nil {
		c.fail("%s = %v: %v", path, v, err)
	}
	return t
}

// number reads a JSON number from the raw text, so no float is involved, and
// checks it has at most 4 decimals.
func (c *checker) number(path string, v any) *big.Rat {
	n, ok := v.(json.Number)
	if !ok || !numberRe.MatchString(n.String()) {
		c.fail("%s = %v: not a number with at most 4 decimals", path, v)
		return new(big.Rat)
	}
	r, _ := new(big.Rat).SetString(n.String())
	return r
}

func (c *checker) object(path string, v any, required []string, optional ...string) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		c.fail("%s is not an object", path)
		return map[string]any{}
	}
	allowed := map[string]bool{}
	for _, k := range required {
		allowed[k] = true
		if _, ok := m[k]; !ok {
			c.fail("%s lacks the required field %s", path, k)
		}
	}
	for _, k := range optional {
		allowed[k] = true
	}
	for k := range m {
		if !allowed[k] {
			c.fail("%s has the field %s, which the specification does not define", path, k)
		}
	}
	return m
}

func (c *checker) enum(path string, v any, values ...string) {
	for _, e := range values {
		if v == e {
			return
		}
	}
	c.fail("%s = %v: not one of %v", path, v, values)
}

// price is types.asciidoc, "Price class": before_taxes (1), taxes (*) of
// TaxAmount (name 1, account_number ?, percentage ?, amount 1). It returns
// before_taxes and the sum of the taxes.
func (c *checker) price(path string, v any) (before, tax *big.Rat, pct []*big.Rat) {
	m := c.object(path, v, []string{"before_taxes", "taxes"})
	before = c.number(path+".before_taxes", m["before_taxes"])
	tax = new(big.Rat)
	taxes, ok := m["taxes"].([]any)
	if !ok {
		c.fail("%s.taxes is not a list", path)
	}
	for i, t := range taxes {
		p := fmt.Sprintf("%s.taxes[%d]", path, i)
		tm := c.object(p, t, []string{"name", "amount"}, "account_number", "percentage")
		c.str(p+".name", tm["name"], 255)
		tax.Add(tax, c.number(p+".amount", tm["amount"]))
		if pc, ok := tm["percentage"]; ok {
			r := c.number(p+".percentage", pc)
			pct = append(pct, r)
			// The tax is the before_taxes at that percentage, to 4 decimals.
			want := new(big.Rat).Mul(before, r)
			want.Quo(want, big.NewRat(100, 1))
			got := c.number(p+".amount", tm["amount"])
			diff := new(big.Rat).Sub(got, want)
			if diff.Abs(diff).Cmp(big.NewRat(1, 20000)) > 0 {
				c.fail("%s.amount %s is not %s %% of %s (%s)", p, got.FloatString(6), r.FloatString(4), before.FloatString(4), want.FloatString(6))
			}
		}
	}
	return before, tax, pct
}

// checkTariff is mod_tariffs.asciidoc, "Tariff Object", "PriceComponent
// class", "TariffElement class", "TaxIncluded enum".
func (c *checker) tariff(path string, v any) (id string, hasTime bool) {
	m := c.object(path, v, []string{"country_code", "party_id", "id", "currency", "elements", "tax_included", "last_updated"})
	c.ciString(path+".country_code", m["country_code"], 2)
	c.ciString(path+".party_id", m["party_id"], 3)
	c.ciString(path+".id", m["id"], 36)
	c.str(path+".currency", m["currency"], 3)
	c.enum(path+".tax_included", m["tax_included"], "YES", "NO", "N/A")
	c.dateTime(path+".last_updated", m["last_updated"])
	elements, _ := m["elements"].([]any)
	if len(elements) == 0 {
		c.fail("%s.elements: card. + (at least one)", path)
	}
	for i, e := range elements {
		ep := fmt.Sprintf("%s.elements[%d]", path, i)
		em := c.object(ep, e, []string{"price_components"}, "restrictions")
		comps, _ := em["price_components"].([]any)
		if len(comps) == 0 {
			c.fail("%s.price_components: card. +", ep)
		}
		for j, pc := range comps {
			pp := fmt.Sprintf("%s.price_components[%d]", ep, j)
			pm := c.object(pp, pc, []string{"type", "price", "step_size"}, "vat")
			c.enum(pp+".type", pm["type"], "ENERGY", "FLAT", "PARKING_TIME", "TIME")
			c.number(pp+".price", pm["price"])
			if vat, ok := pm["vat"]; ok {
				c.number(pp+".vat", vat)
			}
			if n, ok := pm["step_size"].(json.Number); !ok || strings.Contains(n.String(), ".") || strings.HasPrefix(n.String(), "-") || n.String() == "0" {
				c.fail("%s.step_size = %v: not a positive int", pp, pm["step_size"])
			}
			if pm["type"] == "TIME" {
				hasTime = true
			}
		}
	}
	id, _ = m["id"].(string)
	return id, hasTime
}

// checkCDR checks the whole CDR body. credit is whether the test expects a
// credit CDR.
func checkCDR(t *testing.T, raw string, credit bool) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var body any
	if err := dec.Decode(&body); err != nil {
		t.Fatalf("the body is not JSON: %v", err)
	}
	c := &checker{}
	m := c.object("cdr", body,
		[]string{"country_code", "party_id", "id", "start_date_time", "end_date_time", "cdr_token", "auth_method",
			"cdr_location", "currency", "tariffs", "charging_periods", "total_cost", "total_energy", "total_time", "last_updated"},
		"session_id", "authorization_reference", "meter_id", "signed_data", "total_fixed_cost", "total_energy_cost",
		"total_time_cost", "total_parking_time", "total_parking_cost", "total_reservation_cost", "remark",
		"invoice_reference_id", "credit", "credit_reference_id", "home_charging_compensation")

	c.ciString("country_code", m["country_code"], 2)
	c.ciString("party_id", m["party_id"], 3)
	// "Normal (non-credit) CDRs SHALL only have an ID with a maximum length of 36."
	if credit {
		c.ciString("id", m["id"], 39)
	} else {
		c.ciString("id", m["id"], 36)
	}
	start := c.dateTime("start_date_time", m["start_date_time"])
	end := c.dateTime("end_date_time", m["end_date_time"])
	if end.Before(start) {
		c.fail("end_date_time %v is before start_date_time %v", end, start)
	}
	// "session_id ... Is only allowed to be omitted when the CPO has not
	// implemented the Sessions module": cpms has.
	c.ciString("session_id", m["session_id"], 36)
	tok := c.object("cdr_token", m["cdr_token"], []string{"country_code", "party_id", "uid", "type", "contract_id"})
	c.ciString("cdr_token.country_code", tok["country_code"], 2)
	c.ciString("cdr_token.party_id", tok["party_id"], 3)
	c.ciString("cdr_token.uid", tok["uid"], 36)
	c.ciString("cdr_token.type", tok["type"], 36)
	c.ciString("cdr_token.contract_id", tok["contract_id"], 36)
	c.enum("auth_method", m["auth_method"], "AUTH_REQUEST", "COMMAND", "WHITELIST")
	if v, ok := m["authorization_reference"]; ok {
		c.ciString("authorization_reference", v, 36)
	}

	loc := c.object("cdr_location", m["cdr_location"],
		[]string{"id", "address", "city", "country", "coordinates", "evse_uid", "evse_id", "connector_id",
			"connector_standard", "connector_format", "connector_power_type"},
		"name", "postal_code", "state")
	c.ciString("cdr_location.id", loc["id"], 36)
	c.str("cdr_location.address", loc["address"], 45)
	c.str("cdr_location.city", loc["city"], 45)
	if v, ok := loc["name"]; ok {
		c.str("cdr_location.name", v, 255)
	}
	if v, ok := loc["postal_code"]; ok {
		c.str("cdr_location.postal_code", v, 10)
	}
	if s, _ := loc["country"].(string); len(s) != 3 || strings.ToUpper(s) != s {
		c.fail("cdr_location.country = %v: not ISO 3166-1 alpha-3", loc["country"])
	}
	geo := c.object("cdr_location.coordinates", loc["coordinates"], []string{"latitude", "longitude"})
	if s, _ := geo["latitude"].(string); !regexp.MustCompile(`^-?[0-9]{1,2}\.[0-9]{5,7}$`).MatchString(s) {
		c.fail("coordinates.latitude = %v", geo["latitude"])
	}
	if s, _ := geo["longitude"].(string); !regexp.MustCompile(`^-?[0-9]{1,3}\.[0-9]{5,7}$`).MatchString(s) {
		c.fail("coordinates.longitude = %v", geo["longitude"])
	}
	c.ciString("cdr_location.evse_uid", loc["evse_uid"], 36)
	c.ciString("cdr_location.evse_id", loc["evse_id"], 48)
	c.ciString("cdr_location.connector_id", loc["connector_id"], 36)
	c.str("cdr_location.connector_standard", loc["connector_standard"], 64)
	c.enum("cdr_location.connector_format", loc["connector_format"], "SOCKET", "CABLE")
	c.enum("cdr_location.connector_power_type", loc["connector_power_type"],
		"AC_1_PHASE", "AC_2_PHASE", "AC_2_PHASE_SPLIT", "AC_3_PHASE", "DC")
	c.str("currency", m["currency"], 3)

	tariffIDs := map[string]bool{}
	var priced bool
	tariffs, _ := m["tariffs"].([]any)
	if len(tariffs) == 0 {
		c.fail("tariffs is empty: a Free of Charge tariff should be in the list")
	}
	for i, tv := range tariffs {
		id, hasTime := c.tariff(fmt.Sprintf("tariffs[%d]", i), tv)
		tariffIDs[id] = true
		priced = priced || hasTime
		if cur := tv.(map[string]any)["currency"]; cur != m["currency"] {
			c.fail("tariffs[%d].currency %v is not the CDR's %v", i, cur, m["currency"])
		}
	}

	// charging_periods: card. +; CdrDimensionType, whose Session Only values
	// (CURRENT, ENERGY_EXPORT, ENERGY_IMPORT, POWER, STATE_OF_CHARGE) "SHALL
	// therefor only be used in Sessions".
	sessionOnly := map[string]bool{"CURRENT": true, "ENERGY_EXPORT": true, "ENERGY_IMPORT": true, "POWER": true, "STATE_OF_CHARGE": true}
	allTypes := []string{"CURRENT", "ENERGY", "ENERGY_EXPORT", "ENERGY_IMPORT", "MAX_CURRENT", "MIN_CURRENT", "MAX_POWER",
		"MIN_POWER", "PARKING_TIME", "POWER", "RESERVATION_TIME", "STATE_OF_CHARGE", "TIME"}
	energy, timeSum := new(big.Rat), new(big.Rat)
	periods, _ := m["charging_periods"].([]any)
	if len(periods) == 0 {
		c.fail("charging_periods: card. + (at least one)")
	}
	var prev time.Time
	for i, pv := range periods {
		pp := fmt.Sprintf("charging_periods[%d]", i)
		pm := c.object(pp, pv, []string{"start_date_time", "dimensions"}, "tariff_id")
		at := c.dateTime(pp+".start_date_time", pm["start_date_time"])
		if i > 0 && !at.After(prev) {
			c.fail("%s starts %v, not after the period before (%v)", pp, at, prev)
		}
		if i == 0 && !at.Equal(start) {
			c.fail("the first period starts %v, the session %v", at, start)
		}
		if at.After(end) {
			c.fail("%s starts %v after the end %v", pp, at, end)
		}
		prev = at
		if tid, ok := pm["tariff_id"]; ok {
			c.ciString(pp+".tariff_id", tid, 36)
			if !tariffIDs[tid.(string)] {
				c.fail("%s.tariff_id %v names no tariff in tariffs", pp, tid)
			}
		}
		dims, _ := pm["dimensions"].([]any)
		if len(dims) == 0 {
			c.fail("%s.dimensions: card. +", pp)
		}
		seen := map[string]bool{}
		for j, dv := range dims {
			dp := fmt.Sprintf("%s.dimensions[%d]", pp, j)
			dm := c.object(dp, dv, []string{"type", "volume"})
			c.enum(dp+".type", dm["type"], allTypes...)
			ty, _ := dm["type"].(string)
			if sessionOnly[ty] {
				c.fail("%s.type %s is Session Only and must not be in a CDR", dp, ty)
			}
			if seen[ty] {
				c.fail("%s: dimension %s twice in one period", dp, ty)
			}
			seen[ty] = true
			vol := c.number(dp+".volume", dm["volume"])
			switch ty {
			case "ENERGY":
				energy.Add(energy, vol)
			case "TIME":
				timeSum.Add(timeSum, vol)
			}
		}
		if !seen["ENERGY"] {
			c.fail("%s has no ENERGY dimension", pp)
		}
		if priced && !seen["TIME"] {
			c.fail("%s has no TIME dimension although the tariff prices TIME", pp)
		}
	}

	totalEnergy := c.number("total_energy", m["total_energy"])
	if energy.Cmp(totalEnergy) != 0 {
		c.fail("the ENERGY of the periods adds up to %s, total_energy is %s", energy.FloatString(4), totalEnergy.FloatString(4))
	}
	// total_time: "Total duration of the charging session (including the
	// duration of charging and not charging), in hours", at 4 decimals.
	totalTime := c.number("total_time", m["total_time"])
	hours := new(big.Rat).SetFrac64(end.Sub(start).Milliseconds(), 3_600_000)
	if d := new(big.Rat).Sub(totalTime, hours); d.Abs(d).Cmp(big.NewRat(1, 20000)) > 0 {
		c.fail("total_time %s is not end - start = %s hours", totalTime.FloatString(4), hours.FloatString(6))
	}
	if priced && timeSum.Cmp(totalTime) != 0 {
		c.fail("the TIME of the periods adds up to %s, total_time is %s", timeSum.FloatString(4), totalTime.FloatString(4))
	}

	// The costs. total_cost "Total sum of all the costs of this transaction".
	totalBefore, _, _ := c.price("total_cost", m["total_cost"])
	parts := new(big.Rat)
	for _, k := range []string{"total_fixed_cost", "total_energy_cost", "total_time_cost", "total_parking_cost", "total_reservation_cost"} {
		if v, ok := m[k]; ok {
			b, _, _ := c.price(k, v)
			parts.Add(parts, b)
		}
	}

	creditV, hasCredit := m["credit"]
	refV, hasRef := m["credit_reference_id"]
	switch {
	case credit:
		// "the credit field has to be set to true", and credit_reference_id
		// "Is required to be set for a Credit CDR".
		if creditV != true || !hasRef {
			c.fail("a credit CDR needs credit true and credit_reference_id, has %v, %v", creditV, refV)
		}
		c.ciString("credit_reference_id", refV, 39)
		if refV == m["id"] {
			c.fail("the credit CDR has the id of the CDR it credits")
		}
		// "Only the values in the total_cost field SHALL contain the negative
		// amounts of the original CDR": the components are the original's, so
		// total_cost is the negative of their sum.
		if parts.Neg(parts).Cmp(totalBefore) != 0 {
			c.fail("credit total_cost.before_taxes %s is not minus the components' %s", totalBefore.FloatString(4), parts.FloatString(4))
		}
	default:
		if hasCredit || hasRef {
			c.fail("a CDR that is not a credit CDR has credit/credit_reference_id: %v %v", creditV, refV)
		}
		if parts.Cmp(totalBefore) != 0 {
			c.fail("the components add up to %s, total_cost.before_taxes is %s", parts.FloatString(4), totalBefore.FloatString(4))
		}
	}
	c.dateTime("last_updated", m["last_updated"])
	return c.problems
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

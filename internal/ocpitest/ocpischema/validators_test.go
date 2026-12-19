package ocpischema_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/ocpischema"
)

// mustDecode decodes a JSON literal the way the mock does.
func mustDecode(t *testing.T, s string) map[string]any {
	t.Helper()
	v, err := ocpischema.Decode([]byte(s))
	if err != nil {
		t.Fatalf("decoding %s: %v", s, err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object", s)
	}
	return m
}

// with returns a deep copy of base with key (a dotted path) set to raw JSON,
// or removed when raw is "".
func with(t *testing.T, base, key, raw string) map[string]any {
	t.Helper()
	m := mustDecode(t, base)
	parts := strings.Split(key, ".")
	cur := m
	for _, p := range parts[:len(parts)-1] {
		next, ok := cur[p].(map[string]any)
		if !ok {
			t.Fatalf("%s: %s is not an object", key, p)
		}
		cur = next
	}
	last := parts[len(parts)-1]
	if raw == "" {
		delete(cur, last)
		return m
	}
	v, err := ocpischema.Decode([]byte(raw))
	if err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	cur[last] = v
	return m
}

const validCDR = `{
  "country_code": "DE", "party_id": "EXA", "id": "CDR-1",
  "start_date_time": "2026-01-01T10:00:00Z", "end_date_time": "2026-01-01T11:00:00Z",
  "session_id": "S-1",
  "cdr_token": {"country_code": "NL", "party_id": "ABC", "uid": "04A1B2C3D4", "type": "RFID", "contract_id": "NL-ABC-C1"},
  "auth_method": "COMMAND",
  "cdr_location": {
    "id": "SITE-01", "address": "Musterstrasse 1", "city": "Berlin", "country": "DEU",
    "coordinates": {"latitude": "52.520008", "longitude": "13.404954"},
    "evse_uid": "EVSE-1", "evse_id": "DE*EXA*E001*1", "connector_id": "1",
    "connector_standard": "IEC_62196_T2_COMBO", "connector_format": "CABLE", "connector_power_type": "DC"
  },
  "currency": "EUR",
  "tariffs": [{
    "country_code": "DE", "party_id": "EXA", "id": "T1", "currency": "EUR",
    "elements": [{"price_components": [{"type": "ENERGY", "price": 0.30, "vat": 19, "step_size": 1}]}],
    "tax_included": "NO", "last_updated": "2026-01-01T00:00:00Z"
  }],
  "charging_periods": [
    {"start_date_time": "2026-01-01T10:00:00Z", "dimensions": [{"type": "ENERGY", "volume": 10}], "tariff_id": "T1"},
    {"start_date_time": "2026-01-01T10:30:00Z", "dimensions": [{"type": "ENERGY", "volume": 5}], "tariff_id": "T1"}
  ],
  "total_cost": {"before_taxes": 4.50, "taxes": [{"name": "VAT", "percentage": 19, "amount": 0.855}]},
  "total_energy": 15,
  "total_energy_cost": {"before_taxes": 4.50},
  "total_time": 1,
  "last_updated": "2026-01-01T11:00:01Z"
}`

func TestValidCDRPasses(t *testing.T) {
	t.Parallel()
	if res := ocpischema.CDR.Validate(mustDecode(t, validCDR)); !res.OK() {
		t.Fatalf("the base CDR has problems:\n%s", res)
	}
}

// TestViolationsAreDetected changes one thing in a valid object per case and
// expects exactly the one problem that change makes.
func TestViolationsAreDetected(t *testing.T) {
	t.Parallel()

	const validSession = `{
	  "country_code": "DE", "party_id": "EXA", "id": "S-1",
	  "start_date_time": "2026-01-01T10:00:00Z", "kwh": 0,
	  "cdr_token": {"country_code": "NL", "party_id": "ABC", "uid": "04A1B2C3D4", "type": "RFID", "contract_id": "NL-ABC-C1"},
	  "auth_method": "WHITELIST", "location_id": "SITE-01", "evse_uid": "EVSE-1", "connector_id": "1",
	  "currency": "EUR", "status": "ACTIVE", "last_updated": "2026-01-01T10:00:00Z"
	}`
	const validLocation = `{
	  "country_code": "DE", "party_id": "EXA", "id": "SITE-01", "publish": true,
	  "address": "Musterstrasse 1", "city": "Berlin", "country": "DEU",
	  "coordinates": {"latitude": "52.520008", "longitude": "13.404954"},
	  "time_zone": "Europe/Berlin", "last_updated": "2026-01-01T10:00:00Z",
	  "evses": [{"uid": "EVSE-1", "status": "AVAILABLE", "last_updated": "2026-01-01T10:00:00Z",
	    "connectors": [{"id": "1", "standard": "IEC_62196_T2", "format": "SOCKET", "power_type": "AC_3_PHASE",
	      "max_voltage": 230, "max_amperage": 32, "last_updated": "2026-01-01T09:00:00Z"}]}]
	}`
	const validCreds = `{"token": "abc", "url": "http://127.0.0.1/versions",
	  "roles": [{"role": "EMSP", "party_id": "ABC", "country_code": "NL", "business_details": {"name": "Mock"}}]}`
	const validStart = `{"response_url": "http://127.0.0.1/r/1", "location_id": "SITE-01",
	  "token": {"country_code": "NL", "party_id": "ABC", "uid": "X1", "type": "APP_USER", "contract_id": "C1",
	    "issuer": "Mock", "valid": true, "whitelist": "NEVER", "last_updated": "2026-01-01T10:00:00Z"}}`

	// creditBase is the CDR without tariff and partial costs and with a
	// negative total, so that only the credit fields are left to break.
	credit := with(t, validCDR, "tariffs", "")
	delete(credit, "total_energy_cost")
	credit["total_cost"] = map[string]any{"before_taxes": json.Number("-4.50")}
	creditBase := jsonObject(credit).String()

	cases := []struct {
		name string
		obj  *ocpischema.Object
		base string
		key  string
		raw  string // "" removes the key
		// path and rule are what the one problem must show.
		path, rule string
	}{
		{"required field missing", ocpischema.Session, validSession, "currency", "", "currency", "required field currency"},
		{"required field null", ocpischema.Session, validSession, "currency", "null", "currency", "required field currency"},
		{"wrong JSON type", ocpischema.Session, validSession, "kwh", `"0"`, "kwh", "expected a number"},
		{"enum value", ocpischema.Session, validSession, "status", `"FINISHED"`, "status", "SessionStatus must be one of"},
		{"enums are case sensitive", ocpischema.Session, validSession, "status", `"active"`, "status", "SessionStatus must be one of"},
		{"CiString non-ASCII", ocpischema.Session, validSession, "id", `"S-ü"`, "id", "printable ASCII only"},
		{"CiString too long", ocpischema.Session, validSession, "id", `"` + strings.Repeat("x", 37) + `"`, "id", "CiString(36)"},
		{"string(n) counts characters", ocpischema.Session, validSession, "meter_id", `"` + strings.Repeat("ü", 256) + `"`, "meter_id", "string(255)"},
		{"string with a control character", ocpischema.Session, validSession, "meter_id", `"a\tb"`, "meter_id", "printable characters only"},
		{"DateTime with an offset", ocpischema.Session, validSession, "start_date_time", `"2026-01-01T10:00:00+00:00"`, "start_date_time", "no offset"},
		{"DateTime as a date", ocpischema.Session, validSession, "start_date_time", `"2026-01-01"`, "start_date_time", "RFC 3339"},
		{"DateTime longer than 25", ocpischema.Session, validSession, "start_date_time", `"2026-01-01T10:00:00.1234567Z"`, "start_date_time", "string(25)"},
		{"number with five decimals", ocpischema.Session, validSession, "kwh", `1.23456`, "kwh", "at most 4 decimals"},
		{"negative kwh", ocpischema.Session, validSession, "kwh", `-1`, "kwh", "cannot be negative"},
		{"currency lowercase", ocpischema.Session, validSession, "currency", `"eur"`, "currency", "ISO 4217"},
		{"nested required field", ocpischema.Session, validSession, "cdr_token.contract_id", "", "cdr_token.contract_id", "required field contract_id"},
		{"list where an object belongs", ocpischema.Session, validSession, "charging_periods", `{}`, "charging_periods", "must be a JSON array"},
		{"empty + list", ocpischema.Session, validSession, "charging_periods", `[{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": []}]`, "charging_periods[0].dimensions", "at least one element"},
		{"periods out of order", ocpischema.Session, validSession, "charging_periods", `[{"start_date_time": "2026-01-01T10:05:00Z", "dimensions": [{"type": "ENERGY", "volume": 1}]}, {"start_date_time": "2026-01-01T10:01:00Z", "dimensions": [{"type": "ENERGY", "volume": 1}]}]`, "charging_periods[1].start_date_time", "in order"},
		{"period before the session", ocpischema.Session, validSession, "charging_periods", `[{"start_date_time": "2026-01-01T09:00:00Z", "dimensions": [{"type": "ENERGY", "volume": 1}]}]`, "charging_periods[0].start_date_time", "before the session"},
		{"end before start", ocpischema.Session, validSession, "end_date_time", `"2026-01-01T09:00:00Z"`, "end_date_time", "before start_date_time"},
		{"state of charge over 100", ocpischema.Session, validSession, "charging_periods", `[{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": [{"type": "STATE_OF_CHARGE", "volume": 101}]}]`, "charging_periods[0].dimensions[0].volume", "0 to 100"},

		{"int with a fraction", ocpischema.Location, validLocation, "evses", `[{"uid": "E", "status": "AVAILABLE", "last_updated": "2026-01-01T10:00:00Z", "connectors": [{"id": "1", "standard": "IEC_62196_T2", "format": "SOCKET", "power_type": "AC_3_PHASE", "max_voltage": 230.5, "max_amperage": 32, "last_updated": "2026-01-01T09:00:00Z"}]}]`, "evses[0].connectors[0].max_voltage", "expected an int"},
		{"latitude format", ocpischema.Location, validLocation, "coordinates.latitude", `"52.52"`, "coordinates.latitude", "latitude must match"},
		{"child newer than parent", ocpischema.Location, validLocation, "last_updated", `"2026-01-01T09:30:00Z"`, "evses[0].last_updated", "later than its parent"},
		{"publish_allowed_to with publish", ocpischema.Location, validLocation, "publish_allowed_to", `[{"uid": "X", "type": "RFID"}]`, "publish_allowed_to", "only be used when publish is false"},
		{"publish token without identifier", ocpischema.Location, validLocation, "publish", `false`, "", ""}, // no problem: allowed alone
		{"publish token uid without type", ocpischema.Location, jsonObject(with(t, validLocation, "publish", "false")).String(), "publish_allowed_to", `[{"uid": "X"}]`, "publish_allowed_to[0].type", "type SHALL also be set"},
		{"duplicate EVSE uid", ocpischema.Location, validLocation, "evses", `[{"uid": "E", "status": "AVAILABLE", "last_updated": "2026-01-01T10:00:00Z", "connectors": [{"id": "1", "standard": "IEC_62196_T2", "format": "SOCKET", "power_type": "AC_3_PHASE", "max_voltage": 230, "max_amperage": 32, "last_updated": "2026-01-01T09:00:00Z"}]}, {"uid": "e", "status": "AVAILABLE", "last_updated": "2026-01-01T10:00:00Z", "connectors": [{"id": "1", "standard": "IEC_62196_T2", "format": "SOCKET", "power_type": "AC_3_PHASE", "max_voltage": 230, "max_amperage": 32, "last_updated": "2026-01-01T09:00:00Z"}]}]`, "evses[1].uid", "uniquely identifies"},
		{"24/7 with regular hours", ocpischema.Location, validLocation, "opening_times", `{"twentyfourseven": true, "regular_hours": [{"weekday": 1, "period_begin": "08:00", "period_end": "20:00"}]}`, "opening_times.regular_hours", "only to be used if twentyfourseven=false"},
		{"regular hours end before begin", ocpischema.Location, validLocation, "opening_times", `{"twentyfourseven": false, "regular_hours": [{"weekday": 1, "period_begin": "20:00", "period_end": "08:00"}]}`, "opening_times.regular_hours[0].period_end", "later than period_begin"},

		{"credentials token with a space", ocpischema.Credentials, validCreds, "token", `"a b"`, "token", "non-whitespace ASCII"},
		{"credentials token too long", ocpischema.Credentials, validCreds, "token", `"` + strings.Repeat("a", 65) + `"`, "token", "string(64)"},
		{"credentials without roles", ocpischema.Credentials, validCreds, "roles", `[]`, "roles", "at least one element"},
		{"credentials relative url", ocpischema.Credentials, validCreds, "url", `"/versions"`, "url", "absolute http(s) URL"},
		{"credentials unknown role", ocpischema.Credentials, validCreds, "roles", `[{"role": "MSP", "party_id": "ABC", "country_code": "NL", "business_details": {"name": "Mock"}}]`, "roles[0].role", "Role must be one of"},
		{"credentials duplicate role", ocpischema.Credentials, validCreds, "roles", `[{"role": "EMSP", "party_id": "ABC", "country_code": "NL", "business_details": {"name": "Mock"}}, {"role": "EMSP", "party_id": "abc", "country_code": "nl", "business_details": {"name": "Mock"}}]`, "roles[1]", "unique combination"},
		{"party_id too long", ocpischema.Credentials, validCreds, "roles", `[{"role": "EMSP", "party_id": "ABCD", "country_code": "NL", "business_details": {"name": "Mock"}}]`, "roles[0].party_id", "CiString(3)"},

		{"start session connector without EVSE", ocpischema.StartSession, validStart, "connector_id", `"1"`, "evse_uid", "required when connector_id is set"},

		{"credit CDR without reference", ocpischema.CDR, creditBase, "credit", `true`, "credit_reference_id", "needs credit_reference_id"},
		{"credit reference on a normal CDR", ocpischema.CDR, validCDR, "credit_reference_id", `"CDR-0"`, "credit_reference_id", "credit is not true"},
		{"normal CDR id over 36", ocpischema.CDR, validCDR, "id", `"` + strings.Repeat("x", 37) + `"`, "id", "at most 36"},
		{"session only dimension in a CDR", ocpischema.CDR, validCDR, "charging_periods", `[{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": [{"type": "ENERGY", "volume": 15}, {"type": "POWER", "volume": 22}]}]`, "charging_periods[0].dimensions[1].type", "Session Only"},
		{"CDR energy does not add up", ocpischema.CDR, validCDR, "charging_periods", `[{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": [{"type": "ENERGY", "volume": 10}]}, {"start_date_time": "2026-01-01T10:30:00Z", "dimensions": [{"type": "ENERGY", "volume": 6}]}]`, "total_energy", "adds up to 16.0000"},
		// A value of the wrong type is one problem: what is computed from it
		// (the sum of the periods' ENERGY, the cost) is not checked against it.
		{"CDR total_energy as a string", ocpischema.CDR, validCDR, "total_energy", `"15"`, "total_energy", "expected a number"},
		{"CDR total_time as a string", ocpischema.CDR, validCDR, "total_time", `"1"`, "total_time", "expected a number"},
		{"CDR total_time is not the duration", ocpischema.CDR, validCDR, "total_time", `0.5`, "total_time", "session's duration"},
		{"CDR parking longer than time", ocpischema.CDR, validCDR, "total_parking_time", `2`, "total_parking_time", "longer than total_time"},
		{"CDR cost does not match the tariff", ocpischema.CDR, validCDR, "total_cost.before_taxes", `4.60`, "total_cost.before_taxes", "tariff gives 4.5000"},
		{"CDR VAT does not match the tariff", ocpischema.CDR, validCDR, "total_cost.taxes", `[{"name": "VAT", "amount": 0.45}]`, "total_cost.taxes", "0.8550 in taxes"},
		{"CDR partial costs over the total", ocpischema.CDR, jsonObject(with(t, validCDR, "tariffs", "")).String(), "total_time_cost", `{"before_taxes": 1}`, "total_cost.before_taxes", "partial costs add up"},
		{"reservation element with ENERGY", ocpischema.Tariff, `{"country_code": "DE", "party_id": "EXA", "id": "T", "currency": "EUR", "tax_included": "NO", "last_updated": "2026-01-01T00:00:00Z", "elements": []}`, "elements", `[{"price_components": [{"type": "ENERGY", "price": 1, "step_size": 1}], "restrictions": {"reservation": "RESERVATION"}}]`, "elements[0].price_components[0].type", "only have FLAT and TIME"},
		{"version details module twice", ocpischema.VersionDetails, `{"version": "2.3.0", "endpoints": []}`, "endpoints", `[{"identifier": "locations", "role": "SENDER", "url": "http://a/l"}, {"identifier": "locations", "role": "SENDER", "url": "http://a/m"}]`, "endpoints[1]", "more than once"},
		{"version details bad role", ocpischema.VersionDetails, `{"version": "2.3.0", "endpoints": []}`, "endpoints", `[{"identifier": "locations", "role": "CPO", "url": "http://a/l"}]`, "endpoints[0].role", "InterfaceRole must be one of"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := tc.obj.Validate(with(t, tc.base, tc.key, tc.raw))
			if tc.rule == "" {
				if !res.OK() {
					t.Fatalf("want no problem, got:\n%s", res)
				}
				return
			}
			if len(res.Problems) != 1 {
				t.Fatalf("want exactly one problem at %s (%s), got %d:\n%s", tc.path, tc.rule, len(res.Problems), res)
			}
			p := res.Problems[0]
			if p.Path != tc.path || !strings.Contains(p.Rule, tc.rule) {
				t.Errorf("problem = %s, want %s: ...%s...", p, tc.path, tc.rule)
			}
			if p.Ref == "" || !strings.Contains(p.Ref, ".asciidoc §") {
				t.Errorf("problem %s cites no spec section", p)
			}
		})
	}
}

// String renders a decoded object back to JSON, so a mutated base can be the
// base of another case.
type jsonObject map[string]any

func (m jsonObject) String() string {
	b, _ := json.Marshal(map[string]any(m))
	return string(b)
}

func TestUnknownFieldsAreNotesNotProblems(t *testing.T) {
	t.Parallel()
	// transport_and_format.asciidoc § Non-specified JSON fields: "An OCPI
	// Platform SHALL NOT reject request or response payloads based on the
	// presence of JSON object field names that are not documented".
	res := ocpischema.CDR.Validate(with(t, validCDR, "vendor_extension", `{"x": 1}`))
	if !res.OK() {
		t.Fatalf("an unknown field is a problem:\n%s", res)
	}
	if len(res.Notes) != 1 || res.Notes[0].Path != "vendor_extension" {
		t.Errorf("notes = %v, want one for vendor_extension", res.Notes)
	}
}

func TestOpenEnumAcceptsOtherValues(t *testing.T) {
	t.Parallel()
	// types.asciidoc § OpenEnum type: "leave room for them to use other values".
	res := ocpischema.CDR.Validate(with(t, validCDR, "cdr_token.type", `"NFC_WALLET"`))
	if !res.OK() || len(res.Notes) != 1 {
		t.Fatalf("result = %v / notes %v, want OK with one note", res, res.Notes)
	}
}

func TestPatchNeedsLastUpdated(t *testing.T) {
	t.Parallel()
	// mod_sessions.asciidoc § PATCH Method: "Any request to the PATCH method
	// SHALL contain the last_updated field."
	res := ocpischema.Session.ValidatePatch(mustDecode(t, `{"kwh": 1.5}`), ocpischema.RefSessionsPatch)
	if len(res.Problems) != 1 || res.Problems[0].Path != "last_updated" || res.Problems[0].Ref != ocpischema.RefSessionsPatch {
		t.Fatalf("problems = %s, want last_updated missing", res)
	}
	// Only the fields present are checked, but those strictly.
	res = ocpischema.Session.ValidatePatch(mustDecode(t, `{"kwh": "1", "last_updated": "2026-01-01T10:00:00Z"}`), ocpischema.RefSessionsPatch)
	if len(res.Problems) != 1 || res.Problems[0].Path != "kwh" {
		t.Fatalf("problems = %s, want kwh", res)
	}
}

func TestCreditCDRAgainstItsTariff(t *testing.T) {
	t.Parallel()
	// mod_cdrs.asciidoc § Credit CDRs: "Only the values in the total_cost
	// field SHALL contain the negative amounts of the original CDR."
	m := with(t, validCDR, "credit", "true")
	m["id"] = "CDR-1-C"
	m["credit_reference_id"] = "CDR-1"
	cost := m["total_cost"].(map[string]any)
	cost["before_taxes"] = json.Number("-4.50")
	cost["taxes"] = []any{map[string]any{"name": "VAT", "amount": json.Number("-0.855")}}
	if res := ocpischema.CDR.Validate(m); !res.OK() {
		t.Fatalf("a correct credit CDR has problems:\n%s", res)
	}
	cost["before_taxes"] = json.Number("4.50")
	if res := ocpischema.CDR.Validate(m); res.OK() {
		t.Fatal("a credit CDR with a positive total passed")
	}
}

func TestTariffCostStepSize(t *testing.T) {
	t.Parallel()
	// mod_tariffs.asciidoc § PriceComponent class: "When step_size = 500,
	// then the same amount will be billed for 1 to 500 Wh: € 0.125."
	tariff := mustDecode(t, `{"tax_included": "N/A", "elements": [{"price_components": [{"type": "ENERGY", "price": 0.25, "step_size": 500}]}]}`)
	cost, ok, why := ocpischema.TariffCost(tariff, 0.1152, 0, 0)
	if !ok || cost.BeforeTaxes != 0.125 || cost.Taxes != 0 {
		t.Fatalf("cost = %+v ok=%v (%s), want 0.125 and no taxes", cost, ok, why)
	}
	// mod_cdrs.asciidoc § CDR Object (step_size): "charges 21 minutes, and
	// keeps his EV connected while it is full for another 16 minutes, then
	// the step_size rounds the parking duration up to 20 minutes".
	tariff = mustDecode(t, `{"tax_included": "N/A", "elements": [{"price_components": [
	  {"type": "TIME", "price": 1.00, "step_size": 600}, {"type": "PARKING_TIME", "price": 2.00, "step_size": 600}]}]}`)
	cost, ok, _ = ocpischema.TariffCost(tariff, 0, 37.0/60, 16.0/60)
	want := 21.0/60*1.00 + 20.0/60*2.00
	if !ok || diff(cost.BeforeTaxes, want) > 1e-9 {
		t.Fatalf("cost = %+v, want %.6f", cost, want)
	}
	if _, ok, _ := ocpischema.TariffCost(mustDecode(t, `{"elements": [{"price_components": [], "restrictions": {"max_power": 16}}]}`), 1, 1, 0); ok {
		t.Error("a tariff with restrictions was priced")
	}
}

func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

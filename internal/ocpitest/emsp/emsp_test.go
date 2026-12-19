package emsp_test

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// session is a valid Session from the fake CPO's party.
func session(id, status, lastUpdated string) map[string]any {
	return map[string]any{
		"country_code": "DE", "party_id": "EXA", "id": id,
		"start_date_time": "2026-01-01T10:00:00Z", "kwh": 0,
		"cdr_token":   map[string]any{"country_code": "NL", "party_id": "ABC", "uid": "04A1B2C3D4", "type": "RFID", "contract_id": "NL-ABC-C1"},
		"auth_method": "WHITELIST", "location_id": "SITE-01", "evse_uid": "EVSE-1", "connector_id": "1",
		"currency": "EUR", "status": status, "last_updated": lastUpdated,
	}
}

// expectViolations checks that the mock recorded exactly the violations
// whose rules contain the given texts, in any order, and consumes them.
func expectViolations(t *testing.T, m *emsp.EMSP, wants ...string) []emsp.Violation {
	t.Helper()
	got := m.Consume(func(emsp.Violation) bool { return true })
	if len(got) != len(wants) {
		t.Fatalf("got %d violations, want %d (%q):\n%s", len(got), len(wants), wants, lines(got))
	}
	used := make([]bool, len(got))
	for _, w := range wants {
		found := false
		for i, v := range got {
			if !used[i] && strings.Contains(v.String(), w) {
				used[i], found = true, true
				break
			}
		}
		if !found {
			t.Errorf("no violation mentions %q:\n%s", w, lines(got))
		}
	}
	return got
}

func lines(vs []emsp.Violation) string {
	var b strings.Builder
	for _, v := range vs {
		b.WriteString("  " + v.String() + "\n")
	}
	return b.String()
}

func TestRegistrationWithACompliantCPO(t *testing.T) {
	t.Parallel()
	m, cpo := newRegistered(t)
	if m.TokenC() != "fake-token-c-1" {
		t.Errorf("TokenC = %q", m.TokenC())
	}
	if eps := m.CPOEndpoints(); len(eps) != 4 {
		t.Errorf("endpoints = %v", eps)
	}
	// PUT: a new TOKEN_B goes to the CPO, which calls back with it, and a new
	// TOKEN_C comes back.
	oldB := m.TokenB()
	resp, err := m.UpdateCredentials(context.Background())
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("UpdateCredentials: %v %+v", err, resp)
	}
	if m.TokenB() == oldB || m.TokenC() != "fake-token-c-2" || cpo.tokenB != m.TokenB() {
		t.Errorf("tokens after PUT: B changed %v, C %q", m.TokenB() != oldB, m.TokenC())
	}
	locs, err := m.Pull(context.Background(), emsp.ModLocations, emsp.PullQuery{})
	if err != nil || len(locs) != 3 {
		t.Fatalf("Pull: %d locations, %v", len(locs), err)
	}
	m.RequireNoViolations(t)
}

func TestResponseTransportViolations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		knob  func(*fakeCPO)
		wants []string
	}{
		{"request id not echoed", func(f *fakeCPO) { f.noRequestIDEcho = true }, []string{"same X-Request-ID"}},
		{"no routing headers on a functional module", func(f *fakeCPO) { f.noRoutingHeaders = true },
			[]string{"OCPI-to-party-id is missing", "OCPI-to-country-code is missing", "OCPI-from-party-id is missing", "OCPI-from-country-code is missing"}},
		{"routing headers on versions", func(f *fakeCPO) { f.routingOnVersions = true },
			nil},
		{"a list where one object belongs", func(f *fakeCPO) { f.dataAsList = true }, []string{"Locations"}},
		{"no X-Total-Count", func(f *fakeCPO) { f.noTotalCount = true }, []string{"X-Total-Count", "X-Total-Count"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, cpo := newRegistered(t)
			cpo.set(tc.knob)
			ctx := context.Background()
			switch tc.name {
			case "routing headers on versions":
				_, _ = m.Pull(ctx, emsp.ModLocations, emsp.PullQuery{})
				_ = m.Consume(func(emsp.Violation) bool { return true })
				if _, err := m.UpdateCredentials(ctx); err != nil {
					t.Fatal(err)
				}
				// The PUT's answer: the fake sets the FROM headers (the TO ones
				// echo the request's FROM, which the mock rightly left out).
				expectViolations(t, m, "OCPI-from-party-id on a response of the Configuration Module credentials",
					"OCPI-from-country-code on a response of the Configuration Module credentials")
				return
			case "a list where one object belongs":
				resp, err := m.CredentialsCall(ctx, http.MethodGet, m.TokenC(), nil)
				if err != nil || resp.StatusCode != 1000 {
					t.Fatal(err, resp)
				}
				expectViolations(t, m, "data: Credentials must be a JSON object")
				return
			}
			if _, err := m.Pull(ctx, emsp.ModLocations, emsp.PullQuery{}); err != nil {
				t.Fatal(err)
			}
			got := m.Violations()
			if len(got) == 0 {
				t.Fatal("no violation")
			}
			// Each page shows it; at least the wanted ones are there.
			for _, w := range tc.wants {
				found := false
				for _, v := range got {
					found = found || strings.Contains(v.String(), w)
				}
				if !found {
					t.Errorf("no violation mentions %q:\n%s", w, lines(got))
				}
			}
			for _, v := range got {
				if v.Direction != emsp.DirResponse || v.Kind != emsp.Broken || !strings.Contains(v.Ref, ".asciidoc §") {
					t.Errorf("violation %s is not a broken response with a spec reference", v)
				}
			}
		})
	}
}

func TestTokenCReusedIsAViolation(t *testing.T) {
	t.Parallel()
	m, cpo := newRegistered(t)
	cpo.set(func(f *fakeCPO) { f.reuseTokenC = true })
	if _, err := m.UpdateCredentials(context.Background()); err != nil {
		t.Fatal(err)
	}
	// credentials.asciidoc § PUT Method: "If successful, the server must
	// generate a new credentials token for the client".
	vs := expectViolations(t, m, "must generate a new credentials token")
	if vs[0].Ref != "credentials.asciidoc § PUT Method" {
		t.Errorf("ref = %q", vs[0].Ref)
	}
}

func TestHTTPErrorForAValidRequest(t *testing.T) {
	t.Parallel()
	m, cpo := newRegistered(t)
	cpo.set(func(f *fakeCPO) { f.commandHTTPError = true })
	_, _, err := m.SendCommand(context.Background(), "UNLOCK_CONNECTOR", map[string]any{
		"location_id": "LOC1", "evse_uid": "E1", "connector_id": "1"})
	if err != nil {
		t.Fatal(err)
	}
	// status_codes.asciidoc: "an HTTP error status code MUST NOT be returned".
	expectViolations(t, m, "HTTP 400 for a request that reached the OCPI layer")
}

func TestSessionsReceiver(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)

	a := send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/S1", body: session("S1", "ACTIVE", "2026-01-01T10:00:00Z")})
	if a.status != http.StatusCreated || statusCode(a) != 1000 {
		t.Fatalf("new session PUT: HTTP %d, %v", a.status, a.env)
	}
	// The answer is routed back to the CPO.
	if a.header.Get(emsp.HeaderToPartyID) != "EXA" || a.header.Get(emsp.HeaderFromPartyID) != "ABC" {
		t.Errorf("routing headers of the answer: %v", a.header)
	}
	patch := map[string]any{"kwh": 1.5, "last_updated": "2026-01-01T10:05:00Z",
		"charging_periods": []any{map[string]any{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": []any{map[string]any{"type": "ENERGY", "volume": 1.5}}}}}
	if a := send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S1", body: patch}); statusCode(a) != 1000 {
		t.Fatalf("PATCH: %v", a.env)
	}
	m.RequireNoViolations(t)
	s := m.WaitForSession(t, time.Second, func(s emsp.SessionRecord) bool { return s.ID == "S1" })
	if len(s.Updates) != 2 || s.Current["kwh"].(interface{ String() string }).String() != "1.5" {
		t.Errorf("session after PATCH: %+v", s)
	}

	// The same PATCH again is a duplicate; its last_updated equal is fine.
	send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S1", body: patch})
	// It also adds its charging period a second time, which then starts
	// when the one before does.
	vs := expectViolations(t, m, "same Session PATCH was sent again", "charging periods must start in order")
	if vs[0].Kind != emsp.Duplicate || vs[1].Kind != emsp.Broken {
		t.Errorf("kinds = %s, %s, want duplicate, broken", vs[0].Kind, vs[1].Kind)
	}

	// Going back in time.
	send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S1", body: map[string]any{"last_updated": "2026-01-01T09:00:00Z"}})
	expectViolations(t, m, "last_updated went back in time")

	// A PATCH without last_updated is answered 2001 and not applied.
	a = send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S1", body: map[string]any{"kwh": 3}})
	if statusCode(a) != 2001 {
		t.Errorf("PATCH without last_updated answered %v", a.env)
	}
	expectViolations(t, m, "last_updated: a PATCH must contain last_updated")

	// COMPLETED: kwh must be the ENERGY of the periods, and nothing changes
	// after.
	send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S1", body: map[string]any{
		"status": "COMPLETED", "kwh": 2, "end_date_time": "2026-01-01T10:10:00Z", "last_updated": "2026-01-01T10:10:00Z"}})
	expectViolations(t, m, "adds up to 1.5000 kWh")
	send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S1", body: map[string]any{
		"status": "COMPLETED", "kwh": 1.5, "end_date_time": "2026-01-01T10:10:00Z", "last_updated": "2026-01-01T10:10:00Z"}})
	m.RequireNoViolations(t)
	send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S1", body: map[string]any{"kwh": 1.5, "last_updated": "2026-01-01T10:11:00Z"}})
	expectViolations(t, m, "COMPLETED Session was modified")

	// PATCH of a session never PUT.
	a = send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/S9", body: map[string]any{"last_updated": "2026-01-01T10:11:00Z"}})
	if a.status != http.StatusNotFound {
		t.Errorf("PATCH of an unknown session: HTTP %d", a.status)
	}
	expectViolations(t, m, "a Session is created with PUT")

	// URL and body disagree; the party is not the CPO's.
	send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/S2", body: session("S3", "ACTIVE", "2026-01-01T10:00:00Z")})
	expectViolations(t, m, "differs from the id of the Session pushed")
	a = send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/NL/XYZ/S4", body: session("S4", "ACTIVE", "2026-01-01T10:00:00Z")})
	if a.status != http.StatusNotFound {
		t.Errorf("PUT for another party: HTTP %d", a.status)
	}
	expectViolations(t, m, "SHALL be the same value as country_code", "SHALL be the same value as party_id", "not one of the CPO's CredentialsRoles")
}

func TestRequestTransportViolations(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	put := func(mut func(*http.Request)) cpoAnswer {
		return send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/T1",
			body: session("T1", "ACTIVE", "2026-01-01T10:00:00Z"), mutate: mut})
	}
	cases := []struct {
		name   string
		mut    func(*http.Request)
		status int
		want   string
	}{
		{"no Authorization", func(r *http.Request) { r.Header.Del("Authorization") }, 401, "Authorization header is missing"},
		{"raw token", func(r *http.Request) { r.Header.Set("Authorization", "Token "+m.TokenB()) }, 401, "not Base64"},
		{"wrong scheme", func(r *http.Request) { r.Header.Set("Authorization", "Bearer abc") }, 401, `literal "Token"`},
		{"unknown token", func(r *http.Request) { r.Header.Set("Authorization", "Token YWJj") }, 401, "did not issue"},
		{"no X-Request-ID", func(r *http.Request) { r.Header.Del("X-Request-ID") }, 201, "X-Request-ID is missing"},
		{"no X-Correlation-ID", func(r *http.Request) { r.Header.Del("X-Correlation-ID") }, 200, "X-Correlation-ID is missing"},
		{"no Content-Type", func(r *http.Request) { r.Header.Del("Content-Type") }, 200, "Content-Type SHALL be application/json"},
		{"wrong TO party", func(r *http.Request) { r.Header.Set(emsp.HeaderToPartyID, "XYZ") }, 200, "TO headers of a request must name the mock"},
		{"wrong FROM party", func(r *http.Request) { r.Header.Set(emsp.HeaderFromPartyID, "QQQ") }, 200, "FROM headers of a request"},
		{"routing header too long", func(r *http.Request) { r.Header.Set(emsp.HeaderFromCountryCode, "DEU") }, 200, "CiString(2)"},
	}
	for _, tc := range cases {
		a := put(tc.mut)
		if a.status != tc.status {
			t.Errorf("%s: HTTP %d, want %d", tc.name, a.status, tc.status)
		}
		got := m.Consume(func(emsp.Violation) bool { return true })
		found := false
		for _, v := range got {
			found = found || strings.Contains(v.String(), tc.want)
		}
		// A wrong FROM party also fails the client owned URL check; only the
		// wanted one matters here.
		if !found {
			t.Errorf("%s: no violation mentions %q:\n%s", tc.name, tc.want, lines(got))
		}
	}

	// A request id used twice is a duplicate.
	mut := func(r *http.Request) { r.Header.Set("X-Request-ID", "same-id") }
	send(t, m, cpoRequest{method: http.MethodGet, path: "/2.3.0/sessions/DE/EXA/T1", mutate: mut})
	send(t, m, cpoRequest{method: http.MethodGet, path: "/2.3.0/sessions/DE/EXA/T1", mutate: mut})
	vs := expectViolations(t, m, "X-Request-ID was already used")
	if vs[0].Kind != emsp.Duplicate {
		t.Errorf("kind = %s", vs[0].Kind)
	}

	// Routing headers on a Configuration Module.
	send(t, m, cpoRequest{method: http.MethodGet, path: "/versions", mutate: func(r *http.Request) { r.Header.Set(emsp.HeaderFromPartyID, "EXA") }})
	expectViolations(t, m, "OCPI-from-party-id on a request of the Configuration Module versions")

	// Unknown path and a method the interface does not define.
	if a := send(t, m, cpoRequest{method: http.MethodGet, path: "/2.3.0/sessions/DE/EXA"}); a.status != 404 {
		t.Errorf("unknown path: HTTP %d", a.status)
	}
	expectViolations(t, m, "no such endpoint")
	if a := send(t, m, cpoRequest{method: http.MethodDelete, path: "/2.3.0/sessions/DE/EXA/T1"}); a.status != 405 {
		t.Errorf("DELETE session: HTTP %d", a.status)
	}
	expectViolations(t, m, "method DELETE is not defined")

	// A body that is not JSON: "the HTTP error 400 - Bad request MUST be
	// returned".
	if a := send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/T1", body: []byte("{")}); a.status != 400 {
		t.Errorf("bad JSON: HTTP %d", a.status)
	}
	expectViolations(t, m, "not valid JSON")
}

func cdr(id string) map[string]any {
	return map[string]any{
		"country_code": "DE", "party_id": "EXA", "id": id,
		"start_date_time": "2026-01-01T10:00:00Z", "end_date_time": "2026-01-01T11:00:00Z",
		"cdr_token":   map[string]any{"country_code": "NL", "party_id": "ABC", "uid": "04A1B2C3D4", "type": "RFID", "contract_id": "NL-ABC-C1"},
		"auth_method": "WHITELIST",
		"cdr_location": map[string]any{
			"id": "SITE-01", "address": "Musterstrasse 1", "city": "Berlin", "country": "DEU",
			"coordinates": map[string]any{"latitude": "52.520008", "longitude": "13.404954"},
			"evse_uid":    "EVSE-1", "evse_id": "DE*EXA*E001*1", "connector_id": "1",
			"connector_standard": "IEC_62196_T2_COMBO", "connector_format": "CABLE", "connector_power_type": "DC",
		},
		"currency":         "EUR",
		"charging_periods": []any{map[string]any{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": []any{map[string]any{"type": "ENERGY", "volume": 15}}}},
		"total_cost":       map[string]any{"before_taxes": 4.5},
		"total_energy":     15, "total_time": 1, "last_updated": "2026-01-01T11:00:01Z",
	}
}

func TestCDRsReceiver(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	a := send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/cdrs", body: cdr("C1")})
	loc := a.header.Get("Location")
	if a.status != http.StatusCreated || statusCode(a) != 1000 || !strings.HasPrefix(loc, m.BaseURL()) {
		t.Fatalf("POST CDR: HTTP %d, Location %q, %v", a.status, loc, a.env)
	}
	m.RequireNoViolations(t)
	if got := send(t, m, cpoRequest{method: http.MethodGet, path: strings.TrimPrefix(loc, m.BaseURL())}); statusCode(got) != 1000 {
		t.Errorf("GET the CDR at its Location: %v", got.env)
	}

	// The same id again is a duplicate, answered as before.
	a = send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/cdrs", body: cdr("C1")})
	if a.header.Get("Location") != loc || statusCode(a) != 1000 {
		t.Errorf("duplicate POST: %v %q", a.env, a.header.Get("Location"))
	}
	vs := expectViolations(t, m, "already POSTed")
	if vs[0].Kind != emsp.Duplicate {
		t.Errorf("kind = %s", vs[0].Kind)
	}

	// A credit CDR: everything as the original, total negated.
	credit := cdr("C1-C")
	credit["credit"] = true
	credit["credit_reference_id"] = "C1"
	credit["total_cost"] = map[string]any{"before_taxes": -4.5}
	credit["last_updated"] = "2026-01-02T00:00:00Z"
	if a := send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/cdrs", body: credit}); statusCode(a) != 1000 {
		t.Fatalf("credit CDR: %v", a.env)
	}
	m.RequireNoViolations(t)
	bad := cdr("C1-D")
	bad["credit"] = true
	bad["credit_reference_id"] = "C1"
	bad["total_cost"] = map[string]any{"before_taxes": -4}
	bad["total_energy"] = 14
	bad["charging_periods"] = []any{map[string]any{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": []any{map[string]any{"type": "ENERGY", "volume": 14}}}}
	if a := send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/cdrs", body: bad}); statusCode(a) != 2001 {
		t.Errorf("bad credit CDR answered %v", a.env)
	}
	expectViolations(t, m, "only total_cost is negated", "only total_cost is negated", "negative amounts of the original CDR")
	if n := len(m.RejectedCDRs()); n != 1 {
		t.Errorf("%d rejected CDRs, want 1", n)
	}
}

func TestRealTimeAuthorization(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	loc := map[string]any{"location_id": "SITE-01", "evse_uids": []any{"EVSE-1"}}

	// "When the eMSP does not know the Token, the eMSP SHALL respond with an
	// HTTP status code: 404" and "status code: 2004: Unknown Token, and no
	// data field."
	a := send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/tokens/UNKNOWN1/authorize?type=RFID", body: loc})
	if a.status != 404 || statusCode(a) != 2004 || a.env["data"] != nil {
		t.Errorf("unknown token: HTTP %d %v", a.status, a.env)
	}
	for _, allowed := range []string{"ALLOWED", "BLOCKED", "EXPIRED", "NO_CREDIT", "NOT_ALLOWED"} {
		m.SetAuthorization("TAG-"+allowed, emsp.Authorization{Allowed: allowed})
		a := send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/tokens/TAG-" + allowed + "/authorize?type=RFID", body: loc})
		data, _ := a.env["data"].(map[string]any)
		if statusCode(a) != 1000 || data["allowed"] != allowed {
			t.Errorf("%s: %v", allowed, a.env)
		}
		if _, hasRef := data["authorization_reference"]; hasRef {
			t.Errorf("%s: an authorization_reference was returned unscripted", allowed)
		}
	}
	m.SetAuthorization("TAG-REF", emsp.Authorization{Allowed: "ALLOWED", Reference: "AUTH-1"})
	a = send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/tokens/TAG-REF/authorize?type=RFID", body: loc})
	if data, _ := a.env["data"].(map[string]any); data["authorization_reference"] != "AUTH-1" {
		t.Errorf("scripted reference: %v", a.env)
	}
	// Without LocationReferences: 2002.
	if a := send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/tokens/TAG-REF/authorize"}); statusCode(a) != 2002 {
		t.Errorf("no location: %v", a.env)
	}
	m.RequireNoViolations(t)
	if n := len(m.AuthRequests()); n != 8 {
		t.Errorf("%d auth requests recorded, want 8", n)
	}

	// The Session for TAG-REF at SITE-01 must carry AUTH-1.
	s := session("R1", "ACTIVE", "2026-01-01T10:00:00Z")
	s["cdr_token"].(map[string]any)["uid"] = "TAG-REF"
	s["auth_method"] = "AUTH_REQUEST"
	send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/R1", body: s})
	expectViolations(t, m, `authorization_reference SHALL be "AUTH-1"`)
	s["authorization_reference"] = "AUTH-1"
	send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/R1", body: s})
	m.RequireNoViolations(t)
	// One the eMSP never gave.
	s2 := session("R2", "ACTIVE", "2026-01-01T10:00:00Z")
	s2["authorization_reference"] = "MADE-UP"
	send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/R2", body: s2})
	expectViolations(t, m, "the eMSP gave none")
}

// A START_SESSION the CPO turned down (EVSE_OCCUPIED) starts no session, so its
// authorization_reference is not "relevant to this Session"
// (mod_sessions.asciidoc, Session object, authorization_reference): the
// running session keeps the reference of the command that started it. While the
// result is still on its way either value may be right.
func TestARefusedCommandsReferenceIsNotTheSessions(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	token := m.Token("04A1B2C3D4", "RFID")
	start := func(ref string) string {
		id, resp, err := m.SendCommand(context.Background(), "START_SESSION", map[string]any{
			"location_id": "SITE-01", "evse_uid": "EVSE-1", "token": token, "authorization_reference": ref})
		if err != nil || resp.Object()["result"] != "ACCEPTED" {
			t.Fatalf("SendCommand: %v %+v", err, resp)
		}
		return id
	}
	put := func(ref string) {
		s := session("S1", "ACTIVE", "2026-01-01T10:00:00Z")
		s["authorization_reference"] = ref
		send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/S1", body: s})
	}

	first := start("ref-A")
	send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/commands/START_SESSION/" + first, body: map[string]any{"result": "ACCEPTED"}})
	second := start("ref-B")

	// Pending: both are allowed.
	put("ref-A")
	put("ref-B")
	m.RequireNoViolations(t)

	send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/commands/START_SESSION/" + second, body: map[string]any{"result": "EVSE_OCCUPIED"}})
	put("ref-A")
	m.RequireNoViolations(t)
	put("ref-B")
	expectViolations(t, m, `authorization_reference SHALL be "ref-A"`)

	// TIMEOUT says nothing about whether the station did it (a reservation
	// answered too late is held all the same): either reference may be right.
	third := start("ref-C")
	send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/commands/START_SESSION/" + third, body: map[string]any{"result": "TIMEOUT"}})
	put("ref-C")
	put("ref-A")
	m.RequireNoViolations(t)
	put("ref-B")
	expectViolations(t, m, `authorization_reference SHALL be "ref-C"`)
}

func TestCommandResults(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	id, resp, err := m.SendCommand(context.Background(), "UNLOCK_CONNECTOR", map[string]any{
		"location_id": "LOC1", "evse_uid": "E1", "connector_id": "1"})
	if err != nil || resp.Object()["result"] != "ACCEPTED" {
		t.Fatalf("SendCommand: %v %+v", err, resp)
	}
	path := "/2.3.0/commands/UNLOCK_CONNECTOR/" + id
	send(t, m, cpoRequest{method: http.MethodPost, path: path, body: map[string]any{"result": "ACCEPTED"}})
	if got := m.WaitForCommandResult(t, time.Second, id, 1); got["result"] != "ACCEPTED" {
		t.Errorf("result = %v", got)
	}
	m.RequireNoViolations(t)
	send(t, m, cpoRequest{method: http.MethodPost, path: path, body: map[string]any{"result": "ACCEPTED"}})
	if vs := expectViolations(t, m, "same CommandResult was POSTed again"); vs[0].Kind != emsp.Duplicate {
		t.Errorf("kind = %s", vs[0].Kind)
	}
	send(t, m, cpoRequest{method: http.MethodPost, path: "/2.3.0/commands/UNLOCK_CONNECTOR/cmd-999", body: map[string]any{"result": "ACCEPTED"}})
	expectViolations(t, m, "never gave as response_url")
	send(t, m, cpoRequest{method: http.MethodPost, path: path, body: map[string]any{"result": "DONE"}})
	expectViolations(t, m, "CommandResultType must be one of")

	// The mock refuses to send a broken command: that is a bug in the test.
	if _, _, err := m.SendCommand(context.Background(), "START_SESSION", map[string]any{"location_id": "LOC1"}); err == nil {
		t.Error("a START_SESSION without a token was sent")
	}
}

func TestLocationsReceiver(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	patch := func(status, at string) cpoAnswer {
		return send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/locations/DE/EXA/SITE-01/EVSE-1",
			body: map[string]any{"status": status, "last_updated": at}})
	}
	if a := patch("CHARGING", "2026-01-01T10:00:00Z"); statusCode(a) != 1000 {
		t.Fatalf("PATCH: %v", a.env)
	}
	u := m.WaitForLocationUpdate(t, time.Second, func(u emsp.LocationUpdate) bool { return u.EVSEUID == "EVSE-1" })
	if u.Body["status"] != "CHARGING" {
		t.Errorf("update = %+v", u)
	}
	m.RequireNoViolations(t)
	patch("AVAILABLE", "2026-01-01T09:00:00Z")
	expectViolations(t, m, "went back in time")
	patch("FREE", "2026-01-01T11:00:00Z")
	expectViolations(t, m, "Status must be one of")
	send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/locations/DE/EXA/SITE-01/EVSE-1", body: map[string]any{"status": "AVAILABLE"}})
	expectViolations(t, m, "must contain last_updated")
}

func TestFaults(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	put := func(id string) (int, int, error) {
		a := send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/" + id, body: session(id, "ACTIVE", "2026-01-01T10:00:00Z")})
		return a.status, statusCode(a), nil
	}
	m.InjectFault(emsp.ModSessions, http.MethodPut, emsp.Fault{Kind: emsp.FaultHTTPStatus, HTTPStatus: 503, Times: 2})
	for i := range 2 {
		if st, _, _ := put("F1"); st != 503 {
			t.Errorf("request %d: HTTP %d, want 503", i, st)
		}
	}
	if st, _, _ := put("F1"); st != 201 {
		t.Errorf("after the faults: HTTP %d, want 201", st)
	}
	m.InjectFault(emsp.ModSessions, "", emsp.Fault{Kind: emsp.FaultOCPIStatus, OCPIStatus: 3000})
	if st, code, _ := put("F2"); st != 200 || code != 3000 {
		t.Errorf("OCPI fault: HTTP %d, %d", st, code)
	}
	m.InjectFault(emsp.ModSessions, "", emsp.Fault{Kind: emsp.FaultDrop})
	if err := sendErr(t, m, cpoRequest{method: http.MethodGet, path: "/2.3.0/sessions/DE/EXA/F1"}); err == nil {
		t.Error("a dropped request got an answer")
	}
	m.InjectFault(emsp.ModSessions, "", emsp.Fault{Kind: emsp.FaultDelay, Delay: 200 * time.Millisecond})
	start := time.Now()
	if st, _, _ := put("F3"); st != 201 || time.Since(start) < 200*time.Millisecond {
		t.Errorf("delay: HTTP %d after %s", st, time.Since(start))
	}
	if m.FaultsLeft() != 0 {
		t.Errorf("%d faults left", m.FaultsLeft())
	}

	// Unreachable: connection refused, then back on the same address.
	addr := m.Addr()
	if err := m.SetUnreachable(true); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Error("the mock is still reachable")
	}
	if err := m.SetUnreachable(false); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := put("F4"); st != 201 || m.Addr() != addr {
		t.Errorf("back online: HTTP %d on %s", st, m.Addr())
	}
	m.RequireNoViolations(t)
}

func TestUnregisterByTheCPO(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	if a := send(t, m, cpoRequest{method: http.MethodDelete, path: "/2.3.0/credentials"}); statusCode(a) != 1000 {
		t.Fatalf("DELETE: %v", a.env)
	}
	if !m.UnregisteredByCPO() {
		t.Error("not recorded")
	}
	// "Both parties must end any automated communication."
	if a := send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/U1", body: session("U1", "ACTIVE", "2026-01-01T10:00:00Z")}); a.status != 401 {
		t.Errorf("after unregistering: HTTP %d", a.status)
	}
	expectViolations(t, m, "end any automated communication")
}

// A call the mock makes before it knows the CPO's party carries no routing
// headers, so the answer cannot name the mock: only its FROM is required.
func TestRoutingOfAnAnswerToAnUnnamedRequest(t *testing.T) {
	t.Parallel()
	m, err := emsp.New(emsp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	cpo := newFakeCPO(t)
	// The fake answers 401 for locations with FROM DE*EXA and TO echoed from
	// the request, which here is empty.
	resp, err := m.Call(context.Background(), emsp.CallSpec{Module: emsp.ModLocations, Method: http.MethodGet,
		URL: cpo.srv.URL + "/ocpi/2.3.0/locations", Token: "x", AllowHTTP: []int{http.StatusUnauthorized}})
	if err != nil || resp.HTTPStatus != 401 {
		t.Fatal(err, resp)
	}
	// Not registered, the mock knows no CPO party to check FROM against.
	m.RequireNoViolations(t)
	cpo.set(func(f *fakeCPO) { f.noRoutingHeaders = true })
	_, _ = m.Call(context.Background(), emsp.CallSpec{Module: emsp.ModLocations, Method: http.MethodGet,
		URL: cpo.srv.URL + "/ocpi/2.3.0/locations", Token: "x", AllowHTTP: []int{http.StatusUnauthorized}})
	expectViolations(t, m, "OCPI-from-party-id is missing", "OCPI-from-country-code is missing")
}

// status_codes.asciidoc § Status codes: HTTP 400 is for "a message [that] does
// not contain a valid JSON string"; a request that is valid JSON, or has no
// body, "addresses an existing resource" and gets no HTTP error. A scenario
// that allows 400 gets it for the first only.
func TestHTTP400IsOnlyForABodyThatIsNotJSON(t *testing.T) {
	t.Parallel()
	m, cpo := newRegistered(t)
	url := cpo.srv.URL + "/ocpi/2.3.0/locations?answer400=1"
	call := func(body any) {
		t.Helper()
		resp, err := m.Call(context.Background(), emsp.CallSpec{Module: emsp.ModLocations, Method: http.MethodGet,
			URL: url, Token: m.TokenC(), Body: body, AllowHTTP: []int{http.StatusBadRequest}})
		if err != nil || resp.HTTPStatus != http.StatusBadRequest {
			t.Fatal(err, resp)
		}
	}
	call([]byte("{not json"))
	m.RequireNoViolations(t)

	call(nil)
	call([]byte(`{"a": 1}`))
	call(map[string]any{"a": 1})
	expectViolations(t, m, "HTTP 400 for a request whose body is valid JSON", "HTTP 400 for a request whose body is valid JSON",
		"HTTP 400 for a request whose body is valid JSON")
}

// mod_sessions.asciidoc § SessionStatus enum: RESERVATION is "started due to a
// reservation, charging has not yet started": no energy and no periods, and a
// session that has left it does not come back. A reservation can end without
// charging, COMPLETED with no energy (§ Reservation).
func TestSessionReservationRules(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	put := func(id string, body map[string]any) {
		t.Helper()
		send(t, m, cpoRequest{method: http.MethodPut, path: "/2.3.0/sessions/DE/EXA/" + id, body: body})
	}
	patch := func(id string, body map[string]any) {
		t.Helper()
		send(t, m, cpoRequest{method: http.MethodPatch, path: "/2.3.0/sessions/DE/EXA/" + id, body: body})
	}

	put("R1", session("R1", "RESERVATION", "2026-01-01T10:00:00Z"))
	patch("R1", map[string]any{"status": "ACTIVE", "start_date_time": "2026-01-01T10:20:00Z", "kwh": 0, "last_updated": "2026-01-01T10:20:00Z"})
	m.RequireNoViolations(t)
	patch("R1", map[string]any{"status": "RESERVATION", "last_updated": "2026-01-01T10:21:00Z"})
	expectViolations(t, m, "went back to RESERVATION from ACTIVE")

	// A reservation that is never used.
	put("R2", session("R2", "RESERVATION", "2026-01-01T10:00:00Z"))
	patch("R2", map[string]any{"status": "COMPLETED", "kwh": 0, "end_date_time": "2026-01-01T10:30:00Z", "last_updated": "2026-01-01T10:30:00Z"})
	m.RequireNoViolations(t)

	// Energy before charging has started.
	bad := session("R3", "RESERVATION", "2026-01-01T10:00:00Z")
	bad["kwh"] = 2.5
	put("R3", bad)
	expectViolations(t, m, "a RESERVATION Session has kwh")
	bad = session("R4", "RESERVATION", "2026-01-01T10:00:00Z")
	bad["charging_periods"] = []any{map[string]any{"start_date_time": "2026-01-01T10:00:00Z", "dimensions": []any{map[string]any{"type": "ENERGY", "volume": 0}}}}
	put("R4", bad)
	expectViolations(t, m, "a RESERVATION Session has charging periods")
}

// transport_and_format.asciidoc § Paginated Response: "multiple calls to the
// same URL ... result in the same objects being returned", so an object that
// comes on two pages of one crawl is a violation, which no single page shows.
func TestPullFindsAnObjectOnTwoPages(t *testing.T) {
	t.Parallel()
	m, cpo := newRegistered(t)
	cpo.set(func(f *fakeCPO) { f.dupAcrossPages = true })
	if _, err := m.Pull(context.Background(), emsp.ModLocations, emsp.PullQuery{}); err != nil {
		t.Fatal(err)
	}
	vs := expectViolations(t, m, "comes on two pages of one crawl")
	if vs[0].Ref != "transport_and_format.asciidoc § Paginated Response" {
		t.Errorf("ref = %q", vs[0].Ref)
	}
}

// date_from is inclusive on the real timestamp, fraction included: the mock
// sends it with milliseconds and does not round it down to the second. The
// fake CPO ignores the filter, so L2 (10:00:00.000) is before 10:00:00.500.
func TestPullChecksDateFromOnMilliseconds(t *testing.T) {
	t.Parallel()
	m, _ := newRegistered(t)
	from := time.Date(2026, 1, 2, 10, 0, 0, 500_000_000, time.UTC)
	if _, err := m.Pull(context.Background(), emsp.ModLocations, emsp.PullQuery{DateFrom: from, Limit: 3}); err != nil {
		t.Fatal(err)
	}
	// The fake's page holds two objects and its Link drops the filter: that is
	// a third violation, besides L1 and L2.
	expectViolations(t, m, "last_updated before date_from", "last_updated before date_from", "must keep the filter date_from")
}

// X-Total-Count is "the total number of objects available ... that match the
// given query": a crawl that ends with fewer than it said is a violation, on
// top of the page that lacked its Link.
func TestPullFindsFewerObjectsThanTheTotal(t *testing.T) {
	t.Parallel()
	m, cpo := newRegistered(t)
	cpo.set(func(f *fakeCPO) { f.noNextLink = true })
	if _, err := m.Pull(context.Background(), emsp.ModLocations, emsp.PullQuery{}); err != nil {
		t.Fatal(err)
	}
	expectViolations(t, m, "no Link to the next page", "X-Total-Count is 3 on every page, but the pages hold 2 objects")
}

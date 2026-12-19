package compliance_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// The pull scenarios (ENG-919): the eMSP reads Sessions and CDRs from cpms
// with GET, over a date range and across several pages, and gets what was
// pushed.

// startSessionWith starts a session on EVSE n with START_SESSION and waits
// until the mock holds it as ACTIVE with a charging period, so that the
// pulled and the pushed copies are not empty ones. It returns the Session's id.
func (r *rig) startSessionWith(n int, uid, ref string) string {
	r.t.Helper()
	m := r.emsp
	_, resp, err := m.SendCommand(ctx(r.t), "START_SESSION", map[string]any{
		"token": m.Token(uid, "RFID"), "location_id": locationID, "evse_uid": evseUID(n), "authorization_reference": ref,
	})
	if err != nil || resp.StatusCode != 1000 {
		r.t.Fatalf("START_SESSION: %v %+v", err, resp)
	}
	byRef := func(s emsp.SessionRecord) bool { return s.Current["authorization_reference"] == ref }
	s := m.WaitForSession(r.t, 15*time.Second, func(s emsp.SessionRecord) bool { return byRef(s) && s.Status() == "ACTIVE" })
	m.WaitFor(r.t, "a charging period of "+ref, 20*time.Second, func() bool {
		for _, ss := range m.Sessions() {
			if p, _ := ss.Current["charging_periods"].([]any); byRef(ss) && len(p) >= 1 {
				return true
			}
		}
		return false
	})
	return s.ID
}

// finishSession stops the session on EVSE n and waits until the mock holds it
// COMPLETED.
func (r *rig) finishSession(n int, id string) {
	r.t.Helper()
	r.mustCLI("stop", "--evse", evseUID(n))
	r.emsp.WaitForSession(r.t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.ID == id && s.Status() == "COMPLETED" })
}

func (r *rig) pushedSession(id string) emsp.SessionRecord {
	r.t.Helper()
	for _, s := range r.emsp.Sessions() {
		if s.ID == id {
			return s
		}
	}
	r.t.Fatalf("the mock holds no Session %s", id)
	return emsp.SessionRecord{}
}

func ids(list []map[string]any) []string {
	out := []string{}
	for _, o := range list {
		out = append(out, o["id"].(string))
	}
	return out
}

// num reads a JSON number the mock decoded (as a json.Number).
func num(t *testing.T, v any) float64 {
	t.Helper()
	n, ok := v.(json.Number)
	if !ok {
		t.Fatalf("%v (%T) is not a JSON number", v, v)
	}
	f, err := n.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func lastUpdated(t *testing.T, o map[string]any) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, o["last_updated"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// Scenario: the eMSP pulls Sessions and CDRs.
//
//	mod_sessions.asciidoc § Sender Interface: "Fetch Session objects of charging
//	sessions last updated between the `{date_from}` and `{date_to}`
//	(paginated)." and, under Request Parameters, "Only Sessions with
//	`last_update` between the given `{date_from}` (including) and `{date_to}`
//	(excluding) will be returned."
//	mod_cdrs.asciidoc § Sender Interface: the same for CDRs, "last updated
//	(which in the current version of OCPI can only be the creation Date/Time)".
//	transport_and_format.asciidoc § Paginated Response: X-Total-Count, X-Limit
//	and "Link to the 'next' page should be provided when this is NOT the last
//	page"; the order is oldest first, so that the pages are the same on every
//	call.
//
// Three sessions on two EVSEs run one after another: two end (each with a CDR),
// the third is still active. A fourth, started at the charger with a tag that
// belongs to no eMSP, has no cdr_token and is not a Session the eMSP can be
// given: it is not served.
func TestScenarioPullSessionsAndCDRs(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger(meterEvery)

	// A driver at the charger, with no eMSP behind the tag.
	r.startLocal(2)
	r.waitStatus("a session on EVSE 2", func(st socket.Status) bool {
		for _, e := range st.EVSEs {
			if e.UID == evseUID(2) && e.Transaction != nil {
				return true
			}
		}
		return false
	})
	r.stopLocal(2)
	r.waitStatus("EVSE 2 to be free again", func(st socket.Status) bool {
		for _, e := range st.EVSEs {
			if e.UID == evseUID(2) && e.Transaction == nil {
				return true
			}
		}
		return false
	})

	a := r.startSessionWith(1, "NL-ABC-C0001", "ref-PULL-A")
	r.finishSession(1, a)
	b := r.startSessionWith(2, "NL-ABC-C0002", "ref-PULL-B")
	r.finishSession(2, b)
	c := r.startSessionWith(1, "NL-ABC-C0003", "ref-PULL-C") // stays active
	m.WaitForCDR(t, 15*time.Second, func(x emsp.CDRRecord) bool { return x.ID == b })

	epoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	pull := func(module string, q emsp.PullQuery) []map[string]any {
		t.Helper()
		got, err := m.Pull(ctx(t), module, q)
		if err != nil {
			t.Fatalf("pull %s %+v: %v", module, q, err)
		}
		return got
	}
	// Sessions, two to a page: three pages' worth in two requests.
	before := m.PulledPages(emsp.ModSessions)
	sessions := pull(emsp.ModSessions, emsp.PullQuery{DateFrom: epoch, Limit: 2})
	if got := ids(sessions); !reflect.DeepEqual(got, []string{a, b, c}) {
		t.Fatalf("sessions pulled %v, want %v (the local session has no eMSP token and is not served)", got, []string{a, b, c})
	}
	if n := m.PulledPages(emsp.ModSessions) - before; n != 2 {
		t.Errorf("%d GETs for 3 sessions at limit 2, want 2 pages", n)
	}
	// What was pulled is what was pushed: the finished sessions, byte for byte,
	// after the mock applied every PUT and PATCH.
	for _, id := range []string{a, b} {
		pulled := sessions[map[string]int{a: 0, b: 1}[id]]
		if pushed := r.pushedSession(id).Current; !reflect.DeepEqual(pulled, pushed) {
			t.Errorf("session %s pulled %v, pushed %v", id, pulled, pushed)
		}
		if pulled["status"] != "COMPLETED" || num(t, pulled["kwh"]) <= 0 {
			t.Errorf("session %s: status %v, kwh %v", id, pulled["status"], pulled["kwh"])
		}
	}
	// The active one is in the pull, with what does not change while it runs.
	active := sessions[2]
	pushedC := r.pushedSession(c).Current
	for _, k := range []string{"country_code", "party_id", "id", "start_date_time", "cdr_token", "auth_method",
		"authorization_reference", "location_id", "evse_uid", "connector_id", "currency"} {
		if !reflect.DeepEqual(active[k], pushedC[k]) {
			t.Errorf("active session %s: pulled %v, pushed %v", k, active[k], pushedC[k])
		}
	}
	if active["status"] != "ACTIVE" || active["authorization_reference"] != "ref-PULL-C" {
		t.Errorf("active session = %v", active)
	}

	// Date ranges on last_updated, to the millisecond. A and B are completed, so
	// their last_updated stays; C started after both.
	atA, atB := lastUpdated(t, sessions[0]), lastUpdated(t, sessions[1])
	ms := time.Millisecond
	for _, tc := range []struct {
		name string
		q    emsp.PullQuery
		want []string
	}{
		{"from A, inclusive", emsp.PullQuery{DateFrom: atA}, []string{a, b, c}},
		{"after A by a millisecond", emsp.PullQuery{DateFrom: atA.Add(ms)}, []string{b, c}},
		{"from B, inclusive", emsp.PullQuery{DateFrom: atB}, []string{b, c}},
		{"until B, exclusive", emsp.PullQuery{DateFrom: epoch, DateTo: atB}, []string{a}},
		{"until B and a millisecond", emsp.PullQuery{DateFrom: epoch, DateTo: atB.Add(ms)}, []string{a, b}},
		{"until A, exclusive", emsp.PullQuery{DateFrom: epoch, DateTo: atA}, []string{}},
		{"from A to B", emsp.PullQuery{DateFrom: atA, DateTo: atB}, []string{a}},
		{"from B to a millisecond later", emsp.PullQuery{DateFrom: atB, DateTo: atB.Add(ms)}, []string{b}},
		{"from the future", emsp.PullQuery{DateFrom: time.Now().Add(time.Hour)}, []string{}},
	} {
		if got := ids(pull(emsp.ModSessions, tc.q)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("sessions %s: %v, want %v", tc.name, got, tc.want)
		}
	}

	// A paged pull gives the same as one big page, in the same order.
	if got := ids(pull(emsp.ModSessions, emsp.PullQuery{DateFrom: epoch, Limit: 1})); !reflect.DeepEqual(got, []string{a, b, c}) {
		t.Errorf("sessions at limit 1: %v", got)
	}
	// The Link of every page keeps date_to as well (the mock checks it), and the
	// pages of a range are those of the range.
	if got := ids(pull(emsp.ModSessions, emsp.PullQuery{DateFrom: epoch, DateTo: atB.Add(ms), Limit: 1})); !reflect.DeepEqual(got, []string{a, b}) {
		t.Errorf("sessions until B at limit 1: %v", got)
	}
	// An offset starts where it says.
	if got := ids(pull(emsp.ModSessions, emsp.PullQuery{DateFrom: epoch, Offset: 2})); !reflect.DeepEqual(got, []string{c}) {
		t.Errorf("sessions from offset 2: %v", got)
	}

	// CDRs: one per finished session, two to a page, one per page.
	cdrs := pull(emsp.ModCDRs, emsp.PullQuery{Limit: 1})
	if got := ids(cdrs); !reflect.DeepEqual(got, []string{a, b}) {
		t.Fatalf("CDRs pulled %v, want %v", got, []string{a, b})
	}
	for _, p := range m.CDRs() {
		var pulled map[string]any
		for _, x := range cdrs {
			if x["id"] == p.ID {
				pulled = x
			}
		}
		if !reflect.DeepEqual(pulled, p.Body) {
			t.Errorf("CDR %s pulled %v, pushed %v", p.ID, pulled, p.Body)
		}
	}
	atCA, atCB := lastUpdated(t, cdrs[0]), lastUpdated(t, cdrs[1])
	for _, tc := range []struct {
		name string
		q    emsp.PullQuery
		want []string
	}{
		{"no range", emsp.PullQuery{}, []string{a, b}},
		{"from the first, inclusive", emsp.PullQuery{DateFrom: atCA}, []string{a, b}},
		{"after the first by a millisecond", emsp.PullQuery{DateFrom: atCA.Add(ms)}, []string{b}},
		{"until the second, exclusive", emsp.PullQuery{DateTo: atCB}, []string{a}},
		{"until the second and a millisecond", emsp.PullQuery{DateTo: atCB.Add(ms)}, []string{a, b}},
		{"from the first until the first", emsp.PullQuery{DateFrom: atCA, DateTo: atCA}, []string{}},
		{"from the first to the second", emsp.PullQuery{DateFrom: atCA, DateTo: atCB}, []string{a}},
		{"after the second", emsp.PullQuery{DateFrom: atCB.Add(ms)}, []string{}},
	} {
		if got := ids(pull(emsp.ModCDRs, tc.q)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("CDRs %s: %v, want %v", tc.name, got, tc.want)
		}
	}

	// The session still running ends; its CDR is then in the next pull, last.
	r.finishSession(1, c)
	m.WaitForCDR(t, 15*time.Second, func(x emsp.CDRRecord) bool { return x.ID == c })
	if got := ids(pull(emsp.ModCDRs, emsp.PullQuery{DateFrom: atCB.Add(ms), Limit: 5})); !reflect.DeepEqual(got, []string{c}) {
		t.Errorf("CDRs after the second: %v, want [%s]", got, c)
	}
	done := pull(emsp.ModSessions, emsp.PullQuery{DateFrom: epoch})
	if got := ids(done); !reflect.DeepEqual(got, []string{a, b, c}) || done[2]["status"] != "COMPLETED" ||
		!reflect.DeepEqual(done[2], r.pushedSession(c).Current) {
		t.Errorf("sessions after the third ended: %v; the last %v", got, done[2])
	}
}

// Scenario: requests to the Sender interfaces that are wrong, and the one
// request the Sessions interface defines besides GET.
//
//	mod_sessions.asciidoc § Request Parameters: date_from is Required "yes"
//	(the module's examples omit it; the stricter reading is taken, and cpms asks
//	for it with 2001).
//	status_codes.asciidoc § Status codes: a request that reached the OCPI layer
//	gets HTTP 200 with a 2xxx code.
//	mod_sessions.asciidoc § ChargingPreferencesResponse: "If a PUT with
//	`ChargingPreferences` is received for an EVSE that does not have the
//	capability `CHARGING_PREFERENCES_CAPABLE`, the receiver should respond with an
//	HTTP status of 404 and an OCPI status code of 2001".
func TestScenarioPullRequestsThatAreWrong(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger(meterEvery)
	id := r.startSessionWith(1, "NL-ABC-C0001", "ref-PULL-D")

	sessURL, _ := m.CPOEndpoint(emsp.ModSessions, "SENDER")
	cdrURL, _ := m.CPOEndpoint(emsp.ModCDRs, "SENDER")
	call := func(module, method, url string, body any, allow ...int) *emsp.Response {
		t.Helper()
		resp, err := m.Call(context.Background(), emsp.CallSpec{
			Module: module, Method: method, URL: url, Token: m.TokenC(), Body: body, AllowHTTP: allow,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, tc := range []struct {
		name, module, url string
	}{
		{"sessions without date_from", emsp.ModSessions, sessURL},
		{"sessions with offset only, as the spec's own example", emsp.ModSessions, sessURL + "?offset=50"},
		{"sessions, date_from that is no date", emsp.ModSessions, sessURL + "?date_from=yesterday"},
		{"sessions, negative offset", emsp.ModSessions, sessURL + "?date_from=2000-01-01T00:00:00Z&offset=-1"},
		{"sessions, limit 0", emsp.ModSessions, sessURL + "?date_from=2000-01-01T00:00:00Z&limit=0"},
		{"cdrs, date_to that is no date", emsp.ModCDRs, cdrURL + "?date_to=2026-13-45T00:00:00Z"},
		{"cdrs, offset that is no number", emsp.ModCDRs, cdrURL + "?offset=abc"},
		{"cdrs, limit 0", emsp.ModCDRs, cdrURL + "?limit=0"},
	} {
		if resp := call(tc.module, http.MethodGet, tc.url, nil); resp.HTTPStatus != http.StatusOK || resp.StatusCode != 2001 {
			t.Errorf("%s: HTTP %d, status_code %d, want 200 and 2001", tc.name, resp.HTTPStatus, resp.StatusCode)
		}
	}
	// A CDR list needs no date_from.
	if resp := call(emsp.ModCDRs, http.MethodGet, cdrURL+"?offset=0", nil); resp.StatusCode != 1000 {
		t.Errorf("cdrs without date_from: status_code %d, want 1000", resp.StatusCode)
	}

	// Charging preferences: for a session cpms has, and for one it has not.
	prefs := map[string]any{"profile_type": "CHEAP", "departure_time": "2099-01-01T08:00:00Z", "energy_need": 20.0}
	for _, sid := range []string{id, "NO-SUCH-SESSION"} {
		resp := call(emsp.ModSessions, http.MethodPut, sessURL+"/"+sid+"/charging_preferences", prefs, http.StatusNotFound)
		if resp.HTTPStatus != http.StatusNotFound || resp.StatusCode != 2001 {
			t.Errorf("charging preferences for %s: HTTP %d, status_code %d, want 404 and 2001", sid, resp.HTTPStatus, resp.StatusCode)
		}
	}
	// Only GET and the charging_preferences PUT: the table says n/a for the rest.
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodDelete} {
		resp := call(emsp.ModSessions, method, sessURL, map[string]any{}, http.StatusMethodNotAllowed)
		if resp.HTTPStatus != http.StatusMethodNotAllowed {
			t.Errorf("%s on the Sessions sender: HTTP %d, want 405", method, resp.HTTPStatus)
		}
	}
	r.finishSession(1, id)
}

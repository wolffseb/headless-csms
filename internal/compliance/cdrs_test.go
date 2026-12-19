package compliance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// The CDR scenarios (ENG-807): a session from START_SESSION to the stop, then
// its CDR, which the mock checks against mod_cdrs.asciidoc, mod_tariffs.asciidoc
// and types.asciidoc, against the Session it belongs to and against the
// tariff it carries (cost and VAT).

// cdrTariff is the static tariff of these scenarios: 0.35 per kWh in steps of
// 10 Wh, 2.40 per hour in steps of a minute, a 0.50 fee, 19 % VAT.
const cdrTariff = `  tariff:
    id: COMPLIANCE-1
    energy_price: 0.35
    time_price: 2.4
    flat_fee: 0.5
    vat: 19
    energy_step_size: 10
    time_step_size: 60
`

func withTariff(o *rigOptions) { o.extraOCPI = cdrTariff }

// withShortCDRTimeout makes cpms give up on a CDR POST after a second, so that
// a slow eMSP does not make a scenario wait for the default ten.
func withShortCDRTimeout(o *rigOptions) {
	o.extraOCPI = cdrTariff + "  cdrs:\n    request_timeout: 1s\n"
}

// meterEvery makes the simulator send meter values; its timestamps have whole
// seconds, so it streams slower than that.
func meterEvery(o *simulator.Options) { o.MeterInterval = 1100 * time.Millisecond }

// chargeAndStop registers the mock, connects the charger, starts a session
// with START_SESSION (with an authorization_reference), lets it run for a few
// meter readings and stops it. It returns the session id.
func (r *rig) chargeAndStop(ref string) string {
	r.t.Helper()
	m := r.emsp
	r.register()
	r.connectCharger(meterEvery)
	_, resp, err := m.SendCommand(ctx(r.t), "START_SESSION", map[string]any{
		"token":                   m.Token("NL-ABC-C0001", "RFID"),
		"location_id":             locationID,
		"evse_uid":                evseUID(1),
		"authorization_reference": ref,
	})
	if err != nil || resp.StatusCode != 1000 {
		r.t.Fatalf("START_SESSION: %v %+v", err, resp)
	}
	s := m.WaitForSession(r.t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	m.WaitFor(r.t, "two charging periods", 20*time.Second, func() bool {
		for _, ss := range m.Sessions() {
			if p, _ := ss.Current["charging_periods"].([]any); len(p) >= 2 {
				return true
			}
		}
		return false
	})
	r.mustCLI("stop", "--evse", evseUID(1))
	m.WaitForSession(r.t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "COMPLETED" })
	return s.ID
}

// Scenario: a session from start to stop. The Session is PUT, PATCHed and
// completed, and then its CDR arrives, with the ids, times, token,
// authorization_reference and kWh of the session and a cost the tariff gives.
func TestScenarioCDRAfterASession(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	id := r.chargeAndStop("ref-CDR-1")
	m := r.emsp

	cdr := m.WaitForCDR(t, 15*time.Second, func(c emsp.CDRRecord) bool { return true })
	checkCDRAgainstSession(t, m, id, cdr, "ref-CDR-1", "COMMAND")
	if !strings.HasPrefix(cdr.Location, "http") {
		t.Errorf("Location = %q", cdr.Location)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
	// The mock has the CDR as soon as cpms is answered; cpms notes it a moment
	// later.
	r.waitCDRState(cdr.ID, "accepted")
}

// waitCDRState polls `cpms cdr list --json` until the CDR is in the state.
// What the mock has received says nothing about what cpms has recorded.
func (r *rig) waitCDRState(id, state string) {
	r.t.Helper()
	var last string
	deadline := time.Now().Add(10 * time.Second)
	for {
		last = r.mustCLI("cdr", "list", "--json")
		var list socket.CDRListResult
		if err := json.Unmarshal([]byte(last), &list); err != nil {
			r.t.Fatalf("decoding cdr list --json: %v", err)
		}
		for _, c := range list.CDRs {
			if c.ID == id && c.State == state {
				return
			}
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("cpms does not list CDR %s as %s:\n%s", id, state, last)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// checkCDRAgainstSession compares the CDR with the Session the mock holds
// after the final PATCH: the same session, token, authorization_reference and
// times, the kWh of the session as total_energy, and a cost that is what the
// scenario's tariff gives. (The mock checks these rules too; this states them
// in the scenario.) It also checks that the session was PUT, PATCHed and
// completed before.
func checkCDRAgainstSession(t *testing.T, m *emsp.EMSP, sessionID string, cdr emsp.CDRRecord, ref, method string) {
	t.Helper()
	var sess emsp.SessionRecord
	for _, s := range m.Sessions() {
		if s.ID == sessionID {
			sess = s
		}
	}
	if sess.Status() != "COMPLETED" {
		t.Fatalf("session %s is %q, want COMPLETED when its CDR is checked", sessionID, sess.Status())
	}
	methods := map[string]int{}
	for _, u := range sess.Updates {
		methods[u.Method]++
	}
	if methods[http.MethodPut] < 1 || methods[http.MethodPatch] < 2 {
		t.Errorf("the session got %v, want a PUT and PATCHes up to the final one", methods)
	}
	b, cur := cdr.Body, sess.Current
	if b["session_id"] != sess.ID {
		t.Errorf("session_id %v, session %s", b["session_id"], sess.ID)
	}
	if b["authorization_reference"] != ref || cur["authorization_reference"] != ref || b["auth_method"] != method || cur["auth_method"] != method {
		t.Errorf("authorization_reference/auth_method: CDR %v/%v, session %v/%v; want %s/%s",
			b["authorization_reference"], b["auth_method"], cur["authorization_reference"], cur["auth_method"], ref, method)
	}
	for _, k := range []string{"start_date_time", "end_date_time", "currency", "cdr_token"} {
		if !reflect.DeepEqual(b[k], cur[k]) {
			t.Errorf("%s: CDR %v, session %v", k, b[k], cur[k])
		}
	}
	if b["total_energy"] != cur["kwh"] {
		t.Errorf("total_energy %v, session kwh %v", b["total_energy"], cur["kwh"])
	}
	// The cost is what the tariff in the CDR gives, which the mock verifies
	// (cost and VAT); here it must not be zero (the start fee alone is 0.50).
	total, _ := b["total_cost"].(map[string]any)
	if f, err := strconv.ParseFloat(fmt.Sprint(total["before_taxes"]), 64); err != nil || f <= 0 {
		t.Errorf("total_cost = %v", total)
	}
	cdrTime, _ := time.Parse(time.RFC3339, fmt.Sprint(b["last_updated"]))
	sessTime, _ := time.Parse(time.RFC3339, fmt.Sprint(cur["last_updated"]))
	if cdrTime.Before(sessTime) {
		t.Errorf("the CDR's last_updated %v is before the session's %v", cdrTime, sessTime)
	}
}

// Scenario: a session after RESERVE_NOW. The reservation carries the
// authorization_reference, the driver then starts with the reserved token on
// the reserved EVSE, and the Session and the CDR carry the reference, with
// auth_method COMMAND.
func TestScenarioCDRAfterReserveNow(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	const uid = "NL-ABC-C0002"
	r.connectCharger(meterEvery, func(o *simulator.Options) { o.IDTag = uid })
	_, resp, err := m.SendCommand(ctx(t), "RESERVE_NOW", map[string]any{
		"token":                   m.Token(uid, "RFID"),
		"expiry_date":             time.Now().UTC().Add(30 * time.Minute).Format("2006-01-02T15:04:05Z"),
		"reservation_id":          "res-1",
		"location_id":             locationID,
		"evse_uid":                evseUID(2),
		"authorization_reference": "ref-RESERVE-1",
	})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("RESERVE_NOW: %v %+v", err, resp)
	}
	r.waitStatus("the reservation to be active", func(st socket.Status) bool {
		for _, e := range st.EVSEs {
			if e.UID == evseUID(2) && e.Reservation != nil && e.Reservation.State == "active" {
				return true
			}
		}
		return false
	})
	r.startLocal(2)
	s := m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	m.WaitFor(t, "two charging periods", 20*time.Second, func() bool {
		for _, ss := range m.Sessions() {
			if p, _ := ss.Current["charging_periods"].([]any); len(p) >= 2 {
				return true
			}
		}
		return false
	})
	r.mustCLI("stop", "--evse", evseUID(2))
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "COMPLETED" })
	cdr := m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	checkCDRAgainstSession(t, m, s.ID, cdr, "ref-RESERVE-1", "COMMAND")
}

// Scenario: the eMSP fails the CDR POST: HTTP 503 twice, and a dropped
// connection. cpms sends it again until it is taken, and the mock never holds
// more than one CDR.
func TestScenarioCDRRetriesAfterErrors(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	m.InjectFault(emsp.ModCDRs, http.MethodPost, emsp.Fault{Kind: emsp.FaultHTTPStatus, HTTPStatus: http.StatusServiceUnavailable, Times: 2})
	m.InjectFault(emsp.ModCDRs, http.MethodPost, emsp.Fault{Kind: emsp.FaultDrop})
	r.chargeAndStop("ref-CDR-2")

	m.WaitForCDR(t, 30*time.Second, func(emsp.CDRRecord) bool { return true })
	if m.FaultsLeft() != 0 {
		t.Errorf("%d faults unused", m.FaultsLeft())
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
}

// Scenario: the eMSP is off the network when the session ends, and comes back.
func TestScenarioCDRWaitsForTheEMSP(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger(meterEvery)
	_, resp, err := m.SendCommand(ctx(t), "START_SESSION", map[string]any{
		"token": m.Token("NL-ABC-C0001", "RFID"), "location_id": locationID, "evse_uid": evseUID(1),
		"authorization_reference": "ref-CDR-3",
	})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("START_SESSION: %v %+v", err, resp)
	}
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	// The Session is PUT once cpms has processed StartTransaction, before the
	// station has the StartTransaction.conf. Until it has, it does not know the
	// transaction id and answers a RemoteStopTransaction with Rejected (OCPP 1.6
	// section 5.11), so wait for it to report Charging.
	r.waitStatus("the station to be charging", func(st socket.Status) bool {
		return st.EVSEs[0].Status == "CHARGING" && st.EVSEs[0].Transaction != nil
	})
	if err := m.SetUnreachable(true); err != nil {
		t.Fatal(err)
	}
	r.mustCLI("stop", "--evse", evseUID(1))
	// The CDR is pending while the eMSP is away.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(r.mustCLI("cdr", "list"), "pending") {
		if time.Now().After(deadline) {
			t.Fatalf("no pending CDR:\n%s", r.mustCLI("cdr", "list"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := m.SetUnreachable(false); err != nil {
		t.Fatal(err)
	}
	m.WaitForCDR(t, 30*time.Second, func(emsp.CDRRecord) bool { return true })
	// What the mock missed of the Session while away, cpms sends again from a
	// PUT; the CDR is one.
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
}

// Scenario: the request is slower than cpms waits (ocpi.cdrs.request_timeout, 1 s here): the mock stores the CDR and
// answers after cpms gave up. cpms sends the CDR again with the same id, which
// the mock records as a duplicate (the outcome of the first attempt was
// unknown to cpms, so it cannot tell), and holds one CDR.
func TestScenarioCDRTimeout(t *testing.T) {
	t.Parallel()
	r := newRig(t, withShortCDRTimeout)
	m := r.emsp
	m.InjectFault(emsp.ModCDRs, http.MethodPost, emsp.Fault{Kind: emsp.FaultDelay, Delay: 2500 * time.Millisecond})
	r.chargeAndStop("ref-CDR-4")

	m.WaitFor(t, "the retried CDR", 40*time.Second, func() bool { return m.Received(emsp.ModCDRs, http.MethodPost) >= 2 })
	m.WaitForCDR(t, 10*time.Second, func(emsp.CDRRecord) bool { return true })
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
	// The retry is the duplicate this scenario provokes: cpms never learnt the
	// first attempt got through.
	if dup := m.Consume(func(v emsp.Violation) bool { return v.Kind == emsp.Duplicate && v.Module == emsp.ModCDRs }); len(dup) != 1 {
		t.Errorf("%d duplicate CDR violations, want the one retry", len(dup))
	}
}

// Scenario: a CDR is sent again on purpose (a duplicate, which the mock
// records and cpms is meant to produce), and credited (a credit CDR: new id,
// credit, credit_reference_id, total_cost negated).
func TestScenarioCDRResendAndCredit(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.chargeAndStop("ref-CDR-5")
	orig := m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	id := orig.ID

	// The mock has the CDR as soon as it has answered; cpms notes "accepted"
	// only after it has read the answer, and refuses to resend or credit a CDR
	// it still counts as being sent. So the scenario waits on cpms's own state.
	r.waitCDRState(id, "accepted")
	r.mustCLI("cdr", "resend", id)
	m.WaitFor(t, "the resent CDR", 15*time.Second, func() bool { return m.Received(emsp.ModCDRs, http.MethodPost) >= 2 })
	dup := m.Consume(func(v emsp.Violation) bool { return v.Kind == emsp.Duplicate && v.Module == emsp.ModCDRs })
	if len(dup) != 1 {
		t.Fatalf("%d duplicate violations after a resend, want 1: %v", len(dup), m.Violations())
	}

	// The resend is delivered once cpms says so (it was pending from the
	// moment it was queued).
	r.waitCDRState(id, "accepted")
	r.mustCLI("cdr", "credit", id)
	credit := m.WaitForCDR(t, 15*time.Second, func(c emsp.CDRRecord) bool { return c.Body["credit"] == true })
	if credit.Body["credit_reference_id"] != id || credit.ID != id+"-C" {
		t.Errorf("credit CDR = %v", credit.Body)
	}
	if n := len(m.CDRs()); n != 2 {
		t.Errorf("%d CDRs, want the original and its credit", n)
	}
}

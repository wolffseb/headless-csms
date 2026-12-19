package compliance_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// The fault switch scenarios (ENG-919): `cpms fault arm` makes cpms send a
// broken or a duplicate message, and the mock eMSP, which checks every message
// against the specification, records it as such: Kind Broken or Duplicate. A
// scenario takes the violations it provoked with Consume, so that it still
// fails on any other. The real messages follow a broken one and the object
// cpms keeps is untouched, so each scenario ends with a session that completed
// and a CDR that was taken.

// takeKind takes the violations of one kind on one module.
func takeKind(m *emsp.EMSP, kind emsp.Kind, module string) []emsp.Violation {
	return m.Consume(func(v emsp.Violation) bool { return v.Kind == kind && v.Module == module })
}

// requireNoRetry checks that cpms's senders never saw a failure: the answer to a
// broken copy is for the log only, so the real message is not a retry of
// anything and cpms never "repaired" what it did not know was wrong.
func (r *rig) requireNoRetry() {
	r.t.Helper()
	out := r.runOut.String()
	for _, bad := range []string{"will retry", "will be sent again", "giving up", "will not be retried", "was refused"} {
		if strings.Contains(out, bad) {
			r.t.Errorf("cpms's log says %q: a sender saw a failure of the faulty message\n%s", bad, lastLines(out, 40))
		}
	}
}

func requireOneViolation(t *testing.T, what string, got []emsp.Violation, wantRule string) emsp.Violation {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("%s: %d violations, want exactly 1: %v", what, len(got), got)
	}
	if !strings.Contains(got[0].String(), wantRule) {
		t.Errorf("%s: violation %s does not mention %q", what, got[0], wantRule)
	}
	return got[0]
}

// Scenario: a broken Session message.
//
//	mod_sessions.asciidoc § Session Object: last_updated has cardinality 1.
//
// With the sessions fault armed once, the first message of the session, its
// PUT, is also sent without last_updated, and the mock records it as a Broken
// request and does not store it. The real PUT follows, so the session is there,
// goes on, and completes, and its CDR arrives. Armed once, only one message is
// faulty.
func TestScenarioFaultBrokenSession(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.mustCLI("fault", "arm", "broken", "--module", "sessions")
	if out := r.mustCLI("status"); !strings.Contains(out, "FAULT SWITCH ARMED") {
		t.Errorf("status does not show the armed fault:\n%s", out)
	}
	id := r.chargeAndStop("ref-FAULT-1")
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })

	v := requireOneViolation(t, "broken session", takeKind(m, emsp.Broken, emsp.ModSessions), "last_updated")
	if v.Direction != emsp.DirRequest || !strings.HasPrefix(v.Call, "PUT ") || !strings.Contains(v.Ref, "mod_sessions.asciidoc") {
		t.Errorf("violation = %+v, want a broken PUT request citing mod_sessions.asciidoc", v)
	}
	if v.Path != "last_updated" {
		t.Errorf("violation path = %q, want last_updated", v.Path)
	}
	// The broken copy was not stored, the real message was: one session, all of
	// its updates are the real ones, and it is complete.
	var sess emsp.SessionRecord
	for _, s := range m.Sessions() {
		if s.ID == id {
			sess = s
		}
	}
	if sess.Status() != "COMPLETED" {
		t.Errorf("session %s is %q", id, sess.Status())
	}
	if n := len(m.Sessions()); n != 1 {
		t.Errorf("%d sessions at the mock, want 1", n)
	}
	r.requireNoRetry()
	if n := m.Received(emsp.ModSessions, http.MethodPut); n != 2 {
		t.Errorf("%d session PUTs, want the broken copy and the real one", n)
	}
	// Used up: nothing is armed any more.
	if out := r.mustCLI("fault", "status"); !strings.Contains(out, "nothing is armed") {
		t.Errorf("after one message:\n%s", out)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
}

// Scenario: a duplicate Session PUT. mod_sessions.asciidoc § PUT Method: "When
// a PUT request is received for an existing Session object ... The newly
// received Session object SHALL replace the existing object", so repeating the
// PUT changes nothing; the mock records it as the duplicate it is, and nothing
// else.
func TestScenarioFaultDuplicateSessionPut(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.mustCLI("fault", "arm", "duplicate", "--module", "sessions")
	id := r.chargeAndStop("ref-FAULT-2")
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })

	v := requireOneViolation(t, "duplicate session PUT", takeKind(m, emsp.Duplicate, emsp.ModSessions), "")
	if v.Direction != emsp.DirRequest || !strings.HasPrefix(v.Call, "PUT ") || !strings.HasSuffix(v.Call, "/sessions/"+cpoCountry+"/"+cpoParty+"/"+id) {
		t.Errorf("violation = %s, want the repeated PUT of session %s", v, id)
	}
	for _, s := range m.Sessions() {
		if s.ID == id && s.Status() != "COMPLETED" {
			t.Errorf("session %s is %q", id, s.Status())
		}
	}
}

// Scenario: a duplicate Session PATCH, which is not harmless.
// mod_sessions.asciidoc § PATCH Method: a PATCH with charging_periods "SHALL be
// processed as a request to add all the ChargingPeriod objects to the existing
// Session". A receiver that applies the repeated PATCH adds the period twice,
// and the Session it then holds is wrong: periods that do not start in order,
// and, at the end, more ENERGY than kwh. That is what the fault switch is for:
// the mock applies the PATCH like a naive receiver, records the duplicate, and
// records what it did to its Session. The scenario takes exactly those.
func TestScenarioFaultDuplicateSessionPatch(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger(meterEvery)
	_, resp, err := m.SendCommand(ctx(t), "START_SESSION", map[string]any{
		"token": m.Token("NL-ABC-C0001", "RFID"), "location_id": locationID, "evse_uid": evseUID(1),
		"authorization_reference": "ref-FAULT-6",
	})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("START_SESSION: %v %+v", err, resp)
	}
	// The PUT is in; the next message of the session is its first PATCH.
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	r.mustCLI("fault", "arm", "duplicate", "--module", "sessions")
	m.WaitFor(t, "the duplicate PATCH", 20*time.Second, func() bool {
		for _, v := range m.Violations() {
			if v.Kind == emsp.Duplicate && strings.HasPrefix(v.Call, "PATCH ") {
				return true
			}
		}
		return false
	})
	v := requireOneViolation(t, "duplicate session PATCH", takeKind(m, emsp.Duplicate, emsp.ModSessions), "")
	if v.Direction != emsp.DirRequest {
		t.Errorf("violation = %s", v)
	}
	// What applying it did to the mock's Session: two violations of the object, which no
	// other fault in this run explains.
	r.mustCLI("stop", "--evse", evseUID(1))
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "COMPLETED" })
	effects := takeKind(m, emsp.Broken, emsp.ModSessions)
	if len(effects) == 0 {
		t.Fatal("applying the repeated PATCH left the Session valid: the period was not added twice")
	}
	for _, e := range effects {
		t.Logf("effect of the doubled period: %s", e)
		if !strings.Contains(e.String(), "charging_periods") && !strings.Contains(e.String(), "kwh") {
			t.Errorf("violation %s is not an effect of the doubled period", e)
		}
	}
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	// The CDR carries the real totals; the mock compares it with its own, doubled,
	// Session: those are the same effect, not another fault.
	takeKind(m, emsp.Broken, emsp.ModCDRs)
}

// Scenario: a broken CDR. mod_cdrs.asciidoc § CDR Object: total_energy is a
// number (types.asciidoc § number type), cardinality 1. cpms POSTs the CDR with total_energy as a string, the
// mock refuses it (2001) and keeps it as a rejected one, and the real CDR,
// which follows at once, is taken: the bill is not lost.
func TestScenarioFaultBrokenCDR(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.mustCLI("fault", "arm", "broken", "--module", "cdrs")
	r.chargeAndStop("ref-FAULT-3")
	cdr := m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })

	got := takeKind(m, emsp.Broken, emsp.ModCDRs)
	if len(got) != 1 {
		t.Fatalf("%d broken CDR violations, want exactly 1: %v", len(got), got)
	}
	for _, v := range got {
		if v.Direction != emsp.DirRequest || !strings.Contains(v.String(), "total_energy") || v.Path != "total_energy" || !strings.Contains(v.Ref, "types.asciidoc") {
			t.Errorf("violation %s: want a broken CDR request about total_energy citing types.asciidoc", v)
		}
	}
	if n := len(m.RejectedCDRs()); n != 1 {
		t.Errorf("%d rejected CDRs at the mock, want the broken copy", n)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs at the mock, want the real one", n)
	}
	if _, ok := cdr.Body["total_energy"].(interface{ Float64() (float64, error) }); !ok {
		t.Errorf("the stored CDR's total_energy = %v (%T), want the real number", cdr.Body["total_energy"], cdr.Body["total_energy"])
	}
	// cpms never saw the broken copy's answer: the CDR is accepted, at the first
	// attempt, with no retry.
	r.waitCDRState(cdr.ID, "accepted")
	r.requireNoRetry()
	if n := m.Received(emsp.ModCDRs, http.MethodPost); n != 2 {
		t.Errorf("%d POSTs, want the broken copy and the real CDR", n)
	}
}

// Scenario: a duplicate CDR: the same id POSTed twice. mod_cdrs.asciidoc §
// POST Method: ids are unique per party, so the second is a Duplicate; the mock
// answers it as the first, and holds one CDR.
func TestScenarioFaultDuplicateCDR(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.mustCLI("fault", "arm", "duplicate", "--module", "cdrs")
	id := r.chargeAndStop("ref-FAULT-4")
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	m.WaitFor(t, "the duplicate CDR", 15*time.Second, func() bool { return len(m.Violations()) > 0 })

	v := requireOneViolation(t, "duplicate CDR", takeKind(m, emsp.Duplicate, emsp.ModCDRs), "")
	if v.Direction != emsp.DirRequest || !strings.HasPrefix(v.Call, "POST ") {
		t.Errorf("violation = %s, want a duplicate POST", v)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs at the mock, want 1", n)
	}
	r.waitCDRState(id, "accepted")
}

// Scenario: a broken EVSE status. mod_locations.asciidoc § Status enum: the
// status of an EVSE is one of a list. The first status PATCH after arming is
// sent with an unknown status, the mock refuses it, and the real PATCH follows.
func TestScenarioFaultBrokenLocationsPatch(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger(meterEvery)
	// The status pushes of registration and of the connect are done.
	m.WaitFor(t, "the first status pushes", 10*time.Second, func() bool { return m.Received(emsp.ModLocations, http.MethodPatch) >= 2 })
	time.Sleep(300 * time.Millisecond)
	before := m.Received(emsp.ModLocations, http.MethodPatch)

	r.mustCLI("fault", "arm", "broken", "--module", "locations")
	r.startLocal(1)
	m.WaitFor(t, "a status push after arming", 10*time.Second, func() bool { return m.Received(emsp.ModLocations, http.MethodPatch) >= before+2 })

	v := requireOneViolation(t, "broken status", takeKind(m, emsp.Broken, emsp.ModLocations), "status")
	if v.Direction != emsp.DirRequest || !strings.Contains(v.Ref, "mod_locations.asciidoc") {
		t.Errorf("violation = %s", v)
	}
	r.stopLocal(1)
}

// Scenario: nothing is faulty unless armed, and clearing disarms. A whole session
// goes out with every message once: the mock sees one PUT, the CDR once, and
// records nothing.
func TestScenarioFaultOffByDefaultAndCleared(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	if out := r.mustCLI("fault", "status"); !strings.Contains(out, "nothing is armed") {
		t.Errorf("at start:\n%s", out)
	}
	r.mustCLI("fault", "arm", "broken", "--module", "sessions", "--count", "5")
	r.mustCLI("fault", "arm", "duplicate", "--module", "cdrs", "--count", "5")
	r.mustCLI("fault", "clear")

	id := r.chargeAndStop("ref-FAULT-5")
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	r.waitCDRState(id, "accepted")

	if n := m.Received(emsp.ModCDRs, http.MethodPost); n != 1 {
		t.Errorf("%d CDR POSTs, want 1", n)
	}
	if n := m.Received(emsp.ModSessions, http.MethodPut); n != 1 {
		t.Errorf("%d session PUTs, want 1", n)
	}
	for _, s := range m.Sessions() {
		puts := 0
		for _, u := range s.Updates {
			if u.Method == http.MethodPut {
				puts++
			}
		}
		if s.ID == id && puts != 1 {
			t.Errorf("session %s got %d PUTs", id, puts)
		}
	}
	// Anything recorded fails the scenario in the rig's cleanup.
}

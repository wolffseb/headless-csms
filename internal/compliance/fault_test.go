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
	// Used up: nothing is armed any more.
	if out := r.mustCLI("fault", "status"); !strings.Contains(out, "nothing is armed") {
		t.Errorf("after one message:\n%s", out)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
}

// Scenario: a duplicate Session message. mod_sessions.asciidoc § PUT Method:
// "When a PUT request is received for an existing Session object ... SHALL
// replace the existing object", so a repeated PUT is harmless; the mock
// records it as the duplicate it is. The same for the next message, a PATCH,
// which a careless receiver would apply twice.
func TestScenarioFaultDuplicateSession(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.mustCLI("fault", "arm", "duplicate", "--module", "sessions", "--count", "2")
	id := r.chargeAndStop("ref-FAULT-2")
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })

	got := takeKind(m, emsp.Duplicate, emsp.ModSessions)
	if len(got) != 2 {
		t.Fatalf("%d duplicate violations, want 2 (the PUT and the first PATCH): %v", len(got), got)
	}
	if !strings.HasPrefix(got[0].Call, "PUT ") || !strings.HasPrefix(got[1].Call, "PATCH ") {
		t.Errorf("duplicates are %q and %q, want the PUT and then the PATCH", got[0].Call, got[1].Call)
	}
	for _, v := range got {
		if v.Direction != emsp.DirRequest {
			t.Errorf("%s: want a duplicate request", v)
		}
	}
	for _, s := range m.Sessions() {
		if s.ID == id && s.Status() != "COMPLETED" {
			t.Errorf("session %s is %q", id, s.Status())
		}
	}
}

// Scenario: a broken CDR. mod_cdrs.asciidoc § CDR Object: total_energy is a
// number, cardinality 1. cpms POSTs the CDR with total_energy as a string, the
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
	if len(got) == 0 {
		t.Fatal("no broken CDR violation")
	}
	for _, v := range got {
		if v.Direction != emsp.DirRequest || !strings.Contains(v.String(), "total_energy") || !strings.Contains(v.Ref, "mod_cdrs.asciidoc") {
			t.Errorf("violation %s: want a broken CDR request about total_energy citing mod_cdrs.asciidoc", v)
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
	// cpms never saw the broken copy's answer: the CDR is accepted, once.
	r.waitCDRAccepted()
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
	r.chargeAndStop("ref-FAULT-4")
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	m.WaitFor(t, "the duplicate CDR", 15*time.Second, func() bool { return m.Received(emsp.ModCDRs, http.MethodPost) >= 2 })

	v := requireOneViolation(t, "duplicate CDR", takeKind(m, emsp.Duplicate, emsp.ModCDRs), "")
	if v.Direction != emsp.DirRequest || !strings.HasPrefix(v.Call, "POST ") {
		t.Errorf("violation = %s, want a duplicate POST", v)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs at the mock, want 1", n)
	}
	r.waitCDRAccepted()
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
	r.waitCDRAccepted()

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

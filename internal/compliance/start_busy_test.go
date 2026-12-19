package compliance_test

import (
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// Scenario (#92): a START_SESSION for an EVSE that already has a session. cpms
// takes the command and reports the result EVSE_OCCUPIED; no second RemoteStart
// reaches the station, and so there is no second Session and no second CDR.
//
//	mod_commands.asciidoc § CommandResultType enum: "EVSE_OCCUPIED: EVSE is
//	currently occupied, another session is ongoing. Cannot start a new session".
//	mod_commands.asciidoc § CommandResponseType enum: "REJECTED: Command request
//	rejected by the CPO." Whether an EVSE is busy is what the station-side result
//	type is for, so the response is ACCEPTED and the result says why not (the
//	ambiguity is recorded in docs/guides/ocpi-commands.md).
//	mod_commands.asciidoc § StartSession object: "the CPO SHALL NOT check the
//	validity of the Token provided": only the EVSE is checked, not the token.
func TestScenarioStartSessionOnABusyEVSE(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.emsp
	r.register()
	r.connectCharger()

	start := func(ref string) (string, *emsp.Response) {
		id, resp, err := m.SendCommand(ctx(t), "START_SESSION", map[string]any{
			"token":                   m.Token("NL-ABC-C0001", "RFID"),
			"location_id":             locationID,
			"evse_uid":                evseUID(1),
			"authorization_reference": ref,
		})
		if err != nil {
			t.Fatalf("START_SESSION %s: %v", ref, err)
		}
		return id, resp
	}

	first, resp := start("ref-FIRST")
	if resp.StatusCode != 1000 {
		t.Fatalf("START_SESSION: %+v", resp)
	}
	if res := m.WaitForCommandResult(t, 10*time.Second, first, 1); res["result"] != "ACCEPTED" {
		t.Fatalf("first START_SESSION result = %v", res)
	}
	s := m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	r.waitStatus("the station to be charging", func(st socket.Status) bool {
		return st.EVSEs[0].Status == "CHARGING" && st.EVSEs[0].Transaction != nil
	})

	second, resp := start("ref-SECOND")
	if resp.StatusCode != 1000 {
		t.Fatalf("second START_SESSION: %+v", resp)
	}
	res := m.WaitForCommandResult(t, 10*time.Second, second, 1)
	if res["result"] != "EVSE_OCCUPIED" {
		t.Fatalf("second START_SESSION result = %v, want EVSE_OCCUPIED", res)
	}

	// Give a second Session a moment it would not need if it were coming.
	time.Sleep(500 * time.Millisecond)
	if n := len(m.Sessions()); n != 1 {
		t.Fatalf("%d Sessions after the refused start, want 1", n)
	}
	if got := m.Sessions()[0]; got.ID != s.ID || got.Current["authorization_reference"] != "ref-FIRST" {
		t.Errorf("the running Session changed: %+v", got.Current)
	}

	r.mustCLI("stop", "--evse", evseUID(1))
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "COMPLETED" })
	if n := len(m.Sessions()); n != 1 {
		t.Errorf("%d Sessions at the end, want 1", n)
	}
}

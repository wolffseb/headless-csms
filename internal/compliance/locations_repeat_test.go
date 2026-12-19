package compliance_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
)

// An EVSE used for several sessions in a row, the status pushed to the eMSP.
//
// mod_locations.asciidoc § Flow and Lifecycle: "Any changes to a Location
// related object can also be pushed to connected eMSPs by calling the PATCH
// method on the eMSPs Locations endpoint, but using PATCH mode, only actual
// changes should be pushed." A session that starts and ends within the push's
// debounce window leaves the EVSE where the eMSP already has it (AVAILABLE,
// CHARGING, AVAILABLE): there is no change to push, and the PATCH would repeat
// the last one byte for byte (last_updated has second resolution). The mock
// records that as a duplicate, which fails the test on its own.
//
// The scenario waits only for things that stay true (what the mock has
// received, the EVSE's status) and asserts the outcome: no duplicate, and the
// eMSP ends where the EVSE is. The only wait on nothing happening is a pause
// of two debounce windows, after which a PATCH that was going to come has come.
func TestScenarioLocationsPushRepeatedSessions(t *testing.T) {
	t.Parallel()
	const debounce = 200 * time.Millisecond
	r := newRig(t, func(o *rigOptions) { o.pushDebounce = debounce.String() })
	r.register()
	r.connectCharger()
	m := r.emsp

	evseStatus := func(st socket.Status) string {
		for _, e := range st.EVSEs {
			if e.UID == evseUID(1) {
				return e.Status
			}
		}
		return ""
	}
	// pushed is every status the eMSP was told for EVSE 1, in order.
	pushed := func() (statuses []string) {
		for _, u := range m.LocationUpdates() {
			if u.EVSEUID == evseUID(1) {
				s, _ := u.Body["status"].(string)
				statuses = append(statuses, s)
			}
		}
		return statuses
	}
	waitPushed := func(what string, n int, status string) {
		t.Helper()
		m.WaitFor(t, what, 10*time.Second, func() bool {
			p := pushed()
			return len(p) >= n && p[len(p)-1] == status
		})
	}

	// The eMSP knows EVSE 1 as AVAILABLE before the first session.
	waitPushed("the first AVAILABLE pushed", 1, "AVAILABLE")

	// Sessions that begin once the eMSP knows AVAILABLE and end inside the
	// window their start opened: no net change. Twelve rounds, because the
	// byte-identical case needs the two AVAILABLEs in one wall-clock second.
	for i := range 12 {
		r.startLocal(1)
		r.waitStatus("EVSE 1 CHARGING", func(st socket.Status) bool { return evseStatus(st) == "CHARGING" })
		r.stopLocal(1)
		r.waitStatus("EVSE 1 AVAILABLE again", func(st socket.Status) bool { return evseStatus(st) == "AVAILABLE" })
		// Let the window end and what is to be pushed be pushed.
		time.Sleep(2 * debounce)
		r.waitStatus(fmt.Sprintf("the push idle after round %d", i), func(st socket.Status) bool {
			return st.OCPI.Push != nil && st.OCPI.Push.Pending == 0
		})
	}

	// Whatever was pushed on a slow runner, the eMSP ends where the EVSE is.
	if p := pushed(); p[len(p)-1] != "AVAILABLE" {
		t.Errorf("the eMSP's last status for EVSE 1 is %s, want AVAILABLE; pushed: %v", p[len(p)-1], p)
	}

	// A change that does not cancel out is pushed, in both directions.
	n := len(pushed())
	r.startLocal(1)
	waitPushed("CHARGING pushed", n+1, "CHARGING")
	r.stopLocal(1)
	waitPushed("AVAILABLE pushed after the session", n+2, "AVAILABLE")
}

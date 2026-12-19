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
// the last one byte for byte. The mock records that as a duplicate, which
// fails the test on its own.
func TestScenarioLocationsPushRepeatedSessions(t *testing.T) {
	t.Parallel()
	r := newRig(t)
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
	// lastPushed is the newest status the eMSP was told for EVSE 1.
	lastPushed := func() (status string, n int) {
		for _, u := range m.LocationUpdates() {
			if u.EVSEUID == evseUID(1) {
				status, _ = u.Body["status"].(string)
				n++
			}
		}
		return status, n
	}
	session := func() {
		r.startLocal(1)
		r.waitStatus("EVSE 1 CHARGING", func(st socket.Status) bool { return evseStatus(st) == "CHARGING" })
		r.stopLocal(1)
		r.waitStatus("EVSE 1 AVAILABLE again", func(st socket.Status) bool { return evseStatus(st) == "AVAILABLE" })
	}

	// Sessions faster than the push's 50ms debounce, each given time to be
	// settled by the push: it takes the change (pending) and is done with it.
	pushPending := func(st socket.Status) bool { return st.OCPI.Push != nil && st.OCPI.Push.Pending > 0 }
	for range 3 {
		session()
		r.waitStatus("the push takes the change", pushPending)
		r.waitStatus("the push is done", func(st socket.Status) bool { return st.OCPI.Push != nil && st.OCPI.Push.Pending == 0 })
	}
	// Sessions the eMSP follows: each status is pushed once the previous
	// one is there.
	for i := range 3 {
		_, n := lastPushed()
		r.startLocal(1)
		m.WaitFor(t, fmt.Sprintf("CHARGING pushed, session %d", i), 5*time.Second, func() bool {
			s, k := lastPushed()
			return k > n && s == "CHARGING"
		})
		_, n = lastPushed()
		r.stopLocal(1)
		m.WaitFor(t, fmt.Sprintf("AVAILABLE pushed, session %d", i), 5*time.Second, func() bool {
			s, k := lastPushed()
			return k > n && s == "AVAILABLE"
		})
	}
	// Whatever was coalesced, the eMSP ends where the EVSE is.
	m.WaitFor(t, "the eMSP knows EVSE 1 as AVAILABLE", 5*time.Second, func() bool {
		s, _ := lastPushed()
		return s == "AVAILABLE"
	})
}

package compliance_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
	"github.com/wolffseb/cli-cpms/internal/ocpptest"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// The replay scenarios (#44): the station loses its connection to cpms
// mid-session, keeps charging, and delivers what it queued when it is back.
//
//	mod_sessions.asciidoc § ChargingPeriod / Session object: "start_date_time:
//	Start timestamp of the charging period. This period ends at the start of
//	the next period." and, for the Session, "last_updated: Timestamp when this
//	Session was last updated (or created)." So a period starts when the meter
//	reading that opens it was taken, which is the time in the station's
//	MeterValues, and last_updated is when cpms changed the Session.
//	mod_sessions.asciidoc § Sender Interface § PUT / PATCH: a Session is one
//	object; mod_cdrs.asciidoc § CDR object: one CDR per Session.

// behindProxy puts the charger behind a proxy the scenario can cut, and has it
// dial again, quickly, when the connection drops.
func behindProxy(t *testing.T, p **ocpptest.Proxy) func(*simulator.Options) {
	return func(o *simulator.Options) {
		*p = ocpptest.NewProxy(t, strings.TrimPrefix(o.URL, "ws://"))
		o.URL = (*p).URL()
		o.Reconnect = true
		o.ReconnectBackoff = func(int) time.Duration { return 200 * time.Millisecond }
	}
}

// periodCount is how many charging periods the mock holds for the one session.
func periodCount(m *emsp.EMSP) int {
	for _, s := range m.Sessions() {
		if p, ok := s.Current["charging_periods"].([]any); ok {
			return len(p)
		}
	}
	return 0
}

// Scenario: the connection is cut for a few seconds mid-session. The meter
// readings the station queued arrive in one burst after the redial, and the
// Session's charging periods start at the times of the readings, in order, and
// not when the burst arrived. One Session, one CDR.
func TestScenarioReplayedMeterValuesKeepTheirTimes(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	var p *ocpptest.Proxy
	r.register()
	r.connectCharger(meterEvery, behindProxy(t, &p))

	_, resp, err := m.SendCommand(ctx(t), "START_SESSION", map[string]any{
		"token": m.Token("NL-ABC-C0001", "RFID"), "location_id": locationID, "evse_uid": evseUID(1),
		"authorization_reference": "ref-REPLAY-1",
	})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("START_SESSION: %v %+v", err, resp)
	}
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	r.waitStatus("the station to be charging", func(st socket.Status) bool {
		return st.EVSEs[0].Status == "CHARGING" && st.EVSEs[0].Transaction != nil
	})
	m.WaitFor(t, "a charging period", 20*time.Second, func() bool { return periodCount(m) >= 1 })
	before := periodCount(m)

	// Offline long enough for the station to queue at least three readings.
	cutAt := time.Now().Add(-time.Second) // the clock of a reading is in whole seconds
	p.Cut()
	time.Sleep(4500 * time.Millisecond)
	restoredAt := time.Now()
	p.Restore()

	m.WaitFor(t, "the replayed readings", 20*time.Second, func() bool { return periodCount(m) >= before+3 })
	r.mustCLI("stop", "--evse", evseUID(1))
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "COMPLETED" })
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })

	if n := len(m.Sessions()); n != 1 {
		t.Errorf("%d Sessions, want 1", n)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
	periods, _ := m.Sessions()[0].Current["charging_periods"].([]any)
	var starts []time.Time
	for _, v := range periods {
		raw := v.(map[string]any)["start_date_time"].(string)
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t.Fatalf("start_date_time %q: %v", raw, err)
		}
		starts = append(starts, at)
	}
	// In order, one instant each: the next period starts where the previous one ends.
	inOutage := 0
	for i, at := range starts {
		if i > 0 && !at.After(starts[i-1]) {
			t.Errorf("period %d starts at %s, not after period %d at %s", i, at, i-1, starts[i-1])
		}
		if !at.Before(cutAt) && at.Before(restoredAt) {
			inOutage++
		}
	}
	// The readings were taken while the connection was down. Stamped on arrival
	// they would all start at or after restoredAt (or be dropped as not later
	// than the one before).
	if inOutage < 3 {
		t.Errorf("%d periods start during the outage (%s to %s), want the 3 readings taken then; starts: %v",
			inOutage, cutAt.Format(time.RFC3339), restoredAt.Format(time.RFC3339), starts)
	}
}

// Scenario: the connection drops after cpms processed a StartTransaction and
// before its answer arrived, and the station sends it again. The eMSP has one
// Session, which is never completed as superseded, and one CDR when it ends.
func TestScenarioStartTransactionSentTwice(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	var p *ocpptest.Proxy
	r.register()
	r.connectCharger(behindProxy(t, &p))

	// The StartTransaction is processed; its answer (the only message with a
	// transactionId that cpms sends unasked) never arrives.
	p.HoldFrom(`"transactionId"`)
	_, resp, err := m.SendCommand(ctx(t), "START_SESSION", map[string]any{
		"token": m.Token("NL-ABC-C0001", "RFID"), "location_id": locationID, "evse_uid": evseUID(1),
		"authorization_reference": "ref-TWICE-1",
	})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("START_SESSION: %v %+v", err, resp)
	}
	first := m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	p.Cut()
	time.Sleep(300 * time.Millisecond)
	p.Restore()

	// The station sends it again after the redial, and takes the id it gets.
	deadline := time.Now().Add(15 * time.Second)
	for r.sim.TransactionID(1) <= 0 {
		if time.Now().After(deadline) {
			t.Fatal("the station never got a transaction id")
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.waitStatus("the station to be charging", func(st socket.Status) bool {
		return st.EVSEs[0].Status == "CHARGING" && st.EVSEs[0].Transaction != nil
	})
	time.Sleep(500 * time.Millisecond) // a second Session, if one were coming
	if got := m.Sessions(); len(got) != 1 || got[0].ID != first.ID || got[0].Status() != "ACTIVE" {
		t.Fatalf("Sessions = %s, want the one, still ACTIVE", describeSessions(got))
	}
	if got := fmt.Sprint(r.sim.TransactionID(1)); got != first.ID {
		t.Errorf("the station holds transaction %s, want the Session's id %s", got, first.ID)
	}

	r.mustCLI("stop", "--evse", evseUID(1))
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "COMPLETED" })
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	time.Sleep(300 * time.Millisecond)
	if n := len(m.Sessions()); n != 1 {
		t.Errorf("%d Sessions at the end, want 1", n)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
}

func describeSessions(ss []emsp.SessionRecord) string {
	var parts []string
	for _, s := range ss {
		parts = append(parts, s.ID+" "+s.Status())
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Scenario (#44, gap 4): a RESERVE_NOW the station answers too late. cpms
// reports TIMEOUT, tries to cancel, and loses the connection before the cancel
// gets through. The station took the reservation after all, and its driver
// redeems it while offline. The Session that follows is the eMSP's: it has the
// token and authorization_reference of the RESERVE_NOW, so that it reaches the
// eMSP and has a CDR. (No Session was made for the reservation: cpms never
// knew the station held it.) The token is no longer one cpms vouches for, so the
// station's StartTransaction is a real-time authorization, whose answer (no
// reference) is the last method given: AUTH_REQUEST.
//
//	mod_commands.asciidoc § ReserveNow object: the command carries the token and
//	`authorization_reference`; mod_sessions.asciidoc § Session object,
//	authorization_reference: "When the eMSP provided an `authorization_reference`
//	in either: real-time authorization, StartSession or ReserveNow this field
//	SHALL contain the same value."; auth_method: "ReserveNow: COMMAND".
func TestScenarioReservationRedeemedAfterATimeout(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	var p *ocpptest.Proxy
	r.register()
	r.connectCharger(behindProxy(t, &p), meterEvery, func(o *simulator.Options) {
		o.IDTag = reserveTag
		o.Scenario = simulator.ScenarioSlow
		o.SlowDelay = 7 * time.Second // the rig's call_timeout is 5 s
	})

	// The eMSP allows its own token when the station asks, as an eMSP does: cpms
	// no longer holds a reservation for it by then.
	m.SetAuthorization(reserveTag, emsp.Authorization{Allowed: "ALLOWED"})
	// The cancel never reaches the station.
	p.HoldFrom(`"CancelReservation"`)
	cmdID, resp, err := m.SendCommand(ctx(t), "RESERVE_NOW", map[string]any{
		"token":                   m.Token(reserveTag, "RFID"),
		"expiry_date":             time.Now().Add(30 * time.Minute).UTC().Format("2006-01-02T15:04:05Z"),
		"reservation_id":          "res-late",
		"location_id":             locationID,
		"evse_uid":                evseUID(2),
		"authorization_reference": "ref-LATE",
	})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("RESERVE_NOW: %v %+v", err, resp)
	}
	if res := m.WaitForCommandResult(t, 20*time.Second, cmdID, 1); res["result"] != "TIMEOUT" {
		t.Fatalf("RESERVE_NOW result = %v, want TIMEOUT", res)
	}
	time.Sleep(300 * time.Millisecond)
	p.Cut()
	deadline := time.Now().Add(15 * time.Second)
	for r.sim.ReservationID(2) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the slow station never took the reservation")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The driver charges and leaves while the station is offline.
	if res, err := r.sim.StartWithTag(ctx(t), 2, reserveTag); err != nil || res.Refusal != "" {
		t.Fatalf("offline start: %+v, %v", res, err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := r.sim.StopWithTag(ctx(t), 2, ""); err != nil {
		t.Fatalf("offline stop: %v", err)
	}
	p.Restore()

	s := m.WaitForSession(t, 30*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "COMPLETED" })
	m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	if got := m.Sessions(); len(got) != 1 || strings.HasPrefix(s.ID, "RES-") {
		t.Fatalf("Sessions = %s, want the one charging session", describeSessions(got))
	}
	cur := s.Current
	tok, _ := cur["cdr_token"].(map[string]any)
	if tok["uid"] != reserveTag || cur["authorization_reference"] != "ref-LATE" || cur["auth_method"] != "AUTH_REQUEST" || cur["evse_uid"] != evseUID(2) {
		t.Errorf("session = %v, want the RESERVE_NOW's token and reference, method AUTH_REQUEST, on EVSE 2", cur)
	}
	if n := len(m.CDRs()); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
}

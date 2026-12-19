package compliance_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// The reservation scenarios: a RESERVE_NOW the station accepts is a Session.
//
//	mod_commands.asciidoc § ReserveNow object: "A successful reservation will
//	result in a new `Session` object being created by the CPO."
//	mod_sessions.asciidoc § Reservation: "When a EV driver makes a Reservation
//	for a Charge Point/EVSE, the Sender SHALL create a new Session object with
//	`status` = `RESERVED`" (the SessionStatus enum has RESERVATION and no
//	RESERVED: the enum is taken); "When the Push model is used, the CPO SHALL push
//	the new Session object to the Receiver."; "When a reservation results in a
//	charging session for the same `Token`, the Session object `status` to:
//	`ACTIVE`"; "When a reservation does not result in a charging session, the
//	Session object `status` SHALL be set to: `COMPLETED`."; "A CDR might be
//	created even if no energy was transferred to the EV, just for the costs of
//	the reservation." (a MAY: none is sent for an unused reservation).
//	mod_sessions.asciidoc § SessionStatus enum: RESERVATION: "The session is
//	started due to a reservation, charging has not yet started."

const reserveTag = "NL-ABC-C0002"

// reserve sends a RESERVE_NOW for EVSE 2 and waits for its result and for the
// Session the eMSP must be given. expires is the reservation's end.
func (r *rig) reserve(ref, reservationID string, expires time.Time) (cmdID string, session emsp.SessionRecord) {
	r.t.Helper()
	m := r.emsp
	cmdID, resp, err := m.SendCommand(ctx(r.t), "RESERVE_NOW", map[string]any{
		"token":                   m.Token(reserveTag, "RFID"),
		"expiry_date":             expires.UTC().Format("2006-01-02T15:04:05Z"),
		"reservation_id":          reservationID,
		"location_id":             locationID,
		"evse_uid":                evseUID(2),
		"authorization_reference": ref,
	})
	if err != nil || resp.StatusCode != 1000 {
		r.t.Fatalf("RESERVE_NOW: %v %+v", err, resp)
	}
	if res := m.WaitForCommandResult(r.t, 10*time.Second, cmdID, 1); res["result"] != "ACCEPTED" {
		r.t.Fatalf("RESERVE_NOW result = %v", res)
	}
	session = m.WaitForSession(r.t, 10*time.Second, func(s emsp.SessionRecord) bool { return s.Current["authorization_reference"] == ref })
	return cmdID, session
}

// resNum reads a JSON number the mock decoded.
func resNum(t *testing.T, v any) float64 {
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

func resLastUpdated(t *testing.T, o map[string]any) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, o["last_updated"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// checkReservationSession checks what a RESERVATION Session carries: the token,
// reference and method of the RESERVE_NOW, the reserved EVSE, no energy, no
// periods, and not over.
func checkReservationSession(t *testing.T, m *emsp.EMSP, s emsp.SessionRecord, ref string) {
	t.Helper()
	cur := s.Current
	if cur["status"] != "RESERVATION" || cur["authorization_reference"] != ref || cur["auth_method"] != "COMMAND" ||
		cur["location_id"] != locationID || cur["evse_uid"] != evseUID(2) || cur["connector_id"] != "1" || cur["currency"] != "EUR" {
		t.Errorf("reservation session = %v", cur)
	}
	if !strings.HasPrefix(s.ID, "RES-") {
		t.Errorf("session id %q: a reservation's session is not yet a transaction", s.ID)
	}
	tok, _ := cur["cdr_token"].(map[string]any)
	want := m.Token(reserveTag, "RFID")
	for k, v := range map[string]any{"country_code": want["country_code"], "party_id": want["party_id"], "uid": reserveTag,
		"type": "RFID", "contract_id": want["contract_id"]} {
		if tok[k] != v {
			t.Errorf("cdr_token.%s = %v, want %v", k, tok[k], v)
		}
	}
	if kwh := resNum(t, cur["kwh"]); kwh != 0 {
		t.Errorf("kwh = %v", kwh)
	}
	if p, _ := cur["charging_periods"].([]any); len(p) != 0 {
		t.Errorf("charging_periods = %v", p)
	}
	if _, ok := cur["end_date_time"]; ok {
		t.Errorf("end_date_time %v on a session that is not over", cur["end_date_time"])
	}
}

// Scenario: RESERVE_NOW, then the driver redeems the reservation at the charger
// with the reserved token. The same Session goes on: ACTIVE, charging periods,
// and completed by STOP_SESSION with the id it was given; its CDR has that id and
// the reference.
func TestScenarioReservationRedeemed(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger(meterEvery, func(o *simulator.Options) { o.IDTag = reserveTag })

	_, reserved := r.reserve("ref-RES-A", "res-A", time.Now().Add(30*time.Minute))
	checkReservationSession(t, m, reserved, "ref-RES-A")
	id := reserved.ID
	startReserved, _ := time.Parse(time.RFC3339Nano, reserved.Current["start_date_time"].(string))

	res, err := r.sim.Tap(ctx(t), 2, reserveTag)
	if err != nil || res.StartStatus != "Accepted" {
		t.Fatalf("Tap with the reserved token: %+v, %v", res, err)
	}
	active := m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.ID == id && s.Status() == "ACTIVE" })
	if n := len(m.Sessions()); n != 1 {
		t.Errorf("%d sessions at the mock after the redemption, want the same one", n)
	}
	cur := active.Current
	if cur["authorization_reference"] != "ref-RES-A" || cur["auth_method"] != "COMMAND" || cur["evse_uid"] != evseUID(2) {
		t.Errorf("redeemed session = %v", cur)
	}
	// The start is when it became ACTIVE, which is not before the reservation was
	// made (the charger stamps whole seconds, so it can be the same moment).
	startActive, _ := time.Parse(time.RFC3339Nano, cur["start_date_time"].(string))
	if startActive.Before(startReserved) {
		t.Errorf("start_date_time %v went back from the reservation's %v", startActive, startReserved)
	}
	if resLastUpdated(t, cur).Before(resLastUpdated(t, reserved.Current)) || resLastUpdated(t, cur).Equal(resLastUpdated(t, reserved.Current)) {
		t.Errorf("last_updated did not move on: %v -> %v", reserved.Current["last_updated"], cur["last_updated"])
	}
	m.WaitFor(t, "a charging period", 20*time.Second, func() bool {
		for _, s := range m.Sessions() {
			if p, _ := s.Current["charging_periods"].([]any); s.ID == id && len(p) >= 1 {
				return true
			}
		}
		return false
	})

	// STOP_SESSION takes the session's id, which is the one it began with.
	stopID, resp, err := m.SendCommand(ctx(t), "STOP_SESSION", map[string]any{"session_id": id})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("STOP_SESSION: %v %+v", err, resp)
	}
	if got := m.WaitForCommandResult(t, 10*time.Second, stopID, 1); got["result"] != "ACCEPTED" {
		t.Fatalf("STOP_SESSION result = %v", got)
	}
	m.WaitForSession(t, 15*time.Second, func(s emsp.SessionRecord) bool { return s.ID == id && s.Status() == "COMPLETED" })
	cdr := m.WaitForCDR(t, 15*time.Second, func(emsp.CDRRecord) bool { return true })
	if cdr.ID != id || cdr.Body["session_id"] != id {
		t.Errorf("CDR id %s, session_id %v, want %s", cdr.ID, cdr.Body["session_id"], id)
	}
	checkCDRAgainstSession(t, m, id, cdr, "ref-RES-A", "COMMAND")
	if n := len(m.Sessions()); n != 1 {
		t.Errorf("%d sessions at the end, want 1", n)
	}
}

// Scenario: RESERVE_NOW, then CANCEL_RESERVATION. The reservation did not result
// in a charging session, so its Session is COMPLETED, with no energy and an end;
// and no CDR is sent for it.
func TestScenarioReservationCancelled(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger()

	_, reserved := r.reserve("ref-RES-B", "res-B", time.Now().Add(30*time.Minute))
	checkReservationSession(t, m, reserved, "ref-RES-B")

	cancelID, resp, err := m.SendCommand(ctx(t), "CANCEL_RESERVATION", map[string]any{"reservation_id": "res-B"})
	if err != nil || resp.StatusCode != 1000 {
		t.Fatalf("CANCEL_RESERVATION: %v %+v", err, resp)
	}
	if got := m.WaitForCommandResult(t, 10*time.Second, cancelID, 1); got["result"] != "ACCEPTED" {
		t.Fatalf("CANCEL_RESERVATION result = %v", got)
	}
	done := m.WaitForSession(t, 10*time.Second, func(s emsp.SessionRecord) bool { return s.ID == reserved.ID && s.Status() == "COMPLETED" })
	requireUnusedReservationEnded(t, r, done)
}

// requireUnusedReservationEnded checks a reservation Session that ended without
// charging: COMPLETED, no energy, no periods, an end, the token and reference it
// had, one object at the mock, and no CDR.
func requireUnusedReservationEnded(t *testing.T, r *rig, s emsp.SessionRecord) {
	t.Helper()
	m := r.emsp
	cur := s.Current
	if cur["status"] != "COMPLETED" || resNum(t, cur["kwh"]) != 0 || cur["auth_method"] != "COMMAND" {
		t.Errorf("session = %v", cur)
	}
	if p, _ := cur["charging_periods"].([]any); len(p) != 0 {
		t.Errorf("charging_periods = %v", p)
	}
	end, ok := cur["end_date_time"].(string)
	if !ok {
		t.Fatalf("a COMPLETED session without end_date_time: %v", cur)
	}
	endAt, _ := time.Parse(time.RFC3339Nano, end)
	startAt, _ := time.Parse(time.RFC3339Nano, cur["start_date_time"].(string))
	if endAt.Before(startAt) {
		t.Errorf("end_date_time %v before start_date_time %v", endAt, startAt)
	}
	if n := len(m.Sessions()); n != 1 {
		t.Errorf("%d sessions at the mock, want the reservation's alone", n)
	}
	// "A CDR might be created": cpms does not make one for a reservation it does
	// not price. Give the CDR sender (debounce 50 ms) time to show it would.
	time.Sleep(700 * time.Millisecond)
	if cdrs := m.CDRs(); len(cdrs) != 0 {
		t.Errorf("an unused reservation made CDRs at the mock: %v", cdrs)
	}
	if out := r.mustCLI("cdr", "list"); !strings.Contains(out, "no CDRs") {
		t.Errorf("cpms holds a CDR of the reservation:\n%s", out)
	}
}

// Scenario: RESERVE_NOW, and nobody comes: the reservation expires and its
// Session is COMPLETED, ending when the reservation did. cpms takes a RESERVE_NOW
// that expires in less than a minute for a mistake, so this one runs for a
// little over a minute.
func TestScenarioReservationExpires(t *testing.T) {
	t.Parallel()
	r := newRig(t, withTariff)
	m := r.emsp
	r.register()
	r.connectCharger()

	// Whole seconds, as an OCPI DateTime is sent here.
	expires := time.Now().Add(63 * time.Second).UTC().Truncate(time.Second)
	_, reserved := r.reserve("ref-RES-C", "res-C", expires)
	checkReservationSession(t, m, reserved, "ref-RES-C")

	done := m.WaitForSession(t, 90*time.Second, func(s emsp.SessionRecord) bool { return s.ID == reserved.ID && s.Status() == "COMPLETED" })
	if got, _ := done.Current["end_date_time"].(string); got != expires.Format("2006-01-02T15:04:05.000Z") {
		t.Errorf("end_date_time = %v, want the reservation's end %s", got, expires.Format("2006-01-02T15:04:05.000Z"))
	}
	requireUnusedReservationEnded(t, r, done)
	if !reflect.DeepEqual(done.Current["authorization_reference"], "ref-RES-C") {
		t.Errorf("authorization_reference = %v", done.Current["authorization_reference"])
	}
}

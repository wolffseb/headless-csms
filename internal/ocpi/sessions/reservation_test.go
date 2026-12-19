package sessions_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/core"
)

// The Session of a reservation goes to the partner like any other:
//
//	mod_sessions.asciidoc § Reservation: "When the Push model is used, the CPO
//	SHALL push the new Session object to the Receiver."; "When a reservation
//	results in a charging session for the same `Token`, the Session object
//	`status` to: `ACTIVE`"; "When a reservation does not result in a charging
//	session, the Session object `status` SHALL be set to: `COMPLETED`."
//	mod_sessions.asciidoc § Session Object, start_date_time: "When a Session goes
//	from PENDING to ACTIVE, this field SHALL be updated to the moment the Session
//	went to ACTIVE" (a RESERVATION is a session that has not started either).

// reserve is an accepted RESERVE_NOW on EVSE index evse: the reservation with
// the partner's token and a reference. It returns the Session's id.
func (r *rig) reserve(evse int, ref string) (reservationID int, sessionID string) {
	r.t.Helper()
	tok := partnerToken
	e := r.cfg.Location.EVSEs[evse]
	p, err := r.core.BeginReservation(core.Reservation{
		OCPIReservationID: "partner-res-1", ChargePointID: r.cp(), EVSEUID: e.UID, IDTag: partnerToken.UID,
		ExpiresAt: r.clk.Now().Add(time.Hour), Source: "ocpi", Token: &tok, AuthorizationReference: ref,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	res, ok := r.core.ActivateReservation(p.ID)
	if !ok {
		r.t.Fatal("ActivateReservation found nothing pending")
	}
	return res.ID, "RES-" + string(rune('0'+res.ID))
}

func TestAReservationIsPutWithStatusReservation(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()

	_, id := r.reserve(0, "ref-RES-1")
	r.flush()
	reqs := r.emsp.wait(1)
	r.checkAll(reqs)
	put := reqs[0]
	if put.method != http.MethodPut || put.path != r.sessionPath(id) {
		t.Fatalf("request = %s %s, want PUT %s", put.method, put.path, r.sessionPath(id))
	}
	b := put.body
	evse := r.cfg.Location.EVSEs[0]
	for k, want := range map[string]any{
		"id": id, "status": "RESERVATION", "kwh": 0.0, "auth_method": "COMMAND", "authorization_reference": "ref-RES-1",
		"start_date_time": "2030-01-02T03:04:05.000Z", "location_id": r.cfg.Location.ID, "evse_uid": evse.UID,
		"connector_id": evse.Connectors[0].ID, "currency": "EUR",
	} {
		if b[k] != want {
			t.Errorf("%s = %v, want %v", k, b[k], want)
		}
	}
	if tok := b["cdr_token"].(map[string]any); tok["uid"] != partnerToken.UID || tok["contract_id"] != partnerToken.ContractID {
		t.Errorf("cdr_token = %v", tok)
	}
	if list, ok := b["charging_periods"].([]any); !ok || len(list) != 0 {
		t.Errorf("charging_periods = %v, want none: charging has not started", b["charging_periods"])
	}
	if _, ok := b["end_date_time"]; ok {
		t.Errorf("end_date_time is sent for a reservation that is not over: %s", put.raw)
	}
	r.quiet(1)
}

// Redeemed, the same Session is PATCHed: ACTIVE, with the start moved to when
// it became ACTIVE. Then it charges and completes as any session, under the id
// it was given, and no second Session appears.
func TestARedeemedReservationIsPatchedActiveAndGoesOn(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	_, id := r.reserve(0, "ref-RES-2")
	r.flush()
	r.emsp.wait(1)

	r.clk.Advance(10 * time.Minute)
	r.core.StartTransaction(r.cp(), core.TransactionStart{
		ID: "7", ConnectorID: r.cfg.Location.EVSEs[0].OCPPConnectorID, IDTag: partnerToken.UID, MeterStart: 1000, At: r.clk.Now(),
	})
	r.flush()
	reqs := r.emsp.wait(2)
	r.checkAll(reqs)
	p := reqs[1]
	if p.method != http.MethodPatch || p.path != r.sessionPath(id) || p.body["status"] != "ACTIVE" ||
		p.body["start_date_time"] != "2030-01-02T03:14:05.500Z" || p.body["kwh"] != 0.0 {
		t.Fatalf("after the redemption: %s %s %s, want a PATCH of %s to ACTIVE with the new start", p.method, p.path, p.raw, id)
	}
	if _, ok := p.body["charging_periods"]; ok {
		t.Errorf("the PATCH carries periods that do not exist yet: %s", p.raw)
	}

	r.clk.Advance(5 * time.Minute)
	r.reading(0, "7", 3000)
	r.flush()
	reqs = r.emsp.wait(3)
	if m := reqs[2]; m.method != http.MethodPatch || m.body["kwh"] != 2.0 || m.energy() != 2.0 {
		t.Errorf("meter PATCH = %s", m.raw)
		if _, ok := m.body["start_date_time"]; ok {
			t.Errorf("a PATCH repeats the start it has already sent: %s", m.raw)
		}
	}
	r.stop("7", 4000)
	r.flush()
	reqs = r.emsp.wait(4)
	r.checkAll(reqs)
	v := replay(reqs)
	if len(v) != 1 || v[id] == nil {
		t.Fatalf("the partner holds %d sessions, want the one %s", len(v), id)
	}
	if got := v[id].body; got["status"] != "COMPLETED" || got["kwh"] != 3.0 || got["authorization_reference"] != "ref-RES-2" ||
		got["start_date_time"] != "2030-01-02T03:14:05.500Z" {
		t.Errorf("the partner's session = %v", got)
	}
	if energyOf(v[id].periods) != 3.0 {
		t.Errorf("periods add up to %v, want 3", energyOf(v[id].periods))
	}
}

// An unused reservation ends: PATCH COMPLETED with end_date_time, no energy.
func TestAnUnusedReservationIsPatchedCompleted(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	resID, id := r.reserve(0, "")
	r.flush()
	r.emsp.wait(1)

	r.clk.Advance(3 * time.Minute)
	r.core.EndReservation(resID, core.ReservationCancelledByPartner)
	r.flush()
	reqs := r.emsp.wait(2)
	r.checkAll(reqs)
	p := reqs[1]
	if p.method != http.MethodPatch || p.path != r.sessionPath(id) || p.body["status"] != "COMPLETED" ||
		p.body["end_date_time"] != "2030-01-02T03:07:05.500Z" || p.body["kwh"] != 0.0 {
		t.Fatalf("PATCH = %s %s", p.method, p.raw)
	}
	r.idle()
	r.quiet(2)
	// No reference was given: none is sent.
	if _, ok := reqs[0].body["authorization_reference"]; ok {
		t.Errorf("the PUT carries an authorization_reference nobody gave: %s", reqs[0].raw)
	}
}

// A restart with a reservation held sends the session again from a PUT, as it
// does for a charging one.
func TestARestartPutsAHeldReservationAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	_, id := r.reserve(0, "ref-RES-3")
	r.flush()
	r.emsp.wait(1)
	r.quiet(1)

	r.restart()
	r.flush()
	reqs := r.emsp.wait(2)
	if p := reqs[1]; p.method != http.MethodPut || p.path != r.sessionPath(id) || p.body["status"] != "RESERVATION" {
		t.Fatalf("after the restart: %s %s", p.method, p.raw)
	}
}

// A reservation made at the terminal has no eMSP token, and nothing is sent.
func TestAReservationWithoutATokenIsNotPushed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	p, err := r.core.BeginReservation(core.Reservation{
		ChargePointID: r.cp(), EVSEUID: r.cfg.Location.EVSEs[0].UID, IDTag: "04A1B2C3D4", ExpiresAt: r.clk.Now().Add(time.Hour), Source: "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.core.ActivateReservation(p.ID)
	r.quiet(0)
}

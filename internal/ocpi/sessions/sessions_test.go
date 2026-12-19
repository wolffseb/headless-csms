package sessions_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

// mod_sessions.asciidoc, Push model: "When the CPO creates a Session object
// they push it to the corresponding eMSP by calling PUT on the eMSP's
// Sessions endpoint with the newly created Session object."
//
// The PUT goes to {sessions_endpoint_url}/{country_code}/{party_id}/{session_id}
// with the endpoint the partner listed as its sessions RECEIVER, carries every
// field the Session table makes required, with its type and limits, the
// routing headers, and TOKEN_B.
func TestPutOnStartCarriesEveryRequiredField(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()

	id := r.startSession(0, "17", "", 5000)
	r.flush()
	reqs := r.emsp.wait(1)
	r.checkAll(reqs)

	put := reqs[0]
	if put.method != http.MethodPut || put.path != r.sessionPath(id) {
		t.Fatalf("request = %s %s, want PUT %s", put.method, put.path, r.sessionPath(id))
	}
	b := put.body
	evse := r.cfg.Location.EVSEs[0]
	want := map[string]any{
		"country_code": r.cfg.OCPI.CountryCode, "party_id": r.cfg.OCPI.PartyID, "id": "17",
		"start_date_time": "2030-01-02T03:04:05.000Z", "kwh": 0.0,
		"auth_method": "COMMAND", "location_id": r.cfg.Location.ID, "evse_uid": evse.UID,
		"connector_id": evse.Connectors[0].ID, "currency": "EUR", "status": "ACTIVE",
	}
	for k, v := range want {
		if b[k] != v {
			t.Errorf("%s = %v, want %v", k, b[k], v)
		}
	}
	tok := b["cdr_token"].(map[string]any)
	if tok["country_code"] != "NL" || tok["party_id"] != "ABC" || tok["uid"] != partnerToken.UID ||
		tok["type"] != "RFID" || tok["contract_id"] != partnerToken.ContractID {
		t.Errorf("cdr_token = %v, want the token of the command", tok)
	}
	if list, ok := b["charging_periods"].([]any); !ok || len(list) != 0 {
		t.Errorf("charging_periods = %v, want an empty list at the start", b["charging_periods"])
	}
	// Optional fields without a value are left out, not sent as null or "".
	for _, k := range []string{"end_date_time", "authorization_reference", "meter_id", "total_cost"} {
		if _, ok := b[k]; ok {
			t.Errorf("%s = %v is sent although there is no value", k, b[k])
		}
	}
	r.quiet(1)
}

// mod_sessions.asciidoc, PATCH: "Same as the PUT method, but only the
// fields/objects that need to be updated have to be present." and "When a
// PATCH request contains the charging_periods field ... this SHALL be
// processed as a request to add all the ChargingPeriod objects to the existing
// Session object."
//
// So a PATCH carries the new kwh and only the periods added since the last
// request, and a burst of meter readings inside the debounce window is one
// PATCH. Whatever the partner has, summed up, matches the kWh.
func TestMeterValuesArePatchedWithOnlyTheNewPeriods(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 1000)
	r.flush()
	r.emsp.wait(1)

	// A burst of three readings: one PATCH, three periods, the kWh of the last.
	// The readings carry their own times and the clock stays put: advancing it
	// by 10s between them would run past the 500ms debounce, and the timer
	// armed by the first reading could fire before the third was delivered. A
	// burst is readings inside one debounce window, so the window must not move.
	base := r.clk.Now()
	for i, wh := range []int{1500, 2200, 3000} {
		r.readingAt(0, "1", wh, base.Add(time.Duration(i+1)*10*time.Second))
	}
	r.settle()
	r.waitTimer(1)
	r.settle()
	r.clk.Advance(r.debounce)
	reqs := r.emsp.wait(2)
	r.quiet(2)

	p := reqs[1]
	if p.method != http.MethodPatch || p.path != r.sessionPath("1") {
		t.Fatalf("request = %s %s", p.method, p.path)
	}
	if p.body["kwh"] != 2.0 || p.body["status"] != "ACTIVE" || len(p.periods()) != 3 {
		t.Errorf("PATCH = %s, want kwh 2.0 and three periods", p.raw)
	}
	if _, ok := p.body["end_date_time"]; ok {
		t.Errorf("PATCH has end_date_time of a running session: %s", p.raw)
	}
	if e := p.energy(); e != 2.0 {
		t.Errorf("the periods' ENERGY adds up to %v, want the session's 2.0", e)
	}

	// The next reading adds one period; the three sent are not sent again.
	r.clk.Advance(40 * time.Second) // the last reading of the burst was at +30s
	r.reading(0, "1", 3500)
	r.flush()
	reqs = r.emsp.wait(3)
	r.quiet(3)
	if n := len(reqs[2].periods()); n != 1 || reqs[2].body["kwh"] != 2.5 || reqs[2].energy() != 0.5 {
		t.Errorf("second PATCH = %s, want one period of 0.5 kWh and kwh 2.5", reqs[2].raw)
	}

	r.checkAll(reqs)
	v := replay(reqs)["1"]
	if len(v.periods) != 4 || energyOf(v.periods) != v.body["kwh"].(float64) {
		t.Errorf("the partner has %d periods adding up to %v kWh, kwh %v", len(v.periods), energyOf(v.periods), v.body["kwh"])
	}
}

// Power and current of a reading go into its period as the session-only
// dimensions POWER (kW) and CURRENT (A). mod_cdrs.asciidoc, CdrDimensionType:
// "POWER | Y (session only) | Average power during this ChargingPeriod:
// defined in kW"; "CURRENT | Y | ... defined in A (Ampere)".
func TestPeriodsCarryPowerAndCurrent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 0)
	r.flush()
	r.emsp.wait(1)

	wh, w, a := 1000, 11000.0, 16.0
	r.clk.Advance(time.Minute)
	r.core.RecordMeterValues(r.cp(), r.cfg.Location.EVSEs[0].OCPPConnectorID, "1",
		core.MeterReading{At: r.clk.Now(), EnergyWh: &wh, PowerW: &w, CurrentA: &a})
	r.flush()
	reqs := r.emsp.wait(2)

	dims := reqs[1].periods()[0]["dimensions"].([]any)
	got := map[string]float64{}
	for _, d := range dims {
		m := d.(map[string]any)
		got[m["type"].(string)] = m["volume"].(float64)
	}
	if len(got) != 3 || got["ENERGY"] != 1.0 || got["POWER"] != 11.0 || got["CURRENT"] != 16.0 {
		t.Errorf("dimensions = %v, want ENERGY 1, POWER 11, CURRENT 16", got)
	}
	r.checkAll(reqs)
}

// mod_sessions.asciidoc: "Sessions cannot be deleted, final status of a
// session is: COMPLETED", and PATCH works on the object. The StopTransaction
// ends the session with a PATCH of status COMPLETED, its end_date_time, the
// final kWh (the final meter reading minus the meter at the start, in kWh) and
// the periods that bring the total up to it.
func TestFinalPatchCompletesTheSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 1000)
	r.flush()
	r.emsp.wait(1)
	r.clk.Advance(time.Minute)
	r.reading(0, "1", 2000)
	r.flush()
	r.emsp.wait(2)

	r.clk.Advance(time.Minute)
	stoppedAt := ocpi.FormatDateTimeMillis(r.clk.Now())
	r.stop("1", 4500)
	r.flush()
	reqs := r.emsp.wait(3)
	r.quiet(3)

	fin := reqs[2]
	if fin.method != http.MethodPatch || fin.body["status"] != "COMPLETED" || fin.body["kwh"] != 3.5 {
		t.Fatalf("final request = %s %s", fin.method, fin.raw)
	}
	if fin.body["end_date_time"] != stoppedAt {
		t.Errorf("end_date_time = %v, want the stop's timestamp", fin.body["end_date_time"])
	}
	if n := len(fin.periods()); n != 1 || fin.energy() != 2.5 {
		t.Errorf("final PATCH = %s, want one last period of 2.5 kWh", fin.raw)
	}
	r.checkAll(reqs)
	v := replay(reqs)["1"]
	if energyOf(v.periods) != 3.5 || v.body["kwh"] != 3.5 || v.body["status"] != "COMPLETED" {
		t.Errorf("the partner ends with %v kWh in periods, kwh %v, %v", energyOf(v.periods), v.body["kwh"], v.body["status"])
	}
	// Nothing more will be sent for it, and its worker is gone.
	eventually(t, "the worker of the completed session to retire", func() bool { return r.sender.Workers() == 0 })
}

// A session that stops before any reading has nothing but the PUT's state and
// a final PATCH; it still has its one period, which a CDR needs.
func TestSessionStoppedAtOnceStillEndsWithAPeriod(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 1000)
	r.flush()
	r.emsp.wait(1)
	r.stop("1", 1000)
	r.flush()
	reqs := r.emsp.wait(2)
	fin := reqs[1]
	if fin.body["status"] != "COMPLETED" || fin.body["kwh"] != 0.0 || len(fin.periods()) != 1 {
		t.Errorf("final PATCH = %s, want COMPLETED, kwh 0 and one period", fin.raw)
	}
	r.checkAll(reqs)
}

// If the transaction ended before the PUT was ever accepted, the partner is
// sent the completed session in one PUT, whole.
func TestSessionThatEndsBeforeTheFirstSendIsPutWhole(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 0)
	r.reading(0, "1", 800)
	r.stop("1", 1200)
	r.flush()
	reqs := r.emsp.wait(1)
	r.quiet(1)
	if reqs[0].method != http.MethodPut || reqs[0].body["status"] != "COMPLETED" || reqs[0].body["kwh"] != 1.2 ||
		reqs[0].energy() != 1.2 || reqs[0].body["end_date_time"] == nil {
		t.Errorf("request = %s %s", reqs[0].method, reqs[0].raw)
	}
	r.checkAll(reqs)
}

// mod_commands.asciidoc, StartSession and ReserveNow: "authorization_reference
// ... Reference to the authorization given by the eMSP, when given, this
// reference will be provided in the relevant Session and/or CDR."
// mod_sessions.asciidoc: "this field SHALL contain the same value".
func TestAuthorizationReferenceOfStartSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "ref-START-1", 0)
	r.flush()
	reqs := r.emsp.wait(1)
	if reqs[0].body["authorization_reference"] != "ref-START-1" || reqs[0].body["auth_method"] != "COMMAND" {
		t.Errorf("PUT = %s, want authorization_reference ref-START-1 and COMMAND", reqs[0].raw)
	}
	r.checkAll(reqs)
}

func TestAuthorizationReferenceOfReserveNow(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	evse := r.cfg.Location.EVSEs[1]
	tok := partnerToken
	pending, err := r.core.BeginReservation(core.Reservation{
		ChargePointID: r.cp(), EVSEUID: evse.UID, IDTag: tok.UID, ExpiresAt: start.Add(time.Hour),
		Source: "ocpi", Token: &tok, AuthorizationReference: "ref-RESERVE-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := r.core.ActivateReservation(pending.ID)

	// The reservation is redeemed at the charger, with the reserved tag.
	r.core.StartTransaction(r.cp(), core.TransactionStart{
		ID: "9", ConnectorID: evse.OCPPConnectorID, IDTag: tok.UID, ReservationID: res.ID, At: start,
	})
	r.flush()
	reqs := r.emsp.wait(1)
	if reqs[0].body["authorization_reference"] != "ref-RESERVE-1" || reqs[0].body["auth_method"] != "COMMAND" ||
		reqs[0].body["evse_uid"] != evse.UID {
		t.Errorf("PUT = %s, want ref-RESERVE-1, COMMAND, %s", reqs[0].raw, evse.UID)
	}
	r.checkAll(reqs)
}

// A session of a tag only cpms's config knows has no eMSP token: OCPI needs a
// cdr_token whose fields cannot be made up, so nothing is sent for it. Core
// still has it.
func TestSessionWithoutAnEMSPTokenIsNotSent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	e := r.cfg.Location.EVSEs[0]
	r.core.StartTransaction(r.cp(), core.TransactionStart{
		ID: "1", ConnectorID: e.OCPPConnectorID, IDTag: r.cfg.Auth.DefaultIDTag, At: start,
	})
	r.reading(0, "1", 500)
	r.stop("1", 900)
	r.flush()
	r.eventuallyNoWorkers()
	r.quiet(0)
	if se, ok := r.core.Session("1"); !ok || se.Shareable() || se.Status != core.SessionCompleted || se.EnergyWh != 900 {
		t.Errorf("core session = %+v, %v: want it recorded, completed, not shareable", se, ok)
	}
}

func (r *rig) eventuallyNoWorkers() {
	r.t.Helper()
	eventually(r.t, "the workers to retire", func() bool { return r.sender.Workers() == 0 })
}

// No partner registered, or one with no sessions receiver: nothing is sent,
// and the sessions are recorded all the same.
func TestNothingIsSentWithoutAPartnerOrASessionsEndpoint(t *testing.T) {
	t.Parallel()
	t.Run("not registered", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startSession(0, "1", "", 0)
		r.flush()
		// flush returns once the timer has fired, not once the worker has
		// handled it. A reading that lands before the worker takes its wake
		// token is covered by that send (nothing, here) and arms no timer, so
		// the next flush would wait for one that never comes.
		r.idle()
		r.reading(0, "1", 700)
		r.settle()
		r.flush()
		r.quiet(0)
		if se, ok := r.core.Session("1"); !ok || se.EnergyWh != 700 {
			t.Errorf("session = %+v, %v: want it recorded with 700 Wh", se, ok)
		}
	})
	t.Run("no sessions receiver", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.emsp.mu.Lock()
		r.emsp.noSessions = true
		r.emsp.mu.Unlock()
		r.register()
		r.startSession(0, "1", "", 0)
		r.flush()
		r.quiet(0)
		if _, ok := r.core.Session("1"); !ok {
			t.Error("the session was not recorded")
		}
	})
	t.Run("registered later", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startSession(0, "1", "", 0)
		r.flush()
		r.quiet(0)
		// Once registered, the next change brings the partner up to date with
		// a PUT of the whole session, periods included.
		r.register()
		r.clk.Advance(time.Minute)
		r.reading(0, "1", 1000)
		r.flush()
		reqs := r.emsp.wait(1)
		r.quiet(1)
		if reqs[0].method != http.MethodPut || reqs[0].body["kwh"] != 1.0 || len(reqs[0].periods()) != 1 {
			t.Errorf("request = %s %s", reqs[0].method, reqs[0].raw)
		}
		r.checkAll(reqs)
	})
	t.Run("unregistered while running", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.register()
		r.startSession(0, "1", "", 0)
		r.flush()
		r.emsp.wait(1)
		r.unregister()
		r.reading(0, "1", 1000)
		r.flush()
		r.quiet(1)
	})
}

// A new partner registration gets the session from the start: what the former
// one has says nothing about the new one.
func TestANewRegistrationGetsAPut(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 0)
	r.flush()
	r.emsp.wait(1)
	r.clk.Advance(time.Second)
	r.unregister()
	r.clk.Advance(time.Second)
	r.register()

	r.clk.Advance(time.Minute)
	r.reading(0, "1", 1000)
	r.flush()
	reqs := r.emsp.wait(2)
	if reqs[1].method != http.MethodPut || len(reqs[1].periods()) != 1 {
		t.Errorf("request after the new registration = %s %s, want a PUT of the whole session", reqs[1].method, reqs[1].raw)
	}
}

// A request that failed is tried again after a backoff, with the state at
// that time; the PATCH of a session never goes out before its PUT was
// accepted, and what is newer never goes out before what is older.
//
// transport_and_format.asciidoc, PATCH: "In case a PATCH request fails, the
// client is expected to call the GET method to check the state of the object
// in the other party's system. If the object doesn't exist, the client should
// do a PUT."
func TestFailedPutRetriesTheCurrentState(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n <= 2 {
			return answer{httpStatus: http.StatusServiceUnavailable}
		}
		return answer{}
	})
	r.startSession(0, "1", "", 0)
	r.flush()
	r.emsp.wait(1)
	r.waitTimer(1) // the first backoff: 1s

	// While it waits, the session moves on.
	r.reading(0, "1", 500)
	r.settle()
	if n := r.clk.Pending(); n != 1 {
		t.Fatalf("%d timers pending, want only the backoff", n)
	}
	r.clk.Advance(time.Second)
	r.emsp.wait(2)
	r.waitTimer(1) // the second backoff: 2s
	r.clk.Advance(2 * time.Second)
	reqs := r.emsp.wait(3)
	r.quiet(3)

	if got := r.backoffCalls(); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Errorf("backoff asked for retries %v, want [1 2]", got)
	}
	for i, q := range reqs {
		if q.method != http.MethodPut {
			t.Errorf("request %d is a %s: only a PUT may come before one was accepted", i, q.method)
		}
	}
	// The third request is the one the partner accepted, and it has the state
	// of that moment: the reading that came in while the PUT was failing.
	if reqs[0].body["kwh"] != 0.0 || reqs[2].body["kwh"] != 0.5 || len(reqs[2].periods()) != 1 {
		t.Errorf("kwh of the attempts: %v, %v, %v; want 0, ?, 0.5 (the retry carries the current state)",
			reqs[0].body["kwh"], reqs[1].body["kwh"], reqs[2].body["kwh"])
	}
	r.checkAll(reqs)
}

// A PATCH that failed may have been applied, and a second one would add its
// periods again: the next request is a PUT of the whole session, which
// replaces.
func TestFailedPatchIsFollowedByAPutOfTheWholeSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n == 2 { // the first PATCH: the partner applied it, but we got no answer
			return answer{httpStatus: http.StatusGatewayTimeout}
		}
		return answer{}
	})
	r.startSession(0, "1", "", 0)
	r.flush()
	r.emsp.wait(1)
	r.clk.Advance(time.Minute)
	r.reading(0, "1", 1000)
	r.flush()
	r.emsp.wait(2)
	r.waitTimer(1)
	r.clk.Advance(time.Second)
	reqs := r.emsp.wait(3)
	r.quiet(3)

	if reqs[1].method != http.MethodPatch || reqs[2].method != http.MethodPut {
		t.Fatalf("methods %s, %s, %s; want PUT, PATCH, PUT", reqs[0].method, reqs[1].method, reqs[2].method)
	}
	if len(reqs[2].periods()) != 1 || reqs[2].body["kwh"] != 1.0 {
		t.Errorf("the PUT after the failed PATCH = %s, want the whole session", reqs[2].raw)
	}
	// The next change is a PATCH again, adding only what is new.
	r.clk.Advance(time.Minute)
	r.reading(0, "1", 1500)
	r.flush()
	reqs = r.emsp.wait(4)
	if reqs[3].method != http.MethodPatch || len(reqs[3].periods()) != 1 || reqs[3].energy() != 0.5 {
		t.Errorf("request after the recovery = %s %s", reqs[3].method, reqs[3].raw)
	}
	r.checkAll(reqs)
	if v := replay(reqs)["1"]; energyOf(v.periods) != 1.5 {
		t.Errorf("the partner has %v kWh in periods, want 1.5", energyOf(v.periods))
	}
}

// A partner that refuses the request itself (4xx) is not asked again for that
// state; the next change tries once more, with a PUT.
func TestRefusedRequestIsNotRetried(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n == 1 {
			return answer{httpStatus: http.StatusBadRequest, code: 2001}
		}
		return answer{}
	})
	r.startSession(0, "1", "", 0)
	r.flush()
	r.emsp.wait(1)
	r.quiet(1)
	if got := r.backoffCalls(); len(got) != 0 {
		t.Errorf("retried after a 4xx: %v", got)
	}
	if st := r.sender.Status(); st.LastError == "" || st.Pending != 0 {
		t.Errorf("status = %+v, want the error recorded and nothing pending", st)
	}

	r.clk.Advance(time.Minute)
	r.reading(0, "1", 1000)
	r.flush()
	reqs := r.emsp.wait(2)
	if reqs[1].method != http.MethodPut {
		t.Errorf("request after a refused PUT = %s, want a PUT", reqs[1].method)
	}
}

// After ocpi.push.max_retries retries the sender gives up on that state, and
// the next change starts again.
func TestGivesUpAfterTheRetryBudget(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n <= 1+r.cfg.OCPI.Push.MaxRetries {
			return answer{httpStatus: http.StatusServiceUnavailable}
		}
		return answer{}
	})
	r.startSession(0, "1", "", 0)
	r.flush()
	total := 1 + r.cfg.OCPI.Push.MaxRetries
	for n := 1; n < total; n++ {
		r.emsp.wait(n)
		r.waitTimer(1)
		r.clk.Advance(time.Minute)
	}
	r.emsp.wait(total)
	r.quiet(total)
	if got := r.backoffCalls(); len(got) != r.cfg.OCPI.Push.MaxRetries {
		t.Errorf("%d backoffs, want %d", len(got), r.cfg.OCPI.Push.MaxRetries)
	}

	r.clk.Advance(time.Minute)
	r.reading(0, "1", 1000)
	r.flush()
	reqs := r.emsp.wait(total + 1)
	if reqs[total].method != http.MethodPut || reqs[total].body["kwh"] != 1.0 {
		t.Errorf("request after giving up = %s %s", reqs[total].method, reqs[total].raw)
	}
}

// A restart in the middle of a session: core reloads it from state.json, and
// the sender PUTs the same session (same id, its periods so far) as soon as it
// starts, since it does not remember what the partner has; after that the
// session carries on with PATCHes that add only what is new.
func TestRestartContinuesTheSameSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "ref-1", 1000)
	r.flush()
	r.emsp.wait(1)
	r.clk.Advance(time.Minute)
	r.reading(0, "1", 2000)
	r.flush()
	r.emsp.wait(2)
	r.quiet(2)

	r.restart()
	r.flush()
	reqs := r.emsp.wait(3)
	re := reqs[2]
	if re.method != http.MethodPut || re.body["id"] != "1" || re.body["kwh"] != 1.0 || len(re.periods()) != 1 ||
		re.body["authorization_reference"] != "ref-1" || re.body["status"] != "ACTIVE" {
		t.Fatalf("after the restart: %s %s, want a PUT of session 1 as it was", re.method, re.raw)
	}

	r.clk.Advance(time.Minute)
	r.reading(0, "1", 2600)
	r.flush()
	reqs = r.emsp.wait(4)
	if p := reqs[3]; p.method != http.MethodPatch || len(p.periods()) != 1 || p.body["kwh"] != 1.6 || p.energy() != 0.6 {
		t.Errorf("PATCH after the restart = %s %s", p.method, p.raw)
	}
	r.stop("1", 3000)
	r.flush()
	reqs = r.emsp.wait(5)
	r.checkAll(reqs)
	if v := replay(reqs)["1"]; v.body["status"] != "COMPLETED" || energyOf(v.periods) != 2.0 || v.body["kwh"] != 2.0 {
		t.Errorf("the partner ends with %v, periods %v kWh", v.body, energyOf(v.periods))
	}
}

// Completed sessions are not pushed again after a restart (the partner can
// fetch them), only the running ones.
func TestRestartDoesNotPushCompletedSessionsAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 0)
	r.stop("1", 100)
	r.flush()
	r.emsp.wait(1)
	r.quiet(1)
	r.restart()
	r.quiet(1)
}

// An event for a session that was already brought to its end (a bus that
// delivers twice, or late) does not send it again.
func TestALateEventForACompletedSessionSendsNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 0)
	r.stop("1", 100)
	r.flush()
	r.emsp.wait(1)
	r.eventuallyNoWorkers()

	se, _ := r.core.Session("1")
	r.probe.inject <- core.Event{Kind: core.EventSessionUpdated, SessionID: "1", ChargePointID: se.ChargePointID, EVSEUID: se.EVSEUID}
	r.settle()
	r.quiet(1)
}

// Two sessions are two objects: each has its PUT and PATCHes at its own URL,
// and a partner that is slow on one does not hold up the other.
func TestSessionsOnTwoEVSEsAreIndependent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.startSession(0, "1", "", 0)
	r.startSession(1, "2", "", 0)
	r.waitTimer(2)
	r.settle()
	r.clk.Advance(r.debounce)
	reqs := r.emsp.wait(2)
	r.checkAll(reqs)
	paths := map[string]bool{reqs[0].path: true, reqs[1].path: true}
	if !paths[r.sessionPath("1")] || !paths[r.sessionPath("2")] {
		t.Errorf("paths %v, want one PUT per session", paths)
	}
}

// Shutdown cancels a request that is on the wire, and Wait returns.
func TestShutdownCancelsARequestInFlight(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	entered := make(chan struct{}, 1)
	r.emsp.mu.Lock()
	r.emsp.hold = func(ctx context.Context) {
		entered <- struct{}{}
		<-ctx.Done()
	}
	r.emsp.mu.Unlock()
	r.startSession(0, "1", "", 0)
	r.flush()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the PUT never arrived")
	}
	r.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.sender.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if r.sender.Status().LastError != "" {
		t.Errorf("a cancelled request was recorded as an error: %q", r.sender.Status().LastError)
	}
	if len(r.backoffCalls()) != 0 {
		t.Errorf("a cancelled request was retried")
	}
}

// credentials.asciidoc § DELETE Method: "Both parties must end any automated
// communication." A session request on the wire when the partner unregisters
// is cancelled, not retried, and no error.
func TestUnregisterCancelsARequestInFlight(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	entered := make(chan struct{}, 1)
	cancelled := make(chan struct{})
	r.emsp.mu.Lock()
	r.emsp.hold = func(ctx context.Context) {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			close(cancelled)
		case <-time.After(5 * time.Second):
		}
	}
	r.emsp.mu.Unlock()
	r.startSession(0, "1", "", 0)
	r.flush()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the PUT never arrived")
	}
	r.unregister()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the request on the wire was not cancelled by the unregistration")
	}
	if r.sender.Status().LastError != "" {
		t.Errorf("a cancelled request was recorded as an error: %q", r.sender.Status().LastError)
	}
	if len(r.backoffCalls()) != 0 {
		t.Errorf("a cancelled request was retried")
	}
	if n := len(r.emsp.got()); n != 1 {
		t.Errorf("%d requests, want the one that was on the wire", n)
	}
}

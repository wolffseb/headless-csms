package core_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

// The Session of a reservation (ENG-919: "a reservation creates a Session").
//
//	mod_commands.asciidoc § ReserveNow object: "A successful reservation will
//	result in a new `Session` object being created by the CPO."
//	mod_sessions.asciidoc § Reservation: "When a EV driver makes a Reservation
//	for a Charge Point/EVSE, the Sender SHALL create a new Session object with
//	`status` = `RESERVED`" (the enum says RESERVATION); "When a reservation
//	results in a charging session for the same `Token`, the Session object
//	`status` to: `ACTIVE`"; "When a reservation does not result in a charging
//	session, the Session object `status` SHALL be set to: `COMPLETED`."

// reserveForSession makes an active reservation with the eMSP token and a
// reference, as a RESERVE_NOW does.
func (r *sessionRig) reserveForSession(t *testing.T, evse, ocpiID, tag string, length time.Duration) core.Reservation {
	t.Helper()
	tok := emspToken
	tok.UID = tag
	p, err := r.svc.BeginReservation(core.Reservation{
		OCPIReservationID: ocpiID, ChargePointID: testCP, EVSEUID: evse, IDTag: tag,
		ExpiresAt: r.clk.Now().Add(length), Source: "ocpi", Token: &tok, AuthorizationReference: "ref-" + ocpiID,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, ok := r.svc.ActivateReservation(p.ID)
	if !ok {
		t.Fatal("ActivateReservation found nothing pending")
	}
	return res
}

func TestAcceptedReservationIsASessionWithStatusReservation(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	events, cancel := r.svc.Subscribe("test")
	defer cancel()

	res := r.reserveForSession(t, "EVSE-2", "res-A", "TAG-A", 30*time.Minute)
	se := r.session(t, "RES-1")
	if res.ID != 1 {
		t.Fatalf("reservation id = %d; the test expects the first", res.ID)
	}
	tok := emspToken
	if se.Status != core.SessionReservation || se.TransactionID != "" || se.ChargePointID != testCP ||
		se.EVSEUID != "EVSE-2" || se.ConnectorID != 2 || se.LocationID != "SITE-01" || se.OCPIConnectorID != "1" || se.Currency != "EUR" ||
		se.Token == nil || *se.Token != tok || se.AuthMethod != core.AuthCommand || se.AuthorizationReference != "ref-res-A" ||
		se.EnergyWh != 0 || se.KWh() != 0 || len(se.Periods) != 0 || !se.EndedAt.IsZero() ||
		!se.StartedAt.Equal(t0) || se.LastUpdated.IsZero() || !se.Shareable() {
		t.Errorf("session = %+v (token %+v)", se, se.Token)
	}
	if se.Active() || !se.Open() || se.Completed() {
		t.Errorf("a reserved session is open, and not active or completed: active %v open %v completed %v", se.Active(), se.Open(), se.Completed())
	}
	// It is announced, so the sessions push sends it.
	var updated []core.Event
	for _, e := range collect(t, events) {
		if e.Kind == core.EventSessionUpdated {
			updated = append(updated, e)
		}
	}
	if len(updated) != 1 || updated[0].SessionID != "RES-1" || updated[0].Detail != "RESERVATION" {
		t.Errorf("session events = %+v", updated)
	}
	// And it is in the history that is pulled and that survives a restart.
	if got := r.svc.Sessions(); len(got) != 1 {
		t.Errorf("%d sessions, want the reservation's", len(got))
	}
}

// A reservation made at the terminal or with `cpms reserve` has no eMSP token,
// so, like a session of such a tag, it has no Session to send.
func TestReservationWithoutATokenHasNoSession(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	p, _ := r.svc.BeginReservation(core.Reservation{ChargePointID: testCP, EVSEUID: "EVSE-1", IDTag: "TAG-A", ExpiresAt: t0.Add(time.Hour), Source: "cli"})
	r.svc.ActivateReservation(p.ID)
	if got := r.svc.Sessions(); len(got) != 0 {
		t.Errorf("a reservation with no token made %+v", got)
	}
	// Redeemed, it is an ordinary session with no token, as before.
	r.start("5", 1, "TAG-A", 0)
	if se := r.session(t, "5"); se.Token != nil || se.Status != core.SessionActive {
		t.Errorf("session = %+v", se)
	}
}

// Redeemed by the reserved token, the same Session object goes on: the same id,
// now ACTIVE, with the transaction, and its start at when it became ACTIVE.
// STOP_SESSION and the CDR use that id.
func TestRedeemedReservationIsTheSameSessionAndGoesOn(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.reserveForSession(t, "EVSE-1", "res-B", "TAG-A", time.Hour)
	reserved := r.session(t, "RES-1")

	r.clk.Advance(10 * time.Minute)
	r.start("5", 1, "TAG-A", 1000)
	if n := len(r.svc.Sessions()); n != 1 {
		t.Fatalf("%d sessions after the reservation was redeemed, want the one object", n)
	}
	se := r.session(t, "RES-1")
	if se.Status != core.SessionActive || se.TransactionID != "5" || se.ID != "RES-1" || se.EVSEUID != "EVSE-1" ||
		se.AuthMethod != core.AuthCommand || se.AuthorizationReference != "ref-res-B" || se.Token == nil || se.Token.UID != "TAG-A" {
		t.Errorf("session = %+v", se)
	}
	if !se.StartedAt.Equal(t0.Add(10*time.Minute)) || !se.LastUpdated.After(reserved.LastUpdated) {
		t.Errorf("start %v last_updated %v, want the moment it became ACTIVE and a later change than %v", se.StartedAt, se.LastUpdated, reserved.LastUpdated)
	}
	if got := r.sessionOfTx(t, "5"); got.ID != "RES-1" {
		t.Errorf("the session of transaction 5 is %s", got.ID)
	}
	if _, ok := r.svc.ActiveReservation("EVSE-1"); ok {
		t.Error("the reservation is still held after it was consumed")
	}

	// It charges and ends as any session, and has a CDR under its own id.
	r.reading("5", 1, 10*time.Minute, 3500)
	r.clk.Advance(20 * time.Minute)
	r.svc.StopTransaction(testCP, "5", 5000, "Local", r.clk.Now())
	done := r.session(t, "RES-1")
	if done.Status != core.SessionCompleted || done.EnergyWh != 4000 || !near(sumEnergy(done), 4) || done.EndedAt.IsZero() {
		t.Errorf("completed session = %+v", done)
	}
	cdr, ok := r.svc.CDR("RES-1")
	if !ok || cdr.SessionID != "RES-1" || cdr.AuthorizationReference != "ref-res-B" || !cdr.StartedAt.Equal(done.StartedAt) {
		t.Errorf("CDR = %+v, %v", cdr, ok)
	}
}

// A station whose clock is behind (or that stamps whole seconds) starts the
// transaction before the reservation as cpms stamped it: the session does not
// start before it began, and its first period starts with it.
func TestRedeemedSessionDoesNotStartBeforeItsReservation(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.clk.Advance(time.Hour)
	r.reserveForSession(t, "EVSE-1", "res-H", "TAG-A", time.Hour)
	reservedAt := r.session(t, "RES-1").StartedAt

	r.svc.StartTransaction(testCP, core.TransactionStart{
		ID: "5", ConnectorID: 1, IDTag: "TAG-A", MeterStart: 0, At: reservedAt.Add(-3 * time.Second),
	})
	r.reading("5", 1, time.Minute, 1500)
	r.svc.StopTransaction(testCP, "5", 2000, "Local", r.clk.Now().Add(2*time.Minute))
	se := r.session(t, "RES-1")
	if !se.StartedAt.Equal(reservedAt) || len(se.Periods) == 0 || !se.Periods[0].Start.Equal(reservedAt) {
		t.Errorf("start %v, first period %+v, want both at the reservation's %v", se.StartedAt, se.Periods, reservedAt)
	}
}

// A reservation that does not result in a charging session ends COMPLETED, with
// no CDR (a CDR for an unused reservation is a MAY, and nothing here prices it).
func TestReservationThatEndsUnusedCompletesItsSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(r *sessionRig, res core.Reservation)
		at   time.Duration // the clock, after the end
	}{
		{"cancelled by the partner", func(r *sessionRig, res core.Reservation) {
			r.clk.Advance(5 * time.Minute)
			r.svc.EndReservation(res.ID, core.ReservationCancelledByPartner)
		}, 5 * time.Minute},
		{"cancelled at the terminal", func(r *sessionRig, res core.Reservation) {
			r.clk.Advance(6 * time.Minute)
			r.svc.EndReservation(res.ID, core.ReservationCancelled)
		}, 6 * time.Minute},
		{"expired", func(r *sessionRig, res core.Reservation) { r.clk.Advance(30*time.Minute + time.Second) }, 30 * time.Minute},
		{"another tag started on the EVSE", func(r *sessionRig, res core.Reservation) {
			r.clk.Advance(7 * time.Minute)
			r.start("9", 1, "OTHER", 0)
		}, 7 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newSessionRig(t, statetest.New(t))
			res := r.reserveForSession(t, "EVSE-1", "res-C", "TAG-A", 30*time.Minute)
			tc.end(r, res)
			se := r.session(t, "RES-1")
			if se.Status != core.SessionCompleted || se.TransactionID != "" || se.KWh() != 0 || len(se.Periods) != 0 {
				t.Errorf("session = %+v, want COMPLETED, no transaction, no energy", se)
			}
			if want := t0.Add(tc.at); !se.EndedAt.Equal(want) {
				t.Errorf("end_date_time = %v, want %v", se.EndedAt, want)
			}
			if !se.LastUpdated.After(se.StartedAt) {
				t.Errorf("last_updated %v not after start %v", se.LastUpdated, se.StartedAt)
			}
			if cdrs := r.svc.CDRs(); len(cdrs) != 0 {
				t.Errorf("an unused reservation made CDRs %+v", cdrs)
			}
			// Nor can one be built for it by hand: the session has no charging.
			if c, ok := r.svc.BuildCDR(se, "X", r.clk.Now()); ok {
				t.Errorf("BuildCDR made a CDR of an unused reservation: %+v", c)
			}
		})
	}
}

// A reservation replaced under the same OCPI id (a new RESERVE_NOW with its
// reservation_id) is still one Session: its token and reference follow the
// newest request, and a request that changes neither is not news.
func TestReplacedReservationKeepsItsSession(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	first := r.reserveForSession(t, "EVSE-1", "res-D", "TAG-A", time.Hour)
	before := r.session(t, "RES-1")

	tok := emspToken
	tok.UID = "TAG-A"
	again := func(ref string) {
		t.Helper()
		p, replaced, err := r.svc.BeginReplacement(core.Reservation{
			OCPIReservationID: "RES-D", ChargePointID: testCP, EVSEUID: "EVSE-1", IDTag: "TAG-A",
			ExpiresAt: r.clk.Now().Add(2 * time.Hour), Source: "ocpi", Token: &tok, AuthorizationReference: ref,
		})
		if err != nil || !replaced || p.ID != first.ID {
			t.Fatalf("BeginReplacement = %+v, %v, %v", p, replaced, err)
		}
		r.svc.ActivateReservation(p.ID)
	}
	r.clk.Advance(time.Minute)
	again("ref-res-D") // nothing changed for the session
	if got := r.session(t, "RES-1"); !got.LastUpdated.Equal(before.LastUpdated) {
		t.Errorf("last_updated moved for a replacement that changed nothing: %v -> %v", before.LastUpdated, got.LastUpdated)
	}
	r.clk.Advance(time.Minute)
	again("ref-NEW")
	if got := r.session(t, "RES-1"); got.AuthorizationReference != "ref-NEW" || !got.LastUpdated.After(before.LastUpdated) || got.Status != core.SessionReservation {
		t.Errorf("session after the new reference = %+v", got)
	}
	if n := len(r.svc.Sessions()); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
}

// The Session of a reservation is in state.json and survives a restart; if the
// reservation ended while cpms was away, it is completed when cpms loads.
func TestReservationSessionSurvivesARestart(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	r := newSessionRig(t, store)
	r.reserveForSession(t, "EVSE-1", "res-E", "TAG-A", 30*time.Minute)

	if got := store.Get().Sessions; len(got) != 1 || got[0].ID != "RES-1" || got[0].Status != "RESERVATION" || got[0].TransactionID != "" {
		t.Fatalf("state.json sessions = %+v", got)
	}
	r2 := newSessionRig(t, store)
	se := r2.session(t, "RES-1")
	if se.Status != core.SessionReservation || se.Token == nil || se.AuthorizationReference != "ref-res-E" {
		t.Fatalf("after a restart: %+v", se)
	}
	// Redeemed after the restart, it is still the one object.
	r2.start("5", 1, "TAG-A", 0)
	if got := r2.session(t, "RES-1"); got.Status != core.SessionActive || got.TransactionID != "5" {
		t.Errorf("session = %+v", got)
	}
}

func TestReservationSessionIsCompletedWhenItsReservationEndedWhileCpmsWasAway(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	r := newSessionRig(t, store)
	r.reserveForSession(t, "EVSE-1", "res-F", "TAG-A", 10*time.Minute)

	// cpms starts again an hour later.
	later := clocktest.New(t0.Add(time.Hour))
	r3 := newSessionRig(t, store, core.WithClock(later.Now),
		core.WithAfterFunc(func(d time.Duration, fn func()) core.Stopper { return later.AfterFunc(d, fn) }))
	if _, ok := r3.svc.ActiveReservation("EVSE-1"); ok {
		t.Fatal("an expired reservation was kept")
	}
	se := r3.session(t, "RES-1")
	if se.Status != core.SessionCompleted || se.TransactionID != "" || se.EndedAt.IsZero() {
		t.Errorf("session = %+v, want COMPLETED", se)
	}
	if got := store.Get().Sessions; len(got) != 1 || got[0].Status != "COMPLETED" {
		t.Errorf("state.json sessions = %+v", got)
	}
	if cdrs := r3.svc.CDRs(); len(cdrs) != 0 {
		t.Errorf("CDRs = %+v", cdrs)
	}
}

// Completed sessions are pruned, reserved ones are not completed.
func TestReservedSessionsAreNotCountedAsCompletedWhenPruning(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.reserveForSession(t, "EVSE-1", "res-G", "TAG-A", 100*time.Hour)
	for i := range core.MaxCompletedSessions + 5 {
		id := strconv.Itoa(1000 + i)
		r.start(id, 2, "04A1B2C3D4", 0)
		r.clk.Advance(time.Second)
		r.svc.StopTransaction(testCP, id, 10, "Local", r.clk.Now())
	}
	if se := r.session(t, "RES-1"); se.Status != core.SessionReservation {
		t.Errorf("the reserved session was pruned or changed: %+v", se)
	}
}

// A reservation cpms had already ended can still be redeemed by a station that
// was offline: its StartTransaction names the reservation (#44, gap 4). The
// reservation's own Session is COMPLETED, and a completed Session does not
// come back, so the charging session is an ordinary new one: its own id, the
// eMSP's token, and the reference of the RESERVE_NOW, so that it reaches the
// partner and has a CDR.
func TestReservationRedeemedAfterCpmsEndedIt(t *testing.T) {
	t.Parallel()

	ends := map[string]func(r *sessionRig, res core.Reservation){
		"expired":   func(r *sessionRig, _ core.Reservation) { r.clk.Advance(31 * time.Minute) },
		"timed out": func(r *sessionRig, res core.Reservation) { r.svc.EndReservation(res.ID, core.ReservationTimeout) },
		"failed":    func(r *sessionRig, res core.Reservation) { r.svc.EndReservation(res.ID, core.ReservationFailed) },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSessionRig(t, statetest.New(t))
			res := r.reserveForSession(t, "EVSE-1", "res-L", "TAG-A", 30*time.Minute)
			end(r, res)
			if got := r.session(t, "RES-1"); name == "expired" && got.Status != core.SessionCompleted {
				t.Fatalf("the reservation's session is %s, want COMPLETED", got.Status)
			}

			// The station redeems it offline and tells cpms afterwards.
			r.svc.StartTransaction(testCP, core.TransactionStart{
				ID: "7", ConnectorID: 1, IDTag: "TAG-A", MeterStart: 100, ReservationID: res.ID, At: r.clk.Now(),
			})
			se := r.session(t, "7")
			tok := emspToken
			tok.UID = "TAG-A"
			if se.Status != core.SessionActive || se.Token == nil || *se.Token != tok ||
				se.AuthMethod != core.AuthCommand || se.AuthorizationReference != "ref-res-L" || se.TransactionID != "7" {
				t.Errorf("session = %+v (token %+v), want an ACTIVE one with the reservation's token and reference", se, se.Token)
			}
			if !se.Shareable() {
				t.Error("the session cannot be sent to the partner")
			}
			if got := r.session(t, "RES-1"); name == "expired" && got.Status != core.SessionCompleted {
				t.Errorf("the reservation's own session is %s, want it left COMPLETED", got.Status)
			}
		})
	}

	t.Run("a refused or consumed reservation is not remembered", func(t *testing.T) {
		t.Parallel()
		r := newSessionRig(t, statetest.New(t))
		res := r.reserveForSession(t, "EVSE-1", "res-R", "TAG-A", 30*time.Minute)
		r.svc.EndReservation(res.ID, core.ReservationRejected)
		r.svc.StartTransaction(testCP, core.TransactionStart{
			ID: "8", ConnectorID: 1, IDTag: "TAG-A", ReservationID: res.ID, At: r.clk.Now(),
		})
		if se := r.session(t, "8"); se.Token != nil {
			t.Errorf("a rejected reservation lent its token: %+v", se.Token)
		}
	})

	t.Run("another tag, EVSE or reservation id", func(t *testing.T) {
		t.Parallel()
		r := newSessionRig(t, statetest.New(t))
		res := r.reserveForSession(t, "EVSE-1", "res-X", "TAG-A", 30*time.Minute)
		r.svc.EndReservation(res.ID, core.ReservationTimeout)
		for i, ts := range []core.TransactionStart{
			{ConnectorID: 1, IDTag: "TAG-B", ReservationID: res.ID},
			{ConnectorID: 2, IDTag: "TAG-A", ReservationID: res.ID},
			{ConnectorID: 1, IDTag: "TAG-A", ReservationID: res.ID + 1},
			{ConnectorID: 1, IDTag: "TAG-A"},
		} {
			ts.ID, ts.At = strconv.Itoa(20+i), r.clk.Now()
			r.svc.StartTransaction(testCP, ts)
			if se := r.session(t, ts.ID); se.Token != nil && se.AuthorizationReference != "" {
				t.Errorf("start %+v took the reservation's token and reference: %+v", ts, se)
			}
		}
	})
}

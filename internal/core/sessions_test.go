package core_test

import (
	"io"
	"log/slog"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/state"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

// sessionConfig is testConfig with what a Session needs of an EVSE: connectors.
func sessionConfig() *config.Config {
	cfg := testConfig()
	cfg.OCPI.Currency = "EUR"
	for i := range cfg.Location.EVSEs {
		cfg.Location.EVSEs[i].Connectors = []config.Connector{{ID: "1"}}
	}
	return cfg
}

type sessionRig struct {
	clk   *clocktest.Clock
	store *statetest.Store
	svc   *core.Service
}

func newSessionRig(t *testing.T, store *statetest.Store, opts ...core.Option) *sessionRig {
	t.Helper()
	return newSessionRigWithConfig(t, store, sessionConfig(), opts...)
}

func newSessionRigWithConfig(t *testing.T, store *statetest.Store, cfg *config.Config, opts ...core.Option) *sessionRig {
	t.Helper()
	clk := clocktest.New(t0)
	opts = append([]core.Option{
		core.WithClock(clk.Now),
		core.WithAfterFunc(func(d time.Duration, fn func()) core.Stopper { return clk.AfterFunc(d, fn) }),
		core.WithStore(store),
		core.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	}, opts...)
	svc := core.New(cfg, opts...)
	t.Cleanup(svc.Close)
	return &sessionRig{clk: clk, store: store, svc: svc}
}

var emspToken = core.CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "TAG-A", Type: "RFID", ContractID: "NL-ABC-C00012345-X"}

func (r *sessionRig) start(id string, connector int, tag string, meterStart int) {
	r.svc.StartTransaction(testCP, core.TransactionStart{
		ID: id, ConnectorID: connector, IDTag: tag, MeterStart: meterStart, At: r.clk.Now(),
	})
}

// reading is a meter reading of energy wh at the clock's time plus after.
func (r *sessionRig) reading(txID string, connector int, after time.Duration, wh int, mods ...func(*core.MeterReading)) {
	rd := core.MeterReading{At: r.clk.Now().Add(after), EnergyWh: &wh}
	for _, m := range mods {
		m(&rd)
	}
	r.svc.RecordMeterValues(testCP, connector, txID, rd)
}

func (r *sessionRig) session(t *testing.T, id string) core.Session {
	t.Helper()
	se, ok := r.svc.Session(id)
	if !ok {
		t.Fatalf("no session %q; have %+v", id, r.svc.Sessions())
	}
	return se
}

// sessionOfTx is the session of a transaction: its id is the transaction's
// unless the session began as a reservation.
func (r *sessionRig) sessionOfTx(t *testing.T, txID string) core.Session {
	t.Helper()
	se, ok := r.svc.SessionOfTransaction(testCP, txID)
	if !ok {
		t.Fatalf("no session for transaction %q; have %+v", txID, r.svc.Sessions())
	}
	return se
}

// sumEnergy is the ENERGY of all periods, in kWh.
func sumEnergy(se core.Session) float64 {
	var sum float64
	for _, p := range se.Periods {
		sum += p.Energy()
	}
	return sum
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Every transaction has a session, with the transaction's id (cpms never
// reuses a 1.6 transaction id, so it is unique), its EVSE, location,
// connector and currency, and the start of the transaction as start_date_time.
// mod_sessions.asciidoc, Session Object: "id ... The unique id that identifies
// the charging session in the CPO platform"; "start_date_time ... The
// timestamp when the session became ACTIVE in the Charge Point".
func TestEveryTransactionHasASession(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))

	r.start("17", 1, "04A1B2C3D4", 5000)
	se := r.session(t, "17")
	if se.TransactionID != "17" || se.ChargePointID != testCP || se.EVSEUID != "EVSE-1" || se.ConnectorID != 1 ||
		se.LocationID != "SITE-01" || se.OCPIConnectorID != "1" || se.Currency != "EUR" ||
		se.Status != core.SessionActive || !se.StartedAt.Equal(t0) || !se.EndedAt.IsZero() ||
		se.EnergyWh != 0 || se.KWh() != 0 || len(se.Periods) != 0 || se.LastUpdated.IsZero() {
		t.Errorf("session = %+v", se)
	}
	// A tag cpms knows only from its config has no eMSP token, so the session
	// cannot be shared.
	if se.Token != nil || se.AuthMethod != core.AuthWhitelist || se.Shareable() {
		t.Errorf("token %+v, method %s, shareable %v: want none, WHITELIST, false", se.Token, se.AuthMethod, se.Shareable())
	}
}

// A session id can be a station's transaction id (OCPP 2.0.1) that another
// session already has, which would not be unique; and what is not a CiString(36)
// cannot be one.
func TestSessionIDsAreUnique(t *testing.T) {
	t.Parallel()
	cfg := sessionConfig()
	cfg.Chargers = append(cfg.Chargers, config.Charger{ID: "CP-2"})
	cfg.Location.EVSEs = append(cfg.Location.EVSEs, config.EVSE{
		UID: "EVSE-3", Charger: "CP-2", OCPPConnectorID: 1, Connectors: []config.Connector{{ID: "1"}},
	})
	svc := core.New(cfg, core.WithClock(clocktest.New(t0).Now), core.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(svc.Close)

	svc.StartTransaction(testCP, core.TransactionStart{ID: "7", ConnectorID: 1, IDTag: "A"})
	svc.StartTransaction("CP-2", core.TransactionStart{ID: "7", ConnectorID: 1, IDTag: "B"})
	svc.StartTransaction("CP-2", core.TransactionStart{ID: "a long transaction id with spaces, more than 36 characters", ConnectorID: 1, IDTag: "B"})

	ids := map[string]bool{}
	for _, se := range svc.Sessions() {
		ids[se.ID] = true
		if len(se.ID) > 36 || se.ID == "" {
			t.Errorf("session id %q is not a CiString(36)", se.ID)
		}
	}
	if len(ids) != 3 || !ids["7"] || !ids["CP-2-7"] {
		t.Errorf("ids = %v, want 3 distinct, among them 7 and CP-2-7", ids)
	}
	// OCPI compares ids case-insensitively.
	if _, ok := svc.Session("cp-2-7"); !ok {
		t.Error("Session(\"cp-2-7\") found nothing")
	}
}

// The session's kWh is the energy register minus the meter at the start, in
// kWh (the register is in Wh), and its periods add up to it at every moment:
// each reading closes a period that starts where the previous one ended.
// mod_cdrs.asciidoc, ChargingPeriod: "A period ends when the next period
// starts. The last period ends when the session ends"; CdrDimensionType
// ENERGY: "Total amount of energy (dis-)charged during this ChargingPeriod:
// defined in kWh".
func TestMeterReadingsCloseChargingPeriods(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.start("1", 1, "TAG", 5000)
	started := r.session(t, "1")

	r.clk.Advance(time.Minute)
	r.reading("1", 1, 0, 6500, func(m *core.MeterReading) {
		p, c := 7400.0, 10.5
		m.PowerW, m.CurrentA = &p, &c
	})
	r.clk.Advance(time.Minute)
	r.reading("1", 1, 0, 8000)

	se := r.session(t, "1")
	if se.EnergyWh != 3000 || se.KWh() != 3 || len(se.Periods) != 2 {
		t.Fatalf("energy %d Wh, %d periods: want 3000 and 2; %+v", se.EnergyWh, len(se.Periods), se.Periods)
	}
	p0, p1 := se.Periods[0], se.Periods[1]
	if !p0.Start.Equal(t0) || !p1.Start.Equal(t0.Add(time.Minute)) {
		t.Errorf("period starts %v, %v: want the session start and the first reading", p0.Start, p1.Start)
	}
	if got := p0.Dimensions; len(got) != 3 || got[0] != (core.Dimension{Type: "ENERGY", Volume: 1.5}) ||
		got[1] != (core.Dimension{Type: "POWER", Volume: 7.4}) || got[2] != (core.Dimension{Type: "CURRENT", Volume: 10.5}) {
		t.Errorf("period 0 dimensions = %+v, want ENERGY 1.5 kWh, POWER 7.4 kW, CURRENT 10.5 A", got)
	}
	if got := p1.Dimensions; len(got) != 1 || got[0] != (core.Dimension{Type: "ENERGY", Volume: 1.5}) {
		t.Errorf("period 1 dimensions = %+v, want only ENERGY 1.5 (the reading carried no power)", got)
	}
	if !near(sumEnergy(se), se.KWh()) {
		t.Errorf("periods add up to %v kWh, session says %v", sumEnergy(se), se.KWh())
	}
	if !se.LastUpdated.After(started.LastUpdated) {
		t.Errorf("last_updated %v did not move past %v", se.LastUpdated, started.LastUpdated)
	}
}

// last_updated is strictly greater with every change, even for several in the
// same instant.
func TestSessionLastUpdatedStrictlyIncreases(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.start("1", 1, "TAG", 0)
	last := r.session(t, "1").LastUpdated
	for i := 1; i <= 5; i++ {
		// The clock does not move; the station's timestamps do.
		r.reading("1", 1, time.Duration(i)*time.Second, i*100)
		now := r.session(t, "1").LastUpdated
		if !now.After(last) {
			t.Fatalf("change %d: last_updated %v is not after %v", i, now, last)
		}
		if now.Truncate(time.Millisecond) != now {
			t.Errorf("last_updated %v has more than milliseconds", now)
		}
		last = now
	}
}

// The stop closes the session: COMPLETED, an end time, the final kWh from
// meterStop, and a last period that carries what the last reading left over,
// so the periods still add up to the kWh.
func TestStopCompletesTheSession(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.start("1", 1, "TAG", 1000)
	r.clk.Advance(time.Minute)
	r.reading("1", 1, 0, 3000)

	r.clk.Advance(time.Minute)
	r.svc.StopTransaction(testCP, "1", 4500, "Local", r.clk.Now())

	se := r.session(t, "1")
	if se.Status != core.SessionCompleted || !se.EndedAt.Equal(t0.Add(2*time.Minute)) || se.EnergyWh != 3500 {
		t.Fatalf("session = %+v, want COMPLETED at +2m with 3500 Wh", se)
	}
	if len(se.Periods) != 2 || !se.Periods[1].Start.Equal(t0.Add(time.Minute)) || se.Periods[1].Energy() != 1.5 {
		t.Errorf("periods = %+v, want the last one from the last reading with 1.5 kWh", se.Periods)
	}
	if !near(sumEnergy(se), 3.5) || se.KWh() != 3.5 {
		t.Errorf("periods add up to %v, kwh %v, want 3.5", sumEnergy(se), se.KWh())
	}
}

// A session that never had a reading still has a period when it completes (a
// CDR needs one), even with no energy; one that stops at once has an end
// time not before its start.
func TestSessionWithoutReadingsHasOnePeriod(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.start("1", 1, "TAG", 1000)
	r.svc.StopTransaction(testCP, "1", 1000, "Local", t0.Add(-time.Hour)) // a station clock that is behind

	se := r.session(t, "1")
	if len(se.Periods) != 1 || se.Periods[0].Energy() != 0 || !se.Periods[0].Start.Equal(t0) || se.EndedAt.Before(se.StartedAt) {
		t.Errorf("session = %+v, want one period of 0 kWh from the start, and an end not before the start", se)
	}
}

// A register that went backwards is not believed: the energy never goes down
// and the periods never overlap. Readings at or before the last boundary, and
// readings without energy, close nothing.
func TestSessionIgnoresReadingsThatWouldGoBackwards(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.start("1", 1, "TAG", 1000)
	r.reading("1", 1, time.Minute, 2000)
	r.reading("1", 1, 2*time.Minute, 1500)                                                         // lower register
	r.reading("1", 1, time.Minute, 2600)                                                           // not after the last boundary
	r.reading("1", 1, 3*time.Minute, 0, func(m *core.MeterReading) { m.EnergyWh = nil })           // no energy
	r.reading("1", 1, 4*time.Minute, 2400, func(m *core.MeterReading) { w := 1.0; m.PowerW = &w }) // fine

	se := r.session(t, "1")
	if se.EnergyWh != 1400 || len(se.Periods) != 2 {
		t.Errorf("energy %d Wh in %d periods, want 1400 in 2: %+v", se.EnergyWh, len(se.Periods), se.Periods)
	}
	if !near(sumEnergy(se), se.KWh()) {
		t.Errorf("periods add up to %v, session says %v", sumEnergy(se), se.KWh())
	}
	// A final reading below what was reported is not believed either.
	r.svc.StopTransaction(testCP, "1", 1200, "Local", t0.Add(5*time.Minute))
	if se := r.session(t, "1"); se.EnergyWh != 1400 || !near(sumEnergy(se), 1.4) {
		t.Errorf("after a lower meterStop: %d Wh, periods %v kWh, want 1400 / 1.4", se.EnergyWh, sumEnergy(se))
	}
}

// A reading for a transaction that is not running, or without a transaction
// id when two could be meant, is not a session's.
func TestReadingsOfOtherTransactionsAreNotTheSessions(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.start("1", 1, "TAG", 0)
	r.svc.StopTransaction(testCP, "1", 100, "Local", t0.Add(time.Minute))
	done := r.session(t, "1")

	r.reading("1", 1, 2*time.Minute, 900) // late, for the stopped session
	r.reading("99", 1, 2*time.Minute, 900)
	if again := r.session(t, "1"); again.EnergyWh != done.EnergyWh || !again.LastUpdated.Equal(done.LastUpdated) {
		t.Errorf("a late reading changed a completed session: %+v -> %+v", done, again)
	}

	// Without a transaction id, the only session running on the EVSE is meant.
	r.start("2", 2, "TAG", 0)
	r.reading("", 2, time.Minute, 700)
	if se := r.session(t, "2"); se.EnergyWh != 700 {
		t.Errorf("a reading without transaction id on an EVSE with one session: %d Wh, want 700", se.EnergyWh)
	}
	// A reading for the other EVSE's transaction id is not this EVSE's.
	r.reading("2", 1, 2*time.Minute, 5000)
	if se := r.session(t, "2"); se.EnergyWh != 700 {
		t.Errorf("a reading for EVSE-1 changed EVSE-2's session: %d Wh", se.EnergyWh)
	}
}

// The superseded transaction's session completes with what its readings
// showed (nothing closed it, so that is a lower bound), at the new start.
func TestSupersededTransactionCompletesItsSession(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.start("1", 1, "TAG", 1000)
	r.reading("1", 1, time.Minute, 2000)

	r.clk.Advance(time.Hour)
	r.start("2", 1, "TAG", 9000)

	old := r.session(t, "1")
	if old.Status != core.SessionCompleted || !old.EndedAt.Equal(t0.Add(time.Hour)) || old.EnergyWh != 1000 ||
		!near(sumEnergy(old), 1) {
		t.Errorf("superseded session = %+v, want COMPLETED at the new start with the 1000 Wh it showed", old)
	}
	if se := r.session(t, "2"); se.Status != core.SessionActive {
		t.Errorf("the new session is %s", se.Status)
	}
}

// The token and authorization_reference of a RESERVE_NOW travel with the
// reservation to the session that redeems it, with AuthMethod COMMAND.
// mod_sessions.asciidoc, authorization_reference: "When the eMSP provided an
// authorization_reference in either real-time authorization, StartSession or
// ReserveNow this field SHALL contain the same value"; auth_method: "...when
// the session was started with a reservation: ReserveNow: COMMAND".
func TestReservationHandsItsTokenAndReferenceToTheSession(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	r := newSessionRig(t, store)
	tok := emspToken
	pending, err := r.svc.BeginReservation(core.Reservation{
		ChargePointID: testCP, EVSEUID: "EVSE-1", IDTag: "TAG-A", ExpiresAt: t0.Add(time.Hour), Source: "ocpi",
		Token: &tok, AuthorizationReference: "auth-ref-R1",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := r.svc.ActivateReservation(pending.ID)

	// The reservation, with both, is in state.json: it must outlive a restart
	// before it is redeemed.
	if got := store.Get().Reservations; len(got) != 1 || got[0].AuthorizationReference != "auth-ref-R1" ||
		got[0].Token == nil || got[0].Token.ContractID != tok.ContractID {
		t.Fatalf("state.json reservations = %+v", got)
	}
	r2 := newSessionRig(t, store)
	if _, ok := r2.svc.ActiveReservation("EVSE-1"); !ok {
		t.Fatal("the reservation did not survive a restart")
	}

	r2.svc.StartTransaction(testCP, core.TransactionStart{ID: "5", ConnectorID: 1, IDTag: "tag-a", ReservationID: res.ID})
	se := r2.sessionOfTx(t, "5")
	if se.Token == nil || *se.Token != tok || se.AuthorizationReference != "auth-ref-R1" || se.AuthMethod != core.AuthCommand || !se.Shareable() {
		t.Errorf("session = %+v (token %+v), want the reservation's token, reference and COMMAND", se, se.Token)
	}
}

// A redeemed reservation without station-side reservationId (stations leave
// it out) still passes its token on: matched by EVSE and tag, as consumption is.
func TestReservationRedeemedWithoutAReservationIDStillCarries(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	tok := emspToken
	pending, _ := r.svc.BeginReservation(core.Reservation{
		ChargePointID: testCP, EVSEUID: "EVSE-1", IDTag: "TAG-A", ExpiresAt: t0.Add(time.Hour), Token: &tok, AuthorizationReference: "ref",
	})
	r.svc.ActivateReservation(pending.ID)
	r.start("5", 1, "TAG-A", 0)
	if se := r.sessionOfTx(t, "5"); se.AuthorizationReference != "ref" || se.Token == nil {
		t.Errorf("session = %+v", se)
	}
	// And one that started with another tag is not the reservation's.
	pending, _ = r.svc.BeginReservation(core.Reservation{
		ChargePointID: testCP, EVSEUID: "EVSE-2", IDTag: "TAG-A", ExpiresAt: t0.Add(time.Hour), Token: &tok, AuthorizationReference: "ref",
	})
	r.svc.ActivateReservation(pending.ID)
	r.start("6", 2, "OTHER", 0)
	if se := r.session(t, "6"); se.AuthorizationReference != "" || se.Token != nil {
		t.Errorf("a session for another tag took the reservation's token: %+v", se)
	}
}

// A START_SESSION's authorization is taken up by the StartTransaction it
// causes, matched by tag (case-insensitively) and EVSE, within its window,
// once.
func TestRemoteStartGrantReachesTheSessionItCauses(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.svc.GrantAuthorization(core.Authorization{
		IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand, Reference: "ref-S1", EVSEUID: "EVSE-2",
	}, core.TagGrantWindow)

	// Not for EVSE-1.
	r.start("1", 1, "TAG-A", 0)
	if se := r.session(t, "1"); se.Token != nil || se.AuthorizationReference != "" {
		t.Errorf("a start on another EVSE took the grant: %+v", se)
	}
	r.start("2", 2, "tag-a", 0)
	se := r.session(t, "2")
	if se.Token == nil || *se.Token != emspToken || se.AuthorizationReference != "ref-S1" || se.AuthMethod != core.AuthCommand {
		t.Errorf("session = %+v, want the grant's token, reference and COMMAND", se)
	}
	// Used once.
	r.svc.StopTransaction(testCP, "2", 0, "Local", t0)
	r.start("3", 2, "TAG-A", 0)
	if se := r.session(t, "3"); se.Token != nil {
		t.Errorf("the grant was used twice: %+v", se)
	}
}

func TestRemoteStartGrantExpires(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand}, core.TagGrantWindow)
	r.clk.Advance(core.TagGrantWindow + time.Second)
	r.start("1", 1, "TAG-A", 0)
	if se := r.session(t, "1"); se.Token != nil {
		t.Errorf("a session started after the window took the grant: %+v", se)
	}
}

// The last authorization_reference the eMSP gave is the one that counts
// (mod_sessions.asciidoc: "When different authorization_reference values have
// been given by the eMSP that are relevant to this Session, the last given
// value SHALL be used here"): a reservation's is replaced by that of the
// START_SESSION or real-time authorization that follows, and kept when that
// gave none. The last method counts too.
func TestTheLastAuthorizationReferenceWins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		grantRef   string
		wantRef    string
		wantMethod core.AuthMethod
	}{
		{"a later reference replaces", "ref-LATER", "ref-LATER", core.AuthRequest},
		{"no later reference keeps", "", "ref-R", core.AuthRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newSessionRig(t, statetest.New(t))
			tok := emspToken
			p, _ := r.svc.BeginReservation(core.Reservation{
				ChargePointID: testCP, EVSEUID: "EVSE-1", IDTag: "TAG-A", ExpiresAt: t0.Add(time.Hour),
				Token: &tok, AuthorizationReference: "ref-R",
			})
			r.svc.ActivateReservation(p.ID)
			r.svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Method: core.AuthRequest, Reference: tc.grantRef}, time.Minute)
			r.start("1", 1, "TAG-A", 0)
			se := r.sessionOfTx(t, "1")
			if se.AuthorizationReference != tc.wantRef || se.AuthMethod != tc.wantMethod || se.Token == nil || *se.Token != emspToken {
				t.Errorf("session = %+v (token %+v), want ref %q, method %s, and the reservation's token", se, se.Token, tc.wantRef, tc.wantMethod)
			}
		})
	}
}

// The TokenResolver is the seam for a store of the tokens the eMSP pushed: it
// names the token of a tag nobody vouched for, and says how it was authorised.
// A command's token wins over it.
func TestTokenResolverSuppliesTheTokenForATag(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.svc.SetTokenResolver(func(tag string) (core.CdrToken, core.AuthMethod, bool) {
		if tag == "TAG-W" {
			return core.CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "TAG-W", Type: "RFID", ContractID: "NL-ABC-W"}, core.AuthWhitelist, true
		}
		return core.CdrToken{}, "", false
	})
	r.start("1", 1, "TAG-W", 0)
	r.start("2", 2, "TAG-X", 0)
	if se := r.session(t, "1"); se.Token == nil || se.Token.ContractID != "NL-ABC-W" || se.AuthMethod != core.AuthWhitelist || !se.Shareable() {
		t.Errorf("resolved session = %+v", se)
	}
	if se := r.session(t, "2"); se.Token != nil {
		t.Errorf("an unknown tag got a token: %+v", se.Token)
	}

	r.svc.StopTransaction(testCP, "1", 0, "Local", t0)
	r.svc.GrantAuthorization(core.Authorization{
		IDTag: "TAG-W", Token: core.CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "TAG-W", Type: "APP_USER", ContractID: "NL-ABC-CMD"},
		Method: core.AuthCommand,
	}, time.Minute)
	r.start("3", 1, "TAG-W", 0)
	if se := r.session(t, "3"); se.Token.ContractID != "NL-ABC-CMD" || se.AuthMethod != core.AuthCommand {
		t.Errorf("a command's token lost to the resolver: %+v", se)
	}
}

// A token OCPI requires every field of is not valid without one, and one that
// is not a CiString is not valid either; its session is not shareable.
func TestSessionNeedsACompleteTokenToBeShared(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*core.CdrToken){
		"no contract_id":         func(t *core.CdrToken) { t.ContractID = "" },
		"no type":                func(t *core.CdrToken) { t.Type = "" },
		"no country_code":        func(t *core.CdrToken) { t.CountryCode = "" },
		"country_code too long":  func(t *core.CdrToken) { t.CountryCode = "NLD" },
		"party_id too long":      func(t *core.CdrToken) { t.PartyID = "ABCD" },
		"uid longer than 36":     func(t *core.CdrToken) { t.UID = "0123456789012345678901234567890123456" },
		"non-ASCII contract_id":  func(t *core.CdrToken) { t.ContractID = "NL-ÄBC" },
		"control char in the id": func(t *core.CdrToken) { t.ContractID = "NL\n" },
	} {
		tok := emspToken
		mod(&tok)
		if tok.Valid() {
			t.Errorf("%s: token %+v is valid", name, tok)
		}
	}
	if !emspToken.Valid() {
		t.Errorf("the complete token %+v is not valid", emspToken)
	}
}

// An EVSE that is not in config cannot be named by an OCPI session.
func TestSessionOnAnUnconfiguredEVSEIsNotShareable(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	r.svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand}, time.Minute)
	r.start("1", 9, "TAG-A", 0)
	if se := r.session(t, "1"); se.LocationID != "" || se.Shareable() {
		t.Errorf("session on connector 9 = %+v, want no location and not shareable", se)
	}
}

// Sessions are a history that survives a restart: the same session continues
// with the same id, periods, boundary and last_updated, and what the restart
// brings back adds up.
func TestSessionsSurviveARestart(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	r := newSessionRig(t, store)
	r.svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand, Reference: "ref"}, time.Minute)
	r.start("1", 1, "TAG-A", 1000)
	r.reading("1", 1, time.Minute, 2000)
	r.start("2", 2, "TAG-A", 0)
	r.svc.StopTransaction(testCP, "2", 500, "Local", t0.Add(time.Minute))
	before := map[string]core.Session{"1": r.session(t, "1"), "2": r.session(t, "2")}

	r2 := newSessionRig(t, store)
	for id, want := range before {
		got := r2.session(t, id)
		if got.Status != want.Status || got.EnergyWh != want.EnergyWh || !got.LastUpdated.Equal(want.LastUpdated) ||
			len(got.Periods) != len(want.Periods) || got.AuthorizationReference != want.AuthorizationReference ||
			(got.Token == nil) != (want.Token == nil) || !got.EndedAt.Equal(want.EndedAt) {
			t.Errorf("session %s after a restart = %+v, want %+v", id, got, want)
		}
	}
	// It carries on: the next reading closes a period from where the last one
	// ended.
	r2.clk.Advance(2 * time.Minute)
	r2.reading("1", 1, 0, 3500)
	se := r2.session(t, "1")
	if se.EnergyWh != 2500 || len(se.Periods) != 2 || !se.Periods[1].Start.Equal(t0.Add(time.Minute)) || !near(sumEnergy(se), 2.5) {
		t.Errorf("session after a restart and a reading = %+v", se)
	}
	if !se.LastUpdated.After(before["1"].LastUpdated) {
		t.Error("last_updated did not move on")
	}
	// The transaction ids stay unique, and so do the sessions'.
	if n := r2.svc.NextTransactionID(); n <= 0 {
		t.Errorf("next transaction id %d", n)
	}
}

// A transaction that is active in a state file from before sessions existed
// gets a session when core loads it, without a token (cpms did not keep one),
// and the file is written with it.
func TestActiveTransactionWithoutASessionGetsOne(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	if err := store.Update(func(st *state.State) error {
		st.Transactions = []state.Transaction{{
			ID: "8", ChargePointID: testCP, EVSEUID: "EVSE-1", ConnectorID: 1, IDTag: "TAG", MeterStart: 100, StartedAt: t0,
		}}
		st.NextTransactionID = 9
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := newSessionRig(t, store)
	se := r.session(t, "8")
	if se.Status != core.SessionActive || se.Token != nil || se.Shareable() || !se.StartedAt.Equal(t0) {
		t.Errorf("session = %+v", se)
	}
	if got := store.Get().Sessions; len(got) != 1 || got[0].ID != "8" {
		t.Errorf("state.json sessions = %+v", got)
	}
	// And a reading continues it.
	r.reading("8", 1, time.Minute, 600)
	if se := r.session(t, "8"); se.EnergyWh != 500 {
		t.Errorf("energy %d Wh, want 500", se.EnergyWh)
	}
}

// A session that is active in the file whose transaction is not is completed:
// its stop can no longer be matched.
func TestActiveSessionWithoutATransactionIsCompletedOnLoad(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	if err := store.Update(func(st *state.State) error {
		st.Sessions = []state.Session{{
			ID: "3", ChargePointID: testCP, TransactionID: "3", EVSEUID: "EVSE-1", ConnectorID: 1,
			Status: "ACTIVE", StartedAt: t0, LastUpdated: t0.Add(time.Minute), BoundaryAt: t0,
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := newSessionRig(t, store)
	se := r.session(t, "3")
	if se.Status != core.SessionCompleted || se.EndedAt.IsZero() || !se.LastUpdated.After(t0.Add(time.Minute)) {
		t.Errorf("session = %+v", se)
	}
}

// state.json holds every active session and only the newest
// MaxCompletedSessions completed ones, so it cannot grow without bound.
func TestCompletedSessionsAreCapped(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	r := newSessionRig(t, store)
	const total = core.MaxCompletedSessions + 15
	for i := 1; i <= total; i++ {
		id := strconv.Itoa(i)
		r.start(id, 1, "TAG", 0)
		r.clk.Advance(time.Second)
		r.svc.StopTransaction(testCP, id, 10, "Local", r.clk.Now())
	}
	r.start("active", 2, "TAG", 0) // an active one is never dropped

	all := r.svc.Sessions()
	if len(all) != core.MaxCompletedSessions+1 {
		t.Fatalf("%d sessions held, want %d completed and the active one", len(all), core.MaxCompletedSessions)
	}
	if _, ok := r.svc.Session("1"); ok {
		t.Error("the oldest completed session is still held")
	}
	if _, ok := r.svc.Session(strconv.Itoa(total)); !ok {
		t.Error("the newest completed session was dropped")
	}
	if _, ok := r.svc.Session("active"); !ok {
		t.Error("the active session was dropped")
	}
	if n := len(store.Get().Sessions); n != core.MaxCompletedSessions+1 {
		t.Errorf("state.json holds %d sessions", n)
	}
	// In order of last_updated, which is what the Sender interface pages by.
	for i := 1; i < len(all); i++ {
		if all[i].LastUpdated.Before(all[i-1].LastUpdated) {
			t.Fatalf("Sessions() is not ordered by last_updated at %d", i)
		}
	}
}

// A session never has more than MaxSessionPeriods periods; the energy past
// that lands in the final period, so the periods still add up.
func TestSessionPeriodsAreCapped(t *testing.T) {
	t.Parallel()
	// No state file: every reading would rewrite it, and this test sends
	// thousands.
	clk := clocktest.New(t0)
	svc := core.New(sessionConfig(), core.WithClock(clk.Now), core.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(svc.Close)
	r := &sessionRig{clk: clk, svc: svc}
	r.start("1", 1, "TAG", 0)
	for i := 1; i <= core.MaxSessionPeriods+10; i++ {
		r.reading("1", 1, time.Duration(i)*time.Second, i*10)
	}
	se := r.session(t, "1")
	if len(se.Periods) != core.MaxSessionPeriods || se.EnergyWh != core.MaxSessionPeriods*10 {
		t.Fatalf("%d periods, %d Wh; want %d and %d", len(se.Periods), se.EnergyWh, core.MaxSessionPeriods, core.MaxSessionPeriods*10)
	}
	r.svc.StopTransaction(testCP, "1", 99999, "Local", t0.Add(time.Hour))
	se = r.session(t, "1")
	if len(se.Periods) != core.MaxSessionPeriods+1 || se.EnergyWh != 99999 || !near(sumEnergy(se), se.KWh()) {
		t.Errorf("after the stop: %d periods, %d Wh, sum %v", len(se.Periods), se.EnergyWh, sumEnergy(se))
	}
}

// The session events: one when it starts, one per closed period, one when it
// completes, each carrying the session id.
func TestSessionEvents(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	events, cancel := r.svc.Subscribe("test")
	defer cancel()

	r.start("1", 1, "TAG", 0)
	r.reading("1", 1, time.Minute, 100)
	r.reading("1", 1, 2*time.Minute, 50) // ignored: below the last register
	r.svc.StopTransaction(testCP, "1", 200, "Local", t0.Add(3*time.Minute))

	var got []string
	for _, e := range collect(t, events) {
		if e.Kind == core.EventSessionUpdated {
			got = append(got, e.SessionID+":"+e.Detail)
		}
	}
	want := []string{"1:ACTIVE", "1:ACTIVE", "1:COMPLETED"}
	if len(got) != len(want) {
		t.Fatalf("session events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("session events = %v, want %v", got, want)
		}
	}
}

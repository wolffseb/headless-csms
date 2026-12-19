package commands_test

import (
	"context"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/control"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpp"
	"github.com/wolffseb/cli-cpms/internal/ocpp/csms"
	"github.com/wolffseb/cli-cpms/internal/ocpp/ocppj"
	"github.com/wolffseb/cli-cpms/internal/ocpp/v16"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// simStage is the stack with charger A being the simulator, dialled in over a
// real OCPP connection, so what the station is told and what it says back
// go through the 1.6 adapter and the handler. Charger B is not connected.
type simStage struct {
	*stage
	sim *simulator.Simulator
}

// newSimStage dials the simulator in with the given scenario, and with idTag
// as the tag a session started at the station uses.
func newSimStage(t *testing.T, scenario simulator.Scenario, idTag string, mods ...func(*simulator.Options)) *simStage {
	t.Helper()

	// Short call timeouts, so a silent station is quick to give up on.
	cfg := testConfig()
	for i := range cfg.Chargers {
		cfg.Chargers[i].CallTimeout = config.NewDuration(400 * time.Millisecond)
	}
	var server *csms.Server
	s := newStage(t, func(o *stageOptions) {
		o.cfg = cfg
		o.commander = func(t *testing.T, cfg *config.Config, svc *core.Service, log *slog.Logger) control.Commander {
			var err error
			server, err = csms.New(csms.Options{
				Bind:     "127.0.0.1:0",
				Core:     svc,
				Handlers: map[ocpp.Version]ocpp.Handler{ocpp.Version16: v16.NewHandler(cfg, svc, log)},
				NewChargePoint: func(conn *ocppj.Conn) (ocpp.ChargePoint, error) {
					return v16.NewChargePoint(conn, cfg), nil
				},
				CallTimeoutFor: func(string) time.Duration { return 400 * time.Millisecond },
				IdleTimeout:    30 * time.Second,
				Log:            log,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := server.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = server.Shutdown(ctx)
			})
			return server
		}
	})

	simOpts := simulator.Options{
		URL: "ws://" + server.Addr(), ID: cpA, Connectors: 3, IDTag: idTag, Scenario: scenario,
		SlowDelay: 3 * time.Second, Log: slog.New(slog.DiscardHandler),
	}
	for _, mod := range mods {
		mod(&simOpts)
	}
	sim, err := simulator.New(simOpts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		sim.Close()
		sim.Wait()
	})
	if err := sim.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	ss := &simStage{stage: s, sim: sim}
	eventually(t, "the simulator's EVSEs to be AVAILABLE", func() bool {
		st, _ := s.core.EVSEStatus("EVSE-A1")
		return st == core.StatusAvailable
	})
	return ss
}

// The headline flow against the simulator: RESERVE_NOW is accepted, the
// connector goes Reserved with the partner's token, and redeeming the
// reservation at the station with that token (not auth.default_id_tag) opens a
// transaction and consumes the reservation.
func TestReserveRedeemWithTheOCPITokenOnTheSimulator(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, tag)

	if got := s.post("RESERVE_NOW", s.reserveBody("r1", nil)); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	if res, _ := s.result("r1"); res != "ACCEPTED" {
		t.Fatalf("result = %s", res)
	}
	held, ok := s.core.ActiveReservation("EVSE-A1")
	if !ok || s.sim.ReservationID(1) != held.ID || s.sim.ConnectorStatus(1) != "Reserved" {
		t.Fatalf("the simulator holds reservation %d (%s), core %+v", s.sim.ReservationID(1), s.sim.ConnectorStatus(1), held)
	}

	if err := s.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatalf("starting a session with the reserved token: %v", err)
	}
	eventually(t, "a transaction on EVSE-A1", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	tx := s.core.ActiveTransactions("EVSE-A1")[0]
	if tx.IDTag != tag || tx.ReservationID != held.ID {
		t.Errorf("transaction = %+v, want tag %s redeeming reservation %d", tx, tag, held.ID)
	}
	if _, ok := s.core.ActiveReservation("EVSE-A1"); ok {
		t.Error("the reservation was not consumed")
	}
}

func TestReserveScenariosOnTheSimulator(t *testing.T) {
	t.Parallel()

	tests := []struct {
		scenario simulator.Scenario
		want     string
	}{
		{simulator.ScenarioRejectReserve, "REJECTED"},
		{simulator.ScenarioOccupied, "EVSE_OCCUPIED"},
		{simulator.ScenarioSlow, "TIMEOUT"},
	}
	for _, tc := range tests {
		t.Run(string(tc.scenario), func(t *testing.T) {
			t.Parallel()
			s := newSimStage(t, tc.scenario, tag)
			got := s.post("RESERVE_NOW", s.reserveBody("r1", nil))
			if got.result != "ACCEPTED" {
				t.Fatalf("answer = %+v: the command is accepted, and fails later", got)
			}
			if res, _ := s.result("r1"); res != tc.want {
				t.Fatalf("result = %s, want %s", res, tc.want)
			}
			// A silent station is asked to cancel, and that gets no answer
			// either; the reservation goes once it has given up on it.
			eventually(t, "no reservation to be left in core", func() bool {
				cp, _ := s.core.Snapshot().ChargePoint(cpA)
				return len(cp.Reservations) == 0
			})
			if _, ok := s.core.ReservationByOCPIID("RES-1"); ok {
				t.Error("the reservation can still be found")
			}
			if id := s.sim.ReservationID(1); id != 0 && tc.scenario != simulator.ScenarioSlow {
				t.Errorf("the simulator holds reservation %d", id)
			}
		})
	}
}

func TestUnlockOnTheSimulator(t *testing.T) {
	t.Parallel()

	for scenario, want := range map[simulator.Scenario]string{
		simulator.ScenarioNormal:      "ACCEPTED",
		simulator.ScenarioUnlockFails: "FAILED",
	} {
		t.Run(string(scenario), func(t *testing.T) {
			t.Parallel()
			s := newSimStage(t, scenario, tag)
			if got := s.post("UNLOCK_CONNECTOR", s.unlockBody("u1", nil)); got.result != "ACCEPTED" {
				t.Fatalf("answer = %+v", got)
			}
			if res, _ := s.result("u1"); res != want {
				t.Errorf("result = %s, want %s", res, want)
			}
		})
	}
}

// START_SESSION with a token that is not auth.default_id_tag: the station is
// sent RemoteStartTransaction with that tag, and its StartTransaction for it
// is accepted.
func TestStartSessionWithAnOCPITokenOnTheSimulator(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, "04A1B2C3D4")

	if got := s.post("START_SESSION", s.startBody("s1", nil)); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	if res, _ := s.result("s1"); res != "ACCEPTED" {
		t.Fatalf("result = %s", res)
	}
	eventually(t, "a transaction for the partner's token", func() bool {
		return len(s.core.ActiveTransactions("EVSE-A1")) == 1
	})
	if got := s.core.ActiveTransactions("EVSE-A1")[0].IDTag; got != tag {
		t.Errorf("transaction tag = %q, want %q", got, tag)
	}
	// The handler records the session in core before it returns the conf, so
	// the simulator may not have read the conf yet.
	eventually(t, "the simulator's session to be confirmed by the CSMS", func() bool {
		return s.sim.TransactionID(1) != 0
	})
}

// STOP_SESSION takes our transaction id, the one core and `cpms status` show.
func TestStopSessionOnTheSimulator(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, "04A1B2C3D4")

	if err := s.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a transaction", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	id := s.core.ActiveTransactions("EVSE-A1")[0].ID

	body := map[string]any{"response_url": s.emsp.url("p1"), "session_id": id}
	if got := s.post("STOP_SESSION", body); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	if res, _ := s.result("p1"); res != "ACCEPTED" {
		t.Fatalf("result = %s", res)
	}
	eventually(t, "the transaction to end", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 0 })

	body["session_id"] = strconv.Itoa(999)
	if got := s.post("STOP_SESSION", body); got.result != "UNKNOWN_SESSION" {
		t.Errorf("an unknown session: %+v", got)
	}
}

// CANCEL_RESERVATION that arrives while the RESERVE_NOW is still with the
// station (the simulator sits on every answer) is not lost: it is carried out
// once the reservation is active, so the partner's cancel is ACCEPTED, and
// neither core nor the station is left holding a reservation the partner
// cancelled.
func TestCancelReservationWhileTheReserveNowIsStillPending(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioSlow, tag, func(o *simulator.Options) { o.SlowDelay = 250 * time.Millisecond })

	if got := s.post("RESERVE_NOW", s.reserveBody("r1", nil)); got.result != "ACCEPTED" {
		t.Fatalf("RESERVE_NOW answer = %+v", got)
	}
	eventually(t, "the reservation to be recorded", func() bool {
		_, ok := s.core.ReservationByOCPIID("RES-1")
		return ok
	})
	if _, ok := s.core.ActiveReservation("EVSE-A1"); ok {
		t.Fatal("the reservation is already active: the station should still be thinking")
	}

	got := s.post("CANCEL_RESERVATION", map[string]any{"response_url": s.emsp.url("c1"), "reservation_id": "RES-1"})
	if got.result != "ACCEPTED" {
		t.Fatalf("CANCEL_RESERVATION answer = %+v", got)
	}
	// It may wait for the pending reserve and then cancel: two station calls
	// of 2 x 400 ms each, plus the slack, rounded up (a plain cancel says 6).
	if got.timeout != 7 {
		t.Errorf("timeout = %d, want 7", got.timeout)
	}
	if res, msg := s.result("c1"); res != "ACCEPTED" {
		t.Fatalf("cancel result = %s (%s), want ACCEPTED: the reservation was set up, then cancelled", res, msg)
	}
	if res, _ := s.result("r1"); res != "ACCEPTED" {
		t.Errorf("reserve result = %s, want ACCEPTED", res)
	}

	if cp, _ := s.core.Snapshot().ChargePoint(cpA); len(cp.Reservations) != 0 {
		t.Errorf("core still holds %+v after the partner cancelled", cp.Reservations)
	}
	eventually(t, "the simulator to drop the reservation", func() bool { return s.sim.ReservationID(1) == 0 })
	// The partner asked for the cancel itself, so it is not also told that the
	// CPO cancelled: its two results are the only ones.
	time.Sleep(150 * time.Millisecond)
	if n := s.emsp.all(); n != 2 {
		t.Errorf("the partner got %d CommandResults, want 2 (the reserve and the cancel)", n)
	}
}

// fullToken is the token of a command as OCPI defines it (mod_tokens.asciidoc,
// Token): the session that follows names it as its cdr_token.
func fullToken() map[string]any {
	return map[string]any{
		"country_code": "NL", "party_id": "ABC", "uid": tag, "type": "RFID", "contract_id": "NL-ABC-C00012345-X",
		"issuer": "Example eMSP", "valid": true, "whitelist": "ALWAYS", "last_updated": "2030-01-01T00:00:00Z",
	}
}

// mod_commands.asciidoc, StartSession: "authorization_reference ... Reference
// to the authorization given by the eMSP, when given, this reference will be
// provided in the relevant Session and/or CDR."
//
// The session the simulator's StartTransaction opens for the START_SESSION's
// tag on its EVSE carries the command's token as cdr_token, AuthMethod COMMAND
// ("Command like StartSession or ReserveNow used to start the Session"), and
// the authorization_reference.
func TestStartSessionHandsItsTokenAndReferenceToTheSession(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, "04A1B2C3D4")

	body := s.startBody("s1", map[string]any{"token": fullToken(), "authorization_reference": "ref-START-1"})
	if got := s.post("START_SESSION", body); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	eventually(t, "the session of the START_SESSION", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	id := s.core.ActiveTransactions("EVSE-A1")[0].ID

	se, ok := s.core.Session(id)
	if !ok {
		t.Fatalf("no session %q", id)
	}
	want := core.CdrToken{CountryCode: "NL", PartyID: "ABC", UID: tag, Type: "RFID", ContractID: "NL-ABC-C00012345-X"}
	if se.Token == nil || *se.Token != want || se.AuthorizationReference != "ref-START-1" ||
		se.AuthMethod != core.AuthCommand || se.EVSEUID != "EVSE-A1" || se.Status != core.SessionActive || !se.Shareable() {
		t.Errorf("session = %+v (token %+v), want token %+v, ref-START-1, COMMAND on EVSE-A1", se, se.Token, want)
	}
}

// A START_SESSION that carries no authorization_reference gives the session
// none (the field is optional), and a session the driver starts at the
// charger with the same tag afterwards does not get the command's token: the
// grant is used once.
func TestStartSessionWithoutAReferenceAndTheGrantIsUsedOnce(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, "04A1B2C3D4")

	if got := s.post("START_SESSION", s.startBody("s1", map[string]any{"token": fullToken()})); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	eventually(t, "the session", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	first := s.core.ActiveTransactions("EVSE-A1")[0].ID
	if se, _ := s.core.Session(first); se.Token == nil || se.AuthorizationReference != "" {
		t.Errorf("session = %+v, want the token and no reference", se)
	}

	if err := s.sim.StopTransaction(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the session to end", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 0 })
	if err := s.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second session", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	second := s.core.ActiveTransactions("EVSE-A1")[0].ID
	if se, _ := s.core.Session(second); se.Token != nil || se.AuthorizationReference != "" {
		t.Errorf("a later session took the command's grant: %+v", se)
	}
}

// RESERVE_NOW's token and authorization_reference are kept with the
// reservation, and the session that redeems it at the station carries them.
func TestReserveNowHandsItsTokenAndReferenceToTheRedeemingSession(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, tag)

	body := s.reserveBody("r1", map[string]any{"token": fullToken(), "authorization_reference": "ref-RESERVE-1"})
	if got := s.post("RESERVE_NOW", body); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	if res, _ := s.result("r1"); res != "ACCEPTED" {
		t.Fatalf("result = %s", res)
	}
	if err := s.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a transaction on EVSE-A1", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	se, ok := s.core.SessionOfTransaction(cpA, s.core.ActiveTransactions("EVSE-A1")[0].ID)
	if !ok || se.Token == nil || se.Token.ContractID != "NL-ABC-C00012345-X" || se.AuthorizationReference != "ref-RESERVE-1" ||
		se.AuthMethod != core.AuthCommand {
		t.Errorf("session = %+v (token %+v), want the reservation's token, ref-RESERVE-1 and COMMAND", se, se.Token)
	}
}

// STOP_SESSION's session_id is the Session.id cpms reports: with an OCPP 1.6
// station that is the transaction id, and a session that has completed is
// unknown to it.
func TestStopSessionTakesTheOCPISessionID(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, "04A1B2C3D4")
	if err := s.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a transaction", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	sessions := s.core.Sessions()
	if len(sessions) != 1 {
		t.Fatalf("sessions = %+v", sessions)
	}

	body := map[string]any{"response_url": s.emsp.url("p1"), "session_id": sessions[0].ID}
	if got := s.post("STOP_SESSION", body); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	eventually(t, "the session to complete", func() bool {
		se, _ := s.core.Session(sessions[0].ID)
		return se.Status == core.SessionCompleted
	})
	if got := s.post("STOP_SESSION", body); got.result != "UNKNOWN_SESSION" {
		t.Errorf("STOP_SESSION of a completed session: %+v, want UNKNOWN_SESSION", got)
	}
}

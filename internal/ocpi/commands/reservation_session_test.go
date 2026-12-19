package commands_test

import (
	"context"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// A RESERVE_NOW the station accepts is a Session with status RESERVATION
// (mod_commands.asciidoc, ReserveNow object: "A successful reservation will
// result in a new `Session` object being created by the CPO"). STOP_SESSION has
// nothing to stop in it, the reservation is ended with CANCEL_RESERVATION, which
// completes it (mod_sessions.asciidoc, Reservation: "When a reservation does not
// result in a charging session, the Session object `status` SHALL be set to:
// `COMPLETED`"); redeemed at the station, the Session goes on under its id and
// STOP_SESSION stops it.
func TestReserveNowMakesASessionThatStopSessionAndCancelTreatAsTheyShould(t *testing.T) {
	t.Parallel()
	s := newSimStage(t, simulator.ScenarioNormal, tag)

	body := s.reserveBody("r1", map[string]any{"token": fullToken(), "authorization_reference": "ref-RESERVE-9"})
	if got := s.post("RESERVE_NOW", body); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	if res, _ := s.result("r1"); res != "ACCEPTED" {
		t.Fatalf("result = %s", res)
	}
	se, ok := s.core.Session("RES-1")
	if !ok || se.Status != core.SessionReservation || se.AuthorizationReference != "ref-RESERVE-9" || se.AuthMethod != core.AuthCommand ||
		se.Token == nil || se.Token.UID != tag || se.EVSEUID != "EVSE-A1" || se.KWh() != 0 {
		t.Fatalf("session = %+v", se)
	}

	// Nothing is charging: STOP_SESSION is refused, with the way out.
	stop := map[string]any{"response_url": s.emsp.url("p1"), "session_id": "RES-1"}
	if got := s.post("STOP_SESSION", stop); got.result != "REJECTED" {
		t.Errorf("STOP_SESSION of a reservation: %+v, want REJECTED", got)
	}
	if se, _ := s.core.Session("RES-1"); se.Status != core.SessionReservation {
		t.Errorf("a refused STOP_SESSION changed the session: %+v", se)
	}

	// Redeemed at the station: the same session, ACTIVE, and STOP_SESSION with its id stops it.
	if err := s.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a transaction on EVSE-A1", func() bool { return len(s.core.ActiveTransactions("EVSE-A1")) == 1 })
	tx := s.core.ActiveTransactions("EVSE-A1")[0]
	se, _ = s.core.Session("RES-1")
	if se.Status != core.SessionActive || se.TransactionID != tx.ID || len(s.core.Sessions()) != 1 {
		t.Fatalf("after the redemption: %+v (%d sessions)", se, len(s.core.Sessions()))
	}
	if got := s.post("STOP_SESSION", stop); got.result != "ACCEPTED" {
		t.Fatalf("STOP_SESSION of the redeemed session: %+v", got)
	}
	eventually(t, "the session to complete", func() bool {
		se, _ := s.core.Session("RES-1")
		return se.Status == core.SessionCompleted
	})
	if got := s.post("STOP_SESSION", stop); got.result != "UNKNOWN_SESSION" {
		t.Errorf("STOP_SESSION of a completed session: %+v, want UNKNOWN_SESSION", got)
	}

	// A second reservation, cancelled by the partner: its session completes.
	body = s.reserveBody("r2", map[string]any{"token": fullToken(), "reservation_id": "RES-2"})
	if got := s.post("RESERVE_NOW", body); got.result != "ACCEPTED" {
		t.Fatalf("answer = %+v", got)
	}
	eventually(t, "the second reservation's session", func() bool {
		for _, x := range s.core.Sessions() {
			if x.Status == core.SessionReservation {
				return true
			}
		}
		return false
	})
	if got := s.post("CANCEL_RESERVATION", map[string]any{"response_url": s.emsp.url("c1"), "reservation_id": "RES-2"}); got.result != "ACCEPTED" {
		t.Fatalf("CANCEL_RESERVATION answer = %+v", got)
	}
	eventually(t, "the cancelled reservation's session to complete", func() bool {
		for _, x := range s.core.Sessions() {
			if x.ID != "RES-1" && x.Status == core.SessionCompleted && x.TransactionID == "" {
				return true
			}
		}
		return false
	})
}

package simulator

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	v16 "github.com/wolffseb/cli-cpms/internal/ocpp/v16"
)

// settleSim is a simulator that never connects, whose commands' side effects
// wait settle before they run: with a long settle a test holds the window
// between a command's answer and its StartTransaction open for as long as it
// likes, which is the window issue #92's race lives in.
func settleSim(t *testing.T, settle time.Duration) *Simulator {
	t.Helper()
	sim, err := New(Options{
		URL: "ws://127.0.0.1:1", ID: "ALP-HYC-001", Connectors: 1, IDTag: "TAG",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sim.settle = settle
	t.Cleanup(func() {
		sim.Close()
		sim.Wait()
	})
	return sim
}

func handleCmd[T any](t *testing.T, sim *Simulator, action string, payload any) T {
	t.Helper()
	raw, _ := json.Marshal(payload)
	conf, rpcErr := sim.HandleCall(context.Background(), "", action, raw)
	if rpcErr != nil {
		t.Fatalf("%s: %v", action, rpcErr)
	}
	return conf.(T)
}

func reserveReq(tag string) v16.ReserveNowReq {
	return v16.ReserveNowReq{
		ConnectorID: 1, IDTag: tag, ReservationID: 42,
		ExpiryDate: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
}

// Issue #92: a ReserveNow right after an accepted RemoteStartTransaction used
// to be accepted, and the station's own start then refused itself ("connector
// 1 is reserved for another idTag"). The connector that took the remote start
// is no longer free to reserve: Occupied, and nothing recorded.
func TestReserveNowAfterRemoteStartIsOccupied(t *testing.T) {
	t.Parallel()
	sim := settleSim(t, time.Hour) // the start has not run, and will not

	one := 1
	start := handleCmd[v16.RemoteStartTransactionConf](t, sim, v16.ActionRemoteStartTransaction,
		v16.RemoteStartTransactionReq{ConnectorID: &one, IDTag: "DRIVER"})
	if start.Status != v16.CmdAccepted {
		t.Fatalf("remote start = %s", start.Status)
	}

	for _, tag := range []string{"SOMEONE-ELSE", "DRIVER"} {
		got := handleCmd[v16.ReserveNowConf](t, sim, v16.ActionReserveNow, reserveReq(tag))
		if got.Status != v16.ReservationOccupied {
			t.Errorf("ReserveNow for %s = %s, want Occupied", tag, got.Status)
		}
	}
	if got := sim.ReservationID(1); got != 0 {
		t.Errorf("reservation = %d, want none recorded", got)
	}
	if got := sim.ConnectorStatus(1); got != v16.StatusAvailable {
		t.Errorf("connector 1 is %s, want it untouched", got)
	}
	// A second start is turned away in the same window.
	second := handleCmd[v16.RemoteStartTransactionConf](t, sim, v16.ActionRemoteStartTransaction,
		v16.RemoteStartTransactionReq{ConnectorID: &one, IDTag: "OTHER"})
	if second.Status != v16.CmdRejected {
		t.Errorf("second remote start = %s, want Rejected", second.Status)
	}
	// And a start with no connector named finds no free one.
	if _, ok := sim.firstFreeConnector(); ok {
		t.Error("firstFreeConnector found the connector that is about to start")
	}
}

// The claim of an accepted remote start ends when the start fails, so a
// connector whose start never got going is free again.
func TestFailedRemoteStartReleasesTheConnector(t *testing.T) {
	t.Parallel()
	sim := settleSim(t, time.Millisecond) // the start runs at once, and cannot reach a CSMS

	one := 1
	if got := handleCmd[v16.RemoteStartTransactionConf](t, sim, v16.ActionRemoteStartTransaction,
		v16.RemoteStartTransactionReq{ConnectorID: &one, IDTag: "DRIVER"}); got.Status != v16.CmdAccepted {
		t.Fatalf("remote start = %s", got.Status)
	}

	// The failed start leaves the connector Preparing, as it always did, so
	// a reservation is out; what matters is that it no longer counts as
	// starting, so another start is accepted.
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := handleCmd[v16.RemoteStartTransactionConf](t, sim, v16.ActionRemoteStartTransaction,
			v16.RemoteStartTransactionReq{ConnectorID: &one, IDTag: "DRIVER"})
		if got.Status == v16.CmdAccepted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote start = %s long after the first start failed, want Accepted", got.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

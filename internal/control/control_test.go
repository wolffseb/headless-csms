package control_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/control"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpp"
	"github.com/wolffseb/cli-cpms/internal/state"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

const (
	testCP  = "ALP-HYC-001"
	testTag = "04A1B2C3D4"
)

var t0 = time.Date(2026, 10, 6, 10, 0, 0, 0, time.UTC)

func testConfig() *config.Config {
	return &config.Config{
		Chargers: []config.Charger{{ID: testCP}},
		Auth:     config.Auth{DefaultIDTag: testTag},
		Location: config.Location{
			EVSEs: []config.EVSE{
				{UID: "EVSE-1", OCPPConnectorID: 1},
				{UID: "EVSE-2", OCPPConnectorID: 2},
			},
		},
	}
}

// fakeStation is an ocpp.ChargePoint that records what it was asked and
// answers what the test told it to.
type fakeStation struct {
	mu      sync.Mutex
	calls   []string
	reserve []ocpp.ReserveRequest
	starts  []ocpp.RemoteStartRequest
	stops   []string
	cancels []int
	// triggers are the EVSEs TriggerStatus was asked for, in order.
	triggers []string
	// profiles and clears are the smart-charging requests received.
	profiles []ocpp.ChargingProfile
	clears   []ocpp.ClearProfileRequest
	answer   map[string]ocpp.Result
	fail     map[string]error

	// cancelEntered, if set, receives when the first CancelReservation
	// arrives, which then waits for cancelGate to be closed.
	cancelEntered chan struct{}
	cancelGate    chan struct{}

	// reserveEntered and reserveGate do the same for the first ReserveNow.
	reserveEntered chan struct{}
	reserveGate    chan struct{}
}

func newFakeStation() *fakeStation {
	return &fakeStation{answer: map[string]ocpp.Result{}, fail: map[string]error{}}
}

func (f *fakeStation) respond(op string) (ocpp.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, op)
	if err := f.fail[op]; err != nil {
		return ocpp.Result{}, err
	}
	if res, ok := f.answer[op]; ok {
		return res, nil
	}
	if op == "unlock" {
		return ocpp.Result{Status: ocpp.CommandUnlocked, Raw: "Unlocked"}, nil
	}
	return ocpp.Result{Status: ocpp.CommandAccepted, Raw: "Accepted"}, nil
}

func (f *fakeStation) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeStation) ID() string            { return testCP }
func (f *fakeStation) Version() ocpp.Version { return ocpp.Version16 }

func (f *fakeStation) ReserveNow(_ context.Context, r ocpp.ReserveRequest) (ocpp.Result, error) {
	f.mu.Lock()
	f.reserve = append(f.reserve, r)
	entered, gate := f.reserveEntered, f.reserveGate
	f.reserveGate = nil // only the first reserve waits
	f.mu.Unlock()
	if gate != nil {
		entered <- struct{}{}
		<-gate
	}
	return f.respond("reserve")
}

func (f *fakeStation) CancelReservation(_ context.Context, id int) (ocpp.Result, error) {
	f.mu.Lock()
	f.cancels = append(f.cancels, id)
	entered, gate := f.cancelEntered, f.cancelGate
	f.cancelGate = nil // only the first cancel waits
	f.mu.Unlock()
	if gate != nil {
		entered <- struct{}{}
		<-gate
	}
	return f.respond("cancel")
}

func (f *fakeStation) RemoteStart(_ context.Context, r ocpp.RemoteStartRequest) (ocpp.Result, error) {
	f.mu.Lock()
	f.starts = append(f.starts, r)
	f.mu.Unlock()
	return f.respond("start")
}

func (f *fakeStation) RemoteStop(_ context.Context, id string) (ocpp.Result, error) {
	f.mu.Lock()
	f.stops = append(f.stops, id)
	f.mu.Unlock()
	return f.respond("stop")
}

func (f *fakeStation) UnlockConnector(context.Context, string) (ocpp.Result, error) {
	return f.respond("unlock")
}

func (f *fakeStation) TriggerStatus(_ context.Context, evseUID string) (ocpp.Result, error) {
	f.mu.Lock()
	f.triggers = append(f.triggers, evseUID)
	f.mu.Unlock()
	return f.respond("trigger")
}

func (f *fakeStation) Capabilities(context.Context) (ocpp.Capabilities, error) {
	return ocpp.Capabilities{Reservation: ocpp.SupportYes}, nil
}

func (f *fakeStation) SetChargingProfile(_ context.Context, p ocpp.ChargingProfile) (ocpp.Result, error) {
	f.mu.Lock()
	f.profiles = append(f.profiles, p)
	f.mu.Unlock()
	return f.respond("set-profile")
}

func (f *fakeStation) ClearChargingProfile(_ context.Context, r ocpp.ClearProfileRequest) (ocpp.Result, error) {
	f.mu.Lock()
	f.clears = append(f.clears, r)
	f.mu.Unlock()
	return f.respond("clear-profile")
}

func (f *fakeStation) GetCompositeSchedule(context.Context, string, time.Duration, *ocpp.RateUnit) (ocpp.CompositeSchedule, error) {
	res, err := f.respond("composite-schedule")
	return ocpp.CompositeSchedule{Status: res.Status, Raw: res.Raw}, err
}

func (f *fakeStation) Probe(context.Context) (ocpp.ProbeReport, error) {
	if _, err := f.respond("probe"); err != nil {
		return ocpp.ProbeReport{}, err
	}
	return ocpp.ProbeReport{Version: ocpp.Version16}, nil
}

func (f *fakeStation) ChangeConfiguration(_ context.Context, key, value string) (ocpp.Result, error) {
	return f.respond("config " + key + "=" + value)
}

// commands is a control.Commander over the fake, or over nothing at all.
type commands struct{ station *fakeStation }

func (c commands) Command(string) (ocpp.ChargePoint, error) {
	if c.station == nil {
		return nil, ocpp.ErrNotConnected
	}
	return c.station, nil
}

type rig struct {
	clk     *clocktest.Clock
	store   *statetest.Store
	core    *core.Service
	station *fakeStation
	ctl     *control.Service
	events  <-chan core.Event
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigOn(t, statetest.New(t))
}

// newRigOn starts the rig from what store already holds, as `cpms run` does
// from an existing state.json.
func newRigOn(t *testing.T, store *statetest.Store) *rig {
	t.Helper()

	clk := clocktest.New(t0)
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := testConfig()
	svc := core.New(cfg,
		core.WithClock(clk.Now),
		core.WithAfterFunc(func(d time.Duration, fn func()) core.Stopper { return clk.AfterFunc(d, fn) }),
		core.WithStore(store),
		core.WithLogger(discard),
	)
	t.Cleanup(svc.Close)
	events, cancel := svc.Subscribe("test")
	t.Cleanup(cancel)

	station := newFakeStation()
	ctl := control.New(control.Options{
		Core: svc, Commands: commands{station}, Config: cfg, Now: clk.Now, Log: discard,
	})
	return &rig{clk: clk, store: store, core: svc, station: station, ctl: ctl, events: events}
}

func (r *rig) reservations() []core.Reservation {
	snap, _ := r.core.Snapshot().ChargePoint(testCP)
	return snap.Reservations
}

// drain returns the events published so far. Core publishes synchronously
// from the calling goroutine, so after a control call returns they are all
// already buffered.
func drain(ch <-chan core.Event) []core.Event {
	var out []core.Event
	for {
		select {
		case e := <-ch:
			out = append(out, e)
		default:
			return out
		}
	}
}

// waitCancelled waits until the background cancel of an orphan has an answer,
// which is when core drops the cancelling record.
func (r *rig) waitCancelled(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(r.reservations()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the cancel never finished; reservations = %+v", r.reservations())
		}
		time.Sleep(time.Millisecond)
	}
}

func endedAs(events []core.Event) []string {
	var out []string
	for _, e := range events {
		if e.Kind == core.EventReservationEnded {
			out = append(out, e.Detail)
		}
	}
	return out
}

func TestReserveAccepted(t *testing.T) {
	t.Parallel()
	r := newRig(t)

	res, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1", Source: "cli"})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}

	// Defaults: the configured tag, fifteen minutes.
	sent := r.station.reserve[0]
	if sent.ReservationID != res.ID || sent.IDTag != testTag || !sent.ExpiresAt.Equal(t0.Add(15*time.Minute)) {
		t.Errorf("ReserveNow = %+v, want id %d, tag %s, expiry +15m", sent, res.ID, testTag)
	}
	if got := r.reservations(); len(got) != 1 || got[0].Status != core.ReservationActive {
		t.Fatalf("reservations = %+v, want one active", got)
	}
	if events := drain(r.events); len(events) != 1 || events[0].Kind != core.EventReservationCreated {
		t.Errorf("events = %+v, want one reservation_created", events)
	}
	if got := r.store.Get().Reservations; len(got) != 1 || got[0].ID != res.ID {
		t.Errorf("state.json reservations = %+v, want %d", got, res.ID)
	}
}

func TestReserveRefusedByTheStation(t *testing.T) {
	t.Parallel()

	for _, status := range []ocpp.CommandStatus{
		ocpp.CommandRejected, ocpp.CommandOccupied, ocpp.CommandFaulted, ocpp.CommandUnavailable,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.station.answer["reserve"] = ocpp.Result{Status: status, Raw: string(status)}

			_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})

			var refused *control.RefusedError
			if !errors.As(err, &refused) || refused.Status != status || refused.Op != control.OpReserve {
				t.Fatalf("err = %v, want a RefusedError with status %s", err, status)
			}
			if got := r.reservations(); len(got) != 0 {
				t.Errorf("core still holds %+v", got)
			}
			if got := r.store.Get().Reservations; len(got) != 0 {
				t.Errorf("state.json still holds %+v", got)
			}
			if got := endedAs(drain(r.events)); len(got) != 1 || got[0] != core.ReservationRejected {
				t.Errorf("ended = %v, want [rejected]", got)
			}
		})
	}
}

func TestReserveTimeoutLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.fail["reserve"] = ocpp.ErrTimeout

	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
	if !errors.Is(err, ocpp.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	// At most the cancelling record that keeps the EVSE occupied; never a
	// reservation we claim to hold.
	for _, got := range r.reservations() {
		if got.Status != core.ReservationCancelling {
			t.Errorf("a timed-out reservation is dangling: %+v", got)
		}
	}
	if got := endedAs(drain(r.events)); len(got) != 1 || got[0] != core.ReservationTimeout {
		t.Errorf("ended = %v, want [timeout]", got)
	}

	// And the EVSE is free for the next attempt, once the cancel is through.
	r.waitCancelled(t)
	delete(r.station.fail, "reserve")
	if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"}); err != nil {
		t.Errorf("retry after a timeout: %v", err)
	}
}

// A ReserveNow that timed out may still have reached the station. Without a
// cancel it would hold the EVSE until expiry and every new reservation would
// come back Occupied.
func TestReserveTimeoutCancelsAtTheStation(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.fail["reserve"] = ocpp.ErrTimeout

	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
	if !errors.Is(err, ocpp.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	r.waitCancelled(t) // the cancel runs in the background
	r.station.mu.Lock()
	defer r.station.mu.Unlock()
	if len(r.station.reserve) != 1 || len(r.station.cancels) != 1 ||
		r.station.cancels[0] != r.station.reserve[0].ReservationID {
		t.Errorf("reserve %+v, cancels %v; want one cancel of the reservation that was sent",
			r.station.reserve, r.station.cancels)
	}
}

// A dropped connection is a known gap: the cancel goes to the dead
// connection and cannot reach the station, which keeps the reservation until
// it expires. This only pins what cpms itself does: the original error comes
// back and the local record is freed. fakeStation records a cancel whatever
// its connection state is, so it says nothing about the station.
func TestReserveDroppedConnectionFreesTheEVSELocally(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.fail["reserve"] = ocpp.ErrNotConnected
	r.station.fail["cancel"] = ocpp.ErrNotConnected

	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
	if !errors.Is(err, ocpp.ErrNotConnected) {
		t.Fatalf("err = %v, want ErrNotConnected", err)
	}
	r.waitCancelled(t)
	if got := r.reservations(); len(got) != 0 {
		t.Errorf("reservations = %+v, want none", got)
	}
}

// While the cancel of an orphan is in flight the station may still hold it,
// so the EVSE stays blocked: a second ReserveNow sent now would be answered
// Occupied. The caller of the first Reserve does not wait for the cancel.
func TestEVSEStaysBlockedWhileTheOrphanIsCancelled(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.fail["reserve"] = ocpp.ErrTimeout
	r.station.cancelEntered = make(chan struct{}, 1)
	gate := make(chan struct{})
	r.station.cancelGate = gate

	// Reserve returns while the cancel is still blocked at the station.
	returned := make(chan error, 1)
	go func() {
		_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
		returned <- err
	}()
	select {
	case err := <-returned:
		if !errors.Is(err, ocpp.ErrTimeout) {
			t.Errorf("first Reserve: err = %v, want ErrTimeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reserve is waiting for the cancel of the orphan")
	}
	<-r.station.cancelEntered // the cancel is now blocked at the station

	// Status shows why the EVSE is blocked; it is not a reservation we hold.
	if got := r.reservations(); len(got) != 1 || got[0].Status != core.ReservationCancelling {
		t.Errorf("reservations during the cancel = %+v, want one cancelling", got)
	}
	if _, ok := r.core.ActiveReservation("EVSE-1"); ok {
		t.Error("a cancelling reservation counts as active")
	}
	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1", IDTag: "OTHER"})
	if !errors.Is(err, control.ErrAlreadyReserved) {
		t.Errorf("second Reserve during the cancel: err = %v, want ErrAlreadyReserved", err)
	}
	r.station.mu.Lock()
	reserves := len(r.station.reserve)
	r.station.mu.Unlock()
	if reserves != 1 {
		t.Errorf("station saw %d ReserveNow calls, want only the first", reserves)
	}

	close(gate)
	r.waitCancelled(t)
	delete(r.station.fail, "reserve")
	if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1", IDTag: "OTHER"}); err != nil {
		t.Errorf("Reserve after the cancel answered: %v", err)
	}
}

// A refusal means the station never held it: nothing to cancel.
func TestReserveRefusalDoesNotCancel(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.answer["reserve"] = ocpp.Result{Status: ocpp.CommandRejected, Raw: "Rejected"}

	if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"}); err == nil {
		t.Fatal("Reserve succeeded")
	}
	r.station.mu.Lock()
	defer r.station.mu.Unlock()
	if len(r.station.cancels) != 0 {
		t.Errorf("cancelled %v after a refusal", r.station.cancels)
	}
}

// A ReserveNow that was never sent (the station stayed busy with an earlier
// command for the whole queue timeout) cannot be held by the station, so no
// CancelReservation follows: it would be one more command for a station that
// is already busy, undoing nothing. The record ends at once, and the EVSE is
// free for the next attempt without waiting for a cancel.
func TestReserveNotSentDoesNotCancel(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.fail["reserve"] = ocpp.ErrNotSent

	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
	if !errors.Is(err, ocpp.ErrNotSent) {
		t.Fatalf("err = %v, want ErrNotSent", err)
	}
	// A cancel would run in the background; Close waits for it, so the check
	// below cannot pass just because it has not started yet.
	r.ctl.Close()

	r.station.mu.Lock()
	cancels := append([]int(nil), r.station.cancels...)
	r.station.mu.Unlock()
	if len(cancels) != 0 {
		t.Errorf("cancelled %v although the ReserveNow never went out", cancels)
	}
	if got := r.reservations(); len(got) != 0 {
		t.Errorf("reservations = %+v, want none: nothing is left to cancel", got)
	}
	if got := endedAs(drain(r.events)); len(got) != 1 || got[0] != core.ReservationFailed {
		t.Errorf("ended = %v, want [failed]", got)
	}
}

func TestSecondReservationIsRefusedLocally(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"}); err != nil {
		t.Fatal(err)
	}

	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1", IDTag: "OTHER"})
	if !errors.Is(err, control.ErrAlreadyReserved) {
		t.Fatalf("err = %v, want ErrAlreadyReserved", err)
	}
	if n := r.station.callCount(); n != 1 {
		t.Errorf("station saw %d calls, want only the first ReserveNow", n)
	}
}

func TestReserveSendsNothingIfItCannotBeRecorded(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.store.Fail(true)

	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
	if !errors.Is(err, statetest.ErrInjected) {
		t.Fatalf("err = %v, want the write failure", err)
	}
	if n := r.station.callCount(); n != 0 {
		t.Errorf("station saw %d calls, want none", n)
	}
	if got := r.reservations(); len(got) != 0 {
		t.Errorf("core holds %+v", got)
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()

	t.Run("accepted", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"}); err != nil {
			t.Fatal(err)
		}
		drain(r.events)

		if err := r.ctl.Cancel(context.Background(), "EVSE-1"); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if got := r.reservations(); len(got) != 0 {
			t.Errorf("reservation survived: %+v", got)
		}
		if got := endedAs(drain(r.events)); len(got) != 1 || got[0] != core.ReservationCancelled {
			t.Errorf("ended = %v, want [cancelled]", got)
		}
		if got := r.store.Get().Reservations; len(got) != 0 {
			t.Errorf("state.json still holds %+v", got)
		}
	})

	t.Run("nothing to cancel", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		if err := r.ctl.Cancel(context.Background(), "EVSE-1"); !errors.Is(err, control.ErrNoReservation) {
			t.Fatalf("err = %v, want ErrNoReservation", err)
		}
		if n := r.station.callCount(); n != 0 {
			t.Errorf("station saw %d calls, want none", n)
		}
	})

	t.Run("station rejects", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"}); err != nil {
			t.Fatal(err)
		}
		r.station.answer["cancel"] = ocpp.Result{Status: ocpp.CommandRejected, Raw: "Rejected"}

		var refused *control.RefusedError
		if err := r.ctl.Cancel(context.Background(), "EVSE-1"); !errors.As(err, &refused) {
			t.Fatalf("err = %v, want a RefusedError", err)
		}
		// The station does not hold it, so our record is stale and goes too.
		if got := r.reservations(); len(got) != 0 {
			t.Errorf("stale reservation kept: %+v", got)
		}
	})

	t.Run("timeout keeps the reservation", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"}); err != nil {
			t.Fatal(err)
		}
		r.station.fail["cancel"] = ocpp.ErrTimeout

		if err := r.ctl.Cancel(context.Background(), "EVSE-1"); !errors.Is(err, ocpp.ErrTimeout) {
			t.Fatalf("err = %v, want ErrTimeout", err)
		}
		// No answer means the station may still hold it.
		if got := r.reservations(); len(got) != 1 {
			t.Errorf("reservations = %+v, want it kept", got)
		}
	})
}

func TestStart(t *testing.T) {
	t.Parallel()
	r := newRig(t)

	if err := r.ctl.Start(context.Background(), "EVSE-2", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.core.SetRealTimeAuthorizer(func(context.Context, core.RealTimeRequest) (core.RealTimeAnswer, error) {
		return core.RealTimeAnswer{Allowed: true, Status: "ALLOWED"}, nil
	})
	if err := r.ctl.Start(context.Background(), "EVSE-1", "CARD-2"); err != nil {
		t.Fatalf("Start: %v", err)
	}

	first, second := r.station.starts[0], r.station.starts[1]
	if first.EVSEUID != "EVSE-2" || first.IDTag != testTag {
		t.Errorf("first RemoteStart = %+v, want EVSE-2 with the default tag", first)
	}
	if second.IDTag != "CARD-2" {
		t.Errorf("second RemoteStart tag = %q, want CARD-2", second.IDTag)
	}
	// Remote start ids are allocated from the persisted counter, for 1.6
	// too, so they never repeat.
	if first.RemoteStartID < 1 || second.RemoteStartID != first.RemoteStartID+1 {
		t.Errorf("remote start ids = %d, %d, want consecutive positive ids", first.RemoteStartID, second.RemoteStartID)
	}
	if got := r.store.Get().NextRemoteStartID; got != second.RemoteStartID+1 {
		t.Errorf("next_remote_start_id = %d, want %d", got, second.RemoteStartID+1)
	}

	r.station.answer["start"] = ocpp.Result{Status: ocpp.CommandRejected, Raw: "Rejected"}
	var refused *control.RefusedError
	if err := r.ctl.Start(context.Background(), "EVSE-1", ""); !errors.As(err, &refused) || refused.Op != control.OpStart {
		t.Errorf("err = %v, want a RefusedError for start", err)
	}
}

func TestStop(t *testing.T) {
	t.Parallel()

	t.Run("no active transaction", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		if err := r.ctl.Stop(context.Background(), "EVSE-1", ""); !errors.Is(err, control.ErrNoActiveTransaction) {
			t.Fatalf("err = %v, want ErrNoActiveTransaction", err)
		}
		if n := r.station.callCount(); n != 0 {
			t.Errorf("station saw %d calls, want none", n)
		}
	})

	t.Run("stops the running one", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.core.StartTransaction(testCP, core.TransactionStart{ID: "41", ConnectorID: 1, IDTag: testTag})

		if err := r.ctl.Stop(context.Background(), "EVSE-1", ""); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if len(r.station.stops) != 1 || r.station.stops[0] != "41" {
			t.Errorf("RemoteStop calls = %v, want [41]", r.station.stops)
		}
	})

	t.Run("refuses to guess between two", func(t *testing.T) {
		t.Parallel()
		r := newRigOn(t, twoActiveOnEVSE1(t))

		err := r.ctl.Stop(context.Background(), "EVSE-1", "")
		if err == nil {
			t.Fatal("Stop picked one of two active transactions")
		}
		if !strings.Contains(err.Error(), "(41, 42)") || !strings.Contains(err.Error(), "--tx") {
			t.Errorf("err = %v, want both ids and a pointer to --tx", err)
		}
		if n := r.station.callCount(); n != 0 {
			t.Errorf("station saw %d calls, want none", n)
		}
	})

	t.Run("stops the one named", func(t *testing.T) {
		t.Parallel()
		r := newRigOn(t, twoActiveOnEVSE1(t))

		if err := r.ctl.Stop(context.Background(), "EVSE-1", "41"); err != nil {
			t.Fatalf("Stop 41: %v", err)
		}
		if len(r.station.stops) != 1 || r.station.stops[0] != "41" {
			t.Errorf("RemoteStop calls = %v, want [41]", r.station.stops)
		}
	})

	t.Run("refuses a named one not active on the EVSE", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.core.StartTransaction(testCP, core.TransactionStart{ID: "41", ConnectorID: 1, IDTag: testTag})
		r.core.StartTransaction(testCP, core.TransactionStart{ID: "43", ConnectorID: 2, IDTag: testTag})

		// 43 runs, but on EVSE-2; 99 runs nowhere.
		for _, id := range []string{"43", "99"} {
			if err := r.ctl.Stop(context.Background(), "EVSE-1", id); !errors.Is(err, control.ErrNoActiveTransaction) {
				t.Errorf("Stop %s on EVSE-1: err = %v, want ErrNoActiveTransaction", id, err)
			}
		}
		if n := r.station.callCount(); n != 0 {
			t.Errorf("station saw %d calls, want none", n)
		}
	})
}

// twoActiveOnEVSE1 is a state.json from before #73, when a second
// StartTransaction on a connector left the first one active: 41 and 42 both
// run on EVSE-1. Core no longer gets there by itself.
func twoActiveOnEVSE1(t *testing.T) *statetest.Store {
	t.Helper()
	store := statetest.New(t)
	err := store.Update(func(st *state.State) error {
		for _, id := range []string{"41", "42"} {
			st.Transactions = append(st.Transactions, state.Transaction{
				ID: id, ChargePointID: testCP, EVSEUID: "EVSE-1", ConnectorID: 1,
				IDTag: testTag, StartedAt: t0,
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestUnlockAndTrigger(t *testing.T) {
	t.Parallel()
	r := newRig(t)

	if err := r.ctl.Unlock(context.Background(), "EVSE-1"); err != nil {
		t.Errorf("Unlock: %v", err)
	}
	r.station.answer["unlock"] = ocpp.Result{Status: ocpp.CommandUnlockFailed, Raw: "UnlockFailed"}
	var refused *control.RefusedError
	if err := r.ctl.Unlock(context.Background(), "EVSE-1"); !errors.As(err, &refused) ||
		refused.Status != ocpp.CommandUnlockFailed {
		t.Errorf("err = %v, want a RefusedError with UnlockFailed", err)
	}

	if err := r.ctl.TriggerStatus(context.Background(), "EVSE-1"); err != nil {
		t.Errorf("TriggerStatus: %v", err)
	}
}

func TestLocalRefusalsSendNothing(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	calls := map[string]func(*control.Service) error{
		"reserve": func(c *control.Service) error {
			_, err := c.Reserve(ctx, control.ReserveParams{EVSEUID: "NOPE"})
			return err
		},
		"cancel":  func(c *control.Service) error { return c.Cancel(ctx, "NOPE") },
		"start":   func(c *control.Service) error { return c.Start(ctx, "NOPE", "") },
		"stop":    func(c *control.Service) error { return c.Stop(ctx, "NOPE", "") },
		"unlock":  func(c *control.Service) error { return c.Unlock(ctx, "NOPE") },
		"trigger": func(c *control.Service) error { return c.TriggerStatus(ctx, "NOPE") },
	}
	for name, call := range calls {
		t.Run(name+" unknown EVSE", func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			if err := call(r.ctl); !errors.Is(err, ocpp.ErrUnknownEVSE) {
				t.Fatalf("err = %v, want ErrUnknownEVSE", err)
			}
			if n := r.station.callCount(); n != 0 {
				t.Errorf("station saw %d calls, want none", n)
			}
		})
	}

	t.Run("not connected", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		ctl := control.New(control.Options{Core: r.core, Commands: commands{}, Config: testConfig()})
		_, err := ctl.Reserve(ctx, control.ReserveParams{EVSEUID: "EVSE-1"})
		if !errors.Is(err, ocpp.ErrNotConnected) {
			t.Fatalf("err = %v, want ErrNotConnected", err)
		}
		if got := r.reservations(); len(got) != 0 {
			t.Errorf("core holds %+v", got)
		}
	})
}

func TestProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRig(t)

	report, err := r.ctl.Probe(ctx, "")
	if err != nil || report.Version != ocpp.Version16 {
		t.Fatalf("Probe = %+v, %v; want the station's report", report, err)
	}
	if events := drain(r.events); len(events) != 0 {
		t.Errorf("probing published %d events; it must change nothing", len(events))
	}

	r.station.fail["probe"] = ocpp.ErrTimeout
	if _, err := r.ctl.Probe(ctx, ""); !errors.Is(err, ocpp.ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", err)
	}

	ctl := control.New(control.Options{Core: r.core, Commands: commands{}, Config: testConfig()})
	if _, err := ctl.Probe(ctx, ""); !errors.Is(err, ocpp.ErrNotConnected) {
		t.Errorf("err = %v, want ErrNotConnected", err)
	}
}

// Shutdown must not leave an orphan's cancel half-sent into a closing
// connection: Close waits for it.
func TestCloseWaitsForTheOrphanCancel(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.fail["reserve"] = ocpp.ErrTimeout
	r.station.cancelEntered = make(chan struct{}, 1)
	gate := make(chan struct{})
	r.station.cancelGate = gate

	if _, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"}); !errors.Is(err, ocpp.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	<-r.station.cancelEntered

	closed := make(chan struct{})
	go func() {
		r.ctl.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while the cancel was still in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(gate)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the cancel answered")
	}
}

// After Close, a Reserve is refused before anything is recorded or sent, so
// no cancel can start that nobody waits for.
func TestReserveAfterCloseIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.station.fail["reserve"] = ocpp.ErrTimeout

	r.ctl.Close()
	r.ctl.Close() // twice is fine
	_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
	if !errors.Is(err, control.ErrShuttingDown) {
		t.Fatalf("err = %v, want ErrShuttingDown", err)
	}
	if n := r.station.callCount(); n != 0 {
		t.Errorf("station saw %d calls, want none", n)
	}
	if got := r.reservations(); len(got) != 0 {
		t.Errorf("reservations = %+v, want none", got)
	}
}

// Reserve and Close race: under -race this fails if a cancel can be added
// while Close is waiting.
func TestReserveRacesClose(t *testing.T) {
	t.Parallel()
	for range 50 {
		r := newRig(t)
		r.station.fail["reserve"] = ocpp.ErrTimeout
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := r.ctl.Reserve(context.Background(), control.ReserveParams{EVSEUID: "EVSE-1"})
			if err != nil && !errors.Is(err, ocpp.ErrTimeout) && !errors.Is(err, control.ErrShuttingDown) {
				t.Errorf("Reserve: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			r.ctl.Close()
		}()
		wg.Wait()
		r.ctl.Close()
		// Whatever Close let through has finished its cancel.
		if got := r.reservations(); len(got) != 0 {
			t.Fatalf("reservations after Close = %+v, want none", got)
		}
	}
}

func TestChangeConfiguration(t *testing.T) {
	t.Parallel()

	const key, value = "MeterValuesSampledData", "Energy.Active.Import.Register,Power.Active.Import"
	op := "config " + key + "=" + value

	for _, tt := range []struct {
		raw     string
		status  ocpp.CommandStatus
		refused bool
	}{
		{"Accepted", ocpp.CommandAccepted, false},
		{"RebootRequired", ocpp.CommandRebootRequired, false},
		{"Rejected", ocpp.CommandRejected, true},
		{"NotSupported", ocpp.CommandNotSupported, true},
		{"Maybe", ocpp.CommandUnknown, true},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.station.answer[op] = ocpp.Result{Status: tt.status, Raw: tt.raw}

			res, err := r.ctl.ChangeConfiguration(context.Background(), "", key, value)
			if r.station.callCount() != 1 {
				t.Fatalf("%d calls sent, want the one ChangeConfiguration", r.station.callCount())
			}
			if !tt.refused {
				if err != nil || res.Raw != tt.raw {
					t.Fatalf("= %+v, %v; want %s and no error", res, err, tt.raw)
				}
				return
			}
			var refused *control.RefusedError
			if !errors.As(err, &refused) || refused.Op != control.OpConfigSet ||
				refused.EVSEUID != key || refused.Raw != tt.raw {
				t.Fatalf("error = %v, want a config set refusal naming %s and %s", err, key, tt.raw)
			}
		})
	}
}

func TestChangeConfigurationNotConnected(t *testing.T) {
	t.Parallel()

	ctl := control.New(control.Options{Core: core.New(testConfig()), Commands: commands{}, Config: testConfig()})
	if _, err := ctl.ChangeConfiguration(context.Background(), "", "HeartbeatInterval", "60"); !errors.Is(err, ocpp.ErrNotConnected) {
		t.Fatalf("error = %v, want ErrNotConnected", err)
	}
}

// TestChangeConfigurationDoesNotLogTheValue: a key such as AuthorizationKey
// holds a credential, so the log has the key and the answer, never the value.
func TestChangeConfigurationDoesNotLogTheValue(t *testing.T) {
	t.Parallel()

	const key, value = "AuthorizationKey", "s3cr3t-basic-auth-password"
	station := newFakeStation()
	station.answer["config "+key+"="+value] = ocpp.Result{Status: ocpp.CommandAccepted, Raw: "Accepted"}
	var logged bytes.Buffer
	ctl := control.New(control.Options{
		Core: core.New(testConfig()), Commands: commands{station}, Config: testConfig(),
		Log: slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})

	if _, err := ctl.ChangeConfiguration(context.Background(), "", key, value); err != nil {
		t.Fatalf("ChangeConfiguration: %v", err)
	}
	if !strings.Contains(logged.String(), key) || !strings.Contains(logged.String(), "Accepted") {
		t.Errorf("log = %q, want the key and the status", logged.String())
	}
	if strings.Contains(logged.String(), value) {
		t.Errorf("log = %q, has the value", logged.String())
	}
}

// authorizer is a core.RealTimeAuthorizer that records what it was asked.
type authorizer struct {
	mu     sync.Mutex
	asked  []core.RealTimeRequest
	answer core.RealTimeAnswer
	err    error
}

func (a *authorizer) ask(_ context.Context, req core.RealTimeRequest) (core.RealTimeAnswer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, req)
	return a.answer, a.err
}

func (a *authorizer) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.asked)
}

// TestStartRefusesATagCpmsWouldRefuse is the first bullet of #92: `cpms start
// --tag <unknown>` was sent and reported accepted, and the station only
// refused later, at StartTransaction. Start asks core.AuthorizeTag, which is
// what the station's own request will be answered with, so a card the partner
// allows is not refused.
func TestStartRefusesATagCpmsWouldRefuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("an unknown tag with nobody to ask", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		err := r.ctl.Start(ctx, "EVSE-1", "NOBODY")
		if !errors.Is(err, control.ErrTagNotAccepted) {
			t.Fatalf("err = %v, want ErrTagNotAccepted", err)
		}
		if n := r.station.callCount(); n != 0 {
			t.Errorf("station saw %d calls, want none", n)
		}
		if got := r.store.Get().NextRemoteStartID; got > 1 {
			t.Errorf("next_remote_start_id = %d: an id was spent on a start that was not sent", got)
		}
	})

	t.Run("the partner is asked, and allows it", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		a := &authorizer{answer: core.RealTimeAnswer{Allowed: true, Status: "ALLOWED", Reference: "ref-1"}}
		r.core.SetRealTimeAuthorizer(a.ask)

		if err := r.ctl.Start(ctx, "EVSE-2", "PARTNER-CARD"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if len(a.asked) != 1 || a.asked[0].IDTag != "PARTNER-CARD" || len(a.asked[0].EVSEUIDs) != 1 || a.asked[0].EVSEUIDs[0] != "EVSE-2" {
			t.Errorf("the partner was asked %+v, want one request for PARTNER-CARD on EVSE-2", a.asked)
		}
		if len(r.station.starts) != 1 || r.station.starts[0].IDTag != "PARTNER-CARD" {
			t.Errorf("RemoteStart calls = %+v, want one for PARTNER-CARD", r.station.starts)
		}
		// The station's own request that follows is not asked about again.
		if ok, _ := r.core.AuthorizeTag(ctx, testCP, 2, "PARTNER-CARD"); !ok || a.count() != 1 {
			t.Errorf("the station's Authorize: ok = %v after %d partner calls, want accepted from the grant", ok, a.count())
		}
	})

	t.Run("the partner says no, or cannot be asked", func(t *testing.T) {
		t.Parallel()
		for name, a := range map[string]*authorizer{
			"not allowed": {answer: core.RealTimeAnswer{Status: "NOT_ALLOWED"}},
			"unreachable": {err: core.ErrRealTimeOffline},
			"no partner":  {err: core.ErrRealTimeUnavailable},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				r.core.SetRealTimeAuthorizer(a.ask)
				if err := r.ctl.Start(ctx, "EVSE-1", "PARTNER-CARD"); !errors.Is(err, control.ErrTagNotAccepted) {
					t.Fatalf("err = %v, want ErrTagNotAccepted", err)
				}
				if n := r.station.callCount(); n != 0 {
					t.Errorf("station saw %d calls, want none", n)
				}
			})
		}
	})

	t.Run("a configured tag and the default tag ask nobody", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		a := &authorizer{}
		r.core.SetRealTimeAuthorizer(a.ask)
		if err := r.ctl.Start(ctx, "EVSE-1", ""); err != nil {
			t.Fatalf("Start with the default tag: %v", err)
		}
		if err := r.ctl.Start(ctx, "EVSE-1", strings.ToLower(testTag)); err != nil {
			t.Fatalf("Start with the default tag in lower case: %v", err)
		}
		if a.count() != 0 {
			t.Errorf("the partner was asked %d times about a configured tag", a.count())
		}
	})

	t.Run("a reserved tag", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		if _, err := r.ctl.Reserve(ctx, control.ReserveParams{EVSEUID: "EVSE-1", IDTag: "RESERVED-1", Source: "cli"}); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if err := r.ctl.Start(ctx, "EVSE-1", "RESERVED-1"); err != nil {
			t.Fatalf("Start with the reserved tag: %v", err)
		}
	})
}

// TestStartForPartnerDoesNotCheckTheTag: mod_commands.asciidoc, StartSession
// object: "the CPO SHALL NOT check the validity of the Token provided before
// sending the request to the Charge Point". The eMSP authorized it.
func TestStartForPartnerDoesNotCheckTheTag(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a := &authorizer{answer: core.RealTimeAnswer{Status: "NOT_ALLOWED"}}
	r.core.SetRealTimeAuthorizer(a.ask)

	if err := r.ctl.StartForPartner(context.Background(), "EVSE-1", "EMSP-TOKEN"); err != nil {
		t.Fatalf("StartForPartner: %v", err)
	}
	if len(r.station.starts) != 1 || r.station.starts[0].IDTag != "EMSP-TOKEN" {
		t.Errorf("RemoteStart calls = %+v, want one for EMSP-TOKEN", r.station.starts)
	}
	if a.count() != 0 {
		t.Errorf("the partner was asked %d times about a token it sent itself", a.count())
	}
}

// TestStartRefusesABusyEVSE is the second bullet of #92: a start on an EVSE
// with a session was sent. Nothing is sent now, for the operator and the
// partner alike.
func TestStartRefusesABusyEVSE(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	calls := map[string]func(*control.Service) error{
		"Start":           func(c *control.Service) error { return c.Start(ctx, "EVSE-1", "") },
		"StartForPartner": func(c *control.Service) error { return c.StartForPartner(ctx, "EVSE-1", "EMSP-TOKEN") },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.core.Connected(testCP)
			r.core.SetConnectorStatus(testCP, 1, core.StatusCharging, "")
			r.core.StartTransaction(testCP, core.TransactionStart{ID: "41", ConnectorID: 1, IDTag: testTag})

			err := call(r.ctl)
			if !errors.Is(err, control.ErrEVSEBusy) || !strings.Contains(err.Error(), "41") {
				t.Fatalf("err = %v, want ErrEVSEBusy naming transaction 41", err)
			}
			if n := r.station.callCount(); n != 0 {
				t.Errorf("station saw %d calls, want none", n)
			}

			// The other EVSE is free.
			if name == "Start" {
				if err := r.ctl.Start(ctx, "EVSE-2", ""); err != nil {
					t.Errorf("Start on the free EVSE: %v", err)
				}
			}
		})
	}

	// A session core still holds while the station reports the connector
	// AVAILABLE is stale (the station restarted as new): the start is sent, and
	// the new transaction ends the old one (#73).
	t.Run("a stale session", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.core.Connected(testCP)
		r.core.StartTransaction(testCP, core.TransactionStart{ID: "41", ConnectorID: 1, IDTag: testTag})
		r.core.SetConnectorStatus(testCP, 1, core.StatusAvailable, "")

		if err := r.ctl.Start(ctx, "EVSE-1", ""); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if len(r.station.starts) != 1 {
			t.Errorf("RemoteStart calls = %d, want 1", len(r.station.starts))
		}
	})
}

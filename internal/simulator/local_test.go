package simulator_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	v16 "github.com/wolffseb/cli-cpms/internal/ocpp/v16"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// localRig is a simulator booted against a fake CSMS. The helper cuts the
// boot round off the wire, so a test sees only what a driver caused.
func localRig(t *testing.T, mutate ...func(*simulator.Options)) (*simulator.Simulator, *fakeCSMS) {
	t.Helper()
	f := newFakeCSMS(t, 0, 7)
	sim := startSim(t, f.url(), mutate...)
	return sim, f
}

// wire is what the station sent after its boot round (BootNotification and
// the three StatusNotifications), as action names.
func wire(f *fakeCSMS) []fakeCall {
	calls, _ := f.snapshot()
	after := afterBoot(calls, 1)
	if len(after) < 3 {
		return nil
	}
	return after[3:]
}

// statusOf is the connector status a StatusNotification call reported.
func statusOf(t *testing.T, c fakeCall) string {
	t.Helper()
	return decode[v16.StatusNotificationReq](t, c).Status
}

func waitWire(t *testing.T, f *fakeCSMS, n int) []fakeCall {
	t.Helper()
	waitFor(t, "the messages to reach the csms", func() bool { return len(wire(f)) >= n })
	return wire(f)
}

// OCPP 1.6 section 4.1 (Authorize) and section 4.8 (Start Transaction): the
// station asks whether the tag may charge, and only an Accepted answer leads
// to Preparing and StartTransaction.
func TestTapAuthorizesThenStarts(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)

	res, err := sim.Tap(context.Background(), 1, "CARD-1")
	if err != nil {
		t.Fatalf("Tap: %v", err)
	}
	want := simulator.StartResult{
		ConnectorID: 1, IDTag: "CARD-1", AuthorizeStatus: "Accepted",
		StartStatus: "Accepted", Started: true, TransactionID: 7,
	}
	if res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}

	w := waitWire(t, f, 4)
	if got := strings.Join(actions(w), ","); got != "Authorize,StatusNotification,StartTransaction,StatusNotification" {
		t.Fatalf("wire = %s", got)
	}
	if got := decode[v16.AuthorizeReq](t, w[0]).IDTag; got != "CARD-1" {
		t.Errorf("Authorize idTag = %q", got)
	}
	if got := statusOf(t, w[1]); got != v16.StatusPreparing {
		t.Errorf("status before the start = %s, want Preparing", got)
	}
	if got := decode[v16.StartTransactionReq](t, w[2]); got.IDTag != "CARD-1" || got.ConnectorID != 1 {
		t.Errorf("StartTransaction = %+v", got)
	}
	if got := statusOf(t, w[3]); got != v16.StatusCharging {
		t.Errorf("status after the start = %s, want Charging", got)
	}
	if got := sim.TransactionID(1); got != 7 {
		t.Errorf("TransactionID = %d, want 7", got)
	}
}

func TestTapUsesTheStationsOwnTagByDefault(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)

	res, err := sim.Tap(context.Background(), 2, "")
	if err != nil || res.IDTag != testTag || !res.Started {
		t.Fatalf("Tap = %+v, %v", res, err)
	}
	if got := decode[v16.AuthorizeReq](t, waitWire(t, f, 1)[0]).IDTag; got != testTag {
		t.Errorf("Authorize idTag = %q, want %q", got, testTag)
	}
}

func TestTapOfATagTheCSMSRefusesStartsNothing(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	f.mu.Lock()
	f.authorizeStatus = func(tag string) string {
		if tag == "GOOD" {
			return v16.AuthAccepted
		}
		return "Blocked"
	}
	f.mu.Unlock()

	res, err := sim.Tap(context.Background(), 1, "BAD")
	if err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if res.Started || res.AuthorizeStatus != "Blocked" || res.Refusal != simulator.RefusedNotAuthorized || res.TransactionID != 0 {
		t.Errorf("result = %+v, want Blocked and not started", res)
	}
	waitWire(t, f, 1)
	time.Sleep(50 * time.Millisecond)
	if got := strings.Join(actions(wire(f)), ","); got != "Authorize" {
		t.Errorf("wire = %s, want only the Authorize", got)
	}
	if got := sim.ConnectorStatus(1); got != v16.StatusAvailable {
		t.Errorf("connector 1 is %s, want Available", got)
	}

	// The refusal must not leave the connector claimed.
	res, err = sim.Tap(context.Background(), 1, "GOOD")
	if err != nil || !res.Started {
		t.Errorf("Tap after a refusal = %+v, %v", res, err)
	}
}

func TestTapWithoutAConnectionIsAnError(t *testing.T) {
	t.Parallel()
	sim := offlineSim(t)

	res, err := sim.Tap(context.Background(), 1, "CARD-1")
	if err == nil {
		t.Fatalf("Tap on an unconnected station succeeded: %+v", res)
	}
	if res.Started {
		t.Errorf("result says started: %+v", res)
	}
	if _, err := sim.Tap(context.Background(), 9, "CARD-1"); err == nil || !strings.Contains(err.Error(), "no connector 9") {
		t.Errorf("Tap on connector 9: err = %v", err)
	}
}

// A station with local pre-authorization off sends StartTransaction without
// asking first, which is how a CSMS gets one with an unknown tag.
func TestStartWithTagSendsNoAuthorize(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)

	res, err := sim.StartWithTag(context.Background(), 1, "CARD-1")
	if err != nil {
		t.Fatalf("StartWithTag: %v", err)
	}
	if !res.Started || res.AuthorizeStatus != "" || res.StartStatus != "Accepted" || res.TransactionID != 7 {
		t.Errorf("result = %+v", res)
	}
	w := waitWire(t, f, 3)
	if got := strings.Join(actions(w), ","); got != "StatusNotification,StartTransaction,StatusNotification" {
		t.Errorf("wire = %s, want no Authorize", got)
	}
}

// OCPP 1.6 section 3.5.4: a StartTransaction.conf that is not Accepted makes
// the station stop the transaction (StopTransactionOnInvalidId, default true),
// with reason DeAuthorized and the id the CSMS gave. Remote and local starts
// behave the same.
func TestRefusedStartIsStoppedAsDeAuthorized(t *testing.T) {
	for _, via := range []string{"StartWithTag", "Tap", "RemoteStart"} {
		t.Run(via, func(t *testing.T) {
			t.Parallel()
			sim, f := localRig(t)
			f.mu.Lock()
			f.startConf = func(int) v16.StartTransactionConf {
				return v16.StartTransactionConf{TransactionID: 9, IDTagInfo: v16.IDTagInfo{Status: "Blocked"}}
			}
			f.mu.Unlock()

			var res simulator.StartResult
			switch via {
			case "StartWithTag":
				res, _ = sim.StartWithTag(context.Background(), 1, "CARD-1")
			case "Tap":
				res, _ = sim.Tap(context.Background(), 1, "CARD-1")
			default:
				if got := remoteStartWith(t, sim, "CARD-1"); got != v16.CmdAccepted {
					t.Fatalf("remote start = %s", got)
				}
			}
			if via != "RemoteStart" {
				if res.Started || res.StartStatus != "Blocked" || res.Refusal != simulator.RefusedStart {
					t.Errorf("result = %+v, want a refused start", res)
				}
			}

			wantLen := 4 // Preparing, Start, Stop, Available
			if via == "Tap" {
				wantLen++ // Authorize
			}
			waitWire(t, f, wantLen)
			time.Sleep(50 * time.Millisecond) // nothing may follow the last status
			w := wire(f)
			names := actions(w)
			if len(names) != wantLen {
				t.Fatalf("wire = %v", names)
			}
			if via == "Tap" {
				w = w[1:]
			}
			if got := strings.Join(actions(w), ","); got != "StatusNotification,StartTransaction,StopTransaction,StatusNotification" {
				t.Fatalf("wire = %s", got)
			}
			stop := decode[v16.StopTransactionReq](t, w[2])
			if stop.TransactionID != 9 || stop.Reason != "DeAuthorized" {
				t.Errorf("stop = %+v, want transaction 9, DeAuthorized", stop)
			}
			if got := statusOf(t, w[3]); got != v16.StatusAvailable {
				t.Errorf("last status = %s, want Available", got)
			}
			if got := sim.TransactionID(1); got != 0 {
				t.Errorf("TransactionID = %d, want no session", got)
			}
		})
	}
}

// OCPP 1.6 section 5.13: a reserved connector refuses any other tag without
// asking the CSMS, and the reserved tag redeems the reservation.
func TestTapOnAReservedConnector(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	reserveFor(t, sim, "RESERVED")
	waitWire(t, f, 1) // the Reserved status

	res, err := sim.Tap(context.Background(), 1, "OTHER")
	if err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if res.Started || res.Refusal != simulator.RefusedReserved || res.AuthorizeStatus != "" {
		t.Errorf("foreign tag: %+v, want refused as reserved without Authorize", res)
	}
	if got := sim.ReservationID(1); got != 42 {
		t.Errorf("reservation = %d, want 42 kept", got)
	}
	if n := f.count(v16.ActionAuthorize); n != 0 {
		t.Errorf("%d Authorize sent for a tag the station refuses by itself", n)
	}

	// IdToken is a CiString (section 7.15).
	res, err = sim.Tap(context.Background(), 1, "reserved")
	if err != nil || !res.Started {
		t.Fatalf("reserved tag: %+v, %v", res, err)
	}
	calls, _ := f.snapshot()
	i := slices.IndexFunc(calls, func(c fakeCall) bool { return c.action == v16.ActionStartTransaction })
	if start := decode[v16.StartTransactionReq](t, calls[i]); start.ReservationID == nil || *start.ReservationID != 42 {
		t.Errorf("StartTransaction reservationId = %v, want 42", start.ReservationID)
	}
	if got := sim.ReservationID(1); got != 0 {
		t.Errorf("reservation = %d after it was redeemed", got)
	}
}

func TestTapOnAChargingConnectorIsBusy(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	if res, err := sim.Tap(context.Background(), 1, "CARD-1"); err != nil || !res.Started {
		t.Fatalf("first Tap: %+v, %v", res, err)
	}

	res, err := sim.Tap(context.Background(), 1, "CARD-2")
	if err != nil || res.Started || res.Refusal != simulator.RefusedBusy {
		t.Errorf("second Tap = %+v, %v, want busy", res, err)
	}
	if n := f.count(v16.ActionAuthorize); n != 1 {
		t.Errorf("%d Authorize sent, want 1", n)
	}
	if n := f.count(v16.ActionStartTransaction); n != 1 {
		t.Errorf("%d StartTransaction sent, want 1", n)
	}
	if got := sim.TransactionID(1); got != 7 {
		t.Errorf("TransactionID = %d, want the first session's 7", got)
	}
}

// While a start waits for its answer the connector is taken: a second card, a
// RemoteStartTransaction and a ReserveNow must all be turned away, and the one
// session must come out intact.
func TestStartInFlightClaimsTheConnector(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	gate := make(chan struct{})
	f.mu.Lock()
	f.startGate = gate
	f.mu.Unlock()

	type outcome struct {
		res simulator.StartResult
		err error
	}
	first := make(chan outcome, 1)
	go func() {
		res, err := sim.Tap(context.Background(), 1, "CARD-1")
		first <- outcome{res, err}
	}()
	waitFor(t, "the first start to be on the wire", func() bool { return f.count(v16.ActionStartTransaction) == 1 })

	if res, err := sim.StartWithTag(context.Background(), 1, "CARD-2"); err != nil || res.Refusal != simulator.RefusedBusy {
		t.Errorf("second start = %+v, %v, want busy", res, err)
	}
	if got := remoteStartWith(t, sim, "CARD-3"); got != v16.CmdRejected {
		t.Errorf("RemoteStartTransaction = %s, want Rejected", got)
	}
	reserve, _ := json.Marshal(v16.ReserveNowReq{ConnectorID: 1, IDTag: "CARD-4", ReservationID: 5,
		ExpiryDate: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	conf, rpcErr := sim.HandleCall(context.Background(), "", v16.ActionReserveNow, reserve)
	if rpcErr != nil || conf.(v16.ReserveNowConf).Status != v16.ReservationOccupied {
		t.Errorf("ReserveNow = %v, %v, want Occupied", conf, rpcErr)
	}

	close(gate)
	got := <-first
	if got.err != nil || !got.res.Started || got.res.TransactionID != 7 {
		t.Errorf("first start = %+v, %v", got.res, got.err)
	}
	if n := f.count(v16.ActionStartTransaction); n != 1 {
		t.Errorf("%d StartTransaction sent, want 1", n)
	}
}

// Issue #92: a RemoteStartTransaction on a connector that is already charging
// is Rejected, and when its tag would have been refused anyway the running
// session must not be dropped.
func TestRemoteStartOnAChargingConnectorIsRejected(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	f.mu.Lock()
	f.startConf = func(n int) v16.StartTransactionConf {
		if n == 1 {
			return v16.StartTransactionConf{TransactionID: 7, IDTagInfo: v16.IDTagInfo{Status: v16.AuthAccepted}}
		}
		return v16.StartTransactionConf{IDTagInfo: v16.IDTagInfo{Status: v16.AuthInvalid}}
	}
	f.mu.Unlock()

	if res, err := sim.StartWithTag(context.Background(), 1, "CARD-1"); err != nil || !res.Started {
		t.Fatalf("start: %+v, %v", res, err)
	}
	if got := remoteStartWith(t, sim, "UNKNOWN"); got != v16.CmdRejected {
		t.Errorf("RemoteStartTransaction on a charging connector = %s, want Rejected", got)
	}

	time.Sleep(150 * time.Millisecond) // a wrongly accepted start would run by now
	if n := f.count(v16.ActionStartTransaction); n != 1 {
		t.Errorf("%d StartTransaction sent, want 1", n)
	}
	if n := f.count(v16.ActionStopTransaction); n != 0 {
		t.Errorf("%d StopTransaction sent, the running session was dropped", n)
	}
	if got := sim.TransactionID(1); got != 7 {
		t.Errorf("TransactionID = %d, want the running session's 7", got)
	}
	if got := sim.ConnectorStatus(1); got != v16.StatusCharging {
		t.Errorf("connector 1 is %s, want Charging", got)
	}
}

// Two RemoteStartTransactions in a row, the second before the first has sent
// its StartTransaction: the second is Rejected, and the first session lives.
func TestSecondRemoteStartBeforeTheFirstRunsIsRejected(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	f.mu.Lock()
	f.startConf = func(n int) v16.StartTransactionConf {
		if n == 1 {
			return v16.StartTransactionConf{TransactionID: 7, IDTagInfo: v16.IDTagInfo{Status: v16.AuthAccepted}}
		}
		return v16.StartTransactionConf{IDTagInfo: v16.IDTagInfo{Status: v16.AuthInvalid}}
	}
	f.mu.Unlock()

	if got := remoteStartWith(t, sim, "CARD-1"); got != v16.CmdAccepted {
		t.Fatalf("first remote start = %s", got)
	}
	if got := remoteStartWith(t, sim, "UNKNOWN"); got != v16.CmdRejected {
		t.Errorf("second remote start = %s, want Rejected", got)
	}
	waitFor(t, "the first session to run", func() bool { return sim.TransactionID(1) == 7 })
	time.Sleep(100 * time.Millisecond)
	if n := f.count(v16.ActionStartTransaction); n != 1 {
		t.Errorf("%d StartTransaction sent, want 1", n)
	}
	if got := sim.TransactionID(1); got != 7 {
		t.Errorf("TransactionID = %d, want 7", got)
	}
}

// OCPP 1.6 section 4.10 (Stop Transaction): the card that started the session
// stops it without being checked again; another card is checked with
// Authorize, and a refusal leaves the session running.
func TestStopWithTag(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	f.mu.Lock()
	f.authorizeStatus = func(tag string) string {
		if tag == "STAFF" {
			return v16.AuthAccepted
		}
		return v16.AuthInvalid
	}
	f.mu.Unlock()
	ctx := context.Background()

	if res, err := sim.StopWithTag(ctx, 1, ""); err != nil || res.Stopped || res.Refusal != simulator.RefusedNoSession {
		t.Errorf("stop without a session = %+v, %v", res, err)
	}
	if res, err := sim.StartWithTag(ctx, 1, "CARD-1"); err != nil || !res.Started {
		t.Fatalf("start: %+v, %v", res, err)
	}

	res, err := sim.StopWithTag(ctx, 1, "SOMEONE")
	if err != nil || res.Stopped || res.Refusal != simulator.RefusedNotAuthorized || res.AuthorizeStatus != "Invalid" {
		t.Errorf("foreign card = %+v, %v, want refused", res, err)
	}
	if got := sim.TransactionID(1); got != 7 {
		t.Errorf("TransactionID = %d after a refused stop, want 7", got)
	}
	if n := f.count(v16.ActionStopTransaction); n != 0 {
		t.Errorf("%d StopTransaction sent after a refused card", n)
	}

	res, err = sim.StopWithTag(ctx, 1, "STAFF")
	if err != nil || !res.Stopped || res.AuthorizeStatus != "Accepted" || res.TransactionID != 7 || res.Reason != "Local" {
		t.Fatalf("staff card = %+v, %v", res, err)
	}
	calls, _ := f.snapshot()
	stop := decode[v16.StopTransactionReq](t, calls[slices.IndexFunc(calls, func(c fakeCall) bool { return c.action == v16.ActionStopTransaction })])
	if stop.TransactionID != 7 || stop.Reason != "Local" || stop.IDTag != "STAFF" {
		t.Errorf("StopTransaction = %+v", stop)
	}

	// The session's own tag, any case, needs no Authorize.
	if res, err := sim.StartWithTag(ctx, 1, "CARD-1"); err != nil || !res.Started {
		t.Fatalf("second start: %+v, %v", res, err)
	}
	before := f.count(v16.ActionAuthorize)
	res, err = sim.StopWithTag(ctx, 1, "card-1")
	if err != nil || !res.Stopped || res.AuthorizeStatus != "" {
		t.Errorf("own card = %+v, %v", res, err)
	}
	if n := f.count(v16.ActionAuthorize); n != before {
		t.Errorf("the session's own tag was checked again")
	}
}

func TestUnplugStopsWithEVDisconnected(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t)
	ctx := context.Background()

	if res, err := sim.Unplug(ctx, 1); err != nil || res.Stopped || res.Refusal != simulator.RefusedNoSession {
		t.Errorf("unplug without a session = %+v, %v", res, err)
	}
	if res, err := sim.Tap(ctx, 1, "CARD-1"); err != nil || !res.Started {
		t.Fatalf("tap: %+v, %v", res, err)
	}
	res, err := sim.Unplug(ctx, 1)
	if err != nil || !res.Stopped || res.TransactionID != 7 || res.Reason != "EVDisconnected" {
		t.Fatalf("unplug = %+v, %v", res, err)
	}

	calls, _ := f.snapshot()
	stop := decode[v16.StopTransactionReq](t, calls[slices.IndexFunc(calls, func(c fakeCall) bool { return c.action == v16.ActionStopTransaction })])
	if stop.Reason != "EVDisconnected" || stop.TransactionID != 7 || stop.IDTag != "" {
		t.Errorf("StopTransaction = %+v", stop)
	}
	if got := sim.ConnectorStatus(1); got != v16.StatusAvailable {
		t.Errorf("connector 1 is %s, want Available", got)
	}
	if got := sim.TransactionID(1); got != 0 {
		t.Errorf("TransactionID = %d, want none", got)
	}
}

// A session started at the station streams MeterValues exactly like a remote
// one: with the CSMS's transaction id, until it is stopped.
func TestLocallyStartedSessionStreamsMeterValues(t *testing.T) {
	t.Parallel()
	sim, f := localRig(t, func(o *simulator.Options) { o.MeterInterval = 10 * time.Millisecond })

	if res, err := sim.Tap(context.Background(), 1, "CARD-1"); err != nil || !res.Started {
		t.Fatalf("tap: %+v, %v", res, err)
	}
	waitFor(t, "two samples", func() bool { return f.count(v16.ActionMeterValues) >= 2 })

	calls, _ := f.snapshot()
	for _, c := range calls {
		if c.action != v16.ActionMeterValues {
			continue
		}
		req := decode[v16.MeterValuesReq](t, c)
		if req.TransactionID == nil || *req.TransactionID != 7 || req.ConnectorID != 1 {
			t.Errorf("sample = %+v, want connector 1, transaction 7", req)
		}
	}

	if _, err := sim.Unplug(context.Background(), 1); err != nil {
		t.Fatalf("unplug: %v", err)
	}
	n := f.count(v16.ActionMeterValues)
	time.Sleep(60 * time.Millisecond)
	if got := f.count(v16.ActionMeterValues); got != n {
		t.Errorf("%d samples after the stop", got-n)
	}
}

package simulator_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/goleak"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/core"
	v16 "github.com/wolffseb/cli-cpms/internal/ocpp/v16"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// energyOf pulls the energy register out of a MeterValues event's summary,
// which the 1.6 handler renders as "Energy.Active.Import.Register=123Wh ...".
func energyOf(t *testing.T, e core.Event) int {
	t.Helper()

	for _, part := range strings.Fields(e.Detail) {
		if v, ok := strings.CutPrefix(part, "Energy.Active.Import.Register="); ok {
			n, err := strconv.Atoi(strings.TrimSuffix(v, "Wh"))
			if err != nil {
				t.Fatalf("energy in %q: %v", e.Detail, err)
			}
			return n
		}
	}
	t.Fatalf("no energy register in %q", e.Detail)
	return 0
}

// nextMeterValues waits for the next MeterValues event, skipping the rest.
func nextMeterValues(t *testing.T, events <-chan core.Event) core.Event {
	t.Helper()

	timeout := time.After(3 * time.Second)
	for {
		select {
		case e := <-events:
			if e.Kind == core.EventMeterValues {
				return e
			}
		case <-timeout:
			t.Fatal("timed out waiting for MeterValues")
		}
	}
}

// noMeterValues fails if a MeterValues event arrives within d.
func noMeterValues(t *testing.T, events <-chan core.Event, d time.Duration) {
	t.Helper()

	timeout := time.After(d)
	for {
		select {
		case e := <-events:
			if e.Kind == core.EventMeterValues {
				t.Fatalf("unexpected MeterValues: %s", e.Detail)
			}
		case <-timeout:
			return
		}
	}
}

// TestMeterValuesStreamDuringATransaction drives the stream with the fake
// clock: one sample per interval, energy following power × time, nothing
// before the session or after it, and meterStop equal to the last sample.
func TestMeterValuesStreamDuringATransaction(t *testing.T) {
	t.Parallel()

	const interval = 10 * time.Second
	clk := clocktest.New(time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC))

	r := newRig(t, func(o *simulator.Options) {
		o.MeterInterval = interval
		o.Now = clk.Now
		o.AfterFunc = func(d time.Duration, fn func()) simulator.Stopper { return clk.AfterFunc(d, fn) }
	})
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })

	events, unsubscribe := r.core.Subscribe("test")
	defer unsubscribe()

	// No session, no stream.
	clk.Advance(3 * interval)
	if n := clk.Pending(); n != 0 {
		t.Fatalf("%d meter timers armed without a transaction", n)
	}
	noMeterValues(t, events, 100*time.Millisecond)

	if err := r.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatalf("start: %v", err)
	}

	// 50 kW for 10 s is 138.9 Wh a sample.
	last := 0
	for n := 1; n <= 3; n++ {
		waitFor(t, "the next meter timer", func() bool { return clk.Pending() == 1 })
		clk.Advance(interval)

		e := nextMeterValues(t, events)
		if e.EVSEUID != "EVSE-1" {
			t.Errorf("sample %d came from %s, want EVSE-1", n, e.EVSEUID)
		}
		for _, want := range []string{"Power.Active.Import=50000W", "Current.Import=125A", "SoC="} {
			if !strings.Contains(e.Detail, want) {
				t.Errorf("sample %d = %q, missing %s", n, e.Detail, want)
			}
		}
		energy := energyOf(t, e)
		if energy <= last {
			t.Errorf("sample %d: energy %d Wh did not increase from %d Wh", n, energy, last)
		}
		if want := n * 50_000 * 10 / 3600; energy < want-1 || energy > want+1 {
			t.Errorf("sample %d: energy %d Wh, want about %d Wh for 50 kW over %s", n, energy, want, time.Duration(n)*interval)
		}
		last = energy
	}

	if err := r.sim.StopTransaction(context.Background(), 1); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitFor(t, "the csms to close the transaction", func() bool {
		snap, _ := r.core.Snapshot().ChargePoint(testCP)
		return len(snap.Transactions) == 1 && !snap.Transactions[0].Active()
	})
	snap, _ := r.core.Snapshot().ChargePoint(testCP)
	if got := snap.Transactions[0].MeterStop; got != last {
		t.Errorf("meterStop = %d Wh, want the last streamed %d Wh", got, last)
	}

	// And the stream is gone with the session.
	waitFor(t, "the meter timer to be stopped", func() bool { return clk.Pending() == 0 })
	clk.Advance(3 * interval)
	noMeterValues(t, events, 100*time.Millisecond)
}

// TestNoMeterValuesByDefault keeps today's behaviour without --meter-interval:
// a session sends no MeterValues and still moves the meter by a flat kWh.
func TestNoMeterValuesByDefault(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })

	events, unsubscribe := r.core.Subscribe("test")
	defer unsubscribe()

	if err := r.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatalf("start: %v", err)
	}
	noMeterValues(t, events, 300*time.Millisecond)
	if err := r.sim.StopTransaction(context.Background(), 1); err != nil {
		t.Fatalf("stop: %v", err)
	}

	waitFor(t, "the csms to close the transaction", func() bool {
		snap, _ := r.core.Snapshot().ChargePoint(testCP)
		return len(snap.Transactions) == 1 && !snap.Transactions[0].Active()
	})
	snap, _ := r.core.Snapshot().ChargePoint(testCP)
	if tx := snap.Transactions[0]; tx.MeterStop-tx.MeterStart != 1000 {
		t.Errorf("session moved the meter %d → %d, want the flat 1000 Wh", tx.MeterStart, tx.MeterStop)
	}
}

// TestMeterValuesKeepFlowingWhenSlow combines the stream with the slow
// scenario: commands from the CSMS stall, the station's own messages do not.
func TestMeterValuesKeepFlowingWhenSlow(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(o *simulator.Options) {
		o.Scenario = simulator.ScenarioSlow
		o.SlowDelay = 3 * time.Second
		o.MeterInterval = 100 * time.Millisecond
	})
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })

	events, unsubscribe := r.core.Subscribe("test")
	defer unsubscribe()

	if err := r.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatalf("start: %v", err)
	}

	// A command the station sits on for longer than the 2s call timeout.
	stalled := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := r.conn(t).Call(ctx, v16.ActionUnlockConnector, v16.UnlockConnectorReq{ConnectorID: 1})
		stalled <- err
	}()

	last := 0
	for n := 1; n <= 5; n++ {
		energy := energyOf(t, nextMeterValues(t, events))
		if energy <= last {
			t.Errorf("sample %d: energy %d Wh did not increase from %d Wh", n, energy, last)
		}
		last = energy
	}
	select {
	case err := <-stalled:
		t.Fatalf("the slow command finished (%v) before the samples arrived; it should still be stalled", err)
	default:
	}
	if err := <-stalled; err == nil {
		t.Error("the stalled command should have timed out")
	}
}

func TestSilentStationStreamsNothing(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(o *simulator.Options) {
		o.Scenario = simulator.ScenarioSilent
		o.MeterInterval = 50 * time.Millisecond
	})
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })

	events, unsubscribe := r.core.Subscribe("test")
	defer unsubscribe()

	if err := r.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatalf("start: %v", err)
	}
	noMeterValues(t, events, 400*time.Millisecond)
}

// TestChangeConfigurationMeterValueSampleInterval turns streaming on in the
// middle of a session, reads the setting back, and turns it off again.
func TestChangeConfigurationMeterValueSampleInterval(t *testing.T) {
	t.Parallel()

	clk := clocktest.New(time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC))
	r := newRig(t, func(o *simulator.Options) {
		o.Now = clk.Now
		o.AfterFunc = func(d time.Duration, fn func()) simulator.Stopper { return clk.AfterFunc(d, fn) }
	})
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })

	events, unsubscribe := r.core.Subscribe("test")
	defer unsubscribe()

	if err := r.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatalf("start: %v", err)
	}

	change := func(value string) string {
		var conf v16.ChangeConfigurationConf
		r.call(t, v16.ActionChangeConfiguration,
			v16.ChangeConfigurationReq{Key: v16.KeyMeterValueSampleInterval, Value: value}, &conf)
		return conf.Status
	}

	if got := change("10"); got != v16.ConfigAccepted {
		t.Fatalf("set 10 = %q, want Accepted", got)
	}
	var get v16.GetConfigurationConf
	r.call(t, v16.ActionGetConfiguration,
		v16.GetConfigurationReq{Key: []string{v16.KeyMeterValueSampleInterval}}, &get)
	if got := configValue(get, v16.KeyMeterValueSampleInterval); got != "10" {
		t.Errorf("GetConfiguration reports %q, want 10", got)
	}

	// The session already running starts streaming.
	waitFor(t, "the meter timer", func() bool { return clk.Pending() == 1 })
	clk.Advance(10 * time.Second)
	if energy := energyOf(t, nextMeterValues(t, events)); energy != 50_000*10/3600 {
		t.Errorf("energy %d Wh, want %d", energy, 50_000*10/3600)
	}

	if got := change("0"); got != v16.ConfigAccepted {
		t.Fatalf("set 0 = %q, want Accepted", got)
	}
	// The stream ends at once, without sending.
	waitFor(t, "the stream to end", func() bool { return clk.Pending() == 0 })
	clk.Advance(10 * time.Second)
	noMeterValues(t, events, 100*time.Millisecond)

	if got := change("-5"); got != v16.ConfigRejected {
		t.Errorf("set -5 = %q, want Rejected", got)
	}
}

// TestMeterIntervalChangeIsEffectiveImmediately: Accepted means the change is
// effective immediately (OCPP 1.6 section 5.3). A stream parked on an hour
// timer must start sampling at the new interval, and stop at once on 0.
func TestMeterIntervalChangeIsEffectiveImmediately(t *testing.T) {
	t.Parallel()

	// armed is the delay of the most recent timer, so the test can tell the
	// re-armed timer from the old one before it advances the clock.
	var armed atomic.Int64
	clk := clocktest.New(time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC))
	r := newRig(t, func(o *simulator.Options) {
		o.MeterInterval = time.Hour
		o.Now = clk.Now
		o.AfterFunc = func(d time.Duration, fn func()) simulator.Stopper {
			armed.Store(int64(d))
			return clk.AfterFunc(d, fn)
		}
	})
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })

	events, unsubscribe := r.core.Subscribe("test")
	defer unsubscribe()

	if err := r.sim.StartTransaction(context.Background(), 1); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitFor(t, "the hourly meter timer", func() bool { return clk.Pending() == 1 })

	change := func(value string) {
		var conf v16.ChangeConfigurationConf
		r.call(t, v16.ActionChangeConfiguration,
			v16.ChangeConfigurationReq{Key: v16.KeyMeterValueSampleInterval, Value: value}, &conf)
		if conf.Status != v16.ConfigAccepted {
			t.Fatalf("set %s = %q, want Accepted", value, conf.Status)
		}
	}

	change("10")
	waitFor(t, "the timer to be re-armed at 10 s", func() bool { return armed.Load() == int64(10*time.Second) })
	clk.Advance(10 * time.Second)
	nextMeterValues(t, events)

	// Switching off ends the stream without waiting for the next tick.
	change("0")
	waitFor(t, "the stream to end", func() bool { return clk.Pending() == 0 })
	clk.Advance(time.Hour)
	noMeterValues(t, events, 100*time.Millisecond)
}

// TestHeartbeatIntervalChangeIsEffectiveImmediately: a CSMS that lowers the
// interval after boot must not wait out the old one.
func TestHeartbeatIntervalChangeIsEffectiveImmediately(t *testing.T) {
	t.Parallel()

	var armed atomic.Int64
	clk := clocktest.New(time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC))
	r := newRig(t, func(o *simulator.Options) {
		o.HeartbeatAfterFunc = func(d time.Duration, fn func()) simulator.Stopper {
			armed.Store(int64(d))
			return clk.AfterFunc(d, fn)
		}
	})
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })
	// The CSMS handed out 60 s at boot.
	waitFor(t, "the heartbeat timer", func() bool { return clk.Pending() == 1 })

	events, unsubscribe := r.core.Subscribe("test")
	defer unsubscribe()

	var conf v16.ChangeConfigurationConf
	r.call(t, v16.ActionChangeConfiguration,
		v16.ChangeConfigurationReq{Key: v16.KeyHeartbeatInterval, Value: "10"}, &conf)
	if conf.Status != v16.ConfigAccepted {
		t.Fatalf("status %q, want Accepted", conf.Status)
	}

	waitFor(t, "the timer to be re-armed at 10 s", func() bool { return armed.Load() == int64(10*time.Second) })
	clk.Advance(10 * time.Second)
	timeout := time.After(3 * time.Second)
	for {
		select {
		case e := <-events:
			if e.Kind == core.EventHeartbeat {
				return
			}
		case <-timeout:
			t.Fatal("no heartbeat 10 s after the interval was lowered from 60 s")
		}
	}
}

func TestChangeConfiguration(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(o *simulator.Options) {
		o.UnreportedKeys = []string{v16.KeyLocalPreAuthorize}
	})
	waitFor(t, "the station to come online", func() bool { return r.core.IsOnline(testCP) })

	tests := []struct {
		key, value, want string
		readBack         string
	}{
		{v16.KeyHeartbeatInterval, "300", v16.ConfigAccepted, "300"},
		{v16.KeyHeartbeatInterval, "0", v16.ConfigRejected, "300"},
		{v16.KeyHeartbeatInterval, "soon", v16.ConfigRejected, "300"},
		// Out of range is Rejected (OCPP 1.6 section 5.3), and must not
		// overflow time.Duration into a negative interval.
		{v16.KeyHeartbeatInterval, "86401", v16.ConfigRejected, "300"},
		{v16.KeyHeartbeatInterval, "10000000000", v16.ConfigRejected, "300"},
		{v16.KeyHeartbeatInterval, "9223372036854775807", v16.ConfigRejected, "300"},
		{v16.KeyHeartbeatInterval, "99999999999999999999", v16.ConfigRejected, "300"},
		{v16.KeyHeartbeatInterval, "-1", v16.ConfigRejected, "300"},
		{v16.KeyHeartbeatInterval, "86400", v16.ConfigAccepted, "86400"},
		{v16.KeyMeterValueSampleInterval, "86401", v16.ConfigRejected, "0"},
		{v16.KeyMeterValueSampleInterval, "10000000000", v16.ConfigRejected, "0"},
		{v16.KeyMeterValueSampleInterval, "9223372036854775807", v16.ConfigRejected, "0"},
		{v16.KeyMeterValueSampleInterval, "-1", v16.ConfigRejected, "0"},
		{v16.KeyMeterValueSampleInterval, "86400", v16.ConfigAccepted, "86400"},
		{v16.KeyConnectionTimeOut, "10000000000", v16.ConfigRejected, "60"},
		{v16.KeyConnectionTimeOut, "90", v16.ConfigAccepted, "90"},
		{v16.KeyAuthorizeRemoteTxRequests, "true", v16.ConfigAccepted, "true"},
		{v16.KeyAuthorizeRemoteTxRequests, "maybe", v16.ConfigRejected, "true"},
		{v16.KeyNumberOfConnectors, "4", v16.ConfigRejected, "2"},
		{v16.KeySupportedFeatureProfiles, "Core", v16.ConfigRejected, ""},
		// The stream sends what it sends; the key only describes it.
		{v16.KeyMeterValuesSampledData, "Energy.Active.Import.Register", v16.ConfigRejected,
			"Energy.Active.Import.Register,Power.Active.Import,Current.Import,SoC"},
		{v16.KeyChargeProfileMaxStackLevel, "4", v16.ConfigRejected, "8"},
		// A key the station does not report is one it does not know.
		{v16.KeyLocalPreAuthorize, "true", v16.ConfigNotSupported, ""},
		{"NoSuchKey", "1", v16.ConfigNotSupported, ""},
	}
	for _, tt := range tests {
		var conf v16.ChangeConfigurationConf
		r.call(t, v16.ActionChangeConfiguration, v16.ChangeConfigurationReq{Key: tt.key, Value: tt.value}, &conf)
		if conf.Status != tt.want {
			t.Errorf("%s=%s: status %q, want %q", tt.key, tt.value, conf.Status, tt.want)
		}
		if tt.readBack == "" {
			continue
		}
		var get v16.GetConfigurationConf
		r.call(t, v16.ActionGetConfiguration, v16.GetConfigurationReq{Key: []string{tt.key}}, &get)
		if got := configValue(get, tt.key); got != tt.readBack {
			t.Errorf("after %s=%s: reads back %q, want %q", tt.key, tt.value, got, tt.readBack)
		}
	}
}

// fakeCSMS is a bare OCPP-J server that answers every CALL after a delay and
// records what it was sent. It exists to see the wire as the station drives
// it, which a real CSMS hides: whether two CALLs were ever outstanding at
// once, in what order they came, and the transactionId on each sample.
type fakeCSMS struct {
	t      *testing.T
	server *httptest.Server
	delay  time.Duration
	txID   int
	// bootStatus, when set, answers the nth BootNotification (from 1)
	// instead of Accepted.
	bootStatus func(n int) string
	// respond, when set, can answer the nth CALL of an action (from 1)
	// with a CALLERROR of the given code, or drop the connection instead of
	// answering it.
	respond func(action string, n int) (code string, drop bool)
	// startConf, when set, answers the nth StartTransaction (from 1) with
	// the returned conf instead of the next id and Accepted.
	startConf func(n int) v16.StartTransactionConf
	// authorizeStatus, when set, is the idTagInfo status an Authorize for the
	// given tag is answered with; the default is Accepted.
	authorizeStatus func(idTag string) string
	// startGate, when set, holds back the answer to every StartTransaction
	// until it is closed.
	startGate chan struct{}

	mu          sync.Mutex
	boots       int
	seen        map[string]int
	outstanding int
	overlaps    int
	calls       []fakeCall
	conn        *websocket.Conn
}

type fakeCall struct {
	action  string
	payload json.RawMessage
}

func newFakeCSMS(t *testing.T, delay time.Duration, txID int) *fakeCSMS {
	t.Helper()

	f := &fakeCSMS{t: t, delay: delay, txID: txID}
	upgrader := websocket.Upgrader{Subprotocols: []string{"ocpp1.6"}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conn = ws
		f.mu.Unlock()
		f.serve(ws)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeCSMS) url() string { return "ws" + strings.TrimPrefix(f.server.URL, "http") }

func (f *fakeCSMS) serve(ws *websocket.Conn) {
	defer func() { _ = ws.Close() }()

	var (
		writeMu sync.Mutex
		replies sync.WaitGroup
	)
	defer replies.Wait()

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var frame []json.RawMessage
		if err := json.Unmarshal(data, &frame); err != nil || len(frame) != 4 {
			f.t.Errorf("unexpected frame %s", data)
			continue
		}
		var id, action string
		_ = json.Unmarshal(frame[1], &id)
		_ = json.Unmarshal(frame[2], &action)

		f.mu.Lock()
		if f.outstanding > 0 {
			f.overlaps++
		}
		f.outstanding++
		f.calls = append(f.calls, fakeCall{action: action, payload: frame[3]})
		if f.seen == nil {
			f.seen = map[string]int{}
		}
		f.seen[action]++
		n := f.seen[action]
		var code string
		var drop bool
		if f.respond != nil {
			code, drop = f.respond(action, n)
		}
		f.mu.Unlock()

		if drop {
			f.mu.Lock()
			f.outstanding--
			f.mu.Unlock()
			_ = ws.Close()
			return
		}

		var result any = struct{}{}
		switch action {
		case v16.ActionBootNotification:
			f.mu.Lock()
			f.boots++
			status := "Accepted"
			if f.bootStatus != nil {
				status = f.bootStatus(f.boots)
			}
			f.mu.Unlock()
			result = v16.BootNotificationConf{Status: status, Interval: 60, CurrentTime: time.Now().UTC().Format(time.RFC3339)}
		case v16.ActionAuthorize:
			var req v16.AuthorizeReq
			_ = json.Unmarshal(frame[3], &req)
			status := v16.AuthAccepted
			f.mu.Lock()
			if f.authorizeStatus != nil {
				status = f.authorizeStatus(req.IDTag)
			}
			f.mu.Unlock()
			result = v16.AuthorizeConf{IDTagInfo: v16.IDTagInfo{Status: status}}
		case v16.ActionStartTransaction:
			// Each session gets its own id, counting up from txID.
			conf := v16.StartTransactionConf{TransactionID: f.txID + n - 1, IDTagInfo: v16.IDTagInfo{Status: v16.AuthAccepted}}
			f.mu.Lock()
			if f.startConf != nil {
				conf = f.startConf(n)
			}
			f.mu.Unlock()
			result = conf
		}

		var gate chan struct{}
		if action == v16.ActionStartTransaction {
			f.mu.Lock()
			gate = f.startGate
			f.mu.Unlock()
		}
		replies.Add(1)
		go func() {
			defer replies.Done()
			if gate != nil {
				<-gate
			}
			time.Sleep(f.delay)
			out, _ := json.Marshal([]any{3, id, result})
			if code != "" {
				out, _ = json.Marshal([]any{4, id, code, "fake", struct{}{}})
			}

			// The CALL stops being outstanding when the answer is on its way,
			// which is the moment the station may send its next one.
			f.mu.Lock()
			f.outstanding--
			f.mu.Unlock()
			writeMu.Lock()
			_ = ws.WriteMessage(websocket.TextMessage, out)
			writeMu.Unlock()
		}()
	}
}

func (f *fakeCSMS) snapshot() (calls []fakeCall, overlaps int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...), f.overlaps
}

func (f *fakeCSMS) count(action string) int {
	calls, _ := f.snapshot()
	n := 0
	for _, c := range calls {
		if c.action == action {
			n++
		}
	}
	return n
}

// TestMeterValuesShareTheCallSlot is not parallel: goleak compares against
// the goroutines running when it starts, which parallel tests would disturb.
//
// It streams fast, against a CSMS that answers slowly, while status reports
// are sent from another goroutine: every CALL must still wait for the one
// before it, every sample must carry the CSMS's transactionId, none may follow
// the StopTransaction, and meterStop must equal the last sample.
func TestMeterValuesShareTheCallSlot(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	const txID = 4711
	f := newFakeCSMS(t, 20*time.Millisecond, txID)

	sim, err := simulator.New(simulator.Options{
		URL: f.url(), ID: testCP, Connectors: 2, IDTag: testTag, Log: discard(),
		MeterInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		sim.Close()
		sim.Wait()
	}()
	if err := sim.Connect(ctx); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := sim.StartTransaction(ctx, 1); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := sim.TransactionID(1); got != txID {
		t.Fatalf("simulator transaction = %d, want the CSMS's %d", got, txID)
	}

	// Status reports on the other connector, racing the stream. They keep
	// going through the stop, so that a sample is usually queued for the
	// slot at the moment StopTransaction takes it.
	var reporters sync.WaitGroup
	quit := make(chan struct{})
	reporters.Add(1)
	go func() {
		defer reporters.Done()
		for {
			select {
			case <-quit:
				return
			default:
			}
			_ = sim.SetConnectorStatus(ctx, 2, v16.StatusAvailable)
		}
	}()

	waitFor(t, "a few samples", func() bool { return f.count(v16.ActionMeterValues) >= 5 })
	err = sim.StopTransaction(ctx, 1)
	close(quit)
	reporters.Wait()
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	// Long enough for a leftover tick to show up if the stream survived.
	time.Sleep(100 * time.Millisecond)

	calls, overlaps := f.snapshot()
	if overlaps > 0 {
		t.Errorf("%d CALLs were sent while another was still unanswered", overlaps)
	}

	lastEnergy, stopped := -1, false
	for _, c := range calls {
		switch c.action {
		case v16.ActionMeterValues:
			if stopped {
				t.Error("MeterValues sent after StopTransaction")
			}
			var req v16.MeterValuesReq
			if err := json.Unmarshal(c.payload, &req); err != nil {
				t.Fatalf("decoding MeterValues: %v", err)
			}
			if req.ConnectorID != 1 || req.TransactionID == nil || *req.TransactionID != txID {
				t.Errorf("sample for connector %d, transaction %v; want 1, %d", req.ConnectorID, req.TransactionID, txID)
			}
			for _, sv := range req.MeterValue[0].SampledValue {
				if sv.Measurand == "Energy.Active.Import.Register" {
					lastEnergy, _ = strconv.Atoi(sv.Value)
				}
			}
		case v16.ActionStopTransaction:
			stopped = true
			var req v16.StopTransactionReq
			if err := json.Unmarshal(c.payload, &req); err != nil {
				t.Fatalf("decoding StopTransaction: %v", err)
			}
			if req.TransactionID != txID {
				t.Errorf("stopped transaction %d, want %d", req.TransactionID, txID)
			}
			if req.MeterStop != lastEnergy {
				t.Errorf("meterStop = %d, want the last streamed %d", req.MeterStop, lastEnergy)
			}
		}
	}
	if !stopped {
		t.Error("no StopTransaction was sent")
	}
}

// TestMeterStreamEndsOnDisconnect drops the connection mid-session: the stream
// must stop and leave no goroutine behind. Not parallel, for goleak.
func TestMeterStreamEndsOnDisconnect(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	f := newFakeCSMS(t, 0, 7)
	sim, err := simulator.New(simulator.Options{
		URL: f.url(), ID: testCP, IDTag: testTag, Log: discard(),
		MeterInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sim.Connect(ctx); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := sim.StartTransaction(ctx, 1); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitFor(t, "the stream to start", func() bool { return f.count(v16.ActionMeterValues) >= 2 })

	f.mu.Lock()
	_ = f.conn.Close()
	f.mu.Unlock()

	select {
	case <-sim.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the simulator did not notice the disconnect")
	}
	waited := make(chan struct{})
	go func() { sim.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatal("a simulator goroutine outlived the connection")
	}
}

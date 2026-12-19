package core_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
)

const testCP = "ALP-HYC-001"

func testConfig() *config.Config {
	return &config.Config{
		Chargers: []config.Charger{{ID: testCP}},
		Location: config.Location{
			ID: "SITE-01",
			EVSEs: []config.EVSE{
				{UID: "EVSE-1", OCPPConnectorID: 1},
				{UID: "EVSE-2", OCPPConnectorID: 2},
			},
		},
	}
}

// collect gathers every event that arrives within a short window. Tests assert
// on the whole batch, so an unexpected extra event fails rather than hiding.
func collect(t *testing.T, ch <-chan core.Event) []core.Event {
	t.Helper()

	var out []core.Event
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case e := <-ch:
			out = append(out, e)
			// Keep draining briefly so a second, unwanted event is seen too.
			deadline = time.After(50 * time.Millisecond)
		case <-deadline:
			return out
		}
	}
}

func kinds(events []core.Event) []core.EventKind {
	out := make([]core.EventKind, 0, len(events))
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}

func statusOf(t *testing.T, s *core.Service, uid string) core.EVSEStatus {
	t.Helper()

	st, ok := s.EVSEStatus(uid)
	if !ok {
		t.Fatalf("EVSE %q is not known to the service", uid)
	}
	return st
}

func TestConfiguredEVSEsExistBeforeTheChargerConnects(t *testing.T) {
	t.Parallel()

	// The OCPI Locations module must be able to serve the station before the
	// charger has ever dialled in.
	s := core.New(testConfig())

	for _, uid := range []string{"EVSE-1", "EVSE-2"} {
		if got := statusOf(t, s, uid); got != core.StatusUnknown {
			t.Errorf("%s = %s, want %s before connection", uid, got, core.StatusUnknown)
		}
	}
	if s.IsOnline(testCP) {
		t.Error("charge point should not be online before it connects")
	}
}

func TestStatusNotificationUpdatesEVSE(t *testing.T) {
	t.Parallel()

	s := core.New(testConfig())
	ch, cancel := s.Subscribe("test")
	defer cancel()

	s.Connected(testCP)
	if got := kinds(collect(t, ch)); len(got) != 1 || got[0] != core.EventChargePointConnected {
		t.Fatalf("connecting emitted %v, want exactly [charge_point_connected]", got)
	}

	s.SetConnectorStatus(testCP, 1, core.StatusCharging, "NoError")

	events := collect(t, ch)
	if len(events) != 1 {
		t.Fatalf("expected exactly one event, got %v", kinds(events))
	}
	e := events[0]
	if e.Kind != core.EventEVSEStatusChanged || e.EVSEUID != "EVSE-1" ||
		e.From != core.StatusUnknown || e.To != core.StatusCharging {
		t.Errorf("got %+v, want EVSE-1 UNKNOWN→CHARGING", e)
	}

	if got := statusOf(t, s, "EVSE-1"); got != core.StatusCharging {
		t.Errorf("EVSE-1 = %s, want CHARGING", got)
	}
	// The other connector must not have moved.
	if got := statusOf(t, s, "EVSE-2"); got != core.StatusUnknown {
		t.Errorf("EVSE-2 = %s, want UNKNOWN", got)
	}
}

func TestRepeatedStatusEmitsNoEvent(t *testing.T) {
	t.Parallel()

	// Chargers re-send StatusNotification liberally. Without this, the OCPI
	// push client would PATCH the backend on every repeat.
	s := core.New(testConfig())
	s.Connected(testCP)
	s.SetConnectorStatus(testCP, 1, core.StatusCharging, "NoError")

	ch, cancel := s.Subscribe("test")
	defer cancel()

	s.SetConnectorStatus(testCP, 1, core.StatusCharging, "NoError")
	s.SetConnectorStatus(testCP, 1, core.StatusCharging, "NoError")

	if got := collect(t, ch); len(got) != 0 {
		t.Errorf("repeating a status emitted %v, want nothing", kinds(got))
	}
}

func TestConnectorZeroDarkensEveryEVSE(t *testing.T) {
	t.Parallel()

	// OCPP 1.6 addresses the station as a whole with connector 0. A faulted
	// station must not keep advertising usable connectors over OCPI.
	s := core.New(testConfig())
	s.Connected(testCP)
	s.SetConnectorStatus(testCP, 1, core.StatusAvailable, "NoError")
	s.SetConnectorStatus(testCP, 2, core.StatusCharging, "NoError")

	ch, cancel := s.Subscribe("test")
	defer cancel()

	s.SetConnectorStatus(testCP, 0, core.StatusOutOfOrder, "GroundFailure")

	events := collect(t, ch)
	if len(events) != 3 {
		t.Fatalf("expected a station change plus two EVSE changes, got %v", kinds(events))
	}
	if events[0].Kind != core.EventStationStatusChanged {
		t.Errorf("first event = %s, want station_status_changed", events[0].Kind)
	}
	for _, uid := range []string{"EVSE-1", "EVSE-2"} {
		if got := statusOf(t, s, uid); got != core.StatusOutOfOrder {
			t.Errorf("%s = %s, want OUTOFORDER while the station is faulted", uid, got)
		}
	}

	// Recovering the station restores each connector's own status.
	s.SetConnectorStatus(testCP, 0, core.StatusAvailable, "NoError")
	if got := statusOf(t, s, "EVSE-2"); got != core.StatusCharging {
		t.Errorf("EVSE-2 = %s, want its own CHARGING back after recovery", got)
	}
}

func TestDisconnectMakesEverythingUnknown(t *testing.T) {
	t.Parallel()

	// A station we cannot reach tells us nothing about its connectors, so the
	// last known status must not keep being served.
	s := core.New(testConfig())
	s.Connected(testCP)
	s.SetConnectorStatus(testCP, 1, core.StatusCharging, "NoError")

	ch, cancel := s.Subscribe("test")
	defer cancel()

	s.Disconnected(testCP, "heartbeat timeout")

	events := collect(t, ch)
	if len(events) != 2 {
		t.Fatalf("expected a disconnect plus one EVSE change, got %v", kinds(events))
	}
	if events[0].Detail != "heartbeat timeout" {
		t.Errorf("disconnect reason = %q, want %q", events[0].Detail, "heartbeat timeout")
	}
	if got := statusOf(t, s, "EVSE-1"); got != core.StatusUnknown {
		t.Errorf("EVSE-1 = %s, want UNKNOWN after disconnect", got)
	}
	cp, _ := s.Snapshot().ChargePoint(testCP)
	if d := cp.LastDisconnect; d.Reason != "heartbeat timeout" || !d.At.Equal(events[0].At) {
		t.Errorf("last disconnect = %+v, want the heartbeat timeout at %s", d, events[0].At)
	}

	// Disconnecting twice must not emit a second round, or overwrite why the
	// station went offline.
	s.Disconnected(testCP, "again")
	if got := collect(t, ch); len(got) != 0 {
		t.Errorf("second disconnect emitted %v, want nothing", kinds(got))
	}
	if cp, _ := s.Snapshot().ChargePoint(testCP); cp.LastDisconnect.Reason != "heartbeat timeout" {
		t.Errorf("last disconnect reason = %q after a second disconnect", cp.LastDisconnect.Reason)
	}
}

func TestTransactionLifecycle(t *testing.T) {
	t.Parallel()

	s := core.New(testConfig())
	s.Connected(testCP)

	ch, cancel := s.Subscribe("test")
	defer cancel()

	start := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	id := strconv.Itoa(s.NextTransactionID())
	s.StartTransaction(testCP, core.TransactionStart{
		ID: id, ConnectorID: 1, IDTag: "04A1B2C3D4", MeterStart: 1000, At: start,
	})

	second := strconv.Itoa(s.NextTransactionID())
	if second == id {
		t.Errorf("two transactions share id %s", id)
	}
	s.StartTransaction(testCP, core.TransactionStart{
		ID: second, ConnectorID: 2, IDTag: "04A1B2C3D4", At: start,
	})

	tx, ok := s.StopTransaction(testCP, id, 4200, "Local", start.Add(time.Hour))
	if !ok {
		t.Fatal("stopping a live transaction should succeed")
	}
	if tx.MeterStop != 4200 || tx.Reason != "Local" || tx.Active() {
		t.Errorf("stopped transaction = %+v, want meterStop 4200, reason Local, not active", tx)
	}

	// Stopping it again, or stopping one that never existed, must be refused
	// rather than silently accepted.
	if _, ok := s.StopTransaction(testCP, id, 4200, "Local", start); ok {
		t.Error("stopping an already-stopped transaction should fail")
	}
	if _, ok := s.StopTransaction(testCP, "9999", 0, "Local", start); ok {
		t.Error("stopping an unknown transaction should fail")
	}

	got := kinds(collect(t, ch))
	want := []core.EventKind{
		core.EventTransactionStarted, core.EventSessionUpdated, core.EventTransactionStarted, core.EventSessionUpdated,
		core.EventTransactionStopped, core.EventSessionUpdated,
	}
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestUnconfiguredConnectorGetsASyntheticUID(t *testing.T) {
	t.Parallel()

	// A charger reporting a connector we were not configured for must still be
	// observable, or the mismatch is invisible.
	s := core.New(testConfig())
	s.Connected(testCP)
	s.SetConnectorStatus(testCP, 7, core.StatusAvailable, "NoError")

	if got := statusOf(t, s, testCP+"-7"); got != core.StatusAvailable {
		t.Errorf("synthetic EVSE = %s, want AVAILABLE", got)
	}
}

func TestSnapshotIsAnIndependentCopy(t *testing.T) {
	t.Parallel()

	s := core.New(testConfig())
	s.Connected(testCP)
	s.SetConnectorStatus(testCP, 1, core.StatusCharging, "NoError")

	snap := s.Snapshot()
	cp, ok := snap.ChargePoint(testCP)
	if !ok {
		t.Fatal("snapshot is missing the configured charge point")
	}
	if !cp.Online || len(cp.EVSEs) != 2 {
		t.Fatalf("snapshot = %+v, want online with 2 EVSEs", cp)
	}
	// EVSE order follows config order, which is what the OCPI module and the
	// TUI both render.
	if cp.EVSEs[0].UID != "EVSE-1" || cp.EVSEs[1].UID != "EVSE-2" {
		t.Errorf("EVSE order = %s, %s; want EVSE-1, EVSE-2", cp.EVSEs[0].UID, cp.EVSEs[1].UID)
	}

	// Mutating the copy must not reach back into the service.
	cp.EVSEs[0].Status = core.StatusOutOfOrder
	if got := statusOf(t, s, "EVSE-1"); got != core.StatusCharging {
		t.Errorf("service state changed through a snapshot: EVSE-1 = %s", got)
	}
}

func TestSlowSubscriberDropsEventsInsteadOfBlocking(t *testing.T) {
	t.Parallel()

	// A stalled TUI must never be able to wedge the WebSocket reader that is
	// publishing these events.
	s := core.New(testConfig())
	_, cancel := s.Subscribe("stalled")
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			s.Heartbeat(testCP)
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("publishing blocked on a subscriber that never reads")
	}

	if s.Drops()["stalled"] == 0 {
		t.Error("expected the stalled subscriber to have lost events")
	}
}

func TestUnsubscribeStopsDelivery(t *testing.T) {
	t.Parallel()

	s := core.New(testConfig())
	ch, cancel := s.Subscribe("test")

	cancel()
	cancel() // must be idempotent

	s.Heartbeat(testCP)

	if _, open := <-ch; open {
		t.Error("channel should be closed and empty after unsubscribing")
	}
}

func TestClockIsInjectable(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)
	s := core.New(testConfig(), core.WithClock(func() time.Time { return at }))

	ch, cancel := s.Subscribe("test")
	defer cancel()

	s.Connected(testCP)

	events := collect(t, ch)
	if len(events) == 0 {
		t.Fatal("expected an event")
	}
	if !events[0].At.Equal(at) {
		t.Errorf("event time = %s, want the injected %s", events[0].At, at)
	}
}

// TestEVSELastUpdatedFollowsTheEffectiveStatus pins what OCPI's EVSE
// last_updated is built on: the moment the effective status changed, which is
// the moment of its EventEVSEStatusChanged, and nothing else.
func TestEVSELastUpdatedFollowsTheEffectiveStatus(t *testing.T) {
	t.Parallel()

	clock := clocktest.New(time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC))
	s := core.New(testConfig(), core.WithClock(clock.Now))
	events, unsubscribe := s.Subscribe("test")
	defer unsubscribe()

	lastUpdated := func(uid string) time.Time {
		t.Helper()
		cp, _ := s.Snapshot().ChargePoint(testCP)
		for _, e := range cp.EVSEs {
			if e.UID == uid {
				return e.LastUpdated
			}
		}
		t.Fatalf("EVSE %s missing from the snapshot", uid)
		return time.Time{}
	}

	started := clock.Now()
	if got := lastUpdated("EVSE-1"); !got.Equal(started) {
		t.Errorf("before any change: %v, want the construction time %v", got, started)
	}

	clock.Advance(time.Minute)
	s.Connected(testCP)
	clock.Advance(time.Minute)
	s.SetConnectorStatus(testCP, 1, core.StatusAvailable, "NoError")
	var changedAt time.Time
	for _, e := range collect(t, events) {
		if e.Kind == core.EventEVSEStatusChanged && e.EVSEUID == "EVSE-1" {
			changedAt = e.At
		}
	}
	if changedAt.IsZero() {
		t.Fatal("no status change event for EVSE-1")
	}
	if got := lastUpdated("EVSE-1"); !got.Equal(changedAt) {
		t.Errorf("after AVAILABLE: %v, want the event's %v", got, changedAt)
	}
	// EVSE-2 has not been reported, so it is still UNKNOWN and untouched.
	if got := lastUpdated("EVSE-2"); !got.Equal(started) {
		t.Errorf("EVSE-2: %v, want %v", got, started)
	}

	// A repeat changes nothing, so it moves nothing.
	clock.Advance(time.Minute)
	s.SetConnectorStatus(testCP, 1, core.StatusAvailable, "NoError")
	if got := lastUpdated("EVSE-1"); !got.Equal(changedAt) {
		t.Errorf("after a repeat: %v, want it unchanged at %v", got, changedAt)
	}

	// Going offline is a change of the effective status, for every EVSE.
	clock.Advance(time.Minute)
	s.Disconnected(testCP, "test")
	if got, want := lastUpdated("EVSE-1"), clock.Now(); !got.Equal(want) {
		t.Errorf("after disconnect: %v, want %v", got, want)
	}
}

func TestBootedSinceConnectIsPerConnection(t *testing.T) {
	t.Parallel()

	// Control asks a station for its statuses only when it reconnected
	// without booting, so a boot over an earlier connection must not count.
	s := core.New(testConfig())
	if s.BootedSinceConnect(testCP) {
		t.Fatal("a station never seen counts as booted")
	}

	s.Connected(testCP)
	if s.BootedSinceConnect(testCP) {
		t.Fatal("a fresh connection counts as booted before any BootNotification")
	}
	s.Booted(testCP, core.BootInfo{Vendor: "Alpitronic"})
	if !s.BootedSinceConnect(testCP) {
		t.Fatal("a BootNotification over the connection is not recorded")
	}

	s.Disconnected(testCP, "network")
	if s.BootedSinceConnect(testCP) {
		t.Error("an offline station counts as booted")
	}
	s.Connected(testCP)
	if s.BootedSinceConnect(testCP) {
		t.Error("the boot of the previous connection carries over to a reconnect")
	}

	// A replacement connection arrives without a Disconnected in between.
	s.Booted(testCP, core.BootInfo{Vendor: "Alpitronic"})
	s.Connected(testCP)
	if s.BootedSinceConnect(testCP) {
		t.Error("the boot of a replaced connection carries over")
	}
}

package v16_test

import (
	"bytes"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/core"
	v16 "github.com/wolffseb/cli-cpms/internal/ocpp/v16"
)

// energyAt is a MeterValue of the energy register at an RFC 3339 time.
func energyAt(at string, wh string) v16.MeterValue {
	return v16.MeterValue{
		Timestamp:    at,
		SampledValue: []v16.SampledValue{{Value: wh, Measurand: "Energy.Active.Import.Register", Unit: "Wh"}},
	}
}

// replayedSession starts a transaction at 12:00 (the handler's clock reads
// 12:30, as it does when a station replays what it queued while offline) and
// returns its id.
func replayedSession(t *testing.T, h *v16.Handler) int {
	t.Helper()
	start := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, v16.StartTransactionReq{
		ConnectorID: 1, IDTag: testTag, MeterStart: 1000, Timestamp: "2026-08-14T12:00:00Z",
	})
	return start.TransactionID
}

func periodStarts(se core.Session) []time.Time {
	var out []time.Time
	for _, p := range se.Periods {
		out = append(out, p.Start)
	}
	return out
}

// A replayed burst of MeterValues is stamped with the times of its samples, not
// with the time it arrives (#44, gap 2): the session's charging periods start
// when the samples were taken, in order, and kwh is the last register's.
func TestReplayedMeterValuesKeepTheirSampleTimes(t *testing.T) {
	t.Parallel()

	samples := []v16.MeterValue{
		energyAt("2026-08-14T12:05:00Z", "1500"),
		energyAt("2026-08-14T12:10:00Z", "2100"),
		energyAt("2026-08-14T12:15:00Z", "2800"),
	}
	at := func(m int) time.Time { return time.Date(2026, 8, 14, 12, m, 0, 0, time.UTC) }

	for name, send := range map[string]func(t *testing.T, h *v16.Handler, tx int){
		"one message per sample": func(t *testing.T, h *v16.Handler, tx int) {
			for _, mv := range samples {
				call[struct{}](t, h, v16.ActionMeterValues, v16.MeterValuesReq{
					ConnectorID: 1, TransactionID: &tx, MeterValue: []v16.MeterValue{mv},
				})
			}
		},
		// MeterValuesReq.meterValue is a list: a station may batch.
		"all samples in one message": func(t *testing.T, h *v16.Handler, tx int) {
			call[struct{}](t, h, v16.ActionMeterValues, v16.MeterValuesReq{
				ConnectorID: 1, TransactionID: &tx, MeterValue: samples,
			})
		},
		// Not in time order: the periods must still be.
		"all samples in one message, out of order": func(t *testing.T, h *v16.Handler, tx int) {
			call[struct{}](t, h, v16.ActionMeterValues, v16.MeterValuesReq{
				ConnectorID: 1, TransactionID: &tx, MeterValue: []v16.MeterValue{samples[2], samples[0], samples[1]},
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, svc := newHandler(t)
			svc.Connected(testCP)
			tx := replayedSession(t, h)
			send(t, h, tx)

			se, ok := svc.Session(strconv.Itoa(tx))
			if !ok {
				t.Fatal("no session")
			}
			want := []time.Time{at(0), at(5), at(10)}
			got := periodStarts(se)
			if len(got) != len(want) {
				t.Fatalf("period starts = %v, want %v", got, want)
			}
			for i := range want {
				if !got[i].Equal(want[i]) {
					t.Errorf("period %d starts %s, want %s", i, got[i], want[i])
				}
			}
			if se.KWh() != 1.8 {
				t.Errorf("kwh = %v, want 1.8 (the register 2800 minus 1000)", se.KWh())
			}
			// last_updated is when cpms changed the session, not a sample time.
			if !se.LastUpdated.After(at(15)) {
				t.Errorf("last_updated = %s, want after the last sample, %s", se.LastUpdated, at(15))
			}
		})
	}
}

// The same StartTransaction twice (#44, gap 5): the station never got the
// answer to the first, and sends the same bytes after it is back. The second
// gets the first's id; nothing is recorded twice.
func TestDuplicateStartTransactionGetsTheExistingID(t *testing.T) {
	t.Parallel()

	req := v16.StartTransactionReq{ConnectorID: 1, IDTag: testTag, MeterStart: 1000, Timestamp: "2026-08-14T12:00:00Z"}
	h, svc := newHandler(t)
	svc.Connected(testCP)
	events, cancel := svc.Subscribe("test")
	defer cancel()

	first := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, req)
	again := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, req)
	if again.TransactionID != first.TransactionID || again.IDTagInfo.Status != v16.AuthAccepted {
		t.Fatalf("the second answer = %+v, want Accepted with transaction %d", again, first.TransactionID)
	}
	snap, _ := svc.Snapshot().ChargePoint(testCP)
	if len(snap.Transactions) != 1 || !snap.Transactions[0].Active() {
		t.Errorf("transactions = %+v, want the one, running", snap.Transactions)
	}
	if n := len(svc.Sessions()); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
	started := 0
	for len(events) > 0 {
		if e := <-events; e.Kind == core.EventTransactionStarted {
			started++
		}
	}
	if started != 1 {
		t.Errorf("%d transaction_started events, want 1", started)
	}
	// The counter was not spent on it: the next real transaction is the next id.
	other := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, v16.StartTransactionReq{
		ConnectorID: 2, IDTag: testTag, MeterStart: 0, Timestamp: "2026-08-14T12:00:00Z",
	})
	if other.TransactionID != first.TransactionID+1 {
		t.Errorf("next transaction id = %d, want %d", other.TransactionID, first.TransactionID+1)
	}
}

// What makes a StartTransaction the same one is the connector, tag, meterStart
// and the station's timestamp. Anything else differing is another session, and
// a start without a timestamp (cpms stamps it with its own clock) is never
// taken for a repeat.
func TestStartTransactionsThatDifferAreNotDuplicates(t *testing.T) {
	t.Parallel()

	base := v16.StartTransactionReq{ConnectorID: 1, IDTag: testTag, MeterStart: 1000, Timestamp: "2026-08-14T12:00:00Z"}
	for name, mutate := range map[string]func(*v16.StartTransactionReq){
		"another meterStart": func(r *v16.StartTransactionReq) { r.MeterStart = 1001 },
		"another time":       func(r *v16.StartTransactionReq) { r.Timestamp = "2026-08-14T12:00:01Z" },
		"another tag":        func(r *v16.StartTransactionReq) { r.IDTag = "OTHER" },
		"no timestamp":       func(r *v16.StartTransactionReq) { r.Timestamp = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, svc := newHandler(t)
			svc.Connected(testCP)
			svc.AuthoriseTag("OTHER", time.Hour)
			first := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, base)
			second := base
			mutate(&second)
			got := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, second)
			if got.TransactionID == first.TransactionID {
				t.Errorf("%s was answered with the first transaction's id", name)
			}
		})
	}
}

// A start cpms refused, sent again, is refused again with the same id, and is
// recorded once.
func TestDuplicateRefusedStartGetsTheSameAnswer(t *testing.T) {
	t.Parallel()

	h, svc := newHandler(t)
	svc.Connected(testCP)
	req := v16.StartTransactionReq{ConnectorID: 1, IDTag: "NOBODY", MeterStart: 5, Timestamp: "2026-08-14T12:00:00Z"}
	first := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, req)
	again := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, req)
	if first.IDTagInfo.Status != v16.AuthInvalid || again.IDTagInfo.Status != v16.AuthInvalid || again.TransactionID != first.TransactionID {
		t.Errorf("answers = %+v, %+v, want the same id, both Invalid", first, again)
	}
	snap, _ := svc.Snapshot().ChargePoint(testCP)
	if len(snap.Transactions) != 1 {
		t.Errorf("transactions = %+v, want the one refused", snap.Transactions)
	}
}

// A StopTransaction for a transaction cpms never saw start (#44, gap 3) is
// accepted, as the specification leaves no other answer, and creates nothing: a
// Session or CDR made from a stop alone would have no start time, token or
// EVSE. What it carried is in the log, since that is all that is kept of it.
func TestStopForAnUnknownTransactionIsLoggedWithItsValues(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	cfg := testConfig()
	svc := core.New(cfg)
	h := v16.NewHandler(cfg, svc, slog.New(slog.NewTextHandler(&logs, nil)), v16.WithClock(func() time.Time { return testNow }))

	call[v16.StopTransactionConf](t, h, v16.ActionStopTransaction, v16.StopTransactionReq{
		TransactionID: 4242, MeterStop: 7300, Timestamp: "2026-08-14T12:20:00Z", Reason: "EVDisconnected", IDTag: testTag,
	})

	out := logs.String()
	for _, want := range []string{"stop for unknown transaction", "transaction_id=4242", "meter_stop=7300",
		"timestamp=2026-08-14T12:20:00Z", "reason=EVDisconnected", "id_tag=" + testTag} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	if n := len(svc.Sessions()); n != 0 {
		t.Errorf("%d sessions from a stop alone, want none", n)
	}
	if snap, ok := svc.Snapshot().ChargePoint(testCP); ok && len(snap.Transactions) != 0 {
		t.Errorf("transactions = %+v, want none", snap.Transactions)
	}
}

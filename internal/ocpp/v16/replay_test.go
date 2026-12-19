package v16_test

import (
	"strconv"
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

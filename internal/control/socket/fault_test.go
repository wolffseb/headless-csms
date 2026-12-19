package socket_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
)

func decodeFault(t *testing.T, raw json.RawMessage) socket.FaultResult {
	t.Helper()
	var out socket.FaultResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func usage(t *testing.T, err error) {
	t.Helper()
	var se *socket.Error
	if !errors.As(err, &se) || se.Code != socket.CodeUsage {
		t.Errorf("err = %v, want a usage error", err)
	}
}

// The fault operations arm, list and clear the switch, show it in status while
// it is armed, and say no to anything that is not a valid arming. Nothing is
// armed until asked.
func TestFaultOperations(t *testing.T) {
	t.Parallel()
	sw := fault.New()
	path := serveWith(t, context.Background(), fakeStation{}, func(o *socket.Options) { o.Faults = sw })

	raw, err := call(t, path, socket.Request{Op: socket.OpFaultStatus})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeFault(t, raw); len(got.Armed) != 0 {
		t.Errorf("armed at start: %+v", got)
	}
	st := statusOf(t, path)
	if len(st.OCPI.Faults) != 0 {
		t.Errorf("status shows faults at start: %+v", st.OCPI.Faults)
	}

	raw, err = call(t, path, socket.Request{Op: socket.OpFaultArm, Fault: &socket.FaultRequest{Mode: "broken", Module: "sessions", Count: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeFault(t, raw); len(got.Armed) != 1 || got.Armed[0] != (socket.FaultArmed{Module: "sessions", Mode: "broken", Remaining: 3}) {
		t.Errorf("arm answered %+v", got)
	}
	if got := sw.Status(); len(got) != 1 || got[0].Module != fault.Sessions || got[0].Remaining != 3 {
		t.Errorf("the switch holds %+v", got)
	}
	// One message is faulty: status counts it.
	if _, ok := sw.Take(fault.Sessions); !ok {
		t.Fatal("not armed")
	}
	if st := statusOf(t, path); len(st.OCPI.Faults) != 1 || st.OCPI.Faults[0].Remaining != 2 || st.OCPI.Faults[0].Sent != 1 {
		t.Errorf("status faults = %+v", st.OCPI.Faults)
	}

	raw, err = call(t, path, socket.Request{Op: socket.OpFaultClear})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeFault(t, raw); len(got.Armed) != 0 || got.Cleared != 2 {
		t.Errorf("clear answered %+v, want nothing armed and 2 cleared", got)
	}
	if st := statusOf(t, path); len(st.OCPI.Faults) != 0 {
		t.Errorf("status shows faults after clear: %+v", st.OCPI.Faults)
	}
}

func TestFaultArmRefusesInvalidRequests(t *testing.T) {
	t.Parallel()
	sw := fault.New()
	path := serveWith(t, context.Background(), fakeStation{}, func(o *socket.Options) { o.Faults = sw })
	for _, f := range []*socket.FaultRequest{
		nil,
		{Mode: "explode", Module: "sessions", Count: 1},
		{Mode: "broken", Module: "tokens", Count: 1},
		{Mode: "broken", Module: "", Count: 1},
		{Mode: "", Module: "sessions", Count: 1},
		{Mode: "broken", Module: "sessions", Count: 0},
		{Mode: "broken", Module: "sessions", Count: fault.MaxCount + 1},
	} {
		_, err := call(t, path, socket.Request{Op: socket.OpFaultArm, Fault: f})
		usage(t, err)
	}
	if len(sw.Status()) != 0 {
		t.Errorf("a refused request armed %+v", sw.Status())
	}
}

func TestFaultOperationsNeedTheSwitch(t *testing.T) {
	t.Parallel()
	path := serveWith(t, context.Background(), fakeStation{}, func(*socket.Options) {})
	for _, op := range []socket.Op{socket.OpFaultArm, socket.OpFaultClear, socket.OpFaultStatus} {
		_, err := call(t, path, socket.Request{Op: op, Fault: &socket.FaultRequest{Mode: "broken", Module: "cdrs", Count: 1}})
		var se *socket.Error
		if !errors.As(err, &se) || se.Code != socket.CodeRefused {
			t.Errorf("%s without a switch: err = %v, want refused", op, err)
		}
	}
}

func statusOf(t *testing.T, path string) socket.Status {
	t.Helper()
	raw, err := call(t, path, socket.Request{Op: socket.OpStatus})
	if err != nil {
		t.Fatal(err)
	}
	var st socket.Status
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

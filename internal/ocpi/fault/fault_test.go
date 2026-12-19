package fault_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
)

func TestNothingIsArmedAtStart(t *testing.T) {
	t.Parallel()
	s := fault.New()
	if got := s.Status(); len(got) != 0 {
		t.Errorf("a new switch has %v armed", got)
	}
	for _, m := range fault.Modules {
		if _, ok := s.Take(m); ok {
			t.Errorf("a new switch faults a message of %s", m)
		}
	}
	// A nil switch, which is how everything but cpms run is built, never does.
	var none *fault.Switch
	if _, ok := none.Take(fault.Sessions); ok {
		t.Error("a nil switch faults a message")
	}
}

func TestArmTakeAndExpire(t *testing.T) {
	t.Parallel()
	s := fault.New()
	if err := s.Arm(fault.Duplicate, fault.CDRs, 2); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Take(fault.Sessions); ok {
		t.Error("a fault armed for cdrs hit a message of sessions")
	}
	for i := range 2 {
		if mode, ok := s.Take(fault.CDRs); !ok || mode != fault.Duplicate {
			t.Fatalf("message %d: %v %v, want a duplicate", i+1, mode, ok)
		}
		if i == 0 {
			if got := s.Status(); len(got) != 1 || got[0].Remaining != 1 || got[0].Sent != 1 {
				t.Errorf("status after one message: %+v", got)
			}
		}
	}
	if _, ok := s.Take(fault.CDRs); ok {
		t.Error("a third message is faulty after a count of 2")
	}
	if got := s.Status(); len(got) != 0 {
		t.Errorf("an used up fault is still listed: %+v", got)
	}
}

func TestArmReplacesAndClear(t *testing.T) {
	t.Parallel()
	s := fault.New()
	_ = s.Arm(fault.Broken, fault.Sessions, 5)
	_ = s.Arm(fault.Duplicate, fault.Sessions, 1)
	_ = s.Arm(fault.Broken, fault.Locations, 3)
	got := s.Status()
	if len(got) != 2 || got[0].Module != fault.Locations || got[1].Module != fault.Sessions || got[1].Mode != fault.Duplicate || got[1].Remaining != 1 {
		t.Errorf("status = %+v, want locations broken 3 and sessions duplicate 1 (arming again replaces)", got)
	}
	if n := s.Clear(); n != 4 {
		t.Errorf("Clear = %d messages still to be faulty, want 4", n)
	}
	if len(s.Status()) != 0 {
		t.Error("something is armed after Clear")
	}
	if _, ok := s.Take(fault.Locations); ok {
		t.Error("a cleared fault hit a message")
	}
}

func TestArmRejectsWhatIsNotValid(t *testing.T) {
	t.Parallel()
	s := fault.New()
	for _, tc := range []struct {
		mode   fault.Mode
		module fault.Module
		count  int
	}{
		{"explode", fault.Sessions, 1},
		{fault.Broken, "tokens", 1},
		{fault.Broken, "", 1},
		{fault.Broken, fault.Sessions, 0},
		{fault.Broken, fault.Sessions, -1},
		{fault.Broken, fault.Sessions, fault.MaxCount + 1},
	} {
		if err := s.Arm(tc.mode, tc.module, tc.count); err == nil {
			t.Errorf("Arm(%q, %q, %d) was accepted", tc.mode, tc.module, tc.count)
		}
	}
	if len(s.Status()) != 0 {
		t.Errorf("a refused Arm left %v armed", s.Status())
	}
	if err := s.Arm(fault.Broken, fault.Sessions, fault.MaxCount); err != nil {
		t.Errorf("the largest count is refused: %v", err)
	}
}

func TestTakeIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()
	s := fault.New()
	_ = s.Arm(fault.Duplicate, fault.Sessions, 50)
	var wg sync.WaitGroup
	var mu sync.Mutex
	hits := 0
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if _, ok := s.Take(fault.Sessions); ok {
					mu.Lock()
					hits++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if hits != 50 {
		t.Errorf("%d messages were faulty from a count of 50", hits)
	}
}

func TestModuleInContext(t *testing.T) {
	t.Parallel()
	if _, ok := fault.ModuleFrom(context.Background()); ok {
		t.Error("a context with no module has one")
	}
	if m, ok := fault.ModuleFrom(fault.WithModule(context.Background(), fault.CDRs)); !ok || m != fault.CDRs {
		t.Errorf("module = %q %v", m, ok)
	}
}

// Each module has one corruption, and it is the one that is documented: a
// strict receiver must refuse the result. Numbers keep their digits.
func TestCorrupt(t *testing.T) {
	t.Parallel()
	decode := func(b []byte) map[string]any {
		t.Helper()
		var m map[string]any
		d := json.NewDecoder(strings.NewReader(string(b)))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		return m
	}
	t.Run("sessions removes last_updated", func(t *testing.T) {
		got, what, err := fault.Corrupt(fault.Sessions, []byte(`{"kwh":2.50,"status":"ACTIVE","last_updated":"2030-01-01T00:00:00.000Z"}`))
		if err != nil || what == "" {
			t.Fatal(err, what)
		}
		m := decode(got)
		if _, ok := m["last_updated"]; ok || m["status"] != "ACTIVE" || m["kwh"].(json.Number).String() != "2.50" {
			t.Errorf("corrupted = %s", got)
		}
	})
	t.Run("cdrs sends total_energy as a string", func(t *testing.T) {
		got, _, err := fault.Corrupt(fault.CDRs, []byte(`{"id":"17","total_energy":7.3000,"currency":"EUR"}`))
		if err != nil {
			t.Fatal(err)
		}
		m := decode(got)
		if s, ok := m["total_energy"].(string); !ok || s != "7.3000" || m["id"] != "17" {
			t.Errorf("corrupted = %s", got)
		}
	})
	t.Run("locations sets an unknown status", func(t *testing.T) {
		got, _, err := fault.Corrupt(fault.Locations, []byte(`{"status":"CHARGING","last_updated":"2030-01-01T00:00:00Z"}`))
		if err != nil {
			t.Fatal(err)
		}
		if m := decode(got); m["status"] != "NOT_A_STATUS" || m["last_updated"] != "2030-01-01T00:00:00Z" {
			t.Errorf("corrupted = %s", got)
		}
	})
	t.Run("a message that cannot be corrupted is an error, never sent as it is", func(t *testing.T) {
		for _, tc := range []struct {
			module fault.Module
			body   string
		}{
			{fault.Sessions, `{"kwh":1}`}, {fault.CDRs, `{"total_energy":"x"}`}, {fault.Locations, `{}`},
			{fault.Sessions, `[1]`}, {fault.Sessions, `nope`}, {"tokens", `{}`},
		} {
			if got, _, err := fault.Corrupt(tc.module, []byte(tc.body)); err == nil {
				t.Errorf("%s %s corrupted to %s", tc.module, tc.body, got)
			}
		}
	})
	for _, m := range fault.Modules {
		if fault.Violation(m) == "" {
			t.Errorf("module %s has no documented violation", m)
		}
	}
}

package cli_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/cli"
	"github.com/wolffseb/cli-cpms/internal/control/socket"
)

// TestFaultCommands drives the fault switch through the CLI against a running
// cpms: nothing is armed at start, what is wrong is refused, arming shows in
// `fault status` and in `cpms status` (text and JSON), and clear disarms.
// Ports 19955 and 19956.
func TestFaultCommands(t *testing.T) {
	t.Parallel()
	const ocppPort, ocpiPort = 19955, 19956
	s := &station{
		t:          t,
		port:       ocppPort,
		configPath: runConfigPorts(t, ocppPort, ocpiPort),
		socketPath: filepath.Join(shortDir(t), "cpms.sock"),
	}
	s.startRun()

	if out := s.mustCPMS("fault", "status"); strings.TrimSpace(out) != "nothing is armed" {
		t.Errorf("fault status at start: %q", out)
	}
	if out := s.mustCPMS("status"); strings.Contains(out, "FAULT") {
		t.Errorf("status at start mentions the fault switch:\n%s", out)
	}
	if st := s.status(); len(st.OCPI.Faults) != 0 {
		t.Errorf("status --json at start: %+v", st.OCPI.Faults)
	}

	for _, args := range [][]string{
		{"fault", "arm", "broken"},                          // no module
		{"fault", "arm", "--module", "sessions"},            // no fault
		{"fault", "arm", "explode", "--module", "sessions"}, // no such fault
		{"fault", "arm", "broken", "--module", "tokens"},    // no such module
		{"fault", "arm", "broken", "--module", "sessions", "--count", "0"},
		{"fault", "arm", "broken", "--module", "sessions", "--count", "101"},
	} {
		if _, stderr, code := s.cpms(args...); code != cli.ExitError {
			t.Errorf("cpms %s exited %d (%s), want a usage error", strings.Join(args, " "), code, stderr)
		}
	}
	if out := s.mustCPMS("fault", "status"); strings.TrimSpace(out) != "nothing is armed" {
		t.Errorf("a refused arm armed something: %q", out)
	}

	out := s.mustCPMS("fault", "arm", "broken", "--module", "sessions", "--count", "2")
	for _, want := range []string{"armed", "2 messages", "sessions", "last_updated", "followed by the real message", "restart of cpms disarms"} {
		if !strings.Contains(out, want) {
			t.Errorf("arm output lacks %q:\n%s", want, out)
		}
	}
	s.mustCPMS("fault", "arm", "duplicate", "--module", "cdrs")

	status := s.mustCPMS("fault", "status")
	for _, want := range []string{"MODULE", "cdrs", "duplicate", "sessions", "broken"} {
		if !strings.Contains(status, want) {
			t.Errorf("fault status lacks %q:\n%s", want, status)
		}
	}
	var res socket.FaultResult
	if err := json.Unmarshal([]byte(s.mustCPMS("fault", "status", "--json")), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Armed) != 2 || res.Armed[0].Module != "cdrs" || res.Armed[0].Remaining != 1 || res.Armed[1].Module != "sessions" || res.Armed[1].Remaining != 2 {
		t.Errorf("fault status --json = %+v", res)
	}
	if text := s.mustCPMS("status"); !strings.Contains(text, "FAULT SWITCH ARMED") || !strings.Contains(text, "sessions broken (2 left)") {
		t.Errorf("status while armed:\n%s", text)
	}
	if st := s.status(); len(st.OCPI.Faults) != 2 {
		t.Errorf("status --json while armed: %+v", st.OCPI.Faults)
	}

	if out := s.mustCPMS("fault", "clear"); !strings.Contains(out, "disarmed") || !strings.Contains(out, "3 messages") {
		t.Errorf("clear: %q", out)
	}
	if out := s.mustCPMS("fault", "clear"); strings.TrimSpace(out) != "nothing was armed" {
		t.Errorf("a second clear: %q", out)
	}
	if text := s.mustCPMS("status"); strings.Contains(text, "FAULT") {
		t.Errorf("status after clear:\n%s", text)
	}
	if !strings.Contains(s.runOut.String(), "the fault switch is armed") {
		t.Errorf("arming is not in cpms's log:\n%s", s.runOut.String())
	}
}

package cli_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/cli"
)

// startRunIn is startRun with standard input.
func startRunIn(t *testing.T, ctx context.Context, in io.Reader, args ...string) (*syncBuffer, <-chan error) {
	t.Helper()

	out := &syncBuffer{}
	done := make(chan error, 1)

	cmd := cli.NewRootCommand()
	cmd.SetIn(in)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)

	go func() { done <- cmd.ExecuteContext(ctx) }()
	return out, done
}

// TestSimulateChargerStdinDrivesTheStation is the terminal user's view of
// issue #92: a card is tapped, refused, tapped again, and the session is
// ended, all on a running `cpms simulate charger --stdin` against `cpms run`.
func TestSimulateChargerStdinDrivesTheStation(t *testing.T) {
	t.Parallel()

	path := runConfigPorts(t, 19870, 19871)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	csmsOut, csmsDone := startRun(t, ctx, "run", "-c", path)
	waitForOutput(t, csmsOut, "ws://127.0.0.1:19870")

	pr, pw := io.Pipe()
	defer pw.Close()
	simOut, simDone := startRunIn(t, ctx, pr, "simulate", "charger", "-c", path, "--stdin")

	// The first line is written before the station has booted: it must wait.
	send := func(line, want string) {
		t.Helper()
		if _, err := io.WriteString(pw, line+"\n"); err != nil {
			t.Fatalf("writing %q: %v", line, err)
		}
		waitForOutput(t, simOut, want)
	}

	send("tap 1 NOBODY", "tap 1 NOBODY: authorize Invalid, refused: tag not authorized\n")
	send("tap 1", "tap 1: authorize Accepted, started, transaction 1\n")
	waitForOutput(t, csmsOut, "transaction 1 started on EVSE-1")
	send("tap 1", "tap 1: refused: connector busy\n")
	send("stop 1", "stop 1: stopped transaction 1 (Local)\n")
	waitForOutput(t, csmsOut, "transaction 1 stopped")

	send("start 1 NOBODY", "start 1 NOBODY: refused: start refused by the csms (Invalid)\n")
	// The refused start was given transaction 2 (OCPP 1.6 has the CSMS assign
	// an id whatever the tag status), so the next session is 3.
	send("start 1", "start 1: started, transaction 3\n")
	send("unplug 1", "unplug 1: stopped transaction 3 (EVDisconnected)\n")
	send("stop 1", "stop 1: refused: no session on the connector\n")
	send("tap x", `error: "x" is not a connector number`)
	send("dance 1", `error: unknown command "dance"`)

	cancel()
	for _, done := range []<-chan error{simDone, csmsDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("command returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a command did not shut down after its context was cancelled")
		}
	}
}

const twoChargers = `
chargers:
  - id: PRUESTEL_000
  - id: PRUESTEL_001
server:
  ocpp_bind: 127.0.0.1:19872
  ocpi_bind: 127.0.0.1:19873
auth:
  default_id_tag: RFID_PRUESTEL_000
ocpi:
  country_code: DE
  party_id: EXA
  public_base_url: http://192.168.1.10:8080/ocpi
  token_a: "token-a-secret"
  token_c: "token-c-secret"
location:
  id: SITE-01
  name: Example Site
  address: Musterstrasse 1
  city: Berlin
  postal_code: "10115"
  country: DEU
  coordinates: {latitude: "52.520008", longitude: "13.404954"}
  time_zone: Europe/Berlin
  evses:
    - uid: PRUESTEL_000-1
      charger: PRUESTEL_000
      evse_id: DE*EXA*E001*1
      ocpp_connector_id: 1
      connectors:
        - {id: "1", standard: IEC_62196_T2, format: SOCKET, power_type: AC_3_PHASE, max_voltage: 400, max_amperage: 32}
    - uid: PRUESTEL_001-1
      charger: PRUESTEL_001
      evse_id: DE*EXA*E002*1
      ocpp_connector_id: 1
      connectors:
        - {id: "1", standard: IEC_62196_T2, format: SOCKET, power_type: AC_3_PHASE, max_voltage: 400, max_amperage: 32}
`

// Issue #92: with several chargers configured, `--id` of a station the config
// does not list used to fail as "unknown charger" even with --csms and
// --connectors, though docs/guides/simulator.md says --id can pose as another
// station. Without them it is still a typo.
func TestSimulateChargerIDOutsideTheConfig(t *testing.T) {
	t.Parallel()

	path := t.TempDir() + "/multi.yaml"
	writeFile(t, path, twoChargers)
	// Nothing listens here: the dial fails, which is after the id was accepted.
	const csms = "ws://127.0.0.1:19879"

	for _, flags := range [][]string{
		{"--csms", csms},
		{"--connectors", "2"},
		{"--csms", csms, "--connectors", "2"},
	} {
		args := append([]string{"simulate", "charger", "-c", path, "--id", "SOMEONE-ELSE"}, flags...)
		stdout, _, err := run(t, args...)
		if err == nil || strings.Contains(err.Error(), "unknown charger") {
			t.Errorf("%v: err = %v, want the id accepted and a dial error", flags, err)
		}
		if !strings.Contains(stdout, "simulating SOMEONE-ELSE (") {
			t.Errorf("%v: stdout = %q, want the simulator to start", flags, stdout)
		}
	}

	// A configured id with the same flags still works, and a typo without
	// them, or no id at all, is still refused.
	_, _, err := run(t, "simulate", "charger", "-c", path, "--id", "PRUESTEL_00l")
	if err == nil || !strings.Contains(err.Error(), "unknown charger") {
		t.Errorf("typo: err = %v, want unknown charger", err)
	}
	_, _, err = run(t, "simulate", "charger", "-c", path, "--csms", csms)
	if err == nil || !strings.Contains(err.Error(), "--id") {
		t.Errorf("no id with several chargers: err = %v, want --id required", err)
	}
	stdout, _, err := run(t, "simulate", "charger", "-c", path, "--id", "PRUESTEL_001", "--csms", csms)
	if err == nil || strings.Contains(err.Error(), "unknown charger") || !strings.Contains(stdout, "simulating PRUESTEL_001 (1 connectors") {
		t.Errorf("configured id: stdout %q, err %v", stdout, err)
	}
}

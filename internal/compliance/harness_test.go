package compliance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/cli"
	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// The suite's fixed ports. cpms rejects port 0 for its listeners, so every
// rig takes two from this range (OCPP, OCPI); the mock eMSP and the control
// socket need none.
const (
	firstPort = 19900
	lastPort  = 19949
)

// portPairs hands out the range as pairs (OCPP, OCPI). A rig gives its pair
// back when cpms run has stopped, so -count=N and later scenarios reuse them.
var portPairs = func() chan int {
	ch := make(chan int, (lastPort-firstPort+1)/2)
	for p := firstPort; p+1 <= lastPort; p += 2 {
		ch <- p
	}
	return ch
}()

// takePorts takes a pair of the suite's ports, waiting for one to be given
// back if all are in use.
func takePorts(t *testing.T) (ocpp, ocpi int) {
	t.Helper()
	select {
	case p := <-portPairs:
		return p, p + 1
	case <-time.After(30 * time.Second):
		t.Fatalf("no free port pair in %d-%d after 30s", firstPort, lastPort)
		return 0, 0
	}
}

// Values of the rig's cpms config. They are made up; nothing here is a real
// credential.
const (
	cpoCountry  = "DE"
	cpoParty    = "EXA"
	locationID  = "SITE-01"
	chargerID   = "CMP-001"
	defaultTag  = "04A1B2C3D4"
	rigTokenA   = "compliance-token-a"
	rigTokenC   = "compliance-token-c"
	tokenCLine  = `  token_c: "` + rigTokenC + `"` + "\n"
	startupLine = "control socket "
)

// EVSE uids of the rig's charger: connector n is EVSE evseUID(n).
func evseUID(n int) string { return chargerID + "-" + strconv.Itoa(n) }

// rigOptions configure a rig.
type rigOptions struct {
	// evses is how many EVSEs the charger has; default 2. The odd ones have
	// a DC cable, the even ones an AC socket (so they are UNLOCK_CAPABLE).
	evses int
	// staticTokenC puts ocpi.token_c into the config.
	staticTokenC bool
	// extraOCPI is YAML appended to the ocpi block, indented two spaces.
	extraOCPI string
	// pushDebounce is ocpi.push.debounce; default 50ms.
	pushDebounce string
	// emsp configures the mock.
	emsp emsp.Options
}

// rig is the three parts of the compliance suite in one test: cpms run (the
// real command, in process), the charger simulator dialled into it, and the
// mock eMSP. When the test ends, the simulator and cpms are stopped and every
// violation the mock recorded fails the test.
type rig struct {
	t    *testing.T
	opts rigOptions

	emsp *emsp.EMSP

	ocppPort, ocpiPort       int
	dir, configPath, sockDir string
	socketPath               string

	runCancel context.CancelFunc
	runDone   chan error
	runOut    *syncBuffer

	sim       *simulator.Simulator
	simCancel context.CancelFunc
}

// newRig starts the mock eMSP and cpms run. The charger is not connected
// and nothing is registered yet: see connectCharger and register.
func newRig(t *testing.T, opts ...func(*rigOptions)) *rig {
	t.Helper()
	o := rigOptions{evses: 2}
	for _, fn := range opts {
		fn(&o)
	}
	ocppPort, ocpiPort := takePorts(t)
	r := &rig{t: t, opts: o, ocppPort: ocppPort, ocpiPort: ocpiPort, dir: t.TempDir()}

	m, err := emsp.New(o.emsp)
	if err != nil {
		t.Fatal(err)
	}
	r.emsp = m
	// Registered first, so it runs last: the parts are stopped before the
	// violations are read, and whatever they sent while stopping counts.
	t.Cleanup(func() {
		m.RequireNoViolations(t)
		m.Close()
		// cpms run has stopped (its cleanup ran first): the ports are free.
		portPairs <- ocppPort
	})

	// Unix socket paths are short on macOS; t.TempDir() is not.
	sockDir, err := os.MkdirTemp("", "cmp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	r.sockDir = sockDir
	r.socketPath = filepath.Join(sockDir, "cpms.sock")
	r.configPath = filepath.Join(r.dir, "config.yaml")
	if err := os.WriteFile(r.configPath, []byte(r.config()), 0o600); err != nil {
		t.Fatal(err)
	}
	r.startCPMS()
	return r
}

func (r *rig) debounce() string {
	if r.opts.pushDebounce != "" {
		return r.opts.pushDebounce
	}
	return "50ms"
}

// config is the rig's config.yaml.
func (r *rig) config() string {
	var b strings.Builder
	fmt.Fprintf(&b, `charger:
  id: %s
  ocpp_version: "1.6"
  heartbeat_interval: 60s
  heartbeat_timeout: 90s
  call_timeout: 5s
server:
  ocpp_bind: 127.0.0.1:%d
  ocpi_bind: 127.0.0.1:%d
auth:
  default_id_tag: "%s"
ocpi:
  country_code: %s
  party_id: %s
  public_base_url: http://127.0.0.1:%d/ocpi
  token_a: "%s"
  business_name: Compliance CPO
  push:
    debounce: %s
    max_retries: 2
`, chargerID, r.ocppPort, r.ocpiPort, defaultTag, cpoCountry, cpoParty, r.ocpiPort, rigTokenA, r.debounce())
	if r.opts.staticTokenC {
		b.WriteString(tokenCLine)
	}
	b.WriteString(r.opts.extraOCPI)
	fmt.Fprintf(&b, `location:
  id: %s
  name: Compliance Site
  address: Musterstrasse 1
  city: Berlin
  postal_code: "10115"
  country: DEU
  coordinates:
    latitude: "52.520008"
    longitude: "13.404954"
  time_zone: Europe/Berlin
  evses:
`, locationID)
	for n := 1; n <= r.opts.evses; n++ {
		conn := `          standard: IEC_62196_T2_COMBO
          format: CABLE
          power_type: DC
          max_voltage: 920
          max_amperage: 500
          max_electric_power: 150000`
		if n%2 == 0 {
			conn = `          standard: IEC_62196_T2
          format: SOCKET
          power_type: AC_3_PHASE
          max_voltage: 230
          max_amperage: 32`
		}
		fmt.Fprintf(&b, `    - uid: %s
      evse_id: DE*EXA*E%03d*%d
      ocpp_connector_id: %d
      connectors:
        - id: "1"
%s
`, evseUID(n), 1, n, n, conn)
	}
	return b.String()
}

// startCPMS runs `cpms run --headless` in process, through the CLI's public
// entry point, and waits for it to listen.
func (r *rig) startCPMS() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out := &syncBuffer{}
	done := make(chan error, 1)
	cmd := cli.NewRootCommand()
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"run", "--headless", "--log-level", "debug", "-c", r.configPath, "--socket", r.socketPath})
	go func() { done <- cmd.ExecuteContext(ctx) }()
	r.runCancel, r.runDone, r.runOut = cancel, done, out
	r.t.Cleanup(r.stopCPMS)

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), startupLine+r.socketPath) {
		select {
		case err := <-done:
			r.runCancel = nil
			cancel()
			_, stderr, _ := r.cli("config", "validate")
			r.t.Fatalf("cpms run exited at start: %v\n%s\n%s", err, out.String(), stderr)
		default:
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("cpms run did not start:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stopCPMS stops cpms run and waits for it. Safe to call twice.
func (r *rig) stopCPMS() {
	if r.runCancel == nil {
		return
	}
	r.stopCharger()
	r.runCancel()
	r.runCancel = nil
	select {
	case err := <-r.runDone:
		if err != nil {
			r.t.Errorf("cpms run returned %v", err)
		}
	case <-time.After(15 * time.Second):
		r.t.Errorf("cpms run did not shut down")
	}
	if r.t.Failed() {
		r.t.Logf("cpms run output (last 150 lines):\n%s", lastLines(r.runOut.String(), 150))
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// versionsURL is cpms's versions endpoint, handed to the eMSP out of band.
func (r *rig) versionsURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/ocpi/versions", r.ocpiPort)
}

// ocpiURL is a URL below cpms's OCPI root.
func (r *rig) ocpiURL(path string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/ocpi/%s", r.ocpiPort, strings.TrimPrefix(path, "/"))
}

// register runs the registration with the mock as the Sender and requires
// it to succeed.
func (r *rig) register() *emsp.Response {
	r.t.Helper()
	resp, err := r.emsp.Register(context.Background(), r.versionsURL(), rigTokenA)
	if err != nil {
		r.t.Fatalf("registering the mock eMSP: %v", err)
	}
	if resp.StatusCode != 1000 {
		r.t.Fatalf("registering the mock eMSP: HTTP %d, status_code %d %s", resp.HTTPStatus, resp.StatusCode, resp.StatusMessage)
	}
	return resp
}

// connectCharger dials the simulator into cpms with one connector per EVSE
// and waits until every EVSE is AVAILABLE.
func (r *rig) connectCharger(mutate ...func(*simulator.Options)) {
	r.t.Helper()
	opts := simulator.Options{
		URL:        fmt.Sprintf("ws://127.0.0.1:%d", r.ocppPort),
		ID:         chargerID,
		Connectors: r.opts.evses,
		IDTag:      defaultTag,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, m := range mutate {
		m(&opts)
	}
	sim, err := simulator.New(opts)
	if err != nil {
		r.t.Fatalf("simulator.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := sim.Connect(ctx); err != nil {
		cancel()
		r.t.Fatalf("simulator connect: %v", err)
	}
	r.sim, r.simCancel = sim, cancel
	r.waitStatus("every EVSE AVAILABLE", func(st socket.Status) bool {
		if !st.ChargePoint.Online || len(st.EVSEs) != r.opts.evses {
			return false
		}
		for _, e := range st.EVSEs {
			if e.Status != "AVAILABLE" {
				return false
			}
		}
		return true
	})
}

// stopCharger disconnects the simulator, if connected.
func (r *rig) stopCharger() {
	if r.sim == nil {
		return
	}
	r.simCancel()
	r.sim.Close()
	r.sim.Wait()
	r.sim = nil
}

// cli runs a one-shot cpms command against this rig's cpms run and returns
// its output and exit code.
func (r *rig) cli(args ...string) (stdout, stderr string, code int) {
	r.t.Helper()
	cmd := cli.NewRootCommand()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append(args, "-c", r.configPath, "--socket", r.socketPath))
	err := cmd.Execute()
	if err != nil {
		errOut.WriteString("cpms: " + err.Error() + "\n")
	}
	return out.String(), errOut.String(), cli.ExitCode(err)
}

// mustCLI runs a command that has to succeed.
func (r *rig) mustCLI(args ...string) string {
	r.t.Helper()
	stdout, stderr, code := r.cli(args...)
	if code != 0 {
		r.t.Fatalf("cpms %s exited %d: %s", strings.Join(args, " "), code, stderr)
	}
	return stdout
}

// status is `cpms status --json`.
func (r *rig) status() socket.Status {
	r.t.Helper()
	var st socket.Status
	if err := json.Unmarshal([]byte(r.mustCLI("status", "--json")), &st); err != nil {
		r.t.Fatalf("decoding status --json: %v", err)
	}
	return st
}

// waitStatus polls `cpms status` until cond holds.
func (r *rig) waitStatus(what string, cond func(socket.Status) bool) socket.Status {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := r.status()
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s; last status: %+v", what, st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startLocal starts a session at the charger itself, as someone holding the
// simulator's tag to the reader of connector n.
func (r *rig) startLocal(n int) {
	r.t.Helper()
	if err := r.sim.StartTransaction(context.Background(), n); err != nil {
		r.t.Fatalf("StartTransaction on connector %d: %v", n, err)
	}
}

// stopLocal ends the session on connector n at the charger.
func (r *rig) stopLocal(n int) {
	r.t.Helper()
	if err := r.sim.StopTransaction(context.Background(), n); err != nil {
		r.t.Fatalf("StopTransaction on connector %d: %v", n, err)
	}
}

// ctx is a context for one call to cpms.
func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

// syncBuffer lets the test read output while the command writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

package sessions_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
	"github.com/wolffseb/cli-cpms/internal/ocpi/sessions"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

// Token B is the partner's to choose, so it is made up here.
const tokenB = "emsp-token-b-0001"

// start is the fake clock's first reading, far from the real time.
var start = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

// partnerToken is the eMSP token the sessions of these tests are for.
var partnerToken = core.CdrToken{
	CountryCode: "NL", PartyID: "ABC", UID: "04A1B2C3D4", Type: "RFID", ContractID: "NL-ABC-C00012345-X",
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// request is one PUT or PATCH the fake partner got.
type request struct {
	method, path string
	header       http.Header
	body         map[string]any
	raw          string
}

func (r request) str(key string) string { s, _ := r.body[key].(string); return s }

// periods is the charging_periods of the body.
func (r request) periods() []map[string]any {
	var out []map[string]any
	list, _ := r.body["charging_periods"].([]any)
	for _, p := range list {
		out = append(out, p.(map[string]any))
	}
	return out
}

// energy is the sum of the ENERGY dimensions of the body's periods.
func (r request) energy() float64 {
	var sum float64
	for _, p := range r.periods() {
		for _, d := range p["dimensions"].([]any) {
			dim := d.(map[string]any)
			if dim["type"] == "ENERGY" {
				sum += dim["volume"].(float64)
			}
		}
	}
	return sum
}

// answer is what the partner says to one request. The zero value is success.
type answer struct {
	httpStatus int
	code       int
}

// fakeEMSP serves versions and version details (so that registration works),
// and records every PUT and PATCH on its Sessions receiver.
type fakeEMSP struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	requests []request
	answers  func(n int) answer
	hold     func(ctx context.Context)
	// noSessions leaves the sessions receiver out of the version details.
	noSessions bool
}

func newFakeEMSP(t *testing.T) *fakeEMSP {
	t.Helper()
	f := &fakeEMSP{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEMSP) versionsURL() string { return f.srv.URL + "/emsp/versions" }

func (f *fakeEMSP) sessionsURL() string { return f.srv.URL + "/emsp/2.3.0/sessions" }

func (f *fakeEMSP) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/emsp/versions":
		envelope(w, http.StatusOK, 1000, []map[string]string{{"version": ocpi.Version, "url": f.srv.URL + "/emsp/" + ocpi.Version}})
	case r.Method == http.MethodGet && r.URL.Path == "/emsp/"+ocpi.Version:
		endpoints := []map[string]string{
			{"identifier": "credentials", "role": "SENDER", "url": f.srv.URL + "/emsp/2.3.0/credentials"},
		}
		f.mu.Lock()
		noSessions := f.noSessions
		f.mu.Unlock()
		if !noSessions {
			endpoints = append(endpoints, map[string]string{"identifier": "sessions", "role": "RECEIVER", "url": f.sessionsURL()})
		}
		envelope(w, http.StatusOK, 1000, map[string]any{"version": ocpi.Version, "endpoints": endpoints})
	case (r.Method == http.MethodPut || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/emsp/2.3.0/sessions/"):
		f.serveSession(w, r)
	case r.Method == http.MethodDelete && r.URL.Path == "/emsp/2.3.0/credentials":
		envelope(w, http.StatusOK, 1000, nil)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeEMSP) serveSession(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	req := request{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), raw: string(raw)}
	_ = json.Unmarshal(raw, &req.body)

	f.mu.Lock()
	f.requests = append(f.requests, req)
	n := len(f.requests)
	answers, hold := f.answers, f.hold
	f.mu.Unlock()

	if hold != nil {
		hold(r.Context())
	}
	var a answer
	if answers != nil {
		a = answers(n)
	}
	if a.httpStatus == 0 {
		a.httpStatus = http.StatusOK
	}
	switch {
	case a.code != 0:
		envelope(w, a.httpStatus, a.code, nil)
	case a.httpStatus == http.StatusOK:
		envelope(w, http.StatusOK, 1000, nil)
	default:
		w.WriteHeader(a.httpStatus)
	}
}

func envelope(w http.ResponseWriter, httpStatus, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": data, "status_code": code, "status_message": "x", "timestamp": "2030-01-01T00:00:00Z",
	})
}

func (f *fakeEMSP) setAnswers(fn func(n int) answer) {
	f.mu.Lock()
	f.answers = fn
	f.mu.Unlock()
}

func (f *fakeEMSP) got() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.requests...)
}

// wait waits for n requests to have arrived and returns all so far.
func (f *fakeEMSP) wait(n int) []request {
	f.t.Helper()
	eventually(f.t, fmt.Sprintf("request number %d", n), func() bool { return len(f.got()) >= n })
	return f.got()
}

// probeCore is core as the sender sees it, with one seam: the bus can be
// flushed, which waits until the sender has handled every event published so
// far. The sender gets an unbuffered channel fed by the real one; the feeder
// only moves on once the sender is back at its select, so when the marker
// event (a heartbeat) has been delivered, every event before it has been
// handled.
type probeCore struct {
	*core.Service
	marker chan struct{}
	// inject delivers an event to the sender that core did not publish: a late
	// duplicate, as a bus that redelivers would make.
	inject chan core.Event
}

func (c *probeCore) Subscribe(name string) (<-chan core.Event, func()) {
	in, cancel := c.Service.Subscribe(name)
	out := make(chan core.Event)
	done := make(chan struct{})
	go func() {
		defer close(out)
		for {
			var e core.Event
			select {
			case ev, ok := <-in:
				if !ok {
					return
				}
				e = ev
			case e = <-c.inject:
			case <-done:
				return
			}
			select {
			case out <- e:
			case <-done:
				return
			}
			if e.Kind == core.EventHeartbeat {
				select {
				case c.marker <- struct{}{}:
				default:
				}
			}
		}
	}()
	var once sync.Once
	return out, func() { once.Do(func() { close(done); cancel() }) }
}

// rig is cpms's side: core on a fake clock, the real credentials module on an
// OCPI server, and the sender, in front of a fake partner.
type rig struct {
	t        *testing.T
	cfg      *config.Config
	clk      *clocktest.Clock
	core     *core.Service
	probe    *probeCore
	store    *statetest.Store
	emsp     *fakeEMSP
	reg      *credentials.Registrar
	ocpiHTTP *httptest.Server
	credsURL string
	sender   *sessions.Sender
	cancel   context.CancelFunc
	debounce time.Duration

	mu       sync.Mutex
	backoffs []int
}

func loadConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(filepath.Join("..", "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("loading config.example.yaml: %v", err)
	}
	// The rig unregisters with TOKEN_C, so it fixes one; the example leaves
	// ocpi.token_c out and cpms would generate it.
	cfg.OCPI.TokenC = "token-c-for-the-tests"
	return cfg
}

// newRig builds the rig and starts the sender, on the fake clock. The partner
// is not registered.
func newRig(t *testing.T, tune ...func(*config.Config)) *rig {
	t.Helper()
	cfg := loadConfig(t)
	for _, f := range tune {
		f(cfg)
	}
	r := &rig{t: t, cfg: cfg, clk: clocktest.New(start), emsp: newFakeEMSP(t), store: statetest.New(t),
		debounce: cfg.OCPI.Push.Debounce.Duration()}
	r.build()
	return r
}

// build (re)creates core and the sender over the same store, as a restart
// does; the OCPI server and the registration stay.
func (r *rig) build() {
	t, cfg := r.t, r.cfg
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r.core = core.New(cfg, core.WithClock(r.clk.Now), core.WithStore(r.store), core.WithLogger(log))
	t.Cleanup(r.core.Close)
	r.probe = &probeCore{Service: r.core, marker: make(chan struct{}, 1), inject: make(chan core.Event)}

	if r.reg == nil {
		r.reg = credentials.New(credentials.Options{
			Store:       r.store,
			TokenA:      cfg.OCPI.TokenA,
			TokenC:      cfg.OCPI.TokenC,
			CountryCode: cfg.OCPI.CountryCode, PartyID: cfg.OCPI.PartyID,
			BusinessName: cfg.OCPIBusinessName(),
			Log:          log,
		})
		server, err := ocpi.New(ocpi.Options{PublicBaseURL: cfg.OCPI.PublicBaseURL, Auth: r.reg.Authenticator(), Log: log})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.reg.Mount(server); err != nil {
			t.Fatal(err)
		}
		r.ocpiHTTP = httptest.NewServer(server)
		t.Cleanup(r.ocpiHTTP.Close)
		u, err := url.Parse(server.VersionURL())
		if err != nil {
			t.Fatal(err)
		}
		r.credsURL = r.ocpiHTTP.URL + u.Path + "/credentials"
	}
	r.startSender()
}

func (r *rig) startSender() {
	t := r.t
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := sessions.New(sessions.Options{
		Config: r.cfg, Core: r.probe, Registration: r.reg, Log: log,
		AfterFunc: func(d time.Duration, fn func()) sessions.Stopper { return r.clk.AfterFunc(d, fn) },
		Now:       r.clk.Now,
		// 1s, 2s, 4s, … without jitter, recorded.
		Backoff: func(retry int) time.Duration {
			r.mu.Lock()
			r.backoffs = append(r.backoffs, retry)
			r.mu.Unlock()
			return time.Second << (retry - 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.sender = s
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	s.Start(ctx)
	t.Cleanup(func() {
		cancel()
		waitCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := s.Wait(waitCtx); err != nil {
			t.Errorf("the sender did not stop: %v", err)
		}
	})
}

// restart stops the sender and core, and brings both up again over the same
// state file and the same partner registration: a cpms restart.
func (r *rig) restart() {
	r.t.Helper()
	r.cancel()
	waitCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := r.sender.Wait(waitCtx); err != nil {
		r.t.Fatalf("the sender did not stop: %v", err)
	}
	r.core.Close()
	r.build()
}

func (r *rig) backoffCalls() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.backoffs...)
}

func (r *rig) call(method, token string, body any) (int, int) {
	r.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, r.credsURL, rd)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(token)))
	resp, err := r.ocpiHTTP.Client().Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var env struct {
		StatusCode int `json:"status_code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&env)
	return resp.StatusCode, env.StatusCode
}

// register is the partner's handshake: POST /credentials with TOKEN_A.
func (r *rig) register() {
	r.t.Helper()
	httpStatus, code := r.call(http.MethodPost, r.cfg.OCPI.TokenA, map[string]any{
		"token": tokenB, "url": r.emsp.versionsURL(),
		"roles": []map[string]any{{
			"role": "EMSP", "party_id": "ABC", "country_code": "NL",
			"business_details": map[string]any{"name": "Fake eMSP"},
		}},
	})
	if httpStatus != http.StatusOK || code != 1000 {
		r.t.Fatalf("POST credentials: HTTP %d, status_code %d", httpStatus, code)
	}
}

func (r *rig) unregister() {
	r.t.Helper()
	httpStatus, code := r.call(http.MethodDelete, r.cfg.OCPI.TokenC, nil)
	if httpStatus != http.StatusOK || code != 1000 {
		r.t.Fatalf("DELETE credentials: HTTP %d, status_code %d", httpStatus, code)
	}
}

func (r *rig) cp() string { return r.cfg.Chargers[0].ID }

// startSession is a START_SESSION followed by the station's StartTransaction:
// the grant the command makes, then the transaction. It returns the session id.
func (r *rig) startSession(evse int, txID, ref string, meterStart int) string {
	r.t.Helper()
	e := r.cfg.Location.EVSEs[evse]
	r.core.GrantAuthorization(core.Authorization{
		IDTag: partnerToken.UID, Token: partnerToken, Method: core.AuthCommand, Reference: ref, EVSEUID: e.UID,
	}, core.TagGrantWindow)
	r.core.StartTransaction(r.cp(), core.TransactionStart{
		ID: txID, ConnectorID: e.OCPPConnectorID, IDTag: partnerToken.UID, MeterStart: meterStart, At: r.clk.Now(),
	})
	return txID
}

// reading is a MeterValues for the transaction: energy wh, taken at the
// clock's time.
func (r *rig) reading(evse int, txID string, wh int) {
	r.t.Helper()
	r.readingAt(evse, txID, wh, r.clk.Now())
}

// readingAt is a reading taken at a time of the test's choosing, for a burst
// that must stay inside one debounce window without moving the clock.
func (r *rig) readingAt(evse int, txID string, wh int, at time.Time) {
	r.t.Helper()
	r.core.RecordMeterValues(r.cp(), r.cfg.Location.EVSEs[evse].OCPPConnectorID, txID,
		core.MeterReading{At: at, EnergyWh: &wh})
}

func (r *rig) stop(txID string, meterStop int) {
	r.t.Helper()
	r.core.StopTransaction(r.cp(), txID, meterStop, "Local", r.clk.Now())
}

// settle returns once the sender has handled every event published before it.
func (r *rig) settle() {
	r.t.Helper()
	select {
	case <-r.probe.marker:
	default:
	}
	r.core.Heartbeat(r.cp())
	select {
	case <-r.probe.marker:
	case <-time.After(5 * time.Second):
		r.t.Fatal("the sender did not read the bus")
	}
}

// waitTimer waits until the sender has armed n timers on the fake clock.
func (r *rig) waitTimer(n int) {
	r.t.Helper()
	eventually(r.t, fmt.Sprintf("%d timers of the sender", n), func() bool { return r.clk.Pending() == n })
}

// flush waits for the debounce timer of one session and fires it.
func (r *rig) flush() {
	r.t.Helper()
	r.waitTimer(1)
	// The events behind the first one are on their way: let the sender take
	// them, so that what is sent is one send for all of them.
	r.settle()
	r.clk.Advance(r.debounce)
}

// idle waits until the sender's worker has finished the change whose timer
// fired and has nothing pending: no timer, no send under way. Only for a flow
// that ends in nothing; after a failed send the backoff keeps it pending.
func (r *rig) idle() {
	r.t.Helper()
	eventually(r.t, "the sender to be idle", func() bool { return r.sender.Status().Pending == 0 })
}

// quiet fails if the sender arms a timer or sends something within a moment:
// it has nothing to do.
func (r *rig) quiet(have int) {
	r.t.Helper()
	time.Sleep(100 * time.Millisecond)
	if n := r.clk.Pending(); n != 0 {
		r.t.Fatalf("%d timers armed, want none", n)
	}
	if n := len(r.emsp.got()); n != have {
		r.t.Fatalf("%d requests, want it to stay at %d", n, have)
	}
}

func (r *rig) sessionPath(id string) string {
	return "/emsp/2.3.0/sessions/" + r.cfg.OCPI.CountryCode + "/" + r.cfg.OCPI.PartyID + "/" + id
}

func (r *rig) authHeader() string {
	return "Token " + base64.StdEncoding.EncodeToString([]byte(tokenB))
}

// --- what the specification says a request has -----------------------------

var (
	// transport_and_format, DateTime: "formatted as string(25) following RFC
	// 3339 ... SHALL be in UTC ... Fractional seconds MAY be used".
	dateTimeRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z?$`)
	ciStringRe = regexp.MustCompile(`^[\x20-\x7e]+$`)
)

// isCiString reports whether v is a non-empty CiString of at most n characters.
func isCiString(v any, n int) bool {
	s, ok := v.(string)
	return ok && len(s) <= n && ciStringRe.MatchString(s)
}

func isDateTime(v any) bool {
	s, ok := v.(string)
	if !ok || len(s) > 25 || !dateTimeRe.MatchString(s) {
		return false
	}
	_, err := ocpi.ParseDateTime(s)
	return err == nil
}

// checkPeriods checks the ChargingPeriod objects of a body against
// mod_cdrs.asciidoc: start_date_time (DateTime) and dimensions (at least one,
// each with a CdrDimensionType and a number), in order.
func checkPeriods(t *testing.T, what string, periods []map[string]any) {
	t.Helper()
	types := map[string]bool{
		"CURRENT": true, "ENERGY": true, "ENERGY_EXPORT": true, "ENERGY_IMPORT": true, "MAX_CURRENT": true,
		"MIN_CURRENT": true, "MAX_POWER": true, "MIN_POWER": true, "PARKING_TIME": true, "POWER": true,
		"RESERVATION_TIME": true, "STATE_OF_CHARGE": true, "TIME": true,
	}
	var prev time.Time
	for i, p := range periods {
		if !isDateTime(p["start_date_time"]) {
			t.Errorf("%s: period %d start_date_time %v is not a DateTime", what, i, p["start_date_time"])
			continue
		}
		at, _ := ocpi.ParseDateTime(p["start_date_time"].(string))
		if i > 0 && !at.After(prev) {
			t.Errorf("%s: period %d starts at %v, not after the previous period's %v", what, i, at, prev)
		}
		prev = at
		dims, _ := p["dimensions"].([]any)
		if len(dims) == 0 {
			t.Errorf("%s: period %d has no dimensions (card. +)", what, i)
		}
		for _, d := range dims {
			dim, _ := d.(map[string]any)
			typ, _ := dim["type"].(string)
			if _, ok := dim["volume"].(float64); !ok || !types[typ] {
				t.Errorf("%s: period %d has the dimension %v", what, i, dim)
			}
		}
		for k := range p {
			if k != "start_date_time" && k != "dimensions" && k != "tariff_id" {
				t.Errorf("%s: period %d has the field %q, which a ChargingPeriod does not", what, i, k)
			}
		}
	}
}

// checkSession checks a PUT body against the Session table of
// mod_sessions.asciidoc ("Session Object"): every required field is there
// with its type and limits, and no field the object does not have.
func checkSession(t *testing.T, cfg *config.Config, req request) {
	t.Helper()
	b := req.body
	for _, k := range []string{
		"country_code", "party_id", "id", "start_date_time", "kwh", "cdr_token", "auth_method",
		"location_id", "evse_uid", "connector_id", "currency", "charging_periods", "status", "last_updated",
	} {
		if _, ok := b[k]; !ok {
			t.Errorf("PUT body lacks the required field %q: %s", k, req.raw)
		}
	}
	allowed := map[string]bool{
		"country_code": true, "party_id": true, "id": true, "start_date_time": true, "end_date_time": true, "kwh": true,
		"cdr_token": true, "auth_method": true, "authorization_reference": true, "location_id": true, "evse_uid": true,
		"connector_id": true, "meter_id": true, "currency": true, "charging_periods": true, "total_cost": true,
		"status": true, "last_updated": true,
	}
	for k := range b {
		if !allowed[k] {
			t.Errorf("PUT body has the field %q, which a Session does not: %s", k, req.raw)
		}
	}
	if b["country_code"] != cfg.OCPI.CountryCode || b["party_id"] != cfg.OCPI.PartyID {
		t.Errorf("country_code/party_id = %v/%v, want ours %s/%s", b["country_code"], b["party_id"], cfg.OCPI.CountryCode, cfg.OCPI.PartyID)
	}
	if !isCiString(b["country_code"], 2) || !isCiString(b["party_id"], 3) {
		t.Errorf("country_code %v or party_id %v is not a CiString(2)/(3)", b["country_code"], b["party_id"])
	}
	for _, k := range []string{"id", "location_id", "evse_uid", "connector_id"} {
		if !isCiString(b[k], 36) {
			t.Errorf("%s = %v is not a CiString(36)", k, b[k])
		}
	}
	if ref, ok := b["authorization_reference"]; ok && !isCiString(ref, 36) {
		t.Errorf("authorization_reference = %v is not a CiString(36)", ref)
	}
	for _, k := range []string{"start_date_time", "last_updated"} {
		if !isDateTime(b[k]) {
			t.Errorf("%s = %v is not an OCPI DateTime", k, b[k])
		}
	}
	if v, ok := b["end_date_time"]; ok && !isDateTime(v) {
		t.Errorf("end_date_time = %v is not an OCPI DateTime", v)
	}
	if _, ok := b["kwh"].(float64); !ok {
		t.Errorf("kwh = %v is not a number", b["kwh"])
	}
	if c, ok := b["currency"].(string); !ok || len(c) != 3 {
		t.Errorf("currency = %v is not an ISO 4217 code (string(3))", b["currency"])
	}
	switch b["status"] {
	case "ACTIVE", "COMPLETED", "INVALID", "PENDING", "RESERVATION":
	default:
		t.Errorf("status = %v is not a SessionStatus", b["status"])
	}
	switch b["auth_method"] {
	case "AUTH_REQUEST", "COMMAND", "WHITELIST":
	default:
		t.Errorf("auth_method = %v is not an AuthMethod", b["auth_method"])
	}
	tok, _ := b["cdr_token"].(map[string]any)
	// mod_cdrs.asciidoc, CdrToken: five required fields.
	for k, n := range map[string]int{"country_code": 2, "party_id": 3, "uid": 36, "type": 36, "contract_id": 36} {
		if !isCiString(tok[k], n) {
			t.Errorf("cdr_token.%s = %v is not a CiString(%d)", k, tok[k], n)
		}
	}
	if len(tok) != 5 {
		t.Errorf("cdr_token = %v, want exactly its five fields", tok)
	}
	if _, ok := b["charging_periods"].([]any); !ok {
		t.Errorf("charging_periods = %v, want a list (a PUT replaces the partner's)", b["charging_periods"])
	}
	checkPeriods(t, "PUT", req.periods())
}

// checkRouting checks the headers of a request to a functional module:
// transport_and_format.asciidoc, "Message Routing Headers": "the following
// four HTTP headers are to be added to any request/response to allow messages
// to be routed". From is us, to is the eMSP the credentials handshake named.
func checkRouting(t *testing.T, cfg *config.Config, req request) {
	t.Helper()
	for name, want := range map[string]string{
		"OCPI-from-country-code": cfg.OCPI.CountryCode, "OCPI-from-party-id": cfg.OCPI.PartyID,
		"OCPI-to-country-code": "NL", "OCPI-to-party-id": "ABC",
	} {
		if got := req.header.Get(name); got != want {
			t.Errorf("%s: header %s = %q, want %q", req.method, name, got, want)
		}
	}
	// transport_and_format.asciidoc, Unique message IDs: every request
	// SHALL contain a unique request ID and a correlation ID.
	if req.header.Get("X-Request-ID") == "" || req.header.Get("X-Correlation-ID") == "" {
		t.Errorf("%s: no X-Request-ID / X-Correlation-ID", req.method)
	}
	if ct := req.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s: Content-Type = %q, want application/json", req.method, ct)
	}
}

// checkAll holds every recorded request to the rules that apply to all of
// them: the URL shape, the routing headers, the object's id in the body, and
// last_updated strictly increasing per session as sent. A PATCH is only for a
// field the object has and always has last_updated.
func (r *rig) checkAll(reqs []request) {
	r.t.Helper()
	last := map[string]time.Time{}
	put := map[string]bool{}
	for i, req := range reqs {
		// mod_sessions.asciidoc, Receiver Interface: {sessions_endpoint_url}/{country_code}/{party_id}/{session_id}.
		parts := strings.Split(strings.TrimPrefix(req.path, "/emsp/2.3.0/sessions/"), "/")
		if len(parts) != 3 || parts[0] != r.cfg.OCPI.CountryCode || parts[1] != r.cfg.OCPI.PartyID {
			r.t.Errorf("request %d: path %s, want .../sessions/%s/%s/{session_id}", i, req.path, r.cfg.OCPI.CountryCode, r.cfg.OCPI.PartyID)
			continue
		}
		id := parts[2]
		checkRouting(r.t, r.cfg, req)
		if req.header.Get("Authorization") != r.authHeader() {
			r.t.Errorf("request %d: Authorization %q", i, req.header.Get("Authorization"))
		}
		switch req.method {
		case http.MethodPut:
			checkSession(r.t, r.cfg, req)
			// transport_and_format.asciidoc: the object-id in the URL must be
			// the id in the object.
			if req.body["id"] != id {
				r.t.Errorf("request %d: PUT to %s carries id %v", i, id, req.body["id"])
			}
			put[id] = true
		case http.MethodPatch:
			// mod_sessions.asciidoc, PATCH: "Any request to the PATCH method
			// SHALL contain the last_updated field."
			if !isDateTime(req.body["last_updated"]) {
				r.t.Errorf("request %d: PATCH without a last_updated DateTime: %s", i, req.raw)
			}
			if !put[id] {
				r.t.Errorf("request %d: PATCH of %s before any PUT of it", i, id)
			}
			for k := range req.body {
				switch k {
				case "kwh", "charging_periods", "status", "start_date_time", "end_date_time", "last_updated", "total_cost":
				default:
					r.t.Errorf("request %d: PATCH has %q, which is not a field that changes", i, k)
				}
			}
			// "If the request charging_periods list is omitted (or contains
			// an empty list), no changes SHALL be made": so not sent empty.
			if v, ok := req.body["charging_periods"]; ok {
				if l, _ := v.([]any); len(l) == 0 {
					r.t.Errorf("request %d: PATCH with an empty charging_periods", i)
				}
			}
			checkPeriods(r.t, "PATCH", req.periods())
			if _, ok := req.body["kwh"].(float64); !ok {
				r.t.Errorf("request %d: PATCH without kwh: %s", i, req.raw)
			}
		default:
			r.t.Errorf("request %d: %s", i, req.method)
		}
		if lu, err := ocpi.ParseDateTime(req.str("last_updated")); err == nil {
			// A retry of the same state may repeat it; nothing may go back.
			if prev, ok := last[id]; ok && lu.Before(prev) {
				r.t.Errorf("request %d: last_updated %v of %s is older than the %v sent before", i, lu, id, prev)
			}
			last[id] = lu
		}
	}
}

// state is the partner's view of a session, built from what it was sent:
// a PUT replaces it, a PATCH updates it and adds periods.
type view struct {
	body    map[string]any
	periods []map[string]any
}

func replay(reqs []request) map[string]*view {
	out := map[string]*view{}
	for _, req := range reqs {
		id := req.path[strings.LastIndex(req.path, "/")+1:]
		switch req.method {
		case http.MethodPut:
			out[id] = &view{body: req.body, periods: req.periods()}
		case http.MethodPatch:
			v := out[id]
			if v == nil {
				continue
			}
			merged := map[string]any{}
			for k, x := range v.body {
				merged[k] = x
			}
			for k, x := range req.body {
				if k != "charging_periods" {
					merged[k] = x
				}
			}
			v.body = merged
			v.periods = append(append([]map[string]any(nil), v.periods...), req.periods()...)
		}
	}
	return out
}

// energyOf is the sum of ENERGY over periods.
func energyOf(periods []map[string]any) float64 {
	return request{body: map[string]any{"charging_periods": toAny(periods)}}.energy()
}

func toAny(ps []map[string]any) []any {
	out := make([]any, len(ps))
	for i, p := range ps {
		out[i] = p
	}
	return out
}

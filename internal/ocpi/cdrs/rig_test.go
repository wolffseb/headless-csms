package cdrs_test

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/cdrs"
	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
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

// request is one POST the fake partner got.
type request struct {
	method, path string
	header       http.Header
	body         map[string]any
	raw          string
}

// answer is what the partner says to one POST. The zero value is a success:
// HTTP 201, status_code 1000, and a Location.
type answer struct {
	httpStatus int
	code       int
	// plain answers with this body instead of an OCPI envelope.
	plain string
	// noLocation leaves the Location header out of a success.
	noLocation bool
	// storeThenHang stores the CDR and then never answers, so that the
	// request times out: the partner has it, cpms does not know.
	storeThenHang bool
}

// fakeEMSP serves versions and version details (so that registration works),
// and records every POST on its CDRs receiver. Like a real receiver it keeps
// the CDRs it was sent, by id.
type fakeEMSP struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	requests []request
	stored   map[string]int // id -> how many times it was received
	answers  func(n int) answer
	// byID answers for one CDR id, ahead of answers; nil, or a nil result,
	// leaves it to answers.
	byID func(id string) *answer
	hold chan struct{}
	// aborted counts held requests the sender cancelled.
	aborted int
	// noCDRs leaves the cdrs receiver out of the version details.
	noCDRs bool
}

func newFakeEMSP(t *testing.T) *fakeEMSP {
	t.Helper()
	f := &fakeEMSP{t: t, stored: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEMSP) versionsURL() string { return f.srv.URL + "/emsp/versions" }

func (f *fakeEMSP) cdrsURL() string { return f.srv.URL + "/emsp/2.3.0/cdrs" }

func (f *fakeEMSP) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/emsp/versions":
		envelope(w, http.StatusOK, 1000, []map[string]string{{"version": ocpi.Version, "url": f.srv.URL + "/emsp/" + ocpi.Version}})
	case r.Method == http.MethodGet && r.URL.Path == "/emsp/"+ocpi.Version:
		endpoints := []map[string]string{
			{"identifier": "credentials", "role": "SENDER", "url": f.srv.URL + "/emsp/2.3.0/credentials"},
			{"identifier": "sessions", "role": "RECEIVER", "url": f.srv.URL + "/emsp/2.3.0/sessions"},
		}
		f.mu.Lock()
		noCDRs := f.noCDRs
		f.mu.Unlock()
		if !noCDRs {
			endpoints = append(endpoints, map[string]string{"identifier": "cdrs", "role": "RECEIVER", "url": f.cdrsURL()})
		}
		envelope(w, http.StatusOK, 1000, map[string]any{"version": ocpi.Version, "endpoints": endpoints})
	case r.Method == http.MethodPost && r.URL.Path == "/emsp/2.3.0/cdrs":
		f.serveCDR(w, r)
	case r.Method == http.MethodDelete && r.URL.Path == "/emsp/2.3.0/credentials":
		envelope(w, http.StatusOK, 1000, nil)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeEMSP) serveCDR(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	req := request{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), raw: string(raw)}
	_ = json.Unmarshal(raw, &req.body)
	id, _ := req.body["id"].(string)

	f.mu.Lock()
	f.requests = append(f.requests, req)
	n := len(f.requests)
	answers, byID, hold := f.answers, f.byID, f.hold
	f.mu.Unlock()

	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			// The sender gave up on the request.
			f.mu.Lock()
			f.aborted++
			f.mu.Unlock()
		}
	}
	var a answer
	if answers != nil {
		a = answers(n)
	}
	if byID != nil {
		if o := byID(id); o != nil {
			a = *o
		}
	}
	// A CDR the partner took is stored whatever it then answers, unless it
	// refused it.
	if a.code < 2000 && a.httpStatus < 300 || a.storeThenHang {
		f.mu.Lock()
		f.stored[id]++
		f.mu.Unlock()
	}
	if a.storeThenHang {
		<-r.Context().Done()
		return
	}
	if a.httpStatus == 0 {
		a.httpStatus = http.StatusCreated
	}
	if a.code == 0 {
		a.code = 1000
	}
	if a.plain != "" {
		w.WriteHeader(a.httpStatus)
		_, _ = io.WriteString(w, a.plain)
		return
	}
	if a.code < 2000 && a.httpStatus < 300 && !a.noLocation {
		w.Header().Set("Location", f.cdrsURL()+"/"+url.PathEscape(id))
	}
	envelope(w, a.httpStatus, a.code, nil)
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

// distinct is how many different CDR ids the partner holds.
func (f *fakeEMSP) distinct() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stored)
}

// count is how many times the partner received the CDR of an id.
func (f *fakeEMSP) count(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stored[id]
}

// wait waits for n requests to have arrived and returns all so far.
func (f *fakeEMSP) wait(n int) []request {
	f.t.Helper()
	eventually(f.t, fmt.Sprintf("request number %d", n), func() bool { return len(f.got()) >= n })
	return f.got()
}

// rig is cpms's side: core on a fake clock, the real credentials module on an
// OCPI server, and the sender, in front of a fake partner.
type rig struct {
	t        *testing.T
	cfg      *config.Config
	clk      *clocktest.Clock
	core     *core.Service
	store    *statetest.Store
	emsp     *fakeEMSP
	reg      *credentials.Registrar
	ocpiHTTP *httptest.Server
	credsURL string
	sender   *cdrs.Sender
	cancel   context.CancelFunc
	debounce time.Duration
	timeout  time.Duration

	logs   *syncBuffer
	tokenC string

	mu       sync.Mutex
	backoffs []int
	// backoffBase is the first wait of the recorded backoff; zero means 1s.
	backoffBase time.Duration
	// defaultBackoff makes the sender use its own backoff, capped by config.
	defaultBackoff bool
}

// syncBuffer is a log buffer safe for the sender's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func loadConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(filepath.Join("..", "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("loading config.example.yaml: %v", err)
	}
	// 0.35 per kWh in blocks of 10 Wh, 2.40 per hour in blocks of a minute, a
	// 0.50 start fee, 19 % VAT.
	cfg.OCPI.Tariff = &config.Tariff{
		ID: "STATIC-1", EnergyPrice: config.NewDecimal(3500), TimePrice: config.NewDecimal(24000),
		FlatFee: config.NewDecimal(5000), VAT: config.NewDecimal(190000), EnergyStepSize: 10, TimeStepSize: 60,
	}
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
		debounce: cfg.OCPI.Push.Debounce.Duration(), timeout: 5 * time.Second, logs: &syncBuffer{}}
	r.build()
	return r
}

// build (re)creates core and the sender over the same store, as a restart
// does; the OCPI server and the registration stay.
func (r *rig) build() {
	t, cfg := r.t, r.cfg
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.core = core.New(cfg, core.WithClock(r.clk.Now), core.WithStore(r.store), core.WithLogger(log))
	t.Cleanup(r.core.Close)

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
	r.startSender(log)
}

func (r *rig) startSender(log *slog.Logger) {
	t := r.t
	opts := cdrs.Options{
		Config: r.cfg, Core: r.core, Registration: r.reg, Log: log,
		AfterFunc:      func(d time.Duration, fn func()) cdrs.Stopper { return r.clk.AfterFunc(d, fn) },
		Now:            r.clk.Now,
		RequestTimeout: r.timeout,
	}
	if !r.defaultBackoff {
		// 1s, 2s, 4s, … without jitter, recorded.
		opts.Backoff = func(retry int) time.Duration {
			r.mu.Lock()
			r.backoffs = append(r.backoffs, retry)
			r.mu.Unlock()
			base := r.backoffBase
			if base == 0 {
				base = time.Second
			}
			return base << (retry - 1)
		}
	}
	s, err := cdrs.New(opts)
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
		Data       struct{ Token string } `json:"data"`
		StatusCode int                    `json:"status_code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&env)
	// The TOKEN_C cpms generated for this registration is the one that works.
	if env.Data.Token != "" {
		r.tokenC = env.Data.Token
	}
	return resp.StatusCode, env.StatusCode
}

func (r *rig) partnerCredentials() map[string]any {
	return map[string]any{
		"token": tokenB, "url": r.emsp.versionsURL(),
		"roles": []map[string]any{{
			"role": "EMSP", "party_id": "ABC", "country_code": "NL",
			"business_details": map[string]any{"name": "Fake eMSP"},
		}},
	}
}

// register is the partner's handshake: POST /credentials with TOKEN_A.
func (r *rig) register() {
	r.t.Helper()
	httpStatus, code := r.call(http.MethodPost, r.cfg.OCPI.TokenA, r.partnerCredentials())
	if httpStatus != http.StatusOK || code != 1000 {
		r.t.Fatalf("POST credentials: HTTP %d, status_code %d", httpStatus, code)
	}
}

// reregister is the partner updating its registration: PUT /credentials.
func (r *rig) reregister() {
	r.t.Helper()
	httpStatus, code := r.call(http.MethodPut, r.tokenC, r.partnerCredentials())
	if httpStatus != http.StatusOK || code != 1000 {
		r.t.Fatalf("PUT credentials: HTTP %d, status_code %d", httpStatus, code)
	}
}

func (r *rig) cp() string { return r.cfg.Chargers[0].ID }

// charge runs a whole session on the first EVSE and stops it: a START_SESSION
// grant, the StartTransaction, two meter readings, and the StopTransaction.
// It returns the CDR id, which is the session's.
func (r *rig) charge(txID, ref string) string {
	r.t.Helper()
	e := r.cfg.Location.EVSEs[0]
	r.core.GrantAuthorization(core.Authorization{
		IDTag: partnerToken.UID, Token: partnerToken, Method: core.AuthCommand, Reference: ref, EVSEUID: e.UID,
	}, core.TagGrantWindow)
	r.core.StartTransaction(r.cp(), core.TransactionStart{
		ID: txID, ConnectorID: e.OCPPConnectorID, IDTag: partnerToken.UID, MeterStart: 1000, At: r.clk.Now(),
	})
	for i, wh := range []int{2500, 4300} {
		r.clk.Advance(10 * time.Minute)
		r.core.RecordMeterValues(r.cp(), e.OCPPConnectorID, txID, core.MeterReading{At: r.clk.Now(), EnergyWh: &wh})
		_ = i
	}
	r.clk.Advance(5*time.Minute + 123*time.Millisecond)
	r.core.StopTransaction(r.cp(), txID, 8300, "Local", r.clk.Now())
	return txID
}

func (r *rig) cdr(id string) core.CDR {
	r.t.Helper()
	c, ok := r.core.CDR(id)
	if !ok {
		r.t.Fatalf("no CDR %q", id)
	}
	return c
}

// waitState waits for the CDR to be in a state.
func (r *rig) waitState(id string, state core.CDRSendState) core.CDR {
	r.t.Helper()
	eventually(r.t, fmt.Sprintf("CDR %s to be %s", id, state), func() bool { return r.cdr(id).Send.State == state })
	return r.cdr(id)
}

// pump advances the clock a little at a time until cond holds, for a test that
// does not care when exactly a timer fires.
func (r *rig) pump(what string, cond func() bool) {
	r.t.Helper()
	eventually(r.t, what, func() bool {
		r.clk.Advance(r.debounce)
		return cond()
	})
}

// waitTimer waits until the sender has armed n timers on the fake clock.
func (r *rig) waitTimer(n int) {
	r.t.Helper()
	eventually(r.t, fmt.Sprintf("%d timers of the sender", n), func() bool { return r.clk.Pending() == n })
}

// firstAttempt waits for the timer of the first attempt and fires it.
func (r *rig) firstAttempt() {
	r.t.Helper()
	r.waitTimer(1)
	r.clk.Advance(r.debounce)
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

func (r *rig) authHeader() string {
	return "Token " + base64.StdEncoding.EncodeToString([]byte(tokenB))
}

func (r *rig) logged(sub string) bool { return strings.Contains(r.logs.String(), sub) }

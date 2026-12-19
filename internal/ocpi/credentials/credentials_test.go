package credentials_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
	"github.com/wolffseb/cli-cpms/internal/state"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

// Token B is the counterparty's to choose, so it is made up here rather than
// read from config.
const (
	tokenB    = "emsp-token-b-0001"
	newTokenB = "emsp-token-b-0002"
)

// fakeEMSP is the counterparty: it serves versions and version details and
// records every request.
type fakeEMSP struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	requests []emspRequest
	// versionsAnswer, when set, replaces the versions endpoint's answer.
	versionsAnswer func(w http.ResponseWriter)
	// version is the one version offered; default 2.3.0.
	version string
	// noLocations leaves the locations receiver out of version details.
	noLocations bool
	// deleteAnswer, when set, runs in place of the answer to DELETE credentials.
	deleteAnswer func(w http.ResponseWriter)
}

type emspRequest struct {
	method, path, auth string
	// routing is the four routing headers as "from>to", e.g. "DE*EXA>NL*ABC";
	// "" when none was sent.
	routing string
}

func newFakeEMSP(t *testing.T) *fakeEMSP {
	t.Helper()
	f := &fakeEMSP{t: t, version: ocpi.Version}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEMSP) versionsURL() string { return f.srv.URL + "/emsp/versions" }

func (f *fakeEMSP) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	routing := ""
	if h := r.Header; h.Get(ocpi.HeaderFromCountryCode)+h.Get(ocpi.HeaderFromPartyID)+h.Get(ocpi.HeaderToCountryCode)+h.Get(ocpi.HeaderToPartyID) != "" {
		routing = h.Get(ocpi.HeaderFromCountryCode) + "*" + h.Get(ocpi.HeaderFromPartyID) + ">" + h.Get(ocpi.HeaderToCountryCode) + "*" + h.Get(ocpi.HeaderToPartyID)
	}
	f.requests = append(f.requests, emspRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), routing: routing})
	answer, version, noLocations := f.versionsAnswer, f.version, f.noLocations
	deleteAnswer := f.deleteAnswer
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/emsp/versions":
		if answer != nil {
			answer(w)
			return
		}
		writeEnvelope(w, []map[string]string{{"version": version, "url": f.srv.URL + "/emsp/" + version}})
	case r.Method == http.MethodGet && r.URL.Path == "/emsp/"+ocpi.Version:
		endpoints := []map[string]string{
			{"identifier": "credentials", "role": "SENDER", "url": f.srv.URL + "/emsp/2.3.0/credentials"},
			{"identifier": "tokens", "role": "SENDER", "url": f.srv.URL + "/emsp/2.3.0/tokens"},
		}
		if !noLocations {
			endpoints = append(endpoints, map[string]string{"identifier": "locations", "role": "RECEIVER", "url": f.srv.URL + "/emsp/2.3.0/locations"})
		}
		writeEnvelope(w, map[string]any{"version": ocpi.Version, "endpoints": endpoints})
	case r.Method == http.MethodDelete && r.URL.Path == "/emsp/2.3.0/credentials":
		if deleteAnswer != nil {
			deleteAnswer(w)
			return
		}
		writeEnvelope(w, nil)
	default:
		http.NotFound(w, r)
	}
}

func writeEnvelope(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": data, "status_code": 1000, "status_message": "Success", "timestamp": "2026-10-22T10:00:00Z",
	})
}

func (f *fakeEMSP) got() []emspRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]emspRequest(nil), f.requests...)
}

// syncBuffer is a log sink the race detector is happy with.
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

// harness is our side: an OCPI server with the credentials module, as cpms
// run wires it, over a real state file.
type harness struct {
	t      *testing.T
	cfg    *config.Config
	store  *statetest.Store
	reg    *credentials.Registrar
	server *ocpi.Server
	http   *httptest.Server
	logs   *syncBuffer
	// gate lets a test hold one request between the Authenticator and its
	// handler.
	gate *gatedAuth
}

func exampleConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(filepath.Join("..", "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("loading config.example.yaml: %v", err)
	}
	// Most tests here predate the generated TOKEN_C and pin the handshake
	// with a fixed one, so they set ocpi.token_c, which the example leaves
	// out. The generated harness (see generated) clears it again.
	cfg.OCPI.TokenC = "token-c-for-the-tests"
	return cfg
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessOn(t, statetest.New(t), &syncBuffer{})
}

// newHarnessOn builds our side over an existing store, which is how a test
// restarts cpms.
func newHarnessOn(t *testing.T, store *statetest.Store, logs *syncBuffer, edit ...func(*credentials.Options)) *harness {
	t.Helper()
	cfg := exampleConfig(t)
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	opts := credentials.Options{
		Store:        store,
		TokenA:       cfg.OCPI.TokenA,
		TokenC:       cfg.OCPI.TokenC,
		CountryCode:  cfg.OCPI.CountryCode,
		PartyID:      cfg.OCPI.PartyID,
		BusinessName: cfg.OCPIBusinessName(),
		Log:          log,
	}
	for _, e := range edit {
		e(&opts)
	}
	reg := credentials.New(opts)
	gate := &gatedAuth{inner: reg.Authenticator()}
	s, err := ocpi.New(ocpi.Options{PublicBaseURL: cfg.OCPI.PublicBaseURL, Auth: gate, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Mount(s); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s)
	t.Cleanup(h.Close)
	return &harness{t: t, cfg: cfg, store: store, reg: reg, server: s, http: h, logs: logs, gate: gate}
}

type reply struct {
	status int
	header http.Header
	env    struct {
		Data          json.RawMessage `json:"data"`
		StatusCode    int             `json:"status_code"`
		StatusMessage string          `json:"status_message"`
	}
}

// do calls our server at path below the version root ("credentials") or at
// "versions", with token.
func (h *harness) do(method, path, token string, body any) reply {
	h.t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	case io.Reader:
		r = b
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	url := h.server.VersionURL() + "/" + path
	if path == "versions" {
		url = h.server.VersionsURL()
	}
	// The advertised host is the example's LAN address; the test server is
	// local, so only the path is kept.
	url = h.http.URL + strings.TrimPrefix(url, strings.TrimSuffix(h.cfg.OCPI.PublicBaseURL, mustPath(h.t, h.cfg.OCPI.PublicBaseURL)))
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(token)))
	resp, err := h.http.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := reply{status: resp.StatusCode, header: resp.Header}
	if err := json.Unmarshal(raw, &out.env); err != nil {
		h.t.Fatalf("%s %s: not an envelope: %v\n%s", method, path, err, raw)
	}
	return out
}

func mustPath(t *testing.T, raw string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req.URL.Path
}

// theirCredentials is what the counterparty POSTs.
func theirCredentials(token, versionsURL string) map[string]any {
	return map[string]any{
		"token": token,
		"url":   versionsURL,
		"roles": []map[string]any{{
			"role": "EMSP", "party_id": "ABC", "country_code": "NL",
			"business_details": map[string]any{"name": "Fake eMSP", "website": "https://emsp.example"},
		}},
	}
}

// register runs the handshake and fails the test unless it succeeds.
func (h *harness) register(emsp *fakeEMSP) {
	h.t.Helper()
	r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
	if r.status != http.StatusOK || r.env.StatusCode != 1000 {
		h.t.Fatalf("POST credentials: HTTP %d, status_code %d (%s)", r.status, r.env.StatusCode, r.env.StatusMessage)
	}
}

// onDisk reads state.json the way a restarted cpms would.
func (h *harness) onDisk() state.State {
	h.t.Helper()
	st, err := state.Open(h.store.Path())
	if err != nil {
		h.t.Fatal(err)
	}
	return st.Get()
}

func (h *harness) noStateFile() {
	h.t.Helper()
	if _, err := os.Stat(h.store.Path()); !errors.Is(err, fs.ErrNotExist) {
		h.t.Errorf("state.json was written (stat: %v)", err)
	}
}

type theirView struct {
	Token string `json:"token"`
	URL   string `json:"url"`
	Roles []struct {
		Role            string `json:"role"`
		PartyID         string `json:"party_id"`
		CountryCode     string `json:"country_code"`
		BusinessDetails struct {
			Name string `json:"name"`
		} `json:"business_details"`
	} `json:"roles"`
}

func decodeCreds(t *testing.T, r reply) theirView {
	t.Helper()
	var v theirView
	if err := json.Unmarshal(r.env.Data, &v); err != nil {
		t.Fatalf("decoding credentials: %v", err)
	}
	return v
}

func TestRegisterHappyPath(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
	if r.status != http.StatusOK || r.env.StatusCode != 1000 {
		t.Fatalf("POST: HTTP %d, status_code %d (%s)", r.status, r.env.StatusCode, r.env.StatusMessage)
	}

	ours := decodeCreds(t, r)
	if ours.Token != h.cfg.OCPI.TokenC {
		t.Errorf("token in our answer is not TOKEN_C")
	}
	if ours.URL != h.server.VersionsURL() {
		t.Errorf("url = %q, want %q", ours.URL, h.server.VersionsURL())
	}
	if len(ours.Roles) != 1 {
		t.Fatalf("roles = %+v, want one", ours.Roles)
	}
	role := ours.Roles[0]
	if role.Role != "CPO" || role.PartyID != h.cfg.OCPI.PartyID || role.CountryCode != h.cfg.OCPI.CountryCode ||
		role.BusinessDetails.Name != h.cfg.OCPIBusinessName() {
		t.Errorf("role = %+v", role)
	}

	// We called back: versions, then the details, both with TOKEN_B.
	got := emsp.got()
	wantAuth := "Token " + base64.StdEncoding.EncodeToString([]byte(tokenB))
	if len(got) != 2 || got[0].path != "/emsp/versions" || got[1].path != "/emsp/2.3.0" {
		t.Fatalf("eMSP got %+v, want GET versions then GET details", got)
	}
	for _, req := range got {
		if req.method != http.MethodGet || req.auth != wantAuth {
			t.Errorf("eMSP got %s %s with the wrong token", req.method, req.path)
		}
	}

	reg := h.onDisk().OCPI
	if reg == nil {
		t.Fatal("state.json holds no registration")
	}
	if reg.TokenB != tokenB || reg.VersionsURL != emsp.versionsURL() || reg.Version != ocpi.Version {
		t.Errorf("stored registration = %+v", reg)
	}
	if len(reg.Endpoints) != 3 {
		t.Errorf("stored endpoints = %+v, want the 3 offered", reg.Endpoints)
	}
	if len(reg.Roles) != 1 || reg.Roles[0] != (state.PartyRole{CountryCode: "NL", PartyID: "ABC", Role: "EMSP"}) {
		t.Errorf("stored roles = %+v", reg.Roles)
	}
	if reg.RegisteredAt.IsZero() {
		t.Error("registered_at is not set")
	}
}

func TestTokensSwapOnRegistration(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	// Before: TOKEN_A gets in, TOKEN_C does not.
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenA, nil); r.status != http.StatusOK {
		t.Errorf("TOKEN_A before registration: HTTP %d", r.status)
	}
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenC, nil); r.status != http.StatusUnauthorized {
		t.Errorf("TOKEN_C before registration: HTTP %d, want 401", r.status)
	}

	h.register(emsp)

	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenA, nil); r.status != http.StatusUnauthorized {
		t.Errorf("TOKEN_A after registration: HTTP %d, want 401", r.status)
	}
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenC, nil); r.status != http.StatusOK {
		t.Errorf("TOKEN_C after registration: HTTP %d, want 200", r.status)
	}
	// Token B is theirs, for us to use: it opens nothing here.
	if r := h.do(http.MethodGet, "versions", tokenB, nil); r.status != http.StatusUnauthorized {
		t.Errorf("TOKEN_B on our side: HTTP %d, want 401", r.status)
	}
}

func TestAuthenticatorGrantsByState(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	auth := h.reg.Authenticator()

	if a := auth.Access(h.cfg.OCPI.TokenA); a != ocpi.AccessRegistration {
		t.Errorf("TOKEN_A unregistered = %s", a)
	}
	if a := auth.Access(h.cfg.OCPI.TokenC); a != ocpi.AccessNone {
		t.Errorf("TOKEN_C unregistered = %s", a)
	}
	h.register(emsp)
	if a := auth.Access(h.cfg.OCPI.TokenA); a != ocpi.AccessNone {
		t.Errorf("TOKEN_A registered = %s", a)
	}
	if a := auth.Access(h.cfg.OCPI.TokenC); a != ocpi.AccessModules {
		t.Errorf("TOKEN_C registered = %s", a)
	}
}

func TestGetAnswersWithTheCallersToken(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	r := h.do(http.MethodGet, "credentials", h.cfg.OCPI.TokenA, nil)
	if r.status != http.StatusOK || decodeCreds(t, r).Token != h.cfg.OCPI.TokenA {
		t.Errorf("GET before registration: HTTP %d, not TOKEN_A", r.status)
	}
	h.register(emsp)
	r = h.do(http.MethodGet, "credentials", h.cfg.OCPI.TokenC, nil)
	if r.status != http.StatusOK || decodeCreds(t, r).Token != h.cfg.OCPI.TokenC {
		t.Errorf("GET after registration: HTTP %d, not TOKEN_C", r.status)
	}
}

func TestSecondPostIs405(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)
	before, calls := h.onDisk(), len(emsp.got())

	r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenC, theirCredentials(newTokenB, emsp.versionsURL()))
	if r.status != http.StatusMethodNotAllowed {
		t.Fatalf("second POST: HTTP %d, want 405", r.status)
	}
	if allow := r.header.Get("Allow"); allow != "GET, PUT, DELETE" {
		t.Errorf("Allow = %q", allow)
	}
	if after := h.onDisk(); after.OCPI.TokenB != before.OCPI.TokenB || !after.OCPI.RegisteredAt.Equal(before.OCPI.RegisteredAt) {
		t.Errorf("state changed: %+v -> %+v", before.OCPI, after.OCPI)
	}
	if n := len(emsp.got()); n != calls {
		t.Errorf("the eMSP was called back %d more times", n-calls)
	}
}

func TestConcurrentPostsRegisterOnce(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	registered := make(chan bool, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
			registered <- r.status == http.StatusOK && r.env.StatusCode == 1000
		}()
	}
	wg.Wait()
	close(registered)

	count := 0
	for ok := range registered {
		if ok {
			count++
		}
	}
	// The loser was refused as busy (2000), saw the registration (405) or was
	// refused TOKEN_A because it was already gone (401); it never registers
	// twice.
	if count != 1 {
		t.Errorf("%d POSTs registered, want exactly one", count)
	}
	if n := len(emsp.got()); n != 2 {
		t.Errorf("eMSP was called %d times, want one handshake (2)", n)
	}
}

func TestPutUpdatesTheRegistration(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)
	first := h.onDisk().OCPI
	calls := len(emsp.got())

	r := h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenC, theirCredentials(newTokenB, emsp.versionsURL()))
	if r.status != http.StatusOK || r.env.StatusCode != 1000 {
		t.Fatalf("PUT: HTTP %d, status_code %d (%s)", r.status, r.env.StatusCode, r.env.StatusMessage)
	}
	// By decision, TOKEN_C stays what config says.
	if decodeCreds(t, r).Token != h.cfg.OCPI.TokenC {
		t.Error("PUT did not answer with TOKEN_C")
	}

	got := emsp.got()[calls:]
	wantAuth := "Token " + base64.StdEncoding.EncodeToString([]byte(newTokenB))
	if len(got) != 2 {
		t.Fatalf("PUT made %d calls back, want 2", len(got))
	}
	for _, req := range got {
		if req.auth != wantAuth {
			t.Errorf("PUT called back %s with the old token", req.path)
		}
	}

	reg := h.onDisk().OCPI
	if reg.TokenB != newTokenB {
		t.Error("state.json still holds the old token B")
	}
	if !reg.RegisteredAt.Equal(first.RegisteredAt) {
		t.Errorf("registered_at moved from %s to %s", first.RegisteredAt, reg.RegisteredAt)
	}
	// TOKEN_C still works afterwards.
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenC, nil); r.status != http.StatusOK {
		t.Errorf("TOKEN_C after PUT: HTTP %d", r.status)
	}
}

func TestPutFailureKeepsTheOldRegistration(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)

	emsp.mu.Lock()
	emsp.versionsAnswer = func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }
	emsp.mu.Unlock()
	r := h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenC, theirCredentials(newTokenB, emsp.versionsURL()))
	if r.env.StatusCode != 3001 {
		t.Errorf("PUT against a broken eMSP: status_code %d, want 3001", r.env.StatusCode)
	}
	if reg := h.onDisk().OCPI; reg == nil || reg.TokenB != tokenB {
		t.Errorf("registration after a failed PUT = %+v, want the old one", reg)
	}
}

func TestPutBeforeRegistrationIs405(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	r := h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
	if r.status != http.StatusMethodNotAllowed {
		t.Fatalf("PUT before registration: HTTP %d, want 405", r.status)
	}
	if len(emsp.got()) != 0 {
		t.Error("PUT before registration called the eMSP")
	}
	h.noStateFile()
}

func TestDeleteUnregisters(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)

	r := h.do(http.MethodDelete, "credentials", h.cfg.OCPI.TokenC, nil)
	if r.status != http.StatusOK || r.env.StatusCode != 1000 {
		t.Fatalf("DELETE: HTTP %d, status_code %d", r.status, r.env.StatusCode)
	}
	if h.onDisk().OCPI != nil {
		t.Error("state.json still holds the registration")
	}
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenA, nil); r.status != http.StatusOK {
		t.Errorf("TOKEN_A after DELETE: HTTP %d, want 200", r.status)
	}
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenC, nil); r.status != http.StatusUnauthorized {
		t.Errorf("TOKEN_C after DELETE: HTTP %d, want 401", r.status)
	}
	// And the counterparty can register again.
	h.register(emsp)
}

func TestDeleteBeforeRegistrationIs405(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	r := h.do(http.MethodDelete, "credentials", h.cfg.OCPI.TokenA, nil)
	if r.status != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE before registration: HTTP %d, want 405", r.status)
	}
	if allow := r.header.Get("Allow"); allow != "GET, POST" {
		t.Errorf("Allow = %q", allow)
	}
	h.noStateFile()
}

func TestRegistrationFailsWhenTheyCannotBeUsed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		answer func(w http.ResponseWriter)
		down   bool
	}{
		{name: "down", down: true},
		{name: "HTTP 500", answer: func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }},
		{name: "non-1000 envelope", answer: func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status_code":2000,"status_message":"Unauthorized","timestamp":"2026-10-22T10:00:00Z"}`)
		}},
		{name: "not a version list", answer: func(w http.ResponseWriter) { writeEnvelope(w, map[string]string{"a": "b"}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, emsp := newHarness(t), newFakeEMSP(t)
			emsp.versionsAnswer = tc.answer
			versionsURL := emsp.versionsURL()
			if tc.down {
				emsp.srv.Close()
			}

			r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, versionsURL))
			if r.env.StatusCode != 3001 {
				t.Errorf("status_code %d (%s), want 3001", r.env.StatusCode, r.env.StatusMessage)
			}
			h.noStateFile()
			if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenA, nil); r.status != http.StatusOK {
				t.Errorf("TOKEN_A after a failed registration: HTTP %d", r.status)
			}
		})
	}
}

func TestRegistrationTimesOutOnASlowPeer(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	emsp.versionsAnswer = func(http.ResponseWriter) { <-release }

	// The inbound request's own deadline bounds the call back, so the test
	// does not wait out the client's 10 s default.
	body, _ := json.Marshal(theirCredentials(tokenB, emsp.versionsURL()))
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, h.server.VersionURL()+"/credentials", bytes.NewReader(body))
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(h.cfg.OCPI.TokenA)))
	rec := httptest.NewRecorder()
	start := time.Now()
	h.server.ServeHTTP(rec, req)

	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("POST took %s against a peer that never answers", d)
	}
	var env struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.StatusCode != 3001 {
		t.Errorf("status_code %d (%v), want 3001; body %s", env.StatusCode, err, rec.Body)
	}
	h.noStateFile()
}

func TestRegistrationWithoutVersion230Is3002(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	emsp.version = "2.2.1"

	r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
	if r.env.StatusCode != 3002 {
		t.Errorf("status_code %d (%s), want 3002", r.env.StatusCode, r.env.StatusMessage)
	}
	h.noStateFile()
}

func TestRegistrationWithoutLocationsReceiverWarns(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	emsp.noLocations = true

	h.register(emsp)
	if h.onDisk().OCPI == nil {
		t.Fatal("pull-only registration was not stored")
	}
	if !strings.Contains(h.logs.String(), "level=WARN") || !strings.Contains(h.logs.String(), "no locations receiver") {
		t.Errorf("no warning about the missing locations receiver:\n%s", h.logs)
	}
}

func TestInvalidCredentialsAre2001(t *testing.T) {
	t.Parallel()

	valid := func(edit func(map[string]any)) map[string]any {
		c := theirCredentials(tokenB, "http://emsp.invalid/versions")
		edit(c)
		return c
	}
	cases := []struct {
		name string
		body any
	}{
		{"missing token", valid(func(c map[string]any) { delete(c, "token") })},
		{"65-char token", valid(func(c map[string]any) { c["token"] = strings.Repeat("b", 65) })},
		{"token with a space", valid(func(c map[string]any) { c["token"] = "token b" })},
		{"relative url", valid(func(c map[string]any) { c["url"] = "/emsp/versions" })},
		{"empty roles", valid(func(c map[string]any) { c["roles"] = []any{} })},
		{"role without party", valid(func(c map[string]any) { c["roles"] = []any{map[string]any{"role": "EMSP"}} })},
		{"not JSON", "{"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, tc.body)
			// status_codes.asciidoc § Status codes: 400 only "When a message
			// does not contain a valid JSON string"; to syntactically valid
			// JSON "an HTTP error status code MUST NOT be returned".
			wantHTTP := http.StatusOK
			if tc.name == "not JSON" {
				wantHTTP = http.StatusBadRequest
			}
			if r.status != wantHTTP || r.env.StatusCode != 2001 {
				t.Errorf("HTTP %d, status_code %d (%s); want %d, 2001", r.status, r.env.StatusCode, r.env.StatusMessage, wantHTTP)
			}
			h.noStateFile()
		})
	}
}

func TestA64CharTokenIsAccepted(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	token := strings.Repeat("b", 64)
	r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(token, emsp.versionsURL()))
	if r.status != http.StatusOK || r.env.StatusCode != 1000 {
		t.Errorf("64-char token: HTTP %d, status_code %d (%s)", r.status, r.env.StatusCode, r.env.StatusMessage)
	}
}

func TestStateWriteFailureRegistersNothing(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.store.Fail(true)

	r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
	// A server error (3xxx) is still an OCPI answer: "an HTTP error status code
	// MUST NOT be returned" (status_codes.asciidoc § Status codes).
	if r.status != http.StatusOK || r.env.StatusCode != 3000 {
		t.Errorf("HTTP %d, status_code %d; want 200, 3000", r.status, r.env.StatusCode)
	}
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenC, nil); r.status != http.StatusUnauthorized {
		t.Errorf("TOKEN_C after a failed write: HTTP %d, want 401", r.status)
	}
}

func TestRegistrationSurvivesARestart(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)

	// A fresh process: a new store read from the same file, a new server.
	again := newHarnessOn(t, statetest.Open(t, h.store.Path()), &syncBuffer{})
	if r := again.do(http.MethodGet, "versions", again.cfg.OCPI.TokenC, nil); r.status != http.StatusOK {
		t.Errorf("TOKEN_C after restart: HTTP %d, want 200", r.status)
	}
	if r := again.do(http.MethodGet, "versions", again.cfg.OCPI.TokenA, nil); r.status != http.StatusUnauthorized {
		t.Errorf("TOKEN_A after restart: HTTP %d, want 401", r.status)
	}
}

func TestUnregisterForgetsAndTellsThem(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)
	calls := len(emsp.got())

	got, err := h.reg.Unregister(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Party != "NL*ABC" || got.NotifyError != "" {
		t.Errorf("Unregister = %+v", got)
	}
	if h.onDisk().OCPI != nil {
		t.Error("state.json still holds the registration")
	}
	told := emsp.got()[calls:]
	wantAuth := "Token " + base64.StdEncoding.EncodeToString([]byte(tokenB))
	if len(told) != 1 || told[0].method != http.MethodDelete || told[0].path != "/emsp/2.3.0/credentials" || told[0].auth != wantAuth {
		t.Errorf("eMSP got %+v, want one DELETE on its credentials with TOKEN_B", told)
	}
	if r := h.do(http.MethodGet, "versions", h.cfg.OCPI.TokenA, nil); r.status != http.StatusOK {
		t.Errorf("TOKEN_A after Unregister: HTTP %d", r.status)
	}

	if _, err := h.reg.Unregister(context.Background()); !credentials.ErrNotRegistered(err) {
		t.Errorf("second Unregister = %v, want not registered", err)
	}
}

func TestUnregisterForgetsEvenWhenTheyAreDown(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)
	emsp.srv.Close()

	got, err := h.reg.Unregister(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.NotifyError == "" {
		t.Error("NotifyError is empty although the eMSP is down")
	}
	if h.onDisk().OCPI != nil {
		t.Error("state.json still holds the registration")
	}
}

func TestClientUsesTheStoredTokenB(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)
	calls := len(emsp.got())

	if _, err := h.reg.Client().Get(context.Background(), emsp.versionsURL()); err != nil {
		t.Fatal(err)
	}
	if got := emsp.got()[calls:]; len(got) != 1 || got[0].auth != "Token "+base64.StdEncoding.EncodeToString([]byte(tokenB)) {
		t.Errorf("Client sent %+v, want TOKEN_B", got)
	}
}

func TestNoTokenInTheLogs(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	// Every path that logs: a failure, a success, an update, an
	// unregistration, all at debug level.
	emsp.version = "2.2.1"
	h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
	emsp.mu.Lock()
	emsp.version, emsp.noLocations = ocpi.Version, true
	emsp.mu.Unlock()
	h.register(emsp)
	h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenC, theirCredentials(newTokenB, emsp.versionsURL()))
	if _, err := h.reg.Unregister(context.Background()); err != nil {
		t.Fatal(err)
	}

	logs := h.logs.String()
	if !strings.Contains(logs, "ocpi registered") {
		t.Fatalf("the logs do not cover the flow:\n%s", logs)
	}
	for _, tok := range []string{h.cfg.OCPI.TokenA, h.cfg.OCPI.TokenC, tokenB, newTokenB} {
		for _, form := range []string{tok, base64.StdEncoding.EncodeToString([]byte(tok))} {
			if strings.Contains(logs, form) {
				t.Errorf("a token appears in the logs:\n%s", logs)
			}
		}
	}
}

func TestPartyAndPushEndpoint(t *testing.T) {
	t.Parallel()
	reg := &state.OCPIRegistration{
		Roles: []state.PartyRole{
			{CountryCode: "DE", PartyID: "ABC", Role: "EMSP"},
			{CountryCode: "DE", PartyID: "ABC", Role: "NSP"},
			{CountryCode: "NL", PartyID: "XYZ", Role: "EMSP"},
		},
		Endpoints: []state.Endpoint{
			{Identifier: "locations", Role: "SENDER", URL: "http://x/sender"},
			{Identifier: "locations", Role: "RECEIVER", URL: "http://x/receiver"},
		},
	}
	if got := credentials.Party(reg); got != "DE*ABC, NL*XYZ" {
		t.Errorf("Party = %q", got)
	}
	if got, ok := credentials.PushEndpoint(reg); !ok || got != "http://x/receiver" {
		t.Errorf("PushEndpoint = %q, %v", got, ok)
	}
}

// The sessions receiver is the RECEIVER one, not the SENDER; and the party the
// routing headers are addressed to is the EMSP role.
func TestSessionsEndpointAndEMSPRole(t *testing.T) {
	t.Parallel()
	reg := &state.OCPIRegistration{
		Roles: []state.PartyRole{
			{CountryCode: "DE", PartyID: "HUB", Role: "HUB"},
			{CountryCode: "nl", PartyID: "ABC", Role: "emsp"},
		},
		Endpoints: []state.Endpoint{
			{Identifier: "sessions", Role: "SENDER", URL: "http://x/sender"},
			{Identifier: "locations", Role: "RECEIVER", URL: "http://x/locations"},
			{Identifier: "sessions", Role: "RECEIVER", URL: "http://x/sessions"},
		},
	}
	if got, ok := credentials.SessionsEndpoint(reg); !ok || got != "http://x/sessions" {
		t.Errorf("SessionsEndpoint = %q, %v", got, ok)
	}
	if role, ok := credentials.EMSPRole(reg); !ok || role.CountryCode != "nl" || role.PartyID != "ABC" {
		t.Errorf("EMSPRole = %+v, %v", role, ok)
	}
	none := &state.OCPIRegistration{Roles: []state.PartyRole{{Role: "HUB"}}}
	if _, ok := credentials.SessionsEndpoint(none); ok {
		t.Error("SessionsEndpoint found one in a registration with no endpoints")
	}
	if _, ok := credentials.EMSPRole(none); ok {
		t.Error("EMSPRole found one in a registration with no eMSP")
	}
}

// A call that belongs to one registration (a command's result) is made only
// while that registration is current. A PUT, which rotates TOKEN_B, keeps the
// registration; an unregistration, or another registration, ends it.
func TestClientForServesOnlyTheRegistrationItWasAskedFor(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	if !h.reg.Registered().IsZero() {
		t.Error("Registered is not the zero time before a registration")
	}
	if _, ok := h.reg.ClientFor(time.Time{}); ok {
		t.Error("ClientFor served with nothing registered")
	}
	h.register(emsp)

	first := h.reg.Registered()
	if first.IsZero() {
		t.Fatal("Registered is the zero time after a registration")
	}
	c, ok := h.reg.ClientFor(first)
	if !ok {
		t.Fatal("ClientFor refused the current registration")
	}
	calls := len(emsp.got())
	if _, err := c.Get(context.Background(), emsp.versionsURL()); err != nil {
		t.Fatal(err)
	}
	if got := emsp.got()[calls:]; len(got) != 1 || got[0].auth != "Token "+base64.StdEncoding.EncodeToString([]byte(tokenB)) {
		t.Errorf("the client sent %+v, want TOKEN_B", got)
	}

	// A PUT keeps the registration, and the client sends the new token.
	h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenC, theirCredentials(newTokenB, emsp.versionsURL()))
	if got := h.reg.Registered(); !got.Equal(first) {
		t.Errorf("a PUT changed the registration: %s -> %s", first, got)
	}
	c, ok = h.reg.ClientFor(first)
	if !ok {
		t.Fatal("ClientFor refused the registration after a PUT")
	}
	calls = len(emsp.got())
	if _, err := c.Get(context.Background(), emsp.versionsURL()); err != nil {
		t.Fatal(err)
	}
	if got := emsp.got()[calls:]; len(got) != 1 || got[0].auth != "Token "+base64.StdEncoding.EncodeToString([]byte(newTokenB)) {
		t.Errorf("after a PUT the client sent %+v, want the new TOKEN_B", got)
	}

	// Unregistered, and registered again: a new registration, so the old one's
	// calls are not served, whatever token B the new partner has.
	h.do(http.MethodDelete, "credentials", h.cfg.OCPI.TokenC, nil)
	if _, ok := h.reg.ClientFor(first); ok {
		t.Error("ClientFor served an unregistered registration")
	}
	h.register(emsp)
	if got := h.reg.Registered(); got.Equal(first) {
		t.Fatal("a new registration has the identity of the old one")
	}
	if _, ok := h.reg.ClientFor(first); ok {
		t.Error("ClientFor served the former registration after another one registered")
	}
}

// A response_url may be sent TOKEN_B only if it is on a host the registration
// gave us, and only under that registration.
func TestAllowsResponseURLOnlyOnTheRegisteredPartnersHosts(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)
	reg := h.reg.Registered()

	// The fake partner's endpoints are on its own host; so is its versions URL.
	other := newFakeEMSP(t)
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{"the partner's host", emsp.srv.URL + "/result/r1", true},
		{"a different path on it", emsp.srv.URL + "/anything?x=1", true},
		{"another host", other.srv.URL + "/result/r1", false},
		{"same host, other port", "http://127.0.0.1:1/result/r1", false},
		{"same host, other scheme", "https://" + strings.TrimPrefix(emsp.srv.URL, "http://") + "/result", false},
		{"not a URL", "://nope", false},
		{"no host", "http:///result", false},
		{"empty", "", false},
	}
	for _, tc := range tests {
		if got := h.reg.AllowsResponseURL(reg, tc.url); got != tc.want {
			t.Errorf("%s: AllowsResponseURL(%q) = %v, want %v", tc.name, tc.url, got, tc.want)
		}
	}

	if h.reg.AllowsResponseURL(reg.Add(time.Second), emsp.srv.URL+"/result/r1") {
		t.Error("allowed under a registration that is not the current one")
	}
	if _, err := h.reg.Unregister(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.reg.AllowsResponseURL(reg, emsp.srv.URL+"/result/r1") {
		t.Error("allowed after the partner was unregistered")
	}
}

// The default port of a scheme counts as given, and host case does not matter.
func TestAllowsResponseURLNormalisesTheOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ a, b string }{
		{"https://Partner.Example/versions", "https://partner.example:443/result"},
		{"http://partner.example:80/versions", "http://PARTNER.example/result"},
	} {
		x, ok1 := credentials.Origin(tc.a)
		y, ok2 := credentials.Origin(tc.b)
		if !ok1 || !ok2 || x != y {
			t.Errorf("origin(%q) = %q, origin(%q) = %q", tc.a, x, tc.b, y)
		}
	}
	if a, _ := credentials.Origin("https://partner.example/x"); a == "http://partner.example:80" {
		t.Error("schemes confused")
	}
}

// TestRoutingHeaders: transport_and_format.asciidoc § Message Routing
// Headers: "these four headers SHALL be implemented for any request/response
// to/from a Functional Module", and for Configuration Modules (Credentials,
// Versions) "routing headers SHALL NOT be used". Between two platforms the
// request's TO is the receiving party and its FROM the requesting one
// (§ Party to Party (without Hub)).
func TestRoutingHeaders(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	h.register(emsp)

	// A Functional Module call, as the push and the command results make it.
	if _, err := h.reg.Client().Get(context.Background(), emsp.srv.URL+"/emsp/2.3.0/locations"); err == nil {
		t.Fatal("the fake has no locations GET; expected a 404")
	}
	client, ok := h.reg.ClientFor(h.reg.Registered())
	if !ok {
		t.Fatal("ClientFor refused the current registration")
	}
	_, _ = client.Post(context.Background(), emsp.srv.URL+"/emsp/2.3.0/commands/X/1", map[string]string{"result": "ACCEPTED"})
	if _, err := h.reg.Unregister(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"GET /emsp/versions":             "",
		"GET /emsp/2.3.0":                "",
		"GET /emsp/2.3.0/locations":      "DE*EXA>NL*ABC",
		"POST /emsp/2.3.0/commands/X/1":  "DE*EXA>NL*ABC",
		"DELETE /emsp/2.3.0/credentials": "",
	}
	got := emsp.got()
	if len(got) != len(want) {
		t.Fatalf("the eMSP got %+v", got)
	}
	for _, r := range got {
		if w := want[r.method+" "+r.path]; r.routing != w {
			t.Errorf("%s %s: routing headers %q, want %q", r.method, r.path, r.routing, w)
		}
	}
}

// TestPartnerPrefersTheEMSPRole: a platform with several roles is addressed
// as its eMSP, the role cpms's Functional Module calls are for.
func TestPartnerPrefersTheEMSPRole(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	if _, ok := h.reg.Partner(); ok {
		t.Error("a partner before registration")
	}
	creds := theirCredentials(tokenB, emsp.versionsURL())
	creds["roles"] = []map[string]any{
		{"role": "CPO", "party_id": "XYZ", "country_code": "BE", "business_details": map[string]any{"name": "Platform CPO"}},
		{"role": "EMSP", "party_id": "ABC", "country_code": "NL", "business_details": map[string]any{"name": "Platform eMSP"}},
	}
	if r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, creds); r.env.StatusCode != 1000 {
		t.Fatalf("POST: %+v", r.env)
	}
	if p, ok := h.reg.Partner(); !ok || p != (ocpi.Party{CountryCode: "NL", PartyID: "ABC"}) {
		t.Errorf("Partner() = %+v, %v; want NL*ABC", p, ok)
	}
}

// generated is a harness without a configured ocpi.token_c: TOKEN_C is
// generated per registration and update, as OCPI requires.
func generated(o *credentials.Options) { o.TokenC = "" }

// TestTokenCIsGeneratedOnPostAndPut is credentials.asciidoc § POST Method
// ("If successful, the server must generate a new credentials token") and §
// PUT Method ("the server must generate a new credentials token for the
// client"): every registration and every update hands out a token never
// handed out before, the one before stops working at once, and it survives a
// restart.
func TestTokenCIsGeneratedOnPostAndPut(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	h, emsp := newHarnessOn(t, store, &syncBuffer{}, generated), newFakeEMSP(t)
	seen := map[string]bool{h.cfg.OCPI.TokenA: true, h.cfg.OCPI.TokenC: true}
	fresh := func(what string, r reply) string {
		t.Helper()
		if r.env.StatusCode != 1000 {
			t.Fatalf("%s: %+v", what, r.env)
		}
		tok := decodeCreds(t, r).Token
		if seen[tok] || !credentials.ValidToken(tok) {
			t.Fatalf("%s handed out %q: not a new valid token", what, tok)
		}
		seen[tok] = true
		return tok
	}
	modules := func(tok string) ocpi.Access { return h.reg.Authenticator().Access(tok) }

	c1 := fresh("POST", h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL())))
	if modules(c1) != ocpi.AccessModules || modules(h.cfg.OCPI.TokenC) != ocpi.AccessNone {
		t.Error("the generated TOKEN_C does not open the modules, or the configured one still does")
	}
	if got := decodeCreds(t, h.do(http.MethodGet, "credentials", c1, nil)).Token; got != c1 {
		t.Errorf("GET answered with %q, want the caller's TOKEN_C", got)
	}

	c2 := fresh("PUT", h.do(http.MethodPut, "credentials", c1, theirCredentials("token-b-2", emsp.versionsURL())))
	if modules(c1) != ocpi.AccessNone || modules(c2) != ocpi.AccessModules {
		t.Error("after PUT the old TOKEN_C still works or the new one does not")
	}

	// A restart reads it back from state.json.
	again := newHarnessOn(t, store, &syncBuffer{}, generated)
	if again.reg.Authenticator().Access(c2) != ocpi.AccessModules {
		t.Error("the generated TOKEN_C did not survive a restart")
	}

	if r := h.do(http.MethodDelete, "credentials", c2, nil); r.env.StatusCode != 1000 {
		t.Fatalf("DELETE: %+v", r.env)
	}
	c3 := fresh("second POST", h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL())))
	if modules(c2) != ocpi.AccessNone || modules(c3) != ocpi.AccessModules {
		t.Error("after registering again the old TOKEN_C still works or the new one does not")
	}
}

// TestConfiguredTokenCIsTheDeviation pins the other way: with ocpi.token_c
// set, POST and PUT hand out that token every time, which OCPI does not
// allow. It is what the setting is for, and it stays off by default.
func TestConfiguredTokenCIsTheDeviation(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)
	r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, theirCredentials(tokenB, emsp.versionsURL()))
	if got := decodeCreds(t, r).Token; got != h.cfg.OCPI.TokenC {
		t.Errorf("POST handed out %q, want the configured token_c", got)
	}
	r = h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenC, theirCredentials("token-b-2", emsp.versionsURL()))
	if got := decodeCreds(t, r).Token; got != h.cfg.OCPI.TokenC {
		t.Errorf("PUT handed out %q, want the configured token_c", got)
	}
	if reg := h.store.Get().OCPI; reg == nil || reg.TokenC != "" {
		t.Errorf("a configured token_c was stored: %+v", reg)
	}
}

// TestOlderRegistrationKeepsTheConfiguredToken: a registration stored by a
// cpms before TOKEN_C was generated has none, and the configured token_c
// still opens it.
func TestOlderRegistrationKeepsTheConfiguredToken(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	if err := store.Update(func(st *state.State) error {
		st.OCPI = &state.OCPIRegistration{TokenB: tokenB, Roles: []state.PartyRole{{Role: "EMSP", CountryCode: "NL", PartyID: "ABC"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := newHarnessOn(t, store, &syncBuffer{})
	if h.reg.Authenticator().Access(h.cfg.OCPI.TokenC) != ocpi.AccessModules {
		t.Error("the configured token_c does not open an older registration")
	}
	// Without a configured one, nothing does: the partner registers again.
	g := newHarnessOn(t, store, &syncBuffer{}, generated)
	if g.reg.Authenticator().Access("") != ocpi.AccessNone || g.reg.Authenticator().Access(h.cfg.OCPI.TokenC) != ocpi.AccessNone {
		t.Error("an older registration without a token_c opens with an empty or unconfigured token")
	}
}

// credentials.asciidoc § DELETE Method: "Both parties must end any automated
// communication." Begin opens a call that ends with its registration: the
// partner's DELETE and the operator's unregistration both cancel it, nothing
// begins after, a PUT does not end it, and a call of a former registration is
// refused.
func TestBeginScopesACallToItsRegistration(t *testing.T) {
	t.Parallel()
	bg := context.Background()
	for _, how := range []string{"the partner unregisters", "the operator unregisters"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			h, emsp := newHarness(t), newFakeEMSP(t)
			if _, _, ok := h.reg.Begin(bg, time.Time{}); ok {
				t.Error("Begin opened a call with nothing registered")
			}
			h.register(emsp)
			first := h.reg.Registered()

			ctx, done, ok := h.reg.Begin(bg, first)
			if !ok {
				t.Fatal("Begin refused the current registration")
			}
			defer done()
			// A PUT rotates TOKEN_B and keeps the registration.
			h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenC, theirCredentials(newTokenB, emsp.versionsURL()))
			if ctx.Err() != nil {
				t.Fatal("a credentials PUT ended the call")
			}

			if how == "the partner unregisters" {
				h.do(http.MethodDelete, "credentials", h.cfg.OCPI.TokenC, nil)
			} else if _, err := h.reg.Unregister(bg); err != nil {
				t.Fatal(err)
			}
			if ctx.Err() == nil {
				t.Error("the call was not ended by the unregistration")
			}
			if _, _, ok := h.reg.Begin(bg, first); ok {
				t.Error("Begin opened a call for an unregistered registration")
			}

			h.register(emsp)
			if _, _, ok := h.reg.Begin(bg, first); ok {
				t.Error("Begin opened a call for the former registration after another registered")
			}
			if _, done2, ok := h.reg.Begin(bg, h.reg.Registered()); !ok {
				t.Error("Begin refused the new registration")
			} else {
				done2()
			}
		})
	}
}

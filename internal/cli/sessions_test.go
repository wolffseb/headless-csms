package cli_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// sessionsEMSP is a partner with a Sessions receiver that records every PUT and
// PATCH, and a response_url that takes the CommandResults.
type sessionsEMSP struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []sessionRequest
	results  []map[string]any
}

type sessionRequest struct {
	method, path string
	header       http.Header
	body         map[string]any
}

func newSessionsEMSP(t *testing.T) *sessionsEMSP {
	t.Helper()
	f := &sessionsEMSP{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/versions":
			data = []map[string]string{{"version": "2.3.0", "url": f.srv.URL + "/2.3.0"}}
		case r.Method == http.MethodGet && r.URL.Path == "/2.3.0":
			data = map[string]any{"version": "2.3.0", "endpoints": []map[string]string{
				{"identifier": "credentials", "role": "SENDER", "url": f.srv.URL + "/2.3.0/credentials"},
				{"identifier": "sessions", "role": "RECEIVER", "url": f.srv.URL + "/2.3.0/sessions"},
			}}
		case (r.Method == http.MethodPut || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/2.3.0/sessions/"):
			raw, _ := io.ReadAll(r.Body)
			q := sessionRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone()}
			_ = json.Unmarshal(raw, &q.body)
			f.mu.Lock()
			f.requests = append(f.requests, q)
			f.mu.Unlock()
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/result/"):
			raw, _ := io.ReadAll(r.Body)
			var res map[string]any
			_ = json.Unmarshal(raw, &res)
			f.mu.Lock()
			f.results = append(f.results, res)
			f.mu.Unlock()
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "status_code": 1000, "timestamp": "2030-01-01T00:00:00Z"})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *sessionsEMSP) got() []sessionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sessionRequest(nil), f.requests...)
}

// waitFor waits for a request that satisfies cond among those after the first
// n, and returns all requests so far.
func (f *sessionsEMSP) waitFor(t *testing.T, what string, n int, cond func(sessionRequest) bool) []sessionRequest {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := f.got()
		for _, q := range got[min(n, len(got)):] {
			if cond(q) {
				return got
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; the partner got %d requests: %+v", what, len(got), got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// energyKWh is the sum of the ENERGY volumes of charging_periods.
func energyKWh(t *testing.T, periods any) float64 {
	t.Helper()
	var sum float64
	list, _ := periods.([]any)
	for _, p := range list {
		for _, d := range p.(map[string]any)["dimensions"].([]any) {
			if dim := d.(map[string]any); dim["type"] == "ENERGY" {
				sum += dim["volume"].(float64)
			}
		}
	}
	return sum
}

// TestSessionsThroughCPMSRun is the whole of ENG-802 against a running cpms
// and the simulator: the partner registers and sends START_SESSION with an
// authorization_reference; the station starts the session and streams meter
// values; cpms PUTs the session, PATCHes its progress and, after a restart of
// cpms in the middle (the station stays connected and keeps its session),
// PUTs the same session again and goes on; and the stop ends it with a
// PATCH of status COMPLETED. Everything the partner was sent adds up.
func TestSessionsThroughCPMSRun(t *testing.T) {
	t.Parallel()
	const ocppPort, ocpiPort = 19860, 19861
	s := &station{
		t:          t,
		port:       ocppPort,
		configPath: runConfigPorts(t, ocppPort, ocpiPort),
		socketPath: filepath.Join(shortDir(t), "cpms.sock"),
	}
	cfg, err := config.Load(s.configPath)
	if err != nil {
		t.Fatal(err)
	}
	s.startRun()
	emsp := newSessionsEMSP(t)

	// The station stays connected through the restart and keeps its session;
	// its meter timestamps have whole seconds, so it streams slower than that.
	s.connect(func(o *simulator.Options) {
		o.MeterInterval = 1100 * time.Millisecond
		o.Reconnect = true
		o.ResumeWithoutBoot = true
	})

	ocpiURL := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(ocpiPort)) + "/ocpi/2.3.0/"
	do := func(path, token string, body any) int {
		t.Helper()
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(body)
		req, err := http.NewRequest(http.MethodPost, ocpiURL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(token)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if status := do("credentials", cfg.OCPI.TokenA, map[string]any{
		"token": "emsp-token-b", "url": emsp.srv.URL + "/versions",
		"roles": []map[string]any{{"role": "EMSP", "party_id": "ABC", "country_code": "NL",
			"business_details": map[string]any{"name": "Fake"}}},
	}); status != http.StatusOK {
		t.Fatalf("POST credentials: HTTP %d", status)
	}

	// The partner starts a session for its token, with a reference.
	evse := cfg.Location.EVSEs[0]
	if status := do("commands/START_SESSION", cfg.OCPI.TokenC, map[string]any{
		"response_url": emsp.srv.URL + "/result/s1",
		"token": map[string]any{
			"country_code": "NL", "party_id": "ABC", "uid": "NL-ABC-C0001", "type": "RFID",
			"contract_id": "NL-ABC-C00012345-X", "issuer": "Fake", "valid": true, "whitelist": "ALWAYS",
			"last_updated": "2030-01-01T00:00:00Z",
		},
		"location_id": cfg.Location.ID, "evse_uid": evse.UID, "authorization_reference": "ref-E2E-1",
	}); status != http.StatusOK {
		t.Fatalf("START_SESSION: HTTP %d", status)
	}

	// The PUT.
	reqs := emsp.waitFor(t, "the PUT of the session", 0, func(q sessionRequest) bool { return q.method == http.MethodPut })
	put := reqs[0]
	id, _ := put.body["id"].(string)
	wantPath := "/2.3.0/sessions/" + cfg.OCPI.CountryCode + "/" + cfg.OCPI.PartyID + "/" + id
	if put.method != http.MethodPut || id == "" || put.path != wantPath {
		t.Fatalf("first request = %s %s (id %q), want PUT %s", put.method, put.path, id, wantPath)
	}
	for k, v := range map[string]any{
		"country_code": cfg.OCPI.CountryCode, "party_id": cfg.OCPI.PartyID, "auth_method": "COMMAND",
		"authorization_reference": "ref-E2E-1", "location_id": cfg.Location.ID, "evse_uid": evse.UID,
		"connector_id": evse.Connectors[0].ID, "currency": "EUR", "status": "ACTIVE",
	} {
		if put.body[k] != v {
			t.Errorf("PUT %s = %v, want %v", k, put.body[k], v)
		}
	}
	tok, _ := put.body["cdr_token"].(map[string]any)
	if tok["uid"] != "NL-ABC-C0001" || tok["contract_id"] != "NL-ABC-C00012345-X" || tok["type"] != "RFID" ||
		tok["country_code"] != "NL" || tok["party_id"] != "ABC" || len(tok) != 5 {
		t.Errorf("PUT cdr_token = %v", tok)
	}
	for _, k := range []string{"start_date_time", "last_updated", "kwh", "charging_periods"} {
		if _, ok := put.body[k]; !ok {
			t.Errorf("PUT lacks %s", k)
		}
	}
	if put.header.Get("OCPI-from-country-code") != "DE" || put.header.Get("OCPI-from-party-id") != "EXA" ||
		put.header.Get("OCPI-to-country-code") != "NL" || put.header.Get("OCPI-to-party-id") != "ABC" {
		t.Errorf("routing headers = %v", put.header)
	}
	if want := "Token " + base64.StdEncoding.EncodeToString([]byte("emsp-token-b")); put.header.Get("Authorization") != want {
		t.Errorf("Authorization = %q", put.header.Get("Authorization"))
	}

	// Progress: PATCHes that add periods.
	reqs = emsp.waitFor(t, "two PATCHes with periods", 1, func(q sessionRequest) bool {
		n := 0
		for _, r := range emsp.got() {
			if r.method == http.MethodPatch && r.body["charging_periods"] != nil {
				n++
			}
		}
		return n >= 2
	})
	_ = reqs

	// A restart of cpms in the middle of the session.
	before := len(emsp.got())
	s.stopRun()
	s.startRun()
	reqs = emsp.waitFor(t, "the PUT after the restart", before, func(q sessionRequest) bool { return q.method == http.MethodPut })
	if re := reqs[before]; re.method != http.MethodPut || re.body["id"] != id || re.body["status"] != "ACTIVE" ||
		re.body["authorization_reference"] != "ref-E2E-1" {
		t.Fatalf("the first request after the restart = %s %v, want a PUT of session %s", re.method, re.body, id)
	}
	// The station goes on streaming into the restarted cpms (it redials), and
	// the session goes on with PATCHes.
	after := len(emsp.got())
	emsp.waitFor(t, "a PATCH after the restart", after, func(q sessionRequest) bool {
		return q.method == http.MethodPatch && q.body["charging_periods"] != nil
	})

	// The stop ends it.
	s.mustCPMS("stop")
	reqs = emsp.waitFor(t, "the final PATCH", 0, func(q sessionRequest) bool { return q.body["status"] == "COMPLETED" })

	// What the partner holds adds up: replay the requests as it would.
	var (
		kwh     float64
		periods float64
		status  string
		last    time.Time
		ended   bool
	)
	for i, q := range reqs {
		if q.path != wantPath {
			t.Errorf("request %d went to %s, want %s", i, q.path, wantPath)
		}
		lu, err := ocpi.ParseDateTime(q.body["last_updated"].(string))
		if err != nil {
			t.Fatalf("request %d: last_updated: %v", i, err)
		}
		// A request repeats nothing older than what went before it.
		if lu.Before(last) {
			t.Errorf("request %d: last_updated %v went back from %v", i, lu, last)
		}
		last = lu
		switch q.method {
		case http.MethodPut:
			periods = energyKWh(t, q.body["charging_periods"])
		case http.MethodPatch:
			periods += energyKWh(t, q.body["charging_periods"])
		}
		kwh, status = q.body["kwh"].(float64), q.body["status"].(string)
		_, ended = q.body["end_date_time"]
	}
	if status != "COMPLETED" || !ended {
		t.Errorf("the partner ends with status %s (end_date_time %v), want COMPLETED with an end time", status, ended)
	}
	if kwh <= 0 || diff(kwh, periods) > 1e-6 {
		t.Errorf("the partner holds %v kWh but periods adding up to %v", kwh, periods)
	}
}

func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

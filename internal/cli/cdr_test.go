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

	"github.com/wolffseb/cli-cpms/internal/cli"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/simulator"
)

// cdrEMSP is a partner with a Sessions and a CDRs receiver. It answers the
// first POST of a CDR with HTTP 503, to see the CDR sent again.
type cdrEMSP struct {
	srv *httptest.Server

	mu       sync.Mutex
	sessions []sessionRequest
	cdrs     []string // raw bodies of every POST
	cdrCount int
}

func newCDREMSP(t *testing.T) *cdrEMSP {
	t.Helper()
	f := &cdrEMSP{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var data any
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/versions":
			data = []map[string]string{{"version": "2.3.0", "url": f.srv.URL + "/2.3.0"}}
		case r.Method == http.MethodGet && r.URL.Path == "/2.3.0":
			data = map[string]any{"version": "2.3.0", "endpoints": []map[string]string{
				{"identifier": "credentials", "role": "SENDER", "url": f.srv.URL + "/2.3.0/credentials"},
				{"identifier": "sessions", "role": "RECEIVER", "url": f.srv.URL + "/2.3.0/sessions"},
				{"identifier": "cdrs", "role": "RECEIVER", "url": f.srv.URL + "/2.3.0/cdrs"},
			}}
		case (r.Method == http.MethodPut || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/2.3.0/sessions/"):
			raw, _ := io.ReadAll(r.Body)
			q := sessionRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone()}
			_ = json.Unmarshal(raw, &q.body)
			f.mu.Lock()
			f.sessions = append(f.sessions, q)
			f.mu.Unlock()
		case r.Method == http.MethodPost && r.URL.Path == "/2.3.0/cdrs":
			raw, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.cdrs = append(f.cdrs, string(raw))
			f.cdrCount++
			n := f.cdrCount
			f.mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"status_code":3000,"status_message":"try later","timestamp":"2030-01-01T00:00:00Z"}`)
				return
			}
			var c struct{ ID string }
			_ = json.Unmarshal(raw, &c)
			w.Header().Set("Location", f.srv.URL+"/2.3.0/cdrs/"+c.ID)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/result/"):
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "status_code": 1000, "timestamp": "2030-01-01T00:00:00Z"})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *cdrEMSP) posts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cdrs...)
}

func (f *cdrEMSP) waitPosts(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if got := f.posts(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for CDR POST number %d; got %d", n, len(f.posts()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *cdrEMSP) lastSession(status string) (sessionRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.sessions {
		if q.body["status"] == status {
			return q, true
		}
	}
	return sessionRequest{}, false
}

func cdrList(t *testing.T, s *station) []socket.CDRSummary {
	t.Helper()
	var out socket.CDRListResult
	if err := json.Unmarshal([]byte(s.mustCPMS("cdr", "list", "--json")), &out); err != nil {
		t.Fatalf("decoding cdr list --json: %v", err)
	}
	return out.CDRs
}

func waitCDR(t *testing.T, s *station, id, state string) socket.CDRSummary {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		for _, c := range cdrList(t, s) {
			if c.ID == id && c.State == state {
				return c
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for CDR %s to be %s: %+v", id, state, cdrList(t, s))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestCDRsThroughCPMSRun is ENG-807 against a running cpms and the simulator: a
// session from START_SESSION to the stop completes (Session PATCH COMPLETED),
// its CDR is POSTed, refused once with a 503 and sent again, and what the
// partner holds agrees with the session. Then `cpms cdr resend` sends the same
// CDR a second time and `cpms cdr credit` sends the credit CDR.
// Ports 19880 and 19881.
func TestCDRsThroughCPMSRun(t *testing.T) {
	t.Parallel()
	const ocppPort, ocpiPort = 19880, 19881
	s := &station{
		t:    t,
		port: ocppPort,
		configPath: runConfigPorts(t, ocppPort, ocpiPort,
			`  token_c: "token-c-secret"`+"\n", `  token_c: "token-c-secret"
  currency: EUR
  tariff:
    id: STATIC-E2E
    energy_price: 0.35
    time_price: 2.4
    flat_fee: 0.5
    vat: 19
    energy_step_size: 10
    time_step_size: 60
  push:
    debounce: 100ms
`),
		socketPath: filepath.Join(shortDir(t), "cpms.sock"),
	}
	cfg, err := config.Load(s.configPath)
	if err != nil {
		t.Fatal(err)
	}
	s.startRun()
	emsp := newCDREMSP(t)
	s.connect(func(o *simulator.Options) { o.MeterInterval = 1100 * time.Millisecond })

	// With nothing yet, the list says so, and a CDR that does not exist is an
	// error.
	if out := s.mustCPMS("cdr", "list"); strings.TrimSpace(out) != "no CDRs" {
		t.Errorf("cdr list with none: %q", out)
	}
	if _, stderr, code := s.cpms("cdr", "resend", "nope"); code != cli.ExitError || !strings.Contains(stderr, "no such CDR") {
		t.Errorf("resend of an unknown CDR: exit %d, %s", code, stderr)
	}

	ocpiURL := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(ocpiPort)) + "/ocpi/2.3.0/"
	post := func(path, token string, body any) (int, []byte) {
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
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	status, raw := post("credentials", cfg.OCPI.TokenA, map[string]any{
		"token": "emsp-token-b", "url": emsp.srv.URL + "/versions",
		"roles": []map[string]any{{"role": "EMSP", "party_id": "ABC", "country_code": "NL",
			"business_details": map[string]any{"name": "Fake"}}},
	})
	if status != http.StatusOK {
		t.Fatalf("POST credentials: HTTP %d", status)
	}
	var env struct{ Data struct{ Token string } }
	_ = json.Unmarshal(raw, &env)
	tokenC := env.Data.Token
	if tokenC == "" {
		tokenC = cfg.OCPI.TokenC
	}
	evse := cfg.Location.EVSEs[0]
	if status, _ := post("commands/START_SESSION", tokenC, map[string]any{
		"response_url": emsp.srv.URL + "/result/s1",
		"token": map[string]any{
			"country_code": "NL", "party_id": "ABC", "uid": "NL-ABC-C0001", "type": "RFID",
			"contract_id": "NL-ABC-C00012345-X", "issuer": "Fake", "valid": true, "whitelist": "ALWAYS",
			"last_updated": "2030-01-01T00:00:00Z",
		},
		"location_id": cfg.Location.ID, "evse_uid": evse.UID, "authorization_reference": "ref-CDR-1",
	}); status != http.StatusOK {
		t.Fatalf("START_SESSION: HTTP %d", status)
	}
	// Let it charge long enough for a couple of readings, then stop.
	deadline := time.Now().Add(15 * time.Second)
	for {
		n := 0
		emsp.mu.Lock()
		for _, q := range emsp.sessions {
			if q.method == http.MethodPatch && q.body["charging_periods"] != nil {
				n++
			}
		}
		emsp.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the session made no progress")
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.mustCPMS("stop")

	// The first POST is refused with a 503; the second is accepted.
	posts := emsp.waitPosts(t, 2)
	if posts[0] != posts[1] {
		t.Errorf("the CDR sent again differs:\n%s\n%s", posts[0], posts[1])
	}
	var c map[string]any
	dec := json.NewDecoder(strings.NewReader(posts[1]))
	dec.UseNumber()
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	id, _ := c["id"].(string)
	accepted := waitCDR(t, s, id, "accepted")
	if accepted.Attempts != 2 || accepted.Location != emsp.srv.URL+"/2.3.0/cdrs/"+id || accepted.Unconfirmed {
		t.Errorf("accepted CDR = %+v", accepted)
	}

	// The CDR agrees with the session the partner was sent: the same id,
	// token, reference and times, and the energy of the final kwh.
	var final sessionRequest
	deadline = time.Now().Add(10 * time.Second)
	for {
		var ok bool
		if final, ok = emsp.lastSession("COMPLETED"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the session never completed at the partner")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The final PATCH names the session in its URL and carries the end; the
	// PUT has the start.
	var start any
	emsp.mu.Lock()
	for _, q := range emsp.sessions {
		if q.method == http.MethodPut {
			start = q.body["start_date_time"]
			break
		}
	}
	emsp.mu.Unlock()
	if c["session_id"] != final.path[strings.LastIndex(final.path, "/")+1:] || c["authorization_reference"] != "ref-CDR-1" || c["auth_method"] != "COMMAND" ||
		c["start_date_time"] != start || c["end_date_time"] != final.body["end_date_time"] {
		t.Errorf("CDR %v does not match the session %v", c, final.body)
	}
	kwh := final.body["kwh"].(float64)
	if got, _ := strconv.ParseFloat(c["total_energy"].(json.Number).String(), 64); kwh <= 0 || diff(got, kwh) > 1e-9 {
		t.Errorf("total_energy %v, session kwh %v", c["total_energy"], kwh)
	}
	tokenOf, _ := c["cdr_token"].(map[string]any)
	if tokenOf["uid"] != "NL-ABC-C0001" || c["currency"] != "EUR" {
		t.Errorf("cdr_token %v, currency %v", tokenOf, c["currency"])
	}
	// What the CLI shows.
	out := s.mustCPMS("cdr", "list")
	for _, want := range []string{"CDR", "SESSION", id, "accepted", emsp.srv.URL + "/2.3.0/cdrs/" + id} {
		if !strings.Contains(out, want) {
			t.Errorf("cdr list lacks %q:\n%s", want, out)
		}
	}

	// A CDR that has been accepted can be sent again: the same bytes.
	if out := s.mustCPMS("cdr", "resend", id); !strings.Contains(out, "queued to be sent again") {
		t.Errorf("resend said: %s", out)
	}
	posts = emsp.waitPosts(t, 3)
	if posts[2] != posts[1] {
		t.Errorf("the resent CDR differs:\n%s\n%s", posts[2], posts[1])
	}
	waitCDR(t, s, id, "accepted")

	// And credited, once.
	if out := s.mustCPMS("cdr", "credit", id); !strings.Contains(out, "credit CDR "+id+"-C for "+id+" queued") {
		t.Errorf("credit said: %s", out)
	}
	posts = emsp.waitPosts(t, 4)
	var credit map[string]any
	if err := json.Unmarshal([]byte(posts[3]), &credit); err != nil {
		t.Fatal(err)
	}
	if credit["id"] != id+"-C" || credit["credit"] != true || credit["credit_reference_id"] != id {
		t.Errorf("credit CDR = %v", credit)
	}
	if !strings.Contains(posts[3], `"before_taxes":-`) {
		t.Errorf("the credit's total_cost is not negative:\n%s", posts[3])
	}
	waitCDR(t, s, id+"-C", "accepted")
	if _, stderr, code := s.cpms("cdr", "credit", id); code != cli.ExitRefused || !strings.Contains(stderr, "already credited") {
		t.Errorf("crediting twice: exit %d, %s", code, stderr)
	}

	// Status says nothing is waiting.
	if st := s.status(); st.OCPI.CDRs == nil || st.OCPI.CDRs.Pending != 0 || st.OCPI.CDRs.Rejected != 0 || st.OCPI.CDRs.LastSuccess == nil {
		t.Errorf("status cdrs = %+v", st.OCPI.CDRs)
	}

	// A restart keeps the CDRs.
	s.stopRun()
	s.startRun()
	if got := cdrList(t, s); len(got) != 2 || got[0].State != "accepted" || got[1].ID != id+"-C" {
		t.Errorf("after a restart: %+v", got)
	}
}

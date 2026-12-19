package cli_test

import (
	"bytes"
	"context"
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
	"github.com/wolffseb/cli-cpms/internal/control/socket"
)

// authEMSP is a partner with a Tokens SENDER interface (real-time
// authorization) and a Sessions receiver. behaviour says what it answers for a
// token uid; it records every authorization request and every session request.
type authEMSP struct {
	srv *httptest.Server

	mu        sync.Mutex
	authCalls []authCall
	sessions  []sessionRequest
	behaviour map[string]func(w http.ResponseWriter)
}

type authCall struct {
	uid, rawQuery string
	header        http.Header
	body          map[string]any
}

func newAuthEMSP(t *testing.T) *authEMSP {
	t.Helper()
	f := &authEMSP{behaviour: map[string]func(http.ResponseWriter){}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(httpStatus, code int, data any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(httpStatus)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "status_code": code, "timestamp": "2030-01-01T00:00:00Z"})
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/versions":
			reply(200, 1000, []map[string]string{{"version": "2.3.0", "url": f.srv.URL + "/2.3.0"}})
		case r.Method == http.MethodGet && r.URL.Path == "/2.3.0":
			reply(200, 1000, map[string]any{"version": "2.3.0", "endpoints": []map[string]string{
				{"identifier": "credentials", "role": "SENDER", "url": f.srv.URL + "/2.3.0/credentials"},
				{"identifier": "tokens", "role": "SENDER", "url": f.srv.URL + "/2.3.0/tokens"},
				{"identifier": "sessions", "role": "RECEIVER", "url": f.srv.URL + "/2.3.0/sessions"},
			}})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/2.3.0/tokens/") && strings.HasSuffix(r.URL.Path, "/authorize"):
			raw, _ := io.ReadAll(r.Body)
			c := authCall{
				uid:      strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/2.3.0/tokens/"), "/authorize"),
				rawQuery: r.URL.RawQuery, header: r.Header.Clone(),
			}
			_ = json.Unmarshal(raw, &c.body)
			f.mu.Lock()
			f.authCalls = append(f.authCalls, c)
			b := f.behaviour[c.uid]
			f.mu.Unlock()
			if b == nil {
				reply(404, 2004, nil)
				return
			}
			b(w)
		case (r.Method == http.MethodPut || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/2.3.0/sessions/"):
			raw, _ := io.ReadAll(r.Body)
			q := sessionRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone()}
			_ = json.Unmarshal(raw, &q.body)
			f.mu.Lock()
			f.sessions = append(f.sessions, q)
			f.mu.Unlock()
			reply(200, 1000, nil)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// answers makes the partner answer a uid with an AuthorizationInfo.
func (f *authEMSP) answers(uid, allowed, ref string) {
	info := map[string]any{
		"allowed": allowed,
		"token": map[string]any{
			"country_code": "NL", "party_id": "ABC", "uid": uid, "type": "RFID", "contract_id": "NL-ABC-C-" + uid,
			"issuer": "Fake", "valid": true, "whitelist": "NEVER", "last_updated": "2030-01-01T00:00:00Z",
		},
		"location": map[string]any{"location_id": "SITE-01", "evse_uids": []string{"EVSE-1"}},
	}
	if ref != "" {
		info["authorization_reference"] = ref
	}
	f.behave(uid, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": info, "status_code": 1000, "timestamp": "2030-01-01T00:00:00Z"})
	})
}

func (f *authEMSP) behave(uid string, b func(http.ResponseWriter)) {
	f.mu.Lock()
	f.behaviour[uid] = b
	f.mu.Unlock()
}

func (f *authEMSP) callsFor(uid string) []authCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []authCall
	for _, c := range f.authCalls {
		if c.uid == uid {
			out = append(out, c)
		}
	}
	return out
}

func (f *authEMSP) sessionPuts() []sessionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sessionRequest
	for _, q := range f.sessions {
		if q.method == http.MethodPut {
			out = append(out, q)
		}
	}
	return out
}

// ocpiClient is a partner calling cpms's OCPI API.
type ocpiClient struct {
	t   *testing.T
	url string
}

func (c ocpiClient) do(method, path, token string, body any) (int, map[string]any) {
	c.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, err := http.NewRequest(method, c.url+path, &buf)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var env map[string]any
	_ = json.Unmarshal(raw, &env)
	return resp.StatusCode, env
}

// TestRealTimeAuthorizationThroughCPMSRun is ENG-808 against a running cpms
// and the simulator, with a partner whose Tokens SENDER interface answers per
// card. A card cpms does not know is asked about at
// POST tokens/{uid}/authorize?type=RFID with the location reference: ALLOWED
// is Accepted, anything else is Invalid; an answer lets the StartTransaction
// that follows through without a second request; the session carries the token
// of the answer, auth_method AUTH_REQUEST and, if the partner gave one, its
// authorization_reference.
func TestRealTimeAuthorizationThroughCPMSRun(t *testing.T) {
	t.Parallel()
	const ocppPort, ocpiPort = 19895, 19896
	s := &station{
		t:    t,
		port: ocppPort,
		configPath: runConfigPorts(t, ocppPort, ocpiPort,
			"  token_c: \"token-c-secret\"\n", "  token_c: \"token-c-secret\"\n  authorize_timeout: 1s\n"),
		socketPath: filepath.Join(shortDir(t), "cpms.sock"),
	}
	cfg, err := config.Load(s.configPath)
	if err != nil {
		t.Fatal(err)
	}
	s.startRun()
	emsp := newAuthEMSP(t)
	s.connect()

	partner := ocpiClient{t: t, url: "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(ocpiPort)) + "/ocpi/2.3.0/"}
	if status, _ := partner.do(http.MethodPost, "credentials", cfg.OCPI.TokenA, map[string]any{
		"token": "emsp-token-b", "url": emsp.srv.URL + "/versions",
		"roles": []map[string]any{{"role": "EMSP", "party_id": "ABC", "country_code": "NL",
			"business_details": map[string]any{"name": "Fake"}}},
	}); status != http.StatusOK {
		t.Fatalf("POST credentials: HTTP %d", status)
	}

	ctx := context.Background()
	tap := func(uid string) string {
		t.Helper()
		res, err := s.sim.Tap(ctx, 1, uid)
		if err != nil {
			t.Fatalf("Tap(%s): %v", uid, err)
		}
		return res.AuthorizeStatus
	}
	stop := func() {
		t.Helper()
		if _, err := s.sim.StopWithTag(ctx, 1, ""); err != nil {
			t.Fatal(err)
		}
	}
	waitSession := func(n int) []sessionRequest {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			if puts := emsp.sessionPuts(); len(puts) >= n {
				return puts
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for the PUT of session number %d", n)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// ALLOWED with a reference: the Authorize is Accepted after one request,
	// the StartTransaction after it asks nobody, and the session carries the
	// answer.
	emsp.answers("NL-ABC-OK1", "ALLOWED", "ref-RT-1")
	res, err := s.sim.Tap(ctx, 1, "NL-ABC-OK1")
	if err != nil || res.AuthorizeStatus != "Accepted" || res.StartStatus != "Accepted" || res.TransactionID == 0 {
		t.Fatalf("Tap of an allowed card = %+v, %v", res, err)
	}
	calls := emsp.callsFor("NL-ABC-OK1")
	if len(calls) != 1 {
		t.Fatalf("the partner was asked %d times for Authorize and StartTransaction, want once", len(calls))
	}
	c := calls[0]
	if c.rawQuery != "type=RFID" || c.body["location_id"] != cfg.Location.ID || len(c.body) != 2 ||
		strings.Join(toStrings(c.body["evse_uids"]), ",") != cfg.Location.EVSEs[0].UID {
		t.Errorf("authorization request: ?%s %v, want type=RFID and the location with its EVSE", c.rawQuery, c.body)
	}
	for name, want := range map[string]string{
		"OCPI-from-country-code": "DE", "OCPI-from-party-id": "EXA", "OCPI-to-country-code": "NL", "OCPI-to-party-id": "ABC",
		"Authorization": "Token " + base64.StdEncoding.EncodeToString([]byte("emsp-token-b")),
	} {
		if got := c.header.Get(name); got != want {
			t.Errorf("authorization request header %s = %q, want %q", name, got, want)
		}
	}
	put := waitSession(1)[0]
	tok, _ := put.body["cdr_token"].(map[string]any)
	if put.body["auth_method"] != "AUTH_REQUEST" || put.body["authorization_reference"] != "ref-RT-1" ||
		tok["uid"] != "NL-ABC-OK1" || tok["contract_id"] != "NL-ABC-C-NL-ABC-OK1" || tok["party_id"] != "ABC" {
		t.Errorf("session PUT: auth_method %v, reference %v, cdr_token %v", put.body["auth_method"], put.body["authorization_reference"], tok)
	}
	stop()

	// ALLOWED without one: Fryte's eMSP gives none, and nothing depends on it.
	emsp.answers("NL-ABC-OK2", "ALLOWED", "")
	if res, err := s.sim.Tap(ctx, 1, "NL-ABC-OK2"); err != nil || !res.Started {
		t.Fatalf("Tap of an allowed card without a reference = %+v, %v", res, err)
	}
	put = waitSession(2)[1]
	if _, has := put.body["authorization_reference"]; has || put.body["auth_method"] != "AUTH_REQUEST" {
		t.Errorf("session PUT: auth_method %v, authorization_reference %v", put.body["auth_method"], put.body["authorization_reference"])
	}
	stop()

	// A StartTransaction for an unknown tag with no Authorize before it asks
	// too, once, and the session starts.
	emsp.answers("NL-ABC-OK3", "ALLOWED", "ref-RT-3")
	if res, err := s.sim.StartWithTag(ctx, 1, "NL-ABC-OK3"); err != nil || res.StartStatus != "Accepted" || !res.Started {
		t.Fatalf("StartWithTag of an allowed card = %+v, %v", res, err)
	}
	if n := len(emsp.callsFor("NL-ABC-OK3")); n != 1 {
		t.Errorf("the partner was asked %d times for a StartTransaction, want once", n)
	}
	if put := waitSession(3)[2]; put.body["authorization_reference"] != "ref-RT-3" || put.body["auth_method"] != "AUTH_REQUEST" {
		t.Errorf("session PUT after StartTransaction: %v", put.body)
	}
	stop()

	// Everything but ALLOWED is Invalid, and nothing starts.
	for _, status := range []string{"BLOCKED", "EXPIRED", "NO_CREDIT", "NOT_ALLOWED"} {
		uid := "NL-ABC-" + status
		emsp.answers(uid, status, "")
		if got := tap(uid); got != "Invalid" {
			t.Errorf("Tap of a %s card = %s, want Invalid", status, got)
		}
		if n := len(emsp.callsFor(uid)); n != 1 {
			t.Errorf("%s: the partner was asked %d times, want 1", status, n)
		}
	}

	// An unknown token is HTTP 404 with 2004 at the partner (no behaviour is
	// set for it).
	if got := tap("NL-ABC-UNKNOWN"); got != "Invalid" {
		t.Errorf("Tap of a card the partner does not know = %s, want Invalid", got)
	}
	// An eMSP that errors.
	emsp.behave("NL-ABC-ERR", func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) })
	if got := tap("NL-ABC-ERR"); got != "Invalid" {
		t.Errorf("Tap while the partner answers 500 = %s, want Invalid", got)
	}

	// A StartTransaction the partner refuses: the station is given a real
	// transaction id, ends the session again as DeAuthorized, and no session is
	// reported (issue #44).
	emsp.answers("NL-ABC-BAD", "BLOCKED", "")
	puts := len(emsp.sessionPuts())
	res, err = s.sim.StartWithTag(ctx, 1, "NL-ABC-BAD")
	if err != nil || res.Started || res.StartStatus != "Invalid" {
		t.Fatalf("StartWithTag of a blocked card = %+v, %v", res, err)
	}
	s.waitStatus("no active session", func(st socket.Status) bool { return len(st.EVSEs) > 0 && st.EVSEs[0].Transaction == nil })
	waitForOutput(t, s.runOut, "the station ended a transaction cpms refused")
	if n := len(emsp.sessionPuts()); n != puts {
		t.Errorf("a refused start made %d session PUTs", n-puts)
	}
	if out := s.runOut.String(); strings.Contains(out, "stop for unknown transaction") {
		t.Errorf("the station's stop of the refused transaction was not matched:\n%s", out)
	}

	// A slow partner: Invalid at ocpi.authorize_timeout (1s here), and the
	// OCPI server answers meanwhile.
	emsp.behave("NL-ABC-SLOW", func(w http.ResponseWriter) {
		time.Sleep(3 * time.Second)
		w.WriteHeader(http.StatusOK)
	})
	slow := make(chan string, 1)
	began := time.Now()
	go func() { slow <- tap("NL-ABC-SLOW") }()
	deadline := time.Now().Add(5 * time.Second)
	for len(emsp.callsFor("NL-ABC-SLOW")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	putStart := time.Now()
	if status, env := partner.do(http.MethodGet, "locations/"+cfg.Location.ID, cfg.OCPI.TokenC, nil); status != http.StatusOK || env["status_code"] != float64(1000) {
		t.Errorf("GET location while a card is being authorized: HTTP %d, %v", status, env)
	}
	if time.Since(putStart) > 500*time.Millisecond {
		t.Errorf("the OCPI server took %v to answer while a card was being authorized", time.Since(putStart))
	}
	if got := <-slow; got != "Invalid" {
		t.Errorf("Tap while the partner is slow = %s, want Invalid", got)
	}
	if took := time.Since(began); took < 900*time.Millisecond || took > 2500*time.Millisecond {
		t.Errorf("the slow partner held the station for %v, want about the 1s timeout", took)
	}

	// A partner that is gone.
	emsp.srv.Close()
	began = time.Now()
	if got := tap("NL-ABC-GONE"); got != "Invalid" {
		t.Errorf("Tap while the partner is down = %s, want Invalid", got)
	}
	if took := time.Since(began); took > 2500*time.Millisecond {
		t.Errorf("a partner that is down held the station for %v", took)
	}
}

func toStrings(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, e := range list {
		out = append(out, e.(string))
	}
	return out
}

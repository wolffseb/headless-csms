package emsp_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// fakeCPO is a small, spec-compliant CPO for testing the mock without
// headless-csms: versions, version details, credentials (it is the Receiver
// of the registration and calls the mock back), a paginated Locations
// sender and a Commands receiver. Its knobs break one rule each, so a test
// can see the mock catch it.
type fakeCPO struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex
	// tokenA opens registration; tokenC is what it hands out, a new one per
	// POST/PUT unless reuseTokenC.
	tokenA, tokenC string
	tokenB         string
	nextC          int
	locations      []map[string]any
	// break* make one rule fail.
	noRequestIDEcho, noRoutingHeaders, routingOnVersions bool
	dataAsList, noTotalCount, reuseTokenC                bool
	commandHTTPError                                     bool
	// dupAcrossPages makes the second page repeat the first object.
	dupAcrossPages bool
	// noNextLink leaves the Link out of the first page, so a crawl ends early.
	noNextLink bool
}

func newFakeCPO(t *testing.T) *fakeCPO {
	t.Helper()
	f := &fakeCPO{t: t, tokenA: "fake-token-a"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	for i := 1; i <= 3; i++ {
		f.locations = append(f.locations, map[string]any{
			"country_code": "DE", "party_id": "EXA", "id": "LOC" + strconv.Itoa(i), "publish": true,
			"address": "Musterstrasse 1", "city": "Berlin", "country": "DEU",
			"coordinates": map[string]any{"latitude": "52.520008", "longitude": "13.404954"},
			"time_zone":   "Europe/Berlin", "last_updated": fmt.Sprintf("2026-01-0%dT10:00:00Z", i),
		})
	}
	return f
}

func (f *fakeCPO) versionsURL() string { return f.srv.URL + "/ocpi/versions" }

func (f *fakeCPO) set(fn func(*fakeCPO)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeCPO) token(r *http.Request) string {
	enc := strings.TrimPrefix(r.Header.Get("Authorization"), "Token ")
	b, _ := base64.StdEncoding.DecodeString(enc)
	return string(b)
}

func (f *fakeCPO) reply(w http.ResponseWriter, r *http.Request, functional bool, httpStatus, code int, data any) {
	f.mu.Lock()
	noEcho, noRouting, routingOnVersions, dataAsList := f.noRequestIDEcho, f.noRoutingHeaders, f.routingOnVersions, f.dataAsList
	f.mu.Unlock()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if !noEcho {
		h.Set("X-Request-ID", r.Header.Get("X-Request-ID"))
	}
	h.Set("X-Correlation-ID", r.Header.Get("X-Correlation-ID"))
	if (functional && !noRouting) || (!functional && routingOnVersions) {
		h.Set(emsp.HeaderFromCountryCode, "DE")
		h.Set(emsp.HeaderFromPartyID, "EXA")
		h.Set(emsp.HeaderToCountryCode, r.Header.Get(emsp.HeaderFromCountryCode))
		h.Set(emsp.HeaderToPartyID, r.Header.Get(emsp.HeaderFromPartyID))
	}
	if dataAsList {
		if m, ok := data.(map[string]any); ok {
			data = []any{m}
		}
	}
	w.WriteHeader(httpStatus)
	env := map[string]any{"status_code": code, "timestamp": time.Now().UTC().Format("2006-01-02T15:04:05Z")}
	if data != nil {
		env["data"] = data
	}
	_ = json.NewEncoder(w).Encode(env)
}

func (f *fakeCPO) serve(w http.ResponseWriter, r *http.Request) {
	tok := f.token(r)
	f.mu.Lock()
	registered := f.tokenB != ""
	okA := !registered && tok == f.tokenA
	okC := registered && tok == f.tokenC
	f.mu.Unlock()
	base := f.srv.URL + "/ocpi/2.3.0"
	switch {
	case r.URL.Path == "/ocpi/versions" && (okA || okC):
		f.reply(w, r, false, 200, 1000, []any{map[string]any{"version": "2.3.0", "url": base}})
	case r.URL.Path == "/ocpi/2.3.0" && (okA || okC):
		f.reply(w, r, false, 200, 1000, map[string]any{"version": "2.3.0", "endpoints": []any{
			map[string]any{"identifier": "credentials", "role": "SENDER", "url": base + "/credentials"},
			map[string]any{"identifier": "locations", "role": "SENDER", "url": base + "/locations"},
			map[string]any{"identifier": "commands", "role": "RECEIVER", "url": base + "/commands"},
			map[string]any{"identifier": "tokens", "role": "RECEIVER", "url": base + "/tokens"},
		}})
	case r.URL.Path == "/ocpi/2.3.0/credentials":
		f.serveCredentials(w, r, okA, okC)
	case r.URL.Path == "/ocpi/2.3.0/locations" && okC:
		f.serveLocations(w, r)
	case strings.HasPrefix(r.URL.Path, "/ocpi/2.3.0/commands/") && okC:
		f.mu.Lock()
		bad := f.commandHTTPError
		f.mu.Unlock()
		if bad {
			f.reply(w, r, true, 400, 2001, nil)
			return
		}
		f.reply(w, r, true, 200, 1000, map[string]any{"result": "ACCEPTED", "timeout": 30})
	case strings.HasPrefix(r.URL.Path, "/ocpi/2.3.0/tokens/") && okC:
		f.reply(w, r, true, 200, 1000, nil)
	default:
		f.reply(w, r, strings.Contains(r.URL.Path, "locations"), 401, 2000, nil)
	}
}

func (f *fakeCPO) serveCredentials(w http.ResponseWriter, r *http.Request, okA, okC bool) {
	switch {
	case r.Method == http.MethodPost && okA, r.Method == http.MethodPut && okC:
		var creds struct {
			Token string `json:"token"`
			URL   string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&creds)
		// The Receiver calls the Sender back with TOKEN_B.
		if err := f.callBack(creds.URL, creds.Token); err != nil {
			f.reply(w, r, false, 200, 3001, nil)
			return
		}
		f.mu.Lock()
		f.tokenB = creds.Token
		if !f.reuseTokenC || f.tokenC == "" {
			f.nextC++
			f.tokenC = "fake-token-c-" + strconv.Itoa(f.nextC)
		}
		c := f.tokenC
		f.mu.Unlock()
		f.reply(w, r, false, 200, 1000, f.creds(c))
	case r.Method == http.MethodPost && okC:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		f.reply(w, r, false, 405, 2000, nil)
	case r.Method == http.MethodGet && (okA || okC):
		f.reply(w, r, false, 200, 1000, f.creds(f.token(r)))
	case r.Method == http.MethodDelete && okC:
		f.mu.Lock()
		f.tokenB = ""
		f.mu.Unlock()
		f.reply(w, r, false, 200, 1000, nil)
	default:
		f.reply(w, r, false, 401, 2000, nil)
	}
}

func (f *fakeCPO) creds(token string) map[string]any {
	return map[string]any{"token": token, "url": f.versionsURL(), "roles": []any{map[string]any{
		"role": "CPO", "party_id": "EXA", "country_code": "DE", "business_details": map[string]any{"name": "Fake CPO"},
	}}}
}

// callBack GETs the Sender's versions and version details with token.
func (f *fakeCPO) callBack(versionsURL, token string) error {
	get := func(u string) (map[string]any, error) {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(token)))
		req.Header.Set("X-Request-ID", fmt.Sprint(time.Now().UnixNano()))
		req.Header.Set("X-Correlation-ID", "corr")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var env map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil || resp.StatusCode != 200 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return env, nil
	}
	env, err := get(versionsURL)
	if err != nil {
		return err
	}
	list, _ := env["data"].([]any)
	if len(list) == 0 {
		return fmt.Errorf("no versions")
	}
	v, _ := list[0].(map[string]any)
	_, err = get(fmt.Sprint(v["url"]))
	return err
}

func (f *fakeCPO) serveLocations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("answer400") != "" {
		f.reply(w, r, true, http.StatusBadRequest, 2001, nil)
		return
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 2 {
		limit = 2
	}
	end := min(offset+limit, len(f.locations))
	page := []any{}
	for _, l := range f.locations[min(offset, end):end] {
		page = append(page, l)
	}
	f.mu.Lock()
	noTotal := f.noTotalCount
	if f.dupAcrossPages && offset > 0 && len(page) > 0 {
		page[len(page)-1] = f.locations[0]
	}
	f.mu.Unlock()
	if !noTotal {
		w.Header().Set("X-Total-Count", strconv.Itoa(len(f.locations)))
	}
	w.Header().Set("X-Limit", strconv.Itoa(limit))
	if end < len(f.locations) && !f.noNextLink {
		w.Header().Set("Link", fmt.Sprintf(`<%s/ocpi/2.3.0/locations?offset=%d&limit=%d>; rel="next"`, f.srv.URL, end, limit))
	}
	f.reply(w, r, true, 200, 1000, page)
}

// newRegistered starts a mock and a fake CPO and registers the one with the
// other, checking that a compliant CPO makes no violation.
func newRegistered(t *testing.T, opts ...func(*emsp.Options)) (*emsp.EMSP, *fakeCPO) {
	t.Helper()
	var o emsp.Options
	for _, fn := range opts {
		fn(&o)
	}
	m, err := emsp.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	cpo := newFakeCPO(t)
	resp, err := m.Register(context.Background(), cpo.versionsURL(), cpo.tokenA)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if resp.StatusCode != 1000 {
		t.Fatalf("Register: status_code %d", resp.StatusCode)
	}
	if vs := m.Violations(); len(vs) != 0 {
		t.Fatalf("registering with a compliant CPO made violations: %v", vs)
	}
	return m, cpo
}

// cpoRequest sends a request to the mock as the CPO would, with every
// header right unless a mutate func changes them.
type cpoRequest struct {
	method, path string
	body         any
	token        string
	mutate       func(*http.Request)
}

type cpoAnswer struct {
	status int
	header http.Header
	env    map[string]any
}

func send(t *testing.T, m *emsp.EMSP, r cpoRequest) cpoAnswer {
	t.Helper()
	a, err := do(t, m, r, http.DefaultClient)
	if err != nil {
		t.Fatalf("%s %s: %v", r.method, r.path, err)
	}
	return a
}

// sendErr sends on a connection of its own, without retries, and returns
// the transport error.
func sendErr(t *testing.T, m *emsp.EMSP, r cpoRequest) error {
	t.Helper()
	_, err := do(t, m, r, &http.Client{Transport: &http.Transport{DisableKeepAlives: true}})
	return err
}

func do(t *testing.T, m *emsp.EMSP, r cpoRequest, client *http.Client) (cpoAnswer, error) {
	t.Helper()
	var body io.Reader
	if r.body != nil {
		raw, ok := r.body.([]byte)
		if !ok {
			raw, _ = json.Marshal(r.body)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(r.method, m.BaseURL()+r.path, body)
	if err != nil {
		t.Fatal(err)
	}
	tok := r.token
	if tok == "" {
		tok = m.TokenB()
	}
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(tok)))
	req.Header.Set("X-Request-ID", fmt.Sprintf("req-%d", time.Now().UnixNano()))
	req.Header.Set("X-Correlation-ID", "corr-1")
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if !strings.HasPrefix(r.path, "/versions") && !strings.HasPrefix(r.path, "/2.3.0/credentials") && r.path != "/2.3.0" {
		req.Header.Set(emsp.HeaderFromCountryCode, "DE")
		req.Header.Set(emsp.HeaderFromPartyID, "EXA")
		req.Header.Set(emsp.HeaderToCountryCode, "NL")
		req.Header.Set(emsp.HeaderToPartyID, "ABC")
	}
	if r.mutate != nil {
		r.mutate(req)
	}
	resp, err := client.Do(req)
	if err != nil {
		return cpoAnswer{}, err
	}
	defer resp.Body.Close()
	var env map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&env)
	return cpoAnswer{status: resp.StatusCode, header: resp.Header, env: env}, nil
}

func statusCode(a cpoAnswer) int {
	n, _ := a.env["status_code"].(float64)
	return int(n)
}

package cli_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/config"
)

// TestTokensThroughCPMSRun is ENG-919's Tokens receiver through a running cpms
// and the simulator: the partner registers, pushes an RFID token with PUT, a
// driver taps that card at the station, the session starts, and the Session
// the partner is sent names the token (cdr_token) with auth_method WHITELIST.
// A PATCH that invalidates the token then turns the same card away, and a
// token with whitelist NEVER is refused too: cpms has no real-time
// authorization in this build (see docs/guides/ocpi-tokens.md).
func TestTokensThroughCPMSRun(t *testing.T) {
	t.Parallel()
	const ocppPort, ocpiPort = 19890, 19891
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
	s.connect()

	ocpiURL := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(ocpiPort)) + "/ocpi/2.3.0/"
	do := func(method, path, token string, body any) (int, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, err := http.NewRequest(method, ocpiURL+path, &buf)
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
		var env map[string]any
		_ = json.Unmarshal(raw, &env)
		return resp.StatusCode, env
	}
	if status, _ := do(http.MethodPost, "credentials", cfg.OCPI.TokenA, map[string]any{
		"token": "emsp-token-b", "url": emsp.srv.URL + "/versions",
		"roles": []map[string]any{{"role": "EMSP", "party_id": "ABC", "country_code": "NL",
			"business_details": map[string]any{"name": "Fake"}}},
	}); status != http.StatusOK {
		t.Fatalf("POST credentials: HTTP %d", status)
	}

	const card = "NL-ABC-CARD1"
	token := func(uid, whitelist string) map[string]any {
		return map[string]any{
			"country_code": "NL", "party_id": "ABC", "uid": uid, "type": "RFID",
			"contract_id": "NL-ABC-C00012345-X", "issuer": "Fake", "valid": true, "whitelist": whitelist,
			"last_updated": "2030-01-01T00:00:00Z",
		}
	}
	tap := func(uid string) string {
		t.Helper()
		res, err := s.sim.Tap(context.Background(), 1, uid)
		if err != nil {
			t.Fatalf("Tap(%s): %v", uid, err)
		}
		return res.AuthorizeStatus
	}

	// Before the push the card is unknown.
	if got := tap(card); got != "Invalid" {
		t.Fatalf("Tap of an unknown card = %s, want Invalid", got)
	}

	// The partner pushes it, and the card is accepted: the session starts.
	if status, env := do(http.MethodPut, "tokens/NL/ABC/"+card, cfg.OCPI.TokenC, token(card, "ALWAYS")); status != http.StatusCreated || env["status_code"] != float64(1000) {
		t.Fatalf("PUT token: HTTP %d, %v", status, env)
	}
	if status, env := do(http.MethodGet, "tokens/NL/ABC/"+card, cfg.OCPI.TokenC, nil); status != http.StatusOK ||
		env["data"].(map[string]any)["whitelist"] != "ALWAYS" {
		t.Fatalf("GET token: HTTP %d, %v", status, env)
	}
	res, err := s.sim.Tap(context.Background(), 1, card)
	if err != nil || res.AuthorizeStatus != "Accepted" || res.StartStatus != "Accepted" || res.TransactionID == 0 {
		t.Fatalf("Tap of a pushed card = %+v, %v, want a started session", res, err)
	}

	reqs := emsp.waitFor(t, "the PUT of the session", 0, func(q sessionRequest) bool { return q.method == http.MethodPut })
	put := reqs[0]
	tok, _ := put.body["cdr_token"].(map[string]any)
	if put.body["auth_method"] != "WHITELIST" || tok["uid"] != card || tok["country_code"] != "NL" ||
		tok["party_id"] != "ABC" || tok["type"] != "RFID" || tok["contract_id"] != "NL-ABC-C00012345-X" || len(tok) != 5 {
		t.Errorf("session PUT: auth_method %v, cdr_token %v, want WHITELIST and the pushed token", put.body["auth_method"], tok)
	}
	if _, has := put.body["authorization_reference"]; has {
		t.Errorf("session PUT carries authorization_reference %v: nobody gave one", put.body["authorization_reference"])
	}
	if _, err := s.sim.StopWithTag(context.Background(), 1, ""); err != nil {
		t.Fatal(err)
	}

	// The partner invalidates the token with a PATCH: the card is turned away.
	if status, env := do(http.MethodPatch, "tokens/NL/ABC/"+card, cfg.OCPI.TokenC,
		map[string]any{"valid": false, "last_updated": "2030-01-02T00:00:00Z"}); status != http.StatusOK || env["status_code"] != float64(1000) {
		t.Fatalf("PATCH token: HTTP %d, %v", status, env)
	}
	if got := tap(card); got != "Invalid" {
		t.Errorf("Tap of an invalidated card = %s, want Invalid", got)
	}

	// whitelist NEVER means real-time authorization only, which this build
	// does not do: refused.
	if status, _ := do(http.MethodPut, "tokens/NL/ABC/NL-ABC-CARD2", cfg.OCPI.TokenC, token("NL-ABC-CARD2", "NEVER")); status != http.StatusCreated {
		t.Fatalf("PUT NEVER token: HTTP %d", status)
	}
	if got := tap("NL-ABC-CARD2"); got != "Invalid" {
		t.Errorf("Tap of a NEVER card = %s, want Invalid", got)
	}

	// The pushed tokens are in state.json: they survive a restart.
	s.stopRun()
	s.startRun()
	if status, env := do(http.MethodGet, "tokens/NL/ABC/"+card, cfg.OCPI.TokenC, nil); status != http.StatusOK ||
		env["data"].(map[string]any)["valid"] != false {
		t.Errorf("GET after a restart: HTTP %d, %v", status, env)
	}
}

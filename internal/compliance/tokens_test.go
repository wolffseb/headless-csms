package compliance_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// TestScenarioTokensPushedAndUsed is ENG-919's Tokens receiver against the
// strict mock: the eMSP pushes a Token (PUT), reads it back (GET), changes it
// (PATCH) and invalidates it; a driver taps the card at the charger, and the
// session the mock is sent carries the token. Every request and response is
// validated by the mock (mod_tokens.asciidoc § Receiver Interface).
func TestScenarioTokensPushedAndUsed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.connectCharger()
	m := r.emsp
	c := ctx(t)

	const uid = "NL-ABC-CARD1"
	tok := m.Token(uid, "RFID")
	tok["whitelist"] = "ALWAYS"
	tok["visual_number"] = "DF000-2001-8999-1"
	tok["group_id"] = "DF000-2001-8999"
	tok["language"] = "nl"
	tok["energy_contract"] = map[string]any{"supplier_name": "Example Energy", "contract_id": "0123456789"}

	// An unknown card is refused, and a GET of it is a 404 with 2004.
	if res, err := r.sim.Tap(c, 1, uid); err != nil || res.AuthorizeStatus != "Invalid" {
		t.Fatalf("Tap of an unknown card = %+v, %v", res, err)
	}
	if resp, err := m.GetToken(c, uid, "RFID"); err != nil || resp.HTTPStatus != http.StatusNotFound || resp.StatusCode != 2004 {
		t.Fatalf("GET of an unknown token = %+v, %v", resp, err)
	}

	if resp, err := m.PutToken(c, tok); err != nil || resp.HTTPStatus != http.StatusCreated || resp.StatusCode != 1000 {
		t.Fatalf("PUT = %+v, %v, want 201 and 1000", resp, err)
	}
	if resp, err := m.PutToken(c, tok); err != nil || resp.HTTPStatus != http.StatusOK || resp.StatusCode != 1000 {
		t.Fatalf("second PUT = %+v, %v, want 200 and 1000", resp, err)
	}
	// GetToken compares what comes back with what the mock pushed.
	if resp, err := m.GetToken(c, uid, "RFID"); err != nil || resp.HTTPStatus != http.StatusOK {
		t.Fatalf("GET = %+v, %v", resp, err)
	}

	// The card works at the station; the session names the token.
	res, err := r.sim.Tap(c, 1, uid)
	if err != nil || res.AuthorizeStatus != "Accepted" || !res.Started {
		t.Fatalf("Tap of a pushed card = %+v, %v", res, err)
	}
	s := m.WaitForSession(t, 10*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	ct, _ := s.Current["cdr_token"].(map[string]any)
	if s.String("auth_method") != "WHITELIST" || ct["uid"] != uid || ct["contract_id"] != tok["contract_id"] {
		t.Errorf("session: auth_method %s, cdr_token %v; want WHITELIST and the pushed token", s.String("auth_method"), ct)
	}
	r.stopLocal(1)
	// The CDR sealed from that session names the same token and method.
	cdr := m.WaitForCDR(t, 15*time.Second, func(c emsp.CDRRecord) bool {
		ct, _ := c.Body["cdr_token"].(map[string]any)
		return ct["uid"] == uid
	})
	cct, _ := cdr.Body["cdr_token"].(map[string]any)
	if cdr.Body["auth_method"] != "WHITELIST" || cct["contract_id"] != tok["contract_id"] || cct["party_id"] != ct["party_id"] {
		t.Errorf("CDR: auth_method %v, cdr_token %v; want WHITELIST and %v", cdr.Body["auth_method"], cct, ct)
	}
	if _, has := cdr.Body["authorization_reference"]; has {
		t.Errorf("CDR carries authorization_reference %v: nobody gave one", cdr.Body["authorization_reference"])
	}

	// PATCH changes only what it names, and a PATCH that invalidates the token
	// turns the card away.
	patch := map[string]any{"valid": false, "last_updated": time.Now().UTC().Format("2006-01-02T15:04:05Z")}
	if resp, err := m.PatchToken(c, uid, "RFID", patch); err != nil || resp.StatusCode != 1000 {
		t.Fatalf("PATCH = %+v, %v", resp, err)
	}
	if resp, err := m.GetToken(c, uid, "RFID"); err != nil || resp.Object()["valid"] != false || resp.Object()["visual_number"] != "DF000-2001-8999-1" {
		t.Fatalf("GET after PATCH = %+v, %v", resp, err)
	}
	if res, err := r.sim.Tap(c, 1, uid); err != nil || res.AuthorizeStatus != "Invalid" {
		t.Errorf("Tap of an invalidated card = %+v, %v", res, err)
	}

	// PATCH of a token cpms does not have: 404, 2004.
	// (HTTP 200: only a GET of a missing object is a 404.)
	if resp, err := m.PatchToken(c, "NL-ABC-NOBODY", "RFID", patch); err != nil || resp.HTTPStatus != http.StatusOK || resp.StatusCode != 2004 {
		t.Errorf("PATCH of an unknown token = %+v, %v", resp, err)
	}
}

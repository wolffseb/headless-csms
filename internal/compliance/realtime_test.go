package compliance_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// TestScenarioRealTimeAuthorization is ENG-808 against the strict mock: a
// card cpms does not know is asked about with POST
// tokens/{uid}/authorize?type=RFID and the location reference
// (mod_tokens.asciidoc § POST Method); the mock validates the request, and the
// session it is then sent carries the token of its answer and the
// authorization_reference, if it gave one (mod_sessions.asciidoc,
// mod_tokens.asciidoc § AuthorizationInfo).
func TestScenarioRealTimeAuthorization(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(o *rigOptions) { o.extraOCPI = "  authorize_timeout: 1s\n"; o.evses = 4 })
	r.register()
	r.connectCharger()
	m := r.emsp
	c := ctx(t)

	// ALLOWED with a reference: Authorize and StartTransaction cost one request.
	m.SetAuthorization("RT-ALLOWED-1", emsp.Authorization{Allowed: "ALLOWED", Reference: "ref-rt-1"})
	res, err := r.sim.Tap(c, 1, "RT-ALLOWED-1")
	if err != nil || res.AuthorizeStatus != "Accepted" || !res.Started {
		t.Fatalf("Tap of an allowed card = %+v, %v", res, err)
	}
	s := m.WaitForSession(t, 10*time.Second, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	if s.String("auth_method") != "AUTH_REQUEST" || s.String("authorization_reference") != "ref-rt-1" {
		t.Errorf("session: auth_method %s, authorization_reference %s", s.String("auth_method"), s.String("authorization_reference"))
	}
	if ct, _ := s.Current["cdr_token"].(map[string]any); ct["uid"] != "RT-ALLOWED-1" {
		t.Errorf("cdr_token = %v", ct)
	}
	if n := len(m.AuthRequests()); n != 1 {
		t.Errorf("the mock got %d authorization requests, want 1", n)
	}
	r.stopLocal(1)
	// The CDR of that session names the same token, method and reference.
	cdr := m.WaitForCDR(t, 15*time.Second, func(c emsp.CDRRecord) bool {
		ct, _ := c.Body["cdr_token"].(map[string]any)
		return ct["uid"] == "RT-ALLOWED-1"
	})
	if cdr.Body["auth_method"] != "AUTH_REQUEST" || cdr.Body["authorization_reference"] != "ref-rt-1" {
		t.Errorf("CDR: auth_method %v, authorization_reference %v; want AUTH_REQUEST and ref-rt-1",
			cdr.Body["auth_method"], cdr.Body["authorization_reference"])
	}

	// ALLOWED without one (Fryte's eMSP gives none) starts a session too.
	m.SetAuthorization("RT-ALLOWED-2", emsp.Authorization{Allowed: "ALLOWED"})
	if res, err := r.sim.Tap(c, 2, "RT-ALLOWED-2"); err != nil || !res.Started {
		t.Fatalf("Tap of an allowed card without a reference = %+v, %v", res, err)
	}
	m.WaitForSession(t, 10*time.Second, func(s emsp.SessionRecord) bool {
		return s.String("auth_method") == "AUTH_REQUEST" && s.Current["authorization_reference"] == nil && s.Status() == "ACTIVE" &&
			func() bool { ct, _ := s.Current["cdr_token"].(map[string]any); return ct["uid"] == "RT-ALLOWED-2" }()
	})
	r.stopLocal(2)

	// A StartTransaction with no Authorize before it (a station that leaves
	// the check to the CSMS) is asked about too.
	m.SetAuthorization("RT-START-1", emsp.Authorization{Allowed: "ALLOWED", Reference: "ref-rt-3"})
	if res, err := r.sim.StartWithTag(c, 3, "RT-START-1"); err != nil || !res.Started {
		t.Fatalf("StartWithTag of an allowed card = %+v, %v", res, err)
	}
	m.WaitForSession(t, 10*time.Second, func(s emsp.SessionRecord) bool {
		return s.String("authorization_reference") == "ref-rt-3" && s.String("auth_method") == "AUTH_REQUEST"
	})
	r.stopLocal(3)

	// Everything else is Invalid.
	for _, a := range []string{"BLOCKED", "EXPIRED", "NO_CREDIT", "NOT_ALLOWED"} {
		uid := "RT-" + a
		m.SetAuthorization(uid, emsp.Authorization{Allowed: a})
		if res, err := r.sim.Tap(c, 4, uid); err != nil || res.AuthorizeStatus != "Invalid" {
			t.Errorf("Tap of a %s card = %+v, %v", a, res, err)
		}
	}
	// An unknown token: HTTP 404, 2004, no data.
	if res, err := r.sim.Tap(c, 4, "RT-UNKNOWN"); err != nil || res.AuthorizeStatus != "Invalid" {
		t.Errorf("Tap of an unknown card = %+v, %v", res, err)
	}
	// A refused StartTransaction: a real transaction id, ended again by the
	// station as DeAuthorized, and no session.
	before := len(m.Sessions())
	if res, err := r.sim.StartWithTag(c, 4, "RT-BLOCKED"); err != nil || res.Started || res.StartStatus != "Invalid" {
		t.Errorf("StartWithTag of a blocked card = %+v, %v", res, err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := len(m.Sessions()); got != before {
		t.Errorf("a refused start made %d sessions", got-before)
	}
}

// TestScenarioRealTimeAuthorizationFaults: an eMSP that errors, is slow, or is
// gone gets the station an Invalid, in time, and never an Accepted.
func TestScenarioRealTimeAuthorizationFaults(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(o *rigOptions) { o.extraOCPI = "  authorize_timeout: 1s\n" })
	r.register()
	r.connectCharger()
	m := r.emsp
	c := ctx(t)

	m.SetAuthorization("RT-FAULT", emsp.Authorization{Allowed: "ALLOWED"})
	for name, f := range map[string]emsp.Fault{
		"HTTP 503": {Kind: emsp.FaultHTTPStatus, HTTPStatus: 503},
		"3000":     {Kind: emsp.FaultOCPIStatus, OCPIStatus: 3000},
		"dropped":  {Kind: emsp.FaultDrop},
		"too slow": {Kind: emsp.FaultDelay, Delay: 3 * time.Second},
	} {
		m.InjectFault(emsp.ModTokens, http.MethodPost, f)
		began := time.Now()
		res, err := r.sim.Tap(c, 1, "RT-FAULT")
		if err != nil || res.AuthorizeStatus != "Invalid" {
			t.Errorf("%s: Tap = %+v, %v, want Invalid", name, res, err)
		}
		if took := time.Since(began); took > 2500*time.Millisecond {
			t.Errorf("%s: the station waited %v", name, took)
		}
	}
	m.ClearFaults()

	if err := m.SetUnreachable(true); err != nil {
		t.Fatal(err)
	}
	if res, err := r.sim.Tap(c, 1, "RT-FAULT"); err != nil || res.AuthorizeStatus != "Invalid" {
		t.Errorf("unreachable: Tap = %+v, %v, want Invalid", res, err)
	}
	if err := m.SetUnreachable(false); err != nil {
		t.Fatal(err)
	}
	if res, err := r.sim.Tap(c, 1, "RT-FAULT"); err != nil || res.AuthorizeStatus != "Accepted" {
		t.Errorf("back again: Tap = %+v, %v, want Accepted", res, err)
	}
}

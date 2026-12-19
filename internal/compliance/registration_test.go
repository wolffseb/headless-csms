package compliance_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
	"github.com/wolffseb/cli-cpms/internal/ocpitest/ocpischema"
)

// Scenario 1: the versions and credentials handshake.
//
// cpms is always the Receiver of the registration (credentials.asciidoc §
// Registration: "one platform has to be selected as Sender"); it cannot start
// one. "Both directions" is therefore the requests in both directions within
// the one flow: the mock calls cpms with TOKEN_A and TOKEN_C, and cpms calls
// the mock back with TOKEN_B. The mock validates every one of them and every
// answer; the rig fails the test on any violation.
func TestScenarioRegistration(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.emsp

	// transport_and_format.asciidoc § Authorization header: "If the header
	// is missing or the credentials token doesn't match any known party then
	// the server SHALL respond with an HTTP 401 - Unauthorized status code."
	for _, tok := range []string{"made-up-token", emsp.NoToken} {
		resp, err := m.Call(ctx(t), emsp.CallSpec{Module: emsp.ModVersions, Method: http.MethodGet, URL: r.versionsURL(),
			Token: tok, AllowHTTP: []int{http.StatusUnauthorized}})
		if err != nil || resp.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("GET versions with a wrong token: %v %+v", err, resp)
		}
	}

	// The versions and version details, with TOKEN_A.
	if _, err := m.FetchCPOEndpoints(ctx(t), r.versionsURL(), rigTokenA); err != nil {
		t.Fatal(err)
	}
	// version_information_endpoint.asciidoc § Version details endpoint: the
	// modules cpms serves, each in the role it plays, under its root.
	var got []string
	for _, ep := range m.CPOEndpoints() {
		got = append(got, ep.Identifier+" "+ep.Role)
		if want := r.ocpiURL("2.3.0/" + ep.Identifier); ep.URL != want {
			t.Errorf("%s URL = %s, want %s", ep.Identifier, ep.URL, want)
		}
	}
	slices.Sort(got)
	if want := []string{"cdrs SENDER", "commands RECEIVER", "credentials SENDER", "locations SENDER", "sessions SENDER", "tokens RECEIVER"}; !slices.Equal(got, want) {
		t.Errorf("version details list %v, want %v", got, want)
	}
	// "When a server receives a request with a valid CREDENTIALS_TOKEN_A, on
	// another module than: credentials or versions, the server SHALL respond
	// with an HTTP 401 - Unauthorized status code."
	locURL, _ := m.CPOEndpoint(emsp.ModLocations, "SENDER")
	if resp, err := m.Call(ctx(t), emsp.CallSpec{Module: emsp.ModLocations, Method: http.MethodGet, URL: locURL,
		Token: rigTokenA, AllowHTTP: []int{http.StatusUnauthorized}}); err != nil || resp.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("GET locations with TOKEN_A: %v %+v", err, resp)
	}
	// credentials.asciidoc § PUT and § DELETE: "MUST return a HTTP status code
	// 405: method not allowed if the client has not been registered yet".
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		var body any
		if method == http.MethodPut {
			body = m.OurCredentials("unused-token-b")
		}
		resp, err := m.CredentialsCall(ctx(t), method, rigTokenA, body)
		if err != nil || resp.HTTPStatus != http.StatusMethodNotAllowed {
			t.Errorf("%s credentials before registering: %v %+v", method, err, resp)
		}
	}

	// POST: cpms calls the mock back with TOKEN_B (validated by the mock's
	// server side), then answers with TOKEN_C.
	callbacks := m.Received(emsp.ModVersions, http.MethodGet)
	resp := r.register()
	if n := m.Received(emsp.ModVersions, http.MethodGet) - callbacks; n != 2 {
		t.Errorf("cpms fetched the mock's versions and details %d times during the POST, want 2", n)
	}
	tokenC1 := m.TokenC()
	if roles := m.CPORoles(); len(roles) != 1 || roles[0] != (emsp.PartyRole{Role: "CPO", CountryCode: cpoCountry, PartyID: cpoParty}) {
		t.Errorf("roles = %+v", roles)
	}
	if u, _ := resp.Object()["url"].(string); u != r.versionsURL() {
		t.Errorf("credentials url = %q, want %q", u, r.versionsURL())
	}
	st := r.status()
	if !st.OCPI.Registered || st.OCPI.Party != "NL*ABC" || st.OCPI.PushEndpoint != m.ModuleURL(emsp.ModLocations) {
		t.Errorf("cpms status after registering: %+v", st.OCPI)
	}

	// The registered endpoints answer with TOKEN_C.
	creds, err := m.CredentialsCall(ctx(t), http.MethodGet, tokenC1, nil)
	if err != nil || creds.StatusCode != 1000 || creds.Object()["token"] != tokenC1 {
		t.Errorf("GET credentials with TOKEN_C: %v %+v", err, creds)
	}
	if _, err := m.Pull(ctx(t), emsp.ModLocations, emsp.PullQuery{}); err != nil {
		t.Errorf("GET locations with TOKEN_C: %v", err)
	}
	// "The CREDENTIALS_TOKEN_A can then be thrown away, it MAY no longer be
	// used."
	if resp, err := m.Call(ctx(t), emsp.CallSpec{Module: emsp.ModVersions, Method: http.MethodGet, URL: r.versionsURL(),
		Token: rigTokenA, AllowHTTP: []int{http.StatusUnauthorized}}); err != nil || resp.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("GET versions with TOKEN_A after registering: %v %+v", err, resp)
	}
	// credentials.asciidoc § POST Method: "This method MUST return a HTTP
	// status code 405: method not allowed if the client has already been
	// registered before."
	if resp, err := m.CredentialsCall(ctx(t), http.MethodPost, tokenC1, m.OurCredentials("another-token-b")); err != nil || resp.HTTPStatus != http.StatusMethodNotAllowed {
		t.Errorf("POST credentials when registered: %v %+v", err, resp)
	}

	// PUT: cpms fetches the mock's endpoints again with the new TOKEN_B, and
	// answers with a new TOKEN_C; the old one no longer works.
	callbacks = m.Received(emsp.ModVersions, http.MethodGet)
	if resp, err := m.UpdateCredentials(ctx(t)); err != nil || resp.StatusCode != 1000 {
		t.Fatalf("PUT credentials: %v %+v", err, resp)
	}
	if n := m.Received(emsp.ModVersions, http.MethodGet) - callbacks; n != 2 {
		t.Errorf("cpms fetched the mock's versions and details %d times during the PUT, want 2", n)
	}
	tokenC2 := m.TokenC()
	if tokenC2 == tokenC1 {
		t.Errorf("PUT answered with the same TOKEN_C")
	}
	if resp, err := m.CredentialsCall(ctx(t), http.MethodGet, tokenC1, nil); err != nil || resp.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("GET credentials with the old TOKEN_C: %v %+v", err, resp)
	}

	// Commands answer too: an UNLOCK_CONNECTOR on an EVSE with a socket,
	// whose CommandResult comes back on the response_url with TOKEN_B.
	r.connectCharger()
	id, cmd, err := m.SendCommand(ctx(t), "UNLOCK_CONNECTOR", map[string]any{
		"location_id": locationID, "evse_uid": evseUID(2), "connector_id": "1"})
	if err != nil || cmd.Object()["result"] != "ACCEPTED" {
		t.Fatalf("UNLOCK_CONNECTOR: %v %+v", err, cmd)
	}
	if res := m.WaitForCommandResult(t, 0, id, 1); res["result"] != "ACCEPTED" {
		t.Errorf("CommandResult = %v", res)
	}

	// DELETE: unregistered, TOKEN_C stops working, TOKEN_A works again.
	if resp, err := m.Unregister(ctx(t)); err != nil || resp.StatusCode != 1000 {
		t.Fatalf("DELETE credentials: %v %+v", err, resp)
	}
	if resp, err := m.CredentialsCall(ctx(t), http.MethodGet, tokenC2, nil); err != nil || resp.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("GET credentials with TOKEN_C after DELETE: %v %+v", err, resp)
	}
	r.waitStatus("cpms unregistered", func(st socket.Status) bool { return !st.OCPI.Registered })

	// Registering again: "If successful, the server must generate a new
	// credentials token" (the mock checks it is one it never had).
	r.register()
	if m.TokenC() == tokenC1 || m.TokenC() == tokenC2 {
		t.Errorf("a second registration handed out an old TOKEN_C")
	}

	// The operator unregisters: cpms tells the mock with a DELETE on its
	// credentials, with TOKEN_B and without routing headers, and from then
	// on calls the mock no more (the mock records any call as a violation).
	r.mustCLI("ocpi", "unregister")
	if !m.UnregisteredByCPO() {
		t.Error("cpms did not DELETE the mock's credentials")
	}
	r.startLocal(1)
	r.waitStatus("EVSE 1 CHARGING", func(st socket.Status) bool { return st.EVSEs[0].Status == "CHARGING" })
	time.Sleep(200 * time.Millisecond) // past the push debounce: nothing may arrive
}

// Version negotiation and call-back failures during the POST.
func TestScenarioRegistrationErrors(t *testing.T) {
	t.Parallel()

	t.Run("no mutual version", func(t *testing.T) {
		t.Parallel()
		// status_codes.asciidoc § 3xxx: "3002 Unsupported version".
		r := newRig(t, func(o *rigOptions) { o.emsp.Versions = []string{"2.2.1"} })
		resp, err := r.emsp.Register(ctx(t), r.versionsURL(), rigTokenA)
		if err != nil || resp.HTTPStatus != http.StatusOK || resp.StatusCode != 3002 {
			t.Fatalf("POST with no mutual version: %v %+v", err, resp)
		}
		if st := r.status(); st.OCPI.Registered {
			t.Error("registered without a mutual version")
		}
	})

	t.Run("client API unusable", func(t *testing.T) {
		t.Parallel()
		// credentials.asciidoc § Errors during registration: "When the server
		// connects back to the client during the credentials registration, it
		// might encounter problems. When this happens, the server should add
		// the status code 3001 in the response to the POST from the client."
		r := newRig(t)
		m := r.emsp
		if _, err := m.FetchCPOEndpoints(ctx(t), r.versionsURL(), rigTokenA); err != nil {
			t.Fatal(err)
		}
		body := m.OurCredentials("some-token-b")
		body["url"] = "http://127.0.0.1:1/ocpi/versions"
		resp, err := m.CredentialsCall(ctx(t), http.MethodPost, rigTokenA, body)
		if err != nil || resp.HTTPStatus != http.StatusOK || resp.StatusCode != 3001 {
			t.Fatalf("POST with an unreachable versions URL: %v %+v", err, resp)
		}
		if st := r.status(); st.OCPI.Registered {
			t.Error("registered although the call back failed")
		}
	})
}

// The existing Locations behaviour as regression: a paginated pull and an
// EVSE status PATCH, both checked by the mock.
func TestScenarioLocations(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.connectCharger()
	m := r.emsp

	// GET List, one object per page asked for: X-Total-Count, X-Limit and
	// Link are checked on every page.
	locs, err := m.Pull(ctx(t), emsp.ModLocations, emsp.PullQuery{Limit: 1})
	if err != nil || len(locs) != 1 || locs[0]["id"] != locationID {
		t.Fatalf("pull: %v %v", err, locs)
	}
	// A date_from after every last_updated: an empty page, still paginated.
	if locs, err := m.Pull(ctx(t), emsp.ModLocations, emsp.PullQuery{DateFrom: time.Now().Add(time.Hour)}); err != nil || len(locs) != 0 {
		t.Errorf("pull from the future: %v %v", err, locs)
	}
	for _, segs := range [][]string{{locationID}, {locationID, evseUID(1)}, {locationID, evseUID(1), "1"}} {
		obj := map[int]*ocpischema.Object{1: ocpischema.Location, 2: ocpischema.EVSE, 3: ocpischema.Connector}[len(segs)]
		if resp, err := m.GetObject(ctx(t), emsp.ModLocations, obj, segs...); err != nil || resp.StatusCode != 1000 {
			t.Errorf("GET %s: %v %+v", strings.Join(segs, "/"), err, resp)
		}
	}

	// A status change at the charger is PATCHed to the mock's receiver.
	r.startLocal(1)
	u := m.WaitForLocationUpdate(t, 0, func(u emsp.LocationUpdate) bool {
		return u.Method == http.MethodPatch && u.EVSEUID == evseUID(1) && u.Body["status"] == "CHARGING"
	})
	if u.CountryCode != cpoCountry || u.PartyID != cpoParty || u.LocationID != locationID {
		t.Errorf("PATCH URL names %s/%s/%s", u.CountryCode, u.PartyID, u.LocationID)
	}
	// And back when the session ends; the mock checks last_updated does not
	// go back between the two.
	r.stopLocal(1)
	m.WaitForLocationUpdate(t, 0, func(u emsp.LocationUpdate) bool {
		return u.EVSEUID == evseUID(1) && u.Body["status"] == "AVAILABLE"
	})
}

// The deviation, tested the other way: with ocpi.token_c set, cpms hands out
// that token on every POST and PUT, which credentials.asciidoc § POST Method
// and § PUT Method forbid ("the server must generate a new credentials
// token"). The mock records exactly that, once per handshake that reused it,
// and nothing else.
func TestScenarioRegistrationStaticTokenC(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(o *rigOptions) { o.staticTokenC = true })
	m := r.emsp
	r.register()
	if m.TokenC() != rigTokenC {
		t.Fatalf("TOKEN_C = %q, want the configured one", m.TokenC())
	}
	if resp, err := m.UpdateCredentials(ctx(t)); err != nil || resp.StatusCode != 1000 {
		t.Fatalf("PUT: %v %+v", err, resp)
	}
	if resp, err := m.Unregister(ctx(t)); err != nil || resp.StatusCode != 1000 {
		t.Fatalf("DELETE: %v %+v", err, resp)
	}
	r.register()
	got := m.Consume(func(emsp.Violation) bool { return true })
	if len(got) != 2 {
		t.Fatalf("want two violations (PUT, second POST), got %d: %v", len(got), got)
	}
	for i, ref := range []string{"credentials.asciidoc § PUT Method", "credentials.asciidoc § POST Method"} {
		if got[i].Ref != ref || !strings.Contains(got[i].Rule, "must generate a new credentials token") {
			t.Errorf("violation %d = %s, want the reused token under %s", i, got[i], ref)
		}
	}
}

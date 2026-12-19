package compliance_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/emsp"
)

// Scenario: how cpms answers requests that are wrong in different ways.
//
// status_codes.asciidoc § Status codes:
//
//	"The transport layer ends after a message is correctly parsed into a
//	(semantically unvalidated) JSON structure. When a message does not
//	contain a valid JSON string, the HTTP error 400 - Bad request MUST be
//	returned."
//	"If a request is syntactically valid JSON and addresses an existing
//	resource, and comes from a sender that is successfully authenticated and
//	authorized, this request is supposed to have reached the OCPI layer. To
//	such a request, an HTTP error status code MUST NOT be returned."
//	"In case of a GET request, when the resource does NOT exist, the server
//	SHOULD return a HTTP 404 - Not Found."
//
// So: 400 for a body that is not JSON; 401 for a missing or wrong token
// (transport_and_format.asciidoc § Authorization header); 404 for a GET of an
// object that does not exist; HTTP 200 with a 2xxx OCPI status for everything
// else that is wrong, however wrong. credentials.asciidoc § POST/PUT/DELETE
// Method name HTTP 405 for a method the registration state does not allow.
// The mock rejects any other HTTP error, and a 400 for valid JSON.
func TestScenarioInvalidRequests(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.connectCharger()
	m := r.emsp

	credsURL, _ := m.CPOEndpoint(emsp.ModCredentials, "")
	cmdBase, _ := m.CPOEndpoint(emsp.ModCommands, "RECEIVER")
	locURL, _ := m.CPOEndpoint(emsp.ModLocations, "SENDER")
	cmdURL := strings.TrimSuffix(cmdBase, "/") + "/START_SESSION"

	type tc struct {
		name   string
		module string
		method string
		url    string
		body   any
		http   int
		code   int
	}
	cases := []tc{
		// Not JSON: HTTP 400.
		{"credentials PUT, not JSON", emsp.ModCredentials, http.MethodPut, credsURL, []byte("{not json"), 400, 2001},
		{"credentials PUT, empty body", emsp.ModCredentials, http.MethodPut, credsURL, []byte(""), 400, 2001},
		{"command, not JSON", emsp.ModCommands, http.MethodPost, cmdURL, []byte(`{"location_id": `), 400, 2001},
		{"command, JSON followed by more", emsp.ModCommands, http.MethodPost, cmdURL, []byte(`{} {}`), 400, 2001},

		// Valid JSON that is not a valid object: HTTP 200, OCPI 2001.
		{"credentials PUT, a JSON string", emsp.ModCredentials, http.MethodPut, credsURL, []byte(`"credentials"`), 200, 2001},
		{"credentials PUT, a field of the wrong type", emsp.ModCredentials, http.MethodPut, credsURL, []byte(`{"token": 5, "url": "http://x/", "roles": []}`), 200, 2001},
		{"credentials PUT, required fields missing", emsp.ModCredentials, http.MethodPut, credsURL, map[string]any{"token": "x"}, 200, 2001},
		{"credentials PUT, no roles", emsp.ModCredentials, http.MethodPut, credsURL, map[string]any{"token": "x", "url": "http://127.0.0.1:1/ocpi/versions", "roles": []any{}}, 200, 2001},
		{"command, an array", emsp.ModCommands, http.MethodPost, cmdURL, []byte(`[]`), 200, 2001},
		{"command, a field of the wrong type", emsp.ModCommands, http.MethodPost, cmdURL, []byte(`{"response_url": 5, "location_id": "x"}`), 200, 2001},
		{"command, fields missing", emsp.ModCommands, http.MethodPost, cmdURL, map[string]any{"location_id": locationID}, 200, 2001},
		{"command, response_url on a stranger's host", emsp.ModCommands, http.MethodPost, cmdURL,
			map[string]any{"location_id": locationID, "evse_uid": evseUID(1), "token": m.Token("STRANGER1", "RFID"), "response_url": "http://203.0.113.9/ocpi/commands/START_SESSION/x"}, 200, 2001},
		{"locations list, date_from that is no date", emsp.ModLocations, http.MethodGet, locURL + "?date_from=yesterday", nil, 200, 2001},
		{"locations list, date_to that is no date", emsp.ModLocations, http.MethodGet, locURL + "?date_to=2026-13-45T00:00:00Z", nil, 200, 2001},
		{"locations list, negative offset", emsp.ModLocations, http.MethodGet, locURL + "?offset=-1", nil, 200, 2001},
		{"locations list, offset that is no number", emsp.ModLocations, http.MethodGet, locURL + "?offset=abc", nil, 200, 2001},
		{"locations list, limit 0", emsp.ModLocations, http.MethodGet, locURL + "?limit=0", nil, 200, 2001},

		// A GET of what does not exist: HTTP 404.
		{"unknown location", emsp.ModLocations, http.MethodGet, locURL + "/NOPE", nil, 404, 2003},
		{"unknown EVSE", emsp.ModLocations, http.MethodGet, locURL + "/" + locationID + "/NOPE", nil, 404, 2003},
		{"unknown connector", emsp.ModLocations, http.MethodGet, locURL + "/" + locationID + "/" + evseUID(1) + "/NOPE", nil, 404, 2003},

		// A method the module does not have (mod_locations.asciidoc § Sender
		// Interface: POST "n/a"): HTTP 405. The specification names 405 for
		// credentials only; for the rest this is the reading that a method an
		// endpoint does not define is not a request "addressing an existing
		// resource". An unknown path is a 404 for the same reason.
		{"locations, a method it does not have", emsp.ModLocations, http.MethodPost, locURL, map[string]any{}, 405, 2000},
		{"a path that is no module", emsp.ModVersions, http.MethodGet, strings.TrimSuffix(locURL, "/locations") + "/nothing", nil, 404, 2000},

		// Not allowed in: HTTP 401.
		{"locations, wrong token", emsp.ModLocations, http.MethodGet, locURL + "?token=1", "WRONG", 401, 2000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := emsp.CallSpec{Module: c.module, Method: c.method, URL: c.url, Token: m.TokenC(), Body: c.body, AllowHTTP: []int{c.http}}
			if s, ok := c.body.(string); ok && s == "WRONG" {
				spec.Body, spec.Token = nil, "made-up-token"
			}
			resp, err := m.Call(ctx(t), spec)
			if err != nil {
				t.Fatal(err)
			}
			if resp.HTTPStatus != c.http || resp.StatusCode != c.code {
				t.Errorf("HTTP %d, status_code %d (%s); want HTTP %d, status_code %d", resp.HTTPStatus, resp.StatusCode, resp.StatusMessage, c.http, c.code)
			}
		})
	}

	// credentials.asciidoc § POST Method: "MUST return a HTTP status code 405:
	// method not allowed if the client has already been registered before."
	if resp, err := m.CredentialsCall(ctx(t), http.MethodPost, m.TokenC(), m.OurCredentials("another-token-b")); err != nil || resp.HTTPStatus != http.StatusMethodNotAllowed {
		t.Errorf("POST credentials when registered: %v %+v", err, resp)
	}

	// None of it changed the registration or the charger.
	if st := r.status(); !st.OCPI.Registered || !st.ChargePoint.Online {
		t.Errorf("registered=%v online=%v after the invalid requests", st.OCPI.Registered, st.ChargePoint.Online)
	}
	if _, err := url.Parse(locURL); err != nil {
		t.Fatal(err)
	}
}

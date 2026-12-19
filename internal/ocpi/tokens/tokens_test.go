package tokens_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	ocpitokens "github.com/wolffseb/cli-cpms/internal/ocpi/tokens"
	"github.com/wolffseb/cli-cpms/internal/state"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

// The credentials token of the partner in these tests, made up.
const partnerToken = "emsp-token-c-0001"

// harness is the Tokens module on an OCPI server, over a real core and
// state store, with a registered partner "NL*ABC" that is an eMSP.
type harness struct {
	t     *testing.T
	cfg   *config.Config
	core  *core.Service
	store *statetest.Store
	srv   *ocpi.Server
	url   string
	reg   *state.OCPIRegistration
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg, err := config.Load(filepath.Join("..", "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, cfg: cfg, store: statetest.New(t)}
	h.reg = &state.OCPIRegistration{Roles: []state.PartyRole{
		{CountryCode: "NL", PartyID: "ABC", Role: "EMSP"},
		{CountryCode: "DE", PartyID: "HUB", Role: "NSP"},
	}}
	h.core = core.New(cfg, core.WithStore(h.store), core.WithLogger(slog.New(slog.DiscardHandler)))
	t.Cleanup(h.core.Close)

	srv, err := ocpi.New(ocpi.Options{
		Bind: "127.0.0.1:0", PublicBaseURL: cfg.OCPI.PublicBaseURL,
		Auth: ocpi.AuthenticatorFunc(func(token string) ocpi.Access {
			if token == partnerToken {
				return ocpi.AccessModules
			}
			return ocpi.AccessNone
		}),
		Party:   ocpi.Party{CountryCode: cfg.OCPI.CountryCode, PartyID: cfg.OCPI.PartyID},
		Partner: func() (ocpi.Party, bool) { return ocpi.Party{CountryCode: "NL", PartyID: "ABC"}, true },
		Log:     slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	rcv, err := ocpitokens.New(ocpitokens.Options{Config: cfg, Core: h.core, Partner: h, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if err := rcv.Mount(srv); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	h.srv = srv
	h.url = "http://" + srv.Addr() + strings.TrimPrefix(srv.VersionURL(), cfg.OCPI.PublicBaseURL[:strings.Index(cfg.OCPI.PublicBaseURL, "/ocpi")]) + "/tokens"
	return h
}

// Registration makes the harness the Partner of the module.
func (h *harness) Registration() *state.OCPIRegistration { return h.reg }

// reply is what the module answered.
type reply struct {
	status int
	header http.Header
	env    struct {
		Data          json.RawMessage `json:"data"`
		StatusCode    int             `json:"status_code"`
		StatusMessage string          `json:"status_message"`
		Timestamp     string          `json:"timestamp"`
	}
	hasData bool
}

func (h *harness) do(method, path string, body any, headers ...string) reply {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.url+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(partnerToken)))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	r := reply{status: resp.StatusCode, header: resp.Header}
	if err := json.Unmarshal(raw, &r.env); err != nil {
		h.t.Fatalf("%s %s: answer is not an OCPI envelope: %v\n%s", method, path, err, raw)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	_, r.hasData = fields["data"]
	return r
}

// token is a complete Token as the spec's own full RFID example has it.
func token() map[string]any {
	return map[string]any{
		"country_code": "NL", "party_id": "ABC", "uid": "04A1B2C3D4", "type": "RFID",
		"contract_id": "NL-ABC-C00012345-X", "visual_number": "DF000-2001-8999-1", "issuer": "Example eMSP",
		"group_id": "DF000-2001-8999", "valid": true, "whitelist": "ALLOWED", "language": "it",
		"default_profile_type": "GREEN",
		"energy_contract":      map[string]any{"supplier_name": "Example Energy", "contract_id": "0123456789"},
		"last_updated":         "2026-12-10T17:25:10Z",
	}
}

const tokenURL = "/NL/ABC/04A1B2C3D4"

func without(m map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

func with(m map[string]any, kv ...any) map[string]any {
	out := without(m)
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func (r reply) wantOCPI(t *testing.T, what string, httpStatus, code int) {
	t.Helper()
	if r.status != httpStatus || r.env.StatusCode != code {
		t.Errorf("%s: HTTP %d, status_code %d (%q), want HTTP %d, status_code %d",
			what, r.status, r.env.StatusCode, r.env.StatusMessage, httpStatus, code)
	}
}

// mod_tokens.asciidoc, "PUT Method": "New or updated Token objects are pushed
// from the eMSP to the CPO." transport_and_format/status_codes: "HTTP 201 -
// Created when the object has been newly created in the server system", "HTTP
// 200 - Ok when the object already existed and has successfully been
// updated". The answer has no data: "leave the data field unset".
func TestPutCreatesThenReplaces(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	r := h.do(http.MethodPut, tokenURL, token())
	r.wantOCPI(t, "first PUT", http.StatusCreated, 1000)
	if r.hasData && string(r.env.Data) != "null" {
		t.Errorf("PUT answer has data %s, want none", r.env.Data)
	}
	if r.env.Timestamp == "" {
		t.Error("the answer has no timestamp")
	}

	// A second PUT replaces: optional fields left out revert to null
	// ("Optional fields that are not included will revert to their default
	// value", transport_and_format.asciidoc, "PUT").
	short := without(token(), "visual_number", "group_id", "language", "default_profile_type", "energy_contract")
	short["valid"] = false
	h.do(http.MethodPut, tokenURL, short).wantOCPI(t, "second PUT", http.StatusOK, 1000)

	g := h.do(http.MethodGet, tokenURL, nil)
	g.wantOCPI(t, "GET", http.StatusOK, 1000)
	var got map[string]any
	if err := json.Unmarshal(g.env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(short) || got["valid"] != false || got["last_updated"] != "2026-12-10T17:25:10Z" {
		t.Errorf("GET = %v, want the second PUT's Token %v", got, short)
	}
}

// mod_tokens.asciidoc, "GET Method": "Retrieve a Token as it is stored in the
// CPO system." The Token comes back with every field it was pushed with.
func TestGetReturnsTheTokenAsPushed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPut, tokenURL, token()).wantOCPI(t, "PUT", http.StatusCreated, 1000)

	g := h.do(http.MethodGet, tokenURL, nil)
	g.wantOCPI(t, "GET", http.StatusOK, 1000)
	var got map[string]any
	if err := json.Unmarshal(g.env.Data, &got); err != nil {
		t.Fatal(err)
	}
	want := token()
	if !jsonEqual(got, want) {
		t.Errorf("GET = %v\nwant %v", got, want)
	}

	// The uid is a CiString: the URL's case does not matter.
	h.do(http.MethodGet, "/nl/abc/04a1b2c3d4", nil).wantOCPI(t, "GET in lower case", http.StatusOK, 1000)
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// mod_tokens.asciidoc, "Request Parameters": "type ... Default if omitted:
// RFID". A Token of another type with the same uid is another Token.
func TestTypeDefaultsToRFIDAndIsPartOfTheIdentity(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	app := with(token(), "type", "APP_USER", "whitelist", "NEVER")
	h.do(http.MethodPut, tokenURL+"?type=APP_USER", app).wantOCPI(t, "PUT APP_USER", http.StatusCreated, 1000)
	h.do(http.MethodPut, tokenURL, token()).wantOCPI(t, "PUT RFID", http.StatusCreated, 1000)

	for q, want := range map[string]string{"": "RFID", "?type=RFID": "RFID", "?type=APP_USER": "APP_USER"} {
		g := h.do(http.MethodGet, tokenURL+q, nil)
		g.wantOCPI(t, "GET"+q, http.StatusOK, 1000)
		var got struct{ Type string }
		_ = json.Unmarshal(g.env.Data, &got)
		if got.Type != want {
			t.Errorf("GET%s returned type %s, want %s", q, got.Type, want)
		}
	}
	// "type" in the body must be the URL's.
	h.do(http.MethodPut, tokenURL+"?type=APP_USER", token()).wantOCPI(t, "type RFID body for APP_USER URL", http.StatusOK, 2001)
	h.do(http.MethodPut, tokenURL, app).wantOCPI(t, "type APP_USER body for default URL", http.StatusOK, 2001)
}

// status_codes.asciidoc: "In case of a GET request, when the resource does NOT
// exist, the server SHOULD return a HTTP 404 - Not Found", and 2004 is
// "Unknown Token".
func TestGetOfAnUnknownTokenIs404(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	h.do(http.MethodGet, tokenURL, nil).wantOCPI(t, "GET", http.StatusNotFound, 2004)
	h.do(http.MethodPut, tokenURL, token())
	h.do(http.MethodGet, tokenURL+"?type=OTHER", nil).wantOCPI(t, "GET of another type", http.StatusNotFound, 2004)
	h.do(http.MethodGet, "/NL/ABC/NOBODY", nil).wantOCPI(t, "GET of another uid", http.StatusNotFound, 2004)
}

// mod_tokens.asciidoc, "Token Object", the table: required fields have
// Card. 1, strings have lengths, enums have values; status_codes.asciidoc,
// 2001: "Invalid or missing parameters". The request reached the OCPI layer,
// so "an HTTP error status code MUST NOT be returned": HTTP 200.
func TestPutRefusesAnInvalidToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	tests := []struct {
		name string
		body any
	}{
		{"missing country_code", without(token(), "country_code")},
		{"missing party_id", without(token(), "party_id")},
		{"missing uid", without(token(), "uid")},
		{"missing type", without(token(), "type")},
		{"missing contract_id", without(token(), "contract_id")},
		{"missing issuer", without(token(), "issuer")},
		{"missing valid", without(token(), "valid")},
		{"missing whitelist", without(token(), "whitelist")},
		{"missing last_updated", without(token(), "last_updated")},
		{"null valid", with(token(), "valid", nil)},
		{"valid is a string", with(token(), "valid", "true")},
		{"uid is a number", with(token(), "uid", 12345)},
		{"country_code too long", with(token(), "country_code", "NLD")},
		{"party_id too long", with(token(), "party_id", "ABCD")},
		{"uid too long", with(token(), "uid", strings.Repeat("A", 37))},
		{"contract_id too long", with(token(), "contract_id", strings.Repeat("A", 37))},
		{"group_id too long", with(token(), "group_id", strings.Repeat("A", 37))},
		{"issuer too long", with(token(), "issuer", strings.Repeat("a", 65))},
		{"visual_number too long", with(token(), "visual_number", strings.Repeat("a", 65))},
		{"contract_id not ASCII", with(token(), "contract_id", "NL-ÄBC")},
		{"contract_id with a tab", with(token(), "contract_id", "NL\tABC")},
		{"whitelist unknown", with(token(), "whitelist", "SOMETIMES")},
		{"whitelist in lower case", with(token(), "whitelist", "always")},
		{"default_profile_type unknown", with(token(), "default_profile_type", "FASTEST")},
		{"language of three letters", with(token(), "language", "ita")},
		{"language with a digit", with(token(), "language", "i1")},
		{"energy_contract without supplier", with(token(), "energy_contract", map[string]any{"contract_id": "1"})},
		{"energy_contract is a string", with(token(), "energy_contract", "none")},
		{"last_updated with an offset", with(token(), "last_updated", "2026-12-10T17:25:10+00:00")},
		{"last_updated is not a time", with(token(), "last_updated", "yesterday")},
		// DateTime is string(25): this one has 27 characters.
		{"last_updated too long", with(token(), "last_updated", "2026-12-10T17:25:10.123456Z")},
		{"last_updated an impossible date", with(token(), "last_updated", "2026-13-10T17:25:10Z")},
		{"body is an array", []any{token()}},
		{"body is a string", `"token"`},
		{"body is null", `null`},
		{"body differs: uid", with(token(), "uid", "OTHER")},
		{"body differs: party_id", with(token(), "party_id", "XYZ")},
		{"body differs: country_code", with(token(), "country_code", "DE")},
	}
	for _, tc := range tests {
		r := h.do(http.MethodPut, tokenURL, tc.body)
		r.wantOCPI(t, tc.name, http.StatusOK, 2001)
		if r.hasData && string(r.env.Data) != "null" {
			t.Errorf("%s: an error answer has data %s", tc.name, r.env.Data)
		}
	}
	if n := len(h.core.Tokens()); n != 0 {
		t.Errorf("%d tokens were stored from invalid bodies", n)
	}
}

// OpenEnum: "room for [implementers] to use other values", so a type this
// build has not heard of is not an error.
func TestAnUnknownTokenTypeIsAccepted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	b := with(token(), "type", "NFC_PHONE")
	h.do(http.MethodPut, tokenURL+"?type=NFC_PHONE", b).wantOCPI(t, "PUT", http.StatusCreated, 1000)
}

// types: a DateTime has optional fractional seconds and may omit the zone.
func TestLastUpdatedFormats(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for i, lu := range []string{"2026-12-10T17:25:10Z", "2026-12-10T17:25:10", "2026-12-10T17:25:10.2Z", "2026-12-10T17:25:10.123"} {
		code := http.StatusCreated
		if i > 0 {
			code = http.StatusOK
		}
		h.do(http.MethodPut, tokenURL, with(token(), "last_updated", lu)).wantOCPI(t, lu, code, 1000)
	}
	g := h.do(http.MethodGet, tokenURL, nil)
	var got struct {
		LastUpdated string `json:"last_updated"`
	}
	_ = json.Unmarshal(g.env.Data, &got)
	if got.LastUpdated != "2026-12-10T17:25:10.123Z" {
		t.Errorf("last_updated = %s, want 2026-12-10T17:25:10.123Z", got.LastUpdated)
	}
}

// Unknown fields are not an error: OCPI peers add fields, and ignoring what
// the spec does not describe is how extensions stay possible.
func TestUnknownFieldsAreIgnored(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPut, tokenURL, with(token(), "x_vendor", map[string]any{"a": 1})).wantOCPI(t, "PUT", http.StatusCreated, 1000)
	g := h.do(http.MethodGet, tokenURL, nil)
	if strings.Contains(string(g.env.Data), "x_vendor") {
		t.Errorf("GET returned an unknown field: %s", g.env.Data)
	}
}

// status_codes.asciidoc: "When a message does not contain a valid JSON string,
// the HTTP error 400 - Bad request MUST be returned."
func TestABodyThatIsNotJSONIs400(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		h.do(method, tokenURL, `{"valid": `).wantOCPI(t, method+" with broken JSON", http.StatusBadRequest, 2001)
		h.do(method, tokenURL, ``).wantOCPI(t, method+" with no body", http.StatusBadRequest, 2001)
	}
}

// transport_and_format.asciidoc, "Errors": "When a client tries to access an
// object with a URL that has a different country_code and/or party_id than
// one of the CredentialsRoles given during the credentials handshake, it is
// allowed to respond with an HTTP 404 status code, this way blocking client
// access to objects that do not belong to them."
func TestAnotherPartiesURLIs404(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	other := with(token(), "party_id", "XYZ")
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/NL/XYZ/04A1B2C3D4"}, {http.MethodGet, "/NL/XYZ/04A1B2C3D4"},
		{http.MethodPatch, "/NL/XYZ/04A1B2C3D4"}, {http.MethodPut, "/DE/ABC/04A1B2C3D4"},
		// The partner's NSP role is not an eMSP role: it owns no tokens.
		{http.MethodPut, "/DE/HUB/04A1B2C3D4"},
	} {
		r := h.do(tc.method, tc.path, other)
		if r.status != http.StatusNotFound || r.env.StatusCode/1000 != 2 {
			t.Errorf("%s %s: HTTP %d, status_code %d, want 404 with a 2xxx code", tc.method, tc.path, r.status, r.env.StatusCode)
		}
	}
	if len(h.core.Tokens()) != 0 {
		t.Error("a token of another party was stored")
	}
	// Party ids are CiStrings.
	h.do(http.MethodPut, "/nl/abc/04A1B2C3D4", token()).wantOCPI(t, "PUT in lower case", http.StatusCreated, 1000)

	// With no registration there is nobody whose tokens these are.
	h.reg = nil
	h.do(http.MethodGet, tokenURL, nil).wantOCPI(t, "GET unregistered", http.StatusNotFound, 2000)
}

// mod_tokens.asciidoc, "PATCH Method": "only the fields/objects that have to
// be updated have to be present, other fields/objects that are not specified
// are considered unchanged." The example is the invalidation of a Token.
func TestPatchChangesOnlyWhatItNames(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPut, tokenURL, token())

	h.do(http.MethodPatch, tokenURL, map[string]any{"valid": false, "last_updated": "2026-12-11T08:00:00Z"}).
		wantOCPI(t, "PATCH", http.StatusOK, 1000)

	want := with(token(), "valid", false, "last_updated", "2026-12-11T08:00:00Z")
	g := h.do(http.MethodGet, tokenURL, nil)
	var got map[string]any
	_ = json.Unmarshal(g.env.Data, &got)
	if !jsonEqual(got, want) {
		t.Errorf("after PATCH, GET = %v\nwant %v", got, want)
	}

	// An optional field set to null is removed; one inside energy_contract
	// is replaced with the object.
	h.do(http.MethodPatch, tokenURL, map[string]any{
		"group_id": nil, "energy_contract": map[string]any{"supplier_name": "Other Energy"},
		"whitelist": "NEVER", "last_updated": "2026-12-11T09:00:00Z",
	}).wantOCPI(t, "second PATCH", http.StatusOK, 1000)
	tok, _ := h.core.Token(core.NewTokenKey("NL", "ABC", "04A1B2C3D4", "RFID"))
	if tok.GroupID != "" || tok.Whitelist != core.WhitelistNever || tok.EnergyContract == nil ||
		tok.EnergyContract.SupplierName != "Other Energy" || tok.EnergyContract.ContractID != "" || tok.VisualNumber == "" {
		t.Errorf("token after the second PATCH = %+v", tok)
	}
}

// mod_tokens.asciidoc: "Any request to the PATCH method SHALL contain the
// last_updated field." status_codes.asciidoc, 2001: "Invalid or missing
// parameters, for example: missing last_updated field in a PATCH request."
func TestPatchWithoutLastUpdatedIs2001(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPut, tokenURL, token())

	h.do(http.MethodPatch, tokenURL, map[string]any{"valid": false}).wantOCPI(t, "PATCH without last_updated", http.StatusOK, 2001)
	h.do(http.MethodPatch, tokenURL, map[string]any{"valid": false, "last_updated": nil}).wantOCPI(t, "PATCH with null last_updated", http.StatusOK, 2001)
	if tok, _ := h.core.Token(core.NewTokenKey("NL", "ABC", "04A1B2C3D4", "RFID")); !tok.Valid {
		t.Error("a PATCH without last_updated changed the token")
	}
}

// A PATCH that would leave an invalid Token is refused as a whole.
func TestInvalidPatchesChangeNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPut, tokenURL, token())

	for name, patch := range map[string]map[string]any{
		"unknown whitelist":    {"whitelist": "SOMETIMES"},
		"valid not a boolean":  {"valid": "no"},
		"required set to null": {"issuer": nil},
		"another uid":          {"uid": "OTHER"},
		"another party":        {"party_id": "XYZ"},
		"another type":         {"type": "APP_USER"},
		"bad last_updated":     {"valid": false, "last_updated": "never"},
	} {
		if _, ok := patch["last_updated"]; !ok {
			patch["last_updated"] = "2026-12-12T00:00:00Z"
		}
		h.do(http.MethodPatch, tokenURL, patch).wantOCPI(t, name, http.StatusOK, 2001)
	}
	g := h.do(http.MethodGet, tokenURL, nil)
	var got map[string]any
	_ = json.Unmarshal(g.env.Data, &got)
	if !jsonEqual(got, token()) {
		t.Errorf("the token changed: %v", got)
	}
	h.do(http.MethodPatch, tokenURL, `[1]`).wantOCPI(t, "array", http.StatusOK, 2001)
}

// transport_and_format.asciidoc, "PATCH": "In case a PATCH request fails, the
// client is expected to call the GET method ... If the object doesn't exist,
// the client should do a PUT." So a PATCH of a Token we do not have is a 404
// with 2004 (Unknown Token), and creates nothing. The HTTP status is 200: the
// spec has the 404 for a GET ("when the resource does NOT exist, the server
// SHOULD return a HTTP 404"), and "an HTTP error status code MUST NOT be
// returned" to a request that reached the OCPI layer (status_codes.asciidoc).
func TestPatchOfAnUnknownTokenIs404(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPatch, tokenURL, map[string]any{"valid": false, "last_updated": "2026-12-11T08:00:00Z"}).
		wantOCPI(t, "PATCH", http.StatusOK, 2004)
	if len(h.core.Tokens()) != 0 {
		t.Error("a PATCH created a token")
	}
}

// mod_tokens.asciidoc, "Receiver Interface": POST and DELETE are "n/a"
// ("Tokens cannot be removed").
func TestPostAndDeleteAreNotAllowed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPut, tokenURL, token())
	for _, m := range []string{http.MethodPost, http.MethodDelete} {
		if r := h.do(m, tokenURL, token()); r.status != http.StatusMethodNotAllowed {
			t.Errorf("%s: HTTP %d, want 405", m, r.status)
		}
	}
	if len(h.core.Tokens()) != 1 {
		t.Error("the token is gone")
	}
}

// transport_and_format.asciidoc, "Message Routing Headers": "When
// implementing OCPI these four headers SHALL be implemented for any
// request/response to/from a Functional Module." The answer is from us and to
// whoever sent the request.
func TestAnswersCarryTheRoutingHeaders(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	cc, party := h.cfg.OCPI.CountryCode, h.cfg.OCPI.PartyID

	check := func(what string, r reply, toCC, toParty string) {
		t.Helper()
		for name, want := range map[string]string{
			"OCPI-from-country-code": cc, "OCPI-from-party-id": party,
			"OCPI-to-country-code": toCC, "OCPI-to-party-id": toParty,
		} {
			if got := r.header.Get(name); got != want {
				t.Errorf("%s: %s = %q, want %q", what, name, got, want)
			}
		}
	}
	from := []string{"OCPI-from-country-code", "NL", "OCPI-from-party-id", "ABC", "OCPI-to-country-code", cc, "OCPI-to-party-id", party}
	check("PUT", h.do(http.MethodPut, tokenURL, token(), from...), "NL", "ABC")
	check("GET", h.do(http.MethodGet, tokenURL, nil, from...), "NL", "ABC")
	check("a refusal", h.do(http.MethodPut, tokenURL, with(token(), "uid", "X"), from...), "NL", "ABC")
	// A request without them is answered to the party in its URL.
	check("PUT without routing headers", h.do(http.MethodGet, tokenURL, nil), "NL", "ABC")
	check("unknown token", h.do(http.MethodGet, "/NL/ABC/NOBODY", nil), "NL", "ABC")
}

// The module needs registration like every functional module.
func TestTheModuleNeedsModuleAccess(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	req, _ := http.NewRequest(http.MethodGet, h.url+tokenURL, nil)
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte("another-token")))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("HTTP %d, want 401", resp.StatusCode)
	}
}

// Version details list the module as a RECEIVER, which is what tells the
// partner where to push (version_information_endpoint.asciidoc).
func TestVersionDetailsListTheTokensReceiver(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	req, _ := http.NewRequest(http.MethodGet, strings.TrimSuffix(h.url, "/tokens"), nil)
	req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(partnerToken)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var env struct {
		Data struct {
			Endpoints []struct{ Identifier, Role, URL string }
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	for _, e := range env.Data.Endpoints {
		if e.Identifier == "tokens" {
			if e.Role != "RECEIVER" || e.URL != h.cfg.OCPI.PublicBaseURL+"/2.3.0/tokens" {
				t.Errorf("tokens endpoint = %+v", e)
			}
			return
		}
	}
	t.Errorf("version details list no tokens endpoint: %+v", env.Data.Endpoints)
}

// Tokens are kept in state.json: a cpms that restarts still knows the
// partner's cards.
func TestTokensSurviveARestart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.do(http.MethodPut, tokenURL, token())
	h.do(http.MethodPatch, tokenURL, map[string]any{"valid": false, "last_updated": "2026-12-11T08:00:00Z"})

	again := core.New(h.cfg, core.WithStore(h.store), core.WithLogger(slog.New(slog.DiscardHandler)))
	defer again.Close()
	tok, ok := again.Token(core.NewTokenKey("NL", "ABC", "04A1B2C3D4", "RFID"))
	if !ok || tok.Valid || tok.Whitelist != core.WhitelistAllowed || tok.EnergyContract == nil ||
		!tok.LastUpdated.Equal(time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("after a restart the token is %+v (found %v)", tok, ok)
	}
}

// A token that cannot be written to state.json is not acknowledged: the eMSP
// is told the OCPI layer failed (3000), and keeps its copy to push again.
func TestAFailedWriteIsA3000(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.store.Fail(true)
	h.do(http.MethodPut, tokenURL, token()).wantOCPI(t, "PUT", http.StatusOK, 3000)
}

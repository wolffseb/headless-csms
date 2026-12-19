package tokens_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/client"
	ocpitokens "github.com/wolffseb/cli-cpms/internal/ocpi/tokens"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// authRequest is one real-time authorization the fake eMSP got.
type authRequest struct {
	method, path, rawQuery string
	header                 http.Header
	body                   map[string]any
}

// fakeSender is an eMSP's Tokens SENDER interface.
type fakeSender struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []authRequest
	// reply writes the answer.
	reply func(w http.ResponseWriter, r *http.Request)
}

func newFakeSender(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) *fakeSender {
	t.Helper()
	f := &fakeSender{reply: reply}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		q := authRequest{method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery, header: r.Header.Clone()}
		_ = json.Unmarshal(raw, &q.body)
		f.mu.Lock()
		f.requests = append(f.requests, q)
		f.mu.Unlock()
		f.reply(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSender) got() []authRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]authRequest(nil), f.requests...)
}

func writeJSON(w http.ResponseWriter, httpStatus, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": data, "status_code": code, "status_message": "x", "timestamp": "2026-12-19T10:00:00Z",
	})
}

// info is an AuthorizationInfo with every field.
func info(allowed string) map[string]any {
	return map[string]any{
		"allowed": allowed,
		"token": map[string]any{
			"country_code": "NL", "party_id": "ABC", "uid": "04A1B2C3D4", "type": "RFID",
			"contract_id": "NL-ABC-C00012345-X", "issuer": "Example eMSP", "valid": true, "whitelist": "NEVER",
			"last_updated": "2026-12-10T17:25:10Z",
		},
		"location":                map[string]any{"location_id": "SITE-01", "evse_uids": []string{"EVSE-1"}},
		"authorization_reference": "ref-1",
	}
}

type fakeRegistration struct {
	reg *state.OCPIRegistration
	c   *client.Client

	mu     sync.Mutex
	scoped []context.CancelFunc
}

// end ends the registration as an unregistration does: the calls opened with
// Begin are cancelled.
func (f *fakeRegistration) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cancel := range f.scoped {
		cancel()
	}
	f.scoped = nil
}

func (f *fakeRegistration) Registration() *state.OCPIRegistration { return f.reg }

func (f *fakeRegistration) Begin(ctx context.Context, registration time.Time) (context.Context, context.CancelFunc, bool) {
	if f.reg == nil || !f.reg.RegisteredAt.Equal(registration) {
		return ctx, func() {}, false
	}
	c, cancel := context.WithCancel(ctx)
	f.mu.Lock()
	f.scoped = append(f.scoped, cancel)
	f.mu.Unlock()
	return c, cancel, true
}
func (f *fakeRegistration) Client() *client.Client { return f.c }

const tokenB = "emsp-token-b-0001"

func newAuthorizer(t *testing.T, tokensURL string) (*ocpitokens.Authorizer, *fakeRegistration, *config.Config) {
	t.Helper()
	cfg, err := config.Load(filepath.Join("..", "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistration{}
	reg.reg = &state.OCPIRegistration{
		Roles:     []state.PartyRole{{CountryCode: "NL", PartyID: "ABC", Role: "EMSP"}},
		Endpoints: []state.Endpoint{{Identifier: "tokens", Role: "SENDER", URL: tokensURL}, {Identifier: "tokens", Role: "RECEIVER", URL: "https://wrong.example/tokens"}},
	}
	reg.c = client.New(client.Options{Token: func() string { return tokenB }, Log: slog.New(slog.DiscardHandler)}).
		Routed(func() (ocpi.Party, ocpi.Party) {
			var to ocpi.Party
			if r := reg.reg; r != nil && len(r.Roles) > 0 {
				to = ocpi.Party{CountryCode: r.Roles[0].CountryCode, PartyID: r.Roles[0].PartyID}
			}
			return ocpi.Party{CountryCode: cfg.OCPI.CountryCode, PartyID: cfg.OCPI.PartyID}, to
		})
	a, err := ocpitokens.NewAuthorizer(ocpitokens.AuthorizerOptions{Registration: reg, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return a, reg, cfg
}

func request(evses ...string) core.RealTimeRequest {
	return core.RealTimeRequest{IDTag: "04A1B2C3D4", LocationID: "SITE-01", EVSEUIDs: evses}
}

// mod_tokens.asciidoc, "POST Method": "{tokens_endpoint_url}{token_uid}/authorize[?type={type}]",
// "The `/authorize` is required for the real-time authorize request", with the
// LocationReferences as the body: location_id and evse_uids. The call is a
// functional-module call, so it carries the routing headers (transport_and_format.asciidoc,
// "Message Routing Headers"), and the credentials token.
func TestTheRequestIsTheSpecs(t *testing.T) {
	t.Parallel()
	f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 1000, info("ALLOWED")) })
	a, _, cfg := newAuthorizer(t, f.srv.URL+"/emsp/2.3.0/tokens")

	if _, err := a.Authorize(context.Background(), request("EVSE-1", "EVSE-2")); err != nil {
		t.Fatal(err)
	}
	got := f.got()
	if len(got) != 1 {
		t.Fatalf("%d requests", len(got))
	}
	q := got[0]
	if q.method != http.MethodPost || q.path != "/emsp/2.3.0/tokens/04A1B2C3D4/authorize" || q.rawQuery != "type=RFID" {
		t.Errorf("request = %s %s?%s, want POST /emsp/2.3.0/tokens/04A1B2C3D4/authorize?type=RFID", q.method, q.path, q.rawQuery)
	}
	if loc, _ := q.body["location_id"].(string); loc != "SITE-01" || fmt.Sprint(q.body["evse_uids"]) != "[EVSE-1 EVSE-2]" || len(q.body) != 2 {
		t.Errorf("body = %v, want location_id SITE-01 and both evse_uids", q.body)
	}
	for name, want := range map[string]string{
		"OCPI-from-country-code": cfg.OCPI.CountryCode, "OCPI-from-party-id": cfg.OCPI.PartyID,
		"OCPI-to-country-code": "NL", "OCPI-to-party-id": "ABC",
		"Authorization": "Token " + base64.StdEncoding.EncodeToString([]byte(tokenB)),
		"Content-Type":  "application/json",
	} {
		if got := q.header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if q.header.Get("X-Request-ID") == "" || q.header.Get("X-Correlation-ID") == "" {
		t.Error("the request has no X-Request-ID or X-Correlation-ID")
	}
}

// The URL ends with the endpoint as the partner lists it, with or without a
// trailing slash, and a uid is escaped.
func TestTheURLIsBuiltFromTheEndpoint(t *testing.T) {
	t.Parallel()
	f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 404, 2004, nil) })
	for _, suffix := range []string{"/tokens", "/tokens/"} {
		a, _, _ := newAuthorizer(t, f.srv.URL+suffix)
		req := request("EVSE-1")
		req.IDTag = "A B/C"
		_, _ = a.Authorize(context.Background(), req)
	}
	for _, q := range f.got() {
		if q.path != "/tokens/A B/C/authorize" {
			t.Errorf("path = %q", q.path)
		}
	}
	if n := len(f.got()); n != 2 {
		t.Errorf("%d requests", n)
	}
}

// ENG-808: ALLOWED is the only yes. The answer's token and reference come
// through: "authorization_reference ... when given, this reference will be
// provided in the relevant Session and/or CDR".
func TestAllowedCarriesTheTokenAndTheReference(t *testing.T) {
	t.Parallel()
	f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 1000, info("ALLOWED")) })
	a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")

	ans, err := a.Authorize(context.Background(), request("EVSE-1"))
	if err != nil || !ans.Allowed || ans.Reference != "ref-1" {
		t.Fatalf("answer = %+v, %v", ans, err)
	}
	want := core.CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "04A1B2C3D4", Type: "RFID", ContractID: "NL-ABC-C00012345-X"}
	if ans.Token != want {
		t.Errorf("token = %+v, want %+v", ans.Token, want)
	}
}

// Fryte's eMSP returns no authorization_reference from real-time
// authorization, and the answer's location is optional: neither is needed.
func TestAllowedWithNeitherReferenceNorLocation(t *testing.T) {
	t.Parallel()
	f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) {
		i := info("ALLOWED")
		delete(i, "authorization_reference")
		delete(i, "location")
		writeJSON(w, 200, 1000, i)
	})
	a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
	ans, err := a.Authorize(context.Background(), request("EVSE-1"))
	if err != nil || !ans.Allowed || ans.Reference != "" || ans.Token.UID != "04A1B2C3D4" {
		t.Errorf("answer = %+v, %v", ans, err)
	}
}

// mod_tokens.asciidoc, "AllowedType enum" and "AuthorizationInfo": the five
// values; anything but ALLOWED keeps the card out.
func TestEveryOtherAllowedTypeIsNo(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"BLOCKED", "EXPIRED", "NO_CREDIT", "NOT_ALLOWED", "allowed", "MAYBE"} {
		t.Run(v, func(t *testing.T) {
			t.Parallel()
			f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 1000, info(v)) })
			a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
			ans, err := a.Authorize(context.Background(), request("EVSE-1"))
			if err != nil || ans.Allowed || ans.Status != v {
				t.Errorf("answer = %+v, %v; want a no with status %s", ans, err, v)
			}
		})
	}
}

// mod_tokens.asciidoc: "When the eMSP does not know the Token, the eMSP SHALL
// respond with an HTTP status code: 404 (Not Found)", and "If the token is not
// known, the response SHALL contain the status code: 2004: Unknown Token, and
// no data field". Not enough information is 2002. Those are answers, all no.
func TestAnUnknownTokenIsANo(t *testing.T) {
	t.Parallel()
	for name, reply := range map[string]func(http.ResponseWriter, *http.Request){
		"404 with 2004": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 404, 2004, nil) },
		"404 plain":     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) },
		"200 with 2004": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 2004, nil) },
		"200 with 2002": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 2002, nil) },
		"401":           func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 401, 2000, nil) },
		"400":           func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 400, 2001, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeSender(t, reply)
			a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
			ans, err := a.Authorize(context.Background(), request("EVSE-1"))
			if err != nil || ans.Allowed {
				t.Errorf("answer = %+v, %v; want a no, not an error", ans, err)
			}
		})
	}
}

// A partner that is not there, or fails, is "cannot get a response" (what
// ALLOWED_OFFLINE is about): refused connection, a timeout, an HTTP 5xx, a
// 3xxx status.
func TestNoAnswerIsOffline(t *testing.T) {
	t.Parallel()

	t.Run("refused connection", func(t *testing.T) {
		t.Parallel()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		a, _, _ := newAuthorizer(t, "http://"+addr+"/tokens")
		if _, err := a.Authorize(context.Background(), request("EVSE-1")); !errors.Is(err, core.ErrRealTimeOffline) {
			t.Errorf("err = %v, want offline", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		f := newFakeSender(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		t.Cleanup(func() { close(release) })
		a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		began := time.Now()
		if _, err := a.Authorize(ctx, request("EVSE-1")); !errors.Is(err, core.ErrRealTimeOffline) {
			t.Errorf("err = %v, want offline", err)
		}
		if time.Since(began) > 2*time.Second {
			t.Error("the call outlived its context")
		}
	})
	for name, reply := range map[string]func(http.ResponseWriter, *http.Request){
		"HTTP 500":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) },
		"HTTP 503":      func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 503, 3000, nil) },
		"200 with 3000": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 3000, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeSender(t, reply)
			a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
			if _, err := a.Authorize(context.Background(), request("EVSE-1")); !errors.Is(err, core.ErrRealTimeOffline) {
				t.Errorf("err = %v, want offline", err)
			}
		})
	}
}

// An answer that cannot be used is an error that is not "offline": a partner
// that answers is not away.
func TestAnAnswerThatIsNotUnderstoodIsAnErrorButNotOffline(t *testing.T) {
	t.Parallel()
	for name, reply := range map[string]func(http.ResponseWriter, *http.Request){
		"data is a string": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 1000, "ALLOWED") },
		"no data":          func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 1000, nil) },
		"no allowed":       func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, 1000, map[string]any{"token": nil}) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeSender(t, reply)
			a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
			ans, err := a.Authorize(context.Background(), request("EVSE-1"))
			if ans.Allowed || err == nil {
				t.Errorf("answer = %+v, %v", ans, err)
			}
			if errors.Is(err, core.ErrRealTimeOffline) {
				t.Errorf("a partner that answered was taken for offline: %v", err)
			}
		})
	}

	// A body that is no OCPI envelope at all is a refusal like any other
	// HTTP answer that is not a success.
	f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("<html>"))
	})
	a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
	if ans, err := a.Authorize(context.Background(), request("EVSE-1")); ans.Allowed || errors.Is(err, core.ErrRealTimeOffline) {
		t.Errorf("answer = %+v, %v", ans, err)
	}
}

// mod_tokens.asciidoc, AuthorizationInfo.location: "Only the EVSEs the EV
// driver is allowed to charge at are returned". An ALLOWED for other EVSEs,
// or another location, or another token, is not permission for this.
func TestAnAllowedThatIsNotForThisCardAndPlaceIsNo(t *testing.T) {
	t.Parallel()
	mod := func(f func(map[string]any)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			i := info("ALLOWED")
			f(i)
			writeJSON(w, 200, 1000, i)
		}
	}
	tests := []struct {
		name    string
		mutate  func(map[string]any)
		evses   []string
		allowed bool
	}{
		{"the asked EVSE is returned", func(map[string]any) {}, []string{"EVSE-1"}, true},
		{"one of the asked EVSEs is returned", func(map[string]any) {}, []string{"EVSE-2", "evse-1"}, true},
		{"other EVSEs only", func(m map[string]any) {
			m["location"] = map[string]any{"location_id": "SITE-01", "evse_uids": []string{"EVSE-9"}}
		}, []string{"EVSE-1"}, false},
		{"no EVSE list means the whole location", func(m map[string]any) {
			m["location"] = map[string]any{"location_id": "SITE-01"}
		}, []string{"EVSE-1"}, true},
		{"another location", func(m map[string]any) {
			m["location"] = map[string]any{"location_id": "SITE-02", "evse_uids": []string{"EVSE-1"}}
		}, []string{"EVSE-1"}, false},
		{"another token", func(m map[string]any) { m["token"].(map[string]any)["uid"] = "OTHER" }, []string{"EVSE-1"}, false},
		{"the token's uid in another case", func(m map[string]any) { m["token"].(map[string]any)["uid"] = "04a1b2c3d4" }, []string{"EVSE-1"}, true},
		{"no token", func(m map[string]any) { delete(m, "token") }, []string{"EVSE-1"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeSender(t, mod(tc.mutate))
			a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
			ans, err := a.Authorize(context.Background(), request(tc.evses...))
			if err != nil || ans.Allowed != tc.allowed {
				t.Errorf("answer = %+v, %v; want allowed = %v", ans, err, tc.allowed)
			}
		})
	}
}

// authorization_reference is a CiString(36): one that would make the session
// invalid is dropped, and the card is still allowed.
func TestAReferenceThatIsNotACiStringIsDropped(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{strings.Repeat("r", 37), "réf"} {
		f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) {
			i := info("ALLOWED")
			i["authorization_reference"] = ref
			writeJSON(w, 200, 1000, i)
		})
		a, _, _ := newAuthorizer(t, f.srv.URL+"/tokens")
		ans, err := a.Authorize(context.Background(), request("EVSE-1"))
		if err != nil || !ans.Allowed || ans.Reference != "" {
			t.Errorf("reference %q: answer = %+v, %v", ref, ans, err)
		}
	}
}

// With no partner, or one that lists no tokens SENDER interface, there is
// nobody to ask.
func TestNobodyToAsk(t *testing.T) {
	t.Parallel()
	a, reg, _ := newAuthorizer(t, "http://127.0.0.1:1/tokens")

	reg.reg.Endpoints = []state.Endpoint{{Identifier: "tokens", Role: "RECEIVER", URL: "https://emsp.example/tokens"}, {Identifier: "sessions", Role: "RECEIVER", URL: "https://emsp.example/sessions"}}
	if _, err := a.Authorize(context.Background(), request("EVSE-1")); !errors.Is(err, core.ErrRealTimeUnavailable) {
		t.Errorf("no tokens SENDER endpoint: err = %v, want unavailable", err)
	}
	reg.reg = nil
	if _, err := a.Authorize(context.Background(), request("EVSE-1")); !errors.Is(err, core.ErrRealTimeUnavailable) {
		t.Errorf("no registration: err = %v, want unavailable", err)
	}
}

// A partner without an eMSP role is called without the OCPI-to headers, as
// the other calls to it are.
func TestNoEMSPRoleNoToHeaders(t *testing.T) {
	t.Parallel()
	f := newFakeSender(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 404, 2004, nil) })
	a, reg, _ := newAuthorizer(t, f.srv.URL+"/tokens")
	reg.reg.Roles = nil
	_, _ = a.Authorize(context.Background(), request("EVSE-1"))
	h := f.got()[0].header
	if h.Get("OCPI-to-party-id") != "" || h.Get("OCPI-from-party-id") == "" {
		t.Errorf("headers = %v", h)
	}
}

// credentials.asciidoc § DELETE Method: "Both parties must end any automated
// communication." A real-time authorization on the wire when the partner
// unregisters is cancelled; the answer is "nobody to ask", not "offline".
func TestUnregisterCancelsAnAuthorizationOnTheWire(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	sender := newFakeSender(t, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(5 * time.Second):
		}
	})
	a, reg, _ := newAuthorizer(t, sender.srv.URL+"/tokens")
	reg.reg.RegisteredAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	errc := make(chan error, 1)
	go func() {
		_, err := a.Authorize(context.Background(), request("EVSE-1"))
		errc <- err
	}()
	<-entered
	reg.end()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the request on the wire was not cancelled")
	}
	if err := <-errc; !errors.Is(err, core.ErrRealTimeUnavailable) {
		t.Errorf("err = %v, want unavailable", err)
	}
	if n := len(sender.got()); n != 1 {
		t.Errorf("%d requests, want the one that was on the wire", n)
	}
}

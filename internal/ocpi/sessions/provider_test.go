package sessions_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/sessions"
)

// stubHistory is core's session history, set by hand.
type stubHistory struct{ all []core.Session }

func (h stubHistory) Sessions() []core.Session { return h.all }

func (h stubHistory) Session(id string) (core.Session, bool) {
	for _, s := range h.all {
		if strings.EqualFold(s.ID, id) {
			return s, true
		}
	}
	return core.Session{}, false
}

const feedURL = "http://cpms.example/ocpi/2.3.0/sessions"

// feedSession is a shareable session that started at start (the test's
// clock), with its last change at updated.
func feedSession(id string, started, updated time.Time, status core.SessionStatus) core.Session {
	tok := partnerToken
	return core.Session{
		ID: id, EVSEUID: "ALP-HYC-001-1", LocationID: "SITE-01", OCPIConnectorID: "1", Currency: "EUR",
		Token: &tok, AuthMethod: core.AuthCommand, AuthorizationReference: "ref-" + id,
		StartedAt: started, LastUpdated: updated, Status: status, EnergyWh: 2500,
		Periods: []core.SessionPeriod{{Start: started, Dimensions: []core.Dimension{{Type: core.DimensionEnergy, Volume: 2.5}}}},
	}
}

type feed struct {
	t   *testing.T
	mux *http.ServeMux
}

func newFeed(t *testing.T, all ...core.Session) *feed {
	t.Helper()
	p, err := sessions.NewProvider(sessions.ProviderOptions{Config: loadConfig(t), History: stubHistory{all}, URL: feedURL})
	if err != nil {
		t.Fatal(err)
	}
	mod := p.Module()
	if mod.Identifier != "sessions" || mod.Role != ocpi.RoleSender || mod.Access != ocpi.AccessModules {
		t.Fatalf("module = %s %s access %v, want sessions SENDER with module access", mod.Identifier, mod.Role, mod.Access)
	}
	mux := http.NewServeMux()
	for _, r := range mod.Routes {
		pattern := r.Method + " /sessions"
		if r.Path != "" {
			pattern += "/" + r.Path
		}
		mux.HandleFunc(pattern, r.Handler)
	}
	return &feed{t: t, mux: mux}
}

type feedAnswer struct {
	http, code int
	ids        []string
	data       []map[string]any
	header     http.Header
}

func (f *feed) do(method, target, body string) feedAnswer {
	f.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var env struct {
		StatusCode int             `json:"status_code"`
		Data       json.RawMessage `json:"data"`
	}
	// A 405 has no OCPI body; an error answer has no data.
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	var data []map[string]any
	_ = json.Unmarshal(env.Data, &data)
	a := feedAnswer{http: rec.Code, code: env.StatusCode, data: data, header: rec.Header()}
	for _, d := range data {
		a.ids = append(a.ids, d["id"].(string))
	}
	return a
}

func (f *feed) get(query string) feedAnswer { return f.do(http.MethodGet, "/sessions?"+query, "") }

func ids(a feedAnswer) string { return strings.Join(a.ids, ",") }

// mod_sessions.asciidoc § Sender Interface, GET: "Only Sessions with
// `last_update` between the given `{date_from}` (including) and `{date_to}`
// (excluding) will be returned", with the parameter table's date_from marked
// Required "yes".
func TestFeedFiltersOnLastUpdatedAtTheMillisecond(t *testing.T) {
	t.Parallel()
	// Three sessions that changed within one second.
	at := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
	a := feedSession("A", at.Add(-time.Hour), at.Add(100*time.Millisecond), core.SessionCompleted)
	b := feedSession("B", at.Add(-time.Minute), at.Add(300*time.Millisecond), core.SessionCompleted)
	c := feedSession("C", at.Add(-time.Second), at.Add(700*time.Millisecond), core.SessionActive)
	f := newFeed(t, c, a, b)

	const base = "date_from=2030-05-06T07:08:09Z"
	cases := []struct{ query, want string }{
		{base, "A,B,C"},
		{"date_from=2030-05-06T07:08:09.100Z", "A,B,C"}, // inclusive
		{"date_from=2030-05-06T07:08:09.101Z", "B,C"},
		{"date_from=2030-05-06T07:08:09.700Z", "C"},
		{"date_from=2030-05-06T07:08:09.701Z", ""},
		{base + "&date_to=2030-05-06T07:08:09.300Z", "A"}, // exclusive
		{base + "&date_to=2030-05-06T07:08:09.301Z", "A,B"},
		{base + "&date_to=2030-05-06T07:08:09Z", ""},
		{"date_from=2030-05-06T07:08:09.300Z&date_to=2030-05-06T07:08:09.700Z", "B"},
		// No zone designator means UTC.
		{"date_from=2030-05-06T07:08:09.700", "C"},
	}
	for _, tc := range cases {
		got := f.get(tc.query)
		if got.http != http.StatusOK || got.code != 1000 || ids(got) != tc.want {
			t.Errorf("%s: HTTP %d, status %d, sessions %q, want %q", tc.query, got.http, got.code, ids(got), tc.want)
		}
		if got.header.Get("X-Total-Count") != strconv.Itoa(len(got.ids)) {
			t.Errorf("%s: X-Total-Count = %q for %d sessions", tc.query, got.header.Get("X-Total-Count"), len(got.ids))
		}
	}
}

// date_from is required for Sessions; an invalid parameter is 2001 over HTTP
// 200 (status_codes.asciidoc § Status codes).
func TestFeedRejectsMissingAndInvalidParameters(t *testing.T) {
	t.Parallel()
	f := newFeed(t, feedSession("A", time.Now(), time.Now(), core.SessionActive))
	for _, q := range []string{
		"", "offset=50", "limit=10", "date_to=2030-05-06T07:08:09Z",
		"date_from=yesterday", "date_from=2030-05-06T07:08:09Z&date_to=never",
		"date_from=2030-05-06T07:08:09Z&offset=-1", "date_from=2030-05-06T07:08:09Z&limit=0", "date_from=2030-05-06T07:08:09Z&offset=x",
	} {
		if got := f.get(q); got.http != http.StatusOK || got.code != 2001 {
			t.Errorf("%q: HTTP %d, status %d, want 200 and 2001", q, got.http, got.code)
		}
	}
}

// Only sessions a partner can be sent: not those without an eMSP token or
// outside the config's Locations, which the push leaves out as well.
func TestFeedServesOnlyShareableSessions(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ok := feedSession("OK", now, now, core.SessionActive)
	noToken := feedSession("NOTOKEN", now, now, core.SessionActive)
	noToken.Token = nil
	noLoc := feedSession("NOLOC", now, now, core.SessionActive)
	noLoc.LocationID, noLoc.OCPIConnectorID = "", ""
	got := newFeed(t, noToken, ok, noLoc).get("date_from=2000-01-01T00:00:00Z")
	if ids(got) != "OK" || got.header.Get("X-Total-Count") != "1" {
		t.Errorf("sessions %q (total %q), want OK alone", ids(got), got.header.Get("X-Total-Count"))
	}
}

// The oldest first, by creation, however the sessions changed since:
// "It is best practice to return the oldest objects first, that is, order the
// objects by creation date ascending" (transport_and_format.asciidoc §
// Paginated Response); pages are then the same on every call. The Link keeps
// the filter and moves the offset.
func TestFeedPagesInOrderOfStart(t *testing.T) {
	t.Parallel()
	at := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
	var all []core.Session
	// Started in order 0..4, but changed in the opposite order.
	for i := range 5 {
		all = append(all, feedSession("S"+strconv.Itoa(i), at.Add(time.Duration(i)*time.Minute),
			at.Add(time.Hour-time.Duration(i)*time.Second), core.SessionCompleted))
	}
	f := newFeed(t, all[3], all[0], all[4], all[2], all[1])

	query := "date_from=2030-05-06T07:08:09Z&limit=2"
	var seen []string
	pages := 0
	for target := "/sessions?" + query; target != ""; pages++ {
		if pages > 5 {
			t.Fatal("the Link headers do not end")
		}
		got := f.do(http.MethodGet, target, "")
		seen = append(seen, got.ids...)
		if got.header.Get("X-Total-Count") != "5" || got.header.Get("X-Limit") != "2" {
			t.Errorf("headers %v", got.header)
		}
		target = ""
		if link := got.header.Get("Link"); link != "" {
			raw, ok := strings.CutPrefix(link, "<"+feedURL)
			raw, ok2 := strings.CutSuffix(raw, `>; rel="next"`)
			if !ok || !ok2 {
				t.Fatalf("Link = %q", link)
			}
			target = "/sessions" + raw
			if q, _ := url.ParseQuery(strings.TrimPrefix(raw, "?")); q.Get("date_from") != "2030-05-06T07:08:09Z" {
				t.Errorf("Link %q drops date_from", link)
			}
		}
	}
	if got := strings.Join(seen, ","); got != "S0,S1,S2,S3,S4" || pages != 3 {
		t.Errorf("%d pages gave %s, want S0..S4 once each, oldest first, in 3 pages", pages, got)
	}
}

// What is served is the Session object as the push sends it, in full: a
// receiver can replace what it has.
func TestFeedServesTheWholeSession(t *testing.T) {
	t.Parallel()
	at := time.Date(2030, 5, 6, 7, 8, 9, 123_000_000, time.UTC)
	se := feedSession("17", at, at.Add(time.Minute+456*time.Millisecond), core.SessionCompleted)
	se.EndedAt = at.Add(time.Minute)
	got := newFeed(t, se).get("date_from=2030-05-06T07:08:09Z")
	if len(got.data) != 1 {
		t.Fatalf("%d sessions", len(got.data))
	}
	d := got.data[0]
	for k, want := range map[string]any{
		"country_code": "DE", "party_id": "EXA", "id": "17", "start_date_time": "2030-05-06T07:08:09.123Z",
		"end_date_time": "2030-05-06T07:09:09.123Z", "kwh": 2.5, "auth_method": "COMMAND", "authorization_reference": "ref-17",
		"location_id": "SITE-01", "evse_uid": "ALP-HYC-001-1", "connector_id": "1", "currency": "EUR",
		"status": "COMPLETED", "last_updated": "2030-05-06T07:09:09.579Z",
	} {
		if d[k] != want {
			t.Errorf("%s = %v, want %v", k, d[k], want)
		}
	}
	if periods, _ := d["charging_periods"].([]any); len(periods) != 1 {
		t.Errorf("charging_periods = %v", d["charging_periods"])
	}
	if tok, _ := d["cdr_token"].(map[string]any); tok["uid"] != partnerToken.UID || tok["contract_id"] != partnerToken.ContractID {
		t.Errorf("cdr_token = %v", d["cdr_token"])
	}
	if _, ok := d["total_cost"]; ok {
		t.Error("total_cost is sent: it is never sent (a missing one does not mean free, and the CDR has the cost)")
	}
}

// mod_sessions.asciidoc § ChargingPreferencesResponse: "If a PUT with
// `ChargingPreferences` is received for an EVSE that does not have the
// capability `CHARGING_PREFERENCES_CAPABLE`, the receiver should respond with an
// HTTP status of 404 and an OCPI status code of 2001". No EVSE of cpms has it.
func TestFeedAnswersChargingPreferencesWith404And2001(t *testing.T) {
	t.Parallel()
	f := newFeed(t, feedSession("17", time.Now(), time.Now(), core.SessionActive))
	const prefs = `{"profile_type":"CHEAP","departure_time":"2030-05-06T09:00:00Z"}`
	for _, id := range []string{"17", "NOPE"} {
		got := f.do(http.MethodPut, "/sessions/"+id+"/charging_preferences", prefs)
		if got.http != http.StatusNotFound || got.code != 2001 {
			t.Errorf("session %s: HTTP %d, status %d, want 404 and 2001", id, got.http, got.code)
		}
	}
	// A body that is not JSON is HTTP 400 for every request; a JSON value that
	// is not an object (ChargingPreferences is one) is 2001 over HTTP 200.
	if got := f.do(http.MethodPut, "/sessions/17/charging_preferences", "{not json"); got.http != http.StatusBadRequest {
		t.Errorf("not JSON: HTTP %d, want 400", got.http)
	}
	if got := f.do(http.MethodPut, "/sessions/17/charging_preferences", `"CHEAP"`); got.http != http.StatusOK || got.code != 2001 {
		t.Errorf("a JSON string: HTTP %d, status %d, want 200 and 2001", got.http, got.code)
	}
	// Only the Sender's methods exist: no POST, PATCH or DELETE (the table says n/a).
	if got := f.do(http.MethodPost, "/sessions?date_from=2030-05-06T07:08:09Z", ""); got.http != http.StatusMethodNotAllowed {
		t.Errorf("POST: HTTP %d, want 405", got.http)
	}
}

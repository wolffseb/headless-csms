package cdrs_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/cdrs"
)

const feedURL = "http://cpms.example/ocpi/2.3.0/cdrs"

// feed is the CDRs Sender interface over the rig's core.
type feed struct {
	t   *testing.T
	mux *http.ServeMux
}

func (r *rig) feed() *feed {
	r.t.Helper()
	p, err := cdrs.NewProvider(cdrs.ProviderOptions{History: r.core, URL: feedURL})
	if err != nil {
		r.t.Fatal(err)
	}
	mod := p.Module()
	if mod.Identifier != "cdrs" || mod.Role != ocpi.RoleSender || mod.Access != ocpi.AccessModules {
		r.t.Fatalf("module = %s %s access %v, want cdrs SENDER with module access", mod.Identifier, mod.Role, mod.Access)
	}
	mux := http.NewServeMux()
	for _, route := range mod.Routes {
		if route.Path != "" {
			r.t.Fatalf("unexpected route %s %s: a CDR has no endpoint of its own on the Sender interface", route.Method, route.Path)
		}
		mux.HandleFunc(route.Method+" /cdrs", route.Handler)
	}
	return &feed{t: r.t, mux: mux}
}

type feedAnswer struct {
	http, code int
	data       []map[string]any
	header     http.Header
}

func (f *feed) do(method, target string) feedAnswer {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	var env struct {
		StatusCode int             `json:"status_code"`
		Data       json.RawMessage `json:"data"`
	}
	// A 405 has no OCPI body; an error answer has no data.
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	var data []map[string]any
	_ = json.Unmarshal(env.Data, &data)
	return feedAnswer{http: rec.Code, code: env.StatusCode, data: data, header: rec.Header()}
}

func (f *feed) get(query string) feedAnswer { return f.do(http.MethodGet, "/cdrs?"+query) }

func (a feedAnswer) ids() string {
	var ids []string
	for _, d := range a.data {
		ids = append(ids, d["id"].(string))
	}
	return strings.Join(ids, ",")
}

// charges runs n sessions in a row, ids "S0".."S{n-1}".
func (r *rig) charges(n int) {
	r.t.Helper()
	for i := range n {
		r.charge("S"+strconv.Itoa(i), "ref-"+strconv.Itoa(i))
	}
}

// stubHistory is core's CDR history, set by hand.
type stubHistory struct{ all []core.CDR }

func (h stubHistory) CDRs() []core.CDR { return h.all }

// mod_cdrs.asciidoc § Sender Interface, GET: "only CDRs with `last_updated`
// between the given `{date_from}` (including) and `{date_to}` (excluding) will be
// returned", on the real timestamp: these CDRs are sealed within one second.
func TestFeedFiltersOnLastUpdatedAtTheMillisecond(t *testing.T) {
	t.Parallel()
	sec := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
	var all []core.CDR
	for i, id := range []string{"A", "B", "C"} {
		all = append(all, core.CDR{ID: id, LastUpdated: sec.Add(time.Duration(100+200*i) * time.Millisecond)})
	}
	p, err := cdrs.NewProvider(cdrs.ProviderOptions{History: stubHistory{all}, URL: feedURL})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /cdrs", p.Module().Routes[0].Handler)
	f := &feed{t: t, mux: mux}

	// A at .100, B at .300, C at .500.
	cases := []struct{ query, want string }{
		{"", "A,B,C"}, // date_from is optional for CDRs
		{"date_from=2030-05-06T07:08:09.100Z", "A,B,C"}, // inclusive
		{"date_from=2030-05-06T07:08:09.101Z", "B,C"},
		{"date_from=2030-05-06T07:08:09.500Z", "C"},
		{"date_from=2030-05-06T07:08:09.501Z", ""},
		{"date_to=2030-05-06T07:08:09.300Z", "A"}, // exclusive
		{"date_to=2030-05-06T07:08:09.301Z", "A,B"},
		{"date_to=2030-05-06T07:08:09.100Z", ""},
		{"date_from=2030-05-06T07:08:09.300Z&date_to=2030-05-06T07:08:09.500Z", "B"},
		// The whole second's rendering is not the real time: from the start of
		// the second every CDR is in, to it none is.
		{"date_from=2030-05-06T07:08:09Z", "A,B,C"},
		{"date_to=2030-05-06T07:08:09Z", ""},
		// No zone designator means UTC.
		{"date_from=2030-05-06T07:08:09.500", "C"},
	}
	for _, tc := range cases {
		got := f.get(tc.query)
		if got.http != http.StatusOK || got.code != 1000 || got.ids() != tc.want {
			t.Errorf("%q: HTTP %d, status %d, CDRs %q, want %q", tc.query, got.http, got.code, got.ids(), tc.want)
		}
		if got.header.Get("X-Total-Count") != strconv.Itoa(len(got.data)) {
			t.Errorf("%q: X-Total-Count = %q for %d CDRs", tc.query, got.header.Get("X-Total-Count"), len(got.data))
		}
	}
}

// transport_and_format.asciidoc § Paginated Response: X-Total-Count is the
// number matching, without limit and offset; X-Limit the page size; Link rel
// "next" except on the last page, with the filters of the request; the oldest
// first, so that the pages are the same on every call.
func TestFeedPages(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.charges(5)
	f := r.feed()

	var seen []string
	pages := 0
	for target := "/cdrs?limit=2"; target != ""; pages++ {
		if pages > 5 {
			t.Fatal("the Link headers do not end")
		}
		got := f.do(http.MethodGet, target)
		if got.http != http.StatusOK || got.header.Get("X-Total-Count") != "5" || got.header.Get("X-Limit") != "2" {
			t.Errorf("%s: HTTP %d, headers %v", target, got.http, got.header)
		}
		seen = append(seen, strings.Split(got.ids(), ",")...)
		target = ""
		if link := got.header.Get("Link"); link != "" {
			raw, ok := strings.CutPrefix(link, "<"+feedURL)
			raw, ok2 := strings.CutSuffix(raw, `>; rel="next"`)
			if !ok || !ok2 {
				t.Fatalf("Link = %q", link)
			}
			if q, _ := url.ParseQuery(strings.TrimPrefix(raw, "?")); q.Get("limit") != "2" {
				t.Errorf("Link %q drops the limit", link)
			}
			target = "/cdrs" + raw
		}
	}
	if got := strings.Join(seen, ","); got != "S0,S1,S2,S3,S4" || pages != 3 {
		t.Errorf("%d pages gave %s, want S0..S4 once each, oldest first, in 3 pages", pages, got)
	}
	// The Link keeps the date filters.
	first := f.get("limit=1&date_to=2099-01-01T00:00:00Z")
	if link := first.header.Get("Link"); !strings.Contains(link, "date_to=2099-01-01T00%3A00%3A00Z") || !strings.Contains(link, "offset=1") {
		t.Errorf("Link = %q, want it to keep date_to and move to offset=1", link)
	}
}

func TestFeedRejectsInvalidParameters(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.charges(1)
	f := r.feed()
	for _, q := range []string{"date_from=yesterday", "date_to=never", "offset=-1", "offset=x", "limit=0", "limit=x"} {
		if got := f.get(q); got.http != http.StatusOK || got.code != 2001 {
			t.Errorf("%q: HTTP %d, status %d, want 200 and 2001", q, got.http, got.code)
		}
	}
	// Only GET exists: "POST | n/a", "PUT | n/a", "PATCH | n/a", "DELETE | n/a".
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if got := f.do(m, "/cdrs"); got.http != http.StatusMethodNotAllowed {
			t.Errorf("%s: HTTP %d, want 405", m, got.http)
		}
	}
}

// A CDR is served whatever became of its push, and what is served is what was
// POSTed: the same bytes of the same object, so that the partner can take
// either. Credit CDRs are served as CDRs of their own.
func TestFeedServesWhatThePushSends(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	id := r.charge("17", "ref-START-1")
	r.firstAttempt()
	r.waitState(id, core.CDRAccepted)
	if _, err := r.core.CreditCDR(id); err != nil {
		t.Fatal(err)
	}
	r.pump("the credit CDR to be accepted", func() bool { return len(r.emsp.got()) >= 2 && r.cdr(id+"-C").Send.State == core.CDRAccepted })

	pushed := map[string]map[string]any{}
	for _, req := range r.emsp.got() {
		pushed[req.body["id"].(string)] = req.body
	}
	got := r.feed().get("")
	if got.ids() != "17,17-C" {
		t.Fatalf("CDRs %q, want the CDR and its credit, oldest first", got.ids())
	}
	for _, c := range got.data {
		if want := pushed[c["id"].(string)]; !reflect.DeepEqual(c, want) {
			t.Errorf("CDR %v pulled differs from what was pushed:\npulled %v\npushed %v", c["id"], c, want)
		}
	}
}

// A CDR nobody could push (no partner was registered when it was sealed) is
// served all the same: the pull is how the partner gets what it missed.
func TestFeedServesCDRsThatWereNeverPushed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.charges(2)
	if got := r.feed().get(""); got.ids() != "S0,S1" {
		t.Errorf("CDRs %q, want S0,S1 although none was sent", got.ids())
	}
}

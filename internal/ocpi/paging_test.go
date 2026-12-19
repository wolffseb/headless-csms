package ocpi_test

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

func TestParsePageQuery(t *testing.T) {
	t.Parallel()
	ok := func(query string) ocpi.PageQuery {
		t.Helper()
		q, _ := url.ParseQuery(query)
		p, err := ocpi.ParsePageQuery(q, 50)
		if err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		return p
	}
	if p := ok(""); p.Offset != 0 || p.Limit != 50 || !p.DateFrom.IsZero() || !p.DateTo.IsZero() {
		t.Errorf("defaults: %+v", p)
	}
	if p := ok("limit=1000"); p.Limit != 50 {
		t.Errorf("a limit above the maximum is lowered to it, got %d", p.Limit)
	}
	p := ok("offset=3&limit=7&date_from=2026-10-01T09:00:00.250Z&date_to=2026-10-02T09:00:00")
	if p.Offset != 3 || p.Limit != 7 || p.RawFrom != "2026-10-01T09:00:00.250Z" || p.RawTo != "2026-10-02T09:00:00" {
		t.Errorf("parsed %+v", p)
	}
	if want := time.Date(2026, 10, 1, 9, 0, 0, 250_000_000, time.UTC); !p.DateFrom.Equal(want) {
		t.Errorf("DateFrom = %v, want %v with its fraction", p.DateFrom, want)
	}
	if want := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC); !p.DateTo.Equal(want) {
		t.Errorf("DateTo = %v (no zone means UTC), want %v", p.DateTo, want)
	}
	for _, bad := range []string{"offset=-1", "offset=x", "limit=0", "limit=-3", "limit=x", "date_from=yesterday", "date_to=2026-13-45T00:00:00Z"} {
		q, _ := url.ParseQuery(bad)
		if _, err := ocpi.ParsePageQuery(q, 50); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// date_from is inclusive and date_to exclusive on the real timestamp
// (transport_and_format.asciidoc § Paginated Request).
func TestPageQueryContainsHasMillisecondBoundaries(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 1, 9, 0, 0, 500_000_000, time.UTC)
	cases := []struct {
		from, to string
		want     bool
	}{
		{"", "", true},
		{"2026-10-01T09:00:00.500Z", "", true},  // inclusive
		{"2026-10-01T09:00:00.501Z", "", false}, // a millisecond later
		{"2026-10-01T09:00:00Z", "", true},      // earlier in the same second
		{"", "2026-10-01T09:00:00.500Z", false}, // exclusive
		{"", "2026-10-01T09:00:00.501Z", true},
		{"", "2026-10-01T09:00:00Z", false}, // the whole second's rendering is not a bound for the real time
	}
	for _, c := range cases {
		q := url.Values{}
		if c.from != "" {
			q.Set("date_from", c.from)
		}
		if c.to != "" {
			q.Set("date_to", c.to)
		}
		p, err := ocpi.ParsePageQuery(q, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Contains(at); got != c.want {
			t.Errorf("from %q to %q: Contains = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestWritePage(t *testing.T) {
	t.Parallel()
	items := []int{1, 2, 3, 4, 5}
	const mod = "http://cpms.example/ocpi/2.3.0/sessions"
	write := func(query string) *httptest.ResponseRecorder {
		q, _ := url.ParseQuery(query)
		p, err := ocpi.ParsePageQuery(q, 3)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		ocpi.WritePage(rec, mod, p, items)
		return rec
	}

	rec := write("date_from=2026-10-01T09:00:00Z")
	if rec.Header().Get("X-Total-Count") != "5" || rec.Header().Get("X-Limit") != "3" {
		t.Errorf("headers %v", rec.Header())
	}
	link := rec.Header().Get("Link")
	if !strings.HasPrefix(link, "<"+mod+"?") || !strings.HasSuffix(link, `>; rel="next"`) ||
		!strings.Contains(link, "offset=3") || !strings.Contains(link, "limit=3") || !strings.Contains(link, "date_from=2026-10-01T09%3A00%3A00Z") {
		t.Errorf("Link = %q: next offset, the limit and the filter are expected", link)
	}
	if !strings.Contains(rec.Body.String(), `"data":[1,2,3]`) {
		t.Errorf("body %s", rec.Body)
	}

	if last := write("offset=3"); last.Header().Get("Link") != "" || !strings.Contains(last.Body.String(), `"data":[4,5]`) {
		t.Errorf("last page: Link %q, body %s", last.Header().Get("Link"), last.Body)
	}
	// A page that ends exactly at the last object has no Link.
	if exact := write("offset=2&limit=3"); exact.Header().Get("Link") != "" {
		t.Errorf("Link %q on the last page", exact.Header().Get("Link"))
	}
	// Beyond the end: an empty list, not null, and the total still counts.
	if beyond := write("offset=9223372036854775807"); !strings.Contains(beyond.Body.String(), `"data":[]`) || beyond.Header().Get("X-Total-Count") != "5" {
		t.Errorf("beyond the end: %s %v", beyond.Body, beyond.Header())
	}
}

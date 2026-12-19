package ocpi

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// A paginated GET of a Sender interface, shared by every module that has one
// (transport_and_format.asciidoc § Pagination): the request's parameters, the
// date filters on last_updated, the Link header and the X-Total-Count and
// X-Limit headers.

// PageQuery is a parsed paginated GET.
type PageQuery struct {
	// Offset is the first object returned, Limit the most the page holds.
	// "The server might decide to return fewer objects ... the server limits
	// the maximum number of objects to return": Limit is never above the
	// module's maximum.
	Offset, Limit int
	// DateFrom (inclusive) and DateTo (exclusive) are zero when absent.
	DateFrom, DateTo time.Time
	// RawFrom and RawTo are the filters as the client wrote them, for the
	// Link header: "The Link should also contain any filters present in the
	// original request."
	RawFrom, RawTo string
}

// ParsePageQuery reads offset, limit, date_from and date_to. A limit above
// maxLimit, or none, becomes maxLimit. The error says what is wrong, for a 2001
// answer.
func ParsePageQuery(q url.Values, maxLimit int) (PageQuery, error) {
	p := PageQuery{Limit: maxLimit}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return p, fmt.Errorf("offset %q must be a whole number of 0 or more", v)
		}
		p.Offset = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		// A limit of 0 would make a "next" link that never advances.
		if err != nil || n < 1 {
			return p, fmt.Errorf("limit %q must be a whole number of 1 or more", v)
		}
		p.Limit = min(n, maxLimit)
	}
	var err error
	if p.RawFrom = q.Get("date_from"); p.RawFrom != "" {
		if p.DateFrom, err = ParseDateTime(p.RawFrom); err != nil {
			return p, fmt.Errorf("date_from %q is not an OCPI DateTime", p.RawFrom)
		}
	}
	if p.RawTo = q.Get("date_to"); p.RawTo != "" {
		if p.DateTo, err = ParseDateTime(p.RawTo); err != nil {
			return p, fmt.Errorf("date_to %q is not an OCPI DateTime", p.RawTo)
		}
	}
	return p, nil
}

// Contains applies date_from (inclusive) and date_to (exclusive) to the real
// last_updated, not the whole second it is rendered with: a client polling
// with date_from set to its previous request time (fraction included) must
// still get a change made later in that same second. Echoing a rendered
// last_updated back still works: as date_from it includes the object, as
// date_to it excludes it.
func (p PageQuery) Contains(lastUpdated time.Time) bool {
	if !p.DateFrom.IsZero() && lastUpdated.Before(p.DateFrom) {
		return false
	}
	if !p.DateTo.IsZero() && !lastUpdated.Before(p.DateTo) {
		return false
	}
	return true
}

// nextLink is the Link header for the page after this one, keeping the
// client's filters.
func (p PageQuery) nextLink(moduleURL string, nextOffset int) string {
	q := url.Values{}
	q.Set("offset", strconv.Itoa(nextOffset))
	q.Set("limit", strconv.Itoa(p.Limit))
	if p.RawFrom != "" {
		q.Set("date_from", p.RawFrom)
	}
	if p.RawTo != "" {
		q.Set("date_to", p.RawTo)
	}
	return fmt.Sprintf("<%s?%s>; rel=\"next\"", moduleURL, q.Encode())
}

// WritePage answers a paginated GET with the page of matched that p asks for:
// matched is every object that passed the filters, in the order that stays the
// same between calls ("order the objects by creation date ascending"), and
// moduleURL the module's advertised URL, which the Link points at. X-Total-Count
// is len(matched), without limit and offset.
func WritePage[T any](w http.ResponseWriter, moduleURL string, p PageQuery, matched []T) {
	total := len(matched)
	start := min(p.Offset, total)
	end := total
	if p.Limit < total-start {
		end = start + p.Limit
	}
	// A copy, never nil: an empty page is "data": [], not a missing field.
	out := append([]T{}, matched[start:end]...)

	h := w.Header()
	h.Set("X-Total-Count", strconv.Itoa(total))
	h.Set("X-Limit", strconv.Itoa(p.Limit))
	if end < total {
		h.Set("Link", p.nextLink(moduleURL, end))
	}
	WriteOK(w, out)
}

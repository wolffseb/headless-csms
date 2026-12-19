package emsp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/ocpischema"
)

// Response is the CPO's answer to a call the mock made, as the mock read it.
type Response struct {
	HTTPStatus    int
	Header        http.Header
	StatusCode    int
	StatusMessage string
	Timestamp     string
	// Data is the envelope's data, decoded (objects as map[string]any,
	// numbers as json.Number); nil when absent.
	Data any
}

// Object is Data as an object, or nil.
func (r *Response) Object() map[string]any {
	m, _ := r.Data.(map[string]any)
	return m
}

// List is Data as a list of objects.
func (r *Response) List() []map[string]any {
	l, _ := r.Data.([]any)
	out := make([]map[string]any, 0, len(l))
	for _, e := range l {
		m, _ := e.(map[string]any)
		out = append(out, m)
	}
	return out
}

// CallSpec is one call the mock makes to the CPO and what it expects of the
// answer's shape. The mock validates every answer against it and the
// transport rules, and records what is wrong as violations.
type CallSpec struct {
	// Module is the OCPI module the URL belongs to (ModVersions for the
	// versions endpoints); it decides the routing headers.
	Module string
	Method string
	URL    string
	// Token is the credentials token to send. NoToken sends no
	// Authorization header.
	Token string
	// Body is sent as JSON when not nil; a []byte is sent as it is.
	Body any
	// Data is the object the data field holds on success, with DataCard
	// saying one or a list. Nil Data means the spec does not say what is in
	// data, and anything is accepted: "We advise that in cases where the
	// specification does not explicitly specify what to put in the data
	// field ... the platform receiving the response accept both the data
	// field being absent and the data field being present with any possible
	// value."
	Data     *ocpischema.Object
	DataCard ocpischema.Card
	// AllowHTTP are non-2xx HTTP statuses this call may get without that
	// being a violation, e.g. 401 for a call made with a wrong token on
	// purpose, 405 for a credentials method the state does not allow, 404
	// for an object that does not exist.
	AllowHTTP []int
	// Paginated makes the mock check the pagination headers.
	Paginated bool
}

// NoToken in CallSpec.Token sends no Authorization header.
const NoToken = "\x00none"

// Call makes one call and validates the answer. It returns an error only
// when there was no answer to read.
func (e *EMSP) Call(ctx context.Context, cs CallSpec) (*Response, error) {
	var body io.Reader
	var raw []byte
	switch b := cs.Body.(type) {
	case nil:
	case []byte:
		raw = b
	default:
		raw = mustJSON(b)
	}
	if raw != nil {
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, cs.Method, cs.URL, body)
	if err != nil {
		return nil, err
	}
	reqID, corrID := newUUID(), newUUID()
	req.Header.Set("X-Request-ID", reqID)
	req.Header.Set("X-Correlation-ID", corrID)
	if cs.Token != NoToken {
		req.Header.Set("Authorization", encodeToken(cs.Token))
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if IsFunctional(cs.Module) {
		if p, ok := e.cpoParty(); ok {
			cc, pid := e.Party()
			req.Header.Set(HeaderFromCountryCode, cc)
			req.Header.Set(HeaderFromPartyID, pid)
			req.Header.Set(HeaderToCountryCode, p.CountryCode)
			req.Header.Set(HeaderToPartyID, p.PartyID)
		}
	}

	call := cs.Method + " " + cs.URL
	resp, err := e.http.Do(req)
	if err != nil {
		e.logExchange(fmt.Sprintf("mock→CPO %s ← %v", call, err))
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBody(resp.Body)
	if err != nil {
		return nil, err
	}

	c := e.newCheck(DirResponse, cs.Module, call)
	out := e.checkResponse(c, cs, req, resp, respBody)
	if cs.Paginated && out != nil && out.HTTPStatus == http.StatusOK && out.StatusCode == 1000 {
		e.checkPage(c, cs, out)
	}
	c.commit()
	e.checkRoutingHeaders(cs.Module, call, DirResponse, resp.Header, "response", req.Header.Get(HeaderFromPartyID) != "")
	code := 0
	if out != nil {
		code = out.StatusCode
	}
	e.logExchange(fmt.Sprintf("mock→CPO %s ← HTTP %d, %d", call, resp.StatusCode, code))
	if out == nil {
		out = &Response{HTTPStatus: resp.StatusCode, Header: resp.Header}
	}
	return out, nil
}

// knownStatus reports whether code is an OCPI status code: the listed ones
// and the reserved custom ranges (status_codes.asciidoc).
func knownStatus(code int) bool {
	switch {
	case code == 1000, code >= 1900 && code <= 1999:
	case code >= 2000 && code <= 2004, code >= 2900 && code <= 2999:
	case code >= 3000 && code <= 3003, code >= 3900 && code <= 3999:
	case code >= 4000 && code <= 4003, code >= 4900 && code <= 4999:
	default:
		return false
	}
	return true
}

// checkResponse validates the transport and envelope of an answer and
// returns it decoded, or nil when the body is not an envelope.
func (e *EMSP) checkResponse(c *check, cs CallSpec, req *http.Request, resp *http.Response, body []byte) *Response {
	// "the response to this request SHALL contain the same ID" and "every
	// response to this request SHALL contain the same [correlation] ID".
	if got := resp.Header.Get("X-Request-ID"); got != req.Header.Get("X-Request-ID") {
		c.fail("the response SHALL contain the same X-Request-ID as the request", refUniqueIDs, "", got)
	}
	if got := resp.Header.Get("X-Correlation-ID"); got != req.Header.Get("X-Correlation-ID") {
		c.fail("the response SHALL contain the same X-Correlation-ID as the request", refUniqueIDs, "", got)
	}
	// "The content that is sent with all the response messages is an
	// 'application/json' type and contains a JSON object".
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		c.fail("a response is of type application/json", refResponse, "", resp.Header.Get("Content-Type"))
	}

	v, err := ocpischema.Decode(body)
	env, isObj := v.(map[string]any)
	if err != nil || !isObj {
		// "For errors on the HTTP layer, use HTTP error response codes,
		// including the response format above".
		c.fail("the response body is not the OCPI response format (a JSON object)", refResponse, "", string(body))
		return nil
	}
	out := &Response{HTTPStatus: resp.StatusCode, Header: resp.Header, Data: env["data"]}
	var envRes ocpischema.Result
	envelopeSchema.fieldsOnly(&envRes, env)
	c.result(envRes, "")
	if n, ok := env["status_code"].(json.Number); ok {
		code, _ := strconv.Atoi(n.String())
		out.StatusCode = code
		if !knownStatus(code) {
			c.fail("status_code is not an OCPI status code", refStatusCodes, "status_code", n.String())
		}
	}
	out.StatusMessage, _ = env["status_message"].(string)
	out.Timestamp, _ = env["timestamp"].(string)

	ok2xx := resp.StatusCode >= 200 && resp.StatusCode <= 299
	if out.StatusCode >= 1000 && out.StatusCode <= 1999 && !ok2xx {
		c.fail(fmt.Sprintf("status_code %d (success) with HTTP %d", out.StatusCode, resp.StatusCode), refStatusCodes, "", resp.StatusCode)
	}
	if !ok2xx && !slices.Contains(cs.AllowHTTP, resp.StatusCode) {
		// "If a request is syntactically valid JSON and addresses an existing
		// resource, and comes from a sender that is successfully
		// authenticated and authorized ... an HTTP error status code MUST NOT
		// be returned."
		c.fail(fmt.Sprintf("HTTP %d for a request that reached the OCPI layer: an HTTP error status code MUST NOT be returned", resp.StatusCode), refStatusCodes, "", out.StatusMessage)
	}
	// "The transport layer ends after a message is correctly parsed into a
	// (semantically unvalidated) JSON structure. When a message does not
	// contain a valid JSON string, the HTTP error 400 - Bad request MUST be
	// returned." The reverse is the rule above: a 400 for a request that is
	// valid JSON, or has no body, is an HTTP error for a request that
	// reached the OCPI layer, even where a scenario allowed 400 for another
	// request.
	if resp.StatusCode == http.StatusBadRequest && slices.Contains(cs.AllowHTTP, http.StatusBadRequest) && (cs.Body == nil || validJSONBody(cs.Body)) {
		c.fail("HTTP 400 for a request whose body is valid JSON (or that has none): the answer is HTTP 200 with an OCPI status code", refStatusCodes, "", out.StatusMessage)
	}
	if out.StatusCode == 1000 && cs.Data != nil {
		e.checkData(c, cs, out.Data)
	}
	return out
}

// validJSONBody reports whether what Call sent as the body is valid JSON.
// Anything but a []byte is marshalled, so it is.
func validJSONBody(body any) bool {
	if b, ok := body.([]byte); ok {
		return json.Valid(b)
	}
	return true
}

// envelopeSchema is the response format table.
var envelopeSchema = envelopeFields{}

type envelopeFields struct{}

// fieldsOnly checks status_code, status_message and timestamp. data depends
// on the call and is checked apart.
func (envelopeFields) fieldsOnly(res *ocpischema.Result, env map[string]any) {
	r := (&ocpischema.Object{Name: "Response", Ref: refResponse, Fields: []ocpischema.Field{
		{Name: "status_code", Card: ocpischema.One, Type: ocpischema.Int()},
		{Name: "status_message", Card: ocpischema.Optional, Type: ocpischema.String(0)},
		{Name: "timestamp", Card: ocpischema.One, Type: ocpischema.DateTime()},
	}}).Validate(map[string]any{"status_code": env["status_code"], "status_message": env["status_message"], "timestamp": env["timestamp"]})
	res.Merge(r)
}

// checkData validates the data field: "this is an array (card. * or +), or a
// single object (card. 1 or ?)".
func (e *EMSP) checkData(c *check, cs CallSpec, data any) {
	switch cs.DataCard {
	case ocpischema.One, ocpischema.Optional:
		if data == nil {
			if cs.DataCard == ocpischema.One {
				c.fail("data is missing: this call answers one "+cs.Data.Name, refResponse, "data", nil)
			}
			return
		}
		c.result(cs.Data.Validate(data), "data")
	default:
		list, ok := data.([]any)
		if !ok {
			c.fail("data must be a JSON array of "+cs.Data.Name, refResponse, "data", data)
			return
		}
		if cs.DataCard == ocpischema.OneOrMore && len(list) == 0 {
			c.fail("data must list at least one "+cs.Data.Name, refResponse, "data", data)
		}
		c.result(cs.Data.ValidateList(data), "data")
	}
}

var linkRe = regexp.MustCompile(`^<([^>]+)>;\s*rel="next"$`)

// checkPage validates one page of a paginated GET:
// transport_and_format.asciidoc § Paginated Response and § Paginated Request.
func (e *EMSP) checkPage(c *check, cs CallSpec, out *Response) {
	reqURL, _ := url.Parse(cs.URL)
	q := reqURL.Query()
	h := out.Header
	total, errT := strconv.Atoi(h.Get("X-Total-Count"))
	if errT != nil || total < 0 {
		c.fail("X-Total-Count (int) has to be added to any paginated GET response", refPagination, "X-Total-Count", h.Get("X-Total-Count"))
	}
	limit, errL := strconv.Atoi(h.Get("X-Limit"))
	if errL != nil || limit < 1 {
		c.fail("X-Limit (int, the maximum number of objects the server can return) has to be added to any paginated GET response", refPagination, "X-Limit", h.Get("X-Limit"))
	}
	list, _ := out.Data.([]any)
	if errL == nil && len(list) > limit {
		c.fail(fmt.Sprintf("the page holds %d objects, more than X-Limit", len(list)), refPagination, "X-Limit", limit)
	}
	if reqLimit, err := strconv.Atoi(q.Get("limit")); err == nil && len(list) > reqLimit {
		c.fail(fmt.Sprintf("the page holds %d objects, more than the limit asked for", len(list)), refPaginatedReq, "limit", reqLimit)
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	link := h.Get("Link")
	last := errT == nil && offset+len(list) >= total
	switch {
	case link == "" && errT == nil && !last:
		c.fail(fmt.Sprintf("no Link to the next page, but %d of %d objects are still to come: it should be provided when this is NOT the last page", total-offset-len(list), total), refPagination, "Link", nil)
	case link != "" && last:
		c.fail("a Link to a next page on the last page", refPagination, "Link", link)
	case link != "":
		m := linkRe.FindStringSubmatch(link)
		if m == nil {
			c.fail(`Link must be <URL>; rel="next"`, "transport_and_format.asciidoc § Pagination Examples", "Link", link)
			break
		}
		next, err := url.Parse(m[1])
		if err != nil || !next.IsAbs() {
			c.fail("the Link URL must be absolute", "transport_and_format.asciidoc § Pagination Examples", "Link", link)
			break
		}
		nq := next.Query()
		// "The Link should also contain any filters present in the original
		// request."
		for _, f := range []string{"date_from", "date_to"} {
			if q.Get(f) != "" && nq.Get(f) != q.Get(f) {
				c.fail("the Link must keep the filter "+f+" of the original request", refPagination, "Link", link)
			}
		}
		if got, err := strconv.Atoi(nq.Get("offset")); err != nil || got != offset+len(list) {
			c.fail(fmt.Sprintf("the next page must start with offset=%d", offset+len(list)), "transport_and_format.asciidoc § Paginated Request", "Link", link)
		}
	}
	// "Only return objects that have last_updated after or equal to [date_from]
	// (inclusive)" and "up to [date_to], but not including (exclusive)".
	from, errF := ocpischema.ParseDateTime(q.Get("date_from"))
	to, errTo := ocpischema.ParseDateTime(q.Get("date_to"))
	for i, item := range list {
		m, _ := item.(map[string]any)
		at, err := ocpischema.ParseDateTime(fmt.Sprint(m["last_updated"]))
		if err != nil {
			continue
		}
		if q.Get("date_from") != "" && errF == nil && at.Before(from) {
			c.fail("object last_updated before date_from (inclusive)", refPaginatedReq, fmt.Sprintf("data[%d].last_updated", i), m["last_updated"])
		}
		if q.Get("date_to") != "" && errTo == nil && !at.Before(to) {
			c.fail("object last_updated not before date_to (exclusive)", refPaginatedReq, fmt.Sprintf("data[%d].last_updated", i), m["last_updated"])
		}
	}
}

// ---- Registration (the mock as the Sender of credentials) ----

// ErrNoMutualVersion is what Register returns when the CPO lists no 2.3.0.
var ErrNoMutualVersion = errors.New("emsp: the CPO offers no OCPI 2.3.0")

// Register runs credentials.asciidoc § Registration with the mock as the
// Sender: GET versions and version details with TOKEN_A, POST the mock's
// credentials (with a fresh TOKEN_B), and keep the TOKEN_C the CPO answers
// with. Every answer is validated; the CPO's calls back to the mock during
// the POST are validated by the mock's server side. It returns the POST's
// answer.
func (e *EMSP) Register(ctx context.Context, versionsURL, tokenA string) (*Response, error) {
	e.mu.Lock()
	e.reg.tokenA = tokenA
	e.reg.cpoVersionsURL = versionsURL
	e.mu.Unlock()
	if _, err := e.fetchCPOEndpoints(ctx, versionsURL, tokenA); err != nil {
		return nil, err
	}
	credsURL, ok := e.CPOEndpoint(ModCredentials, "")
	if !ok {
		return nil, errors.New("emsp: the CPO lists no credentials endpoint")
	}
	newB := randomToken()
	e.mu.Lock()
	e.reg.pendingB = newB
	e.mu.Unlock()
	resp, err := e.Call(ctx, CallSpec{
		Module: ModCredentials, Method: http.MethodPost, URL: credsURL, Token: tokenA,
		Body: e.ourCredentials(newB), Data: ocpischema.Credentials, DataCard: ocpischema.One,
		AllowHTTP: []int{http.StatusMethodNotAllowed},
	})
	e.finishCredentials(resp, err, newB, refCredsPOST)
	return resp, err
}

// FetchCPOEndpoints reads the CPO's versions and 2.3.0 version details with
// token, validates them and keeps the endpoints, without registering. It
// returns the details' answer, or ErrNoMutualVersion.
func (e *EMSP) FetchCPOEndpoints(ctx context.Context, versionsURL, token string) (*Response, error) {
	return e.fetchCPOEndpoints(ctx, versionsURL, token)
}

// fetchCPOEndpoints reads the CPO's versions and 2.3.0 details with token.
func (e *EMSP) fetchCPOEndpoints(ctx context.Context, versionsURL, token string) (*Response, error) {
	resp, err := e.Call(ctx, CallSpec{Module: ModVersions, Method: http.MethodGet, URL: versionsURL, Token: token,
		Data: ocpischema.Version, DataCard: ocpischema.OneOrMore})
	if err != nil {
		return nil, err
	}
	var detailsURL string
	for _, v := range resp.List() {
		if v["version"] == Version {
			detailsURL, _ = v["url"].(string)
		}
	}
	if detailsURL == "" {
		return resp, ErrNoMutualVersion
	}
	resp, err = e.Call(ctx, CallSpec{Module: ModVersions, Method: http.MethodGet, URL: detailsURL, Token: token,
		Data: ocpischema.VersionDetails, DataCard: ocpischema.One})
	if err != nil {
		return nil, err
	}
	d := resp.Object()
	if d == nil {
		return resp, errors.New("emsp: the CPO's version details have no data")
	}
	if d["version"] != Version {
		c := e.newCheck(DirResponse, ModVersions, "GET "+detailsURL)
		c.fail("the 2.3.0 version details name another version", ocpischema.RefVersionDetails, "data.version", d["version"])
		c.commit()
	}
	var eps []Endpoint
	list, _ := d["endpoints"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		ep := Endpoint{}
		ep.Identifier, _ = m["identifier"].(string)
		ep.Role, _ = m["role"].(string)
		ep.URL, _ = m["url"].(string)
		eps = append(eps, ep)
	}
	e.mu.Lock()
	e.reg.cpoEndpoints = eps
	e.reg.cpoVersion = Version
	e.mu.Unlock()
	return resp, nil
}

// finishCredentials takes the CPO's answer to a POST or PUT: on success the
// new TOKEN_B is the one, the TOKEN_C in the answer is used from now on, and
// the roles are kept. "If successful, the server must generate a new
// credentials token" (POST and PUT alike), so a TOKEN_C the CPO handed out
// before is a violation.
func (e *EMSP) finishCredentials(resp *Response, err error, newB, ref string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reg.pendingB = ""
	if err != nil || resp.StatusCode != 1000 || resp.Object() == nil {
		return
	}
	creds := resp.Object()
	tokC, _ := creds["token"].(string)
	var roles []PartyRole
	list, _ := creds["roles"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		r := PartyRole{}
		r.Role, _ = m["role"].(string)
		r.CountryCode, _ = m["country_code"].(string)
		r.PartyID, _ = m["party_id"].(string)
		roles = append(roles, r)
	}
	call := "credentials " + ref
	if slices.Contains(e.reg.issuedC, tokC) || tokC == e.reg.tokenA {
		e.violations = append(e.violations, Violation{Kind: Broken, Direction: DirResponse, Module: ModCredentials, Call: call,
			Rule: "the CPO answered with a credentials token it had handed out before: the server must generate a new credentials token", Ref: ref})
	}
	hasCPO := false
	for _, r := range roles {
		hasCPO = hasCPO || r.Role == "CPO"
	}
	if !hasCPO {
		e.violations = append(e.violations, Violation{Kind: Broken, Direction: DirResponse, Module: ModCredentials, Call: call,
			Rule: "the CPO's credentials list no CPO role", Ref: ocpischema.RefCredentials})
	}
	e.reg.issuedC = append(e.reg.issuedC, tokC)
	e.reg.tokenC = tokC
	e.reg.tokenB = newB
	e.reg.cpoRoles = roles
	e.reg.registered = true
}

// UpdateCredentials is credentials.asciidoc § Updating the credentials and
// resetting the credentials token: PUT the mock's credentials with a new
// TOKEN_B, using TOKEN_C. On success the CPO's new TOKEN_C replaces the old.
func (e *EMSP) UpdateCredentials(ctx context.Context) (*Response, error) {
	credsURL, ok := e.CPOEndpoint(ModCredentials, "")
	if !ok {
		return nil, errors.New("emsp: not registered")
	}
	newB := randomToken()
	e.mu.Lock()
	e.reg.pendingB = newB
	e.mu.Unlock()
	resp, err := e.Call(ctx, CallSpec{
		Module: ModCredentials, Method: http.MethodPut, URL: credsURL, Token: e.TokenC(),
		Body: e.ourCredentials(newB), Data: ocpischema.Credentials, DataCard: ocpischema.One,
		AllowHTTP: []int{http.StatusMethodNotAllowed},
	})
	e.finishCredentials(resp, err, newB, refCredsPUT)
	return resp, err
}

// Unregister is the DELETE on the CPO's credentials, with TOKEN_C.
func (e *EMSP) Unregister(ctx context.Context) (*Response, error) {
	credsURL, ok := e.CPOEndpoint(ModCredentials, "")
	if !ok {
		return nil, errors.New("emsp: not registered")
	}
	resp, err := e.Call(ctx, CallSpec{Module: ModCredentials, Method: http.MethodDelete, URL: credsURL, Token: e.TokenC(),
		AllowHTTP: []int{http.StatusMethodNotAllowed}})
	if err == nil && resp.StatusCode == 1000 {
		e.mu.Lock()
		e.reg.registered = false
		e.mu.Unlock()
	}
	return resp, err
}

// CredentialsCall makes a credentials call with any token and body, for the
// error cases: it validates the answer like any other, expecting the
// Credentials object on success, and allows 401 and 405.
func (e *EMSP) CredentialsCall(ctx context.Context, method, token string, body any) (*Response, error) {
	credsURL, ok := e.CPOEndpoint(ModCredentials, "")
	if !ok {
		return nil, errors.New("emsp: the CPO's credentials endpoint is not known")
	}
	cs := CallSpec{Module: ModCredentials, Method: method, URL: credsURL, Token: token, Body: body,
		AllowHTTP: []int{http.StatusUnauthorized, http.StatusMethodNotAllowed}}
	if method != http.MethodDelete {
		cs.Data, cs.DataCard = ocpischema.Credentials, ocpischema.One
	}
	return e.Call(ctx, cs)
}

// OurCredentials is the credentials object the mock POSTs, with token as
// TOKEN_B, for a test that sends one by hand.
func (e *EMSP) OurCredentials(token string) map[string]any { return e.ourCredentials(token) }

// ---- Pulls ----

// PullQuery is the paginated GET's parameters; zero values are left out. The
// dates are sent with milliseconds ("Fractional seconds MAY be used"), so that
// a scenario can test the boundaries of the range on the real timestamps.
type PullQuery struct {
	DateFrom, DateTo time.Time
	Offset, Limit    int
}

// moduleObjects is what each Sender module lists.
var moduleObjects = map[string]*ocpischema.Object{
	ModLocations: ocpischema.Location,
	ModSessions:  ocpischema.Session,
	ModCDRs:      ocpischema.CDR,
	ModTokens:    ocpischema.Token,
}

// Pull GETs every page of a CPO Sender module (locations, sessions, cdrs),
// following Link rel="next", and returns the objects. Each page is checked
// as a paginated response, each object against its schema.
func (e *EMSP) Pull(ctx context.Context, module string, q PullQuery) ([]map[string]any, error) {
	base, ok := e.CPOEndpoint(module, "SENDER")
	if !ok {
		return nil, fmt.Errorf("emsp: the CPO lists no %s SENDER", module)
	}
	v := url.Values{}
	if !q.DateFrom.IsZero() {
		v.Set("date_from", formatDateTimeMillis(q.DateFrom))
	}
	if !q.DateTo.IsZero() {
		v.Set("date_to", formatDateTimeMillis(q.DateTo))
	}
	if q.Offset > 0 {
		v.Set("offset", strconv.Itoa(q.Offset))
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	next := base
	if len(v) > 0 {
		next += "?" + v.Encode()
	}
	var all []map[string]any
	var totals []string
	for pages := 0; next != ""; pages++ {
		if pages > 1000 {
			return all, errors.New("emsp: more than 1000 pages; the Link does not advance")
		}
		resp, err := e.Call(ctx, CallSpec{Module: module, Method: http.MethodGet, URL: next, Token: e.TokenC(),
			Data: moduleObjects[module], DataCard: ocpischema.Many, Paginated: true})
		if err != nil {
			return all, err
		}
		if resp.StatusCode != 1000 {
			return all, fmt.Errorf("emsp: GET %s: HTTP %d, status_code %d", next, resp.HTTPStatus, resp.StatusCode)
		}
		e.mu.Lock()
		if e.pulled == nil {
			e.pulled = map[string]int{}
		}
		e.pulled[module]++
		e.mu.Unlock()
		all = append(all, resp.List()...)
		totals = append(totals, resp.Header.Get("X-Total-Count"))
		next = ""
		if m := linkRe.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
			next = m[1]
		}
	}
	e.checkCrawl(module, base, q.Offset, all, totals)
	return all, nil
}

// checkCrawl validates what a crawl over all pages returned, which no single
// page shows: "multiple calls to the same URL (including query parameters)
// result in the same objects being returned by the server", so no object
// comes twice, and, when X-Total-Count stayed the same on every page (nothing
// was created meanwhile), it is the number of objects the crawl got, plus those
// before the offset it started at.
func (e *EMSP) checkCrawl(module, base string, offset int, all []map[string]any, totals []string) {
	c := e.newCheck(DirResponse, module, "GET "+base+" (all pages)")
	seen := map[string]bool{}
	for i, o := range all {
		key := fmt.Sprint(o["country_code"], "/", o["party_id"], "/", o["id"])
		if seen[key] {
			c.fail("an object comes on two pages of one crawl: the sequence of objects must not change between calls", refPagination, fmt.Sprintf("data[%d]", i), key)
		}
		seen[key] = true
	}
	same := len(totals) > 0
	for _, t := range totals {
		same = same && t == totals[0]
	}
	if same {
		if n, err := strconv.Atoi(totals[0]); err == nil && n != offset+len(all) {
			c.fail(fmt.Sprintf("X-Total-Count is %d on every page, but the pages hold %d objects from offset %d", n, len(all), offset), refPagination, "X-Total-Count", totals[0])
		}
	}
	c.commit()
}

// GetObject GETs one object of a CPO Sender module, e.g.
// GetObject(ctx, ModLocations, ocpischema.EVSE, "SITE-01", "EVSE-1").
func (e *EMSP) GetObject(ctx context.Context, module string, obj *ocpischema.Object, segs ...string) (*Response, error) {
	base, ok := e.CPOEndpoint(module, "SENDER")
	if !ok {
		return nil, fmt.Errorf("emsp: the CPO lists no %s SENDER", module)
	}
	u := base
	for _, s := range segs {
		u += "/" + url.PathEscape(s)
	}
	return e.Call(ctx, CallSpec{Module: module, Method: http.MethodGet, URL: u, Token: e.TokenC(),
		Data: obj, DataCard: ocpischema.One, AllowHTTP: []int{http.StatusNotFound}})
}

// ---- Tokens (the mock as the Sender pushing to the CPO's Receiver) ----

// Token builds a valid Token object of the mock's party, whitelist ALLOWED.
// Change fields of the returned map for other cases.
func (e *EMSP) Token(uid, typ string) map[string]any {
	cc, pid := e.Party()
	if typ == "" {
		typ = "RFID"
	}
	return map[string]any{
		"country_code": cc, "party_id": pid, "uid": uid, "type": typ,
		"contract_id": cc + "-" + pid + "-C" + strings.ToUpper(uid),
		"issuer":      e.opts.BusinessName, "valid": true, "whitelist": "ALLOWED",
		"last_updated": formatDateTime(time.Now()),
	}
}

// tokenURL is {tokens_endpoint_url}/{country_code}/{party_id}/{token_uid}[?type={type}].
func (e *EMSP) tokenURL(uid, typ string) (string, error) {
	base, ok := e.CPOEndpoint(ModTokens, "RECEIVER")
	if !ok {
		return "", errors.New("emsp: the CPO lists no tokens RECEIVER")
	}
	cc, pid := e.Party()
	u := base + "/" + url.PathEscape(cc) + "/" + url.PathEscape(pid) + "/" + url.PathEscape(uid)
	if typ != "" {
		u += "?type=" + url.QueryEscape(typ)
	}
	return u, nil
}

// PutToken pushes a Token to the CPO (mod_tokens.asciidoc § PUT Method).
func (e *EMSP) PutToken(ctx context.Context, tok map[string]any) (*Response, error) {
	if res := ocpischema.Token.Validate(roundTrip(tok)); !res.OK() {
		return nil, fmt.Errorf("emsp: the test built an invalid Token: %s", res)
	}
	uid, _ := tok["uid"].(string)
	typ, _ := tok["type"].(string)
	u, err := e.tokenURL(uid, typ)
	if err != nil {
		return nil, err
	}
	resp, err := e.Call(ctx, CallSpec{Module: ModTokens, Method: http.MethodPut, URL: u, Token: e.TokenC(), Body: tok})
	if err == nil && resp.StatusCode == 1000 {
		e.mu.Lock()
		e.store.tokens[objectKey(uid, typ)] = roundTrip(tok).(map[string]any)
		e.mu.Unlock()
	}
	return resp, err
}

// PatchToken PATCHes a Token at the CPO; patch must hold last_updated.
func (e *EMSP) PatchToken(ctx context.Context, uid, typ string, patch map[string]any) (*Response, error) {
	if res := ocpischema.Token.ValidatePatch(roundTrip(patch), ocpischema.RefTokensPatch); !res.OK() {
		return nil, fmt.Errorf("emsp: the test built an invalid Token PATCH: %s", res)
	}
	u, err := e.tokenURL(uid, typ)
	if err != nil {
		return nil, err
	}
	resp, err := e.Call(ctx, CallSpec{Module: ModTokens, Method: http.MethodPatch, URL: u, Token: e.TokenC(), Body: patch})
	if err == nil && resp.StatusCode == 1000 {
		e.mu.Lock()
		key := objectKey(uid, typ)
		merged := copyMap(e.store.tokens[key])
		for k, v := range roundTrip(patch).(map[string]any) {
			merged[k] = v
		}
		e.store.tokens[key] = merged
		e.mu.Unlock()
	}
	return resp, err
}

// GetToken GETs a Token back from the CPO's Receiver. "The eMSP is the owner
// of the objects, so it would be illogical if the CPO system had a different
// status or was missing an object": an answer that differs from what the
// mock pushed is a violation.
func (e *EMSP) GetToken(ctx context.Context, uid, typ string) (*Response, error) {
	u, err := e.tokenURL(uid, typ)
	if err != nil {
		return nil, err
	}
	resp, err := e.Call(ctx, CallSpec{Module: ModTokens, Method: http.MethodGet, URL: u, Token: e.TokenC(),
		Data: ocpischema.Token, DataCard: ocpischema.One, AllowHTTP: []int{http.StatusNotFound}})
	if err != nil || resp.StatusCode != 1000 {
		return resp, err
	}
	e.mu.Lock()
	pushed := e.store.tokens[objectKey(uid, typ)]
	e.mu.Unlock()
	if pushed != nil && canonical(pushed) != canonical(resp.Object()) {
		c := e.newCheck(DirResponse, ModTokens, "GET "+u)
		c.fail("the CPO returned a Token that differs from the one the eMSP pushed", "mod_tokens.asciidoc § Receiver Interface § GET Method", "data", resp.Object())
		c.commit()
	}
	return resp, nil
}

// roundTrip turns a Go-built object into the shape Decode produces, so the
// validators see what goes on the wire.
func roundTrip(v any) any {
	out, _ := ocpischema.Decode(mustJSON(v))
	return out
}

// ---- Commands (the mock as the Sender) ----

var commandObjects = map[string]*ocpischema.Object{
	"CANCEL_RESERVATION": ocpischema.CancelReservation,
	"RESERVE_NOW":        ocpischema.ReserveNow,
	"START_SESSION":      ocpischema.StartSession,
	"STOP_SESSION":       ocpischema.StopSession,
	"UNLOCK_CONNECTOR":   ocpischema.UnlockConnector,
}

// SendCommand POSTs a command to the CPO's Commands receiver,
// {commands_endpoint_url}/{command}. It sets response_url to a fresh URL of
// the mock (unless body has one) and returns the command's id, which
// WaitForCommandResult takes. An authorization_reference in a START_SESSION
// or RESERVE_NOW is remembered: the Session and CDR for that token at that
// location must carry it.
func (e *EMSP) SendCommand(ctx context.Context, command string, body map[string]any) (string, *Response, error) {
	base, ok := e.CPOEndpoint(ModCommands, "RECEIVER")
	if !ok {
		return "", nil, errors.New("emsp: the CPO lists no commands RECEIVER")
	}
	id := e.nextID("cmd-")
	body = copyMap(body)
	if _, set := body["response_url"]; !set {
		body["response_url"] = e.ModuleURL(ModCommands) + "/" + command + "/" + id
	}
	if obj := commandObjects[command]; obj != nil {
		if res := obj.Validate(roundTrip(body)); !res.OK() {
			return "", nil, fmt.Errorf("emsp: the test built an invalid %s: %s", command, res)
		}
	}
	rec := &CommandRecord{Command: command, ID: id, ResponseURL: fmt.Sprint(body["response_url"]), Sent: body}
	e.mu.Lock()
	e.store.commands[id] = rec
	e.store.commandOrder = append(e.store.commandOrder, id)
	if ref, _ := body["authorization_reference"].(string); ref != "" && (command == "START_SESSION" || command == "RESERVE_NOW") {
		tok, _ := body["token"].(map[string]any)
		uid, _ := tok["uid"].(string)
		loc, _ := body["location_id"].(string)
		evse, _ := body["evse_uid"].(string)
		e.store.authRefs = append(e.store.authRefs, authRef{tokenUID: uid, locationID: loc, evseUID: evse, ref: ref, source: command, at: time.Now(), cmd: rec})
	}
	e.mu.Unlock()

	// mod_commands.asciidoc § Receiver Interface: "{commands_endpoint_url}{command}".
	u := strings.TrimSuffix(base, "/") + "/" + command
	resp, err := e.Call(ctx, CallSpec{Module: ModCommands, Method: http.MethodPost, URL: u, Token: e.TokenC(), Body: body,
		Data: ocpischema.CommandResponse, DataCard: ocpischema.One})
	if err == nil && resp.StatusCode != 1000 && resp.Data != nil {
		// 2003 "Unknown Location" comes with a CommandResponse too.
		c := e.newCheck(DirResponse, ModCommands, "POST "+u)
		c.result(ocpischema.CommandResponse.Validate(resp.Data), "data")
		c.commit()
	}
	if err == nil {
		e.mu.Lock()
		rec.Response = resp.Object()
		e.mu.Unlock()
	}
	return id, resp, err
}

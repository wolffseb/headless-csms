package emsp

import (
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/ocpischema"
)

// Spec references for the transport rules.
const (
	refAuthorization = "transport_and_format.asciidoc § Authorization header"
	refRequestFormat = "transport_and_format.asciidoc § Request format"
	refUniqueIDs     = "transport_and_format.asciidoc § Unique message IDs"
	refRouting       = "transport_and_format.asciidoc § Message Routing Headers"
	refRoutingP2P    = "transport_and_format.asciidoc § Overview of required/optional routing headers for different scenarios § Party to Party (without Hub)"
	refResponse      = "transport_and_format.asciidoc § Response format"
	refPagination    = "transport_and_format.asciidoc § Paginated Response"
	refPaginatedReq  = "transport_and_format.asciidoc § Paginated Request"
	refStatusCodes   = "status_codes.asciidoc § Status codes"
	refClientOwned   = "transport_and_format.asciidoc § Client Owned Object Push"
	refCOErrors      = "transport_and_format.asciidoc § Client Owned Object Push § Errors"
	refRegistration  = "credentials.asciidoc § Registration"
	refCredsPOST     = "credentials.asciidoc § POST Method"
	refCredsPUT      = "credentials.asciidoc § PUT Method"
	refCredsDELETE   = "credentials.asciidoc § DELETE Method"
)

// Routing header names, transport_and_format.asciidoc § Message Routing
// Headers.
const (
	HeaderToPartyID       = "OCPI-to-party-id"
	HeaderToCountryCode   = "OCPI-to-country-code"
	HeaderFromPartyID     = "OCPI-from-party-id"
	HeaderFromCountryCode = "OCPI-from-country-code"
)

var routingHeaders = []string{HeaderToPartyID, HeaderToCountryCode, HeaderFromPartyID, HeaderFromCountryCode}

// inbound is one request the mock received, as the handlers see it.
type inbound struct {
	w      http.ResponseWriter
	r      *http.Request
	module string
	// segs are the path segments below the module's URL.
	segs []string
	body []byte
	// call is "METHOD URL" for violations.
	call string
	// status is what was answered, for the exchange log.
	status, code int
}

// ServeHTTP routes a request from the CPO, checks its transport, applies a
// fault if one is set, and hands it to the module handler.
func (e *EMSP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	in := &inbound{w: w, r: r, call: r.Method + " http://" + r.Host + r.URL.RequestURI()}
	defer func() {
		e.logExchange(fmt.Sprintf("CPO→mock %s ← HTTP %d, %d", in.call, in.status, in.code))
		e.notify()
	}()

	body, err := readBody(r.Body)
	if err != nil {
		e.reply(in, http.StatusBadRequest, 2000, "could not read the body", nil)
		return
	}
	in.body = body

	handler, ok := e.route(in)
	e.mu.Lock()
	e.received[in.module+" "+r.Method]++
	e.mu.Unlock()
	if !ok {
		e.record(Violation{Kind: Broken, Direction: DirRequest, Module: in.module, Call: in.call,
			Rule: "no such endpoint at the mock: the URL was not built from the mock's version details", Ref: "transport_and_format.asciidoc § Interface endpoints"})
		e.reply(in, http.StatusNotFound, 2000, "no such endpoint", nil)
		return
	}
	if !e.checkRequest(in) {
		return
	}
	if e.applyFault(in) {
		return
	}
	handler(in)
}

type handlerFunc func(*inbound)

// route finds the handler. It also fills in the module, so that a request to
// an unknown path below a module is attributed to it.
func (e *EMSP) route(in *inbound) (handlerFunc, bool) {
	p := in.r.URL.Path
	rest, ok := strings.CutPrefix(p, "/ocpi/emsp/")
	if !ok {
		return nil, false
	}
	// A trailing slash is tolerated, as the spec's own pagination examples
	// use one; anything else must match exactly.
	rest = strings.TrimSuffix(rest, "/")
	parts := strings.Split(rest, "/")
	for _, s := range parts {
		if s == "" {
			return nil, false
		}
	}
	if parts[0] == "versions" && len(parts) == 1 {
		in.module = ModVersions
		return e.methods(in, map[string]handlerFunc{http.MethodGet: e.serveVersions}), true
	}
	if parts[0] != Version {
		return nil, false
	}
	if len(parts) == 1 {
		in.module = ModVersions
		return e.methods(in, map[string]handlerFunc{http.MethodGet: e.serveVersionDetails}), true
	}
	in.module = parts[1]
	in.segs = parts[2:]
	if !e.listed(in.module) {
		return nil, false
	}
	switch in.module {
	case ModCredentials:
		if len(in.segs) == 0 {
			return e.methods(in, map[string]handlerFunc{
				http.MethodGet: e.serveCredentialsGet, http.MethodPost: e.serveCredentialsChange,
				http.MethodPut: e.serveCredentialsChange, http.MethodDelete: e.serveCredentialsDelete,
			}), true
		}
	case ModSessions:
		if len(in.segs) == 3 {
			return e.methods(in, map[string]handlerFunc{
				http.MethodGet: e.serveSessionGet, http.MethodPut: e.serveSessionPut, http.MethodPatch: e.serveSessionPatch,
			}), true
		}
	case ModCDRs:
		switch len(in.segs) {
		case 0:
			return e.methods(in, map[string]handlerFunc{http.MethodPost: e.serveCDRPost}), true
		case 1:
			return e.methods(in, map[string]handlerFunc{http.MethodGet: e.serveCDRGet}), true
		}
	case ModTokens:
		switch {
		case len(in.segs) == 0:
			return e.methods(in, map[string]handlerFunc{http.MethodGet: e.serveTokenList}), true
		case len(in.segs) == 2 && in.segs[1] == "authorize":
			return e.methods(in, map[string]handlerFunc{http.MethodPost: e.serveAuthorize}), true
		}
	case ModLocations:
		if len(in.segs) >= 3 && len(in.segs) <= 5 {
			return e.methods(in, map[string]handlerFunc{
				http.MethodGet: e.serveLocationGet, http.MethodPut: e.serveLocationPut, http.MethodPatch: e.serveLocationPatch,
			}), true
		}
	case ModCommands:
		if len(in.segs) == 2 {
			return e.methods(in, map[string]handlerFunc{http.MethodPost: e.serveCommandResult}), true
		}
	}
	return nil, false
}

func (e *EMSP) listed(module string) bool {
	if module == ModCredentials {
		return true
	}
	for _, m := range e.opts.Modules {
		if m == module {
			return true
		}
	}
	return false
}

// methods picks the handler for the request's method, or one that answers
// 405: a method the module's interface marks "n/a".
func (e *EMSP) methods(in *inbound, hs map[string]handlerFunc) handlerFunc {
	if h, ok := hs[in.r.Method]; ok {
		return h
	}
	return func(in *inbound) {
		e.record(Violation{Kind: Broken, Direction: DirRequest, Module: in.module, Call: in.call,
			Rule: fmt.Sprintf("method %s is not defined for this %s interface", in.r.Method, in.module), Ref: moduleRef(in.module)})
		var allow []string
		for m := range hs {
			allow = append(allow, m)
		}
		in.w.Header().Set("Allow", strings.Join(allow, ", "))
		e.reply(in, http.StatusMethodNotAllowed, 2000, "method not allowed", nil)
	}
}

func moduleRef(module string) string {
	switch module {
	case ModVersions:
		return "version_information_endpoint.asciidoc § Versions module"
	case ModCredentials:
		return "credentials.asciidoc § Interfaces and endpoints"
	case ModSessions:
		return "mod_sessions.asciidoc § Receiver Interface"
	case ModCDRs:
		return "mod_cdrs.asciidoc § Receiver Interface"
	case ModTokens:
		return "mod_tokens.asciidoc § Sender Interface"
	case ModLocations:
		return "mod_locations.asciidoc § Receiver Interface"
	case ModCommands:
		return "mod_commands.asciidoc § Sender Interface"
	}
	return "transport_and_format.asciidoc § Interface endpoints"
}

// checkRequest validates the transport of a request from the CPO: the
// Authorization header and its token, the request ids, the Content-Type,
// and the routing headers. It answers 401 for a missing or wrong token and
// reports whether the request goes on.
func (e *EMSP) checkRequest(in *inbound) bool {
	r := in.r
	broken := func(rule, ref, value string) {
		e.record(Violation{Kind: Broken, Direction: DirRequest, Module: in.module, Call: in.call, Rule: rule, Ref: ref, Value: value})
	}

	// "Every request SHALL contain a unique request ID" and "Every
	// request/response SHALL contain a unique correlation ID".
	reqID := r.Header.Get("X-Request-ID")
	if reqID == "" {
		broken("X-Request-ID is missing: every request SHALL contain a unique request ID", refUniqueIDs, "")
	} else {
		e.mu.Lock()
		prev, seen := e.requestIDs[reqID]
		e.requestIDs[reqID] = in.call
		e.mu.Unlock()
		if seen {
			e.record(Violation{Kind: Duplicate, Direction: DirRequest, Module: in.module, Call: in.call,
				Rule: "X-Request-ID was already used by " + prev + ": every request SHALL contain a unique request ID", Ref: refUniqueIDs, Value: reqID})
		}
	}
	if r.Header.Get("X-Correlation-ID") == "" {
		broken("X-Correlation-ID is missing: every request/response SHALL contain a unique correlation ID", refUniqueIDs, "")
	}

	// "The HTTP header: Content-Type SHALL be set to application/json for
	// any request that contains a message body: POST, PUT and PATCH."
	if len(in.body) > 0 {
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			broken("Content-Type SHALL be application/json for a request with a body", refRequestFormat, r.Header.Get("Content-Type"))
		}
	}

	e.checkRoutingHeaders(in.module, in.call, DirRequest, r.Header, "request", true)

	token, err := decodeAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		broken(err.Error(), refAuthorization, r.Header.Get("Authorization"))
		e.unauthorized(in)
		return false
	}
	e.mu.Lock()
	ok := token != "" && (token == e.reg.tokenB || token == e.reg.pendingB)
	registered := e.reg.registered || e.reg.pendingB != ""
	e.mu.Unlock()
	if !ok || !registered {
		rule := "the request carries a credentials token the mock did not issue (or no longer accepts): the CPO must use TOKEN_B"
		if !registered {
			rule = "the CPO called the mock while not registered: after unregistering, both parties must end any automated communication"
		}
		broken(rule, refRegistration, "")
		e.unauthorized(in)
		return false
	}
	return true
}

// checkRoutingHeaders: "these four headers SHALL be implemented for any
// request/response to/from a Functional Module" and, for a request directly
// between platforms, the TO headers name the receiving party and the FROM
// headers the requesting one (the response the other way round); the
// Configuration Modules "are not to be routed ... Thus routing headers SHALL
// NOT be used with these modules."
//
// The section also says the headers matter "only exception is a peer-to-peer
// connection between two parties that both have only one OCPI party and role
// implemented". The mock takes the stricter reading of the SHALL: a CPO does
// not know whether its counterparty is a platform, so it always sends them.
//
// A response's TO headers name the requesting party. When the mock's own
// request named none (it calls before it knows the CPO, as in an
// unauthorized request before registration), the CPO cannot know whom to
// address, and only the FROM headers are required: the mock's reading.
func (e *EMSP) checkRoutingHeaders(module, call string, dir Direction, h http.Header, what string, requesterNamed bool) {
	record := func(rule, ref, value string) {
		e.record(Violation{Kind: Broken, Direction: dir, Module: module, Call: call, Rule: rule, Ref: ref, Value: value})
	}
	if !IsFunctional(module) {
		for _, name := range routingHeaders {
			if v := h.Get(name); v != "" {
				record(fmt.Sprintf("%s on a %s of the Configuration Module %s: routing headers SHALL NOT be used with these modules", name, what, module), refRouting, v)
			}
		}
		return
	}
	cc, pid := e.Party()
	// The CPO sends both the requests and the responses the mock checks, so
	// FROM is always the CPO and TO the mock: "Direct request ... TO:
	// Receiving-party, FROM: Requesting-party", "Direct response ... TO:
	// Requesting-party, FROM: Receiving-party".
	fromCC, fromPID, toCC, toPID := HeaderFromCountryCode, HeaderFromPartyID, HeaderToCountryCode, HeaderToPartyID
	required := routingHeaders
	if !requesterNamed {
		required = []string{HeaderFromPartyID, HeaderFromCountryCode}
	}
	missing := false
	for _, name := range required {
		if h.Get(name) == "" {
			missing = true
			record(fmt.Sprintf("%s is missing from a %s of the Functional Module %s", name, what, module), refRouting, "")
		}
	}
	if missing {
		return
	}
	for _, name := range required {
		v := h.Get(name)
		limit := 3
		if strings.HasSuffix(name, "country-code") {
			limit = 2
		}
		if res := ocpischema.CheckValue(ocpischema.CiString(limit), name, v); !res.OK() {
			record(fmt.Sprintf("%s is a CiString(%d)", name, limit), refRouting, v)
		}
	}
	if requesterNamed && (!strings.EqualFold(h.Get(toCC), cc) || !strings.EqualFold(h.Get(toPID), pid)) {
		record(fmt.Sprintf("the TO headers of a %s must name the mock's party %s*%s", what, cc, pid), refRoutingP2P, h.Get(toCC)+"*"+h.Get(toPID))
	}
	// The CPO's parties are known from its credentials; before that the
	// FROM headers cannot be checked against them.
	if len(e.CPORoles()) > 0 && !e.isCPOParty(h.Get(fromCC), h.Get(fromPID)) {
		record(fmt.Sprintf("the FROM headers of a %s must name one of the CPO's CredentialsRoles", what), refRoutingP2P, h.Get(fromCC)+"*"+h.Get(fromPID))
	}
}

// unauthorized is the spec's answer to a missing or unknown token: "the
// server SHALL respond with an HTTP 401 - Unauthorized status code."
func (e *EMSP) unauthorized(in *inbound) {
	e.reply(in, http.StatusUnauthorized, 2000, "Unauthorized", nil)
}

// reply writes the mock's answer: the response envelope, the request ids
// echoed, and the routing headers for a Functional Module.
func (e *EMSP) reply(in *inbound, httpStatus, code int, message string, data any) {
	in.status, in.code = httpStatus, code
	h := in.w.Header()
	h.Set("Content-Type", "application/json")
	reqID := in.r.Header.Get("X-Request-ID")
	if reqID == "" {
		reqID = newUUID()
	}
	h.Set("X-Request-ID", reqID)
	corrID := in.r.Header.Get("X-Correlation-ID")
	if corrID == "" {
		corrID = newUUID()
	}
	h.Set("X-Correlation-ID", corrID)
	if IsFunctional(in.module) && in.module != "" {
		cc, pid := e.Party()
		h.Set(HeaderFromCountryCode, cc)
		h.Set(HeaderFromPartyID, pid)
		toCC, toPID := in.r.Header.Get(HeaderFromCountryCode), in.r.Header.Get(HeaderFromPartyID)
		if toCC == "" || toPID == "" {
			if p, ok := e.cpoParty(); ok {
				toCC, toPID = p.CountryCode, p.PartyID
			}
		}
		if toCC != "" && toPID != "" {
			h.Set(HeaderToCountryCode, toCC)
			h.Set(HeaderToPartyID, toPID)
		}
	}
	in.w.WriteHeader(httpStatus)
	_, _ = in.w.Write(mustJSON(envelope{Data: data, StatusCode: code, StatusMessage: message, Timestamp: formatDateTime(time.Now())}))
}

// decodeBody reads a request body as one JSON value. On failure it records
// the violation and answers 400: "When a message does not contain a valid
// JSON string, the HTTP error 400 - Bad request MUST be returned."
func (e *EMSP) decodeBody(in *inbound) (any, bool) {
	v, err := ocpischema.Decode(in.body)
	if err != nil {
		e.record(Violation{Kind: Broken, Direction: DirRequest, Module: in.module, Call: in.call,
			Rule: "the body is not valid JSON: " + err.Error(), Ref: refStatusCodes, Value: string(in.body)})
		e.reply(in, http.StatusBadRequest, 2001, "the body is not valid JSON", nil)
		return nil, false
	}
	return v, true
}

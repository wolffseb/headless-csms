package emsp

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/ocpischema"
)

const (
	refSessionsPush   = "mod_sessions.asciidoc § Push model"
	refSessionsPUT    = "mod_sessions.asciidoc § Receiver Interface § PUT Method"
	refSessionStatus  = "mod_sessions.asciidoc § SessionStatus enum"
	refCDRLifecycle   = "mod_cdrs.asciidoc § Flow and Lifecycle"
	refCDRPost        = "mod_cdrs.asciidoc § POST Method"
	refRTA            = "mod_tokens.asciidoc § Sender Interface § POST Method"
	refCommandsSender = "mod_commands.asciidoc § Sender Interface § POST Method"
	refAuthRefSession = "mod_sessions.asciidoc § Session Object (authorization_reference)"
	refAuthRefCDR     = "mod_cdrs.asciidoc § CDR Object (authorization_reference)"
	refLocationsPUT   = "mod_locations.asciidoc § Receiver Interface § PUT Method"
)

func (e *EMSP) serveVersions(in *inbound) {
	var list []map[string]string
	for _, v := range e.opts.Versions {
		list = append(list, map[string]string{"version": v, "url": e.BaseURL() + "/" + v})
	}
	e.reply(in, http.StatusOK, 1000, "Success", list)
}

func (e *EMSP) serveVersionDetails(in *inbound) {
	if !e.offers(Version) {
		e.reply(in, http.StatusNotFound, 2000, "version not offered", nil)
		return
	}
	var eps []Endpoint
	eps = append(eps, Endpoint{Identifier: ModCredentials, Role: moduleRoles[ModCredentials], URL: e.ModuleURL(ModCredentials)})
	for _, m := range e.opts.Modules {
		if m != ModCredentials {
			eps = append(eps, Endpoint{Identifier: m, Role: moduleRoles[m], URL: e.ModuleURL(m)})
		}
	}
	e.reply(in, http.StatusOK, 1000, "Success", map[string]any{"version": Version, "endpoints": eps})
}

func (e *EMSP) offers(v string) bool {
	for _, have := range e.opts.Versions {
		if have == v {
			return true
		}
	}
	return false
}

// ourCredentials is the mock's credentials object, carrying token.
func (e *EMSP) ourCredentials(token string) map[string]any {
	cc, pid := e.Party()
	return map[string]any{
		"token": token,
		"url":   e.VersionsURL(),
		"roles": []any{map[string]any{
			"role": "EMSP", "party_id": pid, "country_code": cc,
			"business_details": map[string]any{"name": e.opts.BusinessName},
		}},
	}
}

func (e *EMSP) serveCredentialsGet(in *inbound) {
	e.reply(in, http.StatusOK, 1000, "Success", e.ourCredentials(e.TokenB()))
}

// serveCredentialsChange answers a POST or PUT from the CPO. headless-csms
// never starts a registration, so the mock does not implement being the
// Receiver of one. A POST while registered is the CPO's mistake: the spec
// requires "HTTP status code 405: method not allowed if the client has
// already been registered before".
func (e *EMSP) serveCredentialsChange(in *inbound) {
	c := e.inboundCheck(in)
	if in.r.Method == http.MethodPost {
		c.fail("POST on credentials while registered: registration is already done", refCredsPOST, "", nil)
	} else {
		c.note("the CPO sent a credentials PUT; the mock does not take registration changes from the CPO")
	}
	c.commit()
	in.w.Header().Set("Allow", "GET, DELETE")
	e.reply(in, http.StatusMethodNotAllowed, 2000, "the mock does not take registrations from the CPO", nil)
}

// serveCredentialsDelete is the CPO unregistering: "Informs the server that
// its credentials to access the client's system are now invalid and can no
// longer be used. Both parties must end any automated communication."
func (e *EMSP) serveCredentialsDelete(in *inbound) {
	e.mu.Lock()
	e.reg.registered = false
	e.reg.tokenC = ""
	e.store.unregisteredByCPO = true
	e.mu.Unlock()
	e.reply(in, http.StatusOK, 1000, "Success", nil)
}

// ---- Sessions receiver ----

// clientOwnedURL checks the {country_code}/{party_id} segments of a push to
// a Client Owned Object: they name the party pushing, which must be one of
// the CPO's CredentialsRoles, and "This SHALL be the same value as the
// country_code [party_id] in the [object] being pushed." It reports false
// when the URL names another party, which the mock answers with 404, as the
// spec allows.
func (e *EMSP) clientOwnedURL(c *check, obj map[string]any, cc, pid, ref string) bool {
	for _, kv := range []struct{ seg, key, val string }{{"country_code", "country_code", cc}, {"party_id", "party_id", pid}} {
		if res := ocpischema.CheckValue(ocpischema.CiString(map[string]int{"country_code": 2, "party_id": 3}[kv.seg]), "{"+kv.seg+"}", kv.val); !res.OK() {
			c.result(res, "")
		}
		if obj != nil {
			if got, ok := obj[kv.key].(string); ok && !strings.EqualFold(got, kv.val) {
				c.fail(fmt.Sprintf("the {%s} URL segment SHALL be the same value as %s in the object pushed", kv.seg, kv.key), ref, kv.key, got)
			}
		}
	}
	if !e.isCPOParty(cc, pid) {
		c.fail("the URL names a party that is not one of the CPO's CredentialsRoles", refCOErrors, "", cc+"/"+pid)
		return false
	}
	return true
}

func (e *EMSP) serveSessionGet(in *inbound) {
	key := objectKey(in.segs...)
	e.mu.Lock()
	rec, ok := e.store.sessions[key]
	var cur map[string]any
	if ok {
		cur = copyMap(rec.Current)
	}
	e.mu.Unlock()
	if cur == nil {
		e.reply(in, http.StatusNotFound, 2000, "unknown session", nil)
		return
	}
	e.reply(in, http.StatusOK, 1000, "Success", cur)
}

func (e *EMSP) serveSessionPut(in *inbound) {
	v, ok := e.decodeBody(in)
	if !ok {
		return
	}
	cc, pid, id := in.segs[0], in.segs[1], in.segs[2]
	c := e.inboundCheck(in)
	m, _ := v.(map[string]any)
	c.result(ocpischema.Session.Validate(v), "")
	ownedOK := e.clientOwnedURL(c, m, cc, pid, refSessionsPUT)
	if got, ok := m["id"].(string); ok && !strings.EqualFold(got, id) {
		c.fail("the {session_id} URL segment differs from the id of the Session pushed", refCOErrors, "id", got)
	}
	if e.repeated(in.r.Method, in.r.URL.Path, v) {
		c.dup("the same Session PUT was sent again unchanged", refSessionsPUT, nil)
	}

	key := objectKey(cc, pid, id)
	e.mu.Lock()
	rec, existed := e.store.sessions[key]
	var prev map[string]any
	if existed {
		prev = copyMap(rec.Current)
	}
	e.mu.Unlock()
	if m != nil {
		e.checkSessionUpdate(c, prev, m)
	}

	accept := ownedOK && (!c.broken() || e.opts.AcceptBroken) && m != nil
	e.mu.Lock()
	if !existed {
		rec = &SessionRecord{CountryCode: cc, PartyID: pid, ID: id}
		e.store.sessions[key] = rec
		e.store.sessionOrder = append(e.store.sessionOrder, key)
	}
	rec.Updates = append(rec.Updates, Update{Method: http.MethodPut, At: time.Now(), Body: m, Rejected: !accept})
	if accept {
		// "The newly received Session object SHALL replace the existing object."
		rec.Current = copyMap(m)
	}
	e.mu.Unlock()
	c.commit()

	switch {
	case !ownedOK:
		e.reply(in, http.StatusNotFound, 2000, "the URL names a party that is not the CPO's", nil)
	case !accept:
		e.reply(in, http.StatusOK, 2001, c.summary(), nil)
	case prev == nil:
		// status_codes.asciidoc: "HTTP 201 - Created when the object has been
		// newly created in the server system."
		e.reply(in, http.StatusCreated, 1000, "Success", nil)
	default:
		e.reply(in, http.StatusOK, 1000, "Success", nil)
	}
}

func (e *EMSP) serveSessionPatch(in *inbound) {
	v, ok := e.decodeBody(in)
	if !ok {
		return
	}
	cc, pid, id := in.segs[0], in.segs[1], in.segs[2]
	c := e.inboundCheck(in)
	m, _ := v.(map[string]any)
	c.result(ocpischema.Session.ValidatePatch(v, ocpischema.RefSessionsPatch), "")
	if m != nil {
		var res ocpischema.Result
		for _, r := range ocpischema.SessionPatchRules {
			res.Merge(ocpischema.CheckRule(r, m))
		}
		c.result(res, "")
	}
	ownedOK := e.clientOwnedURL(c, m, cc, pid, ocpischema.RefSessionsPatch)
	if got, ok := m["id"].(string); ok && !strings.EqualFold(got, id) {
		c.fail("the {session_id} URL segment differs from the id in the PATCH", refCOErrors, "id", got)
	}
	if e.repeated(in.r.Method, in.r.URL.Path, v) {
		c.dup("the same Session PATCH was sent again unchanged", ocpischema.RefSessionsPatch, nil)
	}

	key := objectKey(cc, pid, id)
	e.mu.Lock()
	rec := e.store.sessions[key]
	var prev map[string]any
	if rec != nil {
		prev = copyMap(rec.Current)
	}
	e.mu.Unlock()
	if prev == nil {
		// mod_sessions.asciidoc § Push model: "When the CPO creates a Session
		// object they push it to the corresponding eMSP by calling PUT ...
		// Any changes to a Session in the CPO system are sent to the eMSP
		// system by calling PATCH". transport_and_format.asciidoc § PATCH:
		// when a PATCH fails "the client is expected to call the GET method
		// ... If the object doesn't exist, the client should do a PUT."
		c.fail("PATCH of a Session the mock does not have: a Session is created with PUT", refSessionsPush, "", nil)
		e.mu.Lock()
		if rec == nil {
			rec = &SessionRecord{CountryCode: cc, PartyID: pid, ID: id}
			e.store.sessions[key] = rec
			e.store.sessionOrder = append(e.store.sessionOrder, key)
		}
		rec.Updates = append(rec.Updates, Update{Method: http.MethodPatch, At: time.Now(), Body: m, Rejected: true})
		e.mu.Unlock()
		c.commit()
		e.reply(in, http.StatusNotFound, 2000, "unknown session", nil)
		return
	}

	merged := mergeSessionPatch(prev, m)
	// The Session after the PATCH must still be a valid Session.
	c.result(ocpischema.Session.Validate(merged), "(after PATCH)")
	e.checkSessionUpdate(c, prev, merged)

	accept := ownedOK && (!c.broken() || e.opts.AcceptBroken)
	e.mu.Lock()
	rec.Updates = append(rec.Updates, Update{Method: http.MethodPatch, At: time.Now(), Body: m, Rejected: !accept})
	if accept {
		rec.Current = merged
	}
	e.mu.Unlock()
	c.commit()
	switch {
	case !ownedOK:
		e.reply(in, http.StatusNotFound, 2000, "the URL names a party that is not the CPO's", nil)
	case !accept:
		e.reply(in, http.StatusOK, 2001, c.summary(), nil)
	default:
		e.reply(in, http.StatusOK, 1000, "Success", nil)
	}
}

// mergeSessionPatch applies a PATCH: "only the fields/objects that need to
// be updated have to be present", and "When a PATCH request contains the
// charging_periods field ... this SHALL be processed as a request to add all
// the ChargingPeriod objects to the existing Session object. If the request
// charging_periods list is omitted (or contains an empty list), no changes
// SHALL be made".
func mergeSessionPatch(prev, patch map[string]any) map[string]any {
	out := copyMap(prev)
	for k, v := range patch {
		if k == "charging_periods" {
			add, _ := v.([]any)
			old, _ := out[k].([]any)
			if len(add) > 0 {
				out[k] = append(append([]any(nil), old...), add...)
			}
			continue
		}
		out[k] = v
	}
	return out
}

// checkSessionUpdate checks a Session update (next is the full Session after
// it) against the one before (prev, nil for the first).
func (e *EMSP) checkSessionUpdate(c *check, prev, next map[string]any) {
	if prev != nil {
		// "COMPLETED: The session has been finished successfully. No more
		// modifications will be made to the Session object using this state."
		if prev["status"] == "COMPLETED" {
			c.fail("a COMPLETED Session was modified: no more modifications will be made to it", refSessionStatus, "status", next["status"])
		}
		monotonic(c, prev, next, "Session")
	}
	// RESERVATION: "The session is started due to a reservation, charging has
	// not yet started." So no energy and no charging periods yet, and a session
	// that has left it (ACTIVE, COMPLETED) is not a reservation again.
	if next["status"] == "RESERVATION" {
		if kwh, ok := ocpischema.NumberValue(next["kwh"]); ok && kwh != 0 {
			c.fail("a RESERVATION Session has kwh: charging has not yet started", refSessionStatus, "kwh", next["kwh"])
		}
		if periods, _ := next["charging_periods"].([]any); len(periods) > 0 {
			c.fail("a RESERVATION Session has charging periods: charging has not yet started", refSessionStatus, "charging_periods", len(periods))
		}
		if prev != nil && prev["status"] != "RESERVATION" {
			c.fail(fmt.Sprintf("a Session went back to RESERVATION from %v: charging has already started or the session is over", prev["status"]), refSessionStatus, "status", next["status"])
		}
	}
	if next["status"] == "COMPLETED" {
		// kwh: "How many kWh were charged"; ENERGY: "Total amount of energy
		// (dis-)charged during this ChargingPeriod: defined in kWh". When the
		// session is done and its periods carry ENERGY, they add up to kwh.
		periods, _ := next["charging_periods"].([]any)
		if sum, found := ocpischema.SumDimension(periods, "ENERGY"); found {
			if kwh, ok := ocpischema.NumberValue(next["kwh"]); ok && math.Abs(sum-kwh) > 0.001 {
				c.fail(fmt.Sprintf("the ENERGY of the charging periods adds up to %.4f kWh, not the kwh of the COMPLETED Session", sum),
					ocpischema.RefSession+" / "+ocpischema.RefCdrDimensionType, "kwh", next["kwh"])
			}
		}
	}
	e.checkAuthRef(c, next, refAuthRefSession)
}

// monotonic: last_updated is the "Timestamp when this [object] was last
// updated (or created)", so an update does not move it back.
func monotonic(c *check, prev, next map[string]any, what string) {
	before, err1 := ocpischema.ParseDateTime(fmt.Sprint(prev["last_updated"]))
	after, err2 := ocpischema.ParseDateTime(fmt.Sprint(next["last_updated"]))
	if err1 == nil && err2 == nil && after.Before(before) {
		c.fail(fmt.Sprintf("last_updated went back in time from %s: it is when this %s was last updated", prev["last_updated"], what),
			"types.asciidoc § DateTime type / "+refForObject(what), "last_updated", next["last_updated"])
	}
}

func refForObject(what string) string {
	switch what {
	case "Session":
		return ocpischema.RefSession
	case "Token":
		return ocpischema.RefToken
	default:
		return ocpischema.RefEVSE
	}
}

// checkAuthRef: "When the eMSP provided an authorization_reference in
// either: real-time authorization, StartSession or ReserveNow this field
// SHALL contain the same value. When different authorization_reference
// values have been given by the eMSP that are relevant to this Session, the
// last given value SHALL be used here." A value the eMSP never gave is not a
// "Reference to the authorization given by the eMSP".
func (e *EMSP) checkAuthRef(c *check, obj map[string]any, ref string) {
	tok, _ := obj["cdr_token"].(map[string]any)
	uid, _ := tok["uid"].(string)
	loc, _ := obj["location_id"].(string)
	evse, _ := obj["evse_uid"].(string)
	if cl, ok := obj["cdr_location"].(map[string]any); ok {
		loc, _ = cl["id"].(string)
		evse, _ = cl["evse_uid"].(string)
	}
	got, _ := obj["authorization_reference"].(string)
	e.mu.Lock()
	// The values the object may carry: the last reference given for this token
	// and place, skipping those of commands the CPO turned down (a START_SESSION
	// answered EVSE_OCCUPIED starts no session, so its reference is not
	// "relevant to this Session"). A command whose result has not arrived yet
	// may or may not turn out to be one: the reference before it is allowed too.
	var want []authRef
	for i := len(e.store.authRefs) - 1; i >= 0; i-- {
		r := e.store.authRefs[i]
		if !strings.EqualFold(r.tokenUID, uid) || !strings.EqualFold(r.locationID, loc) || (r.evseUID != "" && !strings.EqualFold(r.evseUID, evse)) {
			continue
		}
		if r.refused() {
			continue
		}
		want = append(want, r)
		if !r.pending() {
			break
		}
	}
	e.mu.Unlock()
	switch {
	case len(want) > 0:
		for _, r := range want {
			if got == r.ref {
				return
			}
		}
		c.fail(fmt.Sprintf("authorization_reference SHALL be %q, the last one the eMSP gave (%s)", want[0].ref, want[0].source), ref, "authorization_reference", got)
	case got != "":
		c.fail("authorization_reference is set, but the eMSP gave none for this token at this location", ref, "authorization_reference", got)
	}
}

// ---- CDRs receiver ----

func (e *EMSP) serveCDRPost(in *inbound) {
	v, ok := e.decodeBody(in)
	if !ok {
		return
	}
	c := e.inboundCheck(in)
	m, _ := v.(map[string]any)
	c.result(ocpischema.CDR.Validate(v), "")
	if m == nil {
		c.commit()
		e.reply(in, http.StatusOK, 2001, c.summary(), nil)
		return
	}
	cc, _ := m["country_code"].(string)
	pid, _ := m["party_id"].(string)
	id, _ := m["id"].(string)
	if !e.isCPOParty(cc, pid) {
		c.fail("the CDR's country_code/party_id are not one of the CPO's CredentialsRoles", ocpischema.RefCDR, "", cc+"/"+pid)
	}
	key := objectKey(cc, pid, id)

	e.mu.Lock()
	existing := e.store.cdrs[key]
	e.mu.Unlock()
	if existing != nil {
		// "Because a CDR is for billing purposes, it cannot be changed or
		// replaced once sent to the eMSP." The mock answers as it did the
		// first time, so a CPO that retried after a lost answer stops.
		rule := "a CDR with this id was already POSTed: a CDR cannot be changed or replaced once sent"
		if canonical(existing.Body) != canonical(m) {
			rule = "a different CDR with an id already used was POSTed: a CDR cannot be changed or replaced once sent"
		}
		c.dup(rule, refCDRLifecycle, id)
		c.commit()
		in.w.Header().Set("Location", existing.Location)
		e.reply(in, http.StatusOK, 1000, "Success", nil)
		return
	}

	e.checkCDRAgainstSession(c, m, cc, pid)
	e.checkCredit(c, m, cc, pid)
	e.checkAuthRef(c, m, refAuthRefCDR)

	if c.broken() && !e.opts.AcceptBroken {
		e.mu.Lock()
		e.store.rejectedCDRs = append(e.store.rejectedCDRs, Update{Method: http.MethodPost, At: time.Now(), Body: m, Rejected: true})
		e.mu.Unlock()
		c.commit()
		e.reply(in, http.StatusOK, 2001, c.summary(), nil)
		return
	}
	loc := e.ModuleURL(ModCDRs) + "/" + e.nextID("cdr-")
	path := strings.TrimPrefix(loc, e.BaseURL())
	e.mu.Lock()
	e.store.cdrs[key] = &CDRRecord{CountryCode: cc, PartyID: pid, ID: id, Body: m, Location: loc, At: time.Now()}
	e.store.cdrOrder = append(e.store.cdrOrder, key)
	e.store.cdrByPath[path] = key
	e.mu.Unlock()
	c.commit()
	// mod_cdrs.asciidoc § POST Method § Response Headers: "Location ... URL to
	// the newly created CDR in the eMSP's system".
	in.w.Header().Set("Location", loc)
	e.reply(in, http.StatusCreated, 1000, "Success", nil)
}

func (e *EMSP) serveCDRGet(in *inbound) {
	e.mu.Lock()
	key, ok := e.store.cdrByPath["/"+Version+"/"+ModCDRs+"/"+in.segs[0]]
	var body map[string]any
	if ok {
		body = e.store.cdrs[key].Body
	}
	e.mu.Unlock()
	if body == nil {
		e.reply(in, http.StatusNotFound, 2000, "unknown CDR", nil)
		return
	}
	e.reply(in, http.StatusOK, 1000, "Success", body)
}

// checkCDRAgainstSession: session_id is the "Unique ID of the Session for
// which this CDR is sent. Is only allowed to be omitted when the CPO has not
// implemented the Sessions module or this CDR is the result of a reservation
// that never became a charging session". A CDR describes the same session as
// that Session, so token, location, times, energy, currency, auth_method and
// authorization_reference agree; the field-by-field comparison is the mock's
// reading of that sentence.
func (e *EMSP) checkCDRAgainstSession(c *check, cdr map[string]any, cc, pid string) {
	sid, _ := cdr["session_id"].(string)
	if sid == "" {
		if _, ok := e.CPOEndpoint(ModSessions, ""); ok {
			c.fail("session_id may only be omitted when the CPO has not implemented the Sessions module (or for a reservation that never became a session)", ocpischema.RefCDR, "session_id", nil)
		}
		return
	}
	e.mu.Lock()
	rec := e.store.sessions[objectKey(cc, pid, sid)]
	var s map[string]any
	if rec != nil {
		s = copyMap(rec.Current)
	}
	e.mu.Unlock()
	if s == nil {
		c.note("session_id " + sid + " names a Session the CPO never pushed to the mock")
		return
	}
	ref := ocpischema.RefCDR + " / " + ocpischema.RefSession
	if canonical(s["cdr_token"]) != canonical(cdr["cdr_token"]) {
		c.fail("cdr_token differs from the Session's cdr_token", ref, "cdr_token", cdr["cdr_token"])
	}
	cl, _ := cdr["cdr_location"].(map[string]any)
	for _, f := range [][2]string{{"location_id", "id"}, {"evse_uid", "evse_uid"}, {"connector_id", "connector_id"}} {
		if !strings.EqualFold(fmt.Sprint(s[f[0]]), fmt.Sprint(cl[f[1]])) {
			c.fail(fmt.Sprintf("cdr_location.%s differs from the Session's %s", f[1], f[0]), ref, "cdr_location."+f[1], cl[f[1]])
		}
	}
	for _, f := range []string{"start_date_time", "currency", "auth_method"} {
		if fmt.Sprint(s[f]) != fmt.Sprint(cdr[f]) {
			c.fail(f+" differs from the Session's", ref, f, cdr[f])
		}
	}
	if end, ok := s["end_date_time"]; ok && fmt.Sprint(end) != fmt.Sprint(cdr["end_date_time"]) {
		c.fail("end_date_time differs from the Session's", ref, "end_date_time", cdr["end_date_time"])
	}
	if s["status"] == "COMPLETED" {
		kwh, ok1 := ocpischema.NumberValue(s["kwh"])
		total, ok2 := ocpischema.NumberValue(cdr["total_energy"])
		if ok1 && ok2 && math.Abs(kwh-total) > 0.001 {
			c.fail(fmt.Sprintf("total_energy differs from the COMPLETED Session's kwh %.4f", kwh), ref, "total_energy", cdr["total_energy"])
		}
	}
	if fmt.Sprint(s["authorization_reference"]) != fmt.Sprint(cdr["authorization_reference"]) {
		c.fail("authorization_reference differs from the Session's", ref, "authorization_reference", cdr["authorization_reference"])
	}
}

// checkCredit: a Credit CDR references "the id of the original CDR" and
// "will contain all the data of the original CDR. Only the values in the
// total_cost field SHALL contain the negative amounts of the original CDR."
func (e *EMSP) checkCredit(c *check, cdr map[string]any, cc, pid string) {
	if credit, _ := cdr["credit"].(bool); !credit {
		return
	}
	refID, _ := cdr["credit_reference_id"].(string)
	e.mu.Lock()
	orig := e.store.cdrs[objectKey(cc, pid, refID)]
	e.mu.Unlock()
	if orig == nil {
		c.fail("credit_reference_id names no CDR the mock received", ocpischema.RefCreditCDR, "credit_reference_id", refID)
		return
	}
	skip := map[string]bool{"id": true, "credit": true, "credit_reference_id": true, "total_cost": true, "last_updated": true}
	keys := map[string]bool{}
	for k := range orig.Body {
		keys[k] = true
	}
	for k := range cdr {
		keys[k] = true
	}
	var sorted []string
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		if !skip[k] && canonical(orig.Body[k]) != canonical(cdr[k]) {
			c.fail("a Credit CDR contains all the data of the original CDR; only total_cost is negated", ocpischema.RefCreditCDR, k, cdr[k])
		}
	}
	ob, ot, _ := ocpischema.PriceTotal(mapOf(orig.Body["total_cost"]))
	nb, nt, _ := ocpischema.PriceTotal(mapOf(cdr["total_cost"]))
	if math.Abs(nb+ob) > 1e-6 || math.Abs(nt+ot) > 1e-6 {
		c.fail(fmt.Sprintf("total_cost SHALL hold the negative amounts of the original CDR (%.4f before taxes, %.4f taxes)", -ob, -ot), ocpischema.RefCreditCDR, "total_cost", cdr["total_cost"])
	}
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// ---- Tokens sender ----

// Authorization scripts the answer to a real-time authorization for a token.
type Authorization struct {
	// Allowed is the AllowedType; "" means the mock does not know the token
	// and answers as the spec says for that: HTTP 404, status 2004, no data.
	Allowed string
	// Reference, when set, is the authorization_reference to return.
	Reference string
	// Token is the Token object to return; nil means one the mock builds
	// (or the one it pushed for that uid).
	Token map[string]any
}

// SetAuthorization scripts the real-time authorization answer for a token
// uid (any type). A uid without a script is unknown.
func (e *EMSP) SetAuthorization(uid string, a Authorization) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.auth[strings.ToUpper(uid)] = a
}

// serveAuthorize is mod_tokens.asciidoc § Sender Interface § POST Method.
func (e *EMSP) serveAuthorize(in *inbound) {
	uid := in.segs[0]
	c := e.inboundCheck(in)
	c.result(ocpischema.CheckValue(ocpischema.CiString(36), "{token_uid}", uid), "")
	typ := in.r.URL.Query().Get("type")
	if typ != "" {
		c.result(ocpischema.CheckValue(ocpischema.Enum("TokenType", "mod_tokens.asciidoc § TokenType OpenEnum", "AD_HOC_USER", "APP_USER", "EMAID", "OTHER", "RFID"), "?type", typ), "")
	} else {
		typ = "RFID"
	}
	var locRef map[string]any
	if len(in.body) > 0 {
		v, ok := e.decodeBody(in)
		if !ok {
			c.commit()
			return
		}
		c.result(ocpischema.LocationReferences.Validate(v), "")
		locRef, _ = v.(map[string]any)
	}

	e.mu.Lock()
	a, known := e.auth[strings.ToUpper(uid)]
	pushed := e.store.tokens[objectKey(uid, typ)]
	e.mu.Unlock()
	if !known {
		a = Authorization{}
	}
	e.mu.Lock()
	e.store.authRequests = append(e.store.authRequests, AuthRequest{TokenUID: uid, Type: typ, Location: locRef, Answer: a, At: time.Now()})
	e.mu.Unlock()
	c.commit()

	if a.Allowed == "" {
		// "When the eMSP does not know the Token, the eMSP SHALL respond with
		// an HTTP status code: 404" and "the response SHALL contain the status
		// code: 2004: Unknown Token, and no data field."
		e.reply(in, http.StatusNotFound, 2004, "Unknown Token", nil)
		return
	}
	if locRef == nil {
		// "contains too little information (no LocationReferences provided)
		// ... the eMSP SHALL respond with the OCPI status: 2002"
		e.note(in.call, "real-time authorization without LocationReferences")
		e.reply(in, http.StatusOK, 2002, "no LocationReferences", nil)
		return
	}
	tok := a.Token
	if tok == nil {
		tok = pushed
	}
	if tok == nil {
		tok = e.Token(uid, typ)
	}
	info := map[string]any{"allowed": a.Allowed, "token": tok}
	if a.Allowed == "ALLOWED" {
		// "Only the EVSEs the EV driver is allowed to charge at are returned."
		info["location"] = locRef
	}
	if a.Reference != "" {
		info["authorization_reference"] = a.Reference
		locID, _ := locRef["location_id"].(string)
		e.mu.Lock()
		e.store.authRefs = append(e.store.authRefs, authRef{tokenUID: uid, locationID: locID, ref: a.Reference, source: "real-time authorization", at: time.Now()})
		e.mu.Unlock()
	}
	e.reply(in, http.StatusOK, 1000, "Success", info)
}

// serveTokenList is the Tokens Sender GET, for a CPO that pulls: the tokens
// the mock pushed, paginated.
func (e *EMSP) serveTokenList(in *inbound) {
	c := e.inboundCheck(in)
	q := in.r.URL.Query()
	offset, limit := 0, 100
	var from, to time.Time
	for _, p := range []string{"offset", "limit"} {
		if s := q.Get(p); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 {
				c.fail(p+" must be an int of 0 or more", refPaginatedReq, "?"+p, s)
				continue
			}
			if p == "offset" {
				offset = n
			} else if n > 0 && n < limit {
				limit = n
			}
		}
	}
	for _, p := range []string{"date_from", "date_to"} {
		if s := q.Get(p); s != "" {
			t, err := ocpischema.ParseDateTime(s)
			if err != nil {
				c.fail(p+" is not a DateTime: "+err.Error(), refPaginatedReq, "?"+p, s)
				continue
			}
			if p == "date_from" {
				from = t
			} else {
				to = t
			}
		}
	}
	c.commit()

	e.mu.Lock()
	var all []map[string]any
	for _, t := range e.store.tokens {
		all = append(all, t)
	}
	e.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return fmt.Sprint(all[i]["last_updated"]) < fmt.Sprint(all[j]["last_updated"]) })
	var match []map[string]any
	for _, t := range all {
		at, _ := ocpischema.ParseDateTime(fmt.Sprint(t["last_updated"]))
		if (!from.IsZero() && at.Before(from)) || (!to.IsZero() && !at.Before(to)) {
			continue
		}
		match = append(match, t)
	}
	end := min(offset+limit, len(match))
	page := []map[string]any{}
	if offset < len(match) {
		page = match[offset:end]
	}
	h := in.w.Header()
	h.Set("X-Total-Count", strconv.Itoa(len(match)))
	h.Set("X-Limit", strconv.Itoa(limit))
	if end < len(match) {
		nq := in.r.URL.Query()
		nq.Set("offset", strconv.Itoa(end))
		nq.Set("limit", strconv.Itoa(limit))
		h.Set("Link", fmt.Sprintf(`<%s?%s>; rel="next"`, e.ModuleURL(ModTokens), nq.Encode()))
	}
	e.reply(in, http.StatusOK, 1000, "Success", page)
}

// ---- Locations receiver ----

func (e *EMSP) serveLocationGet(in *inbound) {
	e.mu.Lock()
	loc := e.store.lastBody["LOCATION "+objectKey(in.segs...)]
	e.mu.Unlock()
	if loc == "" {
		e.reply(in, http.StatusNotFound, 2000, "unknown location", nil)
		return
	}
	v, _ := ocpischema.Decode([]byte(loc))
	e.reply(in, http.StatusOK, 1000, "Success", v)
}

// locationObject is the object a Locations receiver URL addresses:
// {country_code}/{party_id}/{location_id}[/{evse_uid}][/{connector_id}].
func locationObject(segs []string) (*ocpischema.Object, string) {
	switch len(segs) {
	case 3:
		return ocpischema.Location, "Location"
	case 4:
		return ocpischema.EVSE, "EVSE"
	default:
		return ocpischema.Connector, "Connector"
	}
}

func (e *EMSP) serveLocationPut(in *inbound) {
	v, ok := e.decodeBody(in)
	if !ok {
		return
	}
	c := e.inboundCheck(in)
	m, _ := v.(map[string]any)
	obj, what := locationObject(in.segs)
	c.result(obj.Validate(v), "")
	owner := m
	if what != "Location" {
		owner = nil
	}
	ownedOK := e.clientOwnedURL(c, owner, in.segs[0], in.segs[1], refLocationsPUT)
	idKey := map[string]string{"Location": "id", "EVSE": "uid", "Connector": "id"}[what]
	if got, ok := m[idKey].(string); ok && !strings.EqualFold(got, in.segs[len(in.segs)-1]) {
		c.fail("the last URL segment differs from the "+idKey+" of the "+what+" pushed", refCOErrors, idKey, got)
	}
	e.storeLocationUpdate(in, c, m, ownedOK)
}

func (e *EMSP) serveLocationPatch(in *inbound) {
	v, ok := e.decodeBody(in)
	if !ok {
		return
	}
	c := e.inboundCheck(in)
	m, _ := v.(map[string]any)
	obj, _ := locationObject(in.segs)
	c.result(obj.ValidatePatch(v, ocpischema.RefLocationsPatch), "")
	ownedOK := e.clientOwnedURL(c, nil, in.segs[0], in.segs[1], ocpischema.RefLocationsPatch)
	e.storeLocationUpdate(in, c, m, ownedOK)
}

func (e *EMSP) storeLocationUpdate(in *inbound, c *check, m map[string]any, ownedOK bool) {
	if e.repeated(in.r.Method, in.r.URL.Path, m) {
		c.dup("the same location "+in.r.Method+" was sent again unchanged", ocpischema.RefLocationsPatch, nil)
	}
	key := objectKey(in.segs...)
	if at, err := ocpischema.ParseDateTime(fmt.Sprint(m["last_updated"])); err == nil {
		e.mu.Lock()
		prev, seen := e.store.locLastUpdated[key]
		if !seen || !at.Before(prev) {
			e.store.locLastUpdated[key] = at
		}
		e.mu.Unlock()
		if seen && at.Before(prev) {
			c.fail(fmt.Sprintf("last_updated went back in time from %s for the same object", formatDateTime(prev)),
				ocpischema.RefEVSE+" / "+ocpischema.RefLocationsPatch, "last_updated", m["last_updated"])
		}
	}
	accept := ownedOK && (!c.broken() || e.opts.AcceptBroken)
	u := LocationUpdate{Method: in.r.Method, CountryCode: in.segs[0], PartyID: in.segs[1], LocationID: in.segs[2], Body: m, At: time.Now()}
	if len(in.segs) > 3 {
		u.EVSEUID = in.segs[3]
	}
	if len(in.segs) > 4 {
		u.ConnectorID = in.segs[4]
	}
	e.mu.Lock()
	if accept {
		e.store.locationUpdates = append(e.store.locationUpdates, u)
		if in.r.Method == http.MethodPut {
			e.store.lastBody["LOCATION "+key] = canonical(m)
		}
	}
	e.mu.Unlock()
	c.commit()
	switch {
	case !ownedOK:
		e.reply(in, http.StatusNotFound, 2000, "the URL names a party that is not the CPO's", nil)
	case !accept:
		e.reply(in, http.StatusOK, 2001, c.summary(), nil)
	default:
		e.reply(in, http.StatusOK, 1000, "Success", nil)
	}
}

// ---- Commands sender (results) ----

func (e *EMSP) serveCommandResult(in *inbound) {
	v, ok := e.decodeBody(in)
	if !ok {
		return
	}
	command, id := in.segs[0], in.segs[1]
	c := e.inboundCheck(in)
	e.mu.Lock()
	rec := e.store.commands[id]
	e.mu.Unlock()
	if rec == nil || rec.Command != command {
		// "The CPO is required to use this URL for the asynchronous response".
		c.fail("CommandResult POSTed to a URL the mock never gave as response_url", refCommandsSender, "", nil)
		c.commit()
		e.reply(in, http.StatusNotFound, 2000, "unknown response_url", nil)
		return
	}
	c.result(ocpischema.CommandResult.Validate(v), "")
	if e.repeated(in.r.Method, in.r.URL.Path, v) {
		c.dup("the same CommandResult was POSTed again to its response_url", refCommandsSender, nil)
	}
	accept := !c.broken() || e.opts.AcceptBroken
	m, _ := v.(map[string]any)
	if accept {
		e.mu.Lock()
		rec.Results = append(rec.Results, m)
		e.mu.Unlock()
	}
	c.commit()
	if !accept {
		e.reply(in, http.StatusOK, 2001, c.summary(), nil)
		return
	}
	e.reply(in, http.StatusOK, 1000, "Success", nil)
}

// Package tokens is the OCPI 2.3.0 Tokens module with cpms as the CPO: the
// Receiver interface (mod_tokens.asciidoc, "Receiver Interface"), through
// which the eMSP pushes the Tokens it wants us to know.
//
//	GET   {tokens}/{country_code}/{party_id}/{token_uid}[?type=]   the Token as stored
//	PUT   {tokens}/{country_code}/{party_id}/{token_uid}[?type=]   create or replace
//	PATCH {tokens}/{country_code}/{party_id}/{token_uid}[?type=]   partial update
//
// Tokens are a Client Owned Object (transport_and_format.asciidoc): the eMSP
// owns them, so its country_code and party_id are in the URL, and must be the
// ones it registered with. Core keeps them (core.Token) and is where a charge
// point's Authorize is answered from; this package is only the HTTP face.
//
// How each answer follows the specification:
//
//   - A body that is not JSON is HTTP 400 with status_code 2001. A body that
//     is JSON but not a valid Token (a missing or mistyped field, a bad enum,
//     a string too long, a URL segment that is not the body's) is HTTP 200
//     with 2001: "If a request is syntactically valid JSON and addresses an
//     existing resource, and comes from a sender that is successfully
//     authenticated and authorized ... an HTTP error status code MUST NOT be
//     returned" (status_codes.asciidoc). A PATCH without last_updated is the
//     spec's own example of 2001.
//   - A URL whose country_code and party_id are not an eMSP role of the
//     registered partner is HTTP 404: the spec allows it "this way blocking
//     client access to objects that do not belong to them"
//     (transport_and_format.asciidoc, "Errors").
//   - GET and PATCH of a Token we do not have are HTTP 404 with 2004
//     (Unknown Token). After a failed PATCH the eMSP is to GET and, if the
//     object is missing, PUT.
//   - PUT answers 201 for a new Token and 200 for a replaced one, and neither
//     has data: "we advise that in cases where the specification does not
//     explicitly specify what to put in the data field ... leave the data
//     field unset".
package tokens

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// Core is the part of core the module reads and writes. *core.Service
// satisfies it.
type Core interface {
	PutToken(t core.Token) (created bool, err error)
	UpdateToken(k core.TokenKey, fn func(core.Token) (core.Token, error)) (core.Token, bool, error)
	Token(k core.TokenKey) (core.Token, bool)
}

// Partner is the registered counterparty. *credentials.Registrar satisfies it.
type Partner interface {
	Registration() *state.OCPIRegistration
}

// Options configure a Receiver.
type Options struct {
	// Config gives our own country code and party id, for the routing
	// headers of the answers.
	Config  *config.Config
	Core    Core
	Partner Partner
	Log     *slog.Logger
}

// Receiver serves the Tokens Receiver interface.
type Receiver struct {
	opts Options
	log  *slog.Logger
}

// New builds a Receiver. Mount it on the server.
func New(opts Options) (*Receiver, error) {
	if opts.Config == nil || opts.Core == nil || opts.Partner == nil {
		return nil, errors.New("tokens: Config, Core and Partner are required")
	}
	r := &Receiver{opts: opts, log: opts.Log}
	if r.log == nil {
		r.log = slog.Default()
	}
	return r, nil
}

// Mount registers the module on s. Like every functional module it needs the
// access registration gives.
func (r *Receiver) Mount(s *ocpi.Server) error {
	const path = "{country_code}/{party_id}/{token_uid}"
	return s.Register(ocpi.Module{
		Identifier: "tokens",
		Role:       ocpi.RoleReceiver,
		Access:     ocpi.AccessModules,
		Routes: []ocpi.Route{
			{Method: http.MethodGet, Path: path, Handler: r.serveGet},
			{Method: http.MethodPut, Path: path, Handler: r.servePut},
			{Method: http.MethodPatch, Path: path, Handler: r.servePatch},
		},
	})
}

// target is what the URL of a request names.
type target struct {
	key core.TokenKey
	// countryCode, partyID, uid and tokenType are as the URL spelled them.
	countryCode, partyID, uid, tokenType string
}

// locate checks the URL of a request: the partner's party, and well-formed
// segments. It has answered when it returns false.
func (r *Receiver) locate(w http.ResponseWriter, req *http.Request) (target, bool) {
	r.routeResponse(w, req)
	t := target{
		countryCode: req.PathValue("country_code"), partyID: req.PathValue("party_id"),
		uid: req.PathValue("token_uid"), tokenType: core.TokenTypeRFID,
	}

	if !r.partnerOwns(t.countryCode, t.partyID) {
		ocpi.WriteError(w, http.StatusNotFound, ocpi.StatusClientError, "no such party: tokens are the registered eMSP's to push")
		return target{}, false
	}
	if q := req.URL.Query(); q.Has("type") {
		t.tokenType = q.Get("type")
	}

	var problems []string
	if !ciString(t.countryCode, 2) {
		problems = append(problems, "country_code must be a CiString(2)")
	}
	if !ciString(t.partyID, 3) {
		problems = append(problems, "party_id must be a CiString(3)")
	}
	if !ciString(t.uid, 36) {
		problems = append(problems, "token_uid must be a CiString(36)")
	}
	if !ciString(t.tokenType, 36) {
		problems = append(problems, "type must be a TokenType")
	}
	if len(problems) > 0 {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, strings.Join(problems, "; "), nil)
		return target{}, false
	}
	t.key = core.NewTokenKey(t.countryCode, t.partyID, t.uid, t.tokenType)
	return t, true
}

// partnerOwns reports whether the party is an eMSP role of the registered
// partner. A partner that registered none owns no tokens.
func (r *Receiver) partnerOwns(countryCode, partyID string) bool {
	reg := r.opts.Partner.Registration()
	if reg == nil {
		return false
	}
	for _, role := range reg.Roles {
		if strings.EqualFold(role.Role, "EMSP") &&
			strings.EqualFold(role.CountryCode, countryCode) && strings.EqualFold(role.PartyID, partyID) {
			return true
		}
	}
	return false
}

// routeResponse sets the four routing headers on the answer
// (transport_and_format.asciidoc, "Message Routing Headers": they apply to
// "any request/response to/from a Functional Module"): it is from us, and to
// whoever the request said it was from, else to the URL's party, which is the
// eMSP.
func (r *Receiver) routeResponse(w http.ResponseWriter, req *http.Request) {
	toCC, toParty := req.Header.Get("OCPI-from-country-code"), req.Header.Get("OCPI-from-party-id")
	if toCC == "" || toParty == "" {
		toCC, toParty = req.PathValue("country_code"), req.PathValue("party_id")
	}
	w.Header().Set("OCPI-from-country-code", r.opts.Config.OCPI.CountryCode)
	w.Header().Set("OCPI-from-party-id", r.opts.Config.OCPI.PartyID)
	w.Header().Set("OCPI-to-country-code", toCC)
	w.Header().Set("OCPI-to-party-id", toParty)
}

func unknownToken(w http.ResponseWriter) {
	ocpi.WriteError(w, http.StatusNotFound, ocpi.StatusUnknownToken, "unknown token")
}

func (r *Receiver) serveGet(w http.ResponseWriter, req *http.Request) {
	t, ok := r.locate(w, req)
	if !ok {
		return
	}
	tok, found := r.opts.Core.Token(t.key)
	if !found {
		unknownToken(w)
		return
	}
	ocpi.WriteOK(w, toWire(tok))
}

func (r *Receiver) servePut(w http.ResponseWriter, req *http.Request) {
	t, ok := r.locate(w, req)
	if !ok {
		return
	}
	fields, ok := readObject(w, req)
	if !ok {
		return
	}
	tok, problems := parse(fields, t)
	if len(problems) > 0 {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, "invalid Token: "+strings.Join(problems, "; "), nil)
		return
	}
	created, err := r.opts.Core.PutToken(tok)
	if err != nil {
		r.fail(w, "PUT", t, err)
		return
	}
	r.log.Debug("token pushed", "method", "PUT", "country_code", t.countryCode, "party_id", t.partyID,
		"uid", t.uid, "type", t.tokenType, "created", created)
	if created {
		ocpi.WriteCreated(w)
		return
	}
	ocpi.WriteStatus(w, ocpi.StatusSuccess, "Success", nil)
}

func (r *Receiver) servePatch(w http.ResponseWriter, req *http.Request) {
	t, ok := r.locate(w, req)
	if !ok {
		return
	}
	patch, ok := readObject(w, req)
	if !ok {
		return
	}
	// "Any request to the PATCH method SHALL contain the last_updated field"
	// (mod_tokens.asciidoc); status code 2001's own example is this one.
	if raw, has := patch["last_updated"]; !has || isNull(raw) {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, "a PATCH must contain last_updated", nil)
		return
	}

	var problems []string
	_, found, err := r.opts.Core.UpdateToken(t.key, func(cur core.Token) (core.Token, error) {
		// Fields not in the PATCH "are considered unchanged": lay it over
		// the stored Token and check the result as a whole Token, which is
		// what must hold afterwards. A null removes an optional field.
		merged := toFields(cur)
		for name, raw := range patch {
			if isNull(raw) {
				delete(merged, name)
			} else {
				merged[name] = raw
			}
		}
		next, p := parse(merged, t)
		if len(p) > 0 {
			problems = p
			return core.Token{}, errInvalid
		}
		return next, nil
	})
	switch {
	case !found:
		unknownToken(w)
	case errors.Is(err, errInvalid):
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, "invalid Token: "+strings.Join(problems, "; "), nil)
	case err != nil:
		r.fail(w, "PATCH", t, err)
	default:
		r.log.Debug("token patched", "country_code", t.countryCode, "party_id", t.partyID,
			"uid", t.uid, "type", t.tokenType)
		ocpi.WriteStatus(w, ocpi.StatusSuccess, "Success", nil)
	}
}

var errInvalid = errors.New("invalid token")

// fail answers a Token that could not be stored. It is a server error in the
// OCPI vocabulary; the HTTP status stays 200 because the request reached the
// OCPI layer.
func (r *Receiver) fail(w http.ResponseWriter, method string, t target, err error) {
	r.log.Error("could not store a token", "method", method, "uid", t.uid, "error", err)
	ocpi.WriteStatus(w, ocpi.StatusServerError, "the token could not be stored", nil)
}

// readObject reads the body as one JSON object. It has answered when it
// returns false.
func readObject(w http.ResponseWriter, req *http.Request) (map[string]json.RawMessage, bool) {
	var raw json.RawMessage
	if !ocpi.DecodeJSON(w, req, &raw) {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, "the body must be a JSON object", nil)
		return nil, false
	}
	return fields, true
}

func isNull(raw json.RawMessage) bool { return string(raw) == "null" }

// wireToken is the Token as it goes out, in the order of the spec's table.
type wireToken struct {
	CountryCode        string        `json:"country_code"`
	PartyID            string        `json:"party_id"`
	UID                string        `json:"uid"`
	Type               string        `json:"type"`
	ContractID         string        `json:"contract_id"`
	VisualNumber       string        `json:"visual_number,omitempty"`
	Issuer             string        `json:"issuer"`
	GroupID            string        `json:"group_id,omitempty"`
	Valid              bool          `json:"valid"`
	Whitelist          string        `json:"whitelist"`
	Language           string        `json:"language,omitempty"`
	DefaultProfileType string        `json:"default_profile_type,omitempty"`
	EnergyContract     *wireContract `json:"energy_contract,omitempty"`
	LastUpdated        string        `json:"last_updated"`
}

type wireContract struct {
	SupplierName string `json:"supplier_name"`
	ContractID   string `json:"contract_id,omitempty"`
}

func toWire(t core.Token) wireToken {
	w := wireToken{
		CountryCode: t.CountryCode, PartyID: t.PartyID, UID: t.UID, Type: t.Type, ContractID: t.ContractID,
		VisualNumber: t.VisualNumber, Issuer: t.Issuer, GroupID: t.GroupID, Valid: t.Valid,
		Whitelist: string(t.Whitelist), Language: t.Language, DefaultProfileType: t.DefaultProfileType,
		LastUpdated: formatLastUpdated(t.LastUpdated),
	}
	if t.EnergyContract != nil {
		w.EnergyContract = &wireContract{SupplierName: t.EnergyContract.SupplierName, ContractID: t.EnergyContract.ContractID}
	}
	return w
}

// formatLastUpdated writes whole seconds when that is all the eMSP gave, and
// milliseconds otherwise, so a Token reads back as it was pushed.
func formatLastUpdated(t time.Time) string {
	if t.Truncate(time.Second).Equal(t) {
		return ocpi.FormatDateTime(t)
	}
	return ocpi.FormatDateTimeMillis(t)
}

// toFields renders a stored Token as the JSON fields a PATCH is laid over.
func toFields(t core.Token) map[string]json.RawMessage {
	b, _ := json.Marshal(toWire(t))
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	return m
}

var (
	whitelistTypes = map[core.WhitelistType]bool{
		core.WhitelistAlways: true, core.WhitelistAllowed: true,
		core.WhitelistAllowedOffline: true, core.WhitelistNever: true,
	}
	profileTypes = map[string]bool{"CHEAP": true, "FAST": true, "GREEN": true, "REGULAR": true}
	// dateTimeRe is OCPI's DateTime: RFC 3339 in UTC with "Z", or with no
	// zone, which means UTC. "+00:00 is not the same as UTC".
	dateTimeRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z?$`)
)

// parse checks fields as a whole Token, whose identity must be what the URL
// named, and returns it, or what is wrong with it, in the order of the
// spec's table. Unknown fields are ignored: OCPI forbids rejecting a message
// for fields it does not document.
func parse(fields map[string]json.RawMessage, t target) (core.Token, []string) {
	var p parser
	tok := core.Token{
		CountryCode:  p.ciString(fields, "country_code", 2, true),
		PartyID:      p.ciString(fields, "party_id", 3, true),
		UID:          p.ciString(fields, "uid", 36, true),
		Type:         p.ciString(fields, "type", 36, true),
		ContractID:   p.ciString(fields, "contract_id", 36, true),
		VisualNumber: p.str(fields, "visual_number", 64, false),
		Issuer:       p.str(fields, "issuer", 64, true),
		GroupID:      p.ciString(fields, "group_id", 36, false),
		Valid:        p.boolean(fields, "valid"),
	}
	tok.Whitelist = core.WhitelistType(p.enum(fields, "whitelist", true, func(v string) bool { return whitelistTypes[core.WhitelistType(v)] }))
	if lang := p.str(fields, "language", 2, false); lang != "" {
		// ISO 639-1: two letters.
		if utf8.RuneCountInString(lang) != 2 || !letters(lang) {
			p.add("language must be an ISO 639-1 code")
		}
		tok.Language = lang
	}
	tok.DefaultProfileType = p.enum(fields, "default_profile_type", false, func(v string) bool { return profileTypes[v] })
	tok.EnergyContract = p.energyContract(fields)
	tok.LastUpdated = p.dateTime(fields, "last_updated")

	// The URL segments must be the Token's own identity (PUT: "This SHALL be
	// the same value as the country_code in the Token object being pushed";
	// transport_and_format: a pushed object whose id differs from the URL's
	// is 2001). CiStrings compare without case.
	for _, c := range []struct{ name, url, body string }{
		{"country_code", t.countryCode, tok.CountryCode}, {"party_id", t.partyID, tok.PartyID},
		{"uid", t.uid, tok.UID},
	} {
		if c.body != "" && !strings.EqualFold(c.url, c.body) {
			p.add(fmt.Sprintf("%s %q differs from the URL's %q", c.name, c.body, c.url))
		}
	}
	// A type is an enumeration, so case sensitive. The URL's default is RFID.
	if tok.Type != "" && tok.Type != t.tokenType {
		p.add(fmt.Sprintf("type %q differs from the URL's %q", tok.Type, t.tokenType))
	}
	if len(p.problems) > 0 {
		return core.Token{}, p.problems
	}
	return tok, nil
}

// parser collects what is wrong with a Token instead of stopping at the first.
type parser struct{ problems []string }

func (p *parser) add(msg string) { p.problems = append(p.problems, msg) }

// get returns the field's raw value, or reports that a required one is
// missing. A null is a missing field.
func (p *parser) get(fields map[string]json.RawMessage, name string, required bool) (json.RawMessage, bool) {
	raw, ok := fields[name]
	if !ok || isNull(raw) {
		if required {
			p.add(name + " is required")
		}
		return nil, false
	}
	return raw, true
}

func (p *parser) text(fields map[string]json.RawMessage, name string, required bool) (string, bool) {
	raw, ok := p.get(fields, name, required)
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		p.add(name + " must be a string")
		return "", false
	}
	return s, true
}

func (p *parser) ciString(fields map[string]json.RawMessage, name string, max int, required bool) string {
	s, ok := p.text(fields, name, required)
	if ok && !ciString(s, max) {
		p.add(fmt.Sprintf("%s must be a printable ASCII CiString(%d)", name, max))
		return ""
	}
	return s
}

func (p *parser) str(fields map[string]json.RawMessage, name string, max int, required bool) string {
	s, ok := p.text(fields, name, required)
	if !ok {
		return ""
	}
	if required && s == "" {
		p.add(name + " must not be empty")
	}
	if utf8.RuneCountInString(s) > max || !printable(s) {
		p.add(fmt.Sprintf("%s must be a printable string(%d)", name, max))
		return ""
	}
	return s
}

func (p *parser) boolean(fields map[string]json.RawMessage, name string) bool {
	raw, ok := p.get(fields, name, true)
	if !ok {
		return false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		p.add(name + " must be a boolean")
	}
	return b
}

func (p *parser) enum(fields map[string]json.RawMessage, name string, required bool, known func(string) bool) string {
	s, ok := p.text(fields, name, required)
	if ok && !known(s) {
		p.add(fmt.Sprintf("%s has the unknown value %q", name, s))
		return ""
	}
	return s
}

func (p *parser) dateTime(fields map[string]json.RawMessage, name string) time.Time {
	s, ok := p.text(fields, name, true)
	if !ok {
		return time.Time{}
	}
	if len(s) > 25 || !dateTimeRe.MatchString(s) {
		p.add(name + " must be an OCPI DateTime: RFC 3339 in UTC, at most 25 characters")
		return time.Time{}
	}
	t, err := ocpi.ParseDateTime(s)
	if err != nil {
		p.add(name + " must be an OCPI DateTime: RFC 3339 in UTC, at most 25 characters")
		return time.Time{}
	}
	return t.UTC()
}

func (p *parser) energyContract(fields map[string]json.RawMessage) *core.EnergyContract {
	raw, ok := p.get(fields, "energy_contract", false)
	if !ok {
		return nil
	}
	var sub map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sub); err != nil || sub == nil {
		p.add("energy_contract must be an object")
		return nil
	}
	var inner parser
	c := &core.EnergyContract{
		SupplierName: inner.str(sub, "supplier_name", 64, true),
		ContractID:   inner.str(sub, "contract_id", 64, false),
	}
	for _, msg := range inner.problems {
		p.add("energy_contract." + msg)
	}
	return c
}

// ciString reports whether s is a non-empty CiString of at most max
// characters: printable ASCII.
func ciString(s string, max int) bool {
	if s == "" || utf8.RuneCountInString(s) > max {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

func printable(s string) bool {
	for _, c := range s {
		if !unicode.IsPrint(c) {
			return false
		}
	}
	return true
}

func letters(s string) bool {
	for _, c := range s {
		if !unicode.IsLetter(c) {
			return false
		}
	}
	return true
}

package core

import (
	"sort"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/state"
)

// OCPI tokens.
//
// The Tokens module's Receiver interface lets the eMSP push its Tokens to us
// (mod_tokens.asciidoc, "Push model"). Core keeps them, as the single source
// of truth, in memory and in state.json, so that a charge point asking to
// authorise an RFID card can be answered from what the eMSP told us, and the
// session it starts can name the token (cdr_token).

// MaxTokens is how many pushed tokens core keeps. An eMSP may have far more
// cards than a station will ever see; beyond the bound the tokens that were
// written longest ago are forgotten (a station that sees one of them is then
// asked about in real time, or refused, as for any unknown card). It keeps
// state.json bounded.
const MaxTokens = 10000

// TokenTypeRFID is the TokenType an OCPP idTag is matched against: an RFID
// Token's uid is "the RFID hidden ID as read by the RFID reader"
// (mod_tokens.asciidoc, Token.uid).
const TokenTypeRFID = "RFID"

// WhitelistType is OCPI's WhitelistType: when the CPO may authorise a token
// without asking the eMSP.
type WhitelistType string

// The WhitelistType values (mod_tokens.asciidoc, "WhitelistType enum").
const (
	// WhitelistAlways: always whitelisted, real-time authorization is not
	// allowed.
	WhitelistAlways WhitelistType = "ALWAYS"
	// WhitelistAllowed: whitelisting and real-time authorization are both
	// allowed; the CPO chooses.
	WhitelistAllowed WhitelistType = "ALLOWED"
	// WhitelistAllowedOffline: real-time authorization normally, whitelist
	// only when the eMSP cannot be reached.
	WhitelistAllowedOffline WhitelistType = "ALLOWED_OFFLINE"
	// WhitelistNever: whitelisting is forbidden, every use is authorised in
	// real time.
	WhitelistNever WhitelistType = "NEVER"
)

// EnergyContract is OCPI's EnergyContract.
type EnergyContract struct {
	SupplierName string
	ContractID   string
}

// Token is an OCPI Token (mod_tokens.asciidoc, "Token Object"). Optional
// string fields are empty when the eMSP gave none.
type Token struct {
	CountryCode        string
	PartyID            string
	UID                string
	Type               string
	ContractID         string
	VisualNumber       string
	Issuer             string
	GroupID            string
	Valid              bool
	Whitelist          WhitelistType
	Language           string
	DefaultProfileType string
	EnergyContract     *EnergyContract
	// LastUpdated is the eMSP's own timestamp for the Token.
	LastUpdated time.Time

	seq uint64
}

// Whitelistable reports whether cpms may accept the token at a station
// without asking the eMSP: it is valid, and its whitelist says so (ALWAYS or
// ALLOWED).
//
// A Token that is not valid is never whitelistable, ALWAYS included. The spec
// says "the validity of a Token has no influence" on *when* authorization by
// the CPO is allowed, and that a token that requires real-time authorization
// gets one although it is invalid; for a whitelisted one it says nothing,
// and invalidating is the eMSP's only way to take a token away ("deleting is
// not possible"), so the stricter reading is that an invalid token does not
// charge from the whitelist.
func (t Token) Whitelistable() bool {
	return t.Valid && (t.Whitelist == WhitelistAlways || t.Whitelist == WhitelistAllowed)
}

// RealTimeAllowed reports whether the CPO may ask the eMSP about the token:
// every whitelist but ALWAYS allows it.
func (t Token) RealTimeAllowed() bool { return t.Whitelist != WhitelistAlways }

// RealTimeRequired reports whether the CPO must ask the eMSP about the token
// each time: NEVER, and ALLOWED_OFFLINE while the eMSP can be reached.
func (t Token) RealTimeRequired() bool {
	return t.Whitelist == WhitelistNever || t.Whitelist == WhitelistAllowedOffline
}

// CdrToken names the token as a session or CDR does.
func (t Token) CdrToken() CdrToken {
	return CdrToken{CountryCode: t.CountryCode, PartyID: t.PartyID, UID: t.UID, Type: t.Type, ContractID: t.ContractID}
}

func (t Token) clone() Token {
	out := t
	if t.EnergyContract != nil {
		e := *t.EnergyContract
		out.EnergyContract = &e
	}
	return out
}

// TokenKey identifies a token: country_code, party_id and uid are CiStrings,
// so they are compared in lower case; the type is an OpenEnum and, like every
// enumeration, case sensitive.
type TokenKey struct {
	CountryCode, PartyID, UID, Type string
}

// NewTokenKey normalises the parts of a token's identity into a key.
func NewTokenKey(countryCode, partyID, uid, tokenType string) TokenKey {
	return TokenKey{
		CountryCode: strings.ToLower(countryCode), PartyID: strings.ToLower(partyID),
		UID: strings.ToLower(uid), Type: tokenType,
	}
}

// Key is the token's identity.
func (t Token) Key() TokenKey { return NewTokenKey(t.CountryCode, t.PartyID, t.UID, t.Type) }

// PutToken stores t, replacing a token with the same key, and reports whether
// it was new. It is what the eMSP's PUT does. The caller has validated t.
func (s *Service) PutToken(t Token) (created bool, err error) {
	s.mu.Lock()
	_, existed := s.tokens[t.Key()]
	s.putTokenLocked(t)
	s.mu.Unlock()
	return !existed, s.persist()
}

// UpdateToken changes the stored token with the given key atomically: fn gets
// a copy of it and returns what to store. It is what the eMSP's PATCH does.
// It reports false, without calling fn, when there is no such token; an error
// from fn leaves the token as it was.
func (s *Service) UpdateToken(k TokenKey, fn func(Token) (Token, error)) (updated Token, found bool, err error) {
	s.mu.Lock()
	cur, ok := s.tokens[k]
	if !ok {
		s.mu.Unlock()
		return Token{}, false, nil
	}
	next, ferr := fn(cur.clone())
	if ferr != nil {
		s.mu.Unlock()
		return Token{}, true, ferr
	}
	s.putTokenLocked(next)
	updated = next.clone()
	s.mu.Unlock()
	return updated, true, s.persist()
}

func (s *Service) putTokenLocked(t Token) {
	t = t.clone()
	s.tokenSeq++
	t.seq = s.tokenSeq
	s.tokens[t.Key()] = &t
	if len(s.tokens) <= MaxTokens {
		return
	}
	all := s.sortedTokensLocked()
	for _, old := range all[:len(all)-MaxTokens] {
		delete(s.tokens, old.Key())
	}
}

func (s *Service) sortedTokensLocked() []*Token {
	all := make([]*Token, 0, len(s.tokens))
	for _, t := range s.tokens {
		all = append(all, t)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].seq < all[j].seq })
	return all
}

// Token returns the stored token with the given key.
func (s *Service) Token(k TokenKey) (Token, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tokens[k]
	if !ok {
		return Token{}, false
	}
	return t.clone(), true
}

// Tokens returns every stored token, the one written longest ago first.
func (s *Service) Tokens() []Token {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := s.sortedTokensLocked()
	out := make([]Token, len(all))
	for i, t := range all {
		out[i] = t.clone()
	}
	return out
}

// RFIDToken is the token the partner pushed for an OCPP idTag, if exactly
// one did. The idTag is the uid of an RFID token and compares
// case-insensitively (OCPP 1.6 §7.15). Two parties' tokens with the same uid
// leave it ambiguous, and then there is none: cpms cannot tell whose card it
// is.
func (s *Service) RFIDToken(idTag string) (Token, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rfidTokenLocked(idTag)
}

func (s *Service) rfidTokenLocked(idTag string) (Token, bool) {
	var found *Token
	for k, t := range s.tokens {
		if k.Type != TokenTypeRFID || k.UID != strings.ToLower(idTag) {
			continue
		}
		if found != nil {
			return Token{}, false
		}
		found = t
	}
	if found == nil {
		return Token{}, false
	}
	return found.clone(), true
}

func tokenToState(t *Token) state.Token {
	d := state.Token{
		CountryCode: t.CountryCode, PartyID: t.PartyID, UID: t.UID, Type: t.Type, ContractID: t.ContractID,
		VisualNumber: t.VisualNumber, Issuer: t.Issuer, GroupID: t.GroupID, Valid: t.Valid,
		Whitelist: string(t.Whitelist), Language: t.Language, DefaultProfileType: t.DefaultProfileType,
		LastUpdated: t.LastUpdated,
	}
	if t.EnergyContract != nil {
		d.EnergyContract = &state.EnergyContract{SupplierName: t.EnergyContract.SupplierName, ContractID: t.EnergyContract.ContractID}
	}
	return d
}

func tokenFromState(d state.Token) Token {
	t := Token{
		CountryCode: d.CountryCode, PartyID: d.PartyID, UID: d.UID, Type: d.Type, ContractID: d.ContractID,
		VisualNumber: d.VisualNumber, Issuer: d.Issuer, GroupID: d.GroupID, Valid: d.Valid,
		Whitelist: WhitelistType(d.Whitelist), Language: d.Language, DefaultProfileType: d.DefaultProfileType,
		LastUpdated: d.LastUpdated,
	}
	if d.EnergyContract != nil {
		t.EnergyContract = &EnergyContract{SupplierName: d.EnergyContract.SupplierName, ContractID: d.EnergyContract.ContractID}
	}
	return t
}

// persistableTokensLocked converts the tokens to the store's DTOs, the one
// written longest ago first, which is the order load restores them in.
func (s *Service) persistableTokensLocked() []state.Token {
	all := s.sortedTokensLocked()
	out := make([]state.Token, len(all))
	for i, t := range all {
		out[i] = tokenToState(t)
	}
	return out
}

// loadTokensLocked restores the tokens of an earlier run, and reports whether
// it dropped any (a file with more than MaxTokens).
func (s *Service) loadTokensLocked(st state.State) (dropped bool) {
	for _, d := range st.Tokens {
		s.putTokenLocked(tokenFromState(d))
	}
	return len(st.Tokens) > len(s.tokens)
}

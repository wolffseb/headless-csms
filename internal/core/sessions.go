package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wolffseb/cli-cpms/internal/config"
)

// OCPI sessions.
//
// Every OCPP transaction has a Session: the OCPI view of it, which the
// Sessions sender pushes to the partner and the Sessions sender interface
// serves. Core keeps them (it is the single source of truth), in memory and
// in state.json, as a history: a session stays after it has completed, up to
// MaxCompletedSessions of them.
//
// The fields follow the Session object of OCPI 2.3.0 (mod_sessions.asciidoc,
// "Session Object"). The rules the record keeps are in the comments below.

// MaxCompletedSessions is how many completed sessions core keeps, besides
// every active one: the newest by last_updated. It bounds state.json, and a
// partner that was away longer than that many sessions cannot fetch the
// older ones. Pruning runs when a session completes and when core loads.
const MaxCompletedSessions = 200

// MaxSessionPeriods bounds the charging periods of one session. A session
// closes a period with every meter reading that carries energy; at one a
// minute that is 33 hours. Beyond the bound the readings are no longer
// recorded (the session's kWh stays where the last period left it), and the
// energy that follows lands in the final period when the session stops, so
// the periods still add up to the kWh.
const MaxSessionPeriods = 2000

// SessionStatus is OCPI's SessionStatus.
type SessionStatus string

// The session statuses cpms uses. OCPI's PENDING and INVALID are never set:
// a charging session's object exists from the OCPP StartTransaction, when the
// charge point has accepted the tag and the session is ACTIVE; cpms has no
// way to declare a session invalid. A reservation made over OCPI is a Session
// of its own from the moment the station accepts it, RESERVATION: it becomes
// ACTIVE when the reservation is redeemed, and COMPLETED when it is not (see
// docs/guides/ocpi-sessions.md).
const (
	SessionActive      SessionStatus = "ACTIVE"
	SessionCompleted   SessionStatus = "COMPLETED"
	SessionReservation SessionStatus = "RESERVATION"
)

// reservationSessionPrefix starts the id of the Session of a reservation. The
// id is the prefix and cpms's own reservation id, which is never reused, so
// the id is unique, and the Session of a reservation can be found from the
// reservation (and the other way round) without keeping a link in state.json.
// The Session keeps this id when the reservation is redeemed: it is the same
// object (mod_sessions.asciidoc, Reservation: "the Session object `status` to:
// `ACTIVE`"), whatever the OCPP transaction id turns out to be.
const reservationSessionPrefix = "RES-"

func reservationSessionID(reservationID int) string {
	return reservationSessionPrefix + strconv.Itoa(reservationID)
}

// reservationOfSession is the id of the reservation whose Session id is id.
func reservationOfSession(id string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, reservationSessionPrefix))
	if err != nil || !strings.HasPrefix(id, reservationSessionPrefix) {
		return 0, false
	}
	return n, true
}

// AuthMethod is OCPI's AuthMethod (mod_cdrs.asciidoc, "AuthMethod enum").
type AuthMethod string

// The authentication methods.
const (
	// AuthCommand: a START_SESSION, or the RESERVE_NOW the session redeems,
	// carried the token.
	AuthCommand AuthMethod = "COMMAND"
	// AuthRequest: the eMSP was asked in real time (Tokens module,
	// real-time authorization) and allowed the token.
	AuthRequest AuthMethod = "AUTH_REQUEST"
	// AuthWhitelist: cpms authorised the token without asking the eMSP.
	AuthWhitelist AuthMethod = "WHITELIST"
)

// CdrToken is OCPI's CdrToken: which eMSP token a session was started with
// (mod_cdrs.asciidoc, "CdrToken class"). All five fields are required.
type CdrToken struct {
	CountryCode string
	PartyID     string
	UID         string
	Type        string
	ContractID  string
}

// Valid reports whether the token has every field OCPI requires, within the
// limits of its types: country_code CiString(2), party_id CiString(3), uid and
// contract_id CiString(36), type a TokenType. A CiString is printable ASCII.
func (t CdrToken) Valid() bool {
	return ociString(t.CountryCode, 2) && ociString(t.PartyID, 3) && ociString(t.UID, 36) &&
		ociString(t.Type, 36) && ociString(t.ContractID, 36)
}

// ociString reports whether s is a non-empty CiString of at most n characters.
func ociString(s string, n int) bool {
	if s == "" || utf8.RuneCountInString(s) > n {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// The CdrDimensionType values a session period carries.
const (
	DimensionEnergy  = "ENERGY"  // kWh in the period
	DimensionPower   = "POWER"   // kW, session only
	DimensionCurrent = "CURRENT" // A, session only
)

// Dimension is OCPI's CdrDimension.
type Dimension struct {
	Type   string
	Volume float64
}

// SessionPeriod is OCPI's ChargingPeriod: from Start until the next period
// starts, or until the session ends.
type SessionPeriod struct {
	Start      time.Time
	Dimensions []Dimension
}

// Energy is the period's ENERGY volume in kWh.
func (p SessionPeriod) Energy() float64 {
	for _, d := range p.Dimensions {
		if d.Type == DimensionEnergy {
			return d.Volume
		}
	}
	return 0
}

// Session is one OCPI session.
type Session struct {
	// ID is the OCPI Session.id, CiString(36): the OCPP transaction id, which
	// cpms hands out and never reuses, unless another session already has it
	// (a transaction id a station chose), when it is prefixed with the charge
	// point id. A session that began as a reservation keeps the id it was
	// given then ("RES-" and the reservation id).
	ID            string
	ChargePointID string
	// TransactionID is empty while the session is only a reservation, and for
	// a reservation that never became a charging session.
	TransactionID string
	EVSEUID       string
	// ConnectorID is the OCPP connector.
	ConnectorID int
	// LocationID and OCPIConnectorID are the Location.id and Connector.id of
	// the EVSE; empty if the EVSE is not in config, which makes the session
	// unshareable.
	LocationID      string
	OCPIConnectorID string
	Currency        string

	// Token is the eMSP token the session was started with, or nil when there
	// is none: a tag cpms knows only from its own config (auth.default_id_tag,
	// auth.id_tags) belongs to no eMSP. OCPI requires a cdr_token, and its
	// fields cannot be made up (#NA is allowed only where the data cannot be
	// had, and does not fit country_code's two characters), so such a session
	// is recorded but not shared.
	Token                  *CdrToken
	AuthMethod             AuthMethod
	AuthorizationReference string

	StartedAt time.Time
	// EndedAt is zero while the session is active.
	EndedAt      time.Time
	MeterStartWh int
	// EnergyWh is the energy of the session so far: the sum of the periods'
	// ENERGY, and kWh() is the same in kWh.
	EnergyWh int
	Status   SessionStatus
	Periods  []SessionPeriod
	// LastUpdated changes with every change of the session, and is strictly
	// greater each time, with millisecond resolution.
	LastUpdated time.Time

	// boundaryAt and boundaryWh are where the next period starts: when the
	// newest reading that closed one was taken, and the session's energy
	// then. They are EndedAt-independent.
	boundaryAt time.Time
	boundaryWh int
	seq        uint64
}

// KWh is the energy of the session in kWh.
func (s Session) KWh() float64 { return whToKWh(s.EnergyWh) }

func whToKWh(wh int) float64 { return float64(wh) / 1000 }

// Active reports whether the session is charging, or can: it has a
// transaction and is not over. A reserved session is not active yet.
func (s Session) Active() bool { return s.Status == SessionActive }

// Open reports whether the session is not over: active, or reserved and
// waiting for the driver.
func (s Session) Open() bool { return s.Status == SessionActive || s.Status == SessionReservation }

// Completed reports whether the session is over.
func (s Session) Completed() bool { return s.Status == SessionCompleted }

// Shareable reports whether the session can be sent to a partner as a valid
// OCPI Session: it has a complete token and a Location and connector. A
// session that is not stays in core's history but is neither pushed nor
// served.
func (s Session) Shareable() bool {
	return s.Token != nil && s.Token.Valid() && s.LocationID != "" && s.OCPIConnectorID != ""
}

func (s Session) clone() Session {
	out := s
	if s.Token != nil {
		t := *s.Token
		out.Token = &t
	}
	out.Periods = make([]SessionPeriod, len(s.Periods))
	for i, p := range s.Periods {
		out.Periods[i] = SessionPeriod{Start: p.Start, Dimensions: append([]Dimension(nil), p.Dimensions...)}
	}
	return out
}

// Authorization is what an eMSP said about a token, kept until the session it
// is for starts. It is how an OCPI command, or a real-time authorization,
// hands a token and its authorization_reference to the session that follows.
type Authorization struct {
	// IDTag is the OCPP idTag the station will use: the token's uid.
	IDTag string
	// Token is the eMSP token. The zero value means the eMSP's answer named
	// none.
	Token CdrToken
	// Method is how the eMSP authorised: AuthCommand for START_SESSION,
	// AuthRequest for real-time authorization.
	Method AuthMethod
	// Reference is the authorization_reference the eMSP gave, if any.
	Reference string
	// EVSEUID, if set, limits the grant to a session started on that EVSE: a
	// remote start is for one connector. Empty matches any.
	EVSEUID string
}

// grant is an Authorization that has not been used yet.
type grant struct {
	Authorization
	until time.Time
}

// TokenResolver names the eMSP token behind an OCPP idTag, for a tag no
// command or authorization vouched for. It is how a store of the tokens the
// eMSP pushed (Tokens module) supplies them: it returns the token and
// whether the eMSP wants real-time authorization for it or cpms may accept it
// from its whitelist (AuthWhitelist). ok is false for a tag it does not know.
type TokenResolver func(idTag string) (token CdrToken, method AuthMethod, ok bool)

// SetTokenResolver sets the TokenResolver; nil removes it. It may be called
// while core runs.
func (s *Service) SetTokenResolver(r TokenResolver) {
	s.mu.Lock()
	s.resolver = r
	s.mu.Unlock()
}

// GrantAuthorization records an eMSP authorization for a token, to be taken
// up by the next session started with its tag (on its EVSE, if it names
// one) within ttl. It also makes the station accept the tag for that long,
// like AuthoriseTag. A START_SESSION is such a grant; so is the answer of a
// real-time authorization. The session that takes it up carries the token,
// the method and the reference.
//
// Matching a remote start to the StartTransaction it causes is by tag and
// EVSE inside the window, because OCPP 1.6 has nothing else to tie them
// with: RemoteStartTransaction names no id the station would echo. A grant is
// used once.
func (s *Service) GrantAuthorization(a Authorization, ttl time.Duration) {
	s.AuthoriseTag(a.IDTag, ttl)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := s.grants[:0]
	for _, g := range s.grants {
		// A new grant for the same tag and EVSE replaces the old one: the
		// last authorization_reference the eMSP gave is the one that counts.
		if g.until.After(now) && (!strings.EqualFold(g.IDTag, a.IDTag) || g.EVSEUID != a.EVSEUID) {
			kept = append(kept, g)
		}
	}
	s.grants = append(kept, &grant{Authorization: a, until: now.Add(ttl)})
}

// RevokeAuthorization drops the grant GrantAuthorization made for tag on
// evseUID, for a command that was then refused before it reached the station:
// its token and authorization_reference must not end up on whatever session
// the tag starts there later. The station still accepts the tag until the
// window of the grant ends, which the eMSP vouched for.
func (s *Service) RevokeAuthorization(tag, evseUID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.grants[:0]
	for _, g := range s.grants {
		if !strings.EqualFold(g.IDTag, tag) || g.EVSEUID != evseUID {
			kept = append(kept, g)
		}
	}
	s.grants = kept
}

// takeGrantLocked finds and uses the grant for a session starting with tag on
// evseUID. A grant for that EVSE wins over one for any EVSE.
func (s *Service) takeGrantLocked(tag, evseUID string) (Authorization, bool) {
	now := s.now()
	best := -1
	for i, g := range s.grants {
		if !g.until.After(now) || !strings.EqualFold(g.IDTag, tag) {
			continue
		}
		if g.EVSEUID != "" && g.EVSEUID != evseUID {
			continue
		}
		if best < 0 || (g.EVSEUID != "" && s.grants[best].EVSEUID == "") ||
			(g.EVSEUID == s.grants[best].EVSEUID && g.until.After(s.grants[best].until)) {
			best = i
		}
	}
	if best < 0 {
		return Authorization{}, false
	}
	a := s.grants[best].Authorization
	s.grants = append(s.grants[:best], s.grants[best+1:]...)
	// The grant was for this one session: the tag is no longer accepted for a
	// start, so the next one asks the partner again (ENG-928). The rest of its
	// window only lets the card stop that session (see AuthorizeTag).
	key := strings.ToLower(tag)
	if end := s.tagGrants[key]; end.After(s.stopTags[key]) {
		s.stopTags[key] = end
	}
	delete(s.tagGrants, key)
	return a, true
}

// sessionIDLocked chooses the id of the session for a transaction. It is the
// transaction id when that is a valid CiString(36) not in use, which holds
// for every 1.6 transaction (cpms numbers them, and never reuses a number).
// Otherwise the charge point id goes in front, and if that is still unusable,
// a hash of both.
func (s *Service) sessionIDLocked(cpID, txID string) string {
	free := func(id string) bool {
		_, taken := s.sessions[id]
		return ociString(id, 36) && !taken
	}
	for _, id := range []string{txID, cpID + "-" + txID} {
		if free(id) {
			return id
		}
	}
	h := sha256.Sum256([]byte(cpID + "\x00" + txID))
	sum := hex.EncodeToString(h[:])
	id := sum[:36]
	for n := 1; !free(id); n++ {
		id = fmt.Sprintf("%s%04d", sum[:32], n)
	}
	return id
}

// nextUpdatedLocked is the last_updated for a change to a session now: the
// clock, in milliseconds, and always later than the session's previous one.
func (s *Service) nextUpdatedLocked(prev time.Time) time.Time {
	t := s.now().UTC().Truncate(time.Millisecond)
	if !t.After(prev) {
		t = prev.Add(time.Millisecond)
	}
	return t
}

// sessionKey indexes sessions by charge point and transaction.
func sessionKey(cpID, txID string) string { return cpID + "\x00" + txID }

// currency is the currency sessions are reported in.
func (s *Service) currency() string {
	if s.cfg != nil && s.cfg.OCPI.Currency != "" {
		return s.cfg.OCPI.Currency
	}
	return config.DefaultCurrency
}

// startSessionLocked opens the session for a transaction that has just
// started. res is the reservation it redeems, if any; late is one cpms had
// already ended that the station redeemed all the same (see
// rememberEndedLocked), whose token and reference the new session takes, as
// if it were res but as a Session of its own.
//
// Which token and authorization_reference it carries, in the order they
// are applied, the later replacing the earlier (OCPI: "the last given value
// SHALL be used", and the last AuthMethod):
//
//  1. the RESERVE_NOW it redeems: its token, its reference, AuthCommand;
//  2. a START_SESSION or real-time authorization (GrantAuthorization) for the
//     tag, on this EVSE, still within its window: its token (if it named
//     one), its reference (if it gave one), its method;
//  3. otherwise, when neither named a token, the token the eMSP pushed for the
//     tag (Tokens module), with AuthWhitelist; and then the TokenResolver.
//
// With no token from any of them the session has none (see Session.Token),
// and its method is AuthWhitelist: cpms let the tag in on its own list.
func (s *Service) startSessionLocked(cp *chargePointState, tx *Transaction, res, late *Reservation) (Session, []Event) {
	// The Session of the reservation this transaction redeems goes on as the
	// same object: "When a reservation results in a charging session for the
	// same Token, the Session object status [is set] to: ACTIVE"
	// (mod_sessions.asciidoc, Reservation). It keeps its id, and its start
	// moves to when it became ACTIVE ("The timestamp when the session became
	// ACTIVE in the Charge Point", start_date_time).
	var se *Session
	if res != nil {
		if rs, ok := s.sessions[reservationSessionID(res.ID)]; ok && rs.Status == SessionReservation {
			se = rs
			se.TransactionID, se.EVSEUID, se.ConnectorID = tx.ID, tx.EVSEUID, tx.ConnectorID
			// The station's time of the start. A station whose clock is behind
			// cpms's, or that stamps whole seconds, can put it before the
			// reservation, which cpms stamped with its own clock; the session
			// does not start before it began, so the start does not go back.
			start := tx.StartedAt
			if start.Before(se.StartedAt) {
				start = se.StartedAt
			}
			se.StartedAt, se.MeterStartWh, se.boundaryAt = start, tx.MeterStart, start
			se.Status = SessionActive
			se.AuthMethod = AuthWhitelist
			if se.Token == nil && res.Token != nil {
				t := *res.Token
				se.Token = &t
			}
		}
	}
	reserved := se != nil
	if !reserved {
		se = &Session{
			ChargePointID: cp.id, TransactionID: tx.ID, EVSEUID: tx.EVSEUID, ConnectorID: tx.ConnectorID,
			Currency:     s.currency(),
			StartedAt:    tx.StartedAt,
			MeterStartWh: tx.MeterStart,
			Status:       SessionActive,
			AuthMethod:   AuthWhitelist,
			boundaryAt:   tx.StartedAt,
			seq:          s.sessionSeq + 1,
		}
		s.sessionSeq++
		if s.cfg != nil {
			if e, ok := s.cfg.EVSEByUID(tx.EVSEUID); ok && len(e.Connectors) > 0 {
				se.LocationID, se.OCPIConnectorID = s.cfg.Location.ID, e.Connectors[0].ID
			}
		}
	}

	if res == nil {
		res = late
	}
	if res != nil && res.Token != nil {
		t := *res.Token
		se.Token, se.AuthMethod, se.AuthorizationReference = &t, AuthCommand, res.AuthorizationReference
	}
	if a, ok := s.takeGrantLocked(tx.IDTag, tx.EVSEUID); ok {
		if a.Token != (CdrToken{}) {
			t := a.Token
			se.Token = &t
		}
		if a.Reference != "" {
			se.AuthorizationReference = a.Reference
		}
		se.AuthMethod = a.Method
	}
	if se.Token == nil {
		// A token the eMSP pushed: the session started on its whitelist, or
		// on a tag cpms accepted for another reason that happens to be one
		// of the eMSP's cards. Either way cpms asked nobody.
		// The method stays what it is: WHITELIST by default, or what the
		// authorization that named no token said (AUTH_REQUEST).
		if t, ok := s.rfidTokenLocked(tx.IDTag); ok {
			c := t.CdrToken()
			se.Token = &c
		}
	}
	if se.Token == nil && s.resolver != nil {
		if t, method, ok := s.resolver(tx.IDTag); ok {
			se.Token, se.AuthMethod = &t, method
		}
	}

	// A transaction id that had a session (a station reusing an id) keeps
	// that session's id and moves its last_updated on; so does the session of
	// the reservation this transaction redeems.
	prev := time.Time{}
	switch id, ok := s.sessionByTx[sessionKey(cp.id, tx.ID)]; {
	case reserved:
		prev = se.LastUpdated
	case ok:
		se.ID = id
		prev = s.sessions[id].LastUpdated
	default:
		se.ID = s.sessionIDLocked(cp.id, tx.ID)
	}
	se.LastUpdated = s.nextUpdatedLocked(prev)
	s.sessions[se.ID] = se
	s.sessionByTx[sessionKey(cp.id, tx.ID)] = se.ID
	return se.clone(), []Event{s.sessionEvent(se)}
}

// openReservationSessionLocked makes the Session of a reservation the station
// has accepted: "A successful reservation will result in a new `Session`
// object being created by the CPO" (mod_commands.asciidoc, ReserveNow object),
// and "When a EV driver makes a Reservation for a Charge Point/EVSE, the
// Sender SHALL create a new Session object" (mod_sessions.asciidoc,
// Reservation), with the status RESERVATION: the specification's text says
// "RESERVED", which is no value of the SessionStatus enum.
//
// Only a reservation that carries an eMSP token has one, because that is what
// OCPI's cdr_token needs and cannot be made up: a reservation made at the
// terminal or with `cpms reserve` has none, as a session of such a tag has
// none. The same reservation accepted again (the eMSP replaced it with the same
// reservation_id) is the same Session, updated if its token or reference
// changed. It returns the events to publish.
//
// The Session has no transaction yet, kwh 0 and no charging periods: "charging
// has not yet started" (SessionStatus enum, RESERVATION). Its start_date_time is
// when it was created, as for a PENDING session ("SHALL be set to the time the
// Session was created at the Charge Point").
func (s *Service) openReservationSessionLocked(r *reservation) []Event {
	if r.Token == nil || !r.Token.Valid() || s.cfg == nil {
		return nil
	}
	e, ok := s.cfg.EVSEByUID(r.EVSEUID)
	if !ok || len(e.Connectors) == 0 {
		return nil
	}
	token := *r.Token
	id := reservationSessionID(r.ID)
	if se, ok := s.sessions[id]; ok {
		if se.Status != SessionReservation {
			return nil
		}
		// The reservation was replaced: the same Session, with what the new
		// request says.
		if se.Token != nil && *se.Token == token && se.AuthorizationReference == r.AuthorizationReference {
			return nil
		}
		se.Token, se.AuthorizationReference = &token, r.AuthorizationReference
		se.LastUpdated = s.nextUpdatedLocked(se.LastUpdated)
		return []Event{s.sessionEvent(se)}
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	s.sessionSeq++
	se := &Session{
		ID: id, ChargePointID: r.ChargePointID, EVSEUID: r.EVSEUID, ConnectorID: r.ConnectorID,
		LocationID: s.cfg.Location.ID, OCPIConnectorID: e.Connectors[0].ID, Currency: s.currency(),
		Token: &token, AuthMethod: AuthCommand, AuthorizationReference: r.AuthorizationReference,
		StartedAt: now, boundaryAt: now, Status: SessionReservation, seq: s.sessionSeq,
	}
	se.LastUpdated = s.nextUpdatedLocked(time.Time{})
	s.sessions[id] = se
	return []Event{s.sessionEvent(se)}
}

// endReservationSessionLocked completes the Session of a reservation that
// ended without a charging session: "When a reservation does not result in a
// charging session, the Session object `status` SHALL be set to: `COMPLETED`"
// (mod_sessions.asciidoc, Reservation). It is not given a CDR: "A CDR might be
// created even if no energy was transferred", "An unused Reservation ... MAY
// result in cost being made, thus also a CDR", and cpms's static tariff prices
// no reservation. A reservation consumed by a transaction is not ended here:
// its Session goes on as the charging session.
func (s *Service) endReservationSessionLocked(r *reservation, reason string) []Event {
	if reason == ReservationConsumed {
		return nil
	}
	se, ok := s.sessions[reservationSessionID(r.ID)]
	if !ok || se.Status != SessionReservation {
		return nil
	}
	at := s.now().UTC().Truncate(time.Millisecond)
	if reason == ReservationExpired && r.ExpiresAt.Before(at) {
		// The timer can fire late; the reservation ended when it said.
		at = r.ExpiresAt.UTC().Truncate(time.Millisecond)
	}
	return s.completeReservationSessionLocked(se, at)
}

func (s *Service) completeReservationSessionLocked(se *Session, at time.Time) []Event {
	se.EndedAt = at
	if se.EndedAt.Before(se.StartedAt) {
		se.EndedAt = se.StartedAt
	}
	se.Status = SessionCompleted
	se.LastUpdated = s.nextUpdatedLocked(se.LastUpdated)
	events := []Event{s.sessionEvent(se)}
	s.pruneSessionsLocked()
	return events
}

func (s *Service) sessionEvent(se *Session) Event {
	return Event{
		Kind: EventSessionUpdated, At: se.LastUpdated, ChargePointID: se.ChargePointID,
		EVSEUID: se.EVSEUID, TransactionID: se.TransactionID, SessionID: se.ID, Detail: string(se.Status),
	}
}

// recordSessionReadingLocked closes a period of the session with a meter
// reading, if the reading carries energy and is later than the last one. It
// returns the events to publish.
//
// The register is in Wh, cumulative since the meter was made, so the
// session's energy is the register minus the meter at its start. A reading
// below the session's energy so far (a register that was reset) or at or
// before the last period boundary is ignored, so that energy never goes down
// and periods never overlap.
func (s *Service) recordSessionReadingLocked(se *Session, r MeterReading) []Event {
	if !se.Active() || r.EnergyWh == nil || len(se.Periods) >= MaxSessionPeriods {
		return nil
	}
	wh := *r.EnergyWh - se.MeterStartWh
	if wh < se.boundaryWh || !r.At.After(se.boundaryAt) {
		return nil
	}
	dims := []Dimension{{Type: DimensionEnergy, Volume: whToKWh(wh - se.boundaryWh)}}
	// POWER and CURRENT are what the reading says; OCPI defines them as
	// averages over the period, which a sample taken at its end approximates.
	if r.PowerW != nil {
		dims = append(dims, Dimension{Type: DimensionPower, Volume: round3(*r.PowerW / 1000)})
	}
	if r.CurrentA != nil {
		dims = append(dims, Dimension{Type: DimensionCurrent, Volume: round3(*r.CurrentA)})
	}
	se.Periods = append(se.Periods, SessionPeriod{Start: se.boundaryAt, Dimensions: dims})
	se.boundaryAt, se.boundaryWh = r.At, wh
	se.EnergyWh = wh
	se.LastUpdated = s.nextUpdatedLocked(se.LastUpdated)
	return []Event{s.sessionEvent(se)}
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// completeSessionLocked ends the session of a transaction that has stopped.
//
// meterStopWh is the station's final register reading, or -1 when there is
// none (a transaction core ended because another started on its connector:
// no reading closed it). The final period carries what is left between the
// last boundary and the final reading, so the periods add up to the kWh; a
// session with no period at all gets one, as a CDR needs at least one. A
// final reading below the energy already reported is a register that went
// backwards: it is not believed, and the session ends with the energy it had.
func (s *Service) completeSessionLocked(cpID string, tx *Transaction, meterStopWh int, at time.Time) []Event {
	id, ok := s.sessionByTx[sessionKey(cpID, tx.ID)]
	if !ok {
		return nil
	}
	se := s.sessions[id]
	if !se.Active() {
		return nil
	}
	wh := se.boundaryWh
	if meterStopWh >= 0 {
		if final := meterStopWh - se.MeterStartWh; final >= wh {
			wh = final
		} else {
			s.log.Warn("the station's final meter reading is below the session's energy so far; keeping the latter",
				"charge_point", cpID, "transaction_id", tx.ID, "meter_stop", meterStopWh, "reported_wh", wh)
		}
	}
	if wh > se.boundaryWh || len(se.Periods) == 0 {
		se.Periods = append(se.Periods, SessionPeriod{
			Start:      se.boundaryAt,
			Dimensions: []Dimension{{Type: DimensionEnergy, Volume: whToKWh(wh - se.boundaryWh)}},
		})
		se.boundaryWh = wh
	}
	se.EnergyWh = wh
	se.EndedAt = at
	if se.EndedAt.Before(se.StartedAt) {
		se.EndedAt = se.StartedAt
	}
	se.Status = SessionCompleted
	se.LastUpdated = s.nextUpdatedLocked(se.LastUpdated)
	events := []Event{s.sessionEvent(se)}
	// The CDR is sealed with the session, under the same lock: there is no
	// moment at which a session is complete and its CDR does not exist.
	events = append(events, s.sealCDRLocked(se)...)
	s.pruneSessionsLocked()
	return events
}

// pruneSessionsLocked drops the oldest completed sessions beyond
// MaxCompletedSessions.
func (s *Service) pruneSessionsLocked() {
	var done []*Session
	for _, se := range s.sessions {
		if se.Completed() {
			done = append(done, se)
		}
	}
	if len(done) <= MaxCompletedSessions {
		return
	}
	sort.Slice(done, func(i, j int) bool { return done[i].LastUpdated.Before(done[j].LastUpdated) })
	for _, se := range done[:len(done)-MaxCompletedSessions] {
		delete(s.sessions, se.ID)
		if se.TransactionID != "" {
			delete(s.sessionByTx, sessionKey(se.ChargePointID, se.TransactionID))
		}
	}
}

// activeSessionOnLocked finds the running session on an EVSE for a meter
// reading: the one of txID if the station named it, else the only one
// running there.
func (s *Service) activeSessionOnLocked(cpID, evseUID, txID string) *Session {
	if txID != "" {
		if id, ok := s.sessionByTx[sessionKey(cpID, txID)]; ok {
			if se := s.sessions[id]; se.Active() && se.EVSEUID == evseUID {
				return se
			}
		}
		return nil
	}
	var found *Session
	for _, se := range s.sessions {
		if se.Active() && se.ChargePointID == cpID && se.EVSEUID == evseUID {
			if found != nil {
				return nil
			}
			found = se
		}
	}
	return found
}

// Sessions returns every session core holds, oldest change first: by
// LastUpdated, then by when the session began. The caller gets copies.
func (s *Service) Sessions() []Session {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]Session, 0, len(s.sessions))
	for _, se := range s.sessions {
		out = append(out, se.clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastUpdated.Equal(out[j].LastUpdated) {
			return out[i].LastUpdated.Before(out[j].LastUpdated)
		}
		return out[i].seq < out[j].seq
	})
	return out
}

// Session returns one session by its OCPI id, which OCPI compares
// case-insensitively (it is a CiString).
func (s *Service) Session(id string) (Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if se, ok := s.sessions[id]; ok {
		return se.clone(), true
	}
	for k, se := range s.sessions {
		if strings.EqualFold(k, id) {
			return se.clone(), true
		}
	}
	return Session{}, false
}

// SessionOfTransaction returns the session of an OCPP transaction. Its id is
// the transaction's for a session that started with it, and the one of the
// reservation it redeemed for one that began as a reservation.
func (s *Service) SessionOfTransaction(cpID, txID string) (Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if id, ok := s.sessionByTx[sessionKey(cpID, txID)]; ok {
		return s.sessions[id].clone(), true
	}
	return Session{}, false
}

package core

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
)

// Real-time authorization.
//
// When a station asks about a card nobody here vouches for (Authorize, or a
// StartTransaction for an unknown tag), cpms asks the partner: the Tokens
// module's "POST tokens/{uid}/authorize" (mod_tokens.asciidoc, "Real-time
// authorization"). ALLOWED lets the card in, and anything else keeps it out.
// The HTTP is not here: a RealTimeAuthorizer, set by the OCPI side, makes the
// call, and AuthorizeTag decides what the station is told.

// RealTimeGrantWindow is how long an ALLOWED answer holds: the StartTransaction
// that follows the Authorize within it is let through without asking the
// partner again, and carries the token and authorization_reference the answer
// gave. The Authorize answer's expiryDate is the end of it, so the station's
// Authorization Cache does not keep the card for longer.
const RealTimeGrantWindow = 2 * time.Minute

// ErrRealTimeUnavailable is what a RealTimeAuthorizer returns when there is
// nobody to ask: no partner registered, or no tokens SENDER endpoint in its
// version details. The card is then treated as unknown.
var ErrRealTimeUnavailable = errors.New("no real-time authorization is available")

// ErrRealTimeOffline is what a RealTimeAuthorizer returns when the partner
// could not be asked: it did not answer, in time or at all, or it answered
// with a server error. That is what ALLOWED_OFFLINE is about
// (mod_tokens.asciidoc: "when the CPO cannot get a response from the eMSP").
// An answer that says no, or is not understood, is not this.
var ErrRealTimeOffline = errors.New("the partner could not be reached")

// RealTimeRequest is what is asked of the partner: whether a card may be used
// here (mod_tokens.asciidoc: LocationReferences).
type RealTimeRequest struct {
	// IDTag is the OCPP idTag, which is the uid of an RFID token.
	IDTag string
	// LocationID is our Location.id.
	LocationID string
	// EVSEUIDs are the EVSEs the card is for: the one the station named
	// (StartTransaction), or, for an Authorize, which names no connector, all
	// of the station's.
	EVSEUIDs []string
}

// RealTimeAnswer is the partner's AuthorizationInfo, as far as cpms uses it.
type RealTimeAnswer struct {
	// Allowed is whether the partner said ALLOWED for this location. The
	// authorizer has already held the answer's `location` against the
	// request.
	Allowed bool
	// Status is the AllowedType the partner gave, for the log.
	Status string
	// Token is the answer's Token, which the session names as cdr_token. It
	// is the zero value when the answer had none, or an incomplete one.
	Token CdrToken
	// Reference is the authorization_reference, "" if none was given.
	Reference string
}

// RealTimeAuthorizer asks the partner. It must honour ctx, whose deadline
// is what keeps the station from waiting. It returns ErrRealTimeUnavailable
// or ErrRealTimeOffline (wrapped is fine) for the cases they name; any other
// error means an answer that could not be used.
type RealTimeAuthorizer func(ctx context.Context, req RealTimeRequest) (RealTimeAnswer, error)

// SetRealTimeAuthorizer sets how the partner is asked; nil removes it, and
// cards nobody vouches for are then refused. It may be called while core runs.
func (s *Service) SetRealTimeAuthorizer(a RealTimeAuthorizer) {
	s.mu.Lock()
	s.realTime = a
	s.mu.Unlock()
}

// AuthorizeTag decides what to tell a charge point that asks about tag, and
// until when cpms vouches for it (see TagAuthorisation for what that end is).
// connectorID is the connector a StartTransaction names, or 0 for an
// Authorize, which names none.
//
// In order:
//
//  1. a tag cpms knows (TagAuthorisation: configured, reserved, a
//     START_SESSION's, a whitelisted pushed token, or one the partner just
//     allowed): accepted, and nobody is asked;
//  2. a pushed token whose whitelist is ALWAYS: refused. It was not
//     accepted above, so it is not valid, and the spec does not allow
//     real-time authorization for it ("realtime authorization is not
//     possible/allowed");
//  3. everything else is asked about in real time. ALLOWED accepts, and the
//     answer's token and reference go to the session that follows. Anything
//     else, an unknown token, an error, a timeout, an unreachable partner,
//     refuses. "Never Accepted on doubt" has one exception, which the spec
//     makes: a valid token with whitelist ALLOWED_OFFLINE is accepted when
//     the partner cannot be reached.
//
// The partner is asked with no lock held, for at most ocpi.authorize_timeout.
func (s *Service) AuthorizeTag(ctx context.Context, cpID string, connectorID int, tag string) (ok bool, until time.Time) {
	if ok, until = s.TagAuthorisation(tag); ok {
		return ok, until
	}
	// The card held against the reader to stop the session it started:
	// accepted, but only until now, so the station's cache cannot start another.
	if connectorID == 0 && s.stopsASession(tag) {
		return true, s.now()
	}

	s.mu.RLock()
	authorizer := s.realTime
	pushed, isPushed := s.rfidTokenLocked(tag)
	s.mu.RUnlock()
	if authorizer == nil || s.cfg == nil || !ociString(tag, 36) {
		return false, time.Time{}
	}
	if isPushed && !pushed.RealTimeAllowed() {
		return false, time.Time{}
	}

	req := RealTimeRequest{IDTag: tag, LocationID: s.cfg.Location.ID}
	evseUID := ""
	if connectorID > 0 {
		evseUID = s.evseUID(cpID, connectorID)
		if _, configured := s.cfg.EVSEByUID(evseUID); configured {
			req.EVSEUIDs = []string{evseUID}
		} else {
			evseUID = ""
		}
	} else {
		for _, e := range s.cfg.EVSEsOf(cpID) {
			req.EVSEUIDs = append(req.EVSEUIDs, e.UID)
		}
	}

	timeout := config.DefaultAuthorizeTimeout
	if d := s.cfg.OCPI.AuthorizeTimeout.Duration(); d > 0 {
		timeout = d
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ans, err := authorizer(ctx, req)

	switch {
	case err == nil && ans.Allowed:
		token := ans.Token
		if !token.Valid() {
			token = CdrToken{}
		}
		s.GrantAuthorization(Authorization{
			IDTag: tag, Token: token, Method: AuthRequest, Reference: ans.Reference, EVSEUID: evseUID,
		}, RealTimeGrantWindow)
		s.log.Info("the partner allowed a card", "charge_point", cpID, "id_tag", tag)
		return s.TagAuthorisation(tag)

	case err == nil:
		s.log.Warn("the partner did not allow a card", "charge_point", cpID, "id_tag", tag, "allowed", ans.Status)

	case errors.Is(err, ErrRealTimeUnavailable):
		s.log.Warn("refusing an unknown id tag: there is no partner to authorize it", "charge_point", cpID, "id_tag", tag)

	case errors.Is(err, ErrRealTimeOffline) && isPushed && pushed.Valid && pushed.Whitelist == WhitelistAllowedOffline:
		// mod_tokens.asciidoc, ALLOWED_OFFLINE: "when the CPO cannot get a
		// response from the eMSP ..., the CPO shall allow this Token to be
		// used". cpms asked, so this is not auth_method AUTH_REQUEST: nobody
		// answered.
		s.GrantAuthorization(Authorization{
			IDTag: tag, Token: pushed.CdrToken(), Method: AuthWhitelist, EVSEUID: evseUID,
		}, RealTimeGrantWindow)
		s.log.Warn("the partner could not be reached; accepting a card whose whitelist is ALLOWED_OFFLINE",
			"charge_point", cpID, "id_tag", tag, "error", err)
		return s.TagAuthorisation(tag)

	default:
		s.log.Warn("refusing a card: the partner's answer could not be used", "charge_point", cpID, "id_tag", tag, "error", err)
	}
	return false, time.Time{}
}

// refusedKeep is how many refused transactions a charge point keeps.
const refusedKeep = 100

// RefuseTransaction records a transaction the station started with a tag cpms
// refused. OCPP 1.6 has the CSMS give the station a transaction id whatever
// the answer says, and a station with StopTransactionOnInvalidId ends the
// transaction with a StopTransaction that names it (section 3.5.4); a station
// that was offline starts and stops it and tells us afterwards. The record
// lets that StopTransaction be matched. It is closed from the start, runs
// nothing, and has no OCPI Session or CDR: there was no charging.
func (s *Service) RefuseTransaction(cpID string, t TransactionStart) {
	if t.At.IsZero() {
		t.At = s.now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.ensure(cpID)
	s.txSeq++
	cp.transactions[t.ID] = &Transaction{
		ID: t.ID, EVSEUID: s.evseUID(cpID, t.ConnectorID), ConnectorID: t.ConnectorID,
		IDTag: t.IDTag, MeterStart: t.MeterStart, StartedAt: t.At, StoppedAt: t.At,
		Reason: "Refused", Refused: true, seq: s.txSeq,
	}
	cp.lastSeen = s.now()

	var refused []*Transaction
	for _, tx := range cp.transactions {
		if tx.Refused {
			refused = append(refused, tx)
		}
	}
	if len(refused) > refusedKeep {
		oldest := refused[0]
		for _, tx := range refused[1:] {
			if tx.seq < oldest.seq {
				oldest = tx
			}
		}
		delete(cp.transactions, oldest.ID)
	}
}

// stopsASession reports whether tag started a session with a grant whose
// window has not ended.
func (s *Service) stopsASession(tag string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stopTags[strings.ToLower(tag)].After(s.now())
}

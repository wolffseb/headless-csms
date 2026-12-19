package core

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
)

// OCPI CDRs.
//
// When a session completes, core seals a CDR from it: the record the CDR
// sender POSTs to the partner (mod_cdrs.asciidoc). Core keeps them as it keeps
// sessions, in memory and in state.json, as a history, because a CDR must be
// re-sendable, creditable, and served to a partner that pulls them. A CDR
// "cannot be changed or replaced once sent": nothing here edits one after it
// is built. Only its send state moves.

// MaxSettledCDRs is how many CDRs core keeps whose send is over (accepted by
// the partner, or rejected for good), the newest by last_updated. A CDR that
// is still being sent is never dropped: it is a bill nobody has.
const MaxSettledCDRs = 1000

// CDRSendState is where the delivery of a CDR to the partner stands.
type CDRSendState string

// The send states.
const (
	// CDRPending: not accepted yet, and cpms keeps sending it.
	CDRPending CDRSendState = "pending"
	// CDRAccepted: the partner answered with success.
	CDRAccepted CDRSendState = "accepted"
	// CDRRejected: the partner refused it with a client error (OCPI 2xxx).
	// The same bytes would be refused again, so cpms stopped. It stays until
	// an operator resends it.
	CDRRejected CDRSendState = "rejected"
)

// CDRSend is the send state of a CDR. It is the only part of a CDR that
// changes.
type CDRSend struct {
	State CDRSendState
	// Attempts counts the requests made since the CDR was queued (when it
	// was built, or resent).
	Attempts      int
	LastAttemptAt time.Time
	// LastError is why the last attempt did not succeed.
	LastError string
	// Unconfirmed is set when an attempt ended without a verdict (it timed
	// out, the connection dropped, the answer was not an OCPI answer, or the
	// partner failed on its side): the partner may hold the CDR although cpms
	// was never told. It stays until the partner accepts the CDR, and it is
	// why a later refusal is not trusted as "the partner never had it".
	Unconfirmed bool
	AcceptedAt  time.Time
	// Location is the URL of the CDR in the partner's system, from the
	// Location header of the accepted POST. Empty if it sent none.
	Location string
}

// CDRLocation is OCPI's CdrLocation (mod_cdrs.asciidoc, "CdrLocation class"):
// the part of the Location the CDR needs, as it was at the start of the
// session.
type CDRLocation struct {
	ID         string
	Name       string
	Address    string
	City       string
	PostalCode string
	// Country is ISO 3166-1 alpha-3.
	Country   string
	Latitude  string
	Longitude string
	EVSEUID   string
	EVSEID    string
	// ConnectorID, ConnectorStandard, ConnectorFormat and ConnectorPowerType
	// are those of the connector the session used.
	ConnectorID        string
	ConnectorStandard  string
	ConnectorFormat    string
	ConnectorPowerType string
}

// CDRPeriod is a ChargingPeriod of a CDR, with only the dimensions a CDR may
// carry (mod_cdrs.asciidoc, CdrDimensionType: POWER and CURRENT are "Session
// Only"). The tariff is the CDR's.
type CDRPeriod struct {
	Start time.Time
	// EnergyWh is the ENERGY dimension, in Wh.
	EnergyWh int
	// TimeE4 is the TIME dimension, in hours in ten-thousandths. It is only
	// carried when the tariff prices time.
	TimeE4 int64
}

// CDR is one OCPI Charge Detail Record.
type CDR struct {
	// ID is CDR.id, a CiString(39): the session's id, unless a CDR has that
	// already, and the original's with "-C" for a credit CDR.
	ID                     string
	SessionID              string
	CountryCode, PartyID   string
	StartedAt, EndedAt     time.Time
	Token                  CdrToken
	AuthMethod             AuthMethod
	AuthorizationReference string
	Location               CDRLocation
	Currency               string
	Tariff                 CDRTariff
	Periods                []CDRPeriod

	// The totals, as Cost computes them. TotalEnergyWh is total_energy in
	// Wh, TotalTimeE4 total_time in hours in ten-thousandths. The component
	// costs are nil when the tariff has no such component.
	TotalCost      Price
	TotalEnergyWh  int
	TotalEnergy    *Price
	TotalTimeE4    int64
	TotalTime      *Price
	TotalFixedCost *Price

	// Credit and CreditReferenceID make it a Credit CDR for the CDR of that
	// id.
	Credit            bool
	CreditReferenceID string
	LastUpdated       time.Time

	Send CDRSend

	seq uint64
}

// ErrNoCDR is the error for a CDR core does not hold.
var ErrNoCDR = errors.New("no such CDR")

func (c CDR) clone() CDR {
	out := c
	out.Periods = append([]CDRPeriod(nil), c.Periods...)
	out.TotalCost = c.TotalCost.clone()
	for _, p := range []**Price{&out.TotalEnergy, &out.TotalTime, &out.TotalFixedCost} {
		if *p != nil {
			cp := (*p).clone()
			*p = &cp
		}
	}
	return out
}

// Pending reports whether cpms is still trying to deliver the CDR.
func (c CDR) Pending() bool { return c.Send.State == CDRPending }

// tariff is the tariff sessions are billed with, sealed for the CDR of a
// session that started at start: the configured one, or Free of Charge.
func (s *Service) tariff(start time.Time) CDRTariff {
	t := CDRTariff{ID: FreeTariffID, EnergyStepSize: 1, TimeStepSize: 1, LastUpdated: start}
	if s.cfg == nil || s.cfg.OCPI.Tariff == nil {
		return t
	}
	c := s.cfg.OCPI.Tariff
	t.ID = c.ID
	t.EnergyPrice, t.TimePrice, t.FlatFee, t.VAT = c.EnergyPrice.Units(), c.TimePrice.Units(), c.FlatFee.Units(), c.VAT.Units()
	t.EnergyStepSize, t.TimeStepSize = max(c.EnergyStepSize, 1), max(c.TimeStepSize, 1)
	return t
}

// cdrLocation is the CdrLocation of a session, from config; false if the
// session's EVSE or connector is not there.
func cdrLocation(cfg *config.Config, se Session) (CDRLocation, bool) {
	if cfg == nil {
		return CDRLocation{}, false
	}
	e, ok := cfg.EVSEByUID(se.EVSEUID)
	if !ok {
		return CDRLocation{}, false
	}
	for _, c := range e.Connectors {
		if c.ID != se.OCPIConnectorID {
			continue
		}
		l := cfg.Location
		return CDRLocation{
			ID: l.ID, Name: l.Name, Address: l.Address, City: l.City, PostalCode: l.PostalCode, Country: l.Country,
			Latitude: l.Coordinates.Latitude, Longitude: l.Coordinates.Longitude,
			EVSEUID: e.UID, EVSEID: e.EVSEID,
			ConnectorID: c.ID, ConnectorStandard: c.Standard, ConnectorFormat: c.Format, ConnectorPowerType: c.PowerType,
		}, true
	}
	return CDRLocation{}, false
}

// BuildCDR seals the CDR of a completed session, with the given id and
// last_updated. It reports false for a session that cannot have one: one that
// is not over, or not Shareable (no eMSP token, or an EVSE not in config).
//
// Everything is taken from the session record and from config, never
// recomputed from anything that can change: the energy is the session's, the
// duration is end minus start, both at the millisecond as they go over the
// wire, so a receiver that recomputes from the CDR gets the same numbers.
//
// The periods are the session's, with POWER and CURRENT left out (session
// only). The first starts at the session's start and none starts after its end.
// When the tariff prices time, each carries its TIME too, shares of the total
// that add up to it exactly.
func (s *Service) BuildCDR(se Session, id string, now time.Time) (CDR, bool) {
	// A session that is not over has no CDR yet, and one that never had a
	// transaction was a reservation that did not become a charging session:
	// "A CDR might be created even if no energy was transferred ... just for the
	// costs of the reservation" is optional, and cpms's static tariff prices
	// none, so it makes no CDR for it.
	if !se.Completed() || se.TransactionID == "" || !se.Shareable() {
		return CDR{}, false
	}
	loc, ok := cdrLocation(s.cfg, se)
	if !ok {
		return CDR{}, false
	}
	start, end := se.StartedAt.UTC().Truncate(time.Millisecond), se.EndedAt.UTC().Truncate(time.Millisecond)
	if end.Before(start) {
		end = start
	}
	tariff := s.tariff(start)
	cost := tariff.Cost(se.EnergyWh, end.Sub(start))

	c := CDR{
		ID: id, SessionID: se.ID, StartedAt: start, EndedAt: end,
		Token: *se.Token, AuthMethod: se.AuthMethod, AuthorizationReference: se.AuthorizationReference,
		Location: loc, Currency: se.Currency, Tariff: tariff,
		TotalCost: cost.Total, TotalEnergyWh: se.EnergyWh, TotalEnergy: cost.Energy,
		TotalTimeE4: cost.TimeE4, TotalTime: cost.Time, TotalFixedCost: cost.Fixed,
		LastUpdated: now.UTC().Truncate(time.Millisecond),
	}
	if s.cfg != nil {
		c.CountryCode, c.PartyID = s.cfg.OCPI.CountryCode, s.cfg.OCPI.PartyID
	}

	// The periods: starts clamped into [start, end]. A period that the
	// clamping makes start where the one before does (a reading time-stamped
	// after the stop) is folded into it, so starts strictly increase and the
	// energy still adds up.
	type span struct {
		start time.Time
		wh    int
	}
	var spans []span
	var energy int
	for _, p := range se.Periods {
		st := minTime(maxTime(p.Start.UTC().Truncate(time.Millisecond), start), end)
		wh := int(p.Energy()*1000 + 0.5)
		energy += wh
		if n := len(spans); n > 0 && !st.After(spans[n-1].start) {
			spans[n-1].wh += wh
			continue
		}
		spans = append(spans, span{st, wh})
	}
	if len(spans) == 0 {
		// Session.complete guarantees a period; a record without one (written
		// by hand) is still a CDR, and a CDR needs one.
		spans = []span{{start, se.EnergyWh}}
		energy = se.EnergyWh
	}
	if diff := se.EnergyWh - energy; diff != 0 {
		// The periods are meant to add up to the session's energy; if they do
		// not, the last one takes the difference so that the CDR agrees with
		// itself and with the session's kwh.
		s.log.Warn("the periods of a session do not add up to its energy; correcting the last in its CDR",
			"session_id", se.ID, "periods_wh", energy, "session_wh", se.EnergyWh)
		spans[len(spans)-1].wh = max(spans[len(spans)-1].wh+diff, 0)
	}
	lengths := make([]int64, len(spans))
	for i := range spans {
		next := end
		if i+1 < len(spans) {
			next = spans[i+1].start
		}
		lengths[i] = max(next.Sub(spans[i].start).Milliseconds(), 0)
	}
	timeShares := splitTime(cost.TimeE4, lengths)
	for i, sp := range spans {
		cp := CDRPeriod{Start: sp.start, EnergyWh: sp.wh}
		if tariff.HasTime() {
			cp.TimeE4 = timeShares[i]
		}
		c.Periods = append(c.Periods, cp)
	}
	return c, true
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// cdrIDLocked is the id for the CDR of session sessionID: the session's id
// (a CiString(36), and unique), and when a CDR has that already (a station
// that reuses a transaction id reuses the session's id), the same with a
// counter, cut to fit 36 characters. Normal CDRs SHALL have at most 36
// (mod_cdrs.asciidoc, CDR table), and the id SHALL be unique per
// country_code and party_id.
func (s *Service) cdrIDLocked(sessionID string) string {
	taken := func(id string) bool {
		for k := range s.cdrs {
			if strings.EqualFold(k, id) {
				return true
			}
		}
		return false
	}
	if !taken(sessionID) {
		return sessionID
	}
	for n := 2; ; n++ {
		suffix := fmt.Sprintf("-%d", n)
		id := sessionID[:min(len(sessionID), 36-len(suffix))] + suffix
		if !taken(id) {
			return id
		}
	}
}

// sealCDRLocked builds the CDR of a session that has just completed and
// records it for sending. It returns the events to publish. A session that
// cannot have a CDR (see BuildCDR) gets none, and a CDR already sealed for
// the session is left alone: a CDR is built once.
func (s *Service) sealCDRLocked(se *Session) []Event {
	for _, c := range s.cdrs {
		if c.SessionID == se.ID && !c.Credit && c.StartedAt.Equal(se.StartedAt.UTC().Truncate(time.Millisecond)) {
			return nil
		}
	}
	c, ok := s.BuildCDR(se.clone(), s.cdrIDLocked(se.ID), s.now())
	if !ok {
		s.log.Debug("no CDR for a session: it has no eMSP token, or its EVSE is not in config",
			"session_id", se.ID, "evse", se.EVSEUID)
		return nil
	}
	return s.addCDRLocked(c)
}

// addCDRLocked records a new CDR as pending and returns its event.
func (s *Service) addCDRLocked(c CDR) []Event {
	s.cdrSeq++
	c.seq = s.cdrSeq
	c.Send = CDRSend{State: CDRPending}
	s.cdrs[c.ID] = &c
	s.pruneCDRsLocked()
	return []Event{s.cdrEvent(&c)}
}

func (s *Service) cdrEvent(c *CDR) Event {
	return Event{
		Kind: EventCDRUpdated, At: s.now(), CDRID: c.ID, SessionID: c.SessionID, Detail: string(c.Send.State),
	}
}

// pruneCDRsLocked drops the oldest settled CDRs beyond MaxSettledCDRs.
func (s *Service) pruneCDRsLocked() {
	var settled []*CDR
	for _, c := range s.cdrs {
		if !c.Pending() {
			settled = append(settled, c)
		}
	}
	if len(settled) <= MaxSettledCDRs {
		return
	}
	sort.Slice(settled, func(i, j int) bool { return settled[i].seq < settled[j].seq })
	for _, c := range settled[:len(settled)-MaxSettledCDRs] {
		delete(s.cdrs, c.ID)
	}
}

// CDRs returns every CDR core holds, oldest first. The caller gets copies.
func (s *Service) CDRs() []CDR {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]CDR, 0, len(s.cdrs))
	for _, c := range s.cdrs {
		out = append(out, c.clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out
}

// CDR returns one CDR by its id, which OCPI compares case-insensitively.
func (s *Service) CDR(id string) (CDR, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if c := s.cdrLocked(id); c != nil {
		return c.clone(), true
	}
	return CDR{}, false
}

func (s *Service) cdrLocked(id string) *CDR {
	if c, ok := s.cdrs[id]; ok {
		return c
	}
	for k, c := range s.cdrs {
		if strings.EqualFold(k, id) {
			return c
		}
	}
	return nil
}

// UpdateCDRSend changes the send state of a CDR, which the CDR sender does
// after each attempt. fn runs under core's lock and must not block. It
// persists, and publishes the change. It reports false for an unknown id.
func (s *Service) UpdateCDRSend(id string, fn func(*CDRSend)) (CDR, bool) {
	s.mu.Lock()
	c := s.cdrLocked(id)
	if c == nil {
		s.mu.Unlock()
		return CDR{}, false
	}
	fn(&c.Send)
	s.pruneCDRsLocked()
	out := c.clone()
	ev := s.cdrEvent(c)
	s.mu.Unlock()

	s.persistOrLog("a CDR's send state", 0)
	s.bus.publish(ev)
	return out, true
}

// ErrCDRPending is the error for resending or crediting a CDR whose first
// delivery is not over.
var ErrCDRPending = errors.New("the CDR has not been delivered yet")

// ResendCDR queues a CDR to be POSTed again, unchanged and with the same id.
// That deliberately makes the partner see the id a second time, which is for
// tests of how it copes. A CDR that is still being sent is refused: it is
// already on its way, and a second request for it would be a duplicate cpms
// made by accident.
func (s *Service) ResendCDR(id string) (CDR, error) {
	s.mu.Lock()
	c := s.cdrLocked(id)
	if c == nil {
		s.mu.Unlock()
		return CDR{}, fmt.Errorf("%w: %s", ErrNoCDR, id)
	}
	if c.Pending() {
		s.mu.Unlock()
		return CDR{}, fmt.Errorf("CDR %s: %w; it is still being sent", c.ID, ErrCDRPending)
	}
	c.Send = CDRSend{State: CDRPending, Unconfirmed: false}
	out := c.clone()
	ev := s.cdrEvent(c)
	s.mu.Unlock()

	s.persistOrLog("a resent CDR", 0)
	s.bus.publish(ev)
	return out, nil
}

// ErrNotCreditable is the error for a CDR that cannot be credited.
var ErrNotCreditable = errors.New("the CDR cannot be credited")

// CreditCDR builds the Credit CDR of the CDR with the given id and queues it
// to be sent. Per mod_cdrs.asciidoc, "Credit CDRs":
//
//   - it has a different id: the original's with "-C" appended (at most 39
//     characters, which is why only a CDR of at most 36 can be a normal one);
//   - credit is true and credit_reference_id is the original's id;
//   - "The Credit CDR will contain all the data of the original CDR. Only the
//     values in the total_cost field SHALL contain the negative amounts of
//     the original CDR": so every other amount, total_energy_cost and the
//     rest, is the original's;
//   - its last_updated is when it is made.
//
// Only a CDR the partner has accepted can be credited (there is nothing to
// credit at a partner that never had it), and a credit CDR cannot be, nor a
// CDR twice.
func (s *Service) CreditCDR(id string) (CDR, error) {
	s.mu.Lock()
	orig := s.cdrLocked(id)
	switch {
	case orig == nil:
		s.mu.Unlock()
		return CDR{}, fmt.Errorf("%w: %s", ErrNoCDR, id)
	case orig.Credit:
		s.mu.Unlock()
		return CDR{}, fmt.Errorf("CDR %s is itself a credit CDR: %w", orig.ID, ErrNotCreditable)
	case orig.Send.State != CDRAccepted:
		s.mu.Unlock()
		return CDR{}, fmt.Errorf("CDR %s is %s, not accepted by the partner, so there is nothing to credit there: %w",
			orig.ID, orig.Send.State, ErrNotCreditable)
	}
	for _, c := range s.cdrs {
		if c.Credit && strings.EqualFold(c.CreditReferenceID, orig.ID) {
			s.mu.Unlock()
			return CDR{}, fmt.Errorf("CDR %s is already credited by %s: %w", orig.ID, c.ID, ErrNotCreditable)
		}
	}
	c := orig.clone()
	c.ID = orig.ID + "-C"
	c.Credit, c.CreditReferenceID = true, orig.ID
	c.TotalCost = orig.TotalCost.Negated()
	c.LastUpdated = s.nextCDRUpdatedLocked(orig.LastUpdated)
	events := s.addCDRLocked(c)
	out := s.cdrs[c.ID].clone()
	s.mu.Unlock()

	s.persistOrLog("a credit CDR", 0)
	s.publishAll(events)
	return out, nil
}

// nextCDRUpdatedLocked is the last_updated of a CDR made now: the clock at the
// millisecond, and later than prev.
func (s *Service) nextCDRUpdatedLocked(prev time.Time) time.Time {
	return s.nextUpdatedLocked(prev)
}

// CDRCounts says how many CDRs are not delivered yet (pending), and how many
// the partner refused for good (rejected), for the status report.
func (s *Service) CDRCounts() (pending, rejected int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.cdrs {
		switch c.Send.State {
		case CDRPending:
			pending++
		case CDRRejected:
			rejected++
		}
	}
	return pending, rejected
}

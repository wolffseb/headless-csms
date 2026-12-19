package core

import (
	"sort"
	"strconv"

	"github.com/wolffseb/cli-cpms/internal/state"
)

// persist writes the parts of the domain state that must survive a restart:
// active reservations, active transactions, the OCPI sessions and tokens, the charging
// profile records and the id counters. Everything
// else in the store (the OCPI registration) is left as it is.
//
// It writes the whole of those parts each time rather than patching them.
// That keeps the file in step with memory no matter which change triggered
// the write: if two changes race, the later write carries both, because
// persistMu makes each write read the state only once it is its turn.
func (s *Service) persist() error {
	if s.store == nil {
		return nil
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.RLock()
	reservations, transactions := s.persistableLocked()
	nextReservation, nextTransaction, nextRemoteStart := s.nextReservationID, s.nextTransactionID, s.nextRemoteStartID
	nextProfile := s.nextChargingProfileID
	sessions := s.persistableSessionsLocked()
	tokens := s.persistableTokensLocked()
	cdrs := s.persistableCDRsLocked()
	profiles := make([]state.ChargingProfile, 0, len(s.profiles))
	for _, p := range s.profiles {
		profiles = append(profiles, profileToState(p))
	}
	s.mu.RUnlock()
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].ID < profiles[j].ID })

	return s.store.Update(func(st *state.State) error {
		st.NextReservationID = nextReservation
		st.NextTransactionID = nextTransaction
		st.NextRemoteStartID = nextRemoteStart
		st.Reservations = reservations
		st.Transactions = transactions
		st.NextChargingProfileID = nextProfile
		st.ChargingProfiles = profiles
		st.Sessions = sessions
		st.Tokens = tokens
		st.CDRs = cdrs
		return nil
	})
}

// persistOrLog is persist for changes that have already happened at the
// station, where failing the caller would not undo anything.
func (s *Service) persistOrLog(what string, id int) {
	if err := s.persist(); err != nil {
		s.log.Error("could not persist "+what, "id", id, "error", err)
	}
}

// persistableLocked converts what survives a restart to the store's DTOs, in a
// stable order so that an unchanged state writes an unchanged file.
func (s *Service) persistableLocked() ([]state.Reservation, []state.Transaction) {
	reservations := []state.Reservation{}
	for _, held := range s.reservations {
		r := held.Reservation
		if held.Status == ReservationPending && held.prior != nil {
			// A replacement is out: the station still holds the original until
			// it answers, and a crash now must not forget it.
			r = *held.prior
		} else if held.Status != ReservationActive {
			continue
		}
		reservations = append(reservations, state.Reservation{
			ID: r.ID, OCPIReservationID: r.OCPIReservationID,
			ChargePointID: r.ChargePointID, EVSEUID: r.EVSEUID, IDTag: r.IDTag,
			ExpiresAt: r.ExpiresAt, CreatedAt: r.CreatedAt,
			Source: r.Source, ResponseURL: r.ResponseURL, ResponseRegistration: r.ResponseRegistration,
			Token: cdrTokenToState(r.Token), AuthorizationReference: r.AuthorizationReference,
		})
	}
	sort.Slice(reservations, func(i, j int) bool { return reservations[i].ID < reservations[j].ID })

	var active []*Transaction
	cpOf := make(map[*Transaction]string)
	for _, cp := range s.cps {
		for _, tx := range cp.transactions {
			if tx.Active() {
				active = append(active, tx)
				cpOf[tx] = cp.id
			}
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].seq < active[j].seq })

	transactions := make([]state.Transaction, 0, len(active))
	for _, tx := range active {
		transactions = append(transactions, state.Transaction{
			ID: tx.ID, ChargePointID: cpOf[tx], EVSEUID: tx.EVSEUID, ConnectorID: tx.ConnectorID,
			IDTag: tx.IDTag, MeterStart: tx.MeterStart, StartedAt: tx.StartedAt,
			ReservationID: tx.ReservationID,
		})
	}
	return reservations, transactions
}

// load restores what an earlier run persisted.
//
// A reservation that expired while cpms was down is dropped, as is one for an
// EVSE that is no longer in config. If anything was dropped, the cleaned-up
// state is written back straight away, so the file never claims a
// reservation core does not hold.
//
// The in-memory part runs under s.mu: a reservation armed here can expire
// within milliseconds, and its timer goroutine must not read the maps while
// they are still being filled. The write-back happens after the lock is
// released, because persist takes it again.
func (s *Service) load() {
	st := s.store.Get()

	s.mu.Lock()
	dropped := s.loadLocked(st)
	s.mu.Unlock()

	if dropped {
		if err := s.persist(); err != nil {
			s.log.Error("could not write back the state after dropping reservations", "error", err)
		}
	}
}

// loadLocked fills the in-memory state from st and reports whether it dropped
// any reservation or charging profile record.
func (s *Service) loadLocked(st state.State) (dropped bool) {

	// A fresh file has zero counters; ids start at 1.
	s.nextReservationID = max(st.NextReservationID, 1)
	s.nextTransactionID = max(st.NextTransactionID, 1)
	s.nextRemoteStartID = max(st.NextRemoteStartID, 1)
	s.nextChargingProfileID = max(st.NextChargingProfileID, 1)

	restored := make(map[string]restoredTx)
	for _, t := range st.Transactions {
		cp := s.ensure(t.ChargePointID)
		cp.addEVSE(t.EVSEUID, t.ConnectorID, s.now())
		s.txSeq++
		tx := &Transaction{
			ID: t.ID, EVSEUID: t.EVSEUID, ConnectorID: t.ConnectorID,
			IDTag: t.IDTag, MeterStart: t.MeterStart, StartedAt: t.StartedAt,
			ReservationID: t.ReservationID,
			seq:           s.txSeq,
		}
		cp.transactions[t.ID] = tx
		restored[sessionKey(t.ChargePointID, t.ID)] = restoredTx{cpID: t.ChargePointID, tx: tx}
		// Same guard for 1.6 ids, which are ours and numeric.
		if n, err := strconv.Atoi(t.ID); err == nil {
			s.nextTransactionID = max(s.nextTransactionID, n+1)
		}
	}

	// The CDRs come first: a session completed below gets its CDR only if
	// none was made for it.
	s.loadCDRsLocked(st)
	if s.loadSessionsLocked(st, restored) {
		dropped = true
	}
	if s.loadTokensLocked(st) {
		dropped = true
	}

	now := s.now()
	for _, r := range st.Reservations {
		connectorID, known := s.connectorID(r.EVSEUID)
		switch {
		case !r.ExpiresAt.After(now):
			s.log.Info("dropping a reservation that expired while cpms was not running",
				"reservation_id", r.ID, "evse", r.EVSEUID, "expired_at", r.ExpiresAt)
			dropped = true
			continue
		case !known:
			s.log.Warn("dropping a reservation for an EVSE that is no longer configured",
				"reservation_id", r.ID, "evse", r.EVSEUID)
			dropped = true
			continue
		}
		res := &reservation{Reservation: Reservation{
			ID: r.ID, OCPIReservationID: r.OCPIReservationID,
			ChargePointID: r.ChargePointID, EVSEUID: r.EVSEUID, ConnectorID: connectorID,
			IDTag: r.IDTag, ExpiresAt: r.ExpiresAt, CreatedAt: r.CreatedAt,
			Source: r.Source, ResponseURL: r.ResponseURL, ResponseRegistration: r.ResponseRegistration,
			Token: cdrTokenFromState(r.Token), AuthorizationReference: r.AuthorizationReference,
			Status: ReservationActive,
		}}
		s.reservations[r.ID] = res
		s.armLocked(res)
		// A file edited by hand, or from before a counter existed, must not
		// lead to an id being handed out twice.
		s.nextReservationID = max(s.nextReservationID, r.ID+1)
	}
	if s.completeOrphanReservationSessionsLocked() {
		dropped = true
	}

	active := make(map[string]bool)
	for _, t := range st.Transactions {
		active[t.ChargePointID+"/"+t.ID] = true
	}
	for _, sp := range st.ChargingProfiles {
		s.nextChargingProfileID = max(s.nextChargingProfileID, sp.ID+1)
		// A Tx profile ends with its transaction. If that is no longer
		// active, the record would claim a limit nothing applies.
		if sp.Purpose == PurposeTx && !active[sp.ChargePointID+"/"+sp.TransactionID] {
			s.log.Info("dropping the record of a Tx charging profile whose transaction has ended",
				"profile_id", sp.ID, "transaction_id", sp.TransactionID)
			dropped = true
			continue
		}
		s.profiles = append(s.profiles, profileFromState(sp))
	}
	return dropped
}

func cdrTokenToState(t *CdrToken) *state.CdrToken {
	if t == nil {
		return nil
	}
	return &state.CdrToken{CountryCode: t.CountryCode, PartyID: t.PartyID, UID: t.UID, Type: t.Type, ContractID: t.ContractID}
}

func cdrTokenFromState(t *state.CdrToken) *CdrToken {
	if t == nil {
		return nil
	}
	return &CdrToken{CountryCode: t.CountryCode, PartyID: t.PartyID, UID: t.UID, Type: t.Type, ContractID: t.ContractID}
}

// persistableSessionsLocked converts the sessions to the store's DTOs, oldest
// first by when they began.
func (s *Service) persistableSessionsLocked() []state.Session {
	all := make([]*Session, 0, len(s.sessions))
	for _, se := range s.sessions {
		all = append(all, se)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].seq < all[j].seq })

	out := make([]state.Session, 0, len(all))
	for _, se := range all {
		d := state.Session{
			ID: se.ID, ChargePointID: se.ChargePointID, TransactionID: se.TransactionID,
			EVSEUID: se.EVSEUID, ConnectorID: se.ConnectorID,
			LocationID: se.LocationID, OCPIConnectorID: se.OCPIConnectorID, Currency: se.Currency,
			Token: cdrTokenToState(se.Token), AuthMethod: string(se.AuthMethod),
			AuthorizationReference: se.AuthorizationReference,
			StartedAt:              se.StartedAt, EndedAt: se.EndedAt, MeterStartWh: se.MeterStartWh, EnergyWh: se.EnergyWh,
			Status: string(se.Status), LastUpdated: se.LastUpdated,
			BoundaryAt: se.boundaryAt, BoundaryWh: se.boundaryWh,
			Periods: make([]state.SessionPeriod, len(se.Periods)),
		}
		for i, p := range se.Periods {
			dims := make([]state.SessionDimension, len(p.Dimensions))
			for j, dim := range p.Dimensions {
				dims[j] = state.SessionDimension{Type: dim.Type, Volume: dim.Volume}
			}
			d.Periods[i] = state.SessionPeriod{Start: p.Start, Dimensions: dims}
		}
		out = append(out, d)
	}
	return out
}

// loadSessionsLocked restores the sessions of an earlier run, and makes them
// agree with the transactions that were restored.
//
// A transaction that is active but has no session (a file written before
// sessions existed, or by hand) gets one now, with no eMSP token: it started
// before cpms kept one. A session that is active but whose transaction is not
// is completed at its last change: its StopTransaction can no longer be
// matched, so what it reported is all there is.
func (s *Service) loadSessionsLocked(st state.State, activeTx map[string]restoredTx) (changed bool) {
	for _, d := range st.Sessions {
		se := &Session{
			ID: d.ID, ChargePointID: d.ChargePointID, TransactionID: d.TransactionID,
			EVSEUID: d.EVSEUID, ConnectorID: d.ConnectorID,
			LocationID: d.LocationID, OCPIConnectorID: d.OCPIConnectorID, Currency: d.Currency,
			Token: cdrTokenFromState(d.Token), AuthMethod: AuthMethod(d.AuthMethod),
			AuthorizationReference: d.AuthorizationReference,
			StartedAt:              d.StartedAt, EndedAt: d.EndedAt, MeterStartWh: d.MeterStartWh, EnergyWh: d.EnergyWh,
			Status: SessionStatus(d.Status), LastUpdated: d.LastUpdated,
			boundaryAt: d.BoundaryAt, boundaryWh: d.BoundaryWh,
		}
		for _, p := range d.Periods {
			dims := make([]Dimension, len(p.Dimensions))
			for j, dim := range p.Dimensions {
				dims[j] = Dimension{Type: dim.Type, Volume: dim.Volume}
			}
			se.Periods = append(se.Periods, SessionPeriod{Start: p.Start, Dimensions: dims})
		}
		s.sessionSeq++
		se.seq = s.sessionSeq
		s.sessions[se.ID] = se
		// A reservation's session has no transaction (yet, or ever).
		if se.TransactionID != "" {
			s.sessionByTx[sessionKey(se.ChargePointID, se.TransactionID)] = se.ID
		}
	}
	for _, se := range s.sessions {
		if _, running := activeTx[sessionKey(se.ChargePointID, se.TransactionID)]; se.Active() && !running {
			s.log.Warn("completing a session whose transaction is not active any more",
				"session_id", se.ID, "transaction_id", se.TransactionID)
			se.Status, se.EndedAt = SessionCompleted, se.LastUpdated
			se.LastUpdated = s.nextUpdatedLocked(se.LastUpdated)
			s.sealCDRLocked(se)
			changed = true
		}
	}
	for key, r := range activeTx {
		if _, has := s.sessionByTx[key]; has {
			continue
		}
		s.startSessionLocked(s.cps[r.cpID], r.tx, nil, nil)
		changed = true
	}
	before := len(s.sessions)
	s.pruneSessionsLocked()
	return changed || len(s.sessions) != before
}

// completeOrphanReservationSessionsLocked completes the Session of every
// reservation that is no longer held: it expired while cpms was not running, or
// was dropped on load, so nothing will end it. Like any reservation that does not
// become a charging session, it is COMPLETED, at the time of loading, which is
// when cpms found out.
func (s *Service) completeOrphanReservationSessionsLocked() (changed bool) {
	for _, se := range s.sessions {
		if se.Status != SessionReservation {
			continue
		}
		if n, ok := reservationOfSession(se.ID); ok {
			if r, held := s.reservations[n]; held && r.Status == ReservationActive {
				continue
			}
		}
		s.log.Info("completing the session of a reservation that is not held any more", "session_id", se.ID)
		s.completeReservationSessionLocked(se, s.now())
		changed = true
	}
	return changed
}

// restoredTx is an active transaction loaded from the state file.
type restoredTx struct {
	cpID string
	tx   *Transaction
}

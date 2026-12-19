package core

import (
	"strings"
	"time"
)

// TransactionStart is what a station reports when a session begins.
type TransactionStart struct {
	// ID is the transaction id: one we handed out (1.6) or the station's own
	// (2.0.1).
	ID          string
	ConnectorID int
	IDTag       string
	MeterStart  int
	// ReservationID is the reservation the station says the session redeems,
	// or 0 when it did not say.
	ReservationID int
	At            time.Time
}

// NextTransactionID hands out a transaction id for a protocol where the
// central system chooses them (OCPP 1.6). Ids are never reused, including
// across restarts.
//
// The station is waiting for the answer, so a failed write is logged rather
// than returned: refusing a StartTransaction makes the station retry it
// forever, which is worse than an id that might be handed out again after a
// crash.
func (s *Service) NextTransactionID() int {
	s.mu.Lock()
	id := s.nextTransactionID
	s.nextTransactionID++
	s.mu.Unlock()

	if err := s.persist(); err != nil {
		s.log.Error("could not persist the transaction id counter", "transaction_id", id, "error", err)
	}
	return id
}

// NextRemoteStartID hands out an id that ties a remote start to the session
// it causes. OCPP 2.0.1 sends it; 1.6 has nowhere to put it, but the counter
// advances anyway so callers need not care which version they talk to.
//
// Unlike NextTransactionID this is on the command side, before anything is
// sent, so a failed write is returned and the command should not go out.
func (s *Service) NextRemoteStartID() (int, error) {
	s.mu.Lock()
	id := s.nextRemoteStartID
	s.nextRemoteStartID++
	s.mu.Unlock()

	if err := s.persist(); err != nil {
		return 0, err
	}
	return id, nil
}

// DuplicateStart finds the transaction a station's StartTransaction is a
// second delivery of.
//
// If the connection drops after cpms processed a StartTransaction but before
// its answer arrived, the station sends the same bytes again once it is back
// (OCPP 1.6 §3.7: a message is retried until it is answered). Treating that as
// a new session would hand out a second id, end the first transaction as
// superseded, and leave the partner with a bogus completed Session and CDR
// besides the real one (#44, gap 5). So a start for the same connector, tag,
// meterStart and station timestamp as a transaction cpms already holds
// (running, ended, or refused) is that transaction. t.At must be the
// station's own timestamp: without one nothing identifies the message, and
// found is false.
func (s *Service) DuplicateStart(cpID string, t TransactionStart) (tx Transaction, found bool) {
	if t.At.IsZero() {
		return Transaction{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp, ok := s.cps[cpID]
	if !ok {
		return Transaction{}, false
	}
	for _, old := range cp.transactions {
		if !old.Active() && !old.Refused {
			continue
		}
		if old.ConnectorID == t.ConnectorID && old.MeterStart == t.MeterStart &&
			old.StartedAt.Equal(t.At) && strings.EqualFold(old.IDTag, t.IDTag) {
			return *old, true
		}
	}
	return Transaction{}, false
}

// StartTransaction records a session the station has started.
//
// If the session redeems a reservation, the reservation ends as consumed.
// The station saying which one (reservationId) is the reliable signal. Some
// stations leave it out, so a reservation on the same EVSE for the same tag
// counts too. A session for a different tag ends the reservation as failed.
// OCPP 1.6 lets the reserved tag, or one sharing its parentIdTag, start on a
// reserved connector. cpms never sends a parentIdTag, so a different tag means
// either the station no longer holds the reservation or a station-side group
// (local list) let a sibling tag consume it. Both leave ours stale, and it
// would only block new reservations until it timed out.
//
// Like every charger-driven change, this never fails because of the store: a
// failed write is logged.
func (s *Service) StartTransaction(cpID string, t TransactionStart) Transaction {
	if t.At.IsZero() {
		t.At = s.now()
	}

	s.mu.Lock()
	cp := s.ensure(cpID)
	uid := s.evseUID(cpID, t.ConnectorID)
	cp.addEVSE(uid, t.ConnectorID, s.now())

	if old, ok := cp.transactions[t.ID]; ok && old.Active() {
		s.log.Warn("station reused an active transaction id; replacing it",
			"charge_point", cpID, "transaction_id", t.ID)
	}

	// One connector runs one session at a time, so a new one there means the
	// old one has ended, whether or not its StopTransaction ever arrives. A
	// station that reconnects and starts again without stopping does this
	// (#73); keeping both would leave the EVSE with two sessions and no way
	// to tell which `cpms stop` should end.
	var stopped []Event
	for _, old := range cp.transactions {
		if old.ID == t.ID || old.EVSEUID != uid || !old.Active() {
			continue
		}
		s.log.Warn("a new transaction started on a connector that still had one; ending the old one",
			"charge_point", cpID, "evse", uid, "transaction_id", old.ID, "superseded_by", t.ID)
		// No meter reading closes it, so it claims no energy.
		stopped = append(stopped, s.endTransactionLocked(cp, old, old.MeterStart, ReasonSuperseded, t.At, false)...)
		// Its session ends with what its meter readings showed: nothing
		// closed the transaction, so that is a lower bound.
		stopped = append(stopped, s.completeSessionLocked(cpID, old, -1, t.At)...)
	}

	var events []Event
	var redeemed, late *Reservation
	s.txSeq++
	tx := &Transaction{
		ID: t.ID, EVSEUID: uid, ConnectorID: t.ConnectorID,
		IDTag: t.IDTag, MeterStart: t.MeterStart, StartedAt: t.At,
		ReservationID: t.ReservationID,
		seq:           s.txSeq,
	}

	if r := s.redeemedLocked(cpID, uid, t); r != nil {
		tx.ReservationID = r.ID
		res := r.Reservation
		redeemed = &res
		events = append(events, s.endLocked(r, ReservationConsumed)...)
	} else if r := s.endedReservationLocked(cpID, uid, t); r != nil {
		// A reservation cpms had already ended (its expiry passed, or its
		// ReserveNow timed out) that the station held after all, and redeemed
		// while offline. The session is the eMSP's: it carries the token.
		s.log.Warn("a session redeems a reservation cpms had already ended",
			"charge_point", cpID, "evse", uid, "reservation_id", r.ID)
		late = r
	} else if r := s.reservationOnEVSELocked(cpID, uid); r != nil {
		s.log.Warn("a session started on a reserved EVSE with a tag other than the reserved one; the station has dropped or consumed the reservation, dropping it",
			"charge_point", cpID, "evse", uid, "reservation_id", r.ID,
			"reserved_for", r.IDTag, "session_tag", t.IDTag)
		events = append(events, s.endLocked(r, ReservationFailed)...)
	}
	cp.transactions[t.ID] = tx
	cp.lastSeen = s.now()
	out := *tx
	_, sessionEvents := s.startSessionLocked(cp, tx, redeemed, late)
	s.mu.Unlock()

	if err := s.persist(); err != nil {
		s.log.Error("could not persist a started transaction", "charge_point", cpID,
			"transaction_id", t.ID, "error", err)
	}

	s.publishAll(stopped)
	s.bus.publish(Event{
		Kind: EventTransactionStarted, At: t.At, ChargePointID: cpID,
		EVSEUID: uid, TransactionID: t.ID, IDTag: t.IDTag,
	})
	s.publishAll(events)
	s.publishAll(sessionEvents)
	return out
}

// ReasonSuperseded is the stop reason of a transaction that core ended
// because a new one started on its connector. It is OCPP 1.6's "Other": the
// station never said why, and a reason outside the protocol's list would
// have to be mapped wherever reasons are passed on.
const ReasonSuperseded = "Other"

// redeemedLocked finds the active reservation a starting session redeems, if
// any.
func (s *Service) redeemedLocked(cpID, evseUID string, t TransactionStart) *reservation {
	if t.ReservationID != 0 {
		if r, ok := s.reservations[t.ReservationID]; ok && r.ChargePointID == cpID && r.Status == ReservationActive {
			return r
		}
	}
	for _, r := range s.reservations {
		if r.ChargePointID == cpID && r.EVSEUID == evseUID && r.Status == ReservationActive &&
			strings.EqualFold(r.IDTag, t.IDTag) {
			return r
		}
	}
	return nil
}

// reservationOnEVSELocked finds the active reservation on an EVSE, if any.
func (s *Service) reservationOnEVSELocked(cpID, evseUID string) *reservation {
	for _, r := range s.reservations {
		if r.ChargePointID == cpID && r.EVSEUID == evseUID && r.Status == ReservationActive {
			return r
		}
	}
	return nil
}

// StopTransaction closes a transaction. Unknown ids are reported so the caller
// can answer the charger appropriately.
func (s *Service) StopTransaction(cpID, txID string, meterStop int, reason string, at time.Time) (Transaction, bool) {
	if at.IsZero() {
		at = s.now()
	}

	s.mu.Lock()
	cp := s.ensure(cpID)
	tx, ok := cp.transactions[txID]
	if ok && tx.Refused {
		// The station ends a transaction cpms refused (see RefuseTransaction):
		// it is matched, and there is nothing to close or to report.
		cp.lastSeen = s.now()
		out := *tx
		s.mu.Unlock()
		return out, true
	}
	if !ok || !tx.Active() {
		s.mu.Unlock()
		return Transaction{}, false
	}
	cp.lastSeen = s.now()
	events := s.endTransactionLocked(cp, tx, meterStop, reason, at, true)
	events = append(events, s.completeSessionLocked(cpID, tx, meterStop, at)...)
	out := *tx
	s.mu.Unlock()

	if err := s.persist(); err != nil {
		s.log.Error("could not persist a stopped transaction", "charge_point", cpID,
			"transaction_id", txID, "error", err)
	}

	s.publishAll(events)
	return out, true
}

// endTransactionLocked closes a transaction and returns the events to publish
// once the lock is released: its stop, then any charging profiles that ended
// with it. The caller persists.
//
// unbound also drops a Tx profile on the EVSE that was sent without a
// transaction id (--force with no session): if the station kept it, it bound
// to the next session there. That is the one a StopTransaction ends, but not
// necessarily one that is superseded, so StartTransaction leaves it.
func (s *Service) endTransactionLocked(cp *chargePointState, tx *Transaction, meterStop int, reason string, at time.Time, unbound bool) []Event {
	tx.StoppedAt = at
	tx.MeterStop = meterStop
	tx.Reason = reason
	// The draw belonged to the session; keeping it would show a car that
	// has gone as still charging.
	delete(cp.readings, tx.EVSEUID)
	// The spec ends a TxProfile with its transaction; TxDefault and
	// StationMax records stay.
	_, profileEvents := s.forgetLocked(func(p ChargingProfile) bool {
		return p.ChargePointID == cp.id && p.Purpose == PurposeTx &&
			(p.TransactionID == tx.ID || unbound && p.TransactionID == "" && p.EVSEUID == tx.EVSEUID)
	}, ProfileTransactionEnded)
	return append([]Event{{
		Kind: EventTransactionStopped, At: at, ChargePointID: cp.id,
		EVSEUID: tx.EVSEUID, TransactionID: tx.ID, IDTag: tx.IDTag, Detail: reason,
	}}, profileEvents...)
}

// ActiveTransactions returns the running transactions on an EVSE. There
// should be at most one, since StartTransaction ends any older one on the
// same connector. More can only come from a state.json written before that
// (#73), and a caller seeing more should say so rather than pick one.
func (s *Service) ActiveTransactions(evseUID string) []Transaction {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []Transaction
	for _, cp := range s.cps {
		for _, tx := range cp.transactions {
			if tx.EVSEUID == evseUID && tx.Active() {
				out = append(out, *tx)
			}
		}
	}
	return out
}

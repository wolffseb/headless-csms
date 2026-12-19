package simulator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpp"
	v16 "github.com/wolffseb/cli-cpms/internal/ocpp/v16"
)

// Version reports the OCPP version the simulator speaks.
func (s *Simulator) Version() ocpp.Version { return s.opts.Version }

// HandleCall answers a command from the CSMS.
//
// Responses go back before their side effects are reported, matching how a
// real station behaves: RemoteStartTransaction is accepted first, and the
// StartTransaction that follows is a separate message.
func (s *Simulator) HandleCall(ctx context.Context, _, action string, payload json.RawMessage) (any, *ocpp.RPCError) {
	// The slow scenario stalls before answering anything, which is how a CSMS
	// call timeout gets exercised.
	if s.opts.Scenario == ScenarioSlow {
		select {
		case <-time.After(s.opts.SlowDelay):
		case <-ctx.Done():
			return nil, ocpp.Errorf(ocpp.ErrInternalError, "cancelled")
		case <-s.done:
			return nil, ocpp.Errorf(ocpp.ErrInternalError, "closing")
		}
	}

	s.log.Debug("command received", "action", action)

	switch action {
	case v16.ActionReserveNow:
		return s.reserveNow(ctx, payload)
	case v16.ActionCancelReservation:
		return s.cancelReservation(payload)
	case v16.ActionRemoteStartTransaction:
		return s.remoteStart(ctx, payload)
	case v16.ActionRemoteStopTransaction:
		return s.remoteStop(ctx, payload)
	case v16.ActionUnlockConnector:
		return s.unlockConnector(payload)
	case v16.ActionTriggerMessage:
		return s.triggerMessage(ctx, payload)
	case v16.ActionGetConfiguration:
		return s.getConfiguration(payload)
	case v16.ActionChangeConfiguration:
		return s.changeConfiguration(payload)
	case v16.ActionChangeAvailability:
		return s.changeAvailability(ctx, payload)
	case v16.ActionReset:
		return s.reset()
	case v16.ActionSetChargingProfile:
		return s.setChargingProfile(payload)
	case v16.ActionClearChargingProfile:
		return s.clearChargingProfile(payload)
	case v16.ActionGetCompositeSchedule:
		return s.getCompositeSchedule(payload)
	default:
		return nil, ocpp.Errorf(ocpp.ErrNotImplemented, "action %q is not implemented", action)
	}
}

func decodeCommand[T any](payload json.RawMessage) (T, *ocpp.RPCError) {
	var v T
	if len(payload) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(payload, &v); err != nil {
		return v, ocpp.Errorf(ocpp.ErrFormationViolation, "payload does not match the action: %v", err)
	}
	return v, nil
}

func decodeInto(payload json.RawMessage, v any) error {
	if len(payload) == 0 {
		return nil
	}
	return json.Unmarshal(payload, v)
}

func (s *Simulator) reserveNow(ctx context.Context, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decodeCommand[v16.ReserveNowReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	switch s.opts.Scenario {
	case ScenarioRejectReserve:
		// What a station without the Reservation feature profile amounts to.
		s.log.Info("refusing reservation", "scenario", string(s.opts.Scenario))
		return v16.ReserveNowConf{Status: v16.ReservationRejected}, nil
	case ScenarioOccupied:
		return v16.ReserveNowConf{Status: v16.ReservationOccupied}, nil
	}

	s.mu.Lock()
	c, ok := s.connectors[req.ConnectorID]
	if !ok {
		s.mu.Unlock()
		return v16.ReserveNowConf{Status: v16.ReservationRejected}, nil
	}
	// A connector already in a session, about to start one (it accepted a
	// remote start whose StartTransaction has not gone out yet), with a car
	// still at it (Finishing), or already held, cannot be reserved. Accepting
	// here would only make the station refuse its own start a moment later.
	if c.transactionID != 0 || c.starting || c.status == v16.StatusCharging || c.status == v16.StatusPreparing ||
		c.status == v16.StatusFinishing {
		s.mu.Unlock()
		return v16.ReserveNowConf{Status: v16.ReservationOccupied}, nil
	}
	if c.status == v16.StatusFaulted || c.status == v16.StatusUnavailable {
		status := v16.ReservationFaulted
		if c.status == v16.StatusUnavailable {
			status = v16.ReservationUnavailable
		}
		s.mu.Unlock()
		return v16.ReserveNowConf{Status: status}, nil
	}
	c.reservationID = req.ReservationID
	c.reservedTag = req.IDTag
	c.status = v16.StatusReserved
	s.mu.Unlock()

	s.log.Info("reserved", "connector", req.ConnectorID,
		"reservation_id", req.ReservationID, "id_tag", req.IDTag, "expires", req.ExpiryDate)

	s.after(ctx, func(ctx context.Context) {
		_ = s.sendStatus(ctx, req.ConnectorID, v16.StatusReserved)
	})
	return v16.ReserveNowConf{Status: v16.ReservationAccepted}, nil
}

func (s *Simulator) cancelReservation(payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decodeCommand[v16.CancelReservationReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	s.mu.Lock()
	var target int
	for id, c := range s.connectors {
		if c.reservationID == req.ReservationID {
			target = id
			break
		}
	}
	if target == 0 {
		s.mu.Unlock()
		return v16.CancelReservationConf{Status: v16.CmdRejected}, nil
	}
	c := s.connectors[target]
	c.reservationID = 0
	c.status = v16.StatusAvailable
	s.mu.Unlock()

	s.log.Info("reservation cancelled", "connector", target, "reservation_id", req.ReservationID)

	s.after(context.Background(), func(ctx context.Context) {
		_ = s.sendStatus(ctx, target, v16.StatusAvailable)
	})
	return v16.CancelReservationConf{Status: v16.CmdAccepted}, nil
}

func (s *Simulator) remoteStart(ctx context.Context, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decodeCommand[v16.RemoteStartTransactionReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	connectorID := 1
	if req.ConnectorID != nil {
		connectorID = *req.ConnectorID
	} else if id, ok := s.firstFreeConnector(); ok {
		// The spec lets the station choose when no connector is named.
		connectorID = id
	}

	s.mu.Lock()
	c, ok := s.connectors[connectorID]
	// A connector that is charging, or has already accepted a start, rejects
	// a second one (OCPP 1.6 section 5.11: the station "SHALL" only start for
	// a connector that can). The first session must not be touched.
	if !ok || c.transactionID != 0 || c.starting || s.refusesTagLocked(c, req.IDTag) {
		s.mu.Unlock()
		return v16.RemoteStartTransactionConf{Status: v16.CmdRejected}, nil
	}
	c.starting = true
	s.mu.Unlock()

	idTag := req.IDTag
	s.after(ctx, func(ctx context.Context) {
		if _, err := s.runStart(ctx, connectorID, idTag); err != nil {
			s.log.Warn("starting transaction", "connector", connectorID, "error", err)
		}
	})
	return v16.RemoteStartTransactionConf{Status: v16.CmdAccepted}, nil
}

func (s *Simulator) remoteStop(ctx context.Context, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decodeCommand[v16.RemoteStopTransactionReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	s.mu.Lock()
	var target int
	for id, c := range s.connectors {
		if c.transactionID == req.TransactionID && c.transactionID != 0 {
			target = id
			break
		}
	}
	s.mu.Unlock()

	if target == 0 {
		return v16.RemoteStopTransactionConf{Status: v16.CmdRejected}, nil
	}

	s.after(ctx, func(ctx context.Context) {
		if _, err := s.stopTransaction(ctx, target, "Remote", ""); err != nil {
			s.log.Warn("stopping transaction", "connector", target, "error", err)
		}
	})
	return v16.RemoteStopTransactionConf{Status: v16.CmdAccepted}, nil
}

func (s *Simulator) unlockConnector(payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decodeCommand[v16.UnlockConnectorReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if s.opts.Scenario == ScenarioUnlockFails {
		return v16.UnlockConnectorConf{Status: v16.UnlockFailed}, nil
	}

	s.mu.Lock()
	_, ok := s.connectors[req.ConnectorID]
	s.mu.Unlock()
	if !ok {
		return v16.UnlockConnectorConf{Status: v16.UnlockFailed}, nil
	}

	s.log.Info("cable unlocked", "connector", req.ConnectorID)
	return v16.UnlockConnectorConf{Status: v16.UnlockUnlocked}, nil
}

func (s *Simulator) triggerMessage(ctx context.Context, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decodeCommand[v16.TriggerMessageReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	connectorID := 0
	if req.ConnectorID != nil {
		connectorID = *req.ConnectorID
	}

	switch req.RequestedMessage {
	case v16.ActionBootNotification:
		s.after(ctx, func(ctx context.Context) {
			if conn := s.onlineConn(); conn != nil {
				_ = s.boot(ctx, conn)
			}
		})
	case v16.ActionHeartbeat:
		s.after(ctx, func(ctx context.Context) {
			_, _ = s.call(ctx, v16.ActionHeartbeat, struct{}{})
		})
	case v16.ActionStatusNotification:
		status := s.stationStatus()
		if connectorID > 0 {
			status = s.ConnectorStatus(connectorID)
		}
		s.after(ctx, func(ctx context.Context) { _ = s.sendStatus(ctx, connectorID, status) })
	default:
		return v16.TriggerMessageConf{Status: v16.TriggerNotImplemented}, nil
	}

	return v16.TriggerMessageConf{Status: v16.TriggerAccepted}, nil
}

func (s *Simulator) changeAvailability(ctx context.Context, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decodeCommand[v16.ChangeAvailabilityReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	status := v16.StatusAvailable
	if req.Type == v16.AvailabilityInoperative {
		status = v16.StatusUnavailable
	}

	// A connector mid-session would get "Scheduled" from a real station; we
	// only model the immediate case.
	s.after(ctx, func(ctx context.Context) {
		_ = s.SetConnectorStatus(ctx, req.ConnectorID, status)
	})
	return v16.ChangeAvailabilityConf{Status: v16.CmdAccepted}, nil
}

// firstFreeConnector picks the lowest-numbered idle connector.
func (s *Simulator) firstFreeConnector() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := 1; i <= s.opts.Connectors; i++ {
		if c, ok := s.connectors[i]; ok && c.transactionID == 0 && !c.starting {
			return i, true
		}
	}
	return 0, false
}

// refusesTagLocked reports whether a reserved connector refuses a start for
// idTag. OCPP 1.6 section 5.13: the station "SHALL refuse charging for all
// incoming idTags on the reserved connector" other than the reserved one, and
// the reservation stays. AllowForeignTagOnReservation turns that off.
// s.mu must be held.
func (s *Simulator) refusesTagLocked(c *connector, idTag string) bool {
	return c.reservationID != 0 && !s.opts.AllowForeignTagOnReservation &&
		!strings.EqualFold(idTag, c.reservedTag)
}

// startTransaction opens a session on a connector nobody else is starting one
// on, and reports it; see runStart. It refuses, with an error, a connector
// that is charging or about to, or that is reserved for another tag.
func (s *Simulator) startTransaction(ctx context.Context, connectorID int, idTag string) error {
	if idTag == "" {
		idTag = s.opts.IDTag
	}
	if refusal, err := s.claimStart(connectorID, idTag); err != nil {
		return err
	} else if refusal != "" {
		return fmt.Errorf("connector %d: %s", connectorID, refusal)
	}
	_, err := s.runStart(ctx, connectorID, idTag)
	return err
}

// claimStart reserves the connector for one start, so that two of them (a
// card and a RemoteStartTransaction, say) cannot both run on it: the second
// would overwrite the first's session. It returns a refusal, with a nil
// error, when the connector is not free for idTag, and an error when there is
// no such connector. A successful claim is ended by runStart, or by
// releaseStart if the start never gets that far.
func (s *Simulator) claimStart(connectorID int, idTag string) (Refusal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.connectors[connectorID]
	if !ok {
		return "", fmt.Errorf("simulator: no connector %d", connectorID)
	}
	switch {
	case c.transactionID != 0 || c.starting:
		return RefusedBusy, nil
	case s.refusesTagLocked(c, idTag):
		return RefusedReserved, nil
	}
	c.starting = true
	return "", nil
}

func (s *Simulator) releaseStart(connectorID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.connectors[connectorID]; ok {
		c.starting = false
	}
}

// startOutcome is what runStart tells its caller about the CSMS's part.
type startOutcome struct {
	// started is true when a session is running: the CSMS accepted it, or
	// the station is offline and went ahead under a placeholder id.
	started bool
	// status is the idTagInfo.status of the StartTransaction.conf, "" when
	// there was none (queued offline, or the call failed).
	status string
	// transactionID is the id the CSMS assigned, 0 when started offline.
	transactionID int
}

// runStart opens a session and reports it, as a station does once a car is
// actually drawing power. The caller holds the connector's claim (see
// claimStart), which runStart always ends.
//
// The session opens under a placeholder id before StartTransaction goes out,
// so that its meter stream and its stop can refer to it whether or not the
// CSMS can be reached. With Reconnect and no connection, it simply goes on
// under the placeholder, and the queued StartTransaction's answer brings the
// real id later (see assignLocked). If the CSMS answers at once, the session
// has the CSMS's id by the time this returns, or is ended if the CSMS
// refused it: OCPP 1.6 section 3.5.4 (StopTransactionOnInvalidId, default
// true) has the station stop a transaction whose StartTransaction.conf is
// not Accepted, so a StopTransaction with reason DeAuthorized follows, the
// same as for a session started offline (see deauthorizeLocked).
func (s *Simulator) runStart(ctx context.Context, connectorID int, idTag string) (startOutcome, error) {
	var out startOutcome

	s.mu.Lock()
	c := s.connectors[connectorID]
	s.mu.Unlock()

	// Preparing first: a car is connected but no energy flows yet.
	if err := s.SetConnectorStatus(ctx, connectorID, v16.StatusPreparing); err != nil {
		s.releaseStart(connectorID)
		return out, err
	}

	s.callMu.Lock()
	s.mu.Lock()
	localID := s.nextLocalID
	s.nextLocalID--
	now := s.opts.Now()
	req := &v16.StartTransactionReq{
		ConnectorID: connectorID,
		IDTag:       idTag,
		MeterStart:  c.meter.register(),
		Timestamp:   now.UTC().Format(time.RFC3339),
	}
	// Starting a session consumes any reservation held on the connector. The
	// station says which one only if the session is for the reserved tag
	// (OCPP 1.6 section 5.13: "if a transaction for the reserved idTag is
	// started"); a start for another tag does not redeem it, and the CSMS is
	// not told it did. IdToken is a CiString (section 7.15), so tags compare
	// case-insensitively.
	reservationID := c.reservationID
	if reservationID != 0 && strings.EqualFold(idTag, c.reservedTag) {
		req.ReservationID = &reservationID
	}
	c.transactionID = localID
	c.idTag = idTag
	c.starting = false
	c.reservationID = 0
	c.meter.begin(now)
	s.startMeterLocked(connectorID, c)
	s.mu.Unlock()

	m := &txMessage{action: v16.ActionStartTransaction, start: req, localID: localID}
	s.deliverTxLocked(ctx, m)

	// Read the outcome while still holding the CALL slot: once it is free, a
	// redial may replay the queue and settle the message behind our back. A
	// message still queued is the replay's from here on, and the session
	// goes on without waiting for it. Its status is set in the same breath,
	// so that a replay that gives the session up cannot be overwritten by
	// this return reporting it Charging.
	s.mu.Lock()
	answered, answer, err := m.answered, m.answer, m.err
	queued := !answered && err == nil
	if queued {
		m.detached = true
		c.status = v16.StatusCharging
	}
	s.mu.Unlock()

	var conf v16.StartTransactionConf
	if err == nil && !queued {
		if err = decodeInto(answer, &conf); err != nil {
			err = fmt.Errorf("response: %w", err)
		}
	}
	if !queued && err == nil && conf.IDTagInfo.Status != v16.AuthAccepted {
		// Still under the CALL slot, so that no sample of this session can
		// follow its StopTransaction.
		s.deauthorizeStartLocked(ctx, connectorID, reservationID, conf)
	}
	s.callMu.Unlock()

	if queued {
		s.log.Info("transaction started offline",
			"connector", connectorID, "placeholder_id", localID, "id_tag", idTag)
		out.started = true
		return out, nil
	}

	if err != nil {
		s.undoStart(connectorID, reservationID)
		return out, fmt.Errorf("StartTransaction: %w", err)
	}
	out.status = conf.IDTagInfo.Status
	if conf.IDTagInfo.Status != v16.AuthAccepted {
		s.log.Warn("csms refused the token", "id_tag", idTag, "status", conf.IDTagInfo.Status)
		return out, s.SetConnectorStatus(ctx, connectorID, v16.StatusAvailable)
	}

	out.started, out.transactionID = true, conf.TransactionID
	s.log.Info("transaction started",
		"connector", connectorID, "transaction_id", conf.TransactionID, "id_tag", idTag)
	return out, s.SetConnectorStatus(ctx, connectorID, v16.StatusCharging)
}

// deauthorizeStartLocked ends the session whose StartTransaction the CSMS
// answered with an idTagInfo that is not Accepted: the connector goes back to
// idle, still holding its reservation, and a StopTransaction for the id the
// CSMS assigned (cpms answers an unknown tag with 0) says so, with reason
// DeAuthorized. The caller holds callMu.
func (s *Simulator) deauthorizeStartLocked(ctx context.Context, connectorID, reservationID int, conf v16.StartTransactionConf) {
	s.mu.Lock()
	c := s.connectors[connectorID]
	meterStop := c.meter.register()
	s.mu.Unlock()
	s.undoStart(connectorID, reservationID)

	s.log.Warn("csms did not accept the token; ending the session",
		"connector", connectorID, "transaction_id", conf.TransactionID, "status", conf.IDTagInfo.Status)
	m := &txMessage{action: v16.ActionStopTransaction, stop: &v16.StopTransactionReq{
		TransactionID: conf.TransactionID,
		MeterStop:     meterStop,
		Timestamp:     s.opts.Now().UTC().Format(time.RFC3339),
		Reason:        "DeAuthorized",
	}}
	s.deliverTxLocked(ctx, m)
	if m.err != nil {
		s.log.Warn("sending the StopTransaction of a refused session", "error", m.err)
	}
}

// undoStart closes a session the CSMS did not open, leaving the connector as
// it was before: idle, and still holding its reservation.
func (s *Simulator) undoStart(connectorID, reservationID int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c := s.connectors[connectorID]
	stopMeterLocked(c)
	c.transactionID = 0
	c.idTag = ""
	c.reservationID = reservationID
	s.clearTxProfilesLocked(connectorID)
}

// stopTransaction closes a session and reports it. idTag, when not empty, is
// the tag that asked for the stop and goes into the StopTransaction.
func (s *Simulator) stopTransaction(ctx context.Context, connectorID int, reason, idTag string) (int, error) {
	txID, err := s.sendStopTransaction(ctx, connectorID, reason, idTag)
	if err != nil {
		return 0, err
	}

	// A session stopped before the CSMS numbered it has only the placeholder.
	var shown any = txID
	if txID < 0 {
		shown = "pending"
	}
	s.log.Info("transaction stopped",
		"connector", connectorID, "transaction_id", shown, "reason", reason)

	// Finishing, then free: the cable is still in before the driver takes it.
	if err := s.SetConnectorStatus(ctx, connectorID, v16.StatusFinishing); err != nil {
		return txID, err
	}
	return txID, s.SetConnectorStatus(ctx, connectorID, v16.StatusAvailable)
}

// sendStopTransaction ends the session's meter stream and sends
// StopTransaction, or queues it while offline.
//
// It holds the CALL slot from before the meter is read until the answer, the
// same slot a meter sample holds, so that no sample of this session can go
// out after its StopTransaction.
func (s *Simulator) sendStopTransaction(ctx context.Context, connectorID int, reason, idTag string) (int, error) {
	s.callMu.Lock()
	defer s.callMu.Unlock()

	s.mu.Lock()
	c, ok := s.connectors[connectorID]
	if !ok || c.transactionID == 0 {
		s.mu.Unlock()
		return 0, fmt.Errorf("no transaction on connector %d", connectorID)
	}
	txID := c.transactionID
	metered := c.stopMeter != nil || c.meter.streamed
	stopMeterLocked(c)
	if !metered {
		// Nothing was streamed, so stand in for energy delivered, so the
		// meter still moves across a session.
		c.meter.mWh += legacyStopMWh
	}
	// With a stream, meterStop is the last reading the CSMS was sent. The
	// energy since that sample is not counted, as on a station whose register
	// is read when it samples.
	meterStop := c.meter.register()
	c.transactionID = 0
	c.idTag = ""
	s.clearTxProfilesLocked(connectorID)
	s.mu.Unlock()

	m := &txMessage{action: v16.ActionStopTransaction, stop: &v16.StopTransactionReq{
		TransactionID: txID,
		MeterStop:     meterStop,
		Timestamp:     s.opts.Now().UTC().Format(time.RFC3339),
		IDTag:         idTag,
		Reason:        reason,
	}}
	s.deliverTxLocked(ctx, m)
	if m.err != nil {
		return 0, fmt.Errorf("StopTransaction: %w", m.err)
	}
	// Queued or delivered, the id is the one the message carried when it
	// was made; a queued stop of an offline session takes the CSMS's id later.
	return txID, nil
}

// StartTransaction begins a session locally, standing in for someone holding
// a card to the reader.
func (s *Simulator) StartTransaction(ctx context.Context, connectorID int) error {
	return s.startTransaction(ctx, connectorID, s.opts.IDTag)
}

// StopTransaction ends a session locally.
func (s *Simulator) StopTransaction(ctx context.Context, connectorID int) error {
	_, err := s.stopTransaction(ctx, connectorID, "Local", "")
	return err
}

// after runs a command's side effect once the response to that command has
// gone out, and tracks it so Close waits for it.
//
// It deliberately does not inherit the handler's context: that context belongs
// to the connection, but the work here must still complete if the caller of
// HandleCall returns first.
func (s *Simulator) after(_ context.Context, fn func(context.Context)) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		select {
		case <-time.After(s.settle):
		case <-s.done:
			return
		}
		fn(context.Background())
	}()
}

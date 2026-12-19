package simulator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	v16 "github.com/wolffseb/cli-cpms/internal/ocpp/v16"
)

// This file is the driver at the station: presenting a card, plugging in and
// unplugging, as opposed to the CSMS's remote commands in handlers.go. It is
// what lets a test (or `cpms simulate charger` with --stdin) exercise a CSMS's
// Authorize handling without a raw OCPP-J client.
//
// Every call here is safe to use from any goroutine, next to each other and
// next to the CSMS's commands: a connector is claimed for one start at a time
// (see claimStart), and every message goes out through the same one-CALL-at-
// a-time slot as the station's own.

// Refusal says why a local start or stop did not go ahead, without the
// CSMS having been asked about the session. The zero value means it did.
type Refusal string

// The reasons a local start or stop is refused. The first two are what the
// station knows by itself; the CSMS's own refusals are in the result's
// AuthorizeStatus and StartStatus.
const (
	// RefusedBusy: the connector already has a session, or is starting one.
	RefusedBusy Refusal = "connector busy"
	// RefusedReserved: the connector is reserved for another idTag, which
	// OCPP 1.6 section 5.13 has the station refuse without asking.
	RefusedReserved Refusal = "connector reserved for another idTag"
	// RefusedNotAuthorized: the CSMS answered Authorize with an idTagInfo
	// that is not Accepted.
	RefusedNotAuthorized Refusal = "tag not authorized"
	// RefusedStart: the CSMS answered StartTransaction with an idTagInfo
	// that is not Accepted. The station ended the session again.
	RefusedStart Refusal = "start refused by the csms"
	// RefusedNoSession: there is no session on the connector to stop.
	RefusedNoSession Refusal = "no session on the connector"
)

// StartResult is what a local start did.
type StartResult struct {
	ConnectorID int
	// IDTag is the tag that was presented.
	IDTag string
	// AuthorizeStatus is the idTagInfo.status the CSMS answered Authorize
	// with, or "" when no Authorize was sent: StartWithTag does not send one,
	// and a refusal the station knows by itself comes first.
	AuthorizeStatus string
	// StartStatus is the idTagInfo.status of the StartTransaction.conf, or ""
	// when none came back: no StartTransaction was sent, or the station is
	// offline and it is queued.
	StartStatus string
	// Started is true when a session is running. Started offline, with
	// Reconnect, it is true while TransactionID is still 0.
	Started bool
	// TransactionID is the id the CSMS assigned to the running session, 0
	// when there is none or the CSMS has not numbered it yet.
	TransactionID int
	// Refusal is why nothing started, "" when Started.
	Refusal Refusal
}

// StopResult is what a local stop did.
type StopResult struct {
	ConnectorID int
	// IDTag is the tag that was presented, "" for an unplug.
	IDTag string
	// AuthorizeStatus is the idTagInfo.status of the Authorize that checked a
	// tag other than the session's own, or "" when none was sent.
	AuthorizeStatus string
	// Stopped is true when the session was ended and StopTransaction sent
	// (or queued, offline).
	Stopped bool
	// TransactionID is the id of the session that was stopped; negative when
	// the CSMS never numbered it (a session stopped offline).
	TransactionID int
	// Reason is the StopTransaction reason that was sent: Local or
	// EVDisconnected.
	Reason string
	// Refusal is why nothing stopped, "" when Stopped.
	Refusal Refusal
}

// Tap stands in for a driver holding an RFID card to the reader of a
// connector: it sends Authorize for idTag, and only if the CSMS answers
// Accepted does the connector go to Preparing and StartTransaction follow
// (OCPP 1.6 sections 4.1 and 4.8). Any other answer leaves the connector as
// it was; it is in the result, not an error. An empty idTag is
// Options.IDTag.
//
// A connector that is busy, or reserved for another tag, is refused at once
// without asking the CSMS. The error is for what the station could not do:
// no such connector, no booted connection to Authorize on (a station has no
// local list here), or a failed call.
func (s *Simulator) Tap(ctx context.Context, connectorID int, idTag string) (StartResult, error) {
	return s.localStart(ctx, connectorID, idTag, true)
}

// StartWithTag is Tap without the Authorize: a station that does not check a
// tag first (local pre-authorization off) and leaves it to StartTransaction,
// whose idTagInfo it then honours. The CSMS refusing the tag there ends the
// session again with a StopTransaction of reason DeAuthorized, as OCPP 1.6
// section 3.5.4 has a station with StopTransactionOnInvalidId do.
//
// It also works while offline with Reconnect: the session starts under a
// placeholder id and the StartTransaction is queued.
func (s *Simulator) StartWithTag(ctx context.Context, connectorID int, idTag string) (StartResult, error) {
	return s.localStart(ctx, connectorID, idTag, false)
}

func (s *Simulator) localStart(ctx context.Context, connectorID int, idTag string, authorize bool) (StartResult, error) {
	if idTag == "" {
		idTag = s.opts.IDTag
	}
	res := StartResult{ConnectorID: connectorID, IDTag: idTag}
	if idTag == "" {
		return res, errors.New("simulator: no idTag to present")
	}

	refusal, err := s.claimStart(connectorID, idTag)
	if err != nil {
		return res, err
	}
	if refusal != "" {
		res.Refusal = refusal
		return res, nil
	}

	if authorize {
		status, err := s.authorize(ctx, idTag)
		if err != nil {
			s.releaseStart(connectorID)
			return res, err
		}
		res.AuthorizeStatus = status
		if status != v16.AuthAccepted {
			s.releaseStart(connectorID)
			s.log.Info("csms did not authorize the tag", "connector", connectorID, "id_tag", idTag, "status", status)
			res.Refusal = RefusedNotAuthorized
			return res, nil
		}
	}

	out, err := s.runStart(ctx, connectorID, idTag)
	res.Started, res.StartStatus, res.TransactionID = out.started, out.status, out.transactionID
	if out.status != "" && out.status != v16.AuthAccepted {
		res.Refusal = RefusedStart
	}
	return res, err
}

// authorize sends Authorize for idTag and returns the idTagInfo status.
func (s *Simulator) authorize(ctx context.Context, idTag string) (string, error) {
	raw, err := s.call(ctx, v16.ActionAuthorize, v16.AuthorizeReq{IDTag: idTag})
	if err != nil {
		return "", fmt.Errorf("simulator: Authorize: %w", err)
	}
	var conf v16.AuthorizeConf
	if err := decodeInto(raw, &conf); err != nil {
		return "", fmt.Errorf("simulator: Authorize response: %w", err)
	}
	return conf.IDTagInfo.Status, nil
}

// StopWithTag stands in for a driver presenting a card to end the session on
// a connector: StopTransaction with reason Local and the tag as idTag
// (OCPP 1.6 section 4.10). The session's own tag stops it without asking
// anyone; another tag is checked with Authorize first (parentIdTag groups
// are not modelled) and a refusal leaves the session running. An empty idTag
// is the session's own.
func (s *Simulator) StopWithTag(ctx context.Context, connectorID int, idTag string) (StopResult, error) {
	res := StopResult{ConnectorID: connectorID, IDTag: idTag, Reason: "Local"}

	s.mu.Lock()
	c, ok := s.connectors[connectorID]
	var running string
	if ok && c.transactionID != 0 {
		running = c.idTag
	}
	s.mu.Unlock()
	switch {
	case !ok:
		return res, fmt.Errorf("simulator: no connector %d", connectorID)
	case running == "":
		res.Refusal = RefusedNoSession
		return res, nil
	}

	if idTag == "" {
		idTag = running
		res.IDTag = idTag
	}
	if !strings.EqualFold(idTag, running) {
		status, err := s.authorize(ctx, idTag)
		if err != nil {
			return res, err
		}
		res.AuthorizeStatus = status
		if status != v16.AuthAccepted {
			res.Refusal = RefusedNotAuthorized
			return res, nil
		}
	}

	txID, err := s.stopTransaction(ctx, connectorID, "Local", idTag)
	res.Stopped, res.TransactionID = err == nil || txID != 0, txID
	return res, err
}

// Unplug stands in for a driver pulling the cable out of a charging
// connector: StopTransaction with reason EVDisconnected, then Finishing and
// Available.
func (s *Simulator) Unplug(ctx context.Context, connectorID int) (StopResult, error) {
	res := StopResult{ConnectorID: connectorID, Reason: "EVDisconnected"}

	s.mu.Lock()
	c, ok := s.connectors[connectorID]
	running := ok && c.transactionID != 0
	s.mu.Unlock()
	switch {
	case !ok:
		return res, fmt.Errorf("simulator: no connector %d", connectorID)
	case !running:
		res.Refusal = RefusedNoSession
		return res, nil
	}

	txID, err := s.stopTransaction(ctx, connectorID, "EVDisconnected", "")
	res.Stopped, res.TransactionID = err == nil || txID != 0, txID
	return res, err
}

// WaitOnline blocks until the station is booted and connected, which is when
// the calls above can reach the CSMS. It fails if ctx ends or the simulator
// stops first. With Reconnect it also waits through an outage.
func (s *Simulator) WaitOnline(ctx context.Context) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if s.onlineConn() != nil {
			return nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return errClosed
		}
	}
}

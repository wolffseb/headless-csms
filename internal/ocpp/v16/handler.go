// Package v16 implements the OCPP 1.6-J message set: the payload shapes and
// the adapter that turns inbound messages into domain state changes.
//
// Everything version-specific about OCPP 1.6 lives here. The transport in
// internal/ocpp/csms knows none of it, which is what lets OCPP 2.0.1 arrive
// later as a sibling package.
package v16

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpp"
)

// Handler processes inbound OCPP 1.6-J calls.
type Handler struct {
	cfg  *config.Config
	core *core.Service
	log  *slog.Logger
	now  func() time.Time
}

// Option customises a Handler.
type Option func(*Handler)

// WithClock replaces the clock, so tests can assert on exact timestamps.
func WithClock(now func() time.Time) Option {
	return func(h *Handler) { h.now = now }
}

// NewHandler builds the 1.6 adapter.
func NewHandler(cfg *config.Config, svc *core.Service, log *slog.Logger, opts ...Option) *Handler {
	h := &Handler{cfg: cfg, core: svc, log: log, now: time.Now}
	if h.log == nil {
		h.log = slog.Default()
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// Version reports the OCPP version this handler speaks.
func (h *Handler) Version() ocpp.Version { return ocpp.Version16 }

// HandleCall dispatches one inbound message.
func (h *Handler) HandleCall(ctx context.Context, cpID, action string, payload json.RawMessage) (any, *ocpp.RPCError) {
	switch action {
	case ActionBootNotification:
		return h.bootNotification(cpID, payload)
	case ActionHeartbeat:
		return h.heartbeat(cpID)
	case ActionStatusNotification:
		return h.statusNotification(cpID, payload)
	case ActionAuthorize:
		return h.authorize(ctx, cpID, payload)
	case ActionStartTransaction:
		return h.startTransaction(ctx, cpID, payload)
	case ActionStopTransaction:
		return h.stopTransaction(cpID, payload)
	case ActionMeterValues:
		return h.meterValues(cpID, payload)
	case ActionDataTransfer:
		return h.dataTransfer(cpID, payload)
	case ActionFirmwareStatusNotification, ActionDiagnosticsStatusNotification:
		return h.statusOnly(cpID, action, payload)
	default:
		return nil, ocpp.Errorf(ocpp.ErrNotImplemented, "action %q is not implemented", action)
	}
}

func (h *Handler) bootNotification(cpID string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[BootNotificationReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if rpcErr := req.validate(); rpcErr != nil {
		return nil, rpcErr
	}

	serial := req.ChargePointSerialNumber
	if serial == "" {
		serial = req.ChargeBoxSerialNumber
	}
	h.core.Booted(cpID, core.BootInfo{
		Vendor:          req.ChargePointVendor,
		Model:           req.ChargePointModel,
		SerialNumber:    serial,
		FirmwareVersion: req.FirmwareVersion,
	})

	return BootNotificationConf{
		Status:      "Accepted",
		CurrentTime: formatTime(h.now()),
		Interval:    h.heartbeatSeconds(cpID),
	}, nil
}

func (h *Handler) heartbeat(cpID string) (any, *ocpp.RPCError) {
	h.core.Heartbeat(cpID)
	return HeartbeatConf{CurrentTime: formatTime(h.now())}, nil
}

func (h *Handler) statusNotification(cpID string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[StatusNotificationReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if rpcErr := req.validate(); rpcErr != nil {
		return nil, rpcErr
	}

	h.core.SetConnectorStatus(cpID, req.ConnectorID, MapStatus(req.Status), req.ErrorCode)
	return emptyConf{}, nil
}

func (h *Handler) authorize(ctx context.Context, cpID string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[AuthorizeReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if req.IDTag == "" {
		return nil, missing("idTag")
	}

	h.core.Seen(cpID)
	// Connector 0: Authorize names none (OCPP 1.6 section 5.1).
	ok, until := h.core.AuthorizeTag(ctx, cpID, 0, req.IDTag)
	if !ok {
		h.log.Warn("rejecting unknown id tag", "charge_point", cpID, "id_tag", req.IDTag)
		return AuthorizeConf{IDTagInfo: IDTagInfo{Status: AuthInvalid}}, nil
	}
	return AuthorizeConf{IDTagInfo: acceptedUntil(until)}, nil
}

func (h *Handler) startTransaction(ctx context.Context, cpID string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[StartTransactionReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if rpcErr := req.validate(); rpcErr != nil {
		return nil, rpcErr
	}

	// The station's own timestamp is what identifies a message it sends again.
	at, stamped := h.now(), false
	if t, err := time.Parse(time.RFC3339, req.Timestamp); err == nil {
		at, stamped = t, true
	}
	start := core.TransactionStart{
		ConnectorID: req.ConnectorID,
		IDTag:       req.IDTag,
		MeterStart:  req.MeterStart,
		At:          at,
	}
	if req.ReservationID != nil {
		start.ReservationID = *req.ReservationID
	}

	// The same StartTransaction again, because the answer to the first never
	// reached the station: it gets the first one's id and answer, and nothing
	// is recorded twice.
	if stamped {
		if dup, found := h.core.DuplicateStart(cpID, start); found {
			h.core.Seen(cpID)
			h.log.Warn("the station sent a StartTransaction again; answering with the transaction it already has",
				"charge_point", cpID, "transaction_id", dup.ID, "id_tag", req.IDTag, "timestamp", req.Timestamp)
			txID, _ := strconv.Atoi(dup.ID)
			if dup.Refused {
				return StartTransactionConf{TransactionID: txID, IDTagInfo: IDTagInfo{Status: AuthInvalid}}, nil
			}
			// What the first answer said cannot be said again exactly: the
			// tag's end may have moved. A tag that is no longer vouched for
			// is Accepted until now, which the station's cache lets lapse at
			// once: the transaction exists, so the answer cannot be no.
			ok, until := h.core.TagAuthorisation(req.IDTag)
			if !ok {
				until = h.now()
			}
			return StartTransactionConf{TransactionID: txID, IDTagInfo: acceptedUntil(until)}, nil
		}
	}

	// A tag nobody vouches for, and the partner does not allow, is refused
	// with an Invalid idTagInfo rather than a CALLERROR: the message was
	// perfectly well formed, the answer is just no.
	ok, until := h.core.AuthorizeTag(ctx, cpID, req.ConnectorID, req.IDTag)

	// 1.6 transaction ids are integers the central system chooses. Core keeps
	// ids as strings, because 2.0.1's are strings the station chooses, so the
	// integer only exists on the wire.
	//
	// OCPP 1.6 has the CSMS assign one whatever it says about the tag: the
	// station's StopTransaction for a refused start (reason DeAuthorized, or
	// one replayed after an outage) names it. So a refusal gets an id too,
	// and is recorded as a transaction that never ran.
	txID := h.core.NextTransactionID()
	start.ID = strconv.Itoa(txID)
	if !ok {
		h.core.Seen(cpID)
		h.core.RefuseTransaction(cpID, start)
		h.log.Warn("refusing transaction for unknown id tag", "charge_point", cpID, "id_tag", req.IDTag,
			"transaction_id", txID)
		return StartTransactionConf{TransactionID: txID, IDTagInfo: IDTagInfo{Status: AuthInvalid}}, nil
	}
	h.core.StartTransaction(cpID, start)

	return StartTransactionConf{
		TransactionID: txID,
		IDTagInfo:     acceptedUntil(until),
	}, nil
}

// acceptedUntil is Accepted for a tag cpms vouches for until the given time;
// the zero time means for good, which has no expiryDate. The station caches
// every idTagInfo it is sent, and an Accepted without an expiryDate has no end
// (§7.27), so a tag that is only vouched for a while must say when it ends.
func acceptedUntil(until time.Time) IDTagInfo {
	info := IDTagInfo{Status: AuthAccepted}
	if !until.IsZero() {
		info.ExpiryDate = formatTime(until)
	}
	return info
}

func (h *Handler) stopTransaction(cpID string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[StopTransactionReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	at := parseTime(req.Timestamp, h.now())
	tx, ok := h.core.StopTransaction(cpID, strconv.Itoa(req.TransactionID), req.MeterStop, req.Reason, at)
	if ok && tx.Refused {
		h.log.Info("the station ended a transaction cpms refused",
			"charge_point", cpID, "transaction_id", req.TransactionID, "reason", req.Reason)
	}
	if !ok {
		// The spec has no way to say "no such transaction" here, and refusing
		// the message would make the charger retry forever, so it is
		// accepted. Nothing is recorded: cpms never saw the transaction start
		// (it ran while cpms had no state, or the start was never delivered),
		// so there is no Session to complete, and a Session or CDR made from a
		// stop alone would have no start time, token or EVSE: made-up data.
		// What the station reported is only in this log line (#44, gap 3).
		h.log.Warn("stop for unknown transaction; accepted, and nothing recorded",
			"charge_point", cpID, "transaction_id", req.TransactionID,
			"meter_stop", req.MeterStop, "timestamp", req.Timestamp, "reason", req.Reason, "id_tag", req.IDTag)
	}
	return StopTransactionConf{}, nil
}

func (h *Handler) meterValues(cpID string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[MeterValuesReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	var txID string
	if req.TransactionID != nil {
		txID = strconv.Itoa(*req.TransactionID)
	}
	// meterValue is a list: a station that was offline may batch what it
	// sampled. Each entry is a reading with its own time, which closes a
	// charging period of its own, so every one is recorded, oldest first (the
	// specification does not order them, and a period starts where the
	// previous one ended).
	values := slices.Clone(req.MeterValue)
	now := h.now()
	slices.SortStableFunc(values, func(a, b MeterValue) int {
		return parseTime(a.Timestamp, now).Compare(parseTime(b.Timestamp, now))
	})
	if len(values) == 0 {
		values = []MeterValue{{}}
	}
	for _, mv := range values {
		reading, skipped := meterReading([]MeterValue{mv}, now)
		for _, why := range skipped {
			h.log.Warn("skipping a meter value cpms cannot read",
				"charge_point", cpID, "connector_id", req.ConnectorID, "value", why)
		}
		h.core.RecordMeterValues(cpID, req.ConnectorID, txID, reading)
	}
	return emptyConf{}, nil
}

// summariseMeterValues renders the newest reading for the log and the TUI. The
// full sample set is not modelled: nothing in cpms bills, and the CDR module
// is explicitly out of scope.
func summariseMeterValues(values []MeterValue) string {
	if len(values) == 0 {
		return "no samples"
	}
	last := values[len(values)-1]
	if len(last.SampledValue) == 0 {
		return "no samples"
	}

	parts := make([]string, 0, len(last.SampledValue))
	for _, sv := range last.SampledValue {
		measurand := sv.Measurand
		if measurand == "" {
			// The 1.6 default when the field is absent.
			measurand = "Energy.Active.Import.Register"
		}
		parts = append(parts, fmt.Sprintf("%s=%s%s", measurand, sv.Value, sv.Unit))
	}
	return strings.Join(parts, " ")
}

func (h *Handler) dataTransfer(cpID string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[DataTransferReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	h.core.Seen(cpID)
	h.log.Info("rejecting vendor data transfer",
		"charge_point", cpID, "vendor_id", req.VendorID, "message_id", req.MessageID)
	// We implement no vendor extensions, and saying so is the correct answer.
	return DataTransferConf{Status: "Rejected"}, nil
}

func (h *Handler) statusOnly(cpID, action string, payload json.RawMessage) (any, *ocpp.RPCError) {
	req, rpcErr := decode[StatusOnlyReq](payload)
	if rpcErr != nil {
		return nil, rpcErr
	}

	h.core.Seen(cpID)
	h.log.Info("status notification", "charge_point", cpID, "action", action, "status", req.Status)
	return emptyConf{}, nil
}

// heartbeatSeconds is the interval the booting charger's own config asks for.
// The csms server only accepts configured ids, so the default is for a
// handler driven directly.
func (h *Handler) heartbeatSeconds(cpID string) int {
	d := config.DefaultHeartbeatInterval
	if ch, ok := h.cfg.ChargerByID(cpID); ok {
		d = ch.HeartbeatInterval.Duration()
	}
	return int(d.Seconds())
}

package socket

import (
	"encoding/json"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi/cdrs"
	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
	"github.com/wolffseb/cli-cpms/internal/ocpi/push"
	"github.com/wolffseb/cli-cpms/internal/ocpp"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// BuildStatus renders a core snapshot as the status a person or a script
// reads. It is a pure function so the JSON shape can be pinned by a test
// without a running station.
//
// Every timestamp is in UTC; the CLI converts to local time for display.
func BuildStatus(snap core.Snapshot, chargePointID string) Status {
	out := Status{
		ChargePoint: ChargePointStatus{ID: chargePointID, ChargingProfiles: []ChargingProfileStatus{}},
		EVSEs:       []EVSEStatus{},
	}

	cp, found := snap.ChargePoint(chargePointID)
	if !found {
		return out
	}

	out.ChargePoint = ChargePointStatus{
		ID:            cp.ID,
		Online:        cp.Online,
		LastSeen:      utcOrNil(cp.LastSeen),
		Vendor:        cp.Boot.Vendor,
		Model:         cp.Boot.Model,
		Firmware:      cp.Boot.FirmwareVersion,
		StationStatus: string(cp.StationStatus),

		ChargingProfiles: []ChargingProfileStatus{},
	}
	if d := cp.LastDisconnect; !d.At.IsZero() {
		out.ChargePoint.LastDisconnect = &DisconnectStatus{At: d.At.UTC(), Reason: d.Reason}
	}
	if m := cp.StationReading; m != nil {
		meter := meterStatus(*m)
		out.ChargePoint.Meter = &meter
	}

	reservations := make(map[string]core.Reservation, len(cp.Reservations))
	for _, r := range cp.Reservations {
		reservations[r.EVSEUID] = r
	}
	transactions := make(map[string]core.Transaction)
	for _, tx := range cp.Transactions {
		if tx.Active() {
			transactions[tx.EVSEUID] = tx
		}
	}

	profiles := make(map[string][]ChargingProfileStatus)
	for _, p := range cp.ChargingProfiles {
		if p.EVSEUID == "" {
			out.ChargePoint.ChargingProfiles = append(out.ChargePoint.ChargingProfiles, profileStatus(p))
			continue
		}
		profiles[p.EVSEUID] = append(profiles[p.EVSEUID], profileStatus(p))
	}

	for _, e := range cp.EVSEs {
		row := EVSEStatus{UID: e.UID, Status: string(e.Status), ErrorCode: e.ErrorCode, ChargingProfiles: profiles[e.UID]}
		if row.ChargingProfiles == nil {
			row.ChargingProfiles = []ChargingProfileStatus{}
		}
		if r, ok := reservations[e.UID]; ok {
			row.Reservation = &ReservationStatus{
				ID: r.ID, IDTag: r.IDTag, ExpiresAt: r.ExpiresAt.UTC(), State: string(r.Status),
			}
		}
		if tx, ok := transactions[e.UID]; ok {
			row.Transaction = &TransactionStatus{ID: tx.ID, IDTag: tx.IDTag, StartedAt: tx.StartedAt.UTC()}
		}
		if m := e.Reading; m != nil {
			row.MeterStatus = meterStatus(*m)
		}
		out.EVSEs = append(out.EVSEs, row)
	}
	return out
}

// meterStatus renders a core meter reading, its times in UTC.
func meterStatus(m core.MeterReading) MeterStatus {
	return MeterStatus{
		PowerW: m.PowerW, CurrentA: m.CurrentA,
		PowerOfferedW: m.PowerOfferedW, CurrentOfferedA: m.CurrentOfferedA,
		ReadingAt: utcOrNil(m.At),
		PowerAt:   utcOrNil(m.PowerAt), CurrentAt: utcOrNil(m.CurrentAt),
		PowerOfferedAt: utcOrNil(m.PowerOfferedAt), CurrentOfferedAt: utcOrNil(m.CurrentOfferedAt),
	}
}

// BuildOCPIStatus renders the OCPI registration for status, without its
// token. A nil registration is "not registered".
func BuildOCPIStatus(reg *state.OCPIRegistration) OCPIStatus {
	if reg == nil {
		return OCPIStatus{}
	}
	out := OCPIStatus{Registered: true, Party: credentials.Party(reg), Since: utcOrNil(reg.RegisteredAt)}
	if url, ok := credentials.PushEndpoint(reg); ok {
		out.PushEndpoint = url
	}
	return out
}

// BuildPushStatus renders the status push's health for status.
func BuildPushStatus(st push.Status) *PushStatus {
	return &PushStatus{
		LastSuccess: utcOrNil(st.LastSuccess),
		LastError:   st.LastError,
		LastErrorAt: utcOrNil(st.LastErrorAt),
		Pending:     st.Pending,
	}
}

// BuildCDRStatus renders the CDR sender's health for status. It is nil while
// there is nothing to report: no CDR yet, so status looks as it always did.
func BuildCDRStatus(st cdrs.Status) *CDRStatus {
	if st.Pending == 0 && st.Rejected == 0 && st.LastSuccess.IsZero() && st.LastError == "" {
		return nil
	}
	return &CDRStatus{
		Pending: st.Pending, Rejected: st.Rejected,
		LastSuccess: utcOrNil(st.LastSuccess),
		LastError:   st.LastError,
		LastErrorAt: utcOrNil(st.LastErrorAt),
	}
}

// BuildFaults renders what the fault switch has armed; nil when nothing is.
func BuildFaults(armed []fault.Armed) []FaultArmed {
	if len(armed) == 0 {
		return nil
	}
	out := make([]FaultArmed, len(armed))
	for i, a := range armed {
		out[i] = FaultArmed{Module: string(a.Module), Mode: string(a.Mode), Remaining: a.Remaining, Sent: a.Sent}
	}
	return out
}

// BuildCDRSummary renders a CDR for `cpms cdr list`.
func BuildCDRSummary(c core.CDR) CDRSummary {
	taxes := c.TotalCost.Total() - c.TotalCost.BeforeTaxes
	return CDRSummary{
		ID: c.ID, SessionID: c.SessionID, State: string(c.Send.State), Attempts: c.Send.Attempts,
		LastAttemptAt: utcOrNil(c.Send.LastAttemptAt), LastError: c.Send.LastError, Unconfirmed: c.Send.Unconfirmed,
		Location: c.Send.Location, AcceptedAt: utcOrNil(c.Send.AcceptedAt),
		Credit: c.Credit, CreditReferenceID: c.CreditReferenceID,
		StartDateTime: c.StartedAt.UTC(), EndDateTime: c.EndedAt.UTC(), Currency: c.Currency,
		TotalEnergy: json.Number(config.FormatDecimal(int64(c.TotalEnergyWh) * 10)),
		TotalCost: CDRCost{
			BeforeTaxes: json.Number(config.FormatDecimal(c.TotalCost.BeforeTaxes)),
			Taxes:       json.Number(config.FormatDecimal(taxes)),
			Total:       json.Number(config.FormatDecimal(c.TotalCost.Total())),
		},
		LastUpdated: c.LastUpdated.UTC(),
	}
}

func utcOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// BuildProbe renders a probe report, with the identity the station gave at
// boot, as the result a person or a script reads. Like BuildStatus it is a
// pure function, so its JSON shape can be pinned without a station.
func BuildProbe(report ocpp.ProbeReport, snap core.Snapshot, chargePointID string) ProbeResult {
	out := ProbeResult{
		ChargePoint:  ProbeChargePoint{ID: chargePointID, OCPPVersion: string(report.Version)},
		Features:     make([]ProbeFeature, 0, len(report.Features)),
		Capabilities: make([]ProbeCapability, 0, len(ocpp.AllCapabilities())),
		Settings:     make([]ProbeSetting, 0, len(report.Settings)),
		Raw:          make([]ProbeRawKey, 0, len(report.Raw)),
		Connectors:   report.Connectors,
	}
	if cp, ok := snap.ChargePoint(chargePointID); ok {
		out.ChargePoint.Vendor = cp.Boot.Vendor
		out.ChargePoint.Model = cp.Boot.Model
		out.ChargePoint.SerialNumber = cp.Boot.SerialNumber
		out.ChargePoint.Firmware = cp.Boot.FirmwareVersion
	}

	for _, f := range report.Features {
		grants := make([]string, 0, len(f.Grants))
		for _, g := range f.Grants {
			grants = append(grants, string(g))
		}
		out.Features = append(out.Features, ProbeFeature{Name: f.Name, Support: string(f.Support), Grants: grants, Assumed: f.Assumed, Note: f.Note})
	}
	for _, c := range ocpp.AllCapabilities() {
		out.Capabilities = append(out.Capabilities, ProbeCapability{Name: string(c), Support: string(report.Support(c))})
	}
	for _, s := range report.Settings {
		out.Settings = append(out.Settings, ProbeSetting{Name: s.Name, Value: s.Value, Reported: s.Reported, Meaning: s.Meaning})
	}
	if d := report.HeartbeatInterval; d != nil {
		secs := int(d.Seconds())
		out.HeartbeatIntervalSeconds = &secs
	}
	for _, k := range report.Raw {
		out.Raw = append(out.Raw, ProbeRawKey{Key: k.Key, Value: k.Value, Readonly: k.Readonly})
	}
	return out
}

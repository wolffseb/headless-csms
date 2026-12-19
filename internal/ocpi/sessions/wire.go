package sessions

import (
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

// The OCPI Session as it goes over the wire (mod_sessions.asciidoc, "Session
// Object"). Optional fields that have no value are left out; kwh is never
// omitted, because zero is a value.

// session is the whole Session object, the body of a PUT.
type session struct {
	CountryCode            string   `json:"country_code"`
	PartyID                string   `json:"party_id"`
	ID                     string   `json:"id"`
	StartDateTime          string   `json:"start_date_time"`
	EndDateTime            string   `json:"end_date_time,omitempty"`
	KWh                    float64  `json:"kwh"`
	CdrToken               cdrToken `json:"cdr_token"`
	AuthMethod             string   `json:"auth_method"`
	AuthorizationReference string   `json:"authorization_reference,omitempty"`
	LocationID             string   `json:"location_id"`
	EVSEUID                string   `json:"evse_uid"`
	ConnectorID            string   `json:"connector_id"`
	Currency               string   `json:"currency"`
	// ChargingPeriods is always sent, as a list: a PUT replaces the periods
	// of the object the partner has, so an empty list means none.
	ChargingPeriods []period `json:"charging_periods"`
	Status          string   `json:"status"`
	LastUpdated     string   `json:"last_updated"`
}

// patch is a Session update: only what changes, and always last_updated.
type patch struct {
	// StartDateTime is sent only when it changed: it does when a reservation
	// becomes a charging session ("When a Session goes from PENDING to
	// ACTIVE, this field SHALL be updated to the moment the Session went to
	// ACTIVE": the same for RESERVATION, whose start is the reservation's).
	StartDateTime string  `json:"start_date_time,omitempty"`
	KWh           float64 `json:"kwh"`
	// ChargingPeriods are the periods to add; omitted when there are none,
	// which leaves the partner's list as it is.
	ChargingPeriods []period `json:"charging_periods,omitempty"`
	Status          string   `json:"status"`
	EndDateTime     string   `json:"end_date_time,omitempty"`
	LastUpdated     string   `json:"last_updated"`
}

type cdrToken struct {
	CountryCode string `json:"country_code"`
	PartyID     string `json:"party_id"`
	UID         string `json:"uid"`
	Type        string `json:"type"`
	ContractID  string `json:"contract_id"`
}

type period struct {
	StartDateTime string      `json:"start_date_time"`
	Dimensions    []dimension `json:"dimensions"`
}

type dimension struct {
	Type   string  `json:"type"`
	Volume float64 `json:"volume"`
}

func periodsOf(ps []core.SessionPeriod) []period {
	out := make([]period, len(ps))
	for i, p := range ps {
		dims := make([]dimension, len(p.Dimensions))
		for j, d := range p.Dimensions {
			dims[j] = dimension{Type: d.Type, Volume: d.Volume}
		}
		out[i] = period{StartDateTime: ocpi.FormatDateTimeMillis(p.Start), Dimensions: dims}
	}
	return out
}

// putOf is the whole session. se must be shareable, so it has a token.
func putOf(cfg *config.Config, se core.Session) session {
	t := se.Token
	out := session{
		CountryCode: cfg.OCPI.CountryCode, PartyID: cfg.OCPI.PartyID, ID: se.ID,
		StartDateTime: ocpi.FormatDateTimeMillis(se.StartedAt),
		KWh:           se.KWh(),
		CdrToken: cdrToken{
			CountryCode: t.CountryCode, PartyID: t.PartyID, UID: t.UID, Type: t.Type, ContractID: t.ContractID,
		},
		AuthMethod:             string(se.AuthMethod),
		AuthorizationReference: se.AuthorizationReference,
		LocationID:             se.LocationID, EVSEUID: se.EVSEUID, ConnectorID: se.OCPIConnectorID,
		Currency:        se.Currency,
		ChargingPeriods: periodsOf(se.Periods),
		Status:          string(se.Status),
		LastUpdated:     ocpi.FormatDateTimeMillis(se.LastUpdated),
	}
	if !se.EndedAt.IsZero() {
		out.EndDateTime = ocpi.FormatDateTimeMillis(se.EndedAt)
	}
	return out
}

// patchOf is what changed since the partner was sent the first sentPeriods
// periods of the session, and its start as sentStart.
func patchOf(se core.Session, sentPeriods int, sentStart time.Time) patch {
	out := patch{
		KWh: se.KWh(), Status: string(se.Status),
		LastUpdated: ocpi.FormatDateTimeMillis(se.LastUpdated),
	}
	if !se.StartedAt.Equal(sentStart) {
		out.StartDateTime = ocpi.FormatDateTimeMillis(se.StartedAt)
	}
	if sentPeriods < len(se.Periods) {
		out.ChargingPeriods = periodsOf(se.Periods[sentPeriods:])
	}
	if !se.EndedAt.IsZero() {
		out.EndDateTime = ocpi.FormatDateTimeMillis(se.EndedAt)
	}
	return out
}

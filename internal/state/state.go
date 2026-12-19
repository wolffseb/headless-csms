// Package state persists what cpms learns at runtime to state.json: the OCPI
// registration, the active reservations and transactions, the charging
// profiles the station accepted, and the id counters that keep reservation,
// transaction, remote-start and charging-profile ids from being reused.
//
// config.yaml is read-only to the tool; this is the only file cpms writes. The
// package imports nothing else from internal/, so any layer can use it without
// an import cycle. It holds plain DTOs: consumers map to and from their own
// domain types.
//
// A Store is safe for concurrent use within one process. It does not guard
// against a second cpms process writing the same file: the control socket is
// the single-instance guard, not this package.
package state

import "time"

// Version is the schema version this build reads and writes, and the only one
// it accepts.
//
// Every schema change bumps it, adding an optional field included: an older
// cpms that read a newer file would silently drop the fields it does not know
// on its next write, and refusing the file is better than losing data. Each
// bump ships with a migration from the previous version, so an upgraded cpms
// still reads the file the old one wrote.
//
// Version 2 added next_charging_profile_id and charging_profiles. A version 1
// file has neither, which decodes as a zero counter and no profiles: the
// migration is to read it and write it back as the current version.
//
// Version 3 added reservations[].response_registration. A version 2 file has
// none, which decodes as the zero time: the migration is the same as from 1.
//
// Version 4 added sessions (the OCPI Sessions module's history) and, on each
// reservation, token and authorization_reference. A version 3 file has
// neither, which decodes as no sessions and a reservation without a token:
// the migration is the same as from 1. A transaction that is active in an
// older file gets its session when core loads it.
//
// Version 5 added ocpi.token_c, the TOKEN_C cpms generated for the
// registration. A version 4 file has none, which decodes as "", and a
// registration without one accepts the configured ocpi.token_c as before: the
// migration is the same as from 1.
//
// Version 6 added cdrs (the OCPI CDRs and their send state). A version 5 file
// has none, which decodes as no CDRs: the migration is the same as from 1.
// Sessions that completed before the upgrade have no CDR: a CDR is sealed
// when a session completes.
//
// Version 7 added tokens (the OCPI Tokens module's cache of what the eMSP
// pushed). An older file has none, which decodes as an empty cache: the
// migration is the same as from 1.
const Version = 7

// State is the whole of state.json.
type State struct {
	Version           int               `json:"version"`
	OCPI              *OCPIRegistration `json:"ocpi,omitempty"` // nil = not registered
	NextReservationID int               `json:"next_reservation_id"`
	NextTransactionID int               `json:"next_transaction_id"`
	// NextRemoteStartID feeds the remoteStartId OCPP 2.0.1 requires on
	// RequestStartTransaction and echoes in TransactionEvent. 1.6 has no such
	// field, but the counter advances for every remote start regardless.
	NextRemoteStartID int `json:"next_remote_start_id"`
	// NextChargingProfileID feeds chargingProfileId: a profile with the id
	// of one already installed replaces it at the station, so ids are never
	// reused.
	NextChargingProfileID int           `json:"next_charging_profile_id"`
	Reservations          []Reservation `json:"reservations"` // active only
	Transactions          []Transaction `json:"transactions"` // active only: this is not a history
	// ChargingProfiles are the profiles the station accepted, as sent. The
	// station is the source of truth: it may have dropped them since, for
	// instance on a reboot.
	ChargingProfiles []ChargingProfile `json:"charging_profiles"`
	// Sessions are the OCPI sessions: every active one, and the most recent
	// completed ones (see core.MaxCompletedSessions). Unlike Transactions
	// this is a history, which the Sessions sender interface serves from.
	Sessions []Session `json:"sessions"`
	// CDRs are the OCPI CDRs sealed from completed sessions, with their send
	// state: every one still being sent, and the newest settled ones (see
	// core.MaxSettledCDRs). They are kept because a CDR can be resent, can be
	// credited, and is served to a partner that pulls them.
	CDRs []CDR `json:"cdrs"`
	// Tokens are the OCPI tokens the partner pushed, oldest write first (see
	// core.MaxTokens).
	Tokens []Token `json:"tokens"`
}

// OCPIRegistration is what the counterparty told us during the credentials
// handshake.
type OCPIRegistration struct {
	RegisteredAt time.Time `json:"registered_at"`
	TokenB       string    `json:"token_b"` // theirs; we send it on every request to them
	// TokenC is ours, generated for this registration (and replaced on every
	// update); the partner authenticates with it. Empty when cpms hands out
	// the configured ocpi.token_c instead.
	TokenC      string      `json:"token_c,omitempty"`
	VersionsURL string      `json:"versions_url"`
	Version     string      `json:"version"` // e.g. "2.3.0"
	Endpoints   []Endpoint  `json:"endpoints"`
	Roles       []PartyRole `json:"roles"` // from their credentials object
}

// Endpoint is one module endpoint the counterparty exposes.
type Endpoint struct {
	Identifier string `json:"identifier"`
	Role       string `json:"role"`
	URL        string `json:"url"`
}

// PartyRole is one role the counterparty registered with.
type PartyRole struct {
	CountryCode string `json:"country_code"`
	PartyID     string `json:"party_id"`
	Role        string `json:"role"`
}

// Reservation is an active reservation.
type Reservation struct {
	ID                int       `json:"id"`                            // OCPP-side id, unique, never reused
	OCPIReservationID string    `json:"ocpi_reservation_id,omitempty"` // when it came in over OCPI
	ChargePointID     string    `json:"charge_point_id"`
	EVSEUID           string    `json:"evse_uid"`
	IDTag             string    `json:"id_tag"`
	ExpiresAt         time.Time `json:"expires_at"`
	CreatedAt         time.Time `json:"created_at"`
	Source            string    `json:"source"`                 // "cli", "tui" or "ocpi"
	ResponseURL       string    `json:"response_url,omitempty"` // OCPI CommandResult target
	// ResponseRegistration is the registered_at of the partner registration
	// ResponseURL belongs to; results go there only while it is still current.
	ResponseRegistration time.Time `json:"response_registration,omitzero"`
	// Token is the OCPI token a RESERVE_NOW carried, and AuthorizationReference
	// the reference the eMSP gave with it: the session that redeems the
	// reservation carries both.
	Token                  *CdrToken `json:"token,omitempty"`
	AuthorizationReference string    `json:"authorization_reference,omitempty"`
}

// CdrToken is the OCPI CdrToken (the identity of the token a session was
// started with).
type CdrToken struct {
	CountryCode string `json:"country_code"`
	PartyID     string `json:"party_id"`
	UID         string `json:"uid"`
	Type        string `json:"type"`
	ContractID  string `json:"contract_id"`
}

// Token is an OCPI Token the partner pushed, as the Tokens receiver stored
// it. Optional fields without a value are left out.
type Token struct {
	CountryCode        string          `json:"country_code"`
	PartyID            string          `json:"party_id"`
	UID                string          `json:"uid"`
	Type               string          `json:"type"`
	ContractID         string          `json:"contract_id"`
	VisualNumber       string          `json:"visual_number,omitempty"`
	Issuer             string          `json:"issuer"`
	GroupID            string          `json:"group_id,omitempty"`
	Valid              bool            `json:"valid"`
	Whitelist          string          `json:"whitelist"`
	Language           string          `json:"language,omitempty"`
	DefaultProfileType string          `json:"default_profile_type,omitempty"`
	EnergyContract     *EnergyContract `json:"energy_contract,omitempty"`
	LastUpdated        time.Time       `json:"last_updated"`
}

// EnergyContract is the OCPI EnergyContract of a Token.
type EnergyContract struct {
	SupplierName string `json:"supplier_name"`
	ContractID   string `json:"contract_id,omitempty"`
}

// Session is an OCPI session, as core keeps it.
type Session struct {
	// ID is the OCPI Session.id.
	ID            string `json:"id"`
	ChargePointID string `json:"charge_point_id"`
	// TransactionID is the OCPP transaction the session is for.
	TransactionID string `json:"transaction_id"`
	EVSEUID       string `json:"evse_uid"`
	ConnectorID   int    `json:"connector_id"`
	// LocationID and OCPIConnectorID are empty for an EVSE that is not in
	// config: such a session cannot be shared.
	LocationID      string `json:"location_id,omitempty"`
	OCPIConnectorID string `json:"ocpi_connector_id,omitempty"`
	Currency        string `json:"currency"`
	// Token is nil for a tag cpms knows only from its own config: there is
	// no eMSP token to name.
	Token                  *CdrToken `json:"cdr_token,omitempty"`
	AuthMethod             string    `json:"auth_method"`
	AuthorizationReference string    `json:"authorization_reference,omitempty"`
	StartedAt              time.Time `json:"started_at"`
	EndedAt                time.Time `json:"ended_at,omitzero"`
	MeterStartWh           int       `json:"meter_start_wh"`
	// EnergyWh is the energy of the session so far, in Wh: the sum of the
	// periods' energy.
	EnergyWh    int             `json:"energy_wh"`
	Status      string          `json:"status"`
	Periods     []SessionPeriod `json:"charging_periods"`
	LastUpdated time.Time       `json:"last_updated"`
	// BoundaryAt and BoundaryWh are where the next period starts: the time of
	// the newest reading that closed one, and the session's energy then.
	BoundaryAt time.Time `json:"boundary_at"`
	BoundaryWh int       `json:"boundary_wh"`
}

// SessionPeriod is one OCPI ChargingPeriod.
type SessionPeriod struct {
	Start      time.Time          `json:"start_date_time"`
	Dimensions []SessionDimension `json:"dimensions"`
}

// SessionDimension is one OCPI CdrDimension.
type SessionDimension struct {
	Type   string  `json:"type"`
	Volume float64 `json:"volume"`
}

// CDR is an OCPI CDR as core keeps it. Amounts are integers in ten-thousandths
// of the currency (OCPI numbers have 4 decimals), energy is in Wh and
// durations in hours in ten-thousandths, so that nothing in the file is a
// float.
type CDR struct {
	ID                     string      `json:"id"`
	SessionID              string      `json:"session_id"`
	CountryCode            string      `json:"country_code"`
	PartyID                string      `json:"party_id"`
	StartedAt              time.Time   `json:"start_date_time"`
	EndedAt                time.Time   `json:"end_date_time"`
	Token                  CdrToken    `json:"cdr_token"`
	AuthMethod             string      `json:"auth_method"`
	AuthorizationReference string      `json:"authorization_reference,omitempty"`
	Location               CDRLocation `json:"cdr_location"`
	Currency               string      `json:"currency"`
	Tariff                 CDRTariff   `json:"tariff"`
	Periods                []CDRPeriod `json:"charging_periods"`

	TotalCost      Price  `json:"total_cost"`
	TotalEnergyWh  int    `json:"total_energy_wh"`
	TotalEnergy    *Price `json:"total_energy_cost,omitempty"`
	TotalTimeE4    int64  `json:"total_time_e4"`
	TotalTime      *Price `json:"total_time_cost,omitempty"`
	TotalFixedCost *Price `json:"total_fixed_cost,omitempty"`

	Credit            bool      `json:"credit,omitempty"`
	CreditReferenceID string    `json:"credit_reference_id,omitempty"`
	LastUpdated       time.Time `json:"last_updated"`

	Send CDRSend `json:"send"`
}

// CDRSend is the send state of a CDR: "pending", "accepted" or "rejected".
type CDRSend struct {
	State         string    `json:"state"`
	Attempts      int       `json:"attempts"`
	LastAttemptAt time.Time `json:"last_attempt_at,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
	Unconfirmed   bool      `json:"unconfirmed,omitempty"`
	AcceptedAt    time.Time `json:"accepted_at,omitzero"`
	// Location is the URL of the CDR at the partner.
	Location string `json:"location,omitempty"`
}

// CDRLocation is the CdrLocation of a CDR.
type CDRLocation struct {
	ID                 string `json:"id"`
	Name               string `json:"name,omitempty"`
	Address            string `json:"address"`
	City               string `json:"city"`
	PostalCode         string `json:"postal_code,omitempty"`
	Country            string `json:"country"`
	Latitude           string `json:"latitude"`
	Longitude          string `json:"longitude"`
	EVSEUID            string `json:"evse_uid"`
	EVSEID             string `json:"evse_id"`
	ConnectorID        string `json:"connector_id"`
	ConnectorStandard  string `json:"connector_standard"`
	ConnectorFormat    string `json:"connector_format"`
	ConnectorPowerType string `json:"connector_power_type"`
}

// CDRTariff is the tariff a CDR was billed with: prices per unit excluding
// VAT, in ten-thousandths of the currency; VAT in ten-thousandths of a percent.
type CDRTariff struct {
	ID             string    `json:"id"`
	EnergyPrice    int64     `json:"energy_price"`
	TimePrice      int64     `json:"time_price"`
	FlatFee        int64     `json:"flat_fee"`
	VAT            int64     `json:"vat"`
	EnergyStepSize int       `json:"energy_step_size"`
	TimeStepSize   int       `json:"time_step_size"`
	LastUpdated    time.Time `json:"last_updated"`
}

// CDRPeriod is a charging period of a CDR.
type CDRPeriod struct {
	Start    time.Time `json:"start_date_time"`
	EnergyWh int       `json:"energy_wh"`
	TimeE4   int64     `json:"time_e4,omitempty"`
}

// Price is OCPI's Price, in ten-thousandths.
type Price struct {
	BeforeTaxes int64 `json:"before_taxes"`
	Taxes       []Tax `json:"taxes,omitempty"`
}

// Tax is OCPI's TaxAmount, in ten-thousandths.
type Tax struct {
	Name       string `json:"name"`
	Percentage int64  `json:"percentage"`
	Amount     int64  `json:"amount"`
}

// Transaction is an active charging transaction.
type Transaction struct {
	// ID is a string because OCPP 2.0.1 transaction ids are strings; 1.6's
	// integers are stored in decimal.
	ID            string    `json:"id"`
	ChargePointID string    `json:"charge_point_id"`
	EVSEUID       string    `json:"evse_uid"`
	ConnectorID   int       `json:"connector_id"`
	IDTag         string    `json:"id_tag"`
	MeterStart    int       `json:"meter_start"`
	StartedAt     time.Time `json:"started_at"`
	ReservationID int       `json:"reservation_id,omitempty"`
}

// ChargingProfile is a charging profile the station accepted, as cpms sent
// it.
type ChargingProfile struct {
	ID            int    `json:"id"`
	ChargePointID string `json:"charge_point_id"`
	// EVSEUID is "" for a profile on the whole station (connector 0 in 1.6).
	EVSEUID    string `json:"evse_uid"`
	Purpose    string `json:"purpose"` // "StationMax", "TxDefault" or "Tx"
	StackLevel int    `json:"stack_level"`
	Unit       string `json:"unit"` // "W" or "A"
	// Periods are the schedule's steps, as offsets from its start.
	Periods   []ChargingPeriod `json:"periods"`
	ValidFrom *time.Time       `json:"valid_from,omitempty"`
	ValidTo   *time.Time       `json:"valid_to,omitempty"`
	// TransactionID is set for a Tx profile: the session it ends with.
	TransactionID string    `json:"transaction_id,omitempty"`
	SetAt         time.Time `json:"set_at"`
	Source        string    `json:"source"` // "cli", "tui" or "ocpi"
}

// ChargingPeriod is one step of a recorded schedule.
type ChargingPeriod struct {
	StartSeconds int     `json:"start_s"`
	Limit        float64 `json:"limit"`
	Phases       *int    `json:"phases,omitempty"`
}

// empty is the state of a tool that has never written anything.
func empty() State {
	return State{
		Version: Version, Reservations: []Reservation{}, Transactions: []Transaction{},
		ChargingProfiles: []ChargingProfile{}, Sessions: []Session{}, CDRs: []CDR{}, Tokens: []Token{},
	}
}

// clone returns a deep copy, so no caller can reach the store's own slices.
func (s State) clone() State {
	out := s
	out.Reservations = append([]Reservation{}, s.Reservations...)
	out.Transactions = append([]Transaction{}, s.Transactions...)
	out.ChargingProfiles = make([]ChargingProfile, len(s.ChargingProfiles))
	for i, p := range s.ChargingProfiles {
		out.ChargingProfiles[i] = p.clone()
	}
	out.Sessions = make([]Session, len(s.Sessions))
	for i, se := range s.Sessions {
		out.Sessions[i] = se.clone()
	}
	out.CDRs = make([]CDR, len(s.CDRs))
	for i, c := range s.CDRs {
		out.CDRs[i] = c.clone()
	}
	for i, r := range s.Reservations {
		if r.Token != nil {
			t := *r.Token
			out.Reservations[i].Token = &t
		}
	}
	out.Tokens = make([]Token, len(s.Tokens))
	for i, t := range s.Tokens {
		out.Tokens[i] = t
		if t.EnergyContract != nil {
			e := *t.EnergyContract
			out.Tokens[i].EnergyContract = &e
		}
	}
	if s.OCPI != nil {
		reg := *s.OCPI
		reg.Endpoints = append([]Endpoint(nil), s.OCPI.Endpoints...)
		reg.Roles = append([]PartyRole(nil), s.OCPI.Roles...)
		out.OCPI = &reg
	}
	return out
}

// normalize puts a state into the one form the store keeps and writes: the
// current version, empty lists rather than null, and every timestamp in UTC.
// UTC also strips the monotonic clock reading, which JSON does not carry, so
// what is in memory compares equal to what a later Open reads back.
func (s *State) normalize() {
	s.Version = Version
	if s.Reservations == nil {
		s.Reservations = []Reservation{}
	}
	if s.Transactions == nil {
		s.Transactions = []Transaction{}
	}
	if s.ChargingProfiles == nil {
		s.ChargingProfiles = []ChargingProfile{}
	}
	for i := range s.ChargingProfiles {
		p := &s.ChargingProfiles[i]
		p.SetAt = p.SetAt.UTC()
		p.ValidFrom = utcPtr(p.ValidFrom)
		p.ValidTo = utcPtr(p.ValidTo)
		if p.Periods == nil {
			p.Periods = []ChargingPeriod{}
		}
	}
	for i := range s.Reservations {
		r := &s.Reservations[i]
		r.ExpiresAt = r.ExpiresAt.UTC()
		r.CreatedAt = r.CreatedAt.UTC()
		r.ResponseRegistration = r.ResponseRegistration.UTC()
	}
	for i := range s.Transactions {
		s.Transactions[i].StartedAt = s.Transactions[i].StartedAt.UTC()
	}
	if s.Sessions == nil {
		s.Sessions = []Session{}
	}
	for i := range s.Sessions {
		se := &s.Sessions[i]
		se.StartedAt = se.StartedAt.UTC()
		se.EndedAt = se.EndedAt.UTC()
		se.LastUpdated = se.LastUpdated.UTC()
		se.BoundaryAt = se.BoundaryAt.UTC()
		if se.Periods == nil {
			se.Periods = []SessionPeriod{}
		}
		for j := range se.Periods {
			se.Periods[j].Start = se.Periods[j].Start.UTC()
			if se.Periods[j].Dimensions == nil {
				se.Periods[j].Dimensions = []SessionDimension{}
			}
		}
	}
	if s.CDRs == nil {
		s.CDRs = []CDR{}
	}
	for i := range s.CDRs {
		c := &s.CDRs[i]
		c.StartedAt, c.EndedAt, c.LastUpdated = c.StartedAt.UTC(), c.EndedAt.UTC(), c.LastUpdated.UTC()
		c.Tariff.LastUpdated = c.Tariff.LastUpdated.UTC()
		c.Send.LastAttemptAt, c.Send.AcceptedAt = c.Send.LastAttemptAt.UTC(), c.Send.AcceptedAt.UTC()
		if c.Periods == nil {
			c.Periods = []CDRPeriod{}
		}
		for j := range c.Periods {
			c.Periods[j].Start = c.Periods[j].Start.UTC()
		}
	}
	if s.Tokens == nil {
		s.Tokens = []Token{}
	}
	for i := range s.Tokens {
		s.Tokens[i].LastUpdated = s.Tokens[i].LastUpdated.UTC()
	}
	if s.OCPI != nil {
		s.OCPI.RegisteredAt = s.OCPI.RegisteredAt.UTC()
	}
}

// clone deep-copies a profile: its periods and pointers.
func (p ChargingProfile) clone() ChargingProfile {
	out := p
	out.Periods = make([]ChargingPeriod, len(p.Periods))
	for i, period := range p.Periods {
		out.Periods[i] = period
		if period.Phases != nil {
			n := *period.Phases
			out.Periods[i].Phases = &n
		}
	}
	out.ValidFrom = utcPtr(p.ValidFrom)
	out.ValidTo = utcPtr(p.ValidTo)
	return out
}

// utcPtr copies a time pointer, in UTC.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// clone deep-copies a session: its token and periods.
func (se Session) clone() Session {
	out := se
	if se.Token != nil {
		t := *se.Token
		out.Token = &t
	}
	out.Periods = make([]SessionPeriod, len(se.Periods))
	for i, p := range se.Periods {
		out.Periods[i] = SessionPeriod{Start: p.Start, Dimensions: append([]SessionDimension{}, p.Dimensions...)}
	}
	return out
}

// clone deep-copies a CDR: its periods and prices.
func (c CDR) clone() CDR {
	out := c
	out.Periods = append([]CDRPeriod(nil), c.Periods...)
	out.TotalCost.Taxes = append([]Tax(nil), c.TotalCost.Taxes...)
	for _, p := range []**Price{&out.TotalEnergy, &out.TotalTime, &out.TotalFixedCost} {
		if *p != nil {
			cp := **p
			cp.Taxes = append([]Tax(nil), cp.Taxes...)
			*p = &cp
		}
	}
	return out
}

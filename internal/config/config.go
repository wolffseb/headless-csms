// Package config loads and validates cpms's single configuration file.
//
// The tool never writes this file. Everything cpms discovers at runtime —
// the OCPI credentials token the eMSP backend hands us, active reservations,
// last known EVSE status — belongs in state.json instead. Keeping the split
// strict means the operator can hand-edit config.yaml (comments and all)
// without the tool ever clobbering it.
package config

import (
	"strings"
	"time"
)

// Config is the fully parsed, validated configuration.
type Config struct {
	// Chargers are the stations served on the one OCPP listener. The loader
	// fills it from either `chargers:` or the singular `charger:`; no code
	// outside this package reads the singular form (see LegacyCharger).
	Chargers []Charger `yaml:"chargers"`
	// LegacyCharger is only the parse target of the singular `charger:` key.
	// The loader moves it into Chargers and sets it to nil.
	LegacyCharger *Charger `yaml:"charger"`
	Server        Server   `yaml:"server"`
	Auth          Auth     `yaml:"auth"`
	OCPI          OCPI     `yaml:"ocpi"`
	Location      Location `yaml:"location"`

	// ModTime is the config file's modification time, read once by Load. It
	// is when the static Location data last changed, so OCPI stamps the
	// connectors' last_updated with it. Parse leaves it zero.
	ModTime time.Time `yaml:"-"`

	// singular is set when Chargers came from the singular `charger:` key, so
	// validation errors keep naming `charger.…` instead of `chargers[0].…`.
	singular bool
}

// Charger describes the physical charging station we manage.
type Charger struct {
	// ID must match the charge point identity the station uses in its OCPP
	// WebSocket URL: ws://<host>:<port>/ocpp/<id>.
	ID string `yaml:"id"`
	// IP is used only for a reachability pre-check and for display. The OCPP
	// connection itself is dialled by the charger, not by us.
	IP string `yaml:"ip"`
	// OCPPVersion is the version we expect this station to speak.
	OCPPVersion string `yaml:"ocpp_version"`
	// HeartbeatInterval is the interval we hand the station in the
	// BootNotification response, telling it how often to check in.
	HeartbeatInterval Duration `yaml:"heartbeat_interval"`
	// HeartbeatTimeout is how long we tolerate silence before marking the
	// station offline. It must exceed HeartbeatInterval.
	HeartbeatTimeout Duration `yaml:"heartbeat_timeout"`
	// CallTimeout bounds how long an outbound OCPP request waits for the
	// station to answer.
	CallTimeout Duration `yaml:"call_timeout"`
}

// Server holds the two listeners cpms opens.
type Server struct {
	// OCPPBind is where we listen for the charger's WebSocket connection.
	OCPPBind string `yaml:"ocpp_bind"`
	// OCPIBind is where we serve the OCPI REST interface on the LAN.
	OCPIBind string `yaml:"ocpi_bind"`
}

// Auth holds local authorisation defaults.
type Auth struct {
	// DefaultIDTag is the RFID tag used when a command does not name one —
	// the RFID tag that redeems reservations.
	DefaultIDTag string `yaml:"default_id_tag"`
	// IDTags are further tags accepted on every charger, in addition to
	// DefaultIDTag.
	IDTags []string `yaml:"id_tags"`
}

// AcceptsIDTag reports whether tag is accepted: default_id_tag or one of
// id_tags, compared case-insensitively because OCPP idTags are (§7.15).
func (c *Config) AcceptsIDTag(tag string) bool {
	if strings.EqualFold(tag, c.Auth.DefaultIDTag) {
		return true
	}
	for _, t := range c.Auth.IDTags {
		if strings.EqualFold(tag, t) {
			return true
		}
	}
	return false
}

// AcceptedIDTags lists default_id_tag first, then id_tags, in config order.
func (c *Config) AcceptedIDTags() []string {
	return append([]string{c.Auth.DefaultIDTag}, c.Auth.IDTags...)
}

// OCPI configures our CPO-side OCPI 2.3.0 interface.
//
// TokenA bootstraps the handshake and is ours to choose, so it lives here.
// TOKEN_C, what the counterparty uses afterwards, is generated per
// registration and lives in state.json with the counterparty's own token,
// unless TokenC fixes it.
type OCPI struct {
	CountryCode string `yaml:"country_code"`
	PartyID     string `yaml:"party_id"`
	// PublicBaseURL is the OCPI root we advertise to the counterparty. It must
	// be reachable from their host, so it is not derived from OCPIBind.
	PublicBaseURL string `yaml:"public_base_url"`
	// TokenA is handed to the counterparty out of band to start registration.
	TokenA string `yaml:"token_a"`
	// TokenC, when set, is the TOKEN_C handed out on every registration and
	// update, instead of a newly generated one. That deviates from OCPI
	// ("the server must generate a new credentials token") and is off by
	// default; it is there for setups that want a TOKEN_C known in advance.
	TokenC string `yaml:"token_c"`
	// BusinessName is the business_details.name in our credentials. It is
	// optional because location.name usually serves, but a location name
	// ("Example Site") is not always the company's name.
	BusinessName string `yaml:"business_name"`
	// Currency is the ISO 4217 code of the currency of this CPO's sessions
	// (Session.currency). Optional, default EUR.
	Currency string `yaml:"currency"`
	// AuthorizeTimeout bounds the real-time authorization request cpms makes
	// to the partner while a station waits for its Authorize or
	// StartTransaction answer. Optional, default 5s.
	AuthorizeTimeout Duration `yaml:"authorize_timeout"`
	Push             Push     `yaml:"push"`
	// Tariff is the static tariff every session is billed with. Nil means
	// charging is free: CDRs then carry OCPI's Free of Charge tariff.
	Tariff *Tariff `yaml:"tariff"`
	CDRs   CDRs    `yaml:"cdrs"`
}

// Tariff is the one static tariff of the station, in the currency of
// ocpi.currency. It becomes an OCPI Tariff in every CDR
// (mod_tariffs.asciidoc, "Tariff Object"): one tariff element without
// restrictions, with a price component for each price that is set. Prices
// are per unit and exclude VAT; vat is added on top.
type Tariff struct {
	// ID is Tariff.id, a CiString(36).
	ID string `yaml:"id"`
	// EnergyPrice is per kWh. Zero is allowed.
	EnergyPrice Decimal `yaml:"energy_price"`
	// TimePrice is per hour of the session. Zero or unset: time is free.
	TimePrice Decimal `yaml:"time_price"`
	// FlatFee is charged once per session. Zero or unset: none.
	FlatFee Decimal `yaml:"flat_fee"`
	// VAT is the percentage added to every price, 0 to 100. Zero or unset:
	// no VAT applies.
	VAT Decimal `yaml:"vat"`
	// EnergyStepSize is PriceComponent.step_size of the energy price, in Wh
	// (the step_size multiplier of ENERGY). Unset means 1.
	EnergyStepSize int `yaml:"energy_step_size"`
	// TimeStepSize is step_size of the time price, in seconds (the multiplier
	// of TIME). Unset means 1.
	TimeStepSize int `yaml:"time_step_size"`
}

// CDRs tunes the CDR sender.
type CDRs struct {
	// MaxBackoff caps the wait between two attempts to send a CDR the partner
	// did not accept. The wait doubles from one second up to this.
	MaxBackoff Duration `yaml:"max_backoff"`
	// RequestTimeout bounds one POST of a CDR: a partner that has not
	// answered by then counts as not having answered, and the CDR is sent
	// again.
	RequestTimeout Duration `yaml:"request_timeout"`
}

// OCPIBusinessName is the name we register under: ocpi.business_name, else
// location.name, else our party ("DE*EXA"), because OCPI requires a name.
func (c *Config) OCPIBusinessName() string {
	name, _ := c.businessName()
	return name
}

// businessName is OCPIBusinessName plus the config key the name came from,
// so validation can point at the field to shorten. The key is empty for the
// party fallback, which no one wrote.
func (c *Config) businessName() (name, key string) {
	for _, src := range []struct{ key, value string }{
		{"ocpi.business_name", c.OCPI.BusinessName},
		{"location.name", c.Location.Name},
	} {
		if n := strings.TrimSpace(src.value); n != "" {
			return n, src.key
		}
	}
	return c.OCPI.CountryCode + "*" + c.OCPI.PartyID, ""
}

// Push tunes the outbound PATCH client that mirrors status changes to the
// registered counterparty.
type Push struct {
	// Debounce coalesces rapid status flapping into a single PATCH.
	Debounce Duration `yaml:"debounce"`
	// MaxRetries bounds the exponential backoff before a change is dropped.
	MaxRetries int `yaml:"max_retries"`
}

// Location is the static OCPI Location data. It is served verbatim; only the
// per-EVSE status is filled in live from the OCPP connection.
type Location struct {
	ID          string      `yaml:"id"`
	Name        string      `yaml:"name"`
	Address     string      `yaml:"address"`
	City        string      `yaml:"city"`
	PostalCode  string      `yaml:"postal_code"`
	Country     string      `yaml:"country"`
	Coordinates Coordinates `yaml:"coordinates"`
	// TimeZone is the IANA name of the location's zone, e.g. "Europe/Berlin".
	// OCPI requires it on every Location.
	TimeZone string `yaml:"time_zone"`
	// Publish is OCPI's publish flag. Unset means true: the partner may show
	// the location to its drivers. false would limit it to the tokens in
	// publish_allowed_to, which cpms does not send, so no driver would see it.
	Publish *bool  `yaml:"publish"`
	EVSEs   []EVSE `yaml:"evses"`
}

// IsPublished reports the OCPI publish flag; unset means true.
func (l Location) IsPublished() bool { return l.Publish == nil || *l.Publish }

// Coordinates are decimal degrees as strings, matching OCPI's wire format.
type Coordinates struct {
	Latitude  string `yaml:"latitude"`
	Longitude string `yaml:"longitude"`
}

// EVSE bridges the two addressing schemes: OCPI addresses an EVSE by UID,
// OCPP 1.6 addresses it by an integer connector id. The mapping is explicit
// here so that nothing anywhere else has to guess it.
type EVSE struct {
	UID string `yaml:"uid"`
	// Charger is the id of the charger this EVSE sits on. Optional with one
	// charger (the loader fills it in); required and must name a configured
	// charger otherwise.
	Charger         string `yaml:"charger"`
	EVSEID          string `yaml:"evse_id"`
	OCPPConnectorID int    `yaml:"ocpp_connector_id"`
	// Reservable advertises the OCPI RESERVABLE capability. Unset means true;
	// set it to false for a station without the Reservation feature profile,
	// which `cpms probe` reports.
	Reservable *bool       `yaml:"reservable"`
	Connectors []Connector `yaml:"connectors"`
}

// IsReservable reports whether the EVSE is advertised as RESERVABLE.
func (e EVSE) IsReservable() bool { return e.Reservable == nil || *e.Reservable }

// Connector is an OCPI Connector object.
type Connector struct {
	ID               string `yaml:"id"`
	Standard         string `yaml:"standard"`
	Format           string `yaml:"format"`
	PowerType        string `yaml:"power_type"`
	MaxVoltage       int    `yaml:"max_voltage"`
	MaxAmperage      int    `yaml:"max_amperage"`
	MaxElectricPower int    `yaml:"max_electric_power"`
}

// Defaults applied to any field the operator left out.
const (
	DefaultOCPPVersion       = "1.6"
	DefaultHeartbeatInterval = 60 * time.Second
	DefaultHeartbeatTimeout  = 90 * time.Second
	DefaultCallTimeout       = 30 * time.Second
	DefaultOCPPBind          = "0.0.0.0:9000"
	DefaultOCPIBind          = "0.0.0.0:8080"
	DefaultPushDebounce      = 500 * time.Millisecond
	DefaultPushMaxRetries    = 5
	// DefaultAuthorizeTimeout is ocpi.authorize_timeout when it is left out:
	// long enough for an eMSP across the internet, far below the 30 s or more a
	// station waits for an answer.
	DefaultAuthorizeTimeout = 5 * time.Second
	// MaxAuthorizeTimeout is the longest ocpi.authorize_timeout accepted.
	MaxAuthorizeTimeout = 20 * time.Second
	// DefaultCDRMaxBackoff is ocpi.cdrs.max_backoff when it is left out.
	DefaultCDRMaxBackoff = 5 * time.Minute
	// DefaultCDRRequestTimeout is ocpi.cdrs.request_timeout when it is left out.
	DefaultCDRRequestTimeout = 10 * time.Second
	// DefaultStepSize is the step_size of a tariff price when it is left out:
	// bill by the Wh and by the second.
	DefaultStepSize = 1
	// DefaultCurrency is ocpi.currency when it is left out.
	DefaultCurrency = "EUR"
)

// EVSEByUID returns the configured EVSE with the given OCPI uid.
func (c *Config) EVSEByUID(uid string) (EVSE, bool) {
	for _, e := range c.Location.EVSEs {
		if e.UID == uid {
			return e, true
		}
	}
	return EVSE{}, false
}

// ChargerByID returns the configured charger with the given id. OCPP charge
// point ids are case-sensitive in the URL, so this is an exact match.
func (c *Config) ChargerByID(id string) (Charger, bool) {
	for _, ch := range c.Chargers {
		if ch.ID == id {
			return ch, true
		}
	}
	return Charger{}, false
}

// ChargerOf is the id of the charger e sits on. An EVSE with no charger set
// belongs to the only charger; the loader fills that in, this keeps a Config
// built by hand (as tests do) working the same way. With several chargers an
// unset EVSE belongs to none, and the result is empty.
func (c *Config) ChargerOf(e EVSE) string {
	if e.Charger == "" && len(c.Chargers) == 1 {
		return c.Chargers[0].ID
	}
	return e.Charger
}

// evseOn reports whether e sits on the charger.
func (c *Config) evseOn(e EVSE, chargerID string) bool {
	return c.ChargerOf(e) == chargerID
}

// EVSEsOf returns the EVSEs on the given charger, in config order.
func (c *Config) EVSEsOf(chargerID string) []EVSE {
	var out []EVSE
	for _, e := range c.Location.EVSEs {
		if c.evseOn(e, chargerID) {
			out = append(out, e)
		}
	}
	return out
}

// EVSEByConnector returns the EVSE mapped to the given OCPP 1.6 connector id
// on the given charger.
func (c *Config) EVSEByConnector(chargerID string, connectorID int) (EVSE, bool) {
	for _, e := range c.Location.EVSEs {
		if c.evseOn(e, chargerID) && e.OCPPConnectorID == connectorID {
			return e, true
		}
	}
	return EVSE{}, false
}

// applyDefaults fills in unset fields. It runs before validation so that
// validation errors always describe the values that will actually be used.
func (c *Config) applyDefaults() {
	for i := range c.Chargers {
		ch := &c.Chargers[i]
		if ch.OCPPVersion == "" {
			ch.OCPPVersion = DefaultOCPPVersion
		}
		if ch.HeartbeatInterval.unset() {
			ch.HeartbeatInterval.setDefault(DefaultHeartbeatInterval)
		}
		if ch.HeartbeatTimeout.unset() {
			ch.HeartbeatTimeout.setDefault(DefaultHeartbeatTimeout)
		}
		if ch.CallTimeout.unset() {
			ch.CallTimeout.setDefault(DefaultCallTimeout)
		}
	}
	if len(c.Chargers) == 1 {
		for i := range c.Location.EVSEs {
			if c.Location.EVSEs[i].Charger == "" {
				c.Location.EVSEs[i].Charger = c.Chargers[0].ID
			}
		}
	}
	if c.Server.OCPPBind == "" {
		c.Server.OCPPBind = DefaultOCPPBind
	}
	if c.Server.OCPIBind == "" {
		c.Server.OCPIBind = DefaultOCPIBind
	}
	if c.OCPI.AuthorizeTimeout.unset() {
		c.OCPI.AuthorizeTimeout.setDefault(DefaultAuthorizeTimeout)
	}
	if c.OCPI.Push.Debounce.unset() {
		c.OCPI.Push.Debounce.setDefault(DefaultPushDebounce)
	}
	if c.OCPI.Currency == "" {
		c.OCPI.Currency = DefaultCurrency
	}
	if c.OCPI.Push.MaxRetries == 0 {
		c.OCPI.Push.MaxRetries = DefaultPushMaxRetries
	}
	if c.OCPI.CDRs.MaxBackoff.unset() {
		c.OCPI.CDRs.MaxBackoff.setDefault(DefaultCDRMaxBackoff)
	}
	if c.OCPI.CDRs.RequestTimeout.unset() {
		c.OCPI.CDRs.RequestTimeout.setDefault(DefaultCDRRequestTimeout)
	}
	if t := c.OCPI.Tariff; t != nil {
		if t.EnergyStepSize == 0 {
			t.EnergyStepSize = DefaultStepSize
		}
		if t.TimeStepSize == 0 {
			t.TimeStepSize = DefaultStepSize
		}
	}
}

package ocpischema

import (
	"fmt"
	"strings"
)

// Section references, one per spec table.
const (
	RefVersion            = "version_information_endpoint.asciidoc § Version class"
	RefVersionDetails     = "version_information_endpoint.asciidoc § Version details endpoint § Data"
	RefEndpoint           = "version_information_endpoint.asciidoc § Endpoint class"
	RefCredentials        = "credentials.asciidoc § Credentials object"
	RefCredentialsRole    = "credentials.asciidoc § CredentialsRole class"
	RefBusinessDetails    = "mod_locations.asciidoc § BusinessDetails class"
	RefImage              = "mod_locations.asciidoc § Image class"
	RefLocation           = "mod_locations.asciidoc § Location Object"
	RefEVSE               = "mod_locations.asciidoc § EVSE Object"
	RefConnector          = "mod_locations.asciidoc § Connector Object"
	RefGeoLocation        = "mod_locations.asciidoc § GeoLocation class"
	RefHours              = "mod_locations.asciidoc § Hours class"
	RefPublishToken       = "mod_locations.asciidoc § PublishTokenType class"
	RefParking            = "mod_locations.asciidoc § Parking object"
	RefLocationsPatch     = "mod_locations.asciidoc § PATCH Method"
	RefSession            = "mod_sessions.asciidoc § Session Object"
	RefSessionsPatch      = "mod_sessions.asciidoc § PATCH Method"
	RefChargingPrefs      = "mod_sessions.asciidoc § ChargingPreferences Object"
	RefCDR                = "mod_cdrs.asciidoc § CDR Object"
	RefCreditCDR          = "mod_cdrs.asciidoc § Credit CDRs"
	RefCdrDimension       = "mod_cdrs.asciidoc § CdrDimension class"
	RefCdrDimensionType   = "mod_cdrs.asciidoc § CdrDimensionType enum"
	RefCdrLocation        = "mod_cdrs.asciidoc § CdrLocation class"
	RefCdrToken           = "mod_cdrs.asciidoc § CdrToken class"
	RefChargingPeriod     = "mod_cdrs.asciidoc § ChargingPeriod class"
	RefSignedData         = "mod_cdrs.asciidoc § SignedData class"
	RefTariff             = "mod_tariffs.asciidoc § Tariff Object"
	RefTariffElement      = "mod_tariffs.asciidoc § TariffElement class"
	RefPriceComponent     = "mod_tariffs.asciidoc § PriceComponent class"
	RefTariffRestrictions = "mod_tariffs.asciidoc § TariffRestrictions class"
	RefPriceLimit         = "mod_tariffs.asciidoc § PriceLimit class"
	RefToken              = "mod_tokens.asciidoc § Token Object"
	RefTokensPatch        = "mod_tokens.asciidoc § PATCH Method"
	RefAuthorizationInfo  = "mod_tokens.asciidoc § AuthorizationInfo Object"
	RefLocationReferences = "mod_tokens.asciidoc § LocationReferences class"
	RefCommandResponse    = "mod_commands.asciidoc § CommandResponse Object"
	RefCommandResult      = "mod_commands.asciidoc § CommandResult Object"
	RefCancelReservation  = "mod_commands.asciidoc § CancelReservation Object"
	RefReserveNow         = "mod_commands.asciidoc § ReserveNow Object"
	RefStartSession       = "mod_commands.asciidoc § StartSession Object"
	RefStopSession        = "mod_commands.asciidoc § StopSession Object"
	RefUnlockConnector    = "mod_commands.asciidoc § UnlockConnector Object"
)

// Value types the spec describes in words rather than with a regex.
var (
	countryCode = Pattern(CiString(2), `^[A-Za-z]{2}$`, "country_code is an ISO-3166 alpha-2 code: two letters", refCiString)
	partyID     = Pattern(CiString(3), `^[A-Za-z0-9]{3}$`, "party_id is three characters following ISO-15118", refCiString)
	currency    = Pattern(String(3), `^[A-Z]{3}$`, "currency is an ISO 4217 code: three capital letters", refString)
	country3    = Pattern(String(3), `^[A-Z]{3}$`, "country is an ISO 3166-1 alpha-3 code: three capital letters", refString)
	language    = Pattern(String(2), `^[a-z]{2}$`, "language is an ISO 639-1 code: two lowercase letters", refDisplayText)
	timeOfDay   = Pattern(String(5), `^([0-1][0-9]|2[0-3]):[0-5][0-9]$`, "time of day must match ([0-1][0-9]|2[0-3]):[0-5][0-9]", RefTariffRestrictions)
	date        = Pattern(String(10), `^([12][0-9]{3})-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])$`, "date must match YYYY-MM-DD", RefTariffRestrictions)
	latitude    = Pattern(String(10), `^-?[0-9]{1,2}\.[0-9]{5,7}$`, `latitude must match -?[0-9]{1,2}\.[0-9]{5,7}`, RefGeoLocation)
	longitude   = Pattern(String(11), `^-?[0-9]{1,3}\.[0-9]{5,7}$`, `longitude must match -?[0-9]{1,3}\.[0-9]{5,7}`, RefGeoLocation)

	// The ModuleID OpenEnum, version_information_endpoint.asciidoc § ModuleID OpenEnum.
	moduleID = OpenEnum("ModuleID", "version_information_endpoint.asciidoc § ModuleID OpenEnum",
		"cdrs", "chargingprofiles", "commands", "credentials", "hubclientinfo", "locations", "sessions", "tariffs", "tokens")
	interfaceRole = Enum("InterfaceRole", "version_information_endpoint.asciidoc § InterfaceRole enum", "SENDER", "RECEIVER")
	versionNumber = OpenEnum("VersionNumber", "version_information_endpoint.asciidoc § VersionNumber OpenEnum",
		"2.0", "2.1", "2.1.1", "2.2", "2.2.1", "2.3.0")
	role = Enum("Role", refRole, "CPO", "EMSP", "NAP", "NSP", "OTHER", "SCSP")

	tokenType = OpenEnum("TokenType", "mod_tokens.asciidoc § TokenType OpenEnum", "AD_HOC_USER", "APP_USER", "EMAID", "OTHER", "RFID")
	// AllowedTypes are the AllowedType values, mod_tokens.asciidoc § AllowedType enum.
	AllowedTypes  = []string{"ALLOWED", "BLOCKED", "EXPIRED", "NO_CREDIT", "NOT_ALLOWED"}
	allowedType   = Enum("AllowedType", "mod_tokens.asciidoc § AllowedType enum", AllowedTypes...)
	whitelistType = Enum("WhitelistType", "mod_tokens.asciidoc § WhitelistType enum", "ALWAYS", "ALLOWED", "ALLOWED_OFFLINE", "NEVER")
	profileType   = Enum("ProfileType", "mod_sessions.asciidoc § ProfileType enum", "CHEAP", "FAST", "GREEN", "REGULAR")
	// SessionStatuses are the SessionStatus values, mod_sessions.asciidoc § SessionStatus enum.
	SessionStatuses  = []string{"ACTIVE", "COMPLETED", "INVALID", "PENDING", "RESERVATION"}
	sessionStatus    = Enum("SessionStatus", "mod_sessions.asciidoc § SessionStatus enum", SessionStatuses...)
	authMethod       = Enum("AuthMethod", "mod_cdrs.asciidoc § AuthMethod enum", "AUTH_REQUEST", "COMMAND", "WHITELIST")
	cdrDimensionType = Enum("CdrDimensionType", RefCdrDimensionType,
		"CURRENT", "ENERGY", "ENERGY_EXPORT", "ENERGY_IMPORT", "MAX_CURRENT", "MIN_CURRENT", "MAX_POWER",
		"MIN_POWER", "PARKING_TIME", "POWER", "RESERVATION_TIME", "STATE_OF_CHARGE", "TIME")
	tariffDimensionType = Enum("TariffDimensionType", "mod_tariffs.asciidoc § TariffDimensionType enum", "ENERGY", "FLAT", "PARKING_TIME", "TIME")
	dayOfWeek           = Enum("DayOfWeek", "mod_tariffs.asciidoc § DayOfWeek enum", "MONDAY", "TUESDAY", "WEDNESDAY", "THURSDAY", "FRIDAY", "SATURDAY", "SUNDAY")
	reservationRestr    = Enum("ReservationRestrictionType", "mod_tariffs.asciidoc § ReservationRestrictionType enum", "RESERVATION", "RESERVATION_EXPIRES")
	tariffType          = Enum("TariffType", "mod_tariffs.asciidoc § TariffType enum", "AD_HOC_PAYMENT", "PROFILE_CHEAP", "PROFILE_FAST", "PROFILE_GREEN", "REGULAR")
	taxIncluded         = Enum("TaxIncluded", "mod_tariffs.asciidoc § TaxIncluded enum", "YES", "NO", "N/A")

	evseStatus = Enum("Status", "mod_locations.asciidoc § Status enum",
		"AVAILABLE", "BLOCKED", "CHARGING", "INOPERATIVE", "OUTOFORDER", "PLANNED", "REMOVED", "RESERVED", "UNKNOWN")
	capability = OpenEnum("Capability", "mod_locations.asciidoc § Capability OpenEnum",
		"CHARGING_PROFILE_CAPABLE", "CHARGING_PREFERENCES_CAPABLE", "CHIP_CARD_SUPPORT", "CONTACTLESS_CARD_SUPPORT",
		"CREDIT_CARD_PAYABLE", "DEBIT_CARD_PAYABLE", "PED_TERMINAL", "REMOTE_START_STOP_CAPABLE", "RESERVABLE",
		"RFID_READER", "START_SESSION_CONNECTOR_REQUIRED", "TOKEN_GROUP_CAPABLE", "UNLOCK_CAPABLE")
	connectorCapability = OpenEnum("ConnectorCapability", "mod_locations.asciidoc § ConnectorCapability OpenEnum",
		"ISO_15118_2_PLUG_AND_CHARGE", "ISO_15118_20_PLUG_AND_CHARGE")
	connectorFormat = Enum("ConnectorFormat", "mod_locations.asciidoc § ConnectorFormat enum", "SOCKET", "CABLE")
	connectorType   = OpenEnum("ConnectorType", "mod_locations.asciidoc § ConnectorType OpenEnum",
		"CHADEMO", "CHAOJI", "DOMESTIC_A", "DOMESTIC_B", "DOMESTIC_C", "DOMESTIC_D", "DOMESTIC_E", "DOMESTIC_F",
		"DOMESTIC_G", "DOMESTIC_H", "DOMESTIC_I", "DOMESTIC_J", "DOMESTIC_K", "DOMESTIC_L", "DOMESTIC_M",
		"DOMESTIC_N", "DOMESTIC_O", "GBT_AC", "GBT_DC", "IEC_60309_2_single_16", "IEC_60309_2_three_16",
		"IEC_60309_2_three_32", "IEC_60309_2_three_64", "IEC_62196_T1", "IEC_62196_T1_COMBO", "IEC_62196_T2",
		"IEC_62196_T2_COMBO", "IEC_62196_T3A", "IEC_62196_T3C", "MCS", "NEMA_5_20", "NEMA_6_30", "NEMA_6_50",
		"NEMA_10_30", "NEMA_10_50", "NEMA_14_30", "NEMA_14_50", "PANTOGRAPH_BOTTOM_UP", "PANTOGRAPH_TOP_DOWN",
		"SAE_J3400", "TESLA_R", "TESLA_S")
	powerType   = Enum("PowerType", "mod_locations.asciidoc § PowerType enum", "AC_1_PHASE", "AC_2_PHASE", "AC_2_PHASE_SPLIT", "AC_3_PHASE", "DC")
	parkingType = OpenEnum("ParkingType", "mod_locations.asciidoc § ParkingType OpenEnum",
		"ALONG_MOTORWAY", "PARKING_GARAGE", "PARKING_LOT", "ON_DRIVEWAY", "ON_STREET", "UNDERGROUND_GARAGE")
	facility = OpenEnum("Facility", "mod_locations.asciidoc § Facility OpenEnum",
		"HOTEL", "RESTAURANT", "CAFE", "MALL", "SUPERMARKET", "SPORT", "RECREATION_AREA", "NATURE", "MUSEUM",
		"BIKE_SHARING", "BUS_STOP", "TAXI_STAND", "TRAM_STOP", "METRO_STATION", "TRAIN_STATION", "AIRPORT",
		"PARKING_LOT", "CARPOOL_PARKING", "FUEL_STATION", "WIFI")
	imageCategory = OpenEnum("ImageCategory", "mod_locations.asciidoc § ImageCategory OpenEnum",
		"CHARGER", "ENTRANCE", "LOCATION", "NETWORK", "OPERATOR", "OTHER", "OWNER")
	parkingRestriction = OpenEnum("ParkingRestriction", "mod_locations.asciidoc § ParkingRestriction OpenEnum",
		"CUSTOMERS", "DISABLED", "EMPLOYEES", "EV_ONLY", "MOTORCYCLES", "PLUGGED", "TAXIS", "TENANTS")
	vehicleType = OpenEnum("VehicleType", "mod_locations.asciidoc § VehicleType OpenEnum",
		"MOTORCYCLE", "PERSONAL_VEHICLE", "PERSONAL_VEHICLE_WITH_TRAILER", "VAN", "SEMI_TRACTOR", "RIGID",
		"TRUCK_WITH_TRAILER", "BUS", "DISABLED")
	parkingDirection = Enum("ParkingDirection", "mod_locations.asciidoc § ParkingDirection enum", "PARALLEL", "PERPENDICULAR", "ANGLE")
	evsePosition     = Enum("EVSEPosition", "mod_locations.asciidoc § EVSEPosition enum", "LEFT", "RIGHT", "CENTER")
	energySourceCat  = Enum("EnergySourceCategory", "mod_locations.asciidoc § EnergySourceCategory enum",
		"NUCLEAR", "GENERAL_FOSSIL", "COAL", "GAS", "GENERAL_GREEN", "SOLAR", "WIND", "WATER")
	envImpactCat = OpenEnum("EnvironmentalImpactCategory", "mod_locations.asciidoc § EnvironmentalImpactCategory OpenEnum",
		"NUCLEAR_WASTE", "CARBON_DIOXIDE")

	commandResponseType = Enum("CommandResponseType", "mod_commands.asciidoc § CommandResponseType enum",
		"NOT_SUPPORTED", "REJECTED", "ACCEPTED", "UNKNOWN_SESSION")
	commandResultType = Enum("CommandResultType", "mod_commands.asciidoc § CommandResultType enum",
		"ACCEPTED", "CANCELED_RESERVATION", "EVSE_OCCUPIED", "EVSE_INOPERATIVE", "FAILED", "NOT_SUPPORTED",
		"REJECTED", "TIMEOUT", "UNKNOWN_RESERVATION")
)

// DisplayText is types.asciidoc § DisplayText class.
var DisplayText = &Object{Name: "DisplayText", Ref: refDisplayText, Fields: []Field{
	{Name: "language", Card: One, Type: language},
	{Name: "text", Card: One, Type: String(512)},
}}

// TaxAmount is types.asciidoc § TaxAmount class.
var TaxAmount = &Object{Name: "TaxAmount", Ref: refTaxAmount, Fields: []Field{
	{Name: "name", Card: One, Type: String(0)},
	{Name: "account_number", Card: Optional, Type: String(0)},
	{Name: "percentage", Card: Optional, Type: Number()},
	{Name: "amount", Card: One, Type: Number()},
}}

// Price is types.asciidoc § Price class.
var Price = &Object{Name: "Price", Ref: refPrice, Fields: []Field{
	{Name: "before_taxes", Card: One, Type: Number()},
	{Name: "taxes", Card: Many, Type: Obj(TaxAmount)},
}}

// Version is the Version class, one entry of the versions list.
var Version = &Object{Name: "Version", Ref: RefVersion, Fields: []Field{
	{Name: "version", Card: One, Type: versionNumber},
	{Name: "url", Card: One, Type: URL()},
}}

// Endpoint is the Endpoint class of version details.
var Endpoint = &Object{Name: "Endpoint", Ref: RefEndpoint, Fields: []Field{
	{Name: "identifier", Card: One, Type: moduleID},
	{Name: "role", Card: One, Type: interfaceRole},
	{Name: "url", Card: One, Type: URL()},
}}

// VersionDetails is the data of the version details endpoint.
var VersionDetails = &Object{Name: "VersionDetails", Ref: RefVersionDetails, Fields: []Field{
	{Name: "version", Card: One, Type: versionNumber},
	{Name: "endpoints", Card: OneOrMore, Type: Obj(Endpoint)},
}, Rules: []Rule{uniqueEndpoints}}

// uniqueEndpoints: one module may be listed once per role. The spec has no
// sentence for it, but a second entry for the same (identifier, role) leaves
// the counterparty guessing which URL to use, and its example for a party
// with both roles lists credentials only once ("the credentials module is
// not defined twice as this module is the same for all roles").
func uniqueEndpoints(c *Checker, m map[string]any) {
	list, _ := m["endpoints"].([]any)
	seen := map[string]bool{}
	for i, e := range list {
		ep, _ := e.(map[string]any)
		id, _ := ep["identifier"].(string)
		r, _ := ep["role"].(string)
		key := id + "/" + r
		if id == "credentials" {
			key = id
		}
		if seen[key] {
			c.Fail(fmt.Sprintf("endpoints[%d]", i), "module "+key+" is listed more than once", "version_information_endpoint.asciidoc § Version details endpoint § GET § Examples", e)
		}
		seen[key] = true
	}
}

// Image is mod_locations.asciidoc § Image class.
var Image = &Object{Name: "Image", Ref: RefImage, Fields: []Field{
	{Name: "url", Card: One, Type: URL()},
	{Name: "thumbnail", Card: Optional, Type: URL()},
	{Name: "category", Card: One, Type: imageCategory},
	{Name: "type", Card: One, Type: CiString(4)},
	{Name: "width", Card: Optional, Type: Range(Int(), 0, 99999, RefImage)},
	{Name: "height", Card: Optional, Type: Range(Int(), 0, 99999, RefImage)},
}}

// BusinessDetails is mod_locations.asciidoc § BusinessDetails class.
var BusinessDetails = &Object{Name: "BusinessDetails", Ref: RefBusinessDetails, Fields: []Field{
	{Name: "name", Card: One, Type: String(100)},
	{Name: "website", Card: Optional, Type: URL()},
	{Name: "logo", Card: Optional, Type: Obj(Image)},
}}

// CredentialsRole is credentials.asciidoc § CredentialsRole class.
var CredentialsRole = &Object{Name: "CredentialsRole", Ref: RefCredentialsRole, Fields: []Field{
	{Name: "role", Card: One, Type: role},
	{Name: "business_details", Card: One, Type: Obj(BusinessDetails)},
	{Name: "party_id", Card: One, Type: partyID},
	{Name: "country_code", Card: One, Type: countryCode},
}}

// credentialsToken: "It should only contain printable non-whitespace ASCII
// characters, that is, characters with Unicode code points from the range
// of U+0021 up to and including U+007E."
var credentialsToken = Pattern(String(64), `^[\x21-\x7e]+$`,
	"token must be 1 to 64 printable non-whitespace ASCII characters (U+0021-U+007E)", RefCredentials)

// Credentials is credentials.asciidoc § Credentials object.
var Credentials = &Object{Name: "Credentials", Ref: RefCredentials, Fields: []Field{
	{Name: "token", Card: One, Type: credentialsToken},
	{Name: "url", Card: One, Type: URL()},
	{Name: "hub_party_id", Card: Optional, Type: Pattern(CiString(5), `^[A-Za-z]{2}[A-Za-z0-9]{3}$`, "hub_party_id is a country code and a party id concatenated", RefCredentials)},
	{Name: "roles", Card: OneOrMore, Type: Obj(CredentialsRole)},
}, Rules: []Rule{func(c *Checker, m map[string]any) {
	// "Every role needs a unique combination of: role, party_id and country_code."
	list, _ := m["roles"].([]any)
	seen := map[string]bool{}
	for i, e := range list {
		r, _ := e.(map[string]any)
		key := fmt.Sprintf("%v/%v/%v", r["role"], strings.ToUpper(fmt.Sprint(r["party_id"])), strings.ToUpper(fmt.Sprint(r["country_code"])))
		if seen[key] {
			c.Fail(fmt.Sprintf("roles[%d]", i), "every role needs a unique combination of role, party_id and country_code", RefCredentials, e)
		}
		seen[key] = true
	}
}}}

// GeoLocation is mod_locations.asciidoc § GeoLocation class.
var GeoLocation = &Object{Name: "GeoLocation", Ref: RefGeoLocation, Fields: []Field{
	{Name: "latitude", Card: One, Type: latitude},
	{Name: "longitude", Card: One, Type: longitude},
}}

var additionalGeoLocation = &Object{Name: "AdditionalGeoLocation", Ref: "mod_locations.asciidoc § AdditionalGeoLocation class", Fields: []Field{
	{Name: "latitude", Card: One, Type: latitude},
	{Name: "longitude", Card: One, Type: longitude},
	{Name: "name", Card: Optional, Type: Obj(DisplayText)},
}}

var regularHours = &Object{Name: "RegularHours", Ref: "mod_locations.asciidoc § RegularHours class", Fields: []Field{
	{Name: "weekday", Card: One, Type: Range(Int(), 1, 7, "mod_locations.asciidoc § RegularHours class")},
	{Name: "period_begin", Card: One, Type: timeOfDay},
	{Name: "period_end", Card: One, Type: timeOfDay},
}, Rules: []Rule{func(c *Checker, m map[string]any) {
	// "End of the regular period ... Must be later than period_begin."
	b, _ := m["period_begin"].(string)
	e, _ := m["period_end"].(string)
	if b != "" && e != "" && e <= b {
		c.Fail("period_end", "period_end must be later than period_begin", "mod_locations.asciidoc § RegularHours class", e)
	}
}}}

var exceptionalPeriod = &Object{Name: "ExceptionalPeriod", Ref: "mod_locations.asciidoc § ExceptionalPeriod class", Fields: []Field{
	{Name: "period_begin", Card: One, Type: DateTime()},
	{Name: "period_end", Card: One, Type: DateTime()},
}}

// Hours is mod_locations.asciidoc § Hours class.
var Hours = &Object{Name: "Hours", Ref: RefHours, Fields: []Field{
	{Name: "twentyfourseven", Card: One, Type: Bool()},
	{Name: "regular_hours", Card: Many, Type: Obj(regularHours)},
	{Name: "exceptional_openings", Card: Many, Type: Obj(exceptionalPeriod)},
	{Name: "exceptional_closings", Card: Many, Type: Obj(exceptionalPeriod)},
}, Rules: []Rule{func(c *Checker, m map[string]any) {
	// "Only to be used if twentyfourseven=false, then this field needs to
	// contain at least one RegularHours object."
	tfs, _ := m["twentyfourseven"].(bool)
	rh, _ := m["regular_hours"].([]any)
	if tfs && len(rh) > 0 {
		c.Fail("regular_hours", "regular_hours is only to be used if twentyfourseven=false", RefHours, m["regular_hours"])
	}
	if _, set := m["twentyfourseven"]; set && !tfs && len(rh) == 0 {
		c.Missing("regular_hours", "with twentyfourseven=false regular_hours needs at least one RegularHours", RefHours)
	}
}}}

var energySource = &Object{Name: "EnergySource", Ref: "mod_locations.asciidoc § EnergySource class", Fields: []Field{
	{Name: "source", Card: One, Type: energySourceCat},
	{Name: "percentage", Card: One, Type: Range(Number(), 0, 100, "mod_locations.asciidoc § EnergySource class")},
}}

var environmentalImpact = &Object{Name: "EnvironmentalImpact", Ref: "mod_locations.asciidoc § EnvironmentalImpact class", Fields: []Field{
	{Name: "category", Card: One, Type: envImpactCat},
	{Name: "amount", Card: One, Type: Number()},
}}

// EnergyMix is mod_locations.asciidoc § EnergyMix class.
var EnergyMix = &Object{Name: "EnergyMix", Ref: "mod_locations.asciidoc § EnergyMix class", Fields: []Field{
	{Name: "is_green_energy", Card: One, Type: Bool()},
	{Name: "energy_sources", Card: Many, Type: Obj(energySource)},
	{Name: "environ_impact", Card: Many, Type: Obj(environmentalImpact)},
	{Name: "supplier_name", Card: Optional, Type: String(64)},
	{Name: "energy_product_name", Card: Optional, Type: String(64)},
}}

var statusSchedule = &Object{Name: "StatusSchedule", Ref: "mod_locations.asciidoc § StatusSchedule class", Fields: []Field{
	{Name: "period_begin", Card: One, Type: DateTime()},
	{Name: "period_end", Card: Optional, Type: DateTime()},
	{Name: "status", Card: One, Type: evseStatus},
}}

var publishTokenType = &Object{Name: "PublishTokenType", Ref: RefPublishToken, Fields: []Field{
	{Name: "uid", Card: Optional, Type: CiString(36)},
	{Name: "type", Card: Optional, Type: tokenType},
	{Name: "visual_number", Card: Optional, Type: String(64)},
	{Name: "issuer", Card: Optional, Type: String(64)},
	{Name: "group_id", Card: Optional, Type: CiString(36)},
}, Rules: []Rule{func(c *Checker, m map[string]any) {
	has := func(k string) bool { return m[k] != nil }
	if !has("uid") && !has("visual_number") && !has("group_id") {
		c.Missing("", "at least one of uid, visual_number or group_id SHALL be set", RefPublishToken)
	}
	if has("uid") && !has("type") {
		c.Missing("type", "when uid is set, type SHALL also be set", RefPublishToken)
	}
	if has("visual_number") && !has("issuer") {
		c.Missing("issuer", "when visual_number is set, issuer SHALL also be set", RefPublishToken)
	}
}}}

var evseParking = &Object{Name: "EVSEParking", Ref: "mod_locations.asciidoc § EVSEParking class", Fields: []Field{
	{Name: "parking_id", Card: One, Type: CiString(36)},
	{Name: "evse_position", Card: Optional, Type: evsePosition},
}}

var parking = &Object{Name: "Parking", Ref: RefParking, Fields: []Field{
	{Name: "id", Card: One, Type: CiString(36)},
	{Name: "physical_reference", Card: Optional, Type: String(12)},
	{Name: "vehicle_types", Card: OneOrMore, Type: vehicleType},
	{Name: "max_vehicle_weight", Card: Optional, Type: Number()},
	{Name: "max_vehicle_height", Card: Optional, Type: Number()},
	{Name: "max_vehicle_length", Card: Optional, Type: Number()},
	{Name: "max_vehicle_width", Card: Optional, Type: Number()},
	{Name: "parking_space_length", Card: Optional, Type: Number()},
	{Name: "parking_space_width", Card: Optional, Type: Number()},
	{Name: "dangerous_goods_allowed", Card: Optional, Type: Bool()},
	{Name: "direction", Card: Optional, Type: parkingDirection},
	{Name: "drive_through", Card: Optional, Type: Bool()},
	{Name: "restricted_to_type", Card: One, Type: Bool()},
	{Name: "reservation_required", Card: One, Type: Bool()},
	{Name: "time_limit", Card: Optional, Type: Number()},
	{Name: "roofed", Card: Optional, Type: Bool()},
	{Name: "images", Card: Many, Type: Obj(Image)},
	{Name: "lighting", Card: Optional, Type: Bool()},
	{Name: "refrigeration_outlet", Card: Optional, Type: Bool()},
	{Name: "standards", Card: Many, Type: CiString(36)},
	{Name: "apds_reference", Card: Optional, Type: CiString(0)},
}}

// Connector is mod_locations.asciidoc § Connector Object.
var Connector = &Object{Name: "Connector", Ref: RefConnector, Fields: []Field{
	{Name: "id", Card: One, Type: CiString(36)},
	{Name: "standard", Card: One, Type: connectorType},
	{Name: "format", Card: One, Type: connectorFormat},
	{Name: "power_type", Card: One, Type: powerType},
	{Name: "max_voltage", Card: One, Type: Int()},
	{Name: "max_amperage", Card: One, Type: Int()},
	{Name: "max_electric_power", Card: Optional, Type: Int()},
	{Name: "tariff_ids", Card: Many, Type: CiString(36)},
	{Name: "terms_and_conditions", Card: Optional, Type: URL()},
	{Name: "capabilities", Card: Many, Type: connectorCapability},
	{Name: "last_updated", Card: One, Type: DateTime()},
}}

// EVSE is mod_locations.asciidoc § EVSE Object.
var EVSE = &Object{Name: "EVSE", Ref: RefEVSE, Fields: []Field{
	{Name: "uid", Card: One, Type: CiString(36)},
	{Name: "evse_id", Card: Optional, Type: CiString(48)},
	{Name: "status", Card: One, Type: evseStatus},
	{Name: "status_schedule", Card: Many, Type: Obj(statusSchedule)},
	{Name: "capabilities", Card: Many, Type: capability},
	{Name: "connectors", Card: OneOrMore, Type: Obj(Connector)},
	{Name: "floor_level", Card: Optional, Type: String(4)},
	{Name: "coordinates", Card: Optional, Type: Obj(GeoLocation)},
	{Name: "physical_reference", Card: Optional, Type: String(16)},
	{Name: "directions", Card: Many, Type: Obj(DisplayText)},
	{Name: "parking_restrictions", Card: Many, Type: parkingRestriction},
	{Name: "parking", Card: Many, Type: Obj(evseParking)},
	{Name: "images", Card: Many, Type: Obj(Image)},
	{Name: "accepted_service_providers", Card: Many, Type: String(50)},
	{Name: "last_updated", Card: One, Type: DateTime()},
}, Rules: []Rule{childNotNewer("connectors", RefEVSE)}}

// Location is mod_locations.asciidoc § Location Object.
var Location = &Object{Name: "Location", Ref: RefLocation, Fields: []Field{
	{Name: "country_code", Card: One, Type: countryCode},
	{Name: "party_id", Card: One, Type: partyID},
	{Name: "id", Card: One, Type: CiString(36)},
	{Name: "publish", Card: One, Type: Bool()},
	{Name: "publish_allowed_to", Card: Many, Type: Obj(publishTokenType)},
	{Name: "name", Card: Optional, Type: String(255)},
	{Name: "address", Card: One, Type: String(255)},
	{Name: "city", Card: One, Type: String(45)},
	{Name: "postal_code", Card: Optional, Type: String(10)},
	{Name: "state", Card: Optional, Type: String(45)},
	{Name: "country", Card: One, Type: country3},
	{Name: "coordinates", Card: One, Type: Obj(GeoLocation)},
	{Name: "related_locations", Card: Many, Type: Obj(additionalGeoLocation)},
	{Name: "parking_type", Card: Optional, Type: parkingType},
	{Name: "evses", Card: Many, Type: Obj(EVSE)},
	{Name: "parking_places", Card: Many, Type: Obj(parking)},
	{Name: "directions", Card: Many, Type: Obj(DisplayText)},
	{Name: "operator", Card: Optional, Type: Obj(BusinessDetails)},
	{Name: "suboperator", Card: Optional, Type: Obj(BusinessDetails)},
	{Name: "owner", Card: Optional, Type: Obj(BusinessDetails)},
	{Name: "facilities", Card: Many, Type: facility},
	{Name: "time_zone", Card: One, Type: String(255)},
	{Name: "opening_times", Card: Optional, Type: Obj(Hours)},
	{Name: "charging_when_closed", Card: Optional, Type: Bool()},
	{Name: "images", Card: Many, Type: Obj(Image)},
	{Name: "energy_mix", Card: Optional, Type: Obj(EnergyMix)},
	{Name: "help_phone", Card: Optional, Type: CiString(25)},
	{Name: "last_updated", Card: One, Type: DateTime()},
}, Rules: []Rule{
	func(c *Checker, m map[string]any) {
		// "This field may only be used when the publish field is set to false."
		if p, _ := m["publish"].(bool); p {
			if l, _ := m["publish_allowed_to"].([]any); len(l) > 0 {
				c.Fail("publish_allowed_to", "publish_allowed_to may only be used when publish is false", RefLocation, m["publish_allowed_to"])
			}
		}
	},
	childNotNewer("evses", RefLocation),
	uniqueBy("evses", "uid", "EVSE.uid uniquely identifies the EVSE", RefEVSE),
}}

// childNotNewer: a parent's last_updated covers its children. "Timestamp
// when this Location or one of its EVSEs or Connectors were last updated",
// "Timestamp when this EVSE or one of its Connectors was last updated", and
// GET List "If an EVSE is updated, also the 'parent' Location's last_updated
// field needs to be updated."
func childNotNewer(list, ref string) Rule {
	return func(c *Checker, m map[string]any) {
		parent, err := timeField(m, "last_updated")
		if err != nil {
			return
		}
		children, _ := m[list].([]any)
		for i, e := range children {
			child, _ := e.(map[string]any)
			at, err := timeField(child, "last_updated")
			if err == nil && at.After(parent) {
				c.Fail(fmt.Sprintf("%s[%d].last_updated", list, i), "a child's last_updated is later than its parent's last_updated", ref, child["last_updated"])
			}
		}
	}
}

func uniqueBy(list, key, rule, ref string) Rule {
	return func(c *Checker, m map[string]any) {
		seen := map[string]bool{}
		items, _ := m[list].([]any)
		for i, e := range items {
			o, _ := e.(map[string]any)
			k := strings.ToUpper(fmt.Sprint(o[key]))
			if seen[k] {
				c.Fail(fmt.Sprintf("%s[%d].%s", list, i, key), rule, ref, o[key])
			}
			seen[k] = true
		}
	}
}

// CdrToken is mod_cdrs.asciidoc § CdrToken class.
var CdrToken = &Object{Name: "CdrToken", Ref: RefCdrToken, Fields: []Field{
	{Name: "country_code", Card: One, Type: countryCode},
	{Name: "party_id", Card: One, Type: partyID},
	{Name: "uid", Card: One, Type: CiString(36)},
	{Name: "type", Card: One, Type: tokenType},
	{Name: "contract_id", Card: One, Type: CiString(36)},
}}

// CdrDimension is mod_cdrs.asciidoc § CdrDimension class.
var CdrDimension = &Object{Name: "CdrDimension", Ref: RefCdrDimension, Fields: []Field{
	{Name: "type", Card: One, Type: cdrDimensionType},
	{Name: "volume", Card: One, Type: Number()},
}, Rules: []Rule{func(c *Checker, m map[string]any) {
	// STATE_OF_CHARGE: "in percentage, values allowed: 0 to 100".
	if m["type"] == "STATE_OF_CHARGE" {
		if f, ok := NumberValue(m["volume"]); ok && (f < 0 || f > 100) {
			c.Fail("volume", "STATE_OF_CHARGE allows 0 to 100", RefCdrDimensionType, m["volume"])
		}
	}
}}}

// ChargingPeriod is mod_cdrs.asciidoc § ChargingPeriod class.
var ChargingPeriod = &Object{Name: "ChargingPeriod", Ref: RefChargingPeriod, Fields: []Field{
	{Name: "start_date_time", Card: One, Type: DateTime()},
	{Name: "dimensions", Card: OneOrMore, Type: Obj(CdrDimension)},
	{Name: "tariff_id", Card: Optional, Type: CiString(36)},
}}

// Session is mod_sessions.asciidoc § Session Object.
var Session = &Object{Name: "Session", Ref: RefSession, Fields: []Field{
	{Name: "country_code", Card: One, Type: countryCode},
	{Name: "party_id", Card: One, Type: partyID},
	{Name: "id", Card: One, Type: CiString(36)},
	{Name: "start_date_time", Card: One, Type: DateTime()},
	{Name: "end_date_time", Card: Optional, Type: DateTime()},
	{Name: "kwh", Card: One, Type: Number()},
	{Name: "cdr_token", Card: One, Type: Obj(CdrToken)},
	{Name: "auth_method", Card: One, Type: authMethod},
	{Name: "authorization_reference", Card: Optional, Type: CiString(36)},
	{Name: "location_id", Card: One, Type: CiString(36)},
	{Name: "evse_uid", Card: One, Type: CiString(36)},
	{Name: "connector_id", Card: One, Type: CiString(36)},
	{Name: "meter_id", Card: Optional, Type: String(255)},
	{Name: "currency", Card: One, Type: currency},
	{Name: "charging_periods", Card: Many, Type: Obj(ChargingPeriod)},
	{Name: "total_cost", Card: Optional, Type: Obj(Price)},
	{Name: "status", Card: One, Type: sessionStatus},
	{Name: "last_updated", Card: One, Type: DateTime()},
}, Rules: []Rule{
	startBeforeEnd(RefSession),
	periodsInOrder(RefChargingPeriod),
	nonNegative("kwh", RefSession),
}}

// SessionPatchRules are the cross-field rules that hold for a PATCH body on
// its own: the fields it carries must agree with each other.
var SessionPatchRules = []Rule{periodsInOrder(RefChargingPeriod)}

// ChargingPreferences is mod_sessions.asciidoc § ChargingPreferences Object.
var ChargingPreferences = &Object{Name: "ChargingPreferences", Ref: RefChargingPrefs, Fields: []Field{
	{Name: "profile_type", Card: One, Type: profileType},
	{Name: "departure_time", Card: Optional, Type: DateTime()},
	{Name: "energy_need", Card: Optional, Type: Number()},
	{Name: "discharge_allowed", Card: Optional, Type: Bool()},
}}

// CdrLocation is mod_cdrs.asciidoc § CdrLocation class.
var CdrLocation = &Object{Name: "CdrLocation", Ref: RefCdrLocation, Fields: []Field{
	{Name: "id", Card: One, Type: CiString(36)},
	{Name: "name", Card: Optional, Type: String(255)},
	{Name: "address", Card: One, Type: String(45)},
	{Name: "city", Card: One, Type: String(45)},
	{Name: "postal_code", Card: Optional, Type: String(10)},
	{Name: "state", Card: Optional, Type: String(20)},
	{Name: "country", Card: One, Type: country3},
	{Name: "coordinates", Card: One, Type: Obj(GeoLocation)},
	{Name: "evse_uid", Card: One, Type: CiString(36)},
	{Name: "evse_id", Card: One, Type: CiString(48)},
	{Name: "connector_id", Card: One, Type: CiString(36)},
	{Name: "connector_standard", Card: One, Type: connectorType},
	{Name: "connector_format", Card: One, Type: connectorFormat},
	{Name: "connector_power_type", Card: One, Type: powerType},
}}

var signedValue = &Object{Name: "SignedValue", Ref: "mod_cdrs.asciidoc § SignedValue class", Fields: []Field{
	{Name: "nature", Card: One, Type: CiString(32)},
	{Name: "plain_data", Card: One, Type: String(5000)},
	{Name: "signed_data", Card: One, Type: String(5000)},
}}

var signedData = &Object{Name: "SignedData", Ref: RefSignedData, Fields: []Field{
	{Name: "encoding_method", Card: One, Type: CiString(36)},
	{Name: "encoding_method_version", Card: Optional, Type: Int()},
	{Name: "public_key", Card: Optional, Type: String(512)},
	{Name: "signed_values", Card: OneOrMore, Type: Obj(signedValue)},
	{Name: "url", Card: Optional, Type: String(512)},
}}

// PriceComponent is mod_tariffs.asciidoc § PriceComponent class.
var PriceComponent = &Object{Name: "PriceComponent", Ref: RefPriceComponent, Fields: []Field{
	{Name: "type", Card: One, Type: tariffDimensionType},
	{Name: "price", Card: One, Type: Number()},
	{Name: "vat", Card: Optional, Type: Number()},
	{Name: "step_size", Card: One, Type: Range(Int(), 0, 1e12, RefPriceComponent)},
}}

// TariffRestrictions is mod_tariffs.asciidoc § TariffRestrictions class.
var TariffRestrictions = &Object{Name: "TariffRestrictions", Ref: RefTariffRestrictions, Fields: []Field{
	{Name: "start_time", Card: Optional, Type: timeOfDay},
	{Name: "end_time", Card: Optional, Type: timeOfDay},
	{Name: "start_date", Card: Optional, Type: date},
	{Name: "end_date", Card: Optional, Type: date},
	{Name: "min_kwh", Card: Optional, Type: Number()},
	{Name: "max_kwh", Card: Optional, Type: Number()},
	{Name: "min_current", Card: Optional, Type: Number()},
	{Name: "max_current", Card: Optional, Type: Number()},
	{Name: "min_power", Card: Optional, Type: Number()},
	{Name: "max_power", Card: Optional, Type: Number()},
	{Name: "min_duration", Card: Optional, Type: Int()},
	{Name: "max_duration", Card: Optional, Type: Int()},
	{Name: "day_of_week", Card: Many, Type: dayOfWeek},
	{Name: "reservation", Card: Optional, Type: reservationRestr},
}}

// TariffElement is mod_tariffs.asciidoc § TariffElement class.
var TariffElement = &Object{Name: "TariffElement", Ref: RefTariffElement, Fields: []Field{
	{Name: "price_components", Card: OneOrMore, Type: Obj(PriceComponent)},
	{Name: "restrictions", Card: Optional, Type: Obj(TariffRestrictions)},
}, Rules: []Rule{func(c *Checker, m map[string]any) {
	// "A reservation can only have: FLAT and TIME TariffDimensions".
	r, _ := m["restrictions"].(map[string]any)
	if r == nil || r["reservation"] == nil {
		return
	}
	pcs, _ := m["price_components"].([]any)
	for i, e := range pcs {
		pc, _ := e.(map[string]any)
		if t := pc["type"]; t != "FLAT" && t != "TIME" {
			c.Fail(fmt.Sprintf("price_components[%d].type", i), "a reservation can only have FLAT and TIME TariffDimensions", RefTariffRestrictions, t)
		}
	}
}}}

var priceLimit = &Object{Name: "PriceLimit", Ref: RefPriceLimit, Fields: []Field{
	{Name: "before_taxes", Card: One, Type: Number()},
	{Name: "after_taxes", Card: Optional, Type: Number()},
}}

// Tariff is mod_tariffs.asciidoc § Tariff Object.
var Tariff = &Object{Name: "Tariff", Ref: RefTariff, Fields: []Field{
	{Name: "country_code", Card: One, Type: countryCode},
	{Name: "party_id", Card: One, Type: partyID},
	{Name: "id", Card: One, Type: CiString(36)},
	{Name: "currency", Card: One, Type: currency},
	{Name: "type", Card: Optional, Type: tariffType},
	{Name: "tariff_alt_text", Card: Many, Type: Obj(DisplayText)},
	{Name: "tariff_alt_url", Card: Optional, Type: URL()},
	{Name: "min_price", Card: Optional, Type: Obj(priceLimit)},
	{Name: "max_price", Card: Optional, Type: Obj(priceLimit)},
	{Name: "preauthorize_amount", Card: Optional, Type: Number()},
	{Name: "elements", Card: OneOrMore, Type: Obj(TariffElement)},
	{Name: "tax_included", Card: One, Type: taxIncluded},
	{Name: "start_date_time", Card: Optional, Type: DateTime()},
	{Name: "end_date_time", Card: Optional, Type: DateTime()},
	{Name: "energy_mix", Card: Optional, Type: Obj(EnergyMix)},
	{Name: "last_updated", Card: One, Type: DateTime()},
}}

// CDR is mod_cdrs.asciidoc § CDR Object.
var CDR = &Object{Name: "CDR", Ref: RefCDR, Fields: []Field{
	{Name: "country_code", Card: One, Type: countryCode},
	{Name: "party_id", Card: One, Type: partyID},
	{Name: "id", Card: One, Type: CiString(39)},
	{Name: "start_date_time", Card: One, Type: DateTime()},
	{Name: "end_date_time", Card: One, Type: DateTime()},
	{Name: "session_id", Card: Optional, Type: CiString(36)},
	{Name: "cdr_token", Card: One, Type: Obj(CdrToken)},
	{Name: "auth_method", Card: One, Type: authMethod},
	{Name: "authorization_reference", Card: Optional, Type: CiString(36)},
	{Name: "cdr_location", Card: One, Type: Obj(CdrLocation)},
	{Name: "meter_id", Card: Optional, Type: String(255)},
	{Name: "currency", Card: One, Type: currency},
	{Name: "tariffs", Card: Many, Type: Obj(Tariff)},
	{Name: "charging_periods", Card: OneOrMore, Type: Obj(ChargingPeriod)},
	{Name: "signed_data", Card: Optional, Type: Obj(signedData)},
	{Name: "total_cost", Card: One, Type: Obj(Price)},
	{Name: "total_fixed_cost", Card: Optional, Type: Obj(Price)},
	{Name: "total_energy", Card: One, Type: Number()},
	{Name: "total_energy_cost", Card: Optional, Type: Obj(Price)},
	{Name: "total_time", Card: One, Type: Number()},
	{Name: "total_time_cost", Card: Optional, Type: Obj(Price)},
	{Name: "total_parking_time", Card: Optional, Type: Number()},
	{Name: "total_parking_cost", Card: Optional, Type: Obj(Price)},
	{Name: "total_reservation_cost", Card: Optional, Type: Obj(Price)},
	{Name: "remark", Card: Optional, Type: String(255)},
	{Name: "invoice_reference_id", Card: Optional, Type: CiString(39)},
	{Name: "credit", Card: Optional, Type: Bool()},
	{Name: "credit_reference_id", Card: Optional, Type: CiString(39)},
	{Name: "home_charging_compensation", Card: Optional, Type: Bool()},
	{Name: "last_updated", Card: One, Type: DateTime()},
}, Rules: []Rule{
	startBeforeEnd(RefCDR),
	periodsInOrder(RefChargingPeriod),
	cdrCreditRules,
	cdrNoSessionOnlyDimensions,
	cdrEnergyAddsUp,
	cdrTimes,
	cdrCostMatchesTariffs,
	nonNegative("total_energy", RefCDR),
	nonNegative("total_time", RefCDR),
}}

// LocationReferences is mod_tokens.asciidoc § LocationReferences class.
var LocationReferences = &Object{Name: "LocationReferences", Ref: RefLocationReferences, Fields: []Field{
	{Name: "location_id", Card: One, Type: CiString(36)},
	{Name: "evse_uids", Card: Many, Type: CiString(36)},
}}

var energyContract = &Object{Name: "EnergyContract", Ref: "mod_tokens.asciidoc § EnergyContract class", Fields: []Field{
	{Name: "supplier_name", Card: One, Type: String(64)},
	{Name: "contract_id", Card: Optional, Type: String(64)},
}}

// Token is mod_tokens.asciidoc § Token Object.
var Token = &Object{Name: "Token", Ref: RefToken, Fields: []Field{
	{Name: "country_code", Card: One, Type: countryCode},
	{Name: "party_id", Card: One, Type: partyID},
	{Name: "uid", Card: One, Type: CiString(36)},
	{Name: "type", Card: One, Type: tokenType},
	{Name: "contract_id", Card: One, Type: CiString(36)},
	{Name: "visual_number", Card: Optional, Type: String(64)},
	{Name: "issuer", Card: One, Type: String(64)},
	{Name: "group_id", Card: Optional, Type: CiString(36)},
	{Name: "valid", Card: One, Type: Bool()},
	{Name: "whitelist", Card: One, Type: whitelistType},
	{Name: "language", Card: Optional, Type: language},
	{Name: "default_profile_type", Card: Optional, Type: profileType},
	{Name: "energy_contract", Card: Optional, Type: Obj(energyContract)},
	{Name: "last_updated", Card: One, Type: DateTime()},
}}

// AuthorizationInfo is mod_tokens.asciidoc § AuthorizationInfo Object.
var AuthorizationInfo = &Object{Name: "AuthorizationInfo", Ref: RefAuthorizationInfo, Fields: []Field{
	{Name: "allowed", Card: One, Type: allowedType},
	{Name: "token", Card: One, Type: Obj(Token)},
	{Name: "location", Card: Optional, Type: Obj(LocationReferences)},
	{Name: "authorization_reference", Card: Optional, Type: CiString(36)},
	{Name: "info", Card: Optional, Type: Obj(DisplayText)},
}}

// CommandResponse is mod_commands.asciidoc § CommandResponse Object.
var CommandResponse = &Object{Name: "CommandResponse", Ref: RefCommandResponse, Fields: []Field{
	{Name: "result", Card: One, Type: commandResponseType},
	{Name: "timeout", Card: One, Type: Range(Int(), 0, 1e9, RefCommandResponse)},
	{Name: "message", Card: Many, Type: Obj(DisplayText)},
}}

// CommandResult is mod_commands.asciidoc § CommandResult Object.
var CommandResult = &Object{Name: "CommandResult", Ref: RefCommandResult, Fields: []Field{
	{Name: "result", Card: One, Type: commandResultType},
	{Name: "message", Card: Many, Type: Obj(DisplayText)},
}}

// CancelReservation is mod_commands.asciidoc § CancelReservation Object.
var CancelReservation = &Object{Name: "CancelReservation", Ref: RefCancelReservation, Fields: []Field{
	{Name: "response_url", Card: One, Type: URL()},
	{Name: "reservation_id", Card: One, Type: CiString(36)},
}}

// ReserveNow is mod_commands.asciidoc § ReserveNow Object.
var ReserveNow = &Object{Name: "ReserveNow", Ref: RefReserveNow, Fields: []Field{
	{Name: "response_url", Card: One, Type: URL()},
	{Name: "token", Card: One, Type: Obj(Token)},
	{Name: "expiry_date", Card: One, Type: DateTime()},
	{Name: "reservation_id", Card: One, Type: CiString(36)},
	{Name: "location_id", Card: One, Type: CiString(36)},
	{Name: "evse_uid", Card: Optional, Type: CiString(36)},
	{Name: "authorization_reference", Card: Optional, Type: CiString(36)},
}}

// StartSession is mod_commands.asciidoc § StartSession Object.
var StartSession = &Object{Name: "StartSession", Ref: RefStartSession, Fields: []Field{
	{Name: "response_url", Card: One, Type: URL()},
	{Name: "token", Card: One, Type: Obj(Token)},
	{Name: "location_id", Card: One, Type: CiString(36)},
	{Name: "evse_uid", Card: Optional, Type: CiString(36)},
	{Name: "connector_id", Card: Optional, Type: CiString(36)},
	{Name: "authorization_reference", Card: Optional, Type: CiString(36)},
}, Rules: []Rule{func(c *Checker, m map[string]any) {
	// evse_uid: "Required when connector_id is set."
	if m["connector_id"] != nil && m["evse_uid"] == nil {
		c.Missing("evse_uid", "evse_uid is required when connector_id is set", RefStartSession)
	}
}}}

// StopSession is mod_commands.asciidoc § StopSession Object.
var StopSession = &Object{Name: "StopSession", Ref: RefStopSession, Fields: []Field{
	{Name: "response_url", Card: One, Type: URL()},
	{Name: "session_id", Card: One, Type: CiString(36)},
}}

// UnlockConnector is mod_commands.asciidoc § UnlockConnector Object.
var UnlockConnector = &Object{Name: "UnlockConnector", Ref: RefUnlockConnector, Fields: []Field{
	{Name: "response_url", Card: One, Type: URL()},
	{Name: "location_id", Card: One, Type: CiString(36)},
	{Name: "evse_uid", Card: One, Type: CiString(36)},
	{Name: "connector_id", Card: One, Type: CiString(36)},
}}

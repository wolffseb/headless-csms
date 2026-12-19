package ocpi

import "net/http"

// The routing headers, transport_and_format.asciidoc § Message Routing
// Headers. HTTP header names are case-insensitive; these are the spec's
// spelling.
const (
	HeaderToPartyID       = "OCPI-to-party-id"
	HeaderToCountryCode   = "OCPI-to-country-code"
	HeaderFromPartyID     = "OCPI-from-party-id"
	HeaderFromCountryCode = "OCPI-from-country-code"
)

// Party is an OCPI party: a country code and a party id.
type Party struct {
	CountryCode string
	PartyID     string
}

// IsZero reports whether p names no party.
func (p Party) IsZero() bool { return p.CountryCode == "" || p.PartyID == "" }

// configurationModules are the modules that are not routed:
// "The requests/responses to/from Configuration Modules: Credentials,
// Versions and Hub Client Info are not to be routed ... Thus routing headers
// SHALL NOT be used with these modules." Every other module is a Functional
// Module, whose requests and responses carry them: "these four headers SHALL
// be implemented for any request/response to/from a Functional Module".
var configurationModules = map[string]bool{"credentials": true, "versions": true, "hubclientinfo": true}

// IsFunctionalModule reports whether requests to and responses from the
// module carry the routing headers.
func IsFunctionalModule(identifier string) bool { return !configurationModules[identifier] }

// SetRouting sets the routing headers of a message from one party to
// another. A zero party leaves its pair out.
func SetRouting(h http.Header, from, to Party) {
	if !from.IsZero() {
		h.Set(HeaderFromCountryCode, from.CountryCode)
		h.Set(HeaderFromPartyID, from.PartyID)
	}
	if !to.IsZero() {
		h.Set(HeaderToCountryCode, to.CountryCode)
		h.Set(HeaderToPartyID, to.PartyID)
	}
}

// routed answers a Functional Module's request with the routing headers of
// a direct response between two platforms: "Direct response ... TO:
// Requesting-party, FROM: Receiving-party" (§ Party to Party (without Hub)).
// The requesting party is the one the request names in its FROM headers, or
// else the registered partner.
func (s *Server) routed(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		to := Party{CountryCode: r.Header.Get(HeaderFromCountryCode), PartyID: r.Header.Get(HeaderFromPartyID)}
		if to.IsZero() && s.opts.Partner != nil {
			to, _ = s.opts.Partner()
		}
		SetRouting(w.Header(), s.opts.Party, to)
		h.ServeHTTP(w, r)
	})
}

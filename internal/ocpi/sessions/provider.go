package sessions

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

// MaxLimit is the most Sessions one page returns, and the page size when the
// client names none. X-Limit reports it, or the client's smaller limit.
const MaxLimit = 100

// History is the part of core the Sender interface reads. *core.Service
// satisfies it.
type History interface {
	Sessions() []core.Session
	Session(id string) (core.Session, bool)
}

// ProviderOptions configure a Provider.
type ProviderOptions struct {
	Config  *config.Config
	History History
	// URL is the module's advertised URL, e.g.
	// "http://192.168.1.10:8080/ocpi/2.3.0/sessions". Link headers point
	// there, so a client follows the same address it was given.
	URL string
}

// Provider serves the Sessions Sender interface (mod_sessions.asciidoc §
// Sender Interface): the partner pulls the sessions it missed, or wants to
// reconcile, with GET and a date range. It is the pull model next to the
// push of Sender, and serves what core's history holds: every active session
// and the newest completed ones.
type Provider struct {
	cfg     *config.Config
	history History
	url     string
}

// NewProvider builds the Sender interface.
func NewProvider(opts ProviderOptions) (*Provider, error) {
	if opts.Config == nil || opts.History == nil {
		return nil, errors.New("sessions: Config and History are required")
	}
	if opts.URL == "" {
		return nil, errors.New("sessions: URL is required")
	}
	return &Provider{cfg: opts.Config, history: opts.History, url: opts.URL}, nil
}

// Module is the Provider as it mounts on the OCPI server. Every route needs
// module access: TOKEN_C, once the counterparty has registered.
func (p *Provider) Module() ocpi.Module {
	return ocpi.Module{
		Identifier: "sessions",
		Role:       ocpi.RoleSender,
		Access:     ocpi.AccessModules,
		Routes: []ocpi.Route{
			{Method: http.MethodGet, Handler: p.serveList},
			{Method: http.MethodPut, Path: "{session_id}/charging_preferences", Handler: p.servePreferences},
		},
	}
}

// serveList answers GET {sessions}?date_from&date_to&offset&limit.
//
// Which sessions: "Only Sessions with `last_update` between the given
// `{date_from}` (including) and `{date_to}` (excluding) will be returned."
// (mod_sessions.asciidoc § Request Parameters). Those that are shareable, the
// same rule as the push: a session without an eMSP token cannot be a valid
// Session and is neither pushed nor served.
//
// date_from is Required "yes" in the parameter table of the Sessions module,
// unlike CDRs and Locations. The module's own examples call the endpoint
// without it ("sessions/?offset=50"), so the specification contradicts itself;
// the stricter reading is taken: a request without date_from is answered with
// 2001, saying so.
//
// The order is the one that stays the same while a client crawls the pages:
// "It is best practice to return the oldest objects first, that is, order the
// objects by creation date ascending" (transport_and_format.asciidoc §
// Paginated Response). A session's last_updated changes as it runs, so it is
// the start that orders them, and the id that breaks a tie.
func (p *Provider) serveList(w http.ResponseWriter, r *http.Request) {
	q, err := ocpi.ParsePageQuery(r.URL.Query(), MaxLimit)
	if err != nil {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, err.Error(), nil)
		return
	}
	if q.RawFrom == "" {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters,
			"date_from is required for Sessions (mod_sessions.asciidoc, Sender Interface, GET request parameters)", nil)
		return
	}

	var matched []core.Session
	for _, se := range p.history.Sessions() {
		if se.Shareable() && q.Contains(se.LastUpdated) {
			matched = append(matched, se)
		}
	}
	slices.SortFunc(matched, func(a, b core.Session) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	out := make([]session, len(matched))
	for i, se := range matched {
		out[i] = putOf(p.cfg, se)
	}
	ocpi.WritePage(w, p.url, q, out)
}

// servePreferences answers PUT {sessions}/{session_id}/charging_preferences.
//
// cpms does no smart charging on a driver's preferences, so none of its EVSEs
// has CHARGING_PREFERENCES_CAPABLE, and the specification says what a CPO does
// then: "If a PUT with `ChargingPreferences` is received for an EVSE that does
// not have the capability `CHARGING_PREFERENCES_CAPABLE`, the receiver should
// respond with an HTTP status of 404 and an OCPI status code of 2001"
// (mod_sessions.asciidoc § ChargingPreferencesResponse). So every PUT for a
// session cpms has is answered so. A session cpms does not have gets the same
// answer, with its own message: nothing there can be set (the specification
// names no other answer).
//
// A body that is not JSON is HTTP 400, as for every request.
func (p *Provider) servePreferences(w http.ResponseWriter, r *http.Request) {
	var prefs map[string]any
	if !ocpi.DecodeJSON(w, r, &prefs) {
		return
	}
	id := r.PathValue("session_id")
	se, ok := p.history.Session(id)
	if !ok || !se.Shareable() {
		ocpi.WriteError(w, http.StatusNotFound, ocpi.StatusInvalidParameters, "unknown session "+id)
		return
	}
	ocpi.WriteError(w, http.StatusNotFound, ocpi.StatusInvalidParameters,
		"EVSE "+se.EVSEUID+" does not have the capability CHARGING_PREFERENCES_CAPABLE")
}

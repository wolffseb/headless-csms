package cdrs

import (
	"errors"
	"net/http"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

// MaxLimit is the most CDRs one page returns, and the page size when the
// client names none. X-Limit reports it, or the client's smaller limit.
const MaxLimit = 100

// History is the part of core the Sender interface reads. *core.Service
// satisfies it.
type History interface {
	CDRs() []core.CDR
}

// ProviderOptions configure a Provider.
type ProviderOptions struct {
	History History
	// URL is the module's advertised URL, e.g.
	// "http://192.168.1.10:8080/ocpi/2.3.0/cdrs". Link headers point there,
	// so a client follows the same address it was given.
	URL string
}

// Provider serves the CDRs Sender interface (mod_cdrs.asciidoc § Sender
// Interface): the partner pulls the CDRs it missed with GET and a date range.
// It is the pull model next to the push of Sender, and serves what core
// keeps: every pending CDR and the newest settled ones.
type Provider struct {
	history History
	url     string
}

// NewProvider builds the Sender interface.
func NewProvider(opts ProviderOptions) (*Provider, error) {
	if opts.History == nil {
		return nil, errors.New("cdrs: History is required")
	}
	if opts.URL == "" {
		return nil, errors.New("cdrs: URL is required")
	}
	return &Provider{history: opts.History, url: opts.URL}, nil
}

// Module is the Provider as it mounts on the OCPI server. Every route needs
// module access: TOKEN_C, once the counterparty has registered.
func (p *Provider) Module() ocpi.Module {
	return ocpi.Module{
		Identifier: "cdrs",
		Role:       ocpi.RoleSender,
		Access:     ocpi.AccessModules,
		Routes:     []ocpi.Route{{Method: http.MethodGet, Handler: p.serveList}},
	}
}

// serveList answers GET {cdrs}?[date_from]&[date_to]&[offset]&[limit].
//
// Which CDRs: "only CDRs with `last_updated` between the given `{date_from}`
// (including) and `{date_to}` (excluding) will be returned"
// (mod_cdrs.asciidoc § Request Parameters), and both are optional here. Every
// CDR core holds is served, whatever the state of its push: the partner pulls
// precisely what a lost push did not bring. A CDR is never changed once sealed,
// so its last_updated is its creation time ("which in the current version of
// OCPI can only be the creation Date/Time"); a credit CDR is a CDR of its own,
// created later. Every CDR core holds was built from a shareable session, so
// there is nothing to leave out.
//
// The order is core's, by creation ascending, the oldest first: "It is best
// practice to return the oldest objects first, that is, order the objects by
// creation date ascending" (transport_and_format.asciidoc § Paginated
// Response). A CDR never changes, so the order never does.
func (p *Provider) serveList(w http.ResponseWriter, r *http.Request) {
	q, err := ocpi.ParsePageQuery(r.URL.Query(), MaxLimit)
	if err != nil {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, err.Error(), nil)
		return
	}
	var matched []cdr
	for _, c := range p.history.CDRs() {
		if q.Contains(c.LastUpdated) {
			matched = append(matched, wire(c))
		}
	}
	ocpi.WritePage(w, p.url, q, matched)
}

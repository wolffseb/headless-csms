package locations

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

// MaxLimit is the most Locations one page returns, and the page size when the
// client names none. X-Limit reports it, or the client's smaller limit.
const MaxLimit = 100

// Snapshotter is the part of core the module reads. *core.Service satisfies
// it.
type Snapshotter interface {
	Snapshot() core.Snapshot
}

// Options configure a Sender.
type Options struct {
	// Config holds the static Location. Its ModTime stamps the static data's
	// last_updated; zero (a config that did not come from a file) means the
	// time the Sender is built.
	Config *config.Config
	// Core supplies the live EVSE status.
	Core Snapshotter
	// URL is the module's advertised URL, e.g.
	// "http://192.168.1.10:8080/ocpi/2.3.0/locations". Link headers point
	// there, so a client follows the same address it was given.
	URL string
}

// Sender serves the Locations Sender interface.
type Sender struct {
	url string
	// all returns every Location, oldest first. There is one, built per
	// request so its status is current; tests replace it to page over more.
	all func() []Location
}

// NewSender builds the module. The config file's time is read here, once:
// config is not reloaded, so there is nothing to stat per request.
func NewSender(opts Options) (*Sender, error) {
	if opts.Config == nil || opts.Core == nil {
		return nil, errors.New("locations: Config and Core are required")
	}
	if opts.URL == "" {
		return nil, errors.New("locations: URL is required")
	}
	staticAt := opts.Config.ModTime
	if staticAt.IsZero() {
		staticAt = time.Now()
	}
	cfg, svc := opts.Config, opts.Core
	return &Sender{
		url: opts.URL,
		all: func() []Location { return []Location{Build(cfg, staticAt, svc.Snapshot())} },
	}, nil
}

// Module is the Sender as it mounts on the OCPI server. Every route needs
// module access: TOKEN_C, once the counterparty has registered.
func (s *Sender) Module() ocpi.Module {
	return ocpi.Module{
		Identifier: "locations",
		Role:       ocpi.RoleSender,
		Access:     ocpi.AccessModules,
		Routes: []ocpi.Route{
			{Method: http.MethodGet, Handler: s.serveList},
			{Method: http.MethodGet, Path: "{location_id}", Handler: s.serveLocation},
			{Method: http.MethodGet, Path: "{location_id}/{evse_uid}", Handler: s.serveEVSE},
			{Method: http.MethodGet, Path: "{location_id}/{evse_uid}/{connector_id}", Handler: s.serveConnector},
		},
	}
}

func (s *Sender) serveList(w http.ResponseWriter, r *http.Request) {
	p, err := ocpi.ParsePageQuery(r.URL.Query(), MaxLimit)
	if err != nil {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, err.Error(), nil)
		return
	}

	var matched []Location
	for _, l := range s.all() {
		if p.Contains(l.LastUpdated.Time()) {
			matched = append(matched, l)
		}
	}
	ocpi.WritePage(w, s.url, p, matched)
}

// find resolves the path segments that are present, answering 404 with 2003
// for the first that names nothing. OCPI ids are CiStrings, so case does not
// matter.
func (s *Sender) find(w http.ResponseWriter, r *http.Request) (Location, bool) {
	id := r.PathValue("location_id")
	for _, l := range s.all() {
		if strings.EqualFold(l.ID, id) {
			return l, true
		}
	}
	unknown(w, "location", id)
	return Location{}, false
}

func (s *Sender) findEVSE(w http.ResponseWriter, r *http.Request) (EVSE, bool) {
	l, ok := s.find(w, r)
	if !ok {
		return EVSE{}, false
	}
	uid := r.PathValue("evse_uid")
	e, ok := l.evse(uid)
	if !ok {
		unknown(w, "EVSE", uid)
	}
	return e, ok
}

func unknown(w http.ResponseWriter, what, id string) {
	ocpi.WriteError(w, http.StatusNotFound, ocpi.StatusUnknownLocation, fmt.Sprintf("unknown %s %q", what, id))
}

func (s *Sender) serveLocation(w http.ResponseWriter, r *http.Request) {
	if l, ok := s.find(w, r); ok {
		ocpi.WriteOK(w, l)
	}
}

func (s *Sender) serveEVSE(w http.ResponseWriter, r *http.Request) {
	if e, ok := s.findEVSE(w, r); ok {
		ocpi.WriteOK(w, e)
	}
}

func (s *Sender) serveConnector(w http.ResponseWriter, r *http.Request) {
	e, ok := s.findEVSE(w, r)
	if !ok {
		return
	}
	id := r.PathValue("connector_id")
	c, ok := e.connector(id)
	if !ok {
		unknown(w, "connector", id)
		return
	}
	ocpi.WriteOK(w, c)
}

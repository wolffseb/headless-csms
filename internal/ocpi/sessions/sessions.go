// Package sessions pushes cpms's OCPI sessions to the registered partner: the
// Sessions module with cpms as the CPO, the Sender of the push model
// (mod_sessions.asciidoc, "Push model").
//
// Per session, in this order:
//
//   - PUT of the whole Session when it has not been sent yet: after the OCPP
//     StartTransaction, and again after a restart or a new partner
//     registration, or a PATCH that failed;
//   - PATCH with what changed when the session changes: kwh, status, the
//     charging periods added since the last send (a PATCH with charging_periods
//     ADDS them: "this SHALL be processed as a request to add all the
//     ChargingPeriod objects to the existing Session"), end_date_time, and
//     always last_updated ("Any request to the PATCH method SHALL contain the
//     last_updated field");
//   - the final PATCH carries status COMPLETED.
//
// The design is the one of internal/ocpi/push: a dirty flag per object, not a
// queue. One subscriber goroutine reads the core bus and marks the session
// dirty; one worker goroutine per session owns its debounce and backoff timer.
// When it fires, the worker reads the session's current state from core and
// sends it. So a burst of meter readings is one PATCH, and an older state can
// never go out after a newer one: there is only one worker per session, it
// sends one request at a time, and each carries the state at send time. A
// PATCH is never sent before the PUT of its session was accepted, because the
// worker only PATCHes after a PUT it saw succeed.
//
// A PATCH that failed may or may not have been applied by the partner, and
// repeating it would add its periods twice. So after any failed PATCH the next
// request is a PUT of the whole current session, which replaces the object and
// its charging periods and so is safe to repeat. A failed attempt is retried
// with backoff, as everywhere in cpms. It is the current state that is
// retried, never a queued message, which is what the spec asks for ("OCPI
// messages SHOULD NOT be queued").
//
// Nothing is sent while no partner is registered, or when the partner lists
// no sessions receiver; the sessions are recorded by core regardless. Core
// holds them (up to core.MaxCompletedSessions completed ones) for the partner
// to fetch when it is back, which is how OCPI recovers from lost pushes.
package sessions

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/client"
	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// subscriberName is how the sender shows up in core's drop counts.
const subscriberName = "ocpi-sessions"

// Core is the part of core the sender reads. *core.Service satisfies it.
type Core interface {
	Subscribe(name string) (<-chan core.Event, func())
	Session(id string) (core.Session, bool)
	Sessions() []core.Session
	// Drops is cumulative and never resets.
	Drops() map[string]uint64
}

// Registration is the part of the credentials module the sender reads, at send
// time. *credentials.Registrar satisfies it.
type Registration interface {
	Registration() *state.OCPIRegistration
	// Begin scopes a call to the registration read from Registration, see
	// credentials.Registrar.Begin.
	Begin(ctx context.Context, registration time.Time) (context.Context, context.CancelFunc, bool)
	Client() *client.Client
}

// Stopper is a scheduled callback that can be cancelled, as *time.Timer is.
type Stopper interface {
	Stop() bool
}

// Options configure a Sender.
type Options struct {
	// Config gives our country code and party id for the URLs, and the push
	// tuning (ocpi.push.debounce, ocpi.push.max_retries).
	Config *config.Config
	Core   Core
	// Registration is read at send time, so a registration made while running
	// starts the push with the next change and an unregistration stops it.
	Registration Registration
	Log          *slog.Logger

	// AfterFunc schedules the debounce and backoff waits; nil means
	// time.AfterFunc. Tests drive it with internal/clocktest.
	AfterFunc func(time.Duration, func()) Stopper
	// Now stamps Status; nil means time.Now.
	Now func() time.Time
	// Backoff is the wait before retry n (1 for the first); nil means
	// client.Backoff.
	Backoff func(retry int) time.Duration
}

// Status is what `cpms status` can show about the session push.
type Status struct {
	// LastSuccess is when the last request was accepted; zero if none yet.
	LastSuccess time.Time
	// LastError is why the last failing attempt failed, and LastErrorAt when.
	// A later success does not clear them: compare the two times.
	LastError   string
	LastErrorAt time.Time
	// Pending is how many sessions have a change waiting out its debounce or
	// backoff, or being sent.
	Pending int
}

// Sender pushes sessions. Build it with New and run it with Start.
type Sender struct {
	opts    Options
	log     *slog.Logger
	after   func(time.Duration, func()) Stopper
	now     func() time.Time
	backoff func(int) time.Duration

	pending atomic.Int64

	mu      sync.Mutex
	workers map[string]*worker
	// over is the last_updated of each session that was brought to its end
	// (or found not to need sending) and its worker retired, so that a late
	// event of the same state does not start a worker that sends it again.
	over   map[string]time.Time
	status Status
	ctx    context.Context

	wg sync.WaitGroup
}

// New builds a Sender. Nothing runs until Start.
func New(opts Options) (*Sender, error) {
	if opts.Config == nil || opts.Core == nil || opts.Registration == nil {
		return nil, errors.New("sessions: Config, Core and Registration are required")
	}
	s := &Sender{opts: opts, log: opts.Log, after: opts.AfterFunc, now: opts.Now, backoff: opts.Backoff,
		workers: make(map[string]*worker), over: make(map[string]time.Time)}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.after == nil {
		s.after = func(d time.Duration, fn func()) Stopper { return time.AfterFunc(d, fn) }
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.backoff == nil {
		s.backoff = client.Backoff
	}
	return s, nil
}

// Start subscribes to the bus and starts pushing. It returns once the
// subscription is in place, so no change after it is missed. Every session
// that is still active is pushed once more, from a PUT: cpms may have been
// restarted, and does not remember what the partner has. Everything stops
// when ctx ends; Wait for it.
func (s *Sender) Start(ctx context.Context) {
	events, unsubscribe := s.opts.Core.Subscribe(subscriberName)
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	s.markActive()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer unsubscribe()
		s.subscribe(ctx, events)
	}()
}

// Wait blocks until every goroutine of the sender has returned, or ctx ends.
func (s *Sender) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Status reports the push's health.
func (s *Sender) Status() Status {
	s.mu.Lock()
	st := s.status
	s.mu.Unlock()
	st.Pending = int(s.pending.Load())
	return st
}

// markActive marks every session that is not over dirty: active ones, and
// reservations waiting for the driver.
func (s *Sender) markActive() {
	for _, se := range s.opts.Core.Sessions() {
		if se.Open() {
			s.mark(se.ID)
		}
	}
}

// subscribe is the bus reader. It only marks sessions dirty: any HTTP here
// would let a slow partner back the bus up.
func (s *Sender) subscribe(ctx context.Context, events <-chan core.Event) {
	var seenDrops uint64
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-events:
			if !ok {
				return
			}
			if e.Kind == core.EventSessionUpdated {
				s.mark(e.SessionID)
			}
			// A lost event costs one redundant send per active session, not
			// a stale partner. A completed session whose event was lost is
			// served by the partner's own GET.
			if n := s.opts.Core.Drops()[subscriberName]; n > seenDrops {
				seenDrops = n
				s.log.Warn("the OCPI sessions push missed bus events; pushing every active session again", "drops", n)
				s.markActive()
			}
		}
	}
}

// mark wakes the session's worker, starting one if there is none.
func (s *Sender) mark(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}
	w, ok := s.workers[id]
	if !ok {
		if at, done := s.over[id]; done {
			if se, found := s.opts.Core.Session(id); !found || se.LastUpdated.Equal(at) {
				return
			}
		}
		w = &worker{s: s, id: id, wake: make(chan struct{}, 1)}
		s.workers[id] = w
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			w.run(s.ctx)
		}()
	}
	w.markDirty()
}

// retire removes a worker that has nothing more to do, unless a change was
// marked in the meantime.
func (s *Sender) retire(w *worker) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(w.wake) > 0 {
		return false
	}
	delete(s.workers, w.id)
	s.over[w.id] = w.seen
	// Entries of sessions core no longer holds are of no use any more.
	if len(s.over) > 2*core.MaxCompletedSessions {
		held := make(map[string]bool)
		for _, se := range s.opts.Core.Sessions() {
			held[se.ID] = true
		}
		for id := range s.over {
			if !held[id] {
				delete(s.over, id)
			}
		}
	}
	return true
}

// worker is one session's push state. Everything but wake is touched only by
// its own goroutine.
type worker struct {
	s  *Sender
	id string
	// wake is the dirty flag: capacity one, set without blocking.
	wake chan struct{}

	// put is whether the partner has the session, from a PUT it accepted;
	// registration is the registration that was for. sentPeriods is how many
	// of the session's periods the partner has, and sentUpdated the
	// last_updated of what it was last sent.
	put          bool
	registration time.Time
	sentPeriods  int
	sentUpdated  time.Time
	// sentStart is the start_date_time the partner has. It moves when a
	// reservation becomes a charging session.
	sentStart time.Time
	// seen is the last_updated of the session as the last attempt read it.
	seen time.Time
}

func (w *worker) markDirty() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// outcome is what one send attempt came to.
type outcome int

const (
	sent      outcome = iota // the partner took it, or there was nothing to send
	retry                    // try again after a backoff
	abandoned                // give up on this change
	finished                 // the session is over and nothing more will be sent
)

// run is the worker loop; see push.worker.run for the timer discipline. The
// debounce window is fixed: a change that arrives while a timer is armed does
// not re-arm it.
func (w *worker) run(ctx context.Context) {
	var (
		fire    <-chan struct{}
		stop    Stopper
		retries int
	)
	arm := func(d time.Duration) {
		c := make(chan struct{}, 1)
		stop = w.s.after(d, func() { c <- struct{}{} })
		fire = c
	}
	idle := func() {
		fire, stop, retries = nil, nil, 0
		w.s.pending.Add(-1)
	}
	defer func() {
		if stop != nil {
			stop.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
			if fire == nil {
				w.s.pending.Add(1)
				arm(w.s.opts.Config.OCPI.Push.Debounce.Duration())
			}
		case <-fire:
			fire, stop = nil, nil
			// The wake token is consumed before the session is read, so a
			// change after the read sets a fresh one (see push.worker.run).
			select {
			case <-w.wake:
			default:
			}
			switch w.send(ctx, retries) {
			case retry:
				retries++
				arm(w.s.backoff(retries))
			case finished:
				idle()
				if w.s.retire(w) {
					return
				}
			default:
				idle()
			}
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// send makes one attempt to bring the partner up to date with the session as
// it is now. retries is how many retries came before it.
func (w *worker) send(ctx context.Context, retries int) outcome {
	s := w.s
	cfg := s.opts.Config

	se, ok := s.opts.Core.Session(w.id)
	if !ok {
		// Pruned from the history before it could be sent.
		return finished
	}
	w.seen = se.LastUpdated
	over := se.Completed()
	idle := sent
	if over {
		idle = finished
	}
	if !se.Shareable() {
		s.log.Debug("not pushing a session: it has no eMSP token, or its EVSE is not in config",
			"session_id", se.ID, "evse", se.EVSEUID)
		return idle
	}
	reg := s.opts.Registration.Registration()
	if reg == nil {
		s.log.Debug("not pushing a session: not registered with an OCPI partner", "session_id", se.ID)
		return idle
	}
	endpoint, ok := credentials.SessionsEndpoint(reg)
	if !ok {
		s.log.Debug("not pushing a session: the partner lists no sessions receiver", "session_id", se.ID)
		return idle
	}
	// What the partner has is what a former partner was sent, or nothing.
	if w.put && !reg.RegisteredAt.Equal(w.registration) {
		w.put = false
	}
	if w.put && se.LastUpdated.Equal(w.sentUpdated) {
		return idle
	}

	target := sessionURL(endpoint, cfg, se.ID)
	bctx, done, ok := s.opts.Registration.Begin(ctx, reg.RegisteredAt)
	if !ok {
		s.log.Debug("not pushing a session: the registration ended", "session_id", se.ID)
		return idle
	}
	defer done()
	rctx := fault.WithModule(ocpi.WithRouting(bctx, routing(cfg, reg)), fault.Sessions)

	method := "PATCH"
	var err error
	if w.put {
		_, err = s.opts.Registration.Client().Patch(rctx, target, patchOf(se, w.sentPeriods, w.sentStart))
	} else {
		method = "PUT"
		_, err = s.opts.Registration.Client().Put(rctx, target, putOf(cfg, se))
	}
	switch {
	case err == nil:
		s.mu.Lock()
		s.status.LastSuccess = s.now()
		s.mu.Unlock()
		w.put, w.registration = true, reg.RegisteredAt
		w.sentPeriods, w.sentUpdated, w.sentStart = len(se.Periods), se.LastUpdated, se.StartedAt
		s.log.Debug("pushed a session", "session_id", se.ID, "method", method, "status", string(se.Status),
			"kwh", se.KWh(), "periods", len(se.Periods))
		return idle
	case ctx.Err() != nil:
		// Shutting down: nobody needs an error for it.
		return abandoned
	case bctx.Err() != nil:
		// The registration ended with the request on the wire.
		w.put = false
		return idle
	}

	// A PATCH that failed may have been applied: the next request replaces
	// the whole object instead of adding to it.
	if method == "PATCH" {
		w.put = false
	}
	s.recordError(err)
	if client.Permanent(err) {
		s.log.Error("OCPI session push failed and will not be retried",
			"session_id", se.ID, "method", method, "reason", client.Describe(err), "error", err)
		return abandonedOr(over)
	}
	if retries >= cfg.OCPI.Push.MaxRetries {
		s.log.Error("OCPI session push failed, giving up",
			"session_id", se.ID, "method", method, "attempts", retries+1, "reason", client.Describe(err), "error", err)
		return abandonedOr(over)
	}
	s.log.Debug("OCPI session push failed, will retry", "session_id", se.ID, "method", method, "retry", retries+1, "error", err)
	return retry
}

// abandonedOr is finished for a session that is over, because nothing will
// wake its worker again, and abandoned for one that is running, whose next
// change will.
func abandonedOr(over bool) outcome {
	if over {
		return finished
	}
	return abandoned
}

func (s *Sender) recordError(err error) {
	s.mu.Lock()
	s.status.LastError = shortReason(err)
	s.status.LastErrorAt = s.now()
	s.mu.Unlock()
}

// shortReason is why an attempt failed, without the URL the client's
// transport error opens with.
func shortReason(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return err.Error()
}

// sessionURL is {sessions_endpoint_url}/{country_code}/{party_id}/{session_id}
// (mod_sessions.asciidoc, "Receiver Interface"), with the country code and
// party id ours, as the CPO's: they are those of the Session object.
func sessionURL(endpoint string, cfg *config.Config, id string) string {
	return strings.TrimRight(endpoint, "/") + "/" + strings.Join([]string{
		url.PathEscape(cfg.OCPI.CountryCode), url.PathEscape(cfg.OCPI.PartyID), url.PathEscape(id),
	}, "/")
}

// routing is the routing headers of a request to the partner: from our party,
// to the partner's eMSP role (when it registered one).
func routing(cfg *config.Config, reg *state.OCPIRegistration) ocpi.Routing {
	r := ocpi.Routing{FromCountryCode: cfg.OCPI.CountryCode, FromPartyID: cfg.OCPI.PartyID}
	if role, ok := credentials.EMSPRole(reg); ok {
		r.ToCountryCode, r.ToPartyID = role.CountryCode, role.PartyID
	}
	return r
}

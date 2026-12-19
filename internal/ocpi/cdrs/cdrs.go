// Package cdrs sends cpms's OCPI CDRs to the registered partner: the CDRs
// module with cpms as the CPO, the Sender of the push model
// (mod_cdrs.asciidoc, "Push model"): "When the CPO creates CDR(s) they push
// them to the relevant eMSP by calling POST on the eMSPs CDRs endpoint".
//
// Core seals a CDR when a session completes and keeps it with its send state.
// This package delivers the ones that are pending: one POST of the stored CDR,
// to the partner's cdrs RECEIVER endpoint, which is {cdr_endpoint_url} itself
// (a CDR is not a client owned object: "POST: Send a new CDR", and the
// partner chooses the object's URL, which it returns in the Location header).
//
// # What counts as sent
//
// The partner accepted the CDR when it answered with an HTTP 2xx and an OCPI
// status_code in 1xxx. Its Location header (Required: yes) is kept with the
// CDR, "can be used by the CPO system to perform a GET on the same CDR". An
// answer without one is accepted all the same, with a warning: the partner
// did take the CDR, and sending it again would only make a duplicate.
//
// # Retrying
//
// A CDR the partner did not accept is sent again, unchanged and with the same
// id, after 1 s, 2 s, 4 s ... up to ocpi.cdrs.max_backoff, until it is
// accepted, also across restarts: pending CDRs are picked up when cpms starts
// and when a partner registers. OCPI says messages "SHOULD NOT be queued"
// (transport_and_format.asciidoc, "Offline behaviour"), which is about
// requests that go stale. A CDR cannot: it is sealed and "cannot be changed
// or replaced once sent", so the same message is always still the right one.
// And a missing bill is the one thing the CPO must not accept. Retrying is
// therefore what the ticket asks for, and the partner can always also pull
// the CDRs it missed (the CDRs sender interface), which is the recovery
// OCPI itself names.
//
// What is retried and what is not:
//
//   - Transport errors (no answer, a timeout, a dropped connection), HTTP 5xx,
//     408, 429, 401, 403, 404, and OCPI status_code 3xxx: retried. None says
//     the CDR is wrong.
//   - An OCPI status_code 2xxx ("Client errors – The data sent by the client
//     can not be processed by the server"), and any other HTTP 4xx: the CDR is
//     refused, and the same bytes would be refused again. cpms stops, logs it at
//     error level, and keeps the CDR as rejected, visible in `cpms cdr list`
//     and `cpms status`. It is sent again only if an operator resends it.
//
// # Never a duplicate of our own making
//
// Each CDR has one worker, which makes one request at a time, so a CDR is
// never in flight twice. The ambiguous case is a request that may have been
// stored although cpms never learnt it: it timed out, the connection dropped,
// the answer was not an OCPI answer, or the partner failed on its side, or
// cpms was stopped while it was on the wire. The CDR is then sent again with
// the same id, which is all OCPI allows ("the ID SHALL be unique per
// country_code/party_id"), and the CDR is marked unconfirmed. OCPI does not
// say what a receiver does with an id it knows. So:
//
//   - If the partner answers with success, the CDR is accepted. Nothing
//     distinguishes this from a first delivery, and that is correct: it holds
//     the CDR, once.
//   - If it refuses the CDR with a client error, cpms does not take that for
//     "accepted": the specification does not say a refusal means "already
//     known". The CDR becomes rejected, flagged as one the partner may already
//     hold, because an earlier attempt's outcome was never known. The log
//     and `cpms cdr list` say so. The operator checks with the partner.
//
// # Order
//
// The CDR and the Session are independent: the CDR sender never waits for the
// sessions sender, nor the other way round, and neither blocks OCPP. To make
// the usual order the sensible one, the first attempt for a CDR waits
// ocpi.push.debounce, the window in which the Session's final PATCH
// (status COMPLETED) goes out. That is a best effort and no guarantee: if the
// partner is slow for the session, the CDR can be first.
package cdrs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"sync"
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
const subscriberName = "ocpi-cdrs"

// Core is the part of core the sender uses. *core.Service satisfies it.
type Core interface {
	Subscribe(name string) (<-chan core.Event, func())
	CDR(id string) (core.CDR, bool)
	CDRs() []core.CDR
	CDRCounts() (pending, rejected int)
	UpdateCDRSend(id string, fn func(*core.CDRSend)) (core.CDR, bool)
	// Drops is cumulative and never resets.
	Drops() map[string]uint64
}

// Registration is the part of the credentials module the sender uses.
// *credentials.Registrar satisfies it.
type Registration interface {
	Registration() *state.OCPIRegistration
	Client() *client.Client
	// Begin scopes a call to the registration read from Registration, see
	// credentials.Registrar.Begin.
	Begin(ctx context.Context, registration time.Time) (context.Context, context.CancelFunc, bool)
	OnRegistered(fn func())
}

// Stopper is a scheduled callback that can be cancelled, as *time.Timer is.
type Stopper interface {
	Stop() bool
}

// Options configure a Sender.
type Options struct {
	// Config gives our country code and party id for the routing headers, the
	// delay of a first attempt (ocpi.push.debounce) and the cap of the backoff
	// (ocpi.cdrs.max_backoff).
	Config       *config.Config
	Core         Core
	Registration Registration
	Log          *slog.Logger

	// AfterFunc schedules the waits; nil means time.AfterFunc. Tests drive it
	// with internal/clocktest.
	AfterFunc func(time.Duration, func()) Stopper
	// Now stamps attempts and Status; nil means time.Now.
	Now func() time.Time
	// Backoff is the wait before retry n (1 for the first); nil means a
	// doubling from one second, capped at ocpi.cdrs.max_backoff.
	Backoff func(retry int) time.Duration
	// RequestTimeout bounds one request; zero means ocpi.cdrs.request_timeout.
	RequestTimeout time.Duration
}

// Status is what `cpms status` shows about the CDR sender.
type Status struct {
	// LastSuccess is when the partner last accepted a CDR; zero if none yet.
	LastSuccess time.Time
	// LastError is why the last failing attempt failed, and LastErrorAt when.
	// A later success does not clear them: compare the two times.
	LastError   string
	LastErrorAt time.Time
	// Pending is how many CDRs the partner has not accepted yet, and Rejected
	// how many it refused for good.
	Pending, Rejected int
}

// Sender sends CDRs. Build it with New and run it with Start.
type Sender struct {
	opts    Options
	log     *slog.Logger
	after   func(time.Duration, func()) Stopper
	now     func() time.Time
	backoff func(int) time.Duration

	mu      sync.Mutex
	workers map[string]*worker
	status  Status
	ctx     context.Context

	wg sync.WaitGroup
}

// New builds a Sender. Nothing runs until Start.
func New(opts Options) (*Sender, error) {
	if opts.Config == nil || opts.Core == nil || opts.Registration == nil {
		return nil, errors.New("cdrs: Config, Core and Registration are required")
	}
	s := &Sender{opts: opts, log: opts.Log, after: opts.AfterFunc, now: opts.Now, backoff: opts.Backoff,
		workers: make(map[string]*worker)}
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
		limit := opts.Config.OCPI.CDRs.MaxBackoff.Duration()
		if limit <= 0 {
			limit = config.DefaultCDRMaxBackoff
		}
		s.backoff = func(retry int) time.Duration { return client.BackoffUpTo(retry, limit) }
	}
	return s, nil
}

// Start subscribes to the bus and starts sending. It returns once the
// subscription is in place, so no CDR sealed after it is missed. Every CDR
// that is still pending is sent now, which is how a restart carries on, and
// again whenever a partner registers. Everything stops when ctx ends; Wait
// for it.
func (s *Sender) Start(ctx context.Context) {
	events, unsubscribe := s.opts.Core.Subscribe(subscriberName)
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	// A new registration may be a partner that can take what the last could
	// not: whatever is waiting out a backoff is tried again at once.
	s.opts.Registration.OnRegistered(func() { s.markPending(true) })
	s.markPending(false)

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

// Status reports how the sending is doing.
func (s *Sender) Status() Status {
	s.mu.Lock()
	st := s.status
	s.mu.Unlock()
	st.Pending, st.Rejected = s.opts.Core.CDRCounts()
	return st
}

// markPending wakes the worker of every pending CDR; with kick, also one that
// is waiting out a backoff.
func (s *Sender) markPending(kick bool) {
	for _, c := range s.opts.Core.CDRs() {
		if c.Pending() {
			s.mark(c.ID, kick)
		}
	}
}

// subscribe is the bus reader. It only marks CDRs: any HTTP here would let a
// slow partner back the bus up.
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
			// Only a CDR that is waiting to be sent concerns the sender; its
			// own updates (accepted, rejected) do not.
			if e.Kind == core.EventCDRUpdated && e.Detail == string(core.CDRPending) {
				s.mark(e.CDRID, false)
			}
			if n := s.opts.Core.Drops()[subscriberName]; n > seenDrops {
				seenDrops = n
				s.log.Warn("the OCPI CDR sender missed bus events; looking at every pending CDR again", "drops", n)
				s.markPending(false)
			}
		}
	}
}

// mark wakes the CDR's worker, starting one if there is none.
func (s *Sender) mark(id string, kick bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}
	w, ok := s.workers[id]
	if !ok {
		w = &worker{s: s, id: id, wake: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
		s.workers[id] = w
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			w.run(s.ctx)
		}()
	}
	if kick {
		select {
		case w.kick <- struct{}{}:
		default:
		}
	}
	w.markDirty()
}

// retire removes a worker that has nothing more to do, unless it was marked
// in the meantime.
func (s *Sender) retire(w *worker) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(w.wake) > 0 {
		return false
	}
	delete(s.workers, w.id)
	return true
}

// worker is one CDR's sender: the only goroutine that ever sends it, which is
// what keeps a CDR from being in flight twice.
type worker struct {
	s  *Sender
	id string
	// wake is the dirty flag: capacity one, set without blocking. kick asks
	// for an attempt now instead of after the backoff that is running.
	wake chan struct{}
	kick chan struct{}
}

func (w *worker) markDirty() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// outcome is what one attempt came to.
type outcome int

const (
	done   outcome = iota // nothing more to do: accepted, rejected, or no longer pending
	retry                 // try again after a backoff
	parked                // no partner to send to: wait for one to register
)

// run is the worker loop. The first attempt waits for the debounce window (see
// the package comment, "Order"); later ones for the backoff.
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
			if fire == nil && w.waiting() {
				arm(w.s.opts.Config.OCPI.Push.Debounce.Duration())
			}
		case <-w.kick:
			if stop != nil {
				stop.Stop()
				fire, stop = nil, nil
			}
			retries = 0
			if w.waiting() {
				arm(w.s.opts.Config.OCPI.Push.Debounce.Duration())
			}
		case <-fire:
			fire, stop = nil, nil
			// The wake token is consumed before the CDR is read, so a change
			// after the read sets a fresh one.
			select {
			case <-w.wake:
			default:
			}
			switch w.send(ctx, retries) {
			case retry:
				retries++
				arm(w.s.backoff(retries))
			case parked:
				retries = 0
				if w.s.retire(w) {
					return
				}
			default:
				retries = 0
				if w.s.retire(w) {
					return
				}
			}
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// waiting reports whether the CDR still has to be delivered: there is no use
// arming a timer for one that is not.
func (w *worker) waiting() bool {
	c, ok := w.s.opts.Core.CDR(w.id)
	return ok && c.Pending()
}

// send makes one attempt to deliver the CDR as it is stored.
func (w *worker) send(ctx context.Context, retries int) outcome {
	s := w.s
	cfg := s.opts.Config

	c, ok := s.opts.Core.CDR(w.id)
	if !ok || !c.Pending() {
		return done
	}
	reg := s.opts.Registration.Registration()
	if reg == nil {
		s.log.Debug("not sending a CDR: not registered with an OCPI partner; it is sent when one registers", "cdr_id", c.ID)
		return parked
	}
	endpoint, ok := credentials.CDRsEndpoint(reg)
	if !ok {
		s.log.Warn("not sending a CDR: the OCPI partner lists no cdrs receiver; it is sent when a partner that has one registers",
			"cdr_id", c.ID, "party", credentials.Party(reg))
		return parked
	}

	bctx, ended, ok := s.opts.Registration.Begin(ctx, reg.RegisteredAt)
	if !ok {
		s.log.Debug("not sending a CDR: the registration ended; it is sent when one registers", "cdr_id", c.ID)
		return parked
	}
	defer ended()

	// The attempt is written down before the request goes out: if cpms is
	// stopped with the request on the wire, the next start knows the partner
	// may hold the CDR.
	prior := c.Send.Unconfirmed
	if _, ok := s.opts.Core.UpdateCDRSend(c.ID, func(st *core.CDRSend) {
		st.Attempts++
		st.LastAttemptAt = s.now()
		st.Unconfirmed = true
	}); !ok {
		return done
	}

	timeout := s.opts.RequestTimeout
	if timeout <= 0 {
		timeout = cfg.OCPI.CDRs.RequestTimeout.Duration()
	}
	if timeout <= 0 {
		timeout = client.DefaultTimeout
	}
	rctx, cancel := context.WithTimeout(fault.WithModule(ocpi.WithRouting(bctx, routing(cfg, reg)), fault.CDRs), timeout)
	defer cancel()
	resp, err := s.opts.Registration.Client().Post(rctx, endpoint, wire(c))
	if ctx.Err() != nil {
		// Shutting down: the request may or may not have got through, and the
		// CDR stays marked unconfirmed.
		return done
	}
	if bctx.Err() != nil {
		// The registration ended with the request on the wire: it was
		// cancelled, may or may not have got through (the CDR stays marked
		// unconfirmed), and goes to the next partner that registers.
		s.log.Info("a CDR request was cancelled: the registration ended", "cdr_id", c.ID)
		return parked
	}

	r := judge(resp, err)
	switch r.verdict {
	case accepted:
		// Logged before the state moves: whoever sees the CDR accepted can
		// rely on the log being written.
		if r.location == "" {
			s.log.Warn("the OCPI partner accepted a CDR without the Location header OCPI requires; there is no URL to read it back from",
				"cdr_id", c.ID)
		}
		s.log.Info("sent a CDR", "cdr_id", c.ID, "session_id", c.SessionID, "attempts", c.Send.Attempts+1, "location", r.location)
		s.mu.Lock()
		s.status.LastSuccess = s.now()
		s.mu.Unlock()
		s.opts.Core.UpdateCDRSend(c.ID, func(st *core.CDRSend) {
			st.State, st.Unconfirmed, st.LastError = core.CDRAccepted, false, ""
			st.AcceptedAt, st.Location = s.now(), r.location
		})
		return done
	case rejected:
		msg := "the OCPI partner refused a CDR; it will not be sent again unless an operator resends it (`cpms cdr resend`)"
		if prior {
			msg += ". An earlier attempt ended without an answer, so the partner may already hold this CDR: check with it before resending"
		}
		s.log.Error(msg, "cdr_id", c.ID, "session_id", c.SessionID, "reason", r.reason)
		s.recordError(r.reason)
		s.opts.Core.UpdateCDRSend(c.ID, func(st *core.CDRSend) {
			st.State, st.Unconfirmed, st.LastError = core.CDRRejected, prior, r.reason
		})
		return done
	}

	// retry
	s.opts.Core.UpdateCDRSend(c.ID, func(st *core.CDRSend) {
		st.LastError = r.reason
		if r.definite {
			st.Unconfirmed = prior
		}
	})
	s.recordError(r.reason)
	s.log.Warn("sending a CDR failed; it will be sent again", "cdr_id", c.ID, "reason", r.reason, "retry", retries+1)
	return retry
}

func (s *Sender) recordError(reason string) {
	s.mu.Lock()
	s.status.LastError = reason
	s.status.LastErrorAt = s.now()
	s.mu.Unlock()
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

type verdict int

const (
	accepted verdict = iota
	retriable
	rejected
)

// result is what an answer, or the lack of one, means for the CDR.
type result struct {
	verdict verdict
	// definite is true when the answer shows the partner did not take the
	// CDR: it was refused, or never got to look at it (the connection was not
	// made, the credentials were wrong). Anything else leaves it unknown.
	definite bool
	reason   string
	location string
}

// judge classifies the outcome of the POST; see the package comment, "What
// counts as sent" and "Retrying".
func judge(resp *client.Response, err error) result {
	if err == nil {
		return result{verdict: accepted, location: resp.Header.Get("Location")}
	}
	var e *client.Error
	if !errors.As(err, &e) {
		var op *net.OpError
		return result{verdict: retriable, definite: errors.As(err, &op) && op.Op == "dial", reason: shortReason(err)}
	}
	reason := client.Describe(err)
	if e.Message != "" {
		reason += ": " + e.Message
	}
	code, httpStatus := int(e.StatusCode), e.HTTPStatus
	switch {
	case httpStatus >= 200 && httpStatus < 300 && code >= 1000 && code < 2000:
		// A custom success code (19xx): status_codes.asciidoc, "1xxx Success".
		return result{verdict: accepted, location: e.Header.Get("Location")}
	case httpStatus == 401 || httpStatus == 403 || httpStatus == 429:
		// Not about the CDR: the credentials, or a limit. It was not read.
		return result{verdict: retriable, definite: true, reason: reason}
	case code >= 2000 && code < 3000 && httpStatus < 500:
		// "Client errors – The data sent by the client can not be processed by
		// the server".
		return result{verdict: rejected, definite: true, reason: reason}
	case code >= 3000 && code < 4000, httpStatus >= 500:
		return result{verdict: retriable, reason: reason}
	case httpStatus == 404 || httpStatus == 408 || httpStatus < 200 || httpStatus >= 300 && httpStatus < 400:
		return result{verdict: retriable, reason: reason}
	case httpStatus >= 400 && httpStatus < 500:
		// Another 4xx: the partner looked at the request and refused it.
		return result{verdict: rejected, definite: true, reason: reason}
	}
	// A 2xx that is not an OCPI answer: it may have taken the CDR.
	return result{verdict: retriable, reason: reason}
}

// shortReason is why an attempt failed, without the URL the client's
// transport error opens with.
func shortReason(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return fmt.Sprint(err)
}

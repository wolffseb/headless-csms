// Package credentials is the OCPI 2.3.0 credentials module and the
// registration handshake, with cpms as the Receiver: the counterparty starts
// it with TOKEN_A, we call back with its TOKEN_B, and from then on it uses
// TOKEN_C.
//
// Registration state lives in state.json (state.OCPI), so it survives a
// restart. TOKEN_A lives in config. TOKEN_C is generated anew on every
// registration and update, as credentials.asciidoc requires, and kept with
// the registration; with ocpi.token_c set in config, cpms hands that one out
// instead (a deliberate deviation, see Options.TokenC).
package credentials

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpi"
	"github.com/wolffseb/cli-cpms/internal/ocpi/client"
	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// Store is the part of state.Store the module needs, so a test can make its
// writes fail.
type Store interface {
	Get() state.State
	Update(fn func(*state.State) error) error
}

// Options configure a Registrar.
type Options struct {
	// Store holds the registration.
	Store Store
	// TokenA is ours, from config: it opens registration.
	TokenA string
	// TokenC, when set (config ocpi.token_c), is the TOKEN_C handed out on
	// every registration and update. That deviates from OCPI, whose POST and
	// PUT "must generate a new credentials token", and is off by default:
	// empty, a new random TOKEN_C is generated each time and stored with the
	// registration. A registration stored without one (from an older cpms)
	// is still opened by this token.
	TokenC string
	// CountryCode, PartyID and BusinessName describe us in our credentials
	// object.
	CountryCode, PartyID, BusinessName string
	// HTTP sends the calls to the counterparty; nil means a default client.
	// Every call is bounded by client.DefaultTimeout.
	HTTP *http.Client
	// Log never sees a token.
	Log *slog.Logger
	// Faults is the fault switch, which the calls to the Functional Modules
	// of the counterparty consult; nil means none.
	Faults *fault.Switch
	// Now stamps the registration; nil means time.Now.
	Now func() time.Time
}

// Registrar is the credentials module and the registration it manages.
type Registrar struct {
	opts   Options
	log    *slog.Logger
	tokenA ocpi.Secret
	// client calls the counterparty with the stored TOKEN_B, for the
	// Configuration Modules (versions, credentials); routed is the same with
	// the routing headers, for the Functional Modules.
	client *client.Client
	routed *client.Client

	// mu guards inflight and makes every check-then-change of the registration
	// atomic. It is only ever held for a state read or write, never across a
	// body read or a call to the counterparty: a slow partner must not be able
	// to pin it.
	mu sync.Mutex
	// inflight is non-nil while a POST or PUT calls the counterparty back, and
	// is closed when it is done. It is the single-flight "registration in
	// progress" state: other changes are refused, Unregister waits on it.
	inflight chan struct{}
	// onRegistered are called after a registration is stored (see OnRegistered).
	onRegistered []func()

	// gate makes "is this registration still the current one?" and "end it"
	// atomic for the senders (see Begin). It is only held for a state read or
	// write and a context cancel. Taken after mu, never before.
	gate sync.Mutex
	// calls are the cancel funcs of the calls opened with Begin that have not
	// finished, cancelled synchronously when the registration ends. Guarded by
	// gate.
	calls map[*struct{}]context.CancelFunc
	// versionsURL is ours. Mount sets it before the server starts, and it is
	// only read after.
	versionsURL string
}

// New builds a Registrar. Mount it on the server, and give the server its
// Authenticator.
func New(opts Options) *Registrar {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	r := &Registrar{
		opts:   opts,
		log:    opts.Log,
		tokenA: ocpi.NewSecret(opts.TokenA),
	}
	r.client = client.New(client.Options{HTTP: opts.HTTP, Log: opts.Log, Token: r.tokenB, Faults: opts.Faults})
	r.routed = r.client.Routed(func() (ocpi.Party, ocpi.Party) {
		to, _ := r.Partner()
		return r.Party(), to
	})
	return r
}

// Authenticator grants access by registration state:
//
//	                TOKEN_A        TOKEN_C
//	not registered  registration   none
//	registered      none           modules
//
// It reads the store on every request, so a registration or unregistration
// takes effect on the very next request.
func (r *Registrar) Authenticator() ocpi.Authenticator {
	return ocpi.AuthenticatorFunc(func(token string) ocpi.Access {
		return r.accessFor(r.opts.Store.Get().OCPI, token)
	})
}

// accessFor is what token grants while reg is the registration.
func (r *Registrar) accessFor(reg *state.OCPIRegistration, token string) ocpi.Access {
	if reg != nil {
		if c := r.tokenCOf(reg); c != "" && ocpi.NewSecret(c).Matches(token) {
			return ocpi.AccessModules
		}
		return ocpi.AccessNone
	}
	if r.tokenA.Matches(token) {
		return ocpi.AccessRegistration
	}
	return ocpi.AccessNone
}

// tokenCOf is the TOKEN_C of a registration: the generated one stored with
// it, or else the configured one ("" when there is neither, which nothing
// matches).
func (r *Registrar) tokenCOf(reg *state.OCPIRegistration) string {
	if reg.TokenC != "" {
		return reg.TokenC
	}
	return r.opts.TokenC
}

// newTokenC is the TOKEN_C for a registration or an update: "If successful,
// the server must generate a new credentials token" (credentials.asciidoc §
// POST Method and § PUT Method). The stored part is "" when the configured
// one is handed out. 32 random bytes in unpadded base64url are 43 printable
// non-whitespace ASCII characters, within the token's string(64).
func (r *Registrar) newTokenC() (token, stored string) {
	if r.opts.TokenC != "" {
		return r.opts.TokenC, ""
	}
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails on supported platforms.
	t := base64.RawURLEncoding.EncodeToString(b[:])
	return t, t
}

// holds reports whether the token req carries is still the right one for
// reg: TOKEN_A while unregistered, TOKEN_C once registered. The Authenticator
// decided on the state at the time the request arrived; by the time a handler
// runs, a registration, update or unregistration may have changed it, and a
// token that was good then must not be honoured against the new state. It
// fails closed when the request carries no token.
func (r *Registrar) holds(req *http.Request, reg *state.OCPIRegistration) bool {
	token, ok := ocpi.TokenFromContext(req.Context())
	return ok && r.accessFor(reg, token) != ocpi.AccessNone
}

// Mount registers the credentials module on s.
func (r *Registrar) Mount(s *ocpi.Server) error {
	r.versionsURL = s.VersionsURL()
	return s.Register(ocpi.Module{
		Identifier: "credentials",
		// The role has no function for credentials; the spec advises SENDER.
		Role:   ocpi.RoleSender,
		Access: ocpi.AccessRegistration,
		Routes: []ocpi.Route{
			{Method: http.MethodGet, Handler: r.serveGet},
			{Method: http.MethodPost, Handler: r.servePost},
			{Method: http.MethodPut, Handler: r.servePut},
			{Method: http.MethodDelete, Handler: r.serveDelete},
		},
	})
}

// Registration is the current registration, or nil. It holds TOKEN_B: show
// it to nobody.
func (r *Registrar) Registration() *state.OCPIRegistration {
	return r.opts.Store.Get().OCPI
}

// Client calls the registered counterparty's Functional Modules with its
// TOKEN_B, read fresh on every call, and the routing headers. Calls made while
// unregistered carry an empty token, which the counterparty refuses.
func (r *Registrar) Client() *client.Client { return r.routed }

// Party is us, as the routing headers name us.
func (r *Registrar) Party() ocpi.Party {
	return ocpi.Party{CountryCode: r.opts.CountryCode, PartyID: r.opts.PartyID}
}

// Partner is the registered counterparty as the routing headers name it: its
// eMSP role, or else its first role. It reports false when nothing is
// registered.
func (r *Registrar) Partner() (ocpi.Party, bool) {
	reg := r.opts.Store.Get().OCPI
	if reg == nil || len(reg.Roles) == 0 {
		return ocpi.Party{}, false
	}
	role, ok := EMSPRole(reg)
	if !ok {
		role = reg.Roles[0]
	}
	return ocpi.Party{CountryCode: role.CountryCode, PartyID: role.PartyID}, true
}

// Registered identifies the current registration, as its RegisteredAt: it is
// set by a registration (POST) and kept by an update (PUT), so it changes
// when another partner registers, or the same one starts over, and not when a
// partner only rotates its token. It is the zero time when nothing is
// registered.
func (r *Registrar) Registered() time.Time {
	if reg := r.opts.Store.Get().OCPI; reg != nil {
		return reg.RegisteredAt
	}
	return time.Time{}
}

// Begin opens a call to the partner that belongs to one registration, which a
// sender read as the RegisteredAt of Registration() (or Registered()). It
// reports false when that registration is no longer the current one: the call
// is not made. Otherwise the returned context ends when the registration does,
// so a request that is on the wire when the partner unregisters, or the
// operator does, is cancelled, and none starts after.
//
// credentials.asciidoc § DELETE Method: "Both parties must end any automated
// communication." Without this a sender that had read the registration before
// the unregistration went on to send its request after it. The call that is
// already inside the transport's hands when the context ends cannot be
// recalled, but it is not waited for either. The caller calls the returned
// cancel func when its call is done.
func (r *Registrar) Begin(ctx context.Context, registration time.Time) (context.Context, context.CancelFunc, bool) {
	r.gate.Lock()
	reg := r.opts.Store.Get().OCPI
	if reg == nil || !reg.RegisteredAt.Equal(registration) {
		r.gate.Unlock()
		return ctx, func() {}, false
	}
	rctx, cancel := context.WithCancel(ctx)
	key := new(struct{})
	if r.calls == nil {
		r.calls = map[*struct{}]context.CancelFunc{}
	}
	r.calls[key] = cancel
	r.gate.Unlock()

	return rctx, func() {
		r.gate.Lock()
		delete(r.calls, key)
		r.gate.Unlock()
		cancel()
	}, true
}

// clearRegistration ends the registration: the calls that belong to it are
// cancelled and the state is cleared, as one step as far as Begin can see.
func (r *Registrar) clearRegistration() error {
	r.gate.Lock()
	defer r.gate.Unlock()
	for key, cancel := range r.calls {
		cancel()
		delete(r.calls, key)
	}
	return r.opts.Store.Update(func(st *state.State) error {
		st.OCPI = nil
		return nil
	})
}

// ClientFor is Client for a call that belongs to one registration, which
// Registered returned when the call was caused: a command's result, or the end
// of a reservation. It reports false if that registration is no longer the
// current one, so that the call is not made. The registration is read once, so
// the token that goes out is the one of the registration that was checked.
func (r *Registrar) ClientFor(registration time.Time) (*client.Client, bool) {
	reg := r.opts.Store.Get().OCPI
	if reg == nil || !reg.RegisteredAt.Equal(registration) {
		return nil, false
	}
	return r.routed.WithToken(reg.TokenB), true
}

// AllowsResponseURL reports whether a command's response_url may be sent
// TOKEN_B of the registration: it must still be the current one, and the URL's
// scheme and host (with its port) must be one the partner gave us in that
// registration, its versions URL or one of its endpoints. TOKEN_B already goes
// to those hosts, so a result sent there discloses nothing new.
//
// The check is there for ocpi.token_c: with it set, TOKEN_C is the same for
// every registration, and a former partner that still holds it can send commands
// to the current one's registration, and would otherwise name its own URL and
// be sent the current partner's TOKEN_B.
func (r *Registrar) AllowsResponseURL(registration time.Time, responseURL string) bool {
	reg := r.opts.Store.Get().OCPI
	if reg == nil || !reg.RegisteredAt.Equal(registration) {
		return false
	}
	want, ok := origin(responseURL)
	if !ok {
		return false
	}
	urls := []string{reg.VersionsURL}
	for _, e := range reg.Endpoints {
		urls = append(urls, e.URL)
	}
	for _, u := range urls {
		if got, ok := origin(u); ok && got == want {
			return true
		}
	}
	return false
}

// origin is a URL's scheme and host with its port, lower-cased, the port made
// explicit for http and https so that "https://a" and "https://a:443" agree.
func origin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	switch {
	case port != "":
	case scheme == "http":
		port = "80"
	case scheme == "https":
		port = "443"
	default:
		return "", false
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port), true
}

func (r *Registrar) tokenB() string {
	if reg := r.opts.Store.Get().OCPI; reg != nil {
		return reg.TokenB
	}
	return ""
}

// errNotRegistered is what Unregister returns when there is nothing to undo.
var errNotRegistered = errors.New("not registered with an OCPI partner")

// ErrNotRegistered reports whether err means there was no registration.
func ErrNotRegistered(err error) bool { return errors.Is(err, errNotRegistered) }

// Unregistered is what Unregister did.
type Unregistered struct {
	// Party is the counterparty that was registered, e.g. "DE*ABC".
	Party string
	// NotifyError is why telling the counterparty failed, or empty when it
	// was told (or lists no credentials endpoint to tell).
	NotifyError string
}

// Unregister forgets the registration, so TOKEN_A opens registration again
// and the counterparty can start over. It is the operator's way to
// re-initiate the handshake: we are the Receiver, so we cannot start one
// ourselves.
//
// A registration or update in progress is waited for, so the two cannot
// undo each other. ctx bounds that wait: when it ends first, nothing has
// changed and the error wraps ctx's. The caller picks a deadline shorter than
// its own, so that what it reports is what happened.
//
// The registration is cleared first, then the counterparty is told with a
// DELETE on its credentials endpoint, as the spec's unregistration. Telling
// it is best effort: the operator asked to forget, and a counterparty that
// was not told finds out on its next call with TOKEN_C. Running out of time
// during the DELETE is such a failure: the registration is already gone.
func (r *Registrar) Unregister(ctx context.Context) (Unregistered, error) {
	reg, err := r.forget(ctx)
	if err != nil {
		return Unregistered{}, err
	}

	out := Unregistered{Party: Party(reg)}
	r.log.Info("ocpi unregistered by the operator", "party", out.Party)
	if ep, ok := findEndpoint(reg.Endpoints, "credentials", ""); ok {
		if _, err := r.client.WithToken(reg.TokenB).Delete(ctx, ep.URL); err != nil {
			out.NotifyError = err.Error()
			r.log.Warn("could not tell the OCPI partner we unregistered", "party", out.Party, "error", err)
		}
	}
	return out, nil
}

// forget clears the registration once no registration is in progress, and
// returns what it cleared.
func (r *Registrar) forget(ctx context.Context) (*state.OCPIRegistration, error) {
	for {
		r.mu.Lock()
		if r.inflight == nil {
			defer r.mu.Unlock()
			reg := r.opts.Store.Get().OCPI
			if reg == nil {
				return nil, errNotRegistered
			}
			return reg, r.clearRegistration()
		}
		done := r.inflight
		r.mu.Unlock()

		select {
		case <-done:
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for a registration in progress: %w", ctx.Err())
		}
	}
}

// Party names the counterparty by its roles' country code and party id, e.g.
// "DE*ABC", or "DE*ABC, NL*XYZ" for a platform with several.
func Party(reg *state.OCPIRegistration) string {
	seen := map[string]bool{}
	var parties []string
	for _, role := range reg.Roles {
		p := role.CountryCode + "*" + role.PartyID
		if !seen[p] {
			seen[p] = true
			parties = append(parties, p)
		}
	}
	return strings.Join(parties, ", ")
}

// PushEndpoint is the counterparty's Locations receiver, which status changes
// are pushed to, if it has one.
func PushEndpoint(reg *state.OCPIRegistration) (string, bool) {
	ep, ok := findEndpoint(reg.Endpoints, "locations", string(ocpi.RoleReceiver))
	return ep.URL, ok
}

// SessionsEndpoint is the counterparty's Sessions receiver, which sessions are
// pushed to, if it has one.
func SessionsEndpoint(reg *state.OCPIRegistration) (string, bool) {
	ep, ok := findEndpoint(reg.Endpoints, "sessions", string(ocpi.RoleReceiver))
	return ep.URL, ok
}

// CDRsEndpoint is the counterparty's CDRs receiver, which CDRs are POSTed to,
// if it has one.
func CDRsEndpoint(reg *state.OCPIRegistration) (string, bool) {
	ep, ok := findEndpoint(reg.Endpoints, "cdrs", string(ocpi.RoleReceiver))
	return ep.URL, ok
}

// EMSPRole is the role the counterparty registered as eMSP, whose country
// code and party id address the routing headers of what is sent to it. It
// reports false when the counterparty registered no eMSP role.
func EMSPRole(reg *state.OCPIRegistration) (state.PartyRole, bool) {
	for _, r := range reg.Roles {
		if strings.EqualFold(r.Role, "EMSP") {
			return r, true
		}
	}
	return state.PartyRole{}, false
}

// TokensEndpoint is the counterparty's Tokens SENDER interface, which a
// real-time authorization is asked at (POST {url}/{token_uid}/authorize), if it
// has one.
func TokensEndpoint(reg *state.OCPIRegistration) (string, bool) {
	ep, ok := findEndpoint(reg.Endpoints, "tokens", string(ocpi.RoleSender))
	return ep.URL, ok
}

// findEndpoint looks up a module endpoint; an empty role matches any.
func findEndpoint(eps []state.Endpoint, identifier, role string) (state.Endpoint, bool) {
	for _, ep := range eps {
		if ep.Identifier == identifier && (role == "" || ep.Role == role) {
			return ep, true
		}
	}
	return state.Endpoint{}, false
}

// serveGet answers with our credentials. The token in them is the one the
// caller authenticated with, which the registration state decides: TOKEN_A
// before registration and TOKEN_C after. It is read from one snapshot of the
// state, so a caller whose token went stale while the request was on its way
// is refused instead of being handed the other one.
func (r *Registrar) serveGet(w http.ResponseWriter, req *http.Request) {
	reg := r.opts.Store.Get().OCPI
	if !r.holds(req, reg) {
		ocpi.WriteUnauthorized(w)
		return
	}
	token := r.opts.TokenA
	if reg != nil {
		token = r.tokenCOf(reg)
	}
	ocpi.WriteOK(w, r.ours(token))
}

// begin starts a change that calls the counterparty: POST registers, PUT
// updates. It re-checks, under the lock and against the state as it is now,
// that the caller's token is still the right one and the method is allowed,
// and claims the single-flight slot. On success it returns the registration
// before the change and a finish func to call when done. Otherwise it has
// answered.
//
// A change refused because another is in progress, and only then (the state's
// own refusals come first), is answered with HTTP 200
// and OCPI status 2000 "retry shortly", the way every other registration
// failure here is answered. The spec has no status for it, and 405 would be
// wrong: the method is allowed, just not right now. The partner's retry is
// the remedy, and the change in progress is not disturbed.
func (r *Registrar) begin(w http.ResponseWriter, req *http.Request) (old *state.OCPIRegistration, finish func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	old = r.opts.Store.Get().OCPI
	if !r.holds(req, old) {
		ocpi.WriteUnauthorized(w)
		return nil, nil, false
	}
	// The 405s come before busy: a change in progress leaves a registration
	// that exists still existing, and one that does not still unregistered
	// until it lands, so a refused method is refused whatever it does and
	// "retry shortly" would send the partner after something that cannot work.
	switch {
	case req.Method == http.MethodPost && old != nil:
		r.notAllowed(w, true, "already registered; use PUT to update, or DELETE to unregister first")
		return nil, nil, false
	case req.Method == http.MethodPut && old == nil:
		r.notAllowed(w, false, "not registered; use POST to register")
		return nil, nil, false
	}
	if r.busy(w) {
		return nil, nil, false
	}

	done := make(chan struct{})
	r.inflight = done
	return old, func() {
		r.mu.Lock()
		r.inflight = nil
		r.mu.Unlock()
		close(done)
	}, true
}

// busy answers a change refused because another is in progress. The caller
// holds mu.
func (r *Registrar) busy(w http.ResponseWriter) bool {
	if r.inflight == nil {
		return false
	}
	ocpi.WriteError(w, http.StatusOK, ocpi.StatusClientError,
		"another registration change is in progress; retry shortly")
	return true
}

// servePost is registration: call the counterparty back with its TOKEN_B,
// store what it offers, and hand it TOKEN_C.
func (r *Registrar) servePost(w http.ResponseWriter, req *http.Request) {
	// The body is read before anything is locked: how long it takes is the
	// sender's business.
	creds, ok := decodeCredentials(w, req)
	if !ok {
		return
	}
	_, finish, ok := r.begin(w, req)
	if !ok {
		return
	}
	defer finish()

	// Nothing is stored until both calls back have succeeded: a token B
	// without endpoints is worse than no registration.
	reg, code, msg := r.fetch(req.Context(), creds)
	if code != 0 {
		r.log.Warn("ocpi registration failed", "versions_url", creds.URL, "status_code", int(code), "reason", msg)
		ocpi.WriteError(w, http.StatusOK, code, msg)
		return
	}
	reg.RegisteredAt = r.opts.Now()
	tokenC, stored := r.newTokenC()
	reg.TokenC = stored

	if err := r.opts.Store.Update(func(st *state.State) error {
		st.OCPI = reg
		return nil
	}); err != nil {
		r.log.Error("ocpi registration could not be stored", "error", err)
		ocpi.WriteStatus(w, ocpi.StatusServerError, "registration could not be stored", nil)
		return
	}

	r.logRegistered("ocpi registered", reg)
	ocpi.WriteOK(w, r.ours(tokenC))
}

// servePut updates the registration: a new TOKEN_B, freshly fetched
// endpoints, and a new TOKEN_C, which replaces the old one at once: "If
// successful, the server must generate a new credentials token for the
// client". With ocpi.token_c configured it answers with that one instead
// (see Options.TokenC).
func (r *Registrar) servePut(w http.ResponseWriter, req *http.Request) {
	creds, ok := decodeCredentials(w, req)
	if !ok {
		return
	}
	old, finish, ok := r.begin(w, req)
	if !ok {
		return
	}
	defer finish()

	reg, code, msg := r.fetch(req.Context(), creds)
	if code != 0 {
		r.log.Warn("ocpi registration update failed", "versions_url", creds.URL, "status_code", int(code), "reason", msg)
		ocpi.WriteError(w, http.StatusOK, code, msg)
		return
	}
	// "Registered since" stays the first registration.
	reg.RegisteredAt = old.RegisteredAt
	tokenC, stored := r.newTokenC()
	reg.TokenC = stored

	if err := r.opts.Store.Update(func(st *state.State) error {
		st.OCPI = reg
		return nil
	}); err != nil {
		r.log.Error("ocpi registration update could not be stored", "error", err)
		ocpi.WriteStatus(w, ocpi.StatusServerError, "registration could not be stored", nil)
		return
	}

	r.logRegistered("ocpi registration updated", reg)
	ocpi.WriteOK(w, r.ours(tokenC))
}

// serveDelete is the counterparty unregistering: TOKEN_C stops working and
// TOKEN_A works again. It only touches state, so it holds the lock for the
// write.
func (r *Registrar) serveDelete(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()

	reg := r.opts.Store.Get().OCPI
	if !r.holds(req, reg) {
		ocpi.WriteUnauthorized(w)
		return
	}
	if reg == nil {
		r.notAllowed(w, false, "not registered")
		return
	}
	if r.busy(w) {
		return
	}
	if err := r.clearRegistration(); err != nil {
		r.log.Error("ocpi unregistration could not be stored", "error", err)
		ocpi.WriteStatus(w, ocpi.StatusServerError, "unregistration could not be stored", nil)
		return
	}
	r.log.Info("ocpi unregistered by the partner", "party", Party(reg))
	ocpi.WriteOK(w, nil)
}

// notAllowed is the spec's HTTP 405 for a method the registration state does
// not allow, with the methods it does.
func (r *Registrar) notAllowed(w http.ResponseWriter, registered bool, msg string) {
	allow := "GET, POST"
	if registered {
		allow = "GET, PUT, DELETE"
	}
	w.Header().Set("Allow", allow)
	ocpi.WriteError(w, http.StatusMethodNotAllowed, ocpi.StatusClientError, msg)
}

// OnRegistered calls fn after every registration and registration update the
// partner makes, once it is stored. Whatever waits for a partner (CDRs that
// cannot be delivered yet) wakes on it. fn must not block.
func (r *Registrar) OnRegistered(fn func()) {
	r.mu.Lock()
	r.onRegistered = append(r.onRegistered, fn)
	r.mu.Unlock()
}

func (r *Registrar) logRegistered(msg string, reg *state.OCPIRegistration) {
	r.mu.Lock()
	hooks := append([]func(){}, r.onRegistered...)
	r.mu.Unlock()
	defer func() {
		for _, fn := range hooks {
			fn()
		}
	}()
	r.log.Info(msg, "party", Party(reg), "versions_url", reg.VersionsURL, "endpoints", len(reg.Endpoints))
	if _, ok := PushEndpoint(reg); !ok {
		// Pull-only is a valid integration; it just means nothing to push to.
		r.log.Warn("the OCPI partner lists no locations receiver; status changes will not be pushed",
			"party", Party(reg))
	}
}

// ours is our credentials object, carrying token.
func (r *Registrar) ours(token string) credentialsObject {
	return credentialsObject{
		Token: token,
		URL:   r.versionsURL,
		Roles: []credentialsRole{{
			Role:            "CPO",
			BusinessDetails: businessDetails{Name: r.opts.BusinessName},
			PartyID:         r.opts.PartyID,
			CountryCode:     r.opts.CountryCode,
		}},
	}
}

// fetch calls the counterparty back with its TOKEN_B: its versions, then the
// details of 2.3.0. A non-zero code is the OCPI status to answer with.
func (r *Registrar) fetch(ctx context.Context, creds credentialsObject) (*state.OCPIRegistration, ocpi.StatusCode, string) {
	c := r.client.WithToken(creds.Token)

	resp, err := c.Get(ctx, creds.URL)
	if err != nil {
		return nil, ocpi.StatusClientAPIUnusable, "could not get your versions: " + describe(err)
	}
	var versions []versionEntry
	if err := resp.DecodeData(&versions); err != nil {
		return nil, ocpi.StatusClientAPIUnusable, "your versions endpoint did not answer with a list of versions"
	}
	var detailsURL string
	for _, v := range versions {
		if v.Version == ocpi.Version {
			detailsURL = v.URL
		}
	}
	if detailsURL == "" {
		return nil, ocpi.StatusUnsupportedVersion, "you offer no OCPI " + ocpi.Version + ", the only version we speak"
	}
	if !absoluteURL(detailsURL) {
		return nil, ocpi.StatusClientAPIUnusable, fmt.Sprintf("your %s version URL %q is not an absolute URL", ocpi.Version, detailsURL)
	}

	resp, err = c.Get(ctx, detailsURL)
	if err != nil {
		return nil, ocpi.StatusClientAPIUnusable, "could not get your " + ocpi.Version + " version details: " + describe(err)
	}
	var details versionDetails
	if err := resp.DecodeData(&details); err != nil {
		return nil, ocpi.StatusClientAPIUnusable, "your version details endpoint did not answer with version details"
	}

	endpoints := make([]state.Endpoint, 0, len(details.Endpoints))
	for _, ep := range details.Endpoints {
		endpoints = append(endpoints, state.Endpoint{Identifier: ep.Identifier, Role: ep.Role, URL: ep.URL})
	}
	roles := make([]state.PartyRole, 0, len(creds.Roles))
	for _, role := range creds.Roles {
		roles = append(roles, state.PartyRole{CountryCode: role.CountryCode, PartyID: role.PartyID, Role: role.Role})
	}
	return &state.OCPIRegistration{
		TokenB:      creds.Token,
		VersionsURL: creds.URL,
		Version:     ocpi.Version,
		Endpoints:   endpoints,
		Roles:       roles,
	}, 0, ""
}

// describe says why a call back failed, for the status message the
// counterparty reads.
func describe(err error) string {
	var e *client.Error
	if errors.As(err, &e) {
		return e.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	return "unreachable"
}

// decodeCredentials reads and checks the counterparty's credentials object.
// On failure it has answered HTTP 400 with 2001.
func decodeCredentials(w http.ResponseWriter, req *http.Request) (credentialsObject, bool) {
	var creds credentialsObject
	if !ocpi.DecodeJSON(w, req, &creds) {
		return creds, false
	}
	if msg := creds.problem(); msg != "" {
		ocpi.WriteStatus(w, ocpi.StatusInvalidParameters, msg, nil)
		return creds, false
	}
	return creds, true
}

// MaxTokenLen is the length of a credentials token: OCPI's string(64).
const MaxTokenLen = 64

// ValidToken reports whether token is what OCPI allows for a credentials
// token: 1 to 64 printable non-whitespace ASCII characters (U+0021-U+007E).
func ValidToken(token string) bool {
	if token == "" || len(token) > MaxTokenLen {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return false
		}
	}
	return true
}

// problem says what is wrong with a credentials object, or "" when nothing
// is.
func (c credentialsObject) problem() string {
	switch {
	case c.Token == "":
		return "token is required"
	case !ValidToken(c.Token):
		return "token must be at most 64 printable ASCII characters without whitespace"
	case c.URL == "":
		return "url is required"
	case !absoluteURL(c.URL):
		return "url must be an absolute http or https URL"
	case len(c.Roles) == 0:
		return "roles must list at least one role"
	}
	for i, role := range c.Roles {
		if role.Role == "" || role.PartyID == "" || role.CountryCode == "" {
			return fmt.Sprintf("roles[%d] needs role, party_id and country_code", i)
		}
	}
	return ""
}

func absoluteURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// credentialsObject is the OCPI Credentials object.
type credentialsObject struct {
	Token      string            `json:"token"`
	URL        string            `json:"url"`
	HubPartyID string            `json:"hub_party_id,omitempty"`
	Roles      []credentialsRole `json:"roles"`
}

// credentialsRole is the OCPI CredentialsRole class.
type credentialsRole struct {
	Role            string          `json:"role"`
	BusinessDetails businessDetails `json:"business_details"`
	PartyID         string          `json:"party_id"`
	CountryCode     string          `json:"country_code"`
}

// businessDetails is the part of OCPI BusinessDetails we send. Theirs may
// carry a website and a logo, which we do not keep.
type businessDetails struct {
	Name string `json:"name"`
}

// versionEntry is the OCPI Version class, as the counterparty lists it.
type versionEntry struct {
	Version string `json:"version"`
	URL     string `json:"url"`
}

// versionDetails is the data of the counterparty's version details.
type versionDetails struct {
	Version   string `json:"version"`
	Endpoints []struct {
		Identifier string `json:"identifier"`
		Role       string `json:"role"`
		URL        string `json:"url"`
	} `json:"endpoints"`
}

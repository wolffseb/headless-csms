package core_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

// fakePartner is the core.RealTimeAuthorizer of a test: it records what it was
// asked and answers as told.
type fakePartner struct {
	mu    sync.Mutex
	calls []core.RealTimeRequest
	// answer is what it says; the default is an error-free "not allowed".
	answer func(core.RealTimeRequest) (core.RealTimeAnswer, error)
}

func (f *fakePartner) authorize(ctx context.Context, req core.RealTimeRequest) (core.RealTimeAnswer, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return core.RealTimeAnswer{Status: "BLOCKED"}, nil
	}
	return answer(req)
}

func (f *fakePartner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakePartner) last() core.RealTimeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func allowed(ref string) func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
	return func(req core.RealTimeRequest) (core.RealTimeAnswer, error) {
		tok := emspToken
		tok.UID = req.IDTag
		return core.RealTimeAnswer{Allowed: true, Status: "ALLOWED", Token: tok, Reference: ref}, nil
	}
}

type authRig struct {
	*sessionRig
	partner *fakePartner
}

func newAuthRig(t *testing.T, mods ...func(*config.Config)) *authRig {
	t.Helper()
	cfg := sessionConfig()
	cfg.Chargers = []config.Charger{{ID: testCP}}
	cfg.Auth = config.Auth{DefaultIDTag: "DEFAULT-TAG"}
	for _, m := range mods {
		m(cfg)
	}
	clk := clocktest.New(t0)
	svc := core.New(cfg,
		core.WithClock(clk.Now),
		core.WithAfterFunc(func(d time.Duration, fn func()) core.Stopper { return clk.AfterFunc(d, fn) }),
		core.WithStore(statetest.New(t)),
		core.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(svc.Close)
	p := &fakePartner{}
	svc.SetRealTimeAuthorizer(p.authorize)
	return &authRig{sessionRig: &sessionRig{clk: clk, svc: svc}, partner: p}
}

func (r *authRig) authorize(connector int, tag string) (bool, time.Time) {
	return r.svc.AuthorizeTag(context.Background(), testCP, connector, tag)
}

// mod_tokens.asciidoc, "POST Method": the request carries LocationReferences,
// "Location and EVSEs for which the Token is requested to be authorized". A
// StartTransaction names its connector, so its EVSE; OCPP 1.6's Authorize
// names none, so every EVSE of the station the request came from is named: the
// card is going to be used at one of them.
func TestTheRequestNamesTheLocationAndTheEVSEs(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	r.partner.answer = allowed("")

	r.authorize(0, "CARD-1")
	if got := r.partner.last(); got.IDTag != "CARD-1" || got.LocationID != "SITE-01" ||
		fmt.Sprint(got.EVSEUIDs) != "[EVSE-1 EVSE-2]" {
		t.Errorf("Authorize asked %+v, want SITE-01 with both EVSEs", got)
	}
	r.authorize(2, "CARD-2")
	if got := r.partner.last(); got.IDTag != "CARD-2" || got.LocationID != "SITE-01" || fmt.Sprint(got.EVSEUIDs) != "[EVSE-2]" {
		t.Errorf("StartTransaction asked %+v, want SITE-01 with EVSE-2", got)
	}
}

// ENG-808: ALLOWED is Accepted. The answer holds for RealTimeGrantWindow:
// the StartTransaction that follows the Authorize does not ask again, and the
// station is told when the acceptance ends. After the window the card is asked
// about again.
func TestAllowedIsAcceptedOnceForTheAuthorizeAndTheStart(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	r.partner.answer = allowed("ref-A1")

	ok, until := r.authorize(0, "CARD-1")
	if !ok || !until.Equal(t0.Add(core.RealTimeGrantWindow)) {
		t.Fatalf("Authorize = %v until %v, want accepted until %v", ok, until, t0.Add(core.RealTimeGrantWindow))
	}
	r.clk.Advance(30 * time.Second)
	if ok, _ := r.authorize(1, "card-1"); !ok {
		t.Fatal("the StartTransaction after an allowed Authorize was refused")
	}
	if n := r.partner.count(); n != 1 {
		t.Errorf("the partner was asked %d times, want once", n)
	}

	// The session carries what the partner said.
	r.start("1", 1, "CARD-1", 0)
	se := r.session(t, "1")
	want := emspToken
	want.UID = "CARD-1"
	if se.Token == nil || *se.Token != want || se.AuthMethod != core.AuthRequest || se.AuthorizationReference != "ref-A1" {
		t.Errorf("session = token %+v, method %s, reference %q; want %+v, AUTH_REQUEST, ref-A1",
			se.Token, se.AuthMethod, se.AuthorizationReference, want)
	}

	// A grant is used once, but the card stays accepted for its window.
	r.clk.Advance(core.RealTimeGrantWindow)
	if ok, _ := r.authorize(0, "CARD-1"); !ok {
		t.Fatal("refused after the window")
	}
	if n := r.partner.count(); n != 2 {
		t.Errorf("after the window the partner was asked %d times, want 2", n)
	}
}

// Fryte's eMSP returns no authorization_reference from real-time
// authorization: nothing depends on one, and the session has none.
func TestAllowedWithoutAReferenceStartsASessionWithout(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	r.partner.answer = allowed("")

	if ok, _ := r.authorize(1, "CARD-1"); !ok {
		t.Fatal("refused")
	}
	r.start("1", 1, "CARD-1", 0)
	if se := r.session(t, "1"); se.AuthorizationReference != "" || se.AuthMethod != core.AuthRequest || se.Token == nil {
		t.Errorf("session = %+v", se)
	}
}

// A reference the partner gave is kept for the session, and the next one
// replaces it ("the last given value SHALL be used", mod_cdrs.asciidoc).
func TestTheLastReferenceWins(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	refs := []string{"ref-1", "ref-2"}
	r.partner.answer = func(req core.RealTimeRequest) (core.RealTimeAnswer, error) {
		ref := refs[0]
		refs = refs[1:]
		return allowed(ref)(req)
	}
	r.authorize(0, "CARD-1")
	r.clk.Advance(core.RealTimeGrantWindow)
	r.authorize(1, "CARD-1")
	r.start("1", 1, "CARD-1", 0)
	if got := r.session(t, "1").AuthorizationReference; got != "ref-2" {
		t.Errorf("reference = %q, want ref-2", got)
	}
}

// An ALLOWED that names no token (or an incomplete one) still starts the
// session, with the token the partner pushed for the card, if it did; the
// method is what happened, a request.
func TestAnAnswerWithoutATokenUsesThePushedOne(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	pushedNever := pushed("CARD-1", core.WhitelistNever, true)
	if _, err := r.svc.PutToken(pushedNever); err != nil {
		t.Fatal(err)
	}
	r.partner.answer = func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
		return core.RealTimeAnswer{Allowed: true, Status: "ALLOWED", Token: core.CdrToken{UID: "CARD-1"}}, nil
	}
	if ok, _ := r.authorize(1, "CARD-1"); !ok {
		t.Fatal("refused")
	}
	r.start("1", 1, "CARD-1", 0)
	se := r.session(t, "1")
	if se.Token == nil || *se.Token != pushedNever.CdrToken() || se.AuthMethod != core.AuthRequest {
		t.Errorf("session token %+v, method %s; want the pushed token with AUTH_REQUEST", se.Token, se.AuthMethod)
	}
}

// mod_tokens.asciidoc, "AllowedType enum": BLOCKED, EXPIRED, NO_CREDIT and
// NOT_ALLOWED are all "no", and so is every value cpms does not know.
func TestAnythingButAllowedIsRefused(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"BLOCKED", "EXPIRED", "NO_CREDIT", "NOT_ALLOWED", "SOMETHING_NEW", ""} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			r := newAuthRig(t)
			r.partner.answer = func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
				return core.RealTimeAnswer{Status: status}, nil
			}
			if ok, until := r.authorize(1, "CARD-1"); ok || !until.IsZero() {
				t.Errorf("accepted (until %v)", until)
			}
			// Nothing was granted: the next start asks again.
			if ok, _ := r.authorize(1, "CARD-1"); ok {
				t.Error("accepted the second time")
			}
			if n := r.partner.count(); n != 2 {
				t.Errorf("asked %d times, want 2", n)
			}
		})
	}
}

// Whatever goes wrong, the station is told Invalid: an unknown token is
// answered with HTTP 404 or 2004 (an answer, not an error here), an error, a
// timeout, no partner, an answer that is not understood.
func TestErrorsAreRefused(t *testing.T) {
	t.Parallel()
	for name, err := range map[string]error{
		"no partner":       core.ErrRealTimeUnavailable,
		"offline":          fmt.Errorf("%w: connection refused", core.ErrRealTimeOffline),
		"garbled":          errors.New("the answer has no allowed"),
		"deadline":         context.DeadlineExceeded,
		"unavailable only": fmt.Errorf("wrapped: %w", core.ErrRealTimeUnavailable),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newAuthRig(t)
			r.partner.answer = func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
				return core.RealTimeAnswer{Allowed: true}, err
			}
			if ok, _ := r.authorize(1, "CARD-1"); ok {
				t.Error("accepted although the partner returned an error")
			}
		})
	}

	// And with nobody to ask at all, as today.
	r := newAuthRig(t)
	r.svc.SetRealTimeAuthorizer(nil)
	if ok, _ := r.authorize(1, "CARD-1"); ok {
		t.Error("accepted with no authorizer")
	}
}

// mod_tokens.asciidoc, WhitelistType: ALLOWED_OFFLINE "In normal situations
// realtime authorization shall be used. But when the CPO cannot get a response
// from the eMSP (communication between CPO and eMSP is offline), the CPO shall
// allow this Token to be used." That is the one case of accepting without an
// answer, and it needs a token that is valid; with no communication it is not
// used for any other whitelist, nor for a refusal.
func TestAllowedOfflineIsAcceptedWhenThePartnerCannotBeReached(t *testing.T) {
	t.Parallel()

	offline := func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
		return core.RealTimeAnswer{}, fmt.Errorf("%w: timeout", core.ErrRealTimeOffline)
	}
	tests := []struct {
		name      string
		whitelist core.WhitelistType
		valid     bool
		answer    func(core.RealTimeRequest) (core.RealTimeAnswer, error)
		want      bool
	}{
		{"valid, partner offline", core.WhitelistAllowedOffline, true, offline, true},
		{"invalid, partner offline", core.WhitelistAllowedOffline, false, offline, false},
		{"NEVER, partner offline", core.WhitelistNever, true, offline, false},
		{"ALLOWED but invalid, partner offline", core.WhitelistAllowed, false, offline, false},
		{"valid, partner says no", core.WhitelistAllowedOffline, true,
			func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
				return core.RealTimeAnswer{Status: "BLOCKED"}, nil
			}, false},
		{"valid, partner answers garbage", core.WhitelistAllowedOffline, true,
			func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
				return core.RealTimeAnswer{}, errors.New("garbled")
			}, false},
		{"valid, no partner at all", core.WhitelistAllowedOffline, true,
			func(core.RealTimeRequest) (core.RealTimeAnswer, error) {
				return core.RealTimeAnswer{}, core.ErrRealTimeUnavailable
			}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newAuthRig(t)
			tok := pushed("CARD-1", tc.whitelist, tc.valid)
			if _, err := r.svc.PutToken(tok); err != nil {
				t.Fatal(err)
			}
			r.partner.answer = tc.answer
			ok, _ := r.authorize(1, "CARD-1")
			if ok != tc.want {
				t.Fatalf("accepted = %v, want %v", ok, tc.want)
			}
			if !ok {
				return
			}
			// The StartTransaction is let through without another try (the
			// partner is still away), and the session names the pushed
			// token: nobody answered, so it is not AUTH_REQUEST.
			if ok, _ := r.authorize(1, "CARD-1"); !ok || r.partner.count() != 1 {
				t.Errorf("second Authorize: accepted %v after %d asks, want accepted after 1", ok, r.partner.count())
			}
			r.start("1", 1, "CARD-1", 0)
			se := r.session(t, "1")
			if se.Token == nil || *se.Token != tok.CdrToken() || se.AuthMethod != core.AuthWhitelist {
				t.Errorf("session token %+v, method %s; want the pushed token, WHITELIST", se.Token, se.AuthMethod)
			}
		})
	}
}

// A pushed token is asked about unless the spec forbids asking: ALLOWED,
// ALLOWED_OFFLINE and NEVER may be, whether valid or not ("If a Token is
// valid = false, when the whitelist field requires real-time authorization,
// the CPO SHALL do a real-time authorization, the state of the Token might
// have changed"); ALWAYS may not, and an ALWAYS token that is not valid is
// refused without asking.
func TestPushedTokensAreAskedAboutAsTheirWhitelistAllows(t *testing.T) {
	t.Parallel()

	tests := []struct {
		whitelist core.WhitelistType
		valid     bool
		asked     bool
	}{
		{core.WhitelistAllowed, false, true},
		{core.WhitelistAllowedOffline, true, true},
		{core.WhitelistAllowedOffline, false, true},
		{core.WhitelistNever, true, true},
		{core.WhitelistNever, false, true},
		{core.WhitelistAlways, false, false},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s valid=%v", tc.whitelist, tc.valid), func(t *testing.T) {
			t.Parallel()
			r := newAuthRig(t)
			if _, err := r.svc.PutToken(pushed("CARD-1", tc.whitelist, tc.valid)); err != nil {
				t.Fatal(err)
			}
			r.partner.answer = allowed("")
			ok, _ := r.authorize(1, "CARD-1")
			if asked := r.partner.count() == 1; asked != tc.asked {
				t.Errorf("asked = %v, want %v", asked, tc.asked)
			}
			// The partner's word counts, even for a token pushed invalid:
			// its state might have changed.
			if ok != tc.asked {
				t.Errorf("accepted = %v, want %v", ok, tc.asked)
			}
		})
	}
}

// What cpms knows is not asked about: a configured tag, a reservation, a
// START_SESSION's tag, a whitelisted pushed token.
func TestKnownTagsAreNotAskedAbout(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	r.partner.answer = allowed("")

	if _, err := r.svc.PutToken(pushed("PUSHED", core.WhitelistAlways, true)); err != nil {
		t.Fatal(err)
	}
	r.svc.AuthoriseTag("STARTED", core.TagGrantWindow)
	for _, tag := range []string{"DEFAULT-TAG", "default-tag", "PUSHED", "STARTED"} {
		if ok, _ := r.authorize(1, tag); !ok {
			t.Errorf("%s refused", tag)
		}
	}
	if n := r.partner.count(); n != 0 {
		t.Errorf("the partner was asked %d times about tags cpms knows", n)
	}
}

// An idTag that cannot be a Token.uid (printable ASCII, 36 characters at
// most) is not put into a URL: it is refused.
func TestATagThatCannotBeATokenUIDIsNotAskedAbout(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	r.partner.answer = allowed("")
	for _, tag := range []string{"CARD-Ä", "CARD\t1", "X012345678901234567890123456789012345", ""} {
		if ok, _ := r.authorize(1, tag); ok {
			t.Errorf("%q was accepted", tag)
		}
	}
	if r.partner.count() != 0 {
		t.Error("the partner was asked about a tag that cannot be a uid")
	}
}

// The station always gets an answer: the partner is asked for at most
// ocpi.authorize_timeout, and the context the authorizer gets says so.
func TestAnAnswerThatNeverComesIsRefusedAtTheTimeout(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t, func(c *config.Config) { c.OCPI.AuthorizeTimeout = config.NewDuration(150 * time.Millisecond) })
	r.partner.answer = nil
	r.svc.SetRealTimeAuthorizer(func(ctx context.Context, _ core.RealTimeRequest) (core.RealTimeAnswer, error) {
		<-ctx.Done()
		return core.RealTimeAnswer{}, fmt.Errorf("%w: %v", core.ErrRealTimeOffline, ctx.Err())
	})
	began := time.Now()
	ok, _ := r.authorize(1, "CARD-1")
	if took := time.Since(began); ok || took < 100*time.Millisecond || took > 2*time.Second {
		t.Errorf("accepted = %v after %v, want refused after about 150ms", ok, took)
	}
}

// A partner that is slow for one station holds nothing else: no lock is held
// while it is asked. Another station's tag, a Snapshot and a token push all go
// through at once.
func TestASlowPartnerDoesNotStallCore(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t, func(c *config.Config) { c.OCPI.AuthorizeTimeout = config.NewDuration(20 * time.Second) })
	entered, release := make(chan struct{}), make(chan struct{})
	r.svc.SetRealTimeAuthorizer(func(ctx context.Context, _ core.RealTimeRequest) (core.RealTimeAnswer, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return core.RealTimeAnswer{Status: "BLOCKED"}, nil
	})
	done := make(chan bool)
	go func() { ok, _ := r.authorize(1, "SLOW-CARD"); done <- ok }()
	<-entered

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		if ok, _ := r.authorize(2, "DEFAULT-TAG"); !ok {
			t.Error("a known tag was refused while the partner was slow")
		}
		_ = r.svc.Snapshot()
		if _, err := r.svc.PutToken(pushed("CARD-2", core.WhitelistAlways, true)); err != nil {
			t.Error(err)
		}
		r.start("1", 1, "DEFAULT-TAG", 0)
	}()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("core was stalled by a slow partner")
	}
	close(release)
	if ok := <-done; ok {
		t.Error("the slow card was accepted")
	}
}

// OCPP 1.6 has the CSMS assign a transaction id whatever the tag status (issue
// #44, gap 1): the station's StopTransaction for a refused start names it. It
// is matched, ends nothing, and makes no session.
func TestARefusedTransactionIsMatchedAndHasNoSession(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)

	r.svc.RefuseTransaction(testCP, core.TransactionStart{ID: "7", ConnectorID: 1, IDTag: "NOBODY", At: t0})
	snap, _ := r.svc.Snapshot().ChargePoint(testCP)
	if len(snap.Transactions) != 1 || !snap.Transactions[0].Refused || snap.Transactions[0].Active() ||
		snap.Transactions[0].EVSEUID != "EVSE-1" {
		t.Fatalf("transactions = %+v", snap.Transactions)
	}
	if len(r.svc.ActiveTransactions("EVSE-1")) != 0 || len(r.svc.Sessions()) != 0 {
		t.Error("a refused transaction is running or has a session")
	}
	events, cancel := r.svc.Subscribe("test")
	defer cancel()
	tx, ok := r.svc.StopTransaction(testCP, "7", 0, "DeAuthorized", t0.Add(time.Second))
	if !ok || !tx.Refused {
		t.Errorf("StopTransaction of a refused one = %+v, %v, want it matched", tx, ok)
	}
	if got := collect(t, events); len(got) != 0 {
		t.Errorf("the stop of a refused transaction published %v", kinds(got))
	}
	if len(r.svc.Sessions()) != 0 {
		t.Error("the stop made a session")
	}
	// Another id is still unknown.
	if _, ok := r.svc.StopTransaction(testCP, "8", 0, "Local", t0); ok {
		t.Error("a stop for an unknown transaction was matched")
	}

	// A refused one does not stand in the way of a real start on the connector.
	r.start("9", 1, "DEFAULT-TAG", 0)
	if len(r.svc.ActiveTransactions("EVSE-1")) != 1 {
		t.Error("the real transaction is not active")
	}
}

// Refused transactions are kept for matching, not for ever.
func TestRefusedTransactionsAreCapped(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t)
	for i := 1; i <= 150; i++ {
		r.svc.RefuseTransaction(testCP, core.TransactionStart{ID: fmt.Sprint(i), ConnectorID: 1, IDTag: "X", At: t0})
	}
	snap, _ := r.svc.Snapshot().ChargePoint(testCP)
	if len(snap.Transactions) != 100 {
		t.Fatalf("%d refused transactions kept, want 100", len(snap.Transactions))
	}
	if _, ok := r.svc.StopTransaction(testCP, "150", 0, "DeAuthorized", t0); !ok {
		t.Error("the newest was forgotten")
	}
	if _, ok := r.svc.StopTransaction(testCP, "1", 0, "DeAuthorized", t0); ok {
		t.Error("the oldest was kept")
	}
}

// withCDRConfig makes the rig's config one a CDR can be sealed from.
func withCDRConfig(c *config.Config) {
	chargers, auth := c.Chargers, c.Auth
	*c = *cdrConfig()
	c.Chargers, c.Auth = chargers, auth
}

// ENG-928: an ALLOWED answer is for one session. The first start uses up the
// grant that holds the token, so the same card starting a second session
// within RealTimeGrantWindow must be asked about again: otherwise the session
// has no token, and no Session and no CDR reach the partner. Evidence: a
// session started 44 s after the approval for the one before.
func TestASecondSessionWithTheSameCardAsksThePartnerAgain(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t, withCDRConfig)
	r.partner.answer = allowed("")

	if ok, _ := r.authorize(1, "CARD-1"); !ok {
		t.Fatal("the first start was refused")
	}
	r.start("1", 1, "CARD-1", 0)
	r.reading("1", 1, 10*time.Second, 500)
	r.clk.Advance(20 * time.Second)
	r.svc.StopTransaction(testCP, "1", 1000, "Local", r.clk.Now())

	r.clk.Advance(24 * time.Second) // 44 s after the first approval
	if ok, _ := r.authorize(1, "CARD-1"); !ok {
		t.Fatal("the second start was refused")
	}
	r.start("2", 1, "CARD-1", 1000)
	r.reading("2", 1, 10*time.Second, 1500)
	r.clk.Advance(20 * time.Second)
	r.svc.StopTransaction(testCP, "2", 2000, "Local", r.clk.Now())

	if n := r.partner.count(); n != 2 {
		t.Errorf("the partner was asked %d times, want 2: one per session", n)
	}
	want := emspToken
	want.UID = "CARD-1"
	for _, id := range []string{"1", "2"} {
		if se := r.session(t, id); se.Token == nil || *se.Token != want || se.AuthMethod != core.AuthRequest {
			t.Errorf("session %s = token %+v, method %s; want %+v, AUTH_REQUEST", id, se.Token, se.AuthMethod, want)
		}
		if _, ok := r.svc.CDR(id); !ok {
			t.Errorf("session %s has no CDR", id)
		}
	}
	if n := len(r.svc.CDRs()); n != 2 {
		t.Errorf("%d CDRs, want 2", n)
	}
}

// ENG-928: stopping a session with the card is an Authorize for it, and it
// still works within the window after the start used up the grant.
func TestStoppingWithTheCardWithinTheWindowStillWorks(t *testing.T) {
	t.Parallel()
	r := newAuthRig(t, withCDRConfig)
	r.partner.answer = allowed("")

	if ok, _ := r.authorize(1, "CARD-1"); !ok {
		t.Fatal("the start was refused")
	}
	r.start("1", 1, "CARD-1", 0)
	r.clk.Advance(30 * time.Second)

	if ok, _ := r.authorize(0, "CARD-1"); !ok {
		t.Error("the card was refused when it was held against the reader to stop")
	}
	r.svc.StopTransaction(testCP, "1", 500, "Local", r.clk.Now())
	if _, ok := r.svc.CDR("1"); !ok {
		t.Error("the stopped session has no CDR")
	}
}

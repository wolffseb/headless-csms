package cdrs_test

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
)

// assertValid fails the test for every rule a request body breaks.
func assertValid(t *testing.T, req request, credit bool) {
	t.Helper()
	for _, p := range checkCDR(t, req.raw, credit) {
		t.Errorf("CDR %v breaks the specification: %s", req.body["id"], p)
	}
}

// A CDR is POSTed to the partner's cdrs RECEIVER endpoint itself, with the
// credentials token and the routing headers, and its Location is kept.
// mod_cdrs.asciidoc, Receiver Interface: "POST: Send a new CDR"; Endpoint
// structure definition: "{cdr_endpoint_url}"; Response Headers: "Location ...
// Required: yes ... URL to the newly created CDR in the eMSP's system".
// transport_and_format.asciidoc: the routing headers on functional modules, and
// "Content-Type SHALL be set to application/json for any request that contains
// a message body".
func TestACDRIsPostedAndItsLocationKept(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()

	id := r.charge("17", "ref-START-1")
	r.firstAttempt()
	c := r.waitState(id, core.CDRAccepted)

	reqs := r.emsp.got()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	req := reqs[0]
	if req.method != http.MethodPost || req.path != "/emsp/2.3.0/cdrs" {
		t.Errorf("%s %s, want POST on the cdrs endpoint itself", req.method, req.path)
	}
	for name, want := range map[string]string{
		"Authorization": r.authHeader(), "Content-Type": "application/json",
		"OCPI-from-country-code": "DE", "OCPI-from-party-id": "EXA",
		"OCPI-to-country-code": "NL", "OCPI-to-party-id": "ABC",
	} {
		if got := req.header.Get(name); got != want {
			t.Errorf("header %s = %q, want %q", name, got, want)
		}
	}
	if req.header.Get("X-Request-ID") == "" || req.header.Get("X-Correlation-ID") == "" {
		t.Errorf("a request lacks X-Request-ID or X-Correlation-ID: %v", req.header)
	}
	assertValid(t, req, false)

	if c.Send.Location != r.emsp.cdrsURL()+"/17" || c.Send.Attempts != 1 || c.Send.Unconfirmed ||
		c.Send.AcceptedAt.IsZero() || c.Send.LastError != "" {
		t.Errorf("send = %+v", c.Send)
	}
	// What was sent is what core holds: the session's numbers.
	se, _ := r.core.Session("17")
	if req.body["session_id"] != "17" || req.body["authorization_reference"] != "ref-START-1" ||
		req.body["auth_method"] != "COMMAND" || req.body["total_energy"] != se.KWh() {
		t.Errorf("body = %v; session %+v", req.body, se)
	}
	// A CDR accepted is not sent again.
	r.quiet(1)
	if st := r.sender.Status(); st.Pending != 0 || st.Rejected != 0 || st.LastSuccess.IsZero() {
		t.Errorf("status = %+v", st)
	}
}

// The numbers of the CDR, as OCPI writes them: JSON numbers with at most 4
// decimals, Price as before_taxes and taxes, VAT per component.
func TestTheCDRCarriesTheExactNumbers(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.charge("17", "")
	r.firstAttempt()
	r.waitState("17", core.CDRAccepted)
	body := r.emsp.got()[0].raw

	// 7.3 kWh; 25 min 0.123 s are 0.4167 h; 0.35 * 7.3 = 2.555 (billed in
	// blocks of 10 Wh, 7300 is one), 2.40 per hour for 26 blocks of a minute
	// = 1.04, a fee of 0.50: 4.095, and 19 % of it is 0.7781 (half up).
	for _, want := range []string{
		`"total_energy":7.3`, `"total_time":0.4167`,
		`"total_cost":{"before_taxes":4.095,"taxes":[{"name":"VAT","percentage":19,"amount":0.7781}]}`,
		`"total_energy_cost":{"before_taxes":2.555,"taxes":[{"name":"VAT","percentage":19,"amount":0.4855}]}`,
		`"total_time_cost":{"before_taxes":1.04,"taxes":[{"name":"VAT","percentage":19,"amount":0.1976}]}`,
		`"total_fixed_cost":{"before_taxes":0.5,"taxes":[{"name":"VAT","percentage":19,"amount":0.095}]}`,
		`"tax_included":"NO"`,
		`{"type":"ENERGY","price":0.35,"vat":19,"step_size":10}`,
		`{"type":"TIME","price":2.4,"vat":19,"step_size":60}`,
		`{"type":"FLAT","price":0.5,"vat":19,"step_size":1}`,
		`"start_date_time":"2030-01-02T03:04:05.000Z"`, `"end_date_time":"2030-01-02T03:29:05.123Z"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %s:\n%s", want, body)
		}
	}
	// The three periods are ENERGY 1.5, 1.8 and 4, in kWh, with a TIME each.
	for _, want := range []string{`{"type":"ENERGY","volume":1.5}`, `{"type":"ENERGY","volume":1.8}`, `{"type":"ENERGY","volume":4}`} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks the period %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, `"POWER"`) || strings.Contains(body, `"CURRENT"`) {
		t.Errorf("the body has a session-only dimension:\n%s", body)
	}
}

// Without a tariff, the CDR carries OCPI's Free of Charge tariff.
// mod_tariffs.asciidoc, Tariff Object: "one Tariff Element with no
// restrictions containing one Price Component with type = FLAT and price =
// 0.00".
func TestAFreeCDRCarriesTheFreeOfChargeTariff(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *config.Config) { c.OCPI.Tariff = nil })
	r.register()
	r.charge("17", "")
	r.firstAttempt()
	r.waitState("17", core.CDRAccepted)
	req := r.emsp.got()[0]
	assertValid(t, req, false)
	for _, want := range []string{
		`"price_components":[{"type":"FLAT","price":0,"step_size":1}]`, `"id":"FREE"`, `"tariff_id":"FREE"`,
		`"total_cost":{"before_taxes":0,"taxes":[]}`, `"tax_included":"N/A"`,
	} {
		if !strings.Contains(req.raw, want) {
			t.Errorf("the body lacks %s:\n%s", want, req.raw)
		}
	}
}

// The first attempt waits for the window in which the Session's final PATCH
// goes out, so that the usual order is Session first.
func TestTheFirstAttemptWaitsForTheDebounce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.charge("17", "")
	r.waitTimer(1)
	r.clk.Advance(r.debounce - time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.emsp.got()); n != 0 {
		t.Fatalf("%d requests before the window is over", n)
	}
	r.clk.Advance(time.Millisecond)
	r.emsp.wait(1)
}

// A CDR the partner does not accept is sent again, unchanged, after 1 s, 2 s,
// 4 s ..., until it is accepted.
// transport_and_format.asciidoc, Offline behaviour, says messages SHOULD NOT be
// queued; a CDR is sealed and cannot change, and the ticket wants it sent until
// it is accepted (see the package comment of internal/ocpi/cdrs).
func TestACDRIsRetriedWithBackoffUntilAccepted(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n <= 3 {
			return answer{httpStatus: http.StatusServiceUnavailable}
		}
		return answer{}
	})
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)
	eventually(t, "the first failure to be recorded", func() bool { return r.cdr("17").Send.LastError != "" })
	if c := r.cdr("17"); c.Send.State != core.CDRPending {
		t.Fatalf("state = %s after a 503", c.Send.State)
	}

	for i, wait := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		r.waitTimer(1)
		r.clk.Advance(wait - time.Millisecond)
		time.Sleep(30 * time.Millisecond)
		if n := len(r.emsp.got()); n != i+1 {
			t.Fatalf("%d requests %v into backoff %d, want %d", n, wait-time.Millisecond, i+1, i+1)
		}
		r.clk.Advance(time.Millisecond)
		r.emsp.wait(i + 2)
	}
	c := r.waitState("17", core.CDRAccepted)
	if c.Send.Attempts != 4 || c.Send.Unconfirmed || c.Send.Location == "" || c.Send.LastError != "" {
		t.Errorf("send = %+v", c.Send)
	}
	if got := r.backoffCalls(); len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Errorf("backoff asked for retries %v, want 1 2 3", got)
	}
	// "Cannot be changed or replaced": every attempt carries the same bytes.
	reqs := r.emsp.got()
	for i, q := range reqs {
		if q.raw != reqs[0].raw {
			t.Errorf("attempt %d differs from the first:\n%s\n%s", i+1, q.raw, reqs[0].raw)
		}
	}
	if r.emsp.distinct() != 1 {
		t.Errorf("the partner holds %d CDRs, want 1", r.emsp.distinct())
	}
	r.quiet(4)
}

// The sender's own backoff doubles from a second and stops at
// ocpi.cdrs.max_backoff.
func TestTheBackoffStopsAtMaxBackoff(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *config.Config) { c.OCPI.CDRs.MaxBackoff = config.NewDuration(2 * time.Second) })
	r.defaultBackoff = true
	r.restart()
	r.register()
	r.emsp.setAnswers(func(int) answer { return answer{httpStatus: http.StatusBadGateway} })
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)
	// Without the cap the fourth wait would be 8 s: with it none passes 2 s.
	for i := 2; i <= 6; i++ {
		r.waitTimer(1)
		r.clk.Advance(2 * time.Second)
		r.emsp.wait(i)
	}
}

// What the partner answers decides whether a CDR is retried: a refusal is
// final, anything that is not about the CDR is not.
// status_codes.asciidoc: "2xxx Client errors – The data sent by the client can
// not be processed by the server", "3xxx Server errors – The server
// encountered an internal error"; "To a request that has reached the OCPI
// layer, an HTTP error status code MUST NOT be returned", so HTTP errors are
// transport and credentials problems, not a verdict on the CDR.
func TestWhatTheAnswerMeans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		answer answer
		want   core.CDRSendState
	}{
		{"201 and 1000", answer{}, core.CDRAccepted},
		{"200 and 1000", answer{httpStatus: 200}, core.CDRAccepted},
		{"200 and a custom success 1901", answer{httpStatus: 200, code: 1901}, core.CDRAccepted},
		{"no Location", answer{noLocation: true}, core.CDRAccepted},
		{"2001 invalid parameters", answer{httpStatus: 200, code: 2001}, core.CDRRejected},
		{"2000 generic client error", answer{httpStatus: 200, code: 2000}, core.CDRRejected},
		{"2002 not enough information", answer{httpStatus: 200, code: 2002}, core.CDRRejected},
		{"HTTP 400 with 2001", answer{httpStatus: 400, code: 2001}, core.CDRRejected},
		{"HTTP 400 without an envelope", answer{httpStatus: 400, plain: "bad"}, core.CDRRejected},
		{"HTTP 409", answer{httpStatus: 409, plain: "exists"}, core.CDRRejected},
		{"HTTP 422", answer{httpStatus: 422, plain: "no"}, core.CDRRejected},
		{"HTTP 500", answer{httpStatus: 500, plain: "oops"}, core.CDRPending},
		{"HTTP 502", answer{httpStatus: 502, plain: "gateway"}, core.CDRPending},
		{"HTTP 503", answer{httpStatus: 503, plain: "busy"}, core.CDRPending},
		{"HTTP 500 with 3000", answer{httpStatus: 500, code: 3000}, core.CDRPending},
		{"200 and 3000 generic server error", answer{httpStatus: 200, code: 3000}, core.CDRPending},
		{"200 and 3001", answer{httpStatus: 200, code: 3001}, core.CDRPending},
		{"HTTP 429", answer{httpStatus: 429, plain: "slow down"}, core.CDRPending},
		{"HTTP 408", answer{httpStatus: 408, plain: "slow"}, core.CDRPending},
		{"HTTP 401", answer{httpStatus: 401, plain: "who"}, core.CDRPending},
		{"HTTP 403", answer{httpStatus: 403, plain: "no"}, core.CDRPending},
		{"HTTP 404", answer{httpStatus: 404, plain: "gone"}, core.CDRPending},
		{"HTTP 200 that is not an OCPI answer", answer{httpStatus: 200, plain: "<html>ok</html>"}, core.CDRPending},
		{"HTTP 200 with an empty body", answer{httpStatus: 200, plain: " "}, core.CDRPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.register()
			a := tc.answer
			r.emsp.setAnswers(func(int) answer { return a })
			r.charge("17", "")
			r.firstAttempt()
			r.emsp.wait(1)
			switch tc.want {
			case core.CDRPending:
				// Retried: a timer for the backoff, and still pending.
				r.waitTimer(1)
				if c := r.cdr("17"); c.Send.State != core.CDRPending {
					t.Errorf("state = %s", c.Send.State)
				}
				r.clk.Advance(time.Second)
				r.emsp.wait(2)
			default:
				r.waitState("17", tc.want)
				r.quiet(1)
			}
		})
	}
}

// A refusal is final: one request, no retries, a loud error, and the CDR is
// visible as rejected until an operator resends it.
func TestARejectedCDRIsNotSentAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(int) answer { return answer{httpStatus: 200, code: 2001} })
	r.charge("17", "")
	r.firstAttempt()
	c := r.waitState("17", core.CDRRejected)
	if !strings.Contains(c.Send.LastError, "2001") || c.Send.Attempts != 1 || c.Send.Unconfirmed {
		t.Errorf("send = %+v", c.Send)
	}
	r.quiet(1)
	if !r.logged("level=ERROR") || !r.logged("refused a CDR") || !r.logged("cdr_id=17") {
		t.Errorf("the refusal was not logged as an error:\n%s", r.logs.String())
	}
	if st := r.sender.Status(); st.Rejected != 1 || st.Pending != 0 || st.LastError == "" || st.LastErrorAt.IsZero() {
		t.Errorf("status = %+v", st)
	}
	// It stays that way over a restart.
	r.restart()
	r.quiet(1)
	if c := r.cdr("17"); c.Send.State != core.CDRRejected {
		t.Errorf("after a restart: %+v", c.Send)
	}

	// An operator resends it, and this time the partner takes it.
	r.emsp.setAnswers(nil)
	if _, err := r.core.ResendCDR("17"); err != nil {
		t.Fatal(err)
	}
	r.firstAttempt()
	r.waitState("17", core.CDRAccepted)
}

// The ambiguous case: the partner stored the CDR and the answer never came
// (the request timed out). The CDR is sent again with the same id. A partner
// that takes an id it knows as success ends with one CDR, accepted. cpms never
// makes a second, different one.
func TestATimeoutAfterTheCDRWasStoredIsRetriedWithTheSameID(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.timeout = 150 * time.Millisecond
	r.restart()
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n == 1 {
			return answer{storeThenHang: true}
		}
		return answer{httpStatus: 200}
	})
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)
	// The request is on the wire; until it fails there is no retry, and no
	// second request.
	eventually(t, "the timeout to be recorded", func() bool { return r.cdr("17").Send.LastError != "" })
	c := r.cdr("17")
	if c.Send.State != core.CDRPending || !c.Send.Unconfirmed {
		t.Fatalf("send = %+v, want pending and unconfirmed: the partner may hold it", c.Send)
	}
	r.waitTimer(1)
	r.clk.Advance(time.Second)
	r.emsp.wait(2)
	c = r.waitState("17", core.CDRAccepted)
	if c.Send.Unconfirmed || c.Send.Attempts != 2 {
		t.Errorf("send = %+v", c.Send)
	}
	reqs := r.emsp.got()
	if reqs[0].body["id"] != reqs[1].body["id"] || reqs[0].raw != reqs[1].raw {
		t.Errorf("the retry is not the same CDR:\n%s\n%s", reqs[0].raw, reqs[1].raw)
	}
	if r.emsp.distinct() != 1 {
		t.Errorf("the partner holds %d distinct CDRs, want 1", r.emsp.distinct())
	}
}

// If the partner then refuses the id it has already stored, cpms does not take
// that for "accepted": OCPI does not say a refusal means "known". The CDR is
// rejected, and flagged as one the partner may already hold.
func TestARefusalAfterAnUnknownOutcomeIsFlagged(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.timeout = 150 * time.Millisecond
	r.restart()
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n == 1 {
			return answer{storeThenHang: true}
		}
		return answer{httpStatus: 200, code: 2001}
	})
	r.charge("17", "")
	r.firstAttempt()
	eventually(t, "the timeout to be recorded", func() bool { return r.cdr("17").Send.LastError != "" })
	r.waitTimer(1)
	r.clk.Advance(time.Second)
	c := r.waitState("17", core.CDRRejected)
	if !c.Send.Unconfirmed || r.emsp.distinct() != 1 {
		t.Errorf("send = %+v; the partner holds %d", c.Send, r.emsp.distinct())
	}
	if !r.logged("may already hold this CDR") {
		t.Errorf("the log does not say the partner may hold it:\n%s", r.logs.String())
	}
	r.quiet(2)
}

// A CDR is never in flight twice: while a request waits for its answer,
// nothing else is sent for the CDR, whatever wakes the sender.
func TestOneRequestAtATimePerCDR(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	r.emsp.mu.Lock()
	r.emsp.hold = hold
	r.emsp.mu.Unlock()
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)

	// The partner registers again (which wakes every pending CDR), and time
	// passes: still one request.
	r.reregister()
	r.clk.Advance(time.Hour)
	time.Sleep(100 * time.Millisecond)
	if n := len(r.emsp.got()); n != 1 {
		t.Fatalf("%d requests while the first is unanswered, want 1", n)
	}
	release()
	r.waitState("17", core.CDRAccepted)
	r.quiet(1)
}

// cpms stopped with a CDR pending: the next start sends it.
func TestAPendingCDRIsSentAfterARestart(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(int) answer { return answer{httpStatus: 503, plain: "down"} })
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)
	eventually(t, "the failure to be recorded", func() bool { return r.cdr("17").Send.LastError != "" })

	r.restart()
	c := r.cdr("17")
	if c.Send.State != core.CDRPending || c.Send.Attempts != 1 {
		t.Fatalf("after a restart: %+v", c.Send)
	}
	r.emsp.setAnswers(nil)
	r.firstAttempt()
	c = r.waitState("17", core.CDRAccepted)
	if c.Send.Attempts != 2 {
		t.Errorf("attempts = %d", c.Send.Attempts)
	}
	if got := r.emsp.got(); len(got) != 2 || got[0].raw != got[1].raw {
		t.Errorf("requests after a restart differ")
	}
}

// cpms stopped while a request was on the wire: it is written down, so the
// restart knows the partner may hold the CDR.
func TestARequestCutShortByShutdownLeavesTheCDRUnconfirmed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	r.emsp.mu.Lock()
	r.emsp.hold = hold
	r.emsp.mu.Unlock()
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)

	r.cancel()
	release()
	r.restart()
	c := r.cdr("17")
	if c.Send.State != core.CDRPending || !c.Send.Unconfirmed || c.Send.Attempts != 1 {
		t.Errorf("send = %+v, want pending, unconfirmed, one attempt", c.Send)
	}
}

// A CDR sealed while no partner is registered waits, and goes out when one
// registers. A partner without a cdrs receiver gets none; one that has one
// later does.
func TestACDRWaitsForAPartnerThatCanTakeIt(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.charge("17", "")
	r.firstAttempt()
	time.Sleep(100 * time.Millisecond)
	if n := len(r.emsp.got()); n != 0 || r.clk.Pending() != 0 {
		t.Fatalf("%d requests, %d timers with no partner", n, r.clk.Pending())
	}
	if c := r.cdr("17"); c.Send.State != core.CDRPending || c.Send.Attempts != 0 {
		t.Fatalf("send = %+v", c.Send)
	}

	// A partner with no cdrs receiver.
	r.emsp.mu.Lock()
	r.emsp.noCDRs = true
	r.emsp.mu.Unlock()
	r.register()
	r.firstAttempt()
	time.Sleep(100 * time.Millisecond)
	if n := len(r.emsp.got()); n != 0 {
		t.Fatalf("%d requests to a partner without a cdrs receiver", n)
	}
	if !r.logged("lists no cdrs receiver") {
		t.Errorf("the log does not say why nothing was sent:\n%s", r.logs.String())
	}

	// It adds one and registers again.
	r.emsp.mu.Lock()
	r.emsp.noCDRs = false
	r.emsp.mu.Unlock()
	r.reregister()
	r.firstAttempt()
	r.waitState("17", core.CDRAccepted)
	if r.emsp.distinct() != 1 {
		t.Errorf("the partner holds %d CDRs", r.emsp.distinct())
	}
}

// A new registration wakes a CDR that is waiting out a backoff: the partner
// may be a different one.
func TestARegistrationEndsTheBackoff(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	// The backoff is an hour: only the registration can bring the retry
	// forward, by the debounce.
	r.backoffBase = time.Hour
	r.restart()
	r.register()
	r.emsp.setAnswers(func(n int) answer {
		if n == 1 {
			return answer{httpStatus: 503, plain: "down"}
		}
		return answer{}
	})
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)
	r.waitTimer(1)

	r.reregister()
	r.pump("the retry after the registration", func() bool { return len(r.emsp.got()) >= 2 })
	r.waitState("17", core.CDRAccepted)
}

// Resending POSTs the stored CDR again, unchanged: the partner sees the id a
// second time, on purpose.
func TestResendPostsTheSameBytesAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.charge("17", "ref")
	r.firstAttempt()
	r.waitState("17", core.CDRAccepted)
	r.clk.Advance(time.Hour)

	if _, err := r.core.ResendCDR("17"); err != nil {
		t.Fatal(err)
	}
	r.firstAttempt()
	reqs := r.emsp.wait(2)
	r.waitState("17", core.CDRAccepted)
	if reqs[0].raw != reqs[1].raw {
		t.Errorf("the resent CDR differs:\n%s\n%s", reqs[0].raw, reqs[1].raw)
	}
	if r.emsp.distinct() != 1 || r.emsp.count("17") != 2 {
		t.Errorf("the partner holds %d ids, %d times 17", r.emsp.distinct(), r.emsp.count("17"))
	}
	assertValid(t, reqs[1], false)
}

// A credit CDR is sent like any other, and is a valid one.
// mod_cdrs.asciidoc, Credit CDRs.
func TestACreditCDRIsSent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.charge("17", "ref")
	r.firstAttempt()
	r.waitState("17", core.CDRAccepted)
	r.clk.Advance(time.Hour)

	if _, err := r.core.CreditCDR("17"); err != nil {
		t.Fatal(err)
	}
	r.firstAttempt()
	reqs := r.emsp.wait(2)
	r.waitState("17-C", core.CDRAccepted)
	credit := reqs[1]
	assertValid(t, credit, true)
	orig := reqs[0].body
	if credit.body["id"] != "17-C" || credit.body["credit"] != true || credit.body["credit_reference_id"] != "17" {
		t.Errorf("credit = %v", credit.body)
	}
	if !strings.Contains(credit.raw, `"total_cost":{"before_taxes":-4.095,"taxes":[{"name":"VAT","percentage":19,"amount":-0.7781}]}`) {
		t.Errorf("total_cost of the credit:\n%s", credit.raw)
	}
	for _, k := range []string{"session_id", "start_date_time", "end_date_time", "cdr_token", "cdr_location", "total_energy", "charging_periods"} {
		a, b := toJSON(orig[k]), toJSON(credit.body[k])
		if a != b {
			t.Errorf("%s differs in the credit CDR:\n%s\n%s", k, a, b)
		}
	}
	if r.emsp.distinct() != 2 {
		t.Errorf("the partner holds %d CDRs, want 2", r.emsp.distinct())
	}
}

// An accepted CDR without a Location is accepted: the partner has it, and
// sending it again would only duplicate it. cpms says so.
func TestAnAcceptedCDRWithoutALocationIsStillAccepted(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.setAnswers(func(int) answer { return answer{noLocation: true} })
	r.charge("17", "")
	r.firstAttempt()
	c := r.waitState("17", core.CDRAccepted)
	if c.Send.Location != "" || !r.logged("without the Location header") {
		t.Errorf("location %q; log:\n%s", c.Send.Location, r.logs.String())
	}
	r.quiet(1)
}

// A session without an eMSP token has no CDR, so nothing is sent.
func TestNoCDRNoRequest(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	e := r.cfg.Location.EVSEs[0]
	r.core.StartTransaction(r.cp(), core.TransactionStart{ID: "1", ConnectorID: e.OCPPConnectorID, IDTag: "04A1B2C3D4", At: r.clk.Now()})
	r.clk.Advance(time.Minute)
	r.core.StopTransaction(r.cp(), "1", 100, "Local", r.clk.Now())
	r.quiet(0)
	if len(r.core.CDRs()) != 0 {
		t.Error("a CDR exists for a session without a token")
	}
}

// Several CDRs go out independently: a partner that fails one does not hold
// up another.
func TestCDRsAreIndependent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	r.emsp.mu.Lock()
	r.emsp.byID = func(id string) *answer {
		if id == "1" {
			return &answer{httpStatus: http.StatusServiceUnavailable, plain: "down"}
		}
		return nil
	}
	r.emsp.mu.Unlock()
	r.charge("1", "")
	r.charge("2", "")
	r.pump("CDR 2 to be accepted", func() bool { return r.cdr("2").Send.State == core.CDRAccepted })
	if c := r.cdr("1"); c.Send.State != core.CDRPending || c.Send.Attempts == 0 {
		t.Errorf("CDR 1 = %+v, want pending and being retried", c.Send)
	}
	if r.emsp.distinct() != 1 {
		t.Errorf("the partner holds %d CDRs", r.emsp.distinct())
	}
}

// credentials.asciidoc § DELETE Method: "Both parties must end any automated
// communication." A CDR request on the wire when the partner unregisters is
// cancelled and not retried; the CDR stays unconfirmed (it may have got
// through) and waits for the next partner.
func TestUnregisterCancelsACDRRequestOnTheWire(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.register()
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	r.emsp.mu.Lock()
	r.emsp.hold = hold
	r.emsp.mu.Unlock()
	r.charge("17", "")
	r.firstAttempt()
	r.emsp.wait(1)

	r.call(http.MethodDelete, r.tokenC, nil)
	// Well inside the request's own timeout, so only the unregistration can
	// be what cancelled it.
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.emsp.mu.Lock()
		aborted := r.emsp.aborted
		r.emsp.mu.Unlock()
		if aborted == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the request on the wire was not cancelled by the unregistration")
		}
		time.Sleep(2 * time.Millisecond)
	}
	r.clk.Advance(time.Hour)
	time.Sleep(100 * time.Millisecond)
	if n := len(r.emsp.got()); n != 1 {
		t.Errorf("%d requests, want only the one that was on the wire", n)
	}
	c := r.cdr("17")
	if c.Send.State == core.CDRAccepted || c.Send.State == core.CDRRejected || !c.Send.Unconfirmed {
		t.Errorf("send = %+v, want pending and unconfirmed", c.Send)
	}
}

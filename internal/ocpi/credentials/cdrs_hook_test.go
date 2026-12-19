package credentials_test

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// The CDRs receiver is the RECEIVER one, not a SENDER.
// mod_cdrs.asciidoc, Receiver Interface: "POST: Send a new CDR".
func TestCDRsEndpoint(t *testing.T) {
	t.Parallel()
	reg := &state.OCPIRegistration{Endpoints: []state.Endpoint{
		{Identifier: "cdrs", Role: "SENDER", URL: "http://x/sender"},
		{Identifier: "sessions", Role: "RECEIVER", URL: "http://x/sessions"},
		{Identifier: "cdrs", Role: "RECEIVER", URL: "http://x/cdrs"},
	}}
	if got, ok := credentials.CDRsEndpoint(reg); !ok || got != "http://x/cdrs" {
		t.Errorf("CDRsEndpoint = %q, %v", got, ok)
	}
	if _, ok := credentials.CDRsEndpoint(&state.OCPIRegistration{Endpoints: reg.Endpoints[:2]}); ok {
		t.Error("CDRsEndpoint found a receiver where there is only a sender")
	}
}

// OnRegistered wakes whatever waits for a partner: after a registration, and
// after an update of it, not before and not for a failed one.
func TestOnRegisteredIsCalledAfterTheRegistrationIsStored(t *testing.T) {
	t.Parallel()
	h, emsp := newHarness(t), newFakeEMSP(t)

	var calls atomic.Int32
	var storedWhenCalled atomic.Bool
	h.reg.OnRegistered(func() {
		calls.Add(1)
		storedWhenCalled.Store(h.reg.Registration() != nil)
	})

	// A registration that fails calls nothing.
	if r := h.do(http.MethodPost, "credentials", h.cfg.OCPI.TokenA, map[string]any{"token": "x"}); r.env.StatusCode == 1000 {
		t.Fatal("an invalid registration was accepted")
	}
	if calls.Load() != 0 {
		t.Fatalf("OnRegistered called %d times for a failed registration", calls.Load())
	}

	h.register(emsp)
	if calls.Load() != 1 || !storedWhenCalled.Load() {
		t.Errorf("after registering: %d calls, registration stored when called: %v", calls.Load(), storedWhenCalled.Load())
	}
	if r := h.do(http.MethodPut, "credentials", h.cfg.OCPI.TokenC, theirCredentials(newTokenB, emsp.versionsURL())); r.env.StatusCode != 1000 {
		t.Fatalf("PUT: %+v", r.env)
	}
	if calls.Load() != 2 {
		t.Errorf("after the update: %d calls, want 2", calls.Load())
	}
}

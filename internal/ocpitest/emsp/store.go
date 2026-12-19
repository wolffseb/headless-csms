package emsp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Update is one PUT or PATCH the CPO sent for an object.
type Update struct {
	Method string
	At     time.Time
	Body   map[string]any
	// Rejected is set when the mock answered with an error (the body broke
	// the spec, or a fault was injected after it was read).
	Rejected bool
}

// SessionRecord is a Session as the mock holds it, with every update.
type SessionRecord struct {
	CountryCode, PartyID, ID string
	// Current is the Session after the accepted updates, nil until a PUT is
	// accepted.
	Current map[string]any
	Updates []Update
}

// Status is the current status, or "".
func (s SessionRecord) Status() string {
	st, _ := s.Current["status"].(string)
	return st
}

// String reads a string field of the current Session.
func (s SessionRecord) String(key string) string {
	v, _ := s.Current[key].(string)
	return v
}

// CDRRecord is a CDR the mock accepted.
type CDRRecord struct {
	CountryCode, PartyID, ID string
	Body                     map[string]any
	// Location is the URL the mock answered in the Location header.
	Location string
	At       time.Time
}

// LocationUpdate is a PUT or PATCH the CPO sent to the Locations receiver.
type LocationUpdate struct {
	Method                                                 string
	CountryCode, PartyID, LocationID, EVSEUID, ConnectorID string
	Body                                                   map[string]any
	At                                                     time.Time
}

// CommandRecord is a command the mock sent and what came of it.
type CommandRecord struct {
	Command string
	// ID is the last segment of the response_url, unique per command.
	ID          string
	ResponseURL string
	Sent        map[string]any
	// Response is the CommandResponse, nil if there was none.
	Response map[string]any
	// Results are the CommandResults posted to the response_url, in order.
	Results []map[string]any
}

// AuthRequest is a real-time authorization the CPO asked for.
type AuthRequest struct {
	TokenUID, Type string
	// Location is the LocationReferences body, nil if none was sent.
	Location map[string]any
	// Answer is what the mock answered.
	Answer Authorization
	At     time.Time
}

// authRef is an authorization_reference the mock gave, for a token at a
// location (and EVSE, when the command named one).
type authRef struct {
	tokenUID, locationID, evseUID, ref, source string
	at                                         time.Time
	// cmd is the command that gave it, nil for a real-time authorization.
	cmd *CommandRecord
}

// refused reports whether the command the reference came with did not take
// effect: the CPO's response was not ACCEPTED, or its first result says the
// station did not do it (REJECTED, EVSE_OCCUPIED, ...). The reference then
// belongs to no Session ("relevant to this Session", mod_sessions.asciidoc,
// Session object, authorization_reference). Call with the mock's lock held.
func (a authRef) refused() bool {
	if a.cmd == nil {
		return false
	}
	if a.cmd.Response != nil && a.cmd.Response["result"] != "ACCEPTED" {
		return true
	}
	if len(a.cmd.Results) == 0 {
		return false
	}
	switch a.cmd.Results[0]["result"] {
	case "ACCEPTED", "TIMEOUT", "FAILED":
		// TIMEOUT and FAILED say nothing about whether the station did it.
		return false
	}
	return true
}

// pending reports whether it is not known whether the command took effect: its
// result has not arrived, or it was TIMEOUT or FAILED (a reservation the
// station answered too late is held all the same). Either this reference or
// the one before it may then be the Session's. Call with the mock's lock held.
func (a authRef) pending() bool {
	if a.cmd == nil {
		return false
	}
	if len(a.cmd.Results) == 0 {
		return true
	}
	r := a.cmd.Results[0]["result"]
	return r == "TIMEOUT" || r == "FAILED"
}

type store struct {
	sessions     map[string]*SessionRecord
	sessionOrder []string
	cdrs         map[string]*CDRRecord
	cdrOrder     []string
	cdrByPath    map[string]string
	rejectedCDRs []Update

	locationUpdates []LocationUpdate
	locLastUpdated  map[string]time.Time

	commands     map[string]*CommandRecord
	commandOrder []string

	tokens       map[string]map[string]any
	authRefs     []authRef
	authRequests []AuthRequest

	// lastBody is the last body per method and path, to see an identical
	// message repeated.
	lastBody map[string]string

	unregisteredByCPO bool
}

func newStore() store {
	return store{
		sessions:       map[string]*SessionRecord{},
		cdrs:           map[string]*CDRRecord{},
		cdrByPath:      map[string]string{},
		locLastUpdated: map[string]time.Time{},
		commands:       map[string]*CommandRecord{},
		tokens:         map[string]map[string]any{},
		lastBody:       map[string]string{},
	}
}

// objectKey identifies a client owned object: CiStrings compare without
// case.
func objectKey(parts ...string) string { return strings.ToUpper(strings.Join(parts, "/")) }

// canonical renders a decoded body so that the same content compares equal
// however its keys were ordered.
func canonical(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// repeated reports whether this exact message (method, path and content)
// is the one the CPO sent last to that path, and remembers it.
func (e *EMSP) repeated(method, path string, body any) bool {
	key := method + " " + strings.ToUpper(path)
	c := canonical(body)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.store.lastBody[key] == c {
		return true
	}
	e.store.lastBody[key] = c
	return false
}

func copyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *SessionRecord) clone() SessionRecord {
	c := *s
	c.Current = copyMap(s.Current)
	c.Updates = append([]Update(nil), s.Updates...)
	return c
}

func (c *CommandRecord) clone() CommandRecord {
	out := *c
	out.Results = append([]map[string]any(nil), c.Results...)
	return out
}

// Sessions are every Session the CPO pushed, in the order first seen.
func (e *EMSP) Sessions() []SessionRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]SessionRecord, 0, len(e.store.sessionOrder))
	for _, k := range e.store.sessionOrder {
		out = append(out, e.store.sessions[k].clone())
	}
	return out
}

// CDRs are every CDR the mock accepted, in order.
func (e *EMSP) CDRs() []CDRRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]CDRRecord, 0, len(e.store.cdrOrder))
	for _, k := range e.store.cdrOrder {
		out = append(out, *e.store.cdrs[k])
	}
	return out
}

// RejectedCDRs are the CDR POSTs the mock refused.
func (e *EMSP) RejectedCDRs() []Update {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Update(nil), e.store.rejectedCDRs...)
}

// LocationUpdates are every PUT and PATCH to the Locations receiver, in order.
func (e *EMSP) LocationUpdates() []LocationUpdate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]LocationUpdate(nil), e.store.locationUpdates...)
}

// Commands are every command the mock sent, in order.
func (e *EMSP) Commands() []CommandRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]CommandRecord, 0, len(e.store.commandOrder))
	for _, k := range e.store.commandOrder {
		out = append(out, e.store.commands[k].clone())
	}
	return out
}

// AuthRequests are the real-time authorizations the CPO asked for.
func (e *EMSP) AuthRequests() []AuthRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]AuthRequest(nil), e.store.authRequests...)
}

// UnregisteredByCPO reports whether the CPO sent a DELETE to the mock's
// credentials.
func (e *EMSP) UnregisteredByCPO() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.store.unregisteredByCPO
}

// DefaultWait is how long the wait helpers wait when given 0.
const DefaultWait = 10 * time.Second

// WaitFor waits until cond holds, re-checking it whenever the mock records
// something. It fails t with the exchange log on timeout.
func (e *EMSP) WaitFor(t testing.TB, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	if timeout <= 0 {
		timeout = DefaultWait
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		ch := e.waitChan()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			t.Fatalf("timed out after %s waiting for %s\nexchanges:\n  %s\nviolations:\n  %s", timeout, what,
				strings.Join(e.Exchanges(), "\n  "), joinViolations(e.Violations()))
		}
	}
}

func joinViolations(vs []Violation) string {
	var lines []string
	for _, v := range vs {
		lines = append(lines, v.String())
	}
	return strings.Join(lines, "\n  ")
}

// WaitForSession waits for a Session that match accepts and returns it.
func (e *EMSP) WaitForSession(t testing.TB, timeout time.Duration, match func(SessionRecord) bool) SessionRecord {
	t.Helper()
	var got SessionRecord
	e.WaitFor(t, "a matching Session", timeout, func() bool {
		for _, s := range e.Sessions() {
			if match(s) {
				got = s
				return true
			}
		}
		return false
	})
	return got
}

// WaitForCDR waits for an accepted CDR that match accepts and returns it.
func (e *EMSP) WaitForCDR(t testing.TB, timeout time.Duration, match func(CDRRecord) bool) CDRRecord {
	t.Helper()
	var got CDRRecord
	e.WaitFor(t, "a matching CDR", timeout, func() bool {
		for _, c := range e.CDRs() {
			if match(c) {
				got = c
				return true
			}
		}
		return false
	})
	return got
}

// WaitForLocationUpdate waits for a PUT or PATCH to the Locations receiver
// that match accepts.
func (e *EMSP) WaitForLocationUpdate(t testing.TB, timeout time.Duration, match func(LocationUpdate) bool) LocationUpdate {
	t.Helper()
	var got LocationUpdate
	e.WaitFor(t, "a matching location update", timeout, func() bool {
		for _, u := range e.LocationUpdates() {
			if match(u) {
				got = u
				return true
			}
		}
		return false
	})
	return got
}

// WaitForCommandResult waits for the n-th (from 1) CommandResult of the
// command with the given id, and returns it.
func (e *EMSP) WaitForCommandResult(t testing.TB, timeout time.Duration, id string, n int) map[string]any {
	t.Helper()
	var got map[string]any
	e.WaitFor(t, fmt.Sprintf("CommandResult %d of command %s", n, id), timeout, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		if c, ok := e.store.commands[id]; ok && len(c.Results) >= n {
			got = c.Results[n-1]
			return true
		}
		return false
	})
	return got
}

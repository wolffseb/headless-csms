// Package fault is the fault switch: it makes cpms send a broken or a
// duplicate OCPI message on demand, so that a partner's receiver can be tested
// for what it does with one (the negative tests of ENG-919).
//
// It is off. Nothing is armed at start, nothing is read from config or from
// state.json, and a restart disarms everything: a fault exists only because
// someone ran `cpms fault arm` against the running cpms, and it ends when its
// count is used up or `cpms fault clear` is run. Every faulty message is logged
// at WARN, and `cpms status` shows what is armed.
//
// The seam is the OCPI client (internal/ocpi/client): a sender marks a call
// with the module it belongs to (WithModule), and the client asks the Switch
// whether the next message of that module is to be faulty. The senders know
// nothing else about faults, so a fault cannot make one of them repair, queue
// or retry on its own account.
//
// What a fault does to the next message of the module:
//
//   - Duplicate: the message goes out as it is, and then once more, unchanged,
//     right after the answer to the first: the same URL and the same bytes (the
//     second is a request of its own, with its own X-Request-ID, as a retry
//     is).
//   - Broken: a corrupted copy of the message goes out first, with the
//     module's one corruption (see Corrupt), and then the real message follows
//     unchanged. The answer to the broken copy is logged and nothing else: the
//     sender never sees it. So the real object is never lost, and nothing is
//     "repaired", because to the sender nothing went wrong: the fault is an
//     extra message, and the sender's own retry rules apply to the real one only.
package fault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Mode is what the armed fault does.
type Mode string

// The modes.
const (
	// Broken sends a message with a specification violation, in addition to the
	// real one.
	Broken Mode = "broken"
	// Duplicate sends the message twice.
	Duplicate Mode = "duplicate"
)

// Modes are the valid modes.
var Modes = []Mode{Broken, Duplicate}

// Module is an OCPI module whose outgoing messages can be faulty.
type Module string

// The modules.
const (
	// Sessions: the PUT and PATCH of a Session.
	Sessions Module = "sessions"
	// CDRs: the POST of a CDR.
	CDRs Module = "cdrs"
	// Locations: the PATCH of an EVSE status.
	Locations Module = "locations"
)

// Modules are the valid modules.
var Modules = []Module{Sessions, CDRs, Locations}

// MaxCount is the most messages one arming can fault: an arming is a test of a
// few messages, never a standing setting.
const MaxCount = 100

// Armed is one armed fault, as status shows it.
type Armed struct {
	Module Module `json:"module"`
	Mode   Mode   `json:"mode"`
	// Remaining is how many more messages of the module are to be faulty.
	Remaining int `json:"remaining"`
	// Sent is how many faulty messages this arming has already produced.
	Sent int `json:"sent"`
}

// Switch holds what is armed. It is safe for concurrent use. The zero value
// has nothing armed.
type Switch struct {
	mu    sync.Mutex
	armed map[Module]*Armed
}

// New returns a Switch with nothing armed.
func New() *Switch { return &Switch{armed: map[Module]*Armed{}} }

// ParseMode checks a mode name.
func ParseMode(s string) (Mode, error) {
	for _, m := range Modes {
		if string(m) == s {
			return m, nil
		}
	}
	return "", fmt.Errorf("unknown fault %q; want broken or duplicate", s)
}

// ParseModule checks a module name.
func ParseModule(s string) (Module, error) {
	for _, m := range Modules {
		if string(m) == s {
			return m, nil
		}
	}
	return "", fmt.Errorf("unknown module %q; want sessions, cdrs or locations", s)
}

// Arm makes the next count messages of module faulty, in mode. A module has one
// fault at a time: arming it again replaces what was armed.
func (s *Switch) Arm(mode Mode, module Module, count int) error {
	if _, err := ParseMode(string(mode)); err != nil {
		return err
	}
	if _, err := ParseModule(string(module)); err != nil {
		return err
	}
	if count < 1 || count > MaxCount {
		return fmt.Errorf("count %d is out of range: 1 to %d", count, MaxCount)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.armed == nil {
		s.armed = map[Module]*Armed{}
	}
	s.armed[module] = &Armed{Module: module, Mode: mode, Remaining: count}
	return nil
}

// Clear disarms everything and reports how many messages were still to be
// faulty.
func (s *Switch) Clear() (remaining int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.armed {
		remaining += a.Remaining
	}
	s.armed = map[Module]*Armed{}
	return remaining
}

// Status lists what is armed, by module.
func (s *Switch) Status() []Armed {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Armed, 0, len(s.armed))
	for _, a := range s.armed {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Module < out[j].Module })
	return out
}

// Take is asked once per outgoing message of module. When a fault is armed it
// counts that message against it and says which. A nil Switch, which is how
// everything but cpms run is built, never has one.
func (s *Switch) Take(module Module) (Mode, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.armed[module]
	if !ok {
		return "", false
	}
	a.Remaining--
	a.Sent++
	mode := a.Mode
	if a.Remaining <= 0 {
		delete(s.armed, module)
	}
	return mode, true
}

type moduleKey struct{}

// WithModule marks the calls made with ctx as the messages of module, which is
// what makes them candidates for a fault. A call with no module is never faulty.
func WithModule(ctx context.Context, module Module) context.Context {
	return context.WithValue(ctx, moduleKey{}, module)
}

// ModuleFrom returns the module WithModule set.
func ModuleFrom(ctx context.Context) (Module, bool) {
	m, ok := ctx.Value(moduleKey{}).(Module)
	return m, ok
}

// Violation says what Corrupt does to the messages of module.
func Violation(module Module) string {
	switch module {
	case Sessions:
		return "the required field last_updated is removed"
	case CDRs:
		return "total_energy is sent as a string instead of a number"
	case Locations:
		return "status is set to NOT_A_STATUS, which is no EVSE status"
	}
	return ""
}

// Corrupt returns a copy of a message body with the one violation of the
// module's, and says what it did. The corruption is the same for every message
// of the module, so a test knows what to expect, and each is a plain violation
// of the specification that a strict receiver must refuse:
//
//   - sessions: the required field last_updated is removed. Both the PUT of a
//     Session (mod_sessions.asciidoc, Session object: last_updated, cardinality
//     1) and the PATCH ("Any request to the PATCH method SHALL contain the
//     last_updated field") need it.
//   - cdrs: total_energy, a number (cardinality 1), is sent as a string.
//   - locations: status, an enum, is sent as "NOT_A_STATUS", which is none of
//     the EVSE's Status values (mod_locations.asciidoc, Status enum).
//
// The object cpms keeps is not touched: only the bytes that go out are.
func Corrupt(module Module, body []byte) (corrupted []byte, what string, err error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	// Numbers stay as written: the receiver must see the same digits.
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, "", fmt.Errorf("fault: the message is not a JSON object: %w", err)
	}
	switch module {
	case Sessions:
		if _, ok := obj["last_updated"]; !ok {
			return nil, "", errors.New("fault: the Session message has no last_updated to remove")
		}
		delete(obj, "last_updated")
		what = "required field last_updated removed"
	case CDRs:
		n, ok := obj["total_energy"].(json.Number)
		if !ok {
			return nil, "", errors.New("fault: the CDR has no numeric total_energy")
		}
		obj["total_energy"] = n.String()
		what = "total_energy sent as a string"
	case Locations:
		if _, ok := obj["status"]; !ok {
			return nil, "", errors.New("fault: the status message has no status to corrupt")
		}
		obj["status"] = "NOT_A_STATUS"
		what = "status set to NOT_A_STATUS, which is no EVSE status"
	default:
		return nil, "", fmt.Errorf("fault: no corruption for module %q", module)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, "", err
	}
	return out, what, nil
}

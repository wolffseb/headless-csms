package emsp

import (
	"fmt"
	"strings"
	"testing"
)

// Kind classifies a violation.
type Kind string

const (
	// Broken is a message that breaks the specification: a missing header,
	// a wrong envelope, an invalid object, a rule between objects.
	Broken Kind = "broken"
	// Duplicate is a message the mock had already received: the same CDR id
	// POSTed again, a byte-identical PUT/PATCH or command result repeated, an
	// X-Request-ID used twice.
	Duplicate Kind = "duplicate"
)

// Direction says which of the CPO's messages broke the rule. Every violation
// is the CPO's: the mock validates what it receives, never what it sends
// (what it sends is checked before it goes out, and a bad one fails the
// test as a bug in the test).
type Direction string

const (
	// DirRequest is a request the CPO sent to the mock (a push, a real-time
	// authorization, a command result, a registration call back).
	DirRequest Direction = "CPO request"
	// DirResponse is the CPO's response to a request the mock sent (a pull, a
	// command, a token push, the registration calls).
	DirResponse Direction = "CPO response"
)

// Violation is one way the CPO broke the specification.
type Violation struct {
	Kind      Kind
	Direction Direction
	// Module is the OCPI module identifier, or "versions".
	Module string
	// Call is the method and URL, e.g. "PUT http://127.0.0.1:1234/ocpi/emsp/2.3.0/sessions/DE/EXA/1".
	Call string
	// Rule is what was broken, Ref the spec section ("file § heading").
	Rule, Ref string
	// Path is where in the body, if in the body.
	Path string
	// Value is the offending value.
	Value string
}

func (v Violation) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s, %s: ", v.Kind, v.Direction, v.Call)
	if v.Path != "" {
		b.WriteString(v.Path + ": ")
	}
	b.WriteString(v.Rule)
	if v.Value != "" {
		b.WriteString(" (got " + v.Value + ")")
	}
	b.WriteString(" [" + v.Ref + "]")
	return b.String()
}

// Note is something the spec allows that is still worth seeing, such as a
// field it does not define. Notes never fail a test.
type Note struct {
	Call string
	Text string
}

func (n Note) String() string { return n.Call + ": " + n.Text }

// record keeps a violation.
func (e *EMSP) record(v Violation) {
	e.mu.Lock()
	e.violations = append(e.violations, v)
	e.mu.Unlock()
	e.notify()
}

func (e *EMSP) note(call, text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notes = append(e.notes, Note{Call: call, Text: text})
}

// Violations returns every violation recorded and not consumed, oldest
// first.
func (e *EMSP) Violations() []Violation {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Violation(nil), e.violations...)
}

// Notes returns every note recorded.
func (e *EMSP) Notes() []Note {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Note(nil), e.notes...)
}

// Consume removes and returns the violations match accepts. A scenario that
// provokes a violation on purpose (a fault-switched broken message, a retry
// after a dropped answer) takes the ones it expects, asserts on them, and
// leaves the rest to RequireNoViolations.
func (e *EMSP) Consume(match func(Violation) bool) []Violation {
	e.mu.Lock()
	defer e.mu.Unlock()
	var taken, kept []Violation
	for _, v := range e.violations {
		if match(v) {
			taken = append(taken, v)
		} else {
			kept = append(kept, v)
		}
	}
	e.violations = kept
	return taken
}

// RequireNoViolations fails t with every violation recorded, and the
// exchange log for context. The compliance harness calls it when a scenario
// ends.
func (e *EMSP) RequireNoViolations(t testing.TB) {
	t.Helper()
	vs := e.Violations()
	if len(vs) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the mock eMSP recorded %d OCPI violation(s):\n", len(vs))
	for _, v := range vs {
		b.WriteString("  " + v.String() + "\n")
	}
	b.WriteString("exchanges, oldest first:\n")
	for _, x := range e.Exchanges() {
		b.WriteString("  " + x + "\n")
	}
	t.Error(b.String())
}

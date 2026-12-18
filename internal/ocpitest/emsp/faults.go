package emsp

import (
	"net/http"
	"time"
)

// FaultKind is how the mock misbehaves for a request.
type FaultKind int

const (
	// FaultHTTPStatus answers with Fault.HTTPStatus (e.g. 503) and an
	// envelope with status_code 3000, without processing the request.
	FaultHTTPStatus FaultKind = iota + 1
	// FaultOCPIStatus answers HTTP 200 with Fault.OCPIStatus (e.g. 3000 or
	// 2001), without processing the request.
	FaultOCPIStatus
	// FaultDelay waits Fault.Delay, then processes and answers normally: a
	// slow eMSP. Beyond the CPO's timeout the CPO sees no answer although
	// the mock stored the message, so a retry shows up as a Duplicate.
	FaultDelay
	// FaultDrop closes the connection without an answer and without
	// processing the request.
	FaultDrop
)

// Fault is one misbehaviour, for the next Times matching requests.
type Fault struct {
	Kind       FaultKind
	HTTPStatus int
	OCPIStatus int
	Delay      time.Duration
	// Times is how many requests it applies to; 0 means 1.
	Times int
}

type faultRule struct {
	module, method string
	fault          Fault
	left           int
}

// InjectFault makes the mock misbehave for the next requests the CPO sends
// to module (ModSessions, ModCDRs, ...) with method ("" for any). Faults
// queue: the first rule that matches and has requests left applies.
func (e *EMSP) InjectFault(module, method string, f Fault) {
	n := f.Times
	if n <= 0 {
		n = 1
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faults = append(e.faults, &faultRule{module: module, method: method, fault: f, left: n})
}

// ClearFaults drops every fault not yet used.
func (e *EMSP) ClearFaults() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faults = nil
}

// FaultsLeft is how many faulted requests are still to come.
func (e *EMSP) FaultsLeft() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, f := range e.faults {
		n += f.left
	}
	return n
}

// applyFault applies the first matching fault. It reports whether the
// request has been dealt with.
func (e *EMSP) applyFault(in *inbound) bool {
	e.mu.Lock()
	var f *Fault
	for _, rule := range e.faults {
		if rule.left > 0 && rule.module == in.module && (rule.method == "" || rule.method == in.r.Method) {
			rule.left--
			fc := rule.fault
			f = &fc
			break
		}
	}
	e.mu.Unlock()
	if f == nil {
		return false
	}
	switch f.Kind {
	case FaultHTTPStatus:
		status := f.HTTPStatus
		if status == 0 {
			status = http.StatusServiceUnavailable
		}
		e.reply(in, status, 3000, "fault injected by the test", nil)
		return true
	case FaultOCPIStatus:
		code := f.OCPIStatus
		if code == 0 {
			code = 3000
		}
		e.reply(in, http.StatusOK, code, "fault injected by the test", nil)
		return true
	case FaultDelay:
		select {
		case <-time.After(f.Delay):
		case <-in.r.Context().Done():
		}
		return false
	case FaultDrop:
		in.status = -1
		if hj, ok := in.w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return true
			}
		}
		// No hijacking (HTTP/2): abort the handler, which resets the stream.
		panic(http.ErrAbortHandler)
	}
	return false
}

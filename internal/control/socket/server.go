package socket

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/control"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi/cdrs"
	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
	"github.com/wolffseb/cli-cpms/internal/ocpi/push"
	"github.com/wolffseb/cli-cpms/internal/ocpp"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// MaxPathLen is the longest socket path accepted. The kernel limit is the
// size of sun_path minus the terminating NUL: 103 bytes on macOS and the
// BSDs, 107 on Linux. The smaller one is enforced everywhere, so a config
// that works on Linux does not fail on a Mac.
const MaxPathLen = 103

// ErrAlreadyRunning means another cpms is serving the socket.
var ErrAlreadyRunning = errors.New("another cpms is already running")

// requestReadTimeout bounds how long a client may take to send its request
// line. The request is one short line; a client that sends nothing is stuck.
const requestReadTimeout = 5 * time.Second

// Options configure a Server.
type Options struct {
	// Path is the socket file.
	Path string
	// Control and Core may be left nil at Listen and supplied with Attach
	// before Serve: the socket is claimed first, as the single-instance
	// guard, before the services it serves exist.
	Control *control.Service
	Core    *core.Service
	// Config names the configured chargers, whose state OpStatus reports and
	// among which station-level operations choose.
	Config *config.Config
	// OCPI is the OCPI registration, supplied with AttachOCPI. Without it,
	// status reports "not registered" and unregistering is refused.
	OCPI OCPIRegistration
	// Push is the status push, supplied with AttachPush. Without it, status
	// says nothing about the push.
	Push PushHealth
	// CDRs is the CDR sender, supplied with AttachCDRs. Without it, status
	// says nothing about CDRs.
	CDRs CDRHealth
	// Faults is the fault switch, supplied with AttachFaults. Without it the
	// fault operations are refused.
	Faults FaultSwitch
	// UnregisterTimeout bounds OpOCPIUnregister, and must be shorter than the
	// client's own timeout: a client that gives up first reports a failure
	// while the server carries on and clears the registration anyway. Zero
	// means unbounded.
	UnregisterTimeout time.Duration
	Log               *slog.Logger
}

// OCPIRegistration is what the socket needs of the OCPI credentials module.
type OCPIRegistration interface {
	Registration() *state.OCPIRegistration
	Unregister(ctx context.Context) (credentials.Unregistered, error)
}

// PushHealth is what the socket needs of the OCPI status push.
type PushHealth interface {
	Status() push.Status
}

// CDRHealth is what the socket needs of the CDR sender.
type CDRHealth interface {
	Status() cdrs.Status
}

// FaultSwitch is what the socket needs of the fault switch.
type FaultSwitch interface {
	Arm(mode fault.Mode, module fault.Module, count int) error
	Clear() int
	Status() []fault.Armed
}

// Server answers requests on the socket.
type Server struct {
	opts Options
	ln   net.Listener
	log  *slog.Logger

	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// Listen claims the socket path and starts accepting connections only once
// Serve is called. It is the single-instance guard:
//
//   - If something answers on the path, another cpms owns it, and Listen
//     returns ErrAlreadyRunning without touching the file.
//   - If the path is a socket nobody answers on, it is left over from a
//     cpms that did not shut down cleanly, and is replaced.
//   - If the path exists and is not a socket, it is not ours to delete.
func Listen(opts Options) (*Server, error) {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if err := CheckPath(opts.Path); err != nil {
		return nil, err
	}

	if fi, err := os.Lstat(opts.Path); err == nil {
		if fi.Mode()&fs.ModeSocket == 0 {
			return nil, fmt.Errorf("control socket %s exists and is not a socket; "+
				"move it aside or choose another path with --socket", opts.Path)
		}
		if conn, err := net.DialTimeout("unix", opts.Path, time.Second); err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("%w (socket %s)", ErrAlreadyRunning, opts.Path)
		}
		opts.Log.Info("removing stale control socket", "path", opts.Path)
		if err := os.Remove(opts.Path); err != nil {
			return nil, fmt.Errorf("removing stale control socket %s: %w", opts.Path, err)
		}
	}

	ln, err := net.Listen("unix", opts.Path)
	if err != nil {
		return nil, fmt.Errorf("listening on control socket %s: %w", opts.Path, err)
	}
	// Go removes the socket file on Close only for listeners it created,
	// which is exactly this one; a live instance's socket is never touched.
	ln.(*net.UnixListener).SetUnlinkOnClose(true)

	// The socket drives a real charger; only the user running cpms may use
	// it. Windows has no file modes, and this is best effort there.
	if err := os.Chmod(opts.Path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("restricting control socket %s: %w", opts.Path, err)
	}

	return &Server{opts: opts, ln: ln, log: opts.Log}, nil
}

// CheckPath refuses a socket path the kernel cannot bind, with a message that
// says how to fix it rather than the kernel's "invalid argument".
func CheckPath(path string) error {
	if len(path) > MaxPathLen {
		return fmt.Errorf("control socket path %s is %d bytes, longer than the %d a Unix socket allows; "+
			"choose a shorter one with --socket", path, len(path), MaxPathLen)
	}
	return nil
}

// Path is the socket file.
func (s *Server) Path() string { return s.opts.Path }

// Attach supplies the services requests are served from. Call it before
// Serve.
func (s *Server) Attach(ctl *control.Service, c *core.Service) {
	s.opts.Control, s.opts.Core = ctl, c
}

// AttachOCPI supplies the OCPI registration. Call it before Serve.
func (s *Server) AttachOCPI(o OCPIRegistration) { s.opts.OCPI = o }

// AttachCDRs supplies the CDR sender, for the status report. Call it before
// Serve.
func (s *Server) AttachCDRs(c CDRHealth) { s.opts.CDRs = c }

// AttachFaults supplies the fault switch. Call it before Serve.
func (s *Server) AttachFaults(f FaultSwitch) { s.opts.Faults = f }

// AttachPush supplies the status push, for the status report. Call it before
// Serve.
func (s *Server) AttachPush(p PushHealth) { s.opts.Push = p }

// Serve answers requests until ctx is cancelled or Close is called. It
// returns immediately; the accept loop runs in the background.
func (s *Server) Serve(ctx context.Context) {
	ctx, s.cancel = context.WithCancel(ctx)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := s.ln.Accept()
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
					s.log.Warn("control socket accept failed", "error", err)
				}
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handle(ctx, conn)
			}()
		}
	}()

	go func() {
		<-ctx.Done()
		_ = s.ln.Close()
	}()
}

// Close stops accepting, waits for requests in flight, and removes the socket
// file.
func (s *Server) Close() {
	if s.cancel != nil {
		s.cancel()
	}
	_ = s.ln.Close()
	s.wg.Wait()
}

func (s *Server) handle(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetReadDeadline(time.Now().Add(requestReadTimeout))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		s.log.Debug("control socket read failed", "error", err)
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var req Request
	resp := Response{}
	if err := json.Unmarshal(line, &req); err != nil {
		resp.Error = &Error{Code: CodeUsage, Message: "malformed request: " + err.Error()}
	} else {
		resp = s.dispatch(ctx, req)
	}

	out, err := json.Marshal(resp)
	if err != nil {
		s.log.Error("encoding control socket response", "error", err)
		return
	}
	if _, err := conn.Write(append(out, '\n')); err != nil {
		s.log.Debug("control socket write failed", "error", err)
	}
}

// dispatchFault answers the fault switch operations.
func (s *Server) dispatchFault(req Request) Response {
	f := s.opts.Faults
	if f == nil {
		return fail(&Error{Code: CodeRefused, Message: "the fault switch is not available: OCPI is not running"})
	}
	var cleared int
	switch req.Op {
	case OpFaultArm:
		if req.Fault == nil {
			return fail(&Error{Code: CodeUsage, Message: "fault_arm needs a fault"})
		}
		mode, err := fault.ParseMode(req.Fault.Mode)
		if err != nil {
			return fail(&Error{Code: CodeUsage, Message: err.Error()})
		}
		module, err := fault.ParseModule(req.Fault.Module)
		if err != nil {
			return fail(&Error{Code: CodeUsage, Message: err.Error()})
		}
		if err := f.Arm(mode, module, req.Fault.Count); err != nil {
			return fail(&Error{Code: CodeUsage, Message: err.Error()})
		}
		s.log.Warn("the fault switch is armed: the next OCPI messages of a module will be faulty on purpose",
			"module", string(module), "fault", string(mode), "count", req.Fault.Count)
	case OpFaultClear:
		cleared = f.Clear()
		s.log.Warn("the fault switch was cleared", "messages_still_to_be_faulty", cleared)
	}
	return ok(FaultResult{Armed: BuildFaults(f.Status()), Cleared: cleared})
}

func (s *Server) dispatch(ctx context.Context, req Request) Response {
	if req.V != Version {
		return fail(&Error{Code: CodeUsage, Message: fmt.Sprintf(
			"protocol version %d is not supported (this cpms speaks %d); use matching cpms binaries", req.V, Version)})
	}
	// Shutdown stops new requests, not the command already on the wire: the
	// station may act on it, and abandoning it would leave cpms and the
	// station disagreeing. Commands are bounded by the call timeout.
	ctx = context.WithoutCancel(ctx)
	s.log.Debug("control request", "op", string(req.Op), "evse", req.EVSE)

	switch req.Op {
	case OpStatus:
		st, err := s.buildStatus(req.Charger)
		if err != nil {
			return fail(classify(err))
		}
		if s.opts.OCPI != nil {
			st.OCPI = BuildOCPIStatus(s.opts.OCPI.Registration())
			if st.OCPI.Registered && s.opts.Push != nil {
				st.OCPI.Push = BuildPushStatus(s.opts.Push.Status())
			}
		}
		if s.opts.CDRs != nil {
			st.OCPI.CDRs = BuildCDRStatus(s.opts.CDRs.Status())
		}
		if s.opts.Faults != nil {
			st.OCPI.Faults = BuildFaults(s.opts.Faults.Status())
		}
		return ok(st)

	case OpFaultArm, OpFaultClear, OpFaultStatus:
		return s.dispatchFault(req)

	case OpCDRList:
		all := s.opts.Core.CDRs()
		out := CDRListResult{CDRs: make([]CDRSummary, len(all))}
		for i, c := range all {
			out.CDRs[i] = BuildCDRSummary(c)
		}
		return ok(out)

	case OpCDRResend, OpCDRCredit:
		if req.CDRID == "" {
			return fail(&Error{Code: CodeUsage, Message: string(req.Op) + " needs a CDR id"})
		}
		var (
			c   core.CDR
			err error
		)
		if req.Op == OpCDRResend {
			c, err = s.opts.Core.ResendCDR(req.CDRID)
		} else {
			c, err = s.opts.Core.CreditCDR(req.CDRID)
		}
		if err != nil {
			return fail(classify(err))
		}
		return ok(CDRQueuedResult{CDR: BuildCDRSummary(c)})

	case OpOCPIUnregister:
		if s.opts.OCPI == nil {
			return fail(&Error{Code: CodeRefused, Message: "OCPI is not running"})
		}
		if s.opts.UnregisterTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, s.opts.UnregisterTimeout)
			defer cancel()
		}
		res, err := s.opts.OCPI.Unregister(ctx)
		switch {
		case credentials.ErrNotRegistered(err):
			return fail(&Error{Code: CodeRefused, Message: "not registered with an OCPI partner"})
		case errors.Is(err, context.DeadlineExceeded):
			// Nothing was changed: it ran out of time waiting for a
			// registration the partner started.
			return fail(&Error{Code: CodeRefused, Message: "a registration is in progress with the OCPI partner; nothing was changed, try again shortly"})
		case err != nil:
			return fail(&Error{Code: CodeInternal, Message: err.Error()})
		}
		return ok(UnregisterResult{Party: res.Party, NotifyError: res.NotifyError})

	case OpProbe:
		ch, err := control.ResolveCharger(s.opts.Config, req.Charger)
		if err != nil {
			return fail(classify(err))
		}
		report, err := s.opts.Control.Probe(ctx, ch.ID)
		if err != nil {
			return fail(classify(err))
		}
		return ok(BuildProbe(report, s.opts.Core.Snapshot(), ch.ID))

	case OpReserve:
		var expiresIn time.Duration
		if req.ExpiresIn != "" {
			d, err := time.ParseDuration(req.ExpiresIn)
			if err != nil || d <= 0 {
				return fail(&Error{Code: CodeUsage, Message: fmt.Sprintf("invalid expiry %q: want a positive duration such as 15m", req.ExpiresIn)})
			}
			expiresIn = d
		}
		r, err := s.opts.Control.Reserve(ctx, control.ReserveParams{
			EVSEUID: req.EVSE, IDTag: req.IDTag, ExpiresIn: expiresIn, Source: "cli",
		})
		if err != nil {
			return fail(classify(err))
		}
		return ok(ReserveResult{ReservationID: r.ID, EVSE: r.EVSEUID, IDTag: r.IDTag, ExpiresAt: r.ExpiresAt.UTC()})

	case OpConfigSet:
		if req.Key == "" {
			return fail(&Error{Code: CodeUsage, Message: "config_set needs a key"})
		}
		res, err := s.opts.Control.ChangeConfiguration(ctx, req.Charger, req.Key, req.Value)
		if err != nil {
			return fail(classify(err))
		}
		return ok(ConfigSetResult{Key: req.Key, Value: req.Value, Status: res.Raw})

	case OpCancel:
		return done(s.opts.Control.Cancel(ctx, req.EVSE))
	case OpStart:
		return done(s.opts.Control.Start(ctx, req.EVSE, req.IDTag))
	case OpStop:
		return done(s.opts.Control.Stop(ctx, req.EVSE, req.TransactionID))
	case OpUnlock:
		return done(s.opts.Control.Unlock(ctx, req.EVSE))
	case OpLimitSet, OpLimitClear, OpLimitShow, OpProfileSet:
		return s.dispatchProfile(ctx, req)

	default:
		return fail(&Error{Code: CodeUsage, Message: fmt.Sprintf("unknown operation %q", req.Op)})
	}
}

// buildStatus is the status of the charger named, or of every charger. One
// charger, however it was asked for, gives the single-charger shape.
func (s *Server) buildStatus(charger string) (Status, error) {
	snap := s.opts.Core.Snapshot()
	if charger != "" {
		ch, err := control.ResolveCharger(s.opts.Config, charger)
		if err != nil {
			return Status{}, err
		}
		return BuildStatus(snap, ch.ID), nil
	}
	if len(s.opts.Config.Chargers) == 1 {
		return BuildStatus(snap, s.opts.Config.Chargers[0].ID), nil
	}
	out := Status{Chargers: make([]ChargerStatus, 0, len(s.opts.Config.Chargers))}
	for _, ch := range s.opts.Config.Chargers {
		one := BuildStatus(snap, ch.ID)
		out.Chargers = append(out.Chargers, ChargerStatus{ChargePoint: one.ChargePoint, EVSEs: one.EVSEs})
	}
	return out, nil
}

func ok(result any) Response {
	data, err := json.Marshal(result)
	if err != nil {
		return fail(&Error{Code: CodeInternal, Message: "encoding result: " + err.Error()})
	}
	return Response{OK: true, Result: data}
}

func fail(e *Error) Response { return Response{Error: e} }

func done(err error) Response {
	if err != nil {
		return fail(classify(err))
	}
	return Response{OK: true}
}

// Classify is what the socket answers with for a failed command. The TUI
// runs the commands in-process and uses it to word its errors like the CLI.
func Classify(err error) *Error { return classify(err) }

// classify maps control's typed errors to the socket's closed set of codes.
// The CLI maps those codes to exit codes, so this table is where "what went
// wrong" becomes "what the script calling cpms sees".
func classify(err error) *Error {
	e := &Error{Code: CodeInternal, Message: err.Error()}
	var unconfirmed *control.UnconfirmedProfileError
	if errors.As(err, &unconfirmed) {
		e.ProfileID = unconfirmed.ID
	}

	var refused *control.RefusedError
	var callErr *ocpp.RPCError
	switch {
	case errors.As(err, &refused):
		e.Status = refused.Raw
		switch refused.Status {
		case ocpp.CommandOccupied:
			e.Code = CodeOccupied
		case ocpp.CommandFaulted, ocpp.CommandUnavailable:
			e.Code = CodeFaulted
		case ocpp.CommandNotSupported:
			// An unknown configuration key is a refusal like Rejected, not
			// a command the station lacks; Status says which.
			if refused.Op == control.OpConfigSet {
				e.Code = CodeRejected
			} else {
				e.Code = CodeUnlockFailed
			}
		case ocpp.CommandUnlockFailed, ocpp.CommandNotImplemented:
			e.Code = CodeUnlockFailed
		default:
			// Rejected, and any status the spec does not define.
			e.Code = CodeRejected
		}
	case errors.As(err, &callErr) &&
		(callErr.Code == ocpp.ErrNotImplemented || callErr.Code == ocpp.ErrNotSupported):
		// The station answered with a CALLERROR instead of a status: the same
		// "cannot do that" as a NotSupported status. There is no status to
		// report, so the CALLERROR code goes in its own field.
		e.Code = CodeUnlockFailed
		e.CallError = string(callErr.Code)
	case errors.Is(err, ocpp.ErrTimeout):
		e.Code = CodeTimeout
	case errors.Is(err, ocpp.ErrNotConnected):
		// Before ErrNotSent: a command released unsent by a closing
		// connection matches both, and "busy" would be the wrong thing to say.
		e.Code = CodeNotConnected
	case errors.Is(err, ocpp.ErrNotSent):
		e.Code = CodeBusy
	case errors.Is(err, core.ErrNoCDR):
		e.Code = CodeUsage
	case errors.Is(err, core.ErrCDRPending), errors.Is(err, core.ErrNotCreditable):
		e.Code = CodeRefused
	case errors.Is(err, control.ErrAlreadyReserved),
		errors.Is(err, control.ErrShuttingDown),
		errors.Is(err, control.ErrNoReservation),
		errors.Is(err, control.ErrNoActiveTransaction),
		errors.Is(err, control.ErrEVSEBusy),
		errors.Is(err, control.ErrTagNotAccepted):
		e.Code = CodeRefused
	case errors.Is(err, ocpp.ErrUnknownEVSE),
		errors.Is(err, control.ErrChargerRequired),
		errors.Is(err, control.ErrUnknownCharger),
		errors.Is(err, control.ErrChargerMismatch):
		e.Code = CodeUsage
	}
	return e
}

package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/wolffseb/cli-cpms/internal/simulator"
)

const simulateCommandHelp = `commands (one per line):
  tap <connector> [tag]    present a card: Authorize, then start if accepted
  start <connector> [tag]  start with the tag without Authorize (the CSMS decides in StartTransaction)
  stop <connector> [tag]   end the session, with the card that started it or another tag
  unplug <connector>       end the session as if the cable were pulled (EVDisconnected)
  help                     this text
the tag defaults to --tag; Ctrl-C stops the simulator`

// serveSimulateCommands reads one driver action per line from in and runs it
// on sim once it is online, printing what happened to out. It returns when in
// ends or ctx does;
// a line that fails is reported and does not stop the loop, so that a script
// can go on to the next one.
func serveSimulateCommands(ctx context.Context, sim *simulator.Simulator, in io.Reader, out io.Writer) {
	// A script piped in at start-up must not run ahead of the boot.
	if err := sim.WaitOnline(ctx); err != nil {
		return
	}
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fmt.Fprintln(out, runSimulateCommand(ctx, sim, strings.Fields(line)))
	}
}

// runSimulateCommand runs one command line and describes the outcome in one
// line.
func runSimulateCommand(ctx context.Context, sim *simulator.Simulator, f []string) string {
	verb := f[0]
	if verb == "help" {
		return simulateCommandHelp
	}
	if verb != "tap" && verb != "start" && verb != "stop" && verb != "unplug" {
		return fmt.Sprintf("error: unknown command %q\n%s", verb, simulateCommandHelp)
	}
	if verb == "unplug" && len(f) != 2 {
		return "error: unplug needs a connector number and takes no tag"
	}
	if len(f) < 2 || len(f) > 3 {
		return fmt.Sprintf("error: %s needs a connector number and an optional tag", verb)
	}
	connector, err := strconv.Atoi(f[1])
	if err != nil || connector < 1 {
		return fmt.Sprintf("error: %q is not a connector number", f[1])
	}
	tag := ""
	if len(f) == 3 {
		tag = f[2]
	}
	label := strings.Join(f, " ")

	switch verb {
	case "tap", "start":
		start := sim.Tap
		if verb == "start" {
			start = sim.StartWithTag
		}
		res, err := start(ctx, connector, tag)
		return label + ": " + describeStart(res, err)
	case "stop":
		res, err := sim.StopWithTag(ctx, connector, tag)
		return label + ": " + describeStop(res, err)
	default:
		res, err := sim.Unplug(ctx, connector)
		return label + ": " + describeStop(res, err)
	}
}

func describeStart(res simulator.StartResult, err error) string {
	var parts []string
	if res.AuthorizeStatus != "" {
		parts = append(parts, "authorize "+res.AuthorizeStatus)
	}
	switch {
	case res.Started && res.TransactionID != 0:
		parts = append(parts, fmt.Sprintf("started, transaction %d", res.TransactionID))
	case res.Started:
		parts = append(parts, "started, the CSMS has not numbered it yet (offline)")
	case res.Refusal == simulator.RefusedStart:
		parts = append(parts, fmt.Sprintf("refused: %s (%s)", res.Refusal, res.StartStatus))
	case res.Refusal != "":
		parts = append(parts, "refused: "+string(res.Refusal))
	}
	if err != nil {
		parts = append(parts, "error: "+err.Error())
	}
	return strings.Join(parts, ", ")
}

func describeStop(res simulator.StopResult, err error) string {
	var parts []string
	if res.AuthorizeStatus != "" {
		parts = append(parts, "authorize "+res.AuthorizeStatus)
	}
	switch {
	case res.Stopped && res.TransactionID > 0:
		parts = append(parts, fmt.Sprintf("stopped transaction %d (%s)", res.TransactionID, res.Reason))
	case res.Stopped:
		parts = append(parts, fmt.Sprintf("stopped (%s), the CSMS had not numbered it yet", res.Reason))
	case res.Refusal != "":
		parts = append(parts, "refused: "+string(res.Refusal))
	}
	if err != nil {
		parts = append(parts, "error: "+err.Error())
	}
	return strings.Join(parts, ", ")
}

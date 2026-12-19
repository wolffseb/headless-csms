package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
)

// newFaultCommand groups the fault switch: what makes the running cpms send a
// broken or a duplicate OCPI message, for testing a partner's receiver.
func newFaultCommand(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fault",
		Short: "Make cpms send a broken or duplicate OCPI message, for tests",
		Long: "The fault switch makes the running `cpms run` send the next messages of an OCPI\n" +
			"module broken or twice, so that a partner's receiver can be tested for what it does\n" +
			"with them. It is off: nothing is armed at start, nothing is saved, and a restart\n" +
			"disarms it. Every faulty message is logged at WARN, and `cpms status` shows what is\n" +
			"armed. See docs/guides/ocpi-fault-switch.md.",
		Args: cobra.NoArgs,
	}

	var (
		module string
		count  int
	)
	arm := &cobra.Command{
		Use:   "arm <broken|duplicate> --module <sessions|cdrs|locations> [--count N]",
		Short: "Arm the next N messages of a module to be broken or sent twice",
		Long: "Arms the fault for the next N (default 1) messages of the module: the PUT or PATCH\n" +
			"of a Session (sessions), the POST of a CDR (cdrs), or the PATCH of an EVSE status\n" +
			"(locations).\n\n" +
			"  duplicate  the message goes out, and then once more, unchanged, right after.\n" +
			"  broken     a corrupted copy goes out first, then the real message follows, unchanged.\n\n" +
			"The corruption is one violation per module: sessions, the required field\n" +
			"last_updated is removed; cdrs, total_energy is a string; locations, status is\n" +
			"NOT_A_STATUS. The object cpms keeps is not touched, and the real message is never\n" +
			"replaced, so nothing is lost and nothing is repaired: the sender only sees the\n" +
			"answer to the real message. A module has one fault at a time; arming it again\n" +
			"replaces the first.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if module == "" {
				return fmt.Errorf("--module is required: one of sessions, cdrs, locations")
			}
			_, err := callFault(cmd, opts, socket.Request{Op: socket.OpFaultArm,
				Fault: &socket.FaultRequest{Mode: args[0], Module: module, Count: count}})
			if err != nil {
				return err
			}
			mode, _ := fault.ParseMode(args[0])
			mod, _ := fault.ParseModule(module)
			fmt.Fprintf(cmd.OutOrStdout(), "armed: the next %s of %s will go out %s\n",
				plural(count, "message"), module, faultMeans(mode, mod))
			fmt.Fprintln(cmd.OutOrStdout(), "it stays armed until the count is used up or `cpms fault clear`; a restart of cpms disarms it")
			return nil
		},
	}
	arm.Flags().StringVar(&module, "module", "", "the OCPI module: sessions, cdrs or locations (required)")
	arm.Flags().IntVar(&count, "count", 1, fmt.Sprintf("how many messages, 1 to %d", fault.MaxCount))

	var statusJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "Show what the fault switch has armed",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := callFault(cmd, opts, socket.Request{Op: socket.OpFaultStatus})
			if err != nil {
				return err
			}
			var out socket.FaultResult
			if err := json.Unmarshal(res, &out); err != nil {
				return err
			}
			if statusJSON {
				if out.Armed == nil {
					out.Armed = []socket.FaultArmed{}
				}
				b, err := json.MarshalIndent(out, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(b))
				return nil
			}
			printFaults(cmd, out.Armed)
			return nil
		},
	}
	status.Flags().BoolVar(&statusJSON, "json", false, "print what is armed as JSON")

	clear := &cobra.Command{
		Use:   "clear",
		Short: "Disarm the fault switch",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := callFault(cmd, opts, socket.Request{Op: socket.OpFaultClear})
			if err != nil {
				return err
			}
			var out socket.FaultResult
			if err := json.Unmarshal(res, &out); err != nil {
				return err
			}
			if out.Cleared == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "nothing was armed")
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "disarmed; %s that were to be faulty will go out as they are\n", plural(out.Cleared, "message"))
			return nil
		},
	}

	cmd.AddCommand(arm, status, clear)
	return cmd
}

// callFault sends a fault request to cpms run. These commands address no EVSE
// or station.
func callFault(cmd *cobra.Command, opts *options, req socket.Request) (json.RawMessage, error) {
	env, err := newStationEnvFor(cmd, opts, true)
	if err != nil {
		return nil, err
	}
	return env.call(cmd, req)
}

// faultMeans says what a fault does to a message, for the operator.
func faultMeans(mode fault.Mode, module fault.Module) string {
	switch mode {
	case fault.Duplicate:
		return "twice, the second time unchanged"
	default:
		return "broken (" + fault.Violation(module) + "), each followed by the real message"
	}
}

func printFaults(cmd *cobra.Command, armed []socket.FaultArmed) {
	if len(armed) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "nothing is armed")
		return
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "MODULE\tFAULT\tREMAINING\tSENT")
	for _, a := range armed {
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\n", a.Module, a.Mode, a.Remaining, a.Sent)
	}
	_ = w.Flush()
}

// faultLine is the fault switch in one line for status, or "" when nothing is
// armed.
func faultLine(armed []socket.FaultArmed) string {
	if len(armed) == 0 {
		return ""
	}
	parts := make([]string, len(armed))
	for i, a := range armed {
		parts[i] = fmt.Sprintf("%s %s (%d left)", a.Module, a.Mode, a.Remaining)
	}
	return "FAULT SWITCH ARMED  the next messages go out faulty on purpose: " + strings.Join(parts, ", ") +
		" (`cpms fault clear` disarms)"
}

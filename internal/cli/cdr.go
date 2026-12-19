package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
)

// newCDRCommand groups what the operator does to the OCPI CDRs: look at them,
// send one again, credit one.
func newCDRCommand(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cdr",
		Short: "List, resend and credit OCPI CDRs",
		Long: "A CDR is the bill of a finished session. cpms seals one when a session ends and\n" +
			"sends it to the partner until the partner accepts it; these commands work on\n" +
			"the CDRs the running `cpms run` holds. See docs/guides/ocpi-cdrs.md.",
		Args: cobra.NoArgs,
	}

	var listJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List the CDRs and whether the partner has them",
		Long: "Lists the CDRs, oldest first: pending (cpms is still sending it, or waiting for a\n" +
			"partner), accepted (with the URL the partner gave it), or rejected (the partner\n" +
			"refused it, cpms stopped; `cpms cdr resend` tries again).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := callCDR(cmd, opts, socket.Request{Op: socket.OpCDRList})
			if err != nil {
				return err
			}
			var out socket.CDRListResult
			if err := json.Unmarshal(res, &out); err != nil {
				return err
			}
			if listJSON {
				b, err := json.MarshalIndent(out, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(b))
				return nil
			}
			printCDRs(cmd, out.CDRs)
			return nil
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "print the CDRs as JSON")

	resend := &cobra.Command{
		Use:   "resend <cdr-id>",
		Short: "POST a CDR to the partner again, unchanged",
		Long: "Queues the stored CDR to be POSTed to the partner again, with the same id and the\n" +
			"same content. The partner will see that id a second time: this is for testing\n" +
			"how a partner copes with a duplicate, not for correcting a bill (a CDR cannot be\n" +
			"changed; use `cpms cdr credit` and send a new one). It returns once the CDR is\n" +
			"queued; `cpms cdr list` shows the outcome. A CDR that is still being sent is\n" +
			"refused: it is already on its way.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := callCDR(cmd, opts, socket.Request{Op: socket.OpCDRResend, CDRID: args[0]})
			if err != nil {
				return err
			}
			var out socket.CDRQueuedResult
			if err := json.Unmarshal(res, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "CDR %s queued to be sent again; the partner will see this id a second time\n", out.CDR.ID)
			return nil
		},
	}

	credit := &cobra.Command{
		Use:   "credit <cdr-id>",
		Short: "Send a credit CDR for a CDR the partner has accepted",
		Long: "Makes the credit CDR of an accepted CDR and queues it to be sent: a new id (the\n" +
			"original's with -C), credit true, credit_reference_id the original's id, and\n" +
			"total_cost with the original's amounts negated. Every other field is the\n" +
			"original's. A CDR can be credited once, and only a CDR the partner accepted.\n" +
			"It returns once the credit CDR is queued; `cpms cdr list` shows the outcome.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := callCDR(cmd, opts, socket.Request{Op: socket.OpCDRCredit, CDRID: args[0]})
			if err != nil {
				return err
			}
			var out socket.CDRQueuedResult
			if err := json.Unmarshal(res, &out); err != nil {
				return err
			}
			c := out.CDR
			fmt.Fprintf(cmd.OutOrStdout(), "credit CDR %s for %s queued to be sent (total_cost %s %s)\n",
				c.ID, c.CreditReferenceID, c.TotalCost.Total, c.Currency)
			return nil
		},
	}

	cmd.AddCommand(list, resend, credit)
	return cmd
}

// callCDR sends a CDR request to cpms run. These commands address no EVSE or
// station.
func callCDR(cmd *cobra.Command, opts *options, req socket.Request) (json.RawMessage, error) {
	env, err := newStationEnvFor(cmd, opts, true)
	if err != nil {
		return nil, err
	}
	return env.call(cmd, req)
}

// printCDRs renders the CDRs as a table: one row each, with the total as the
// partner will bill it and what became of the sending.
func printCDRs(cmd *cobra.Command, cdrs []socket.CDRSummary) {
	if len(cdrs) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "no CDRs")
		return
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "CDR\tSESSION\tSTATE\tKWH\tTOTAL\tSENT")
	for _, c := range cdrs {
		id := c.ID
		if c.Credit {
			id += " (credits " + c.CreditReferenceID + ")"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s %s\t%s\n",
			id, c.SessionID, c.State, c.TotalEnergy, c.TotalCost.Total, c.Currency, cdrSentCell(c))
	}
	_ = w.Flush()
}

// cdrSentCell says how the sending stands: where the partner keeps an accepted
// CDR, why a pending one is still pending, why a rejected one was refused, and
// whether the partner may hold a CDR it has not confirmed.
func cdrSentCell(c socket.CDRSummary) string {
	var parts []string
	switch c.State {
	case "accepted":
		if c.Location != "" {
			parts = append(parts, c.Location)
		} else {
			parts = append(parts, "accepted (no Location given)")
		}
	case "rejected":
		parts = append(parts, "refused: "+truncate(c.LastError, 80))
	default:
		switch {
		case c.Attempts == 0:
			parts = append(parts, "not sent yet")
		case c.LastError != "":
			parts = append(parts, fmt.Sprintf("attempt %d failed: %s", c.Attempts, truncate(c.LastError, 60)))
		default:
			parts = append(parts, fmt.Sprintf("attempt %d on the wire", c.Attempts))
		}
	}
	if c.Unconfirmed && c.State != "accepted" {
		parts = append(parts, "the partner may already hold it")
	}
	return strings.Join(parts, "; ")
}

// cdrLine is the CDR sender in one line for status, or "" when there is
// nothing to say.
func cdrLine(c *socket.CDRStatus) string {
	if c == nil || (c.Pending == 0 && c.Rejected == 0 && c.LastSuccess == nil && c.LastError == "") {
		return ""
	}
	var parts []string
	if c.Pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", c.Pending))
	}
	if c.Rejected > 0 {
		parts = append(parts, fmt.Sprintf("%d refused by the partner (see `cpms cdr list`)", c.Rejected))
	}
	failing := c.LastErrorAt != nil && (c.LastSuccess == nil || c.LastErrorAt.After(*c.LastSuccess))
	switch {
	case failing:
		parts = append(parts, "last attempt failed "+localTime(*c.LastErrorAt)+": "+truncate(c.LastError, 60))
	case c.LastSuccess != nil:
		parts = append(parts, "last accepted "+localTime(*c.LastSuccess))
	}
	if len(parts) == 0 {
		return ""
	}
	return "CDRs  " + strings.Join(parts, ", ")
}

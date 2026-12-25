package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aideploy"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
)

var adoptionNow = time.Now

func addAdoptionCommands(group *cobra.Command) {
	adopt := &cobra.Command{Use: "adopt <decision-id>", Short: "Compare a decision with the configured gateways and clients", Long: `Read gateway management data with GET and inspect local agent settings.
Without --send only configuration is compared and no model request is sent.
A match records a dated receipt. An observation records any result without
adopting it.

With --send, dot also asks each bound combo and each expected route once when
everything else matches, and checks which model answered. Requests can cost
money, and one is sent to each fallback too. The deployment file needs
requests and served entries.`, Example: "dot ai eval adopt coding-v1 --deployment deployment.json --dry-run\n  dot ai eval adopt coding-v1 --deployment deployment.json --send", Args: cobra.ExactArgs(1), RunE: runAdopt}
	adopt.Flags().String("deployment", "", "deployment JSON file (required)")
	adopt.Flags().Bool("observe", false, "record an observation even for a historical decision or a mismatch")
	adopt.Flags().Bool("dry-run", false, "compare without writing a receipt")
	adopt.Flags().Bool("send", false, "send one model request per bound combo and expected route. Requests can cost money")
	adopt.Flags().Bool("json", false, "emit a dot.ai.adoption/v1 report")
	list := &cobra.Command{Use: "adoptions [decision-id]", Short: "List dated adoption and observation receipts offline", Args: cobra.MaximumNArgs(1), RunE: runAdoptions, Example: "dot ai eval adoptions coding-v1"}
	list.Flags().Bool("json", false, "emit a dot.ai.adoptions/v1 report")
	group.AddCommand(adopt, list)
}

var errAdoptionOutput = errors.New("cannot write adoption report. Check the output destination and use adoptions to check saved receipts")

func runAdopt(cmd *cobra.Command, args []string) error {
	opts, getenv := aiModelOptions(cmd)
	settings, err := gatewaySettingsForCmd(cmd)
	if err != nil {
		return err
	}
	store := aideploy.Store{Home: opts.Home, Getenv: getenv, Gateways: settings, Manager: aigateway.New(opts.Home, runtime.GOOS, opts.ExplicitHome), Now: adoptionNow}
	file, _ := cmd.Flags().GetString("deployment")
	observe, _ := cmd.Flags().GetBool("observe")
	dry, _ := cmd.Flags().GetBool("dry-run")
	send, _ := cmd.Flags().GetBool("send")
	r, err := store.Adopt(cmd.Context(), args[0], file, aideploy.Options{Observe: observe, DryRun: dry, Send: send, Announce: func(names []string) {
		// On stderr, so that the report on stdout stays one document.
		fmt.Fprintf(cmd.ErrOrStderr(), "Sending %d model requests:\n", len(names))
		for _, name := range names {
			fmt.Fprintln(cmd.ErrOrStderr(), " ", evalCell(name))
		}
	}})
	var text strings.Builder
	if dry {
		text.WriteString("Dry run. No receipt was written.\n")
	}
	fmt.Fprintln(&text, r.Outcome)
	if r.Reason != "" {
		fmt.Fprintln(&text, evalCell(r.Reason))
	}
	if r.Receipt != nil {
		printReceipt(&text, *r.Receipt)
	}
	for _, task := range r.Unbound {
		fmt.Fprintln(&text, "Unbound", evalCell(task))
	}
	for _, item := range r.Unmanaged {
		fmt.Fprintln(&text, "Unmanaged", evalCell(item))
	}
	for _, detail := range r.Details {
		fmt.Fprintln(&text, evalCell(detail))
	}
	if writeAdoption(cmd, r, &text) != nil {
		return errAdoptionOutput
	}
	if r.Outcome == "not-adopted" {
		if r.Receipt.Requests == "sent" && r.Receipt.Result == "unknown" {
			return errors.New("the served models could not be confirmed. Review the served checks and retry")
		}
		if r.Receipt.Requests == "sent" {
			return errors.New("the served models did not match. Review the served checks and retry")
		}
		return errors.New("configuration did not match. Review the checks and retry")
	}
	return err
}

func runAdoptions(cmd *cobra.Command, args []string) error {
	id := ""
	if len(args) > 0 {
		id = args[0]
	}
	rows, err := (aideploy.Store{Home: homeFromCmd(cmd)}).Adoptions(id)
	if err != nil {
		return err
	}
	var text strings.Builder
	for _, r := range rows {
		printReceipt(&text, r)
	}
	return writeAdoption(cmd, map[string]any{"schema": "dot.ai.adoptions/v1", "receipts": rows}, &text)
}

func writeAdoption(cmd *cobra.Command, report any, text *strings.Builder) error {
	if j, _ := cmd.Flags().GetBool("json"); j {
		if json.NewEncoder(cmd.OutOrStdout()).Encode(report) != nil {
			return errAdoptionOutput
		}
		return nil
	}
	text.WriteString("Each receipt describes its observation interval. It says nothing about the current state.\n")
	if _, err := io.WriteString(cmd.OutOrStdout(), text.String()); err != nil {
		return errAdoptionOutput
	}
	return nil
}

func printReceipt(b *strings.Builder, r aideploy.Receipt) {
	fmt.Fprintf(b, "%s %s %s (scope %s) %s\n", r.Kind, r.ID, r.Decision, r.Scope, r.Result)
	compared := "Configuration only."
	if r.Requests == "sent" {
		compared = "Configuration and served models."
	}
	fmt.Fprintf(b, "%s to %s UTC. %s Requests: %s\n", r.Started, r.Finished, compared, r.Requests)
	for _, c := range r.Checks {
		for _, v := range []string{c.Task, c.Gateway, c.Type, c.Name, c.Status, c.Code} {
			if v != "" {
				fmt.Fprint(b, " ", evalCell(v))
			}
		}
		if c.Type == "combo-targets" {
			fmt.Fprintf(b, " expected [%s] actual [%s]", modelCell(strings.Join(c.Expected, ", ")), modelCell(strings.Join(c.Actual, ", ")))
		}
		b.WriteByte('\n')
	}
}

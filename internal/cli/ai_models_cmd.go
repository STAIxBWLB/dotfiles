package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func newAIModelsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "models",
		Short: "Compare configured models with the last observed backends",
		Long: `Show configured model IDs, labels and the most recent observations for
Qwen, pi, jcode and OpenCode. By default this command reads local files only.

--probe sends one chat completion with max_tokens set to 1 for each distinct
endpoint, model and key. This can incur charges. Successful observations and
the last 50 changes are kept locally. --dry-run skips probes and writes.`,
		Args: cobra.NoArgs,
		RunE: runAIModels,
	}
	cmd.Flags().Bool("probe", false, "send a potentially billable request to each configured route")
	cmd.Flags().Duration("timeout", aimodels.DefaultTimeout, "time limit per probe")
	cmd.Flags().Bool("history", false, "include the last 50 recorded changes")
	cmd.Flags().Bool("json", false, "emit a dot.ai.models/v1 JSON report")
	return cmd
}

func runAIModels(cmd *cobra.Command, _ []string) error {
	flags := cmd.Flags()
	timeout, _ := flags.GetDuration("timeout")
	if timeout <= 0 {
		return fmt.Errorf("invalid probe duration. Set --timeout to a positive duration such as 20s")
	}
	probe, _ := flags.GetBool("probe")
	dry, _ := flags.GetBool("dry-run")
	history, _ := flags.GetBool("history")
	asJSON, _ := flags.GetBool("json")
	home := homeFromCmd(cmd)
	explicit := homeOverrideFrom(cmd) != ""
	getenv := os.Getenv
	if explicit {
		// Pinned homes ignore the caller's OpenCode and XDG directories.
		getenv = func(string) string { return "" }
	}
	targets, warnings := aimodels.Discover(home, getenv)
	p := printerFrom(cmd)
	for _, warning := range warnings {
		p.Warn("%v. Check the agent config file and retry", warning)
	}
	report, err := aimodels.Inspect(cmd.Context(), targets, aimodels.Options{
		Home: home, Probe: probe && !dry, Timeout: timeout, History: history,
		LocationFile: filepath.Join(config.ConfigHome(home, explicit), "dotfiles", "ai-locations.yaml"),
	})
	if err != nil {
		return err
	}
	if report.Warning != "" {
		p.Warn("%s", report.Warning)
	}
	if asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	}
	printAIModels(p, report, history)
	return nil
}

// Gateway and config fields must not add rows or terminal escape sequences.
func modelCell(value string) string {
	if value == "" {
		return "-"
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
}

func printAIModels(p *Printer, report aimodels.Report, history bool) {
	if len(report.Agents) == 0 {
		p.Line("No configured models found for Qwen, pi, jcode or OpenCode.")
	} else {
		table := tabwriter.NewWriter(p.Out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "AGENT\tCONFIGURED\tRESOLVED\tLOCATION\tSTATUS")
		for _, a := range report.Agents {
			status := a.Status
			if a.HTTPStatus != 0 {
				status += fmt.Sprintf(" (HTTP %d)", a.HTTPStatus)
			}
			if a.LabelMismatch && status != "label-mismatch" {
				status += ", label-mismatch"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", a.Agent, modelCell(a.ConfiguredModel), modelCell(a.ResolvedModel), modelCell(a.Location), status)
		}
		_ = table.Flush()
		for _, a := range report.Agents {
			p.Line("  %s  %s  label %s", a.Agent, modelCell(a.Endpoint), modelCell(a.Label))
			if !a.ObservedAt.IsZero() {
				p.Line("    Last observed %s (%s ago) at %s", a.ObservedAt.Format(time.RFC3339), time.Duration(a.AgeSeconds)*time.Second, modelCell(a.ObservedEndpoint))
				p.Line("    Provider %s  gateway model %s", modelCell(a.Provider), modelCell(a.GatewayModel))
			}
			switch a.Status {
			case "auth-missing":
				p.NextNested("Check the configured key or its named environment variable and file.")
			case "auth-rejected":
				p.NextNested("Check that the configured key can access this endpoint.")
			case "model-unknown":
				p.NextNested("Check which model IDs the configured endpoint serves.")
			case "unreachable":
				p.NextNested("Check the endpoint and connectivity, then retry with --probe or increase --timeout.")
			}
		}
	}
	for _, change := range report.Changes {
		p.Line("  %s %s was %s, now %s", change.Agent, change.Field, modelCell(change.Was), modelCell(change.Now))
	}
	if history {
		p.Section("Recorded changes")
		if len(report.History) == 0 {
			p.Line("  No changes recorded.")
		}
		for _, change := range report.History {
			p.Line("  %s  %s %s was %s, now %s", change.At.Format(time.RFC3339), modelCell(change.Agent), modelCell(change.Field), modelCell(change.Was), modelCell(change.Now))
		}
	}
}

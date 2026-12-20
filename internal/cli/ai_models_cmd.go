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
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

func newAIModelsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "models",
		Short: "Compare configured models with the last observed backends",
		Long: `Show configured model IDs, labels and the most recent observations for
Qwen, pi, jcode and OpenCode. By default this command reads local files only.

To label a location, add a provider ID, resolved model ID or configured
server (for example https://llm.example) under locations in
~/.config/dotfiles/ai-locations.yaml. The first matching key in that order wins.

--probe sends one chat completion with max_tokens set to 1 for each distinct
endpoint, model, key and header set. This can incur charges. The request
carries the provider headers OpenCode's config sets (options.headers), and a
pi key written as !command is read by running that command, only with --probe
and never with --dry-run. Header values, the command and its output are never
printed or saved. Successful observations and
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
		// Pinned homes ignore the caller's agent and XDG directories.
		getenv = func(string) string { return "" }
	}
	targets, warnings := aimodels.Discover(home, getenv)
	p := printerFrom(cmd)
	for _, warning := range warnings {
		p.Warn("%s. Check the agent config file and retry", modelCell(warning.Error()))
	}
	report, err := aimodels.Inspect(cmd.Context(), targets, aimodels.Options{
		Home: home, ExplicitHome: explicit, Probe: probe && !dry, Timeout: timeout, History: history,
		LocationFile: filepath.Join(config.ConfigHome(home, explicit), "dotfiles", "ai-locations.yaml"),
	})
	if err != nil {
		return err
	}
	if report.Warning != "" {
		p.Warn("%s", modelCell(report.Warning))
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
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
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
		fmt.Fprintln(table, "AGENT\tCONFIGURED\tRESOLVED\tSERVER\tLOCATION\tSTATUS")
		for _, a := range report.Agents {
			status := a.Status
			if a.HTTPStatus != 0 {
				status += fmt.Sprintf(" (HTTP %d)", a.HTTPStatus)
			}
			if a.LabelMismatch && status != "label-mismatch" {
				status += ", label-mismatch"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", modelCell(a.Agent), modelCell(a.ConfiguredModel),
				modelCell(a.ResolvedModel), modelCell(a.Endpoint), modelCell(a.Location), modelCell(status))
		}
		_ = table.Flush()
		started := false
		for _, a := range report.Agents {
			name := modelCell(a.Agent)
			for _, line := range modelDetails(a) {
				if !started {
					p.Blank()
					started = true
				}
				p.Line("%-8s  %s", name, line)
				name = ""
			}
		}
	}
	if len(report.Changes) > 0 {
		p.Section("Changes since the last probe")
		for _, change := range report.Changes {
			p.Line("  %s", modelChangeText(change))
		}
	}
	if history {
		p.Section("Recorded changes")
		if len(report.History) == 0 {
			p.Line("  No changes recorded.")
		}
		for _, change := range report.History {
			p.Line("  %s  %s", change.At.Format(time.RFC3339), modelChangeText(change))
		}
	}
	if report.MissingLocationFile != "" {
		p.Next("Create %s to label server locations.", modelCell(report.MissingLocationFile))
	}
}

func modelAge(seconds int64) string {
	if seconds < 60 {
		return "just now"
	}
	d := time.Duration(seconds) * time.Second
	unit := time.Minute
	switch {
	case d >= 24*time.Hour:
		unit = 24 * time.Hour
	case d >= time.Hour:
		unit = time.Hour
	}
	return humanDuration(d.Round(unit)) + " ago"
}

func modelDetails(a aimodels.Agent) []string {
	var lines []string
	if a.Label != "" {
		label := fmt.Sprintf("label %q", modelCell(a.Label))
		if a.LabelMismatch {
			label += " does not name " + modelCell(a.ResolvedModel)
		}
		lines = append(lines, label)
	}
	if !a.ObservedAt.IsZero() {
		lines = append(lines, fmt.Sprintf("observed %s, %s", a.ObservedAt.Local().Format("2006-01-02 15:04 MST"), modelAge(a.AgeSeconds)))
	}
	if a.ObservedEndpoint != "" && a.ObservedEndpoint != a.Endpoint {
		lines = append(lines, "observed server "+modelCell(a.ObservedEndpoint))
	}
	if a.GatewayModel != "" && a.GatewayModel != a.ResolvedModel {
		lines = append(lines, "gateway model "+modelCell(a.GatewayModel))
	}
	var hint string
	switch a.Status {
	case "key-command":
		hint = "pi reads this key by running a command, which dot runs only with --probe."
	case "auth-missing":
		hint = a.KeyHint
	case "auth-rejected":
		hint = "Check that the configured key can access this endpoint."
	case "model-unknown":
		hint = "Check which model IDs the configured endpoint serves."
	case "unreachable":
		hint = "Check the endpoint and connectivity, then retry with --probe or increase --timeout."
	}
	if hint != "" {
		lines = append(lines, ui.RenderMarker(ui.MarkNext)+" "+modelCell(hint))
	}
	return lines
}

func modelChangeText(change aimodels.Change) string {
	agent := modelCell(change.Agent)
	if change.Field == "provider" {
		return agent + "  gateway provider changed"
	}
	return fmt.Sprintf("%s  %s was %s, now %s", agent, modelCell(change.Field), modelCell(change.Was), modelCell(change.Now))
}

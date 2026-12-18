package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aischedule"
	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// updateTools is the fixed phase order of `dot ai update`.
var updateTools = []string{"claude", "codex", "kimi", "qwen", "grok", "opencode", "gencode", "pi", "antigravity"}

func newAIUpdateCmd() *cobra.Command {
	c := &cobra.Command{Use: "update", Short: "Update explicitly selected agent CLIs", Long: `Update only the saved selection from the nine-agent allowlist. Without
--tool it also syncs the selected shared skills through askill; --tool skips
that.

Run 'dot ai setup' first. Native providers retain installation ownership.
Updates take the host-wide maintenance slot one at a time and are not deferred
for host load, except a Homebrew formula upgrade: it can build from source, so
it defers on a busy host. The unattended weekly pass keeps the full host-load
gate. Unavailable metadata, unsupported adapters, a busy maintenance slot,
authentication and trust remain explicitly pending; no blanket plugin,
marketplace, or skill update runs.`, Args: cobra.NoArgs, RunE: runAIUpdate}
	c.Flags().Bool("check", false, "inspect installed and available versions without mutation")
	c.Flags().StringSlice("tool", nil, "limit to saved selections ("+strings.Join(updateTools, ",")+")")
	c.Flags().Bool("json", false, "emit machine-readable JSON")
	c.Flags().Bool("scheduled", false, "run due weekly maintenance under the full host-load gate")
	_ = c.Flags().MarkHidden("scheduled")
	c.AddCommand(newAIUpdateScheduleCmd())
	return c
}
func runAIUpdate(cmd *cobra.Command, _ []string) error {
	// The named IDs are checked first, so a retired or unknown one is refused
	// with its reason even where no selection was saved yet.
	ids, err := resolveUpdateTools(cmd)
	if err != nil {
		return err
	}
	selectedConfig, err := effectiveToolingForCmd(cmd)
	if err != nil {
		return err
	}
	if selectedConfig == nil {
		return fmt.Errorf("AI tooling is not configured; run 'dot ai setup' to choose agents and shared skills")
	}
	selection := *selectedConfig
	if cmd.Flags().Changed("tool") {
		allowed := append(append([]string{}, selection.Agents...), selection.Tools...)
		for _, id := range ids {
			if !containsString(allowed, id) {
				return fmt.Errorf("%s is not selected; select it with dot ai setup first", id)
			}
		}

	}
	check, _ := cmd.Flags().GetBool("check")
	dry, _ := cmd.Flags().GetBool("dry-run")
	scheduled, _ := cmd.Flags().GetBool("scheduled")
	if scheduled && (check || dry) {
		scheduled = false
	}
	home := homeFromCmd(cmd)
	if scheduled {
		if !selection.Updates.Enabled {
			return fmt.Errorf("scheduled AI updates are disabled")
		}
		due, err := aischedule.BeginScheduled(home, time.Now())
		if err != nil {
			return err
		}
		if !due {
			return printJSON(cmd, map[string]string{"status": "not-due"})
		}
	}
	explicit := homeOverrideFrom(cmd)
	engine := aitooling.New(aitooling.Options{HomeDir: home, ExplicitHome: explicit != "", DryRun: dry, Scheduled: scheduled, Out: cmd.ErrOrStderr(), Only: func() []string {
		if cmd.Flags().Changed("tool") {
			return ids
		}
		return nil
	}()})
	operation := aitooling.Update
	if check {
		operation = aitooling.Inspect
	}
	report, runErr := engine.Run(cmd.Context(), selection, operation)
	if scheduled {
		if err := aischedule.FinishScheduled(home, time.Now(), runErr == nil && report.Deferred == 0); err != nil && runErr == nil {
			runErr = err
		}
	}
	if !check && !dry {
		auditAIEventBestEffort(cmd, "ai.update", map[string]any{"operation": operation, "failed": report.Failed, "deferred": report.Deferred, "items": report.Items})
	}
	asJSON, _ := cmd.Flags().GetBool("json")
	if asJSON {
		if err := printJSON(cmd, report); err != nil {
			return err
		}
	} else {
		p := printerFrom(cmd)
		p.Header("Selected AI Tooling")
		for _, item := range report.Items {
			p.KV(item.ID, item.Status+" "+item.Installed+" "+item.Detail)
		}
		if report.Deferred > 0 {
			p.Warn("%d operation(s) deferred or awaiting activation", report.Deferred)
		}
	}
	return runErr
}

func resolveUpdateTools(cmd *cobra.Command) ([]string, error) {
	if !cmd.Flags().Changed("tool") {
		return updateTools, nil
	}
	requested, _ := cmd.Flags().GetStringSlice("tool")
	var out []string
	for _, raw := range requested {
		for _, part := range strings.Split(raw, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if reason := config.RetiredTool(id); reason != "" {
				return nil, usageError(cmd, fmt.Errorf("add-on %q was retired: %s", id, reason))
			}
			if !containsString(updateTools, id) {
				return nil, usageError(cmd, fmt.Errorf("unknown tool %q (valid: %s)", id, strings.Join(updateTools, ", ")))
			}
			if !containsString(out, id) {
				out = append(out, id)
			}
		}
	}
	if len(out) == 0 {
		return nil, usageError(cmd, fmt.Errorf("--tool resolved to no tools (valid: %s)", strings.Join(updateTools, ", ")))
	}
	// Keep the fixed phase order regardless of flag order.
	ordered := make([]string, 0, len(out))
	for _, id := range updateTools {
		if containsString(out, id) {
			ordered = append(ordered, id)
		}
	}
	return ordered, nil
}

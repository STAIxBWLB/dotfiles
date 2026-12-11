package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

func newAIHooksCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "hooks",
		Short: "Manage dot-owned Claude Code hooks",
	}
	c.AddCommand(newAIHooksStatusCmd())
	c.AddCommand(newAIHooksApplyCmd())
	c.AddCommand(newAIHooksTestCmd())
	return c
}

func newAIHooksStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "status",
		Short:   "Show Claude Code hook drift and local files",
		Example: "  dot ai hooks status",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mgr, err := newClaudeHooksManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			status, err := mgr.Status()
			if err != nil {
				return err
			}
			p := printerFrom(cmd)
			p.Header("Claude Hooks")
			printClaudeHooksStatus(p, status, mgr.SourceRoot())
			return nil
		},
	}
}

func newAIHooksTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "test",
		Short:   "Run private Claude hook sources against sample input",
		Example: "  dot ai hooks test",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mgr, err := newClaudeHooksManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			checks, err := mgr.Test()
			if err != nil {
				return err
			}
			p := printerFrom(cmd)
			p.Header("Claude Hooks Test")
			if len(checks) == 0 {
				p.Bullet(ui.StyleHint.Render(ui.MarkAbsent), "no hook sources found in "+mgr.SourceRoot())
				return nil
			}
			failed := 0
			for _, check := range checks {
				if check.Skipped {
					p.Bullet(ui.StyleHint.Render(ui.MarkPending), fmt.Sprintf("%-12s would run", check.Name))
					continue
				}
				if check.Problem == "" {
					p.Bullet(ui.StyleSuccess.Render(ui.MarkPresent), fmt.Sprintf("%-12s pass", check.Name))
					continue
				}
				failed++
				p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), fmt.Sprintf("%-12s fail: %s", check.Name, check.Problem))
			}
			if failed > 0 {
				return fmt.Errorf("%d Claude hook test(s) failed", failed)
			}
			if checks[0].Skipped {
				return nil
			}
			p.Success("all %d hook tests passed", len(checks))
			return nil
		},
	}
}

func newAIHooksApplyCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "apply",
		Short:   "Apply dot-owned Claude Code hooks",
		Example: "  dot ai hooks apply\n  dot ai hooks apply --force",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			force, _ := cmd.Flags().GetBool("force")
			mgr, err := newClaudeHooksManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			result, err := mgr.Apply(force)
			if err != nil {
				return err
			}
			auditAIEventBestEffort(cmd, "ai.hooks.apply", claudeHooksApplyPayload(result, force))
			p := printerFrom(cmd)
			p.Header("Claude Hooks Apply")
			printClaudeHooksApplyResult(p, result)
			return nil
		},
	}
	c.Flags().Bool("force", false, "overwrite deployed hook scripts that differ from their source")
	return c
}

func printClaudeHooksStatus(p *Printer, status *aisettings.ClaudeHooksStatus, sourceDir string) {
	p.Section("Managed scripts")
	if len(status.Scripts) == 0 {
		p.Bullet(ui.StyleHint.Render(ui.MarkAbsent), "no hook sources found; source directory: "+sourceDir)
	}
	for _, script := range status.Scripts {
		marker, style := claudeHookScriptMarker(script.State)
		p.Bullet(style.Render(marker), fmt.Sprintf("%-12s %-12s %s", script.Name+".sh", script.State, script.Path))
	}

	p.Section("Settings files")
	for _, target := range status.Targets {
		marker, style := agentDriftMarker(target.Drift)
		p.Bullet(style.Render(marker), fmt.Sprintf("%-12s %s", target.Drift, target.Path))
		for _, command := range target.Untagged {
			p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), fmt.Sprintf("untagged duplicate: %s (%s)", command, target.Path))
		}
		for _, command := range target.MissingBinary {
			p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), fmt.Sprintf("command binary missing: %s (%s)", command, target.Path))
		}
	}

	p.Section("Unmanaged files")
	if len(status.Unmanaged) == 0 {
		p.Bullet(ui.StyleHint.Render(ui.MarkPresent), "none")
		return
	}
	for _, file := range status.Unmanaged {
		p.Bullet(ui.StyleHint.Render(ui.MarkUnknown), fmt.Sprintf("unmanaged file: %s", file.Path))
		if len(file.RegisteredIn) == 0 {
			p.Line("    not registered in a discovered settings file")
			continue
		}
		for _, target := range file.RegisteredIn {
			p.Line("    called by %s", target)
		}
	}
}

func claudeHookScriptMarker(state string) (string, interface{ Render(...string) string }) {
	switch state {
	case "in-sync":
		return agentDriftMarker("in-sync")
	case "missing":
		return agentDriftMarker("target-missing")
	case "outdated", "hand-edited", "not-executable", "not-regular":
		return agentDriftMarker("out-of-sync")
	default:
		return agentDriftMarker("unknown")
	}
}

func printClaudeHooksApplyResult(p *Printer, result *aisettings.ClaudeHooksResult) {
	for _, path := range result.Written {
		if result.DryRun {
			p.Bullet(ui.StyleHint.Render(ui.MarkPending), "would write "+path)
		} else {
			p.Bullet(ui.StyleSuccess.Render(ui.MarkPresent), "wrote "+path)
		}
	}
	for _, path := range result.Refused {
		p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), fmt.Sprintf("left hand-edited %s; differs from its source; review with dot ai hooks status, overwrite with dot ai hooks apply --force", path))
	}
	for _, path := range result.Blocked {
		p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), fmt.Sprintf("left %s; it is a symlink or directory, not a regular file; remove or replace it, then rerun dot ai hooks apply", path))
	}
	if len(result.Written) == 0 && len(result.Refused) == 0 && len(result.Blocked) == 0 {
		p.Success("all Claude hooks already match")
	}
}

func claudeHooksApplyPayload(result *aisettings.ClaudeHooksResult, force bool) map[string]any {
	payload := map[string]any{"force": force}
	if result == nil {
		return payload
	}
	payload["dry_run"] = result.DryRun
	payload["written"] = result.Written
	payload["refused"] = result.Refused
	payload["blocked"] = result.Blocked
	return payload
}

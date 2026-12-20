package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

func newAresManagerFromCmd(cmd *cobra.Command) (*aisettings.AresManager, error) {
	aresPath := familyToolPath(cmd, "ares")
	mgr := aisettings.NewAresManager(homeFromCmd(cmd), aresPath)
	selected, err := effectiveToolingForCmd(cmd)
	if err != nil {
		return nil, err
	}
	if selected != nil {
		mgr.SelectedAgents = append([]string{}, selected.Agents...)
	} else if path, _ := cmd.Flags().GetString("config"); path != "" {
		mgr.SelectedAgents = []string{}
	}
	override := homeOverrideFrom(cmd)
	mgr.ExplicitHome = override != ""
	return mgr, nil
}

func newAIResearchInstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Register ares's MCP server for Copilot",
		Long: `Add the ares MCP server ('ares mcp') to the Copilot config when
Copilot is selected and print the 'ares setup' lines for other agents.
Every other server and key is preserved. Use 'dot ai agents apply' to refresh
family instructions. Re-running changes nothing.

ares must already be installed (an @staix/agent-research release inside the
range 'dot ai mcp status ares' names) and on PATH. With --dry-run nothing is
written and every file it would change is listed.
For Kiro, preview agent-suite changes with 'asuite sync --hosts kiro', then
run 'asuite sync --hosts kiro --apply'.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dryRun, _ := cmd.Flags().GetBool("dry-run")
			mgr, err := newAresManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			if mgr.AresPath == "" {
				if hint := missingFamilyToolForHome(cmd, "ares"); hint != "" {
					return fmt.Errorf("%s", hint)
				}
				return fmt.Errorf("ares is not on PATH: install %s %s (for example `dot admit --class maintenance -- asuite install ares`), then re-run", aisettings.AresPackage, aisettings.AresSupportedRange)
			}
			install := mgr.Install
			if dryRun {
				install = mgr.Plan
			}
			result, err := install()
			if err != nil {
				return err
			}
			p := printerFrom(cmd)
			p.Header("ares Integration")
			p.KV("ares", mgr.AresPath)
			verb := "wrote"
			if dryRun {
				verb = "would write"
			}
			if len(result.ConfigPaths) == 0 {
				p.Line("Nothing to change: Copilot already registers ares or is not selected")
			}
			for _, path := range result.ConfigPaths {
				p.Line("%s %s", verb, path)
			}
			p.Line("No process is started.")
			p.Section("Apply by hand (files dot does not own)")
			for _, line := range result.Manual {
				p.Line("  %s", line)
			}
			if !dryRun {
				auditAIEventBestEffort(cmd, "ai.research.install", map[string]any{"config_paths": result.ConfigPaths, "instructions": false})
			}
			return nil
		},
	}
}

func newAIResearchStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show ares integration health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mgr, err := newAresManagerFromCmd(cmd)
			if err != nil {
				return err
			}
			status := mgr.Status(cmd.Context(), newAgentsManagerFromCmd(cmd).SSOTPath())
			p := printerFrom(cmd)
			p.Header("ares Status")
			printFamilyVersion(cmd, p, "ares", status.AresPath, status.Version, status.Installed(), status.Range(), status.Manifest.Supported != "")
			p.Section("Agents")
			for _, row := range []struct {
				label, id string
				ok        bool
			}{{"copilot", "copilot", status.CopilotMCP}} {
				if !status.Selected[row.id] {
					p.Bullet(ui.StyleHint.Render(ui.MarkAbsent), fmt.Sprintf("%-13s %-12s %s", ui.StyleValue.Render(row.label), "not selected", "dot manages no config for it"))
					continue
				}
				printMemoryState(p, row.label, row.ok, "MCP")
			}
			p.Line("Claude Code, Codex, Kimi, Qwen, pi, jcode and Antigravity are registered by `ares setup`; see `dot ai mcp install ares` for the lines.")
			p.Section("Shared")
			printFamilyInstructionState(cmd, p, status.InstructionsEnabled, "agents SSOT research block")
			return nil
		},
	}
}

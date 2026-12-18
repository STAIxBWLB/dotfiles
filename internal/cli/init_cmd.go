package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/sliceutil"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
	"github.com/STAIxBWLB/dotfiles/internal/ui/configure"
	"github.com/spf13/cobra"
)

func newInitCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Interactive setup for dot",
		Long: `Collect user preferences and save them to the dot state file.

Use --from to import settings from another machine's exported config. Use
--check-only to scan the environment without writing anything, or
--detect to write a config generated from the detected system without
prompts (--force overwrites an existing one).`,
		Example: `  dot init
  dot init --from ~/workspace/secrets/dotfiles-config.yaml
  dot init --detect`,
		RunE: runInit,
	}
	cmd.Flags().String("from", "", "import settings from an exported config file (identity & preferences as defaults)")
	addInitDetectFlags(cmd)
	return cmd
}

func addInitDetectFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("check-only", false, "only run environment checks, don't write config")
	cmd.Flags().Bool("detect", false, "write a config generated from the detected system, without prompts")
	cmd.Flags().Bool("force", false, "with --detect, overwrite an existing config file")
}

func runInit(cmd *cobra.Command, _ []string) error {
	checkOnly, _ := cmd.Flags().GetBool("check-only")
	detect, _ := cmd.Flags().GetBool("detect")
	if checkOnly || detect {
		return runInitDetect(cmd, checkOnly)
	}
	return runInitFlow(cmd, false)
}

func runInitFlow(cmd *cobra.Command, skipExistingGate bool) error {
	yes, _ := cmd.Flags().GetBool("yes")
	homeOverride := homeOverrideFrom(cmd)
	wizardHome := homeOverride
	if wizardHome == "" {
		wizardHome, _ = os.UserHomeDir()
	}
	fromPath, _ := cmd.Flags().GetString("from")
	p := printerFrom(cmd)

	var state *config.UserState
	var err error

	if fromPath != "" {
		// Import from external config file — use as defaults for interactive prompts
		state, err = config.LoadStateFrom(fromPath)
		if err != nil {
			return fmt.Errorf("importing config from %s: %w", fromPath, err)
		}
		p.Line("Imported settings from %s", fromPath)
		configure.PrintStateSummary(state)
		p.Line("")
		p.Line("Machine-specific settings (workspace, terminal) will be confirmed interactively.")
		p.Line("")
	} else if homeOverride != "" {
		state, err = config.LoadStateForHome(homeOverride)
		if err != nil {
			return fmt.Errorf("loading state: %w", err)
		}
	} else {
		state, err = config.LoadState()
		if err != nil {
			return fmt.Errorf("loading state: %w", err)
		}
	}

	// If state already has data (not from --from), ask whether to reconfigure.
	freshState := state.Name == "" && fromPath == ""
	if state.Name != "" && !yes && fromPath == "" && !skipExistingGate {
		p.Line("Current configuration:")
		configure.PrintStateSummary(state)
		p.Line("")

		reconfigure, err := ui.ConfirmBool("Reconfigure existing settings?", false, false)
		if err != nil {
			return err
		}
		if !reconfigure {
			p.Line("Keeping existing configuration.")
			return nil
		}
	}

	// --- Identity ---
	if err := configure.ConfigureIdentity(state, yes); err != nil {
		return err
	}

	// --- Profile ---
	sysInfo, err := config.DetectSystem()
	if err != nil {
		return fmt.Errorf("detecting system: %w", err)
	}
	// --profile preselects the profile, so `dot init --profile server --yes`
	// sets it without a prompt.
	if p, _ := cmd.Flags().GetString("profile"); p != "" {
		if !sliceutil.Contains(config.AvailableProfiles(), p) {
			return fmt.Errorf("unknown profile %q; use one of %s", p, strings.Join(config.AvailableProfiles(), ", "))
		}
		state.Profile = p
	}
	if err := configure.ConfigureProfile(state, sysInfo.SuggestProfile(), yes); err != nil {
		return err
	}

	// --- SSH ---
	if err := configure.ConfigureSSH(state, wizardHome, yes); err != nil {
		return err
	}

	// --- Workspace ---
	if err := configure.ConfigureWorkspace(state, state.Profile, yes); err != nil {
		return err
	}

	// --- AI ---
	if err := configure.ConfigureAI(state, yes, freshState); err != nil {
		return err
	}

	// --- Terminal ---
	if err := configure.ConfigureTerminal(state, state.Profile, sysInfo, yes); err != nil {
		return err
	}

	// --- Fonts ---
	if err := configure.ConfigureFonts(state, state.Profile, yes); err != nil {
		return err
	}

	// --- Secrets ---
	if err := configure.ConfigureSecrets(state, wizardHome, state.Profile, yes); err != nil {
		return err
	}

	// --- macOS Apps ---
	if err := configure.ConfigureMacApps(state, wizardHome, state.Profile, yes); err != nil {
		return err
	}

	// --- Persist ---
	if err := saveStateAndSummarize(cmd, homeOverride, state, "Configuration saved."); err != nil {
		return err
	}
	return nil
}

// saveStateAndSummarize is the one save-and-print-summary tail shared by the
// interactive wizard and --detect (#378).
func saveStateAndSummarize(cmd *cobra.Command, homeOverride string, state *config.UserState, heading string) error {
	p := printerFrom(cmd)
	dry, _ := cmd.Flags().GetBool("dry-run")
	if dry {
		if err := config.CheckSave(statePathFor(homeOverride), state); err != nil {
			return err
		}
		heading = "Dry run: configuration not saved."
	} else if homeOverride != "" {
		if err := config.SaveStateForHome(homeOverride, state); err != nil {
			return fmt.Errorf("saving state: %w", err)
		}
	} else {
		if err := config.SaveState(state); err != nil {
			return fmt.Errorf("saving state: %w", err)
		}
	}

	p.Line("")
	p.Line("%s", heading)
	p.Line("  State file: %s", statePathFor(homeOverride))
	configure.PrintStateSummary(state)
	if !dry {
		p.Line("")
		p.Line("Run 'dot apply' to apply the configuration.")
	}
	return nil
}

func statePathFor(homeOverride string) string {
	if homeOverride != "" {
		return config.StatePathForHome(homeOverride)
	}
	return config.StatePath()
}

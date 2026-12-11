package cli

import (
	"fmt"
	"log/slog"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	execrun "github.com/STAIxBWLB/dotfiles/internal/exec"
)

// Command-side assembly for the ai family: the cobra flags a command was
// given become the aisettings engine and managers that run it, plus the
// user-state load/save the persist flags need.

func newAIEngine(cmd *cobra.Command) (*aisettings.Engine, error) {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	homeOverride := homeOverrideFrom(cmd)
	var state *config.UserState
	var err error
	if homeOverride != "" {
		state, err = config.LoadStateForHome(homeOverride)
	} else {
		state, err = config.LoadState()
	}
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	home := homeFor(cmd)
	root := resolveBackupRoot(cmd, state, home)
	hostname, _ := os.Hostname()
	if idx := strings.Index(hostname, "."); idx > 0 {
		hostname = hostname[:idx]
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return &aisettings.Engine{
		Runner:       execrun.NewRunner(dryRun, logger),
		HomeDir:      home,
		ExplicitHome: homeOverride != "",
		Root:         root,
		Hostname:     hostname,
		User:         os.Getenv("USER"),
	}, nil
}

func newAgentsManagerFromCmd(cmd *cobra.Command) *aisettings.AgentsManager {
	return newAgentsManagerForHome(cmd, homeFor(cmd), homeOverrideFrom(cmd) != "")
}

func newAgentsManagerForHome(cmd *cobra.Command, home string, explicit bool) *aisettings.AgentsManager {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	mgr := aisettings.NewAgentsManager(execrun.NewRunner(dryRun, logger), home, explicit)
	mgr.Out = cmd.OutOrStdout()
	if path, _ := cmd.Flags().GetString("config"); path != "" {
		selection, err := effectiveToolingForCmd(cmd)
		mgr.SelectionError = err
		mgr.SelectedTools = []string{}
		if selection != nil {
			mgr.SelectedTools = append(mgr.SelectedTools, selection.Agents...)
		}
	}
	return mgr
}

func newHUDManagerFromCmd(cmd *cobra.Command) *aisettings.HUDManager {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	home := homeFor(cmd)
	logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	return aisettings.NewHUDManager(execrun.NewRunner(dryRun, logger), home)
}

func newClaudeHooksManagerFromCmd(cmd *cobra.Command) (*aisettings.ClaudeHooksManager, error) {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	home := homeFor(cmd)
	logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	extraDirs, err := claudeConfigDirsForCmd(cmd)
	if err != nil {
		return nil, err
	}
	return &aisettings.ClaudeHooksManager{
		Runner:    execrun.NewRunner(dryRun, logger),
		HomeDir:   home,
		ExtraDirs: extraDirs,
		Out:       cmd.OutOrStdout(),

		ExplicitHome: homeOverrideFrom(cmd) != "",
	}, nil
}

func claudeConfigDirsForCmd(cmd *cobra.Command) ([]string, error) {
	path, _ := cmd.Flags().GetString("config")
	if path != "" {
		cfg, err := config.Load("", path, nil)
		if err != nil {
			return nil, err
		}
		return append([]string(nil), cfg.Modules.AI.ClaudeConfigDirs...), nil
	}
	state, err := loadStateForCmd(cmd)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), state.Modules.AI.ClaudeConfigDirs...), nil
}

func newCoauthorGuardManagerFromCmd(cmd *cobra.Command) *aisettings.CoauthorGuardManager {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	home := homeFor(cmd)
	logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	over := homeOverrideFrom(cmd)
	return aisettings.NewCoauthorGuardManager(execrun.NewRunner(dryRun, logger), home, over != "")
}

func loadStateForCmd(cmd *cobra.Command) (*config.UserState, error) {
	if homeOverride := aiStateHomeOverride(cmd); homeOverride != "" {
		return config.LoadStateForHome(homeOverride)
	}
	return config.LoadState()
}

func saveStateForCmd(cmd *cobra.Command, state *config.UserState) error {
	if homeOverride := aiStateHomeOverride(cmd); homeOverride != "" {
		return config.SaveStateForHome(homeOverride, state)
	}
	return config.SaveState(state)
}

// effectiveToolingForCmd gives an explicitly supplied config authority over saved
// selections, including an absent/empty tooling block (no broad fallback).
func effectiveToolingForCmd(cmd *cobra.Command) (*config.AIToolingConfig, error) {
	path, _ := cmd.Flags().GetString("config")
	if path != "" {
		cfg, err := config.Load("", path, nil)
		if err != nil {
			return nil, err
		}
		return cfg.Modules.AI.Tooling.Clone(), nil
	}
	state, err := loadStateForCmd(cmd)
	if err != nil {
		return nil, err
	}
	return state.Modules.AI.Tooling.Clone(), nil
}

// Explicit config owns both selection presence and AI enablement. Empty tooling
// blocks stop legacy fanout without enabling an omitted/disabled AI module.
func applyStateWithToolingAuthority(cfg *config.Config, state *config.UserState, explicit bool) {
	selected := cfg.Modules.AI.Tooling.Clone()
	policy := cfg.Modules.AI.Policy.Clone()
	hasPolicy := policy != nil && policy.Enabled
	enabled := cfg.Modules.AI.Enabled
	hasSelection := selected != nil
	claudeDirs := cfg.Modules.AI.ClaudeConfigDirs
	config.ApplyStateToConfig(cfg, state)
	if explicit {
		cfg.Modules.AI.ClaudeConfigDirs = claudeDirs
		cfg.Modules.AI.Policy = policy
		if selected == nil {
			selected = &config.AIToolingConfig{Agents: []string{}}
		}
		cfg.Modules.AI.Tooling = selected
		cfg.Modules.AI.Enabled = enabled || hasSelection || hasPolicy
	}
}

// familyToolPath checks the selected home's launcher before the process PATH.
func familyToolPath(cmd *cobra.Command, name string) string {
	if override := homeOverrideFrom(cmd); override != "" {
		path := filepath.Join(override, ".local", "bin", name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			if abs, err := filepath.Abs(path); err == nil {
				return abs
			}
		}
		engine := aitooling.New(aitooling.Options{HomeDir: override, ExplicitHome: true})
		if found := engine.FindExecutable(name); found != "" {
			abs, _ := filepath.Abs(found)
			return abs
		}
		return ""
	}
	path, err := osexec.LookPath(name)
	if err != nil {
		return ""
	}
	abs, _ := filepath.Abs(path)
	return abs
}

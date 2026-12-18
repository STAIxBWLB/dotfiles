package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/module"
)

// #585 item 2: `dot status --config FILE` checks the agents the file selects
// even when the saved selection is empty but non-nil, which is what a retired
// add-on migration leaves behind. Without --config the saved empty selection
// keeps its meaning, so the file's authority stays a rule and not a blanket
// override.
func TestStatusConfigKeepsFileToolingSelection(t *testing.T) {
	pinColorEnv(t)
	t.Setenv("COLUMNS", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), ".config"))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DOTFILES_HOME", "")
	t.Setenv("DOTFILES_PROFILE", "")

	home := t.TempDir()
	writeCLITestFile(t, config.StatePathForHome(home),
		"name: Test\nprofile: full\nmodules:\n  ai:\n    enabled: true\n    tooling:\n      agents: []\n")
	fileSelectingClaude := filepath.Join(home, "selection.yaml")
	writeCLITestFile(t, fileSelectingClaude, "modules:\n  ai:\n    tooling:\n      agents: [claude]\n")

	oldDetect, oldCheck := statusDetectSystem, statusCheckModules
	statusDetectSystem = func() (*config.SystemInfo, error) {
		return &config.SystemInfo{OS: "linux", Arch: "test", Hostname: "fixture", Shell: "fixture"}, nil
	}
	t.Cleanup(func() { statusDetectSystem, statusCheckModules = oldDetect, oldCheck })

	resolve := func(args ...string) (agents []string, aiChecked bool) {
		t.Helper()
		statusCheckModules = func(_ context.Context, mods []module.Module, rc *module.RunContext) (map[string]*module.CheckResult, error) {
			for _, m := range mods {
				if m.Name() == "ai" {
					aiChecked = true
				}
			}
			if tooling := rc.Config.Modules.AI.Tooling; tooling != nil {
				agents = append([]string(nil), tooling.Agents...)
			}
			return map[string]*module.CheckResult{}, nil
		}
		if _, stderr, err := runDotForTest(args...); err != nil {
			t.Fatalf("%v: %v\nstderr=%s", args, err, stderr)
		}
		return agents, aiChecked
	}

	if agents, aiChecked := resolve("--home", home, "--color=never", "status", "--config", fileSelectingClaude); strings.Join(agents, ",") != "claude" || !aiChecked {
		t.Fatalf("dot status --config selected %q (ai module checked: %v), want claude", agents, aiChecked)
	}
	if agents, _ := resolve("--home", home, "--color=never", "status"); len(agents) != 0 {
		t.Fatalf("the saved empty selection should select nothing without --config, got %q", agents)
	}
}

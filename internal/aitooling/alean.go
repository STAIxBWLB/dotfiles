package aitooling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

const (
	aleanSelector    = "alean@agent-lean"
	ponytailSelector = "ponytail@ponytail"
	// asuite added alean to its catalog in 0.1.26; older releases refuse the id.
	aleanSuiteMinimum = "0.1.26"
	suiteLauncherName = ".asuite-launcher"
)

// alean reports the binary that the Suite family installs and reconciles the
// Claude Code plugin that delivers its rules. Dot never downloads the binary:
// `dot ai family` owns it. Hosts other than Claude get the rules from the
// family instruction block that `dot ai agents apply` renders.
func (e *Engine) alean(ctx context.Context, s config.AIToolingConfig, op Operation) []ItemResult {
	bin := ItemResult{ID: "alean", Kind: "tool"}
	if path := e.find("alean"); path == "" {
		bin.Status = "missing"
		bin.Detail = "the binary comes from the Suite family (asuite " + aleanSuiteMinimum + " or later): run dot ai family install alean, after dot ai suite install --version " + aleanSuiteMinimum + " if asuite is older"
	} else if v, err := e.aleanVersion(ctx, path); err != nil || v == "" {
		bin.Status = "unknown"
		bin.Detail = "installed version could not be read; check alean --version and dot ai family status"
	} else {
		bin.Installed = v
		bin.Status = "installed"
		bin.Detail = "managed by the Suite family (dot ai family)"
	}
	items := []ItemResult{bin}
	if !slices.Contains(s.Agents, "claude") {
		// No Claude profile selected: the rules reach other hosts through the
		// family instruction block, so there is no plugin item to reconcile.
		return items
	}

	plugin := ItemResult{ID: "alean/claude", Kind: "integration"}
	switch {
	case slices.Contains(s.Tools, "ponytail"):
		plugin.Status = "deferred-conflict"
		plugin.Detail = rulesConflictDetail
		plugin.Installed, _ = e.pluginVersion(ctx, "claude", aleanSelector)
	case e.claudePluginEnabled(ponytailSelector):
		plugin.Status = "deferred-conflict"
		plugin.Detail = enabledConflictDetail(ponytailSelector, "alean")
		plugin.Installed, _ = e.pluginVersion(ctx, "claude", aleanSelector)
	default:
		plugin = e.plugin(ctx, "alean", "claude", s.Pins["alean"], op)
	}
	if plugin.Installed != "" && bin.Installed != "" && plugin.Installed != bin.Installed {
		note := fmt.Sprintf("plugin %s differs from binary %s", plugin.Installed, bin.Installed)
		if plugin.Detail != "" {
			note = plugin.Detail + "; " + note
		}
		plugin.Detail = note
	}
	return append(items, plugin)
}

// aleanVersion reads the active alean version. A Suite launcher takes a lease
// in the Suite store even for --version, so a launcher is asked through
// `asuite list --local --json`, which reads the store without writing.
func (e *Engine) aleanVersion(ctx context.Context, path string) (string, error) {
	opts := command{Env: e.environment(), Dir: e.opts.HomeDir, Timeout: 15 * time.Second}
	if target, err := filepath.EvalSymlinks(path); err != nil || filepath.Base(target) != suiteLauncherName {
		opts.Path, opts.Args = path, []string{"--version"}
		out, err := e.exec(ctx, opts)
		return versionInOutput.FindString(out), err
	}
	suite := e.SuiteBinary()
	if suite == "" {
		return "", errors.New("asuite missing")
	}
	opts.Path, opts.Args = suite, []string{"list", "--local", "--json"}
	out, err := e.exec(ctx, opts)
	if err != nil {
		return "", err
	}
	var report struct {
		Tools []struct{ ID, Current string } `json:"tools"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		return "", err
	}
	for _, t := range report.Tools {
		if t.ID == "alean" {
			return versionInOutput.FindString(t.Current), nil
		}
	}
	return "", nil
}

// claudePluginEnabled reports whether the selected Claude profile enables the
// plugin, so switching rules plugins never leaves the other one active.
func (e *Engine) claudePluginEnabled(selector string) bool {
	b, err := os.ReadFile(filepath.Join(e.profile("claude"), "settings.json"))
	if err != nil {
		return false
	}
	var doc struct {
		EnabledPlugins map[string]bool `json:"enabledPlugins"`
	}
	return json.Unmarshal(b, &doc) == nil && doc.EnabledPlugins[selector]
}

func enabledConflictDetail(other, selected string) string {
	return fmt.Sprintf("%s is still enabled in this Claude Code profile and both inject coding rules at session start; run claude plugin disable %s --scope user, then rerun to reconcile %s", other, other, selected)
}

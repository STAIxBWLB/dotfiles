package aitooling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	claude := slices.Contains(s.Agents, "claude")
	path, standalone := e.aleanBinary(claude)
	if path == "" {
		bin.Status = "missing"
		bin.Detail = "the binary comes from the Suite family (asuite " + aleanSuiteMinimum + " or later): run " + e.doctorDotCommand("dot ai family install alean") + ", after " + e.doctorDotCommand("dot ai suite install --version "+aleanSuiteMinimum) + " if asuite is older"
	} else if v, err := e.aleanVersion(ctx, path); err != nil || v == "" {
		bin.Status = "unknown"
		bin.Detail = "installed version of " + path + " could not be read; check " + e.SuiteCommandPrefix() + doctorShellQuote(path) + " --version and " + e.doctorDotCommand("dot ai family status")
	} else {
		bin.Installed = v
		bin.Status = "installed"
		bin.Detail = "managed by the Suite family (dot ai family)"
		if standalone {
			bin.Detail = "standalone install at " + path + ", which the Claude Code plugin runs ahead of PATH; dot ai family does not manage it, so remove " + filepath.Dir(filepath.Dir(path)) + " to use the family's alean"
		}
	}
	items := []ItemResult{bin}
	if !claude {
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
	case e.otherRulesPluginBlocks(ponytailSelector, "alean", &plugin):
		plugin.Installed, _ = e.pluginVersion(ctx, "claude", aleanSelector)
	default:
		plugin = e.plugin(ctx, "alean", "claude", s.Pins["alean"], op)
		e.enableAleanPlugin(ctx, &plugin, op)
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

// aleanBinary returns the alean the rules actually run. The Claude Code
// plugin's launcher takes a standalone install under the data home
// (plugin/install.sh) ahead of PATH, so with Claude selected that one wins.
func (e *Engine) aleanBinary(claude bool) (path string, standalone bool) {
	if claude {
		data := filepath.Join(e.opts.HomeDir, ".local", "share")
		if v := os.Getenv("XDG_DATA_HOME"); !e.opts.ExplicitHome && filepath.IsAbs(v) {
			data = v
		}
		p := filepath.Join(data, "alean", "bin", "alean")
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p, true
		}
	}
	return e.find("alean"), false
}

// aleanVersion reads the active alean version. A Suite launcher takes a lease
// in the Suite store for any run, even --version, and so does asuite itself
// when Suite manages it. For a launcher, read the store that holds it instead:
// <suite home>/bin/.asuite-launcher and <suite home>/pkgs/alean/current, a
// link named for the active version. Nothing is started and nothing written.
// ponytail: reads the asuite store layout (pkgs/<id>/current) as dot already
// does for askill; switch to a read-only asuite query if asuite adds one that
// does not pass through a launcher.
func (e *Engine) aleanVersion(ctx context.Context, path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Base(target) != suiteLauncherName {
		out, err := e.exec(ctx, command{Path: path, Args: []string{"--version"}, Env: e.environment(), Dir: e.opts.HomeDir, Timeout: 15 * time.Second})
		return versionInOutput.FindString(out), err
	}
	current, err := os.Readlink(filepath.Join(filepath.Dir(filepath.Dir(target)), "pkgs", "alean", "current"))
	if err != nil {
		return "", err
	}
	if v := filepath.Base(current); stableVersion.MatchString(v) || versionInOutput.MatchString(v) {
		return versionInOutput.FindString(v), nil
	}
	return "", errors.New("unrecognized Suite version link")
}

// claudeEnabledPlugins reads enabledPlugins from the selected Claude profile.
// A missing file is an empty map; an unreadable one is an error, because the
// enabled state is then unknown.
func (e *Engine) claudeEnabledPlugins() (map[string]bool, string, error) {
	settings := filepath.Join(e.profile("claude"), "settings.json")
	b, err := os.ReadFile(settings)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, settings, nil
	}
	var doc struct {
		EnabledPlugins map[string]bool `json:"enabledPlugins"`
	}
	if err == nil {
		err = json.Unmarshal(b, &doc)
	}
	return doc.EnabledPlugins, settings, err
}

// claudePluginCommand is the shell command that runs claude against the
// selected profile, so a printed remedy never lands in the caller's own.
func (e *Engine) claudePluginCommand(args string) string {
	return e.SuiteCommandPrefix() + "CLAUDE_CONFIG_DIR=" + doctorShellQuote(e.profile("claude")) + " claude plugin " + args + " --scope user"
}

// otherRulesPluginBlocks reports, into r, a selected Claude profile that still
// enables the other rules plugin, so a switch never leaves both active. An
// unreadable settings file also blocks: its enabled state is unknown.
func (e *Engine) otherRulesPluginBlocks(other, selected string, r *ItemResult) bool {
	enabled, settings, err := e.claudeEnabledPlugins()
	if err != nil {
		r.Status = "deferred-conflict"
		r.Detail = fmt.Sprintf("cannot read %s to check whether %s is enabled; fix the file, then rerun to reconcile %s", settings, other, selected)
		return true
	}
	if !enabled[other] {
		return false
	}
	r.Status = "deferred-conflict"
	r.Detail = fmt.Sprintf("%s is still enabled in the Claude Code profile %s and both inject coding rules at session start; run %s, then rerun to reconcile %s", other, e.profile("claude"), e.claudePluginCommand("disable "+other), selected)
	return true
}

// enableAleanPlugin turns the installed alean plugin back on when the profile
// has it disabled: reselecting alean means its rules should run. Inspect only
// reports it; a dry run shows the command. Hook trust stays with the person.
func (e *Engine) enableAleanPlugin(ctx context.Context, r *ItemResult, op Operation) {
	if r.Installed == "" || strings.HasPrefix(r.Status, "deferred") || r.Status == "failed" || r.Status == "unknown" {
		return
	}
	enabled, settings, err := e.claudeEnabledPlugins()
	if err != nil {
		r.Status = "deferred-conflict"
		r.Detail = "cannot read " + settings + " to check whether " + aleanSelector + " is enabled; fix the file, then rerun"
		return
	}
	if on, set := enabled[aleanSelector]; !set || on {
		return
	}
	switch {
	case op == Inspect:
		r.Status = "disabled"
		r.Detail = "installed but disabled in the Claude Code profile; " + e.doctorDotCommand("dot ai update --tool alean") + " enables it"
	case e.opts.DryRun:
		step := "claude plugin enable " + aleanSelector + " --scope user"
		if r.Status == "planned" {
			r.Detail += "; " + step
		} else {
			r.Status = "planned"
			r.Detail = "would run: " + step
		}
	default:
		bin := e.find("claude")
		if bin == "" {
			r.Status = "deferred-prerequisite"
			r.Detail = "claude CLI missing; the plugin stays disabled"
			return
		}
		if _, err := e.run(ctx, bin, "plugin", "enable", aleanSelector, "--scope", "user"); err != nil {
			r.Status = "failed"
			r.Detail = err.Error()
			return
		}
		if enabled, _, err := e.claudeEnabledPlugins(); err != nil || !enabled[aleanSelector] {
			r.Status = "partial"
			r.Detail = "claude plugin enable ran but the profile does not show " + aleanSelector + " enabled"
			return
		}
		r.Status = "pending-trust"
		r.Detail = "plugin enabled; native hook trust/restart must be verified separately"
	}
}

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
	"golang.org/x/sys/unix"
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
			bin.Detail = "standalone install at " + path + ", which the Claude Code plugin runs ahead of PATH; dot ai family does not manage it. To use the family's alean, move that file aside (keep the rest of its directory) and link it to the alean that " + e.doctorDotCommand("dot ai family install alean") + " installs"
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
		e.enableClaudePlugin(ctx, &plugin, aleanSelector, op)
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
// plugin's launcher takes an install under the data home (plugin/install.sh,
// or a link the Suite migration put there) ahead of PATH, so with Claude
// selected that one wins. It is standalone unless it resolves to the Suite
// launcher. Like that launcher, it never takes a relative PATH entry or a
// file in the repository the caller stands in, and it skips the plugin's own
// bin/alean wrapper, which Claude puts on PATH: dot runs --version on what it
// returns, so none of those may be run.
func (e *Engine) aleanBinary(claude bool) (path string, standalone bool) {
	usable := e.aleanCandidateFilter()
	if claude {
		data := filepath.Join(e.opts.HomeDir, ".local", "share")
		if v := os.Getenv("XDG_DATA_HOME"); !e.opts.ExplicitHome && filepath.IsAbs(v) {
			data = v
		}
		p := filepath.Join(data, "alean", "bin", "alean")
		if usable(p) {
			return p, !isSuiteLauncher(p)
		}
	}
	for _, dir := range filepath.SplitList(e.pathEnv()) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if p := filepath.Join(dir, "alean"); usable(p) {
			return p, false
		}
	}
	return "", false
}

// aleanCandidateFilter accepts an executable file that, followed one name
// and one link at a time as the system runs it, never passes through the
// caller's repository or a Claude plugin directory, and is not a plugin's own
// bin wrapper (a bin directory beside .claude-plugin). Directories are matched
// by identity, not spelling, so a case-insensitive volume or a link into and
// out of them still matches. The inherited plugin cache counts even with an
// explicit home: its wrappers can still sit on PATH.
func (e *Engine) aleanCandidateFilter() func(string) bool {
	var excluded []os.FileInfo
	add := func(dir string) {
		if st, err := os.Stat(dir); err == nil && dir != "" {
			excluded = append(excluded, st)
		}
	}
	add(filepath.Join(e.profile("claude"), "plugins"))
	if v := os.Getenv("CLAUDE_CODE_PLUGIN_CACHE_DIR"); filepath.IsAbs(v) {
		add(v)
	}
	if cwd, err := os.Getwd(); err == nil {
		if root := repositoryRoot(cwd); root != "" {
			add(root)
		}
	}
	excludedDir := func(dir string) bool {
		st, err := os.Stat(dir)
		if err != nil {
			return true // unknown: never run it
		}
		for _, x := range excluded {
			if os.SameFile(st, x) {
				return true
			}
		}
		return false
	}
	return func(p string) bool {
		if !executableFile(p) {
			return false
		}
		final, ok := walkPath(p, excludedDir)
		if !ok {
			return false
		}
		// A plugin's wrapper: its directory is the bin beside .claude-plugin,
		// compared by identity so BIN on a case-insensitive volume matches.
		root := filepath.Dir(filepath.Dir(final))
		if _, err := os.Stat(filepath.Join(root, ".claude-plugin")); err != nil {
			return true
		}
		dir, err1 := os.Stat(filepath.Dir(final))
		bin, err2 := os.Stat(filepath.Join(root, "bin"))
		return err1 == nil && (err2 != nil || !os.SameFile(dir, bin))
	}
}

// walkPath follows the absolute path p a name at a time, resolving each link
// as it is met, and calls refuse on every directory it passes through. It
// returns the physical path, or false when refuse holds for one, a link
// cannot be read, or links nest past 40.
func walkPath(p string, refuse func(dir string) bool) (string, bool) {
	rest, physical, links := filepath.Clean(p), "/", 0
	for rest != "" {
		if refuse(physical) {
			return "", false
		}
		rest = strings.TrimPrefix(rest, "/")
		name, tail, _ := strings.Cut(rest, "/")
		rest = ""
		if tail != "" {
			rest = "/" + tail
		}
		switch name {
		case "", ".":
			continue
		case "..":
			physical = filepath.Dir(physical)
			continue
		}
		next := filepath.Join(physical, name)
		st, err := os.Lstat(next)
		if err != nil {
			return "", false
		}
		if st.Mode()&os.ModeSymlink == 0 {
			physical = next
			continue
		}
		if links++; links > 40 {
			return "", false
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", false
		}
		if filepath.IsAbs(target) {
			physical, rest = "/", target+rest
		} else {
			rest = "/" + target + rest
		}
	}
	return physical, true
}

// repositoryRoot returns the nearest directory at or above dir holding .git,
// or "" when there is none.
func repositoryRoot(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// executableFile reports a regular file this account may run.
func executableFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && unix.Access(p, unix.X_OK) == nil
}

func isSuiteLauncher(p string) bool {
	target, err := filepath.EvalSymlinks(p)
	return err == nil && filepath.Base(target) == suiteLauncherName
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
	if !isSuiteLauncher(path) {
		out, err := e.exec(ctx, command{Path: path, Args: []string{"--version"}, Env: e.environment(), Dir: e.opts.HomeDir, Timeout: 15 * time.Second})
		return versionInOutput.FindString(out), err
	}
	target, _ := filepath.EvalSymlinks(path)
	pkg := filepath.Join(filepath.Dir(filepath.Dir(target)), "pkgs", "alean")
	v, err := os.Readlink(filepath.Join(pkg, "current"))
	if err != nil {
		return "", err
	}
	if !stableVersion.MatchString(v) {
		return "", fmt.Errorf("asuite version link %q is not a version", v)
	}
	if st, err := os.Stat(filepath.Join(pkg, v)); err != nil || !st.IsDir() {
		return "", fmt.Errorf("asuite version %s has no package directory", v)
	}
	return strings.TrimPrefix(v, "v"), nil
}

// claudePluginStates reads which plugins the selected profile's settings.json
// enables; a missing file means none, and a plugin without an entry is not
// enabled. It runs nothing, so a read-only command writes nothing. An
// unreadable file is an error, because the enabled state is then unknown.
// ponytail: user settings only; managed and project settings can also enable
// a plugin, and a managed install is not seen. Read those scopes when a
// read-only source for them exists (follow-up issue).
func (e *Engine) claudePluginStates() (map[string]bool, string, error) {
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
	return e.SuiteCommandPrefix() + "CLAUDE_CONFIG_DIR=" + doctorShellQuote(e.profile("claude")) + " claude plugin " + args
}

// otherRulesPluginBlocks reports, into r, a selected Claude profile that still
// enables the other rules plugin, so a switch never leaves both active. An
// unreadable state also blocks.
func (e *Engine) otherRulesPluginBlocks(other, selected string, r *ItemResult) bool {
	enabled, source, err := e.claudePluginStates()
	if err != nil {
		r.Status = "deferred-conflict"
		r.Detail = fmt.Sprintf("cannot read %s to check whether %s is enabled (%v); fix it, then rerun to reconcile %s", source, other, err, selected)
		return true
	}
	if !enabled[other] {
		return false
	}
	r.Status = "deferred-conflict"
	r.Detail = fmt.Sprintf("%s is still enabled in the Claude Code profile %s and both inject coding rules at session start; run %s, then rerun to reconcile %s", other, e.profile("claude"), e.claudePluginCommand("disable "+other+" --scope user"), selected)
	return true
}

// enableClaudePlugin turns a selected rules plugin back on when the profile
// has it installed but not enabled: selecting it means its rules should run.
// Inspect reports it with the native command; a dry run shows the step; apply
// runs it and checks the result. Hook trust stays with the person.
func (e *Engine) enableClaudePlugin(ctx context.Context, r *ItemResult, selector string, op Operation) {
	switch r.Status {
	case "installed", "pinned", "update-available", "updated", "pending-trust", "planned":
	default:
		return // nothing verified to enable, or a failure to keep
	}
	if r.Installed == "" {
		return
	}
	enabled, source, err := e.claudePluginStates()
	if err != nil {
		r.Status = "deferred-conflict"
		r.Detail = fmt.Sprintf("cannot read %s to check whether %s is enabled (%v); fix it, then rerun", source, selector, err)
		return
	}
	if enabled[selector] {
		return
	}
	enable := e.claudePluginCommand("enable " + selector + " --scope user")
	check := e.claudePluginCommand("list --json")
	switch {
	case op != Ensure || !e.opts.Reselect:
		// Only setup, the person's selection, enables it: status, apply and
		// update, scheduled or not, keep a plugin the person turned off and
		// keep reporting the step they plan or ran.
		off := "the plugin stays disabled in the Claude Code profile " + e.profile("claude") + "; select it again with dot ai setup, or run " + enable
		switch r.Status {
		case "planned":
			r.Detail += "; " + off
		case "updated", "pending-trust":
			// Its files were updated; a plugin that stays off has no hook
			// to trust, so it counts as disabled, not pending.
			r.Status = "disabled"
			r.Detail = "updated to " + r.Installed + " but " + off
		default:
			r.Status = "disabled"
			r.Detail = "installed but " + off
		}
	case e.opts.DryRun:
		if r.Status == "planned" {
			r.Detail += "; " + enable
		} else {
			r.Status = "planned"
			r.Detail = "would run: " + enable
		}
	default:
		bin := e.find("claude")
		if bin == "" {
			r.Status = "deferred-prerequisite"
			r.Detail = "claude CLI missing, so " + selector + " stays disabled; install Claude Code, then rerun or run " + enable
			return
		}
		if _, err := e.run(ctx, bin, "plugin", "enable", selector, "--scope", "user"); err != nil {
			r.Status = "failed"
			r.Detail = fmt.Sprintf("claude plugin enable %s failed in the profile %s (%v); check it with %s", selector, e.profile("claude"), err, check)
			return
		}
		if enabled, _, err := e.claudePluginStates(); err != nil || !enabled[selector] {
			r.Status = "partial"
			r.Detail = "claude plugin enable ran but " + selector + " does not show as enabled in " + filepath.Join(e.profile("claude"), "settings.json") + "; check with " + check
			return
		}
		r.Status = "pending-trust"
		r.Detail = "plugin enabled; native hook trust/restart must be verified separately"
	}
}

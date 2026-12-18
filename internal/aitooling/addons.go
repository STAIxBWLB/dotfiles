package aitooling

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func (e *Engine) addon(ctx context.Context, en Entry, s config.AIToolingConfig, op Operation) []ItemResult {
	if en.ID == "gsd" {
		return e.gsd(ctx, s, op)
	}
	var results []ItemResult
	for _, agent := range s.Agents {
		r := ItemResult{ID: en.ID + "/" + agent, Kind: "integration"}
		switch {
		case en.ID == "ponytail" && agent == "claude" && slices.Contains(s.Tools, "alean"):
			r.Status = "deferred-conflict"
			r.Detail = rulesConflictDetail
			r.Installed, _ = e.pluginVersion(ctx, agent, ponytailSelector)
		case en.ID == "ponytail" && agent == "claude" && e.otherRulesPluginBlocks(aleanSelector, "ponytail", &r):
			r.Installed, _ = e.pluginVersion(ctx, agent, ponytailSelector)
		case en.ID == "ponytail" && agent == "claude":
			r = e.plugin(ctx, en.ID, agent, s.Pins[en.ID], op)
			e.enableClaudePlugin(ctx, &r, ponytailSelector, op)
		case agent == "claude" || agent == "codex":
			r = e.plugin(ctx, en.ID, agent, s.Pins[en.ID], op)
		case en.ID == "ponytail" && agent == "grok":
			r = e.grokPonytail(ctx, s.Pins[en.ID], op)
		case en.ID == "ponytail" && agent == "opencode":
			r = e.openCodePonytail(ctx, s.Pins[en.ID], op)
		default:
			r.Status = "partial"
			r.Detail = "no verified native adapter or session capture; select compatible portable skills through askill with dot ai setup --skills <csv>"
		}
		results = append(results, r)
	}
	if len(results) == 0 {
		results = append(results, ItemResult{ID: en.ID, Kind: "tool", Status: "deferred-no-agent", Detail: "select at least one agent"})
	}
	return results
}

type pluginSpec struct{ selector, market, source, metadata string }

func pluginSpecs() map[string]pluginSpec {
	return map[string]pluginSpec{
		"ponytail": {selector: "ponytail@ponytail", market: "ponytail", source: "DietrichGebert/ponytail", metadata: "https://raw.githubusercontent.com/DietrichGebert/ponytail/main/.claude-plugin/plugin.json"},
		"ocr":      {selector: "open-code-review@open-code-review", market: "open-code-review", source: "alibaba/open-code-review", metadata: "https://raw.githubusercontent.com/alibaba/open-code-review/main/plugins/open-code-review/claude-code/.claude-plugin/plugin.json"},
		"alean":    {selector: "alean@agent-lean", market: "agent-lean", source: "STAIxBWLB/agent-lean", metadata: "https://raw.githubusercontent.com/STAIxBWLB/agent-lean/main/plugin/.claude-plugin/plugin.json"},
	}
}

// pluginCommands lists the native plugin CLI calls an install or update makes,
// so a dry run can show them. Each entry is the argv after the agent binary.
func pluginCommands(agent string, spec pluginSpec, installed string, marketExists bool) [][]string {
	var cmds [][]string
	if !marketExists {
		cmds = append(cmds, []string{"plugin", "marketplace", "add", spec.source})
	}
	verb := "update"
	if agent == "codex" {
		verb = "upgrade"
	}
	cmds = append(cmds, []string{"plugin", "marketplace", verb, spec.market})
	switch {
	case agent == "codex":
		cmds = append(cmds, []string{"plugin", "add", spec.selector})
	case installed != "":
		cmds = append(cmds, []string{"plugin", "update", spec.selector, "--scope", "user"})
	default:
		cmds = append(cmds, []string{"plugin", "install", spec.selector, "--scope", "user"})
	}
	return cmds
}
func (e *Engine) plugin(ctx context.Context, id, agent, pin string, op Operation) ItemResult {
	spec := pluginSpecs()[id]
	r := ItemResult{ID: id + "/" + agent, Kind: "integration"}
	if agent == "claude" && !e.opts.ExplicitHome && os.Getenv("CLAUDE_CODE_PLUGIN_CACHE_DIR") != "" {
		r.Status = "deferred-provenance"
		r.Detail = "CLAUDE_CODE_PLUGIN_CACHE_DIR moves Claude plugin files outside the profile dot checks; unset it, then rerun"
		return r
	}
	if e.pluginOtherSource(ctx, agent, strings.Split(spec.selector, "@")[0], spec.selector) {
		r.Status = "deferred-provenance"
		r.Detail = "same plugin is installed from another source; preserve source and migrate explicitly"
		return r
	}
	installed, installPath := e.pluginVersion(ctx, agent, spec.selector)
	r.Installed = installed
	latest, err := e.latest(ctx, spec.metadata)
	if err != nil {
		r.Status = "unknown"
		r.Detail = "plugin release metadata unavailable"
		return r
	}
	r.Latest = latest
	if pin != "" && strings.TrimPrefix(pin, "v") != r.Installed {
		r.Status = "deferred-pin"
		r.Detail = "native marketplace cannot guarantee exact pin; existing plugin preserved"
		return r
	}
	if pin != "" && strings.TrimPrefix(pin, "v") == r.Installed {
		r.Status = "pinned"
		r.Detail = "explicit plugin version pin preserved"
		return r
	}
	if r.Installed == latest {
		r.Status = "installed"
		r.Detail = "native plugin files installed; hook activation/trust and restart may be pending"
		return r
	}
	if op == Inspect {
		r.Status = "update-available"
		if r.Installed == "" {
			r.Status = "missing"
		}
		return r
	}
	if op == Ensure && r.Installed != "" {
		r.Status = "installed"
		r.Detail = "update available; run dot ai update"
		return r
	}
	marketPath := filepath.Join(e.profile(agent), "plugins", "marketplaces", spec.market)
	if e.opts.DryRun {
		r.Status = "planned"
		var shown []string
		for _, args := range pluginCommands(agent, spec, r.Installed, pathExists(marketPath)) {
			shown = append(shown, agent+" "+strings.Join(args, " "))
		}
		r.Detail = "would run: " + strings.Join(shown, "; ")
		return r
	}
	if installPath != "" && !e.pluginIntegrity(ctx, r.ID, agent, spec.selector, installPath) {
		r.Status = "deferred-local-change"
		r.Detail = "plugin installation has local changes or unreadable provenance"
		return r
	}
	bin := e.find(agent)
	if bin == "" {
		r.Status = "deferred-prerequisite"
		r.Detail = agent + " CLI missing"
		return r
	}
	cmds := pluginCommands(agent, spec, r.Installed, pathExists(marketPath))
	if pathExists(marketPath) {
		if e.localPluginChanges(ctx, marketPath) {
			r.Status = "deferred-local-change"
			r.Detail = "marketplace source has local changes"
			return r
		}
		// Do not reinterpret a locally registered source as the official source.
		out, err := e.exec(ctx, command{Path: e.find("git"), Args: []string{"-C", marketPath, "remote", "get-url", "origin"}, Env: e.environment()})
		if err != nil || !officialGitRemote(strings.TrimSpace(out), spec.source) {
			r.Status = "deferred-provenance"
			r.Detail = "existing marketplace source is not the verified official Git source"
			return r
		}
	} else {
		if _, err = e.run(ctx, bin, "plugin", "marketplace", "add", spec.source); err != nil {
			e.pluginStepFailed(&r, agent, []string{"plugin", "marketplace", "add", spec.source}, err)
			return r
		}
	}
	if _, err = e.run(ctx, bin, cmds[len(cmds)-2]...); err != nil {
		e.pluginStepFailed(&r, agent, cmds[len(cmds)-2], err)
		return r
	}
	if candidate := e.pluginCandidateVersion(ctx, agent, spec); candidate != latest || !stableVersion.MatchString(candidate) {
		r.Status = "deferred-metadata"
		r.Detail = "refreshed native marketplace cannot verify the resolved stable plugin version; installation deferred"
		return r
	}
	if _, err = e.run(ctx, bin, cmds[len(cmds)-1]...); err != nil {
		e.pluginStepFailed(&r, agent, cmds[len(cmds)-1], err)
		return r
	}
	after, afterPath := e.pluginVersion(ctx, agent, spec.selector)
	if after == "" || after != latest {
		r.Status = "partial"
		r.Detail = "native installer completed; installed target version could not be verified"
		return r
	}
	r.Installed = after
	r.Status = "pending-trust"
	r.Detail = "plugin files verified; native hook trust/restart and runtime readiness must be verified separately"
	e.record(r.ID, "native-plugin", afterPath, after, r.Status)
	if digest, err := pluginDigest(afterPath); err == nil {
		rec := e.receipts[r.ID]
		rec.Integrity = digest
		e.receipts[r.ID] = rec
	}
	return r
}
func officialGitRemote(raw, repo string) bool {
	return raw == "https://github.com/"+repo || raw == "https://github.com/"+repo+".git" || raw == "git@github.com:"+repo+".git"
}
func (e *Engine) localPluginChanges(ctx context.Context, path string) bool {
	git := e.find("git")
	if git == "" {
		return true
	}
	if !pathExists(filepath.Join(path, ".git")) {
		return false
	}
	out, err := e.exec(ctx, command{Path: git, Args: []string{"-C", path, "status", "--porcelain", "--untracked-files=no"}, Env: e.environment()})
	return err != nil || strings.TrimSpace(out) != ""
}
func (e *Engine) pluginVersion(ctx context.Context, agent, selector string) (string, string) {
	if agent == "claude" {
		var doc struct {
			Plugins map[string][]struct{ Scope, Version, InstallPath string }
		}
		b, err := os.ReadFile(filepath.Join(e.profile(agent), "plugins", "installed_plugins.json"))
		if err != nil || json.Unmarshal(b, &doc) != nil {
			return "", ""
		}
		for _, p := range doc.Plugins[selector] {
			if p.Scope == "user" {
				return p.Version, p.InstallPath
			}
		}
		return "", ""
	}

	bin := e.find("codex")
	if bin == "" {
		return "", ""
	}
	out, err := e.exec(ctx, command{Path: bin, Args: []string{"plugin", "list", "--json"}, Env: e.environment(), Dir: e.opts.HomeDir})
	var doc struct {
		Installed []struct {
			PluginID      string `json:"pluginId"`
			Name, Version string
			Installed     bool
			Source        struct{ Path string }
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &doc) != nil {
		return "", ""
	}
	for _, p := range doc.Installed {
		if p.Installed && p.PluginID == selector {
			return p.Version, p.Source.Path
		}
	}
	return "", ""

}
func (e *Engine) openCodePonytail(ctx context.Context, pin string, op Operation) ItemResult {
	r := ItemResult{ID: "ponytail/opencode", Kind: "integration"}
	latest, err := e.latest(ctx, "https://registry.npmjs.org/@dietrichgebert/ponytail/latest")
	if err != nil {
		r.Status = "unknown"
		r.Detail = "npm metadata unavailable"
		return r
	}
	r.Latest = latest
	target := latest
	if pin != "" {
		target = strings.TrimPrefix(pin, "v")
	}
	if !e.opts.ExplicitHome && (os.Getenv("OPENCODE_CONFIG") != "" || os.Getenv("OPENCODE_CONFIG_CONTENT") != "") {
		r.Status = "deferred-local-config"
		r.Detail = "OpenCode custom configuration override is active; preserve it and configure ponytail natively"
		return r
	}
	p := filepath.Join(e.profile("opencode"), "opencode.json")
	if pathExists(filepath.Join(e.profile("opencode"), "opencode.jsonc")) {
		r.Status = "deferred-local-config"
		r.Detail = "JSONC configuration requires an explicit native configuration edit; preserved"
		return r
	}
	if st, err := os.Lstat(p); err == nil && st.Mode()&os.ModeSymlink != 0 {
		r.Status = "deferred-local-config"
		r.Detail = "OpenCode configuration is a symlink; preserve its external ownership"
		return r
	}
	doc := map[string]json.RawMessage{}
	before, err := os.ReadFile(p)
	if err == nil {
		if json.Unmarshal(before, &doc) != nil {
			r.Status = "deferred-local-config"
			r.Detail = "OpenCode config is not JSON; preserved"
			return r
		}
	} else if !os.IsNotExist(err) {
		r.Status = "failed"
		r.Detail = "cannot read OpenCode configuration"
		return r
	}
	var plugins []string
	if b, ok := doc["plugin"]; ok {
		if json.Unmarshal(b, &plugins) != nil {
			r.Status = "deferred-local-config"
			r.Detail = "unknown plugin configuration shape; preserved"
			return r
		}
	}
	value := "@dietrichgebert/ponytail@" + target
	index := -1
	for i, v := range plugins {
		if v == "@dietrichgebert/ponytail" || strings.HasPrefix(v, "@dietrichgebert/ponytail@") {
			index = i
			r.Installed = strings.TrimPrefix(v, "@dietrichgebert/ponytail@")
			if v == value {
				if installed := e.openCodePluginVersion(); installed == target {
					r.Status = "installed"
					r.Installed = installed
					r.Detail = "exact native package installation verified"
					return r
				}
				if op == Inspect || e.opts.DryRun {
					r.Status = "pending-runtime"
					r.Detail = "exact package configured; native installation pending"
					return r
				}
			}
		}
	}
	if index >= 0 && plugins[index] != "@dietrichgebert/ponytail" && plugins[index] != value && pin == "" {
		prior, owned := e.receipts[r.ID]
		if !owned || prior.Version != r.Installed {
			r.Status = "pinned"
			r.Detail = "existing exact OpenCode plugin reference preserved"
			return r
		}
	}
	if op == Inspect {
		r.Status = "missing"
		if index >= 0 {
			r.Status = "update-available"
		}
		return r
	}
	if e.opts.DryRun {
		r.Status = "planned"
		r.Detail = "add exact native OpenCode npm plugin reference"
		return r
	}
	bin := e.find("opencode")
	if bin == "" {
		r.Status = "deferred-prerequisite"
		r.Detail = "OpenCode CLI missing"
		return r
	}
	if cache, version := e.openCodePluginCache(); cache != "" && !e.ponyCacheClean(ctx, cache, version) {
		r.Status = "deferred-local-change"
		r.Detail = "native OpenCode plugin cache differs from its managed digest or verified npm distribution"
		return r
	}
	if before != nil {
		backup, backupErr := os.CreateTemp(filepath.Dir(p), "opencode.json.dot-backup-*")
		if backupErr != nil {
			r.Status = "failed"
			r.Detail = "cannot back up native OpenCode configuration"
			return r
		}
		_, backupErr = backup.Write(before)
		closeErr := backup.Close()
		if backupErr != nil || closeErr != nil {
			r.Status = "failed"
			r.Detail = "cannot finish native OpenCode configuration backup"
			return r
		}
	}
	args := []string{"plugin", value, "--global", "--pure"}
	if index >= 0 {
		args = append(args, "--force")
	}
	if _, err = e.run(ctx, bin, args...); err != nil {
		r.Status = "failed"
		r.Detail = err.Error()
		return r
	}
	if version := e.openCodePluginVersion(); version == target && e.openCodeReference(target) {
		r.Installed = version
		r.Status = "installed"
		r.Detail = "native OpenCode plugin package verified; activation occurs in the next native session"
	} else {
		r.Status = "pending-runtime"
		r.Detail = "native plugin installer returned; installed package version not yet verifiable"
	}
	if r.Status == "installed" {
		e.record(r.ID, "opencode-npm", p, target, r.Status)
		if cache, _ := e.openCodePluginCache(); cache != "" {
			if digest, err := pluginDigest(cache); err == nil {
				rec := e.receipts[r.ID]
				rec.Integrity = digest
				e.receipts[r.ID] = rec
			}
		}
	}
	return r
}
func (e *Engine) openCodePluginVersion() string {
	_, version := e.openCodePluginCache()
	return version
}
func (e *Engine) openCodePluginCache() (string, string) {
	cache := filepath.Join(e.opts.HomeDir, ".cache")
	if !e.opts.ExplicitHome && filepath.IsAbs(os.Getenv("XDG_CACHE_HOME")) {
		cache = os.Getenv("XDG_CACHE_HOME")
	}
	for _, root := range []string{e.profile("opencode"), filepath.Join(cache, "opencode")} {
		p := filepath.Join(root, "node_modules", "@dietrichgebert", "ponytail", "package.json")
		var doc struct{ Name, Version string }
		b, err := os.ReadFile(p)
		if err == nil && json.Unmarshal(b, &doc) == nil && doc.Name == "@dietrichgebert/ponytail" && stableVersion.MatchString(doc.Version) {
			return filepath.Dir(p), doc.Version
		}
	}
	return "", ""
}
func (e *Engine) openCodeReference(version string) bool {
	var doc struct{ Plugin []string }
	b, err := os.ReadFile(filepath.Join(e.profile("opencode"), "opencode.json"))
	return err == nil && json.Unmarshal(b, &doc) == nil && slices.Contains(doc.Plugin, "@dietrichgebert/ponytail@"+version)
}

func (e *Engine) gsd(ctx context.Context, s config.AIToolingConfig, op Operation) []ItemResult {
	latest, err := e.latest(ctx, "https://registry.npmjs.org/@opengsd/gsd-core/latest")
	if err != nil {
		return []ItemResult{{ID: "gsd/core", Kind: "tool", Status: "unknown", Detail: "GSD core metadata unavailable"}}
	}
	target := latest
	if s.Pins["gsd"] != "" {
		target = strings.TrimPrefix(s.Pins["gsd"], "v")
	}
	var results []ItemResult
	seen := map[string]bool{}
	for _, agent := range s.Agents {
		r := ItemResult{ID: "gsd/core/" + agent, Kind: "integration", Latest: latest}
		if agent == "grok" {
			r.Status = "partial"
			r.Detail = "GSD does not provide a verified Grok adapter"
			results = append(results, r)
			continue
		}
		root := e.profile(agent)
		if seen[root] {
			continue
		}
		seen[root] = true
		version, clean := e.gsdManifest(ctx, root, agent)
		r.Installed = version
		switch {
		case version == target && clean:
			r.Status = "installed"
		case op == Inspect:
			r.Status = "missing"
			if version != "" {
				r.Status = "update-available"
			}
		case e.opts.DryRun:
			r.Status = "planned"
			r.Detail = "native GSD installer with explicit runtime/config directory"
		case !clean:
			r.Status = "deferred-local-change"
			r.Detail = "GSD manifest files have local edits; retain patches through native reapply workflow"
		case e.find("npx") == "":
			r.Status = "deferred-prerequisite"
			r.Detail = "Node.js/npm is required"
		case op == Ensure && version != "" && s.Pins["gsd"] == "":
			r.Status = "installed"
			r.Detail = "update available; run dot ai update"
		default:
			flag := agent
			if agent == "kimi" {
				flag = "kimi-code"
			}
			_, installErr := e.run(ctx, e.find("npx"), "--yes", "--package", "@opengsd/gsd-core@"+target, "gsd-core", "--"+flag, "--global", "--config-dir", root, "--no-legacy-cleanup")
			after, _ := e.gsdManifest(ctx, root, agent)
			if installErr != nil {
				r.Status = "failed"
				r.Detail = installErr.Error()
			} else if after != target {
				r.Status = "partial"
				r.Detail = "native install returned; requested manifest version not verified"
			} else {
				r.Installed = after
				r.Status = "installed"
				e.record(r.ID, "gsd-core", root, after, r.Status)
			}
		}
		results = append(results, r)
	}
	// GSD-pi is an independently versioned component, not the unrelated pi CLI.
	pi := ItemResult{ID: "gsd/pi", Kind: "tool"}
	pi.Latest, _ = e.latest(ctx, "https://registry.npmjs.org/@opengsd/gsd-pi/latest")
	if pi.Latest == "" {
		pi.Status = "unknown"
		pi.Detail = "GSD-pi metadata unavailable"
	} else {
		pi = e.gsdPi(ctx, s.Pins["gsd-pi"], pi, op)
	}
	return append(results, pi)
}
func gsdManifestAt(root, skillsRoot string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(root, "gsd-file-manifest.json"))
	if os.IsNotExist(err) {
		if pathExists(filepath.Join(root, "gsd-core")) {
			return "", false
		}
		return "", true
	}
	if err != nil {
		return "", false
	}
	var doc struct {
		Version string            `json:"version"`
		Files   map[string]string `json:"files"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return "", false
	}
	for rel, want := range doc.Files {
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(filepath.Clean(rel), ".."+string(os.PathSeparator)) {
			return doc.Version, false
		}
		path := filepath.Join(root, rel)
		if skillsRoot != "" && strings.HasPrefix(rel, "skills/") {
			path = filepath.Join(skillsRoot, strings.TrimPrefix(rel, "skills/"))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return doc.Version, false
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != want {
			return doc.Version, false
		}
	}
	return doc.Version, true
}
func (e *Engine) gsdPi(ctx context.Context, pin string, r ItemResult, op Operation) ItemResult {
	path := e.find("gsd")
	if path != "" {
		out, err := e.run(ctx, path, "--version")
		if err != nil {
			r.Status = "unknown"
			return r
		}
		r.Installed = versionInOutput.FindString(out)
	}
	target := r.Latest
	if pin != "" {
		target = strings.TrimPrefix(pin, "v")
	}
	if r.Installed == target {
		r.Status = "installed"
		return r
	}
	if op == Inspect {
		r.Status = "missing"
		if path != "" {
			r.Status = "update-available"
		}
		return r
	}
	if e.opts.DryRun {
		r.Status = "planned"
		return r
	}
	spec := binarySpec{npm: "@opengsd/gsd-pi"}
	provider, prefix := e.provenance("gsd-pi", path, spec)
	if provider != "npm" {
		r.Status = "deferred-provenance"
		r.Detail = "existing gsd binary is not an adopted GSD-pi npm installation"
		return r
	}
	if op == Ensure && path != "" && pin == "" {
		r.Status = "installed"
		return r
	}
	requestedHome := e.opts.HomeDir
	if canonical, err := filepath.EvalSymlinks(requestedHome); err == nil {
		requestedHome = canonical
	}
	if e.opts.ExplicitHome && !strings.HasPrefix(filepath.Clean(prefix), filepath.Clean(requestedHome)+string(os.PathSeparator)) {
		r.Status = "deferred-home"
		r.Detail = "existing npm prefix belongs outside requested home; preserve it"
		return r
	}
	if err := e.installBinary(ctx, "gsd-pi", target, path, provider, prefix, spec); err != nil {
		r.Status = "failed"
		r.Detail = err.Error()
		return r
	}
	out, err := e.run(ctx, e.find("gsd"), "--version")
	after := versionInOutput.FindString(out)
	if err != nil || after != target {
		r.Status = "failed"
		r.Detail = "GSD-pi version verification failed"
		return r
	}
	r.Installed = after
	r.Status = "installed"
	e.record("gsd-pi", "npm", e.find("gsd"), after, r.Status)
	return r
}

func (e *Engine) askillBinary() string {
	for _, path := range []string{
		filepath.Join(e.opts.HomeDir, ".local", "bin", "askill"),
		filepath.Join(e.FamilyRoot(), "askill", "current", "bin", "askill"),
	} {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
			return path
		}
	}
	return e.find("askill")
}

// askillBunMissing is the next step when askill resolves but its bun runtime
// does not. askill starts with #!/usr/bin/env bun, so running it would only
// fail with exit 127 and a stderr line dot keeps private.
const askillBunMissing = "askill runs on bun, which is not on PATH; install bun, then rerun dot ai setup"

// resolveAskill returns the askill binary, or the reason it cannot run yet.
func (e *Engine) resolveAskill() (bin, missing string) {
	bin = e.askillBinary()
	if bin == "" {
		return "", "askill is required; run dot ai family install askill"
	}
	if e.find("bun") == "" {
		return "", askillBunMissing
	}
	return bin, ""
}

func (e *Engine) runAskill(ctx context.Context, bin string, args ...string) (string, error) {
	if err := e.validateProviderProfiles(); err != nil {
		return "", err
	}
	env := e.environment()
	if e.opts.ExplicitHome {
		env = slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(entry, "JCODE_HOME=") })
		for _, key := range []string{"AGENTHUB_HOME", "PI_CODING_AGENT_DIR", "QWEN_HOME", "GEMINI_CLI_HOME"} {
			env = setEnv(env, key, "")
		}
	}
	out, err := e.exec(ctx, command{Path: bin, Args: args, Dir: e.opts.HomeDir, Env: env, JSONStdout: true})
	if err != nil {
		var diagnostic *jsonCommandFailure
		if !errors.As(err, &diagnostic) || diagnostic.Next == "" {
			err = fmt.Errorf("%w; run askill doctor", err)
		}
	}
	return out, err
}

func (e *Engine) askillTargets(ctx context.Context, bin string) ([]string, error) {
	out, err := e.runAskill(ctx, bin, "capabilities", "--json")
	if err != nil {
		return nil, fmt.Errorf("read askill capabilities: %w", err)
	}
	var capabilities struct {
		SchemaVersion int      `json:"schemaVersion"`
		Targets       []string `json:"targets"`
		SelectedSync  bool     `json:"selectedSync"`
		List          bool     `json:"list"`
	}
	if json.Unmarshal([]byte(out), &capabilities) != nil || capabilities.SchemaVersion != 2 ||
		!capabilities.SelectedSync || !capabilities.List || len(capabilities.Targets) == 0 {
		return nil, errors.New("installed askill lacks the selected skill federation contract; run dot ai family update askill")
	}
	return capabilities.Targets, nil
}

// SkillChoices lists installable names from the same provider used for selected setup.
func (e *Engine) SkillChoices(ctx context.Context) ([]string, error) {
	bin, missing := e.resolveAskill()
	if missing != "" {
		return nil, errors.New(missing)
	}
	if _, err := e.askillTargets(ctx, bin); err != nil {
		return nil, err
	}
	out, err := e.runAskill(ctx, bin, "list", "--json")
	if err != nil {
		return nil, err
	}
	var records []struct {
		Name        string `json:"name"`
		Installable bool   `json:"installable"`
	}
	if err := json.Unmarshal([]byte(out), &records); err != nil || records == nil {
		return nil, errors.New("askill returned an incompatible skill list; run dot ai family update askill")
	}
	var names []string
	for _, record := range records {
		if record.Installable && record.Name != "" && !slices.Contains(names, record.Name) {
			names = append(names, record.Name)
		}
	}
	return names, nil
}

func (e *Engine) skills(ctx context.Context, s config.AIToolingConfig, op Operation) ItemResult {
	r := ItemResult{ID: "shared-skills", Kind: "skills"}
	bin, missing := e.resolveAskill()
	if missing != "" {
		r.Status = "deferred-prerequisite"
		r.Detail = missing
		return r
	}
	if len(s.Agents) == 0 {
		r.Status = "deferred-no-agent"
		r.Detail = "no selected agent destinations"
		return r
	}
	targets, err := e.askillTargets(ctx, bin)
	if err != nil {
		r.Status = "deferred-askill-capability"
		r.Detail = err.Error()
		return r
	}
	for _, agent := range s.Agents {
		if !slices.Contains(targets, agent) {
			r.Status = "deferred-askill-capability"
			r.Detail = fmt.Sprintf("askill does not support selected target %s (advertised targets: %s); remove %s from modules.ai.tooling.agents and from modules.ai.skills.tools if listed there", agent, strings.Join(targets, ", "), agent)
			return r
		}
	}
	mode := "preview"
	if op != Inspect && !e.opts.DryRun {
		mode = "apply"
	}
	changed := false
	var completed []string
	incomplete := func() ItemResult {
		if len(completed) > 0 {
			r.Status = "partial"
			r.Detail = "askill completed setup for " + strings.Join(completed, ", ") + ". " + r.Detail
		}
		return r
	}
	for _, agent := range s.Agents {
		args := []string{"setup", agent, "--skills", strings.Join(s.Skills, ","), "--json"}
		if mode == "apply" {
			args = append(args, "--apply")
		}
		out, runErr := e.runAskill(ctx, bin, args...)
		var report skillSyncReport
		decoded := json.Unmarshal([]byte(out), &report) == nil
		if decoded && report.Mode == mode {
			if i := slices.IndexFunc(report.Rows, func(row skillSyncRow) bool { return row.Change == "refused" }); i >= 0 {
				row := report.Rows[i]
				r.Status = "deferred-skill-conflict"
				r.Detail = "askill refused selected skill setup for " + agent
				if row.Code != "" {
					r.Detail += " (" + row.Code + ")"
				}
				if row.Reason != "" {
					r.Detail += ": " + row.Reason
				}
				next := row.Next
				if next == "" {
					next = "run askill doctor"
				}
				r.Detail += "; next: " + next
				if mode == "apply" {
					var appliedSkills []string
					for _, result := range report.Rows {
						if result.Host == agent && (result.Change == "add" || result.Change == "replace") &&
							slices.Contains(s.Skills, result.Name) && !slices.Contains(appliedSkills, result.Name) {
							appliedSkills = append(appliedSkills, result.Name)
						}
					}
					if len(appliedSkills) > 0 {
						r.Status = "partial"
						r.Detail = "askill applied skills for " + agent + " (" + strings.Join(appliedSkills, ", ") + "). " + r.Detail
					}
				}
				return incomplete()
			}
		}
		if runErr != nil {
			r.Status = "failed"
			r.Detail = fmt.Sprintf("askill selected skill setup failed for %s: %v", agent, runErr)
			return incomplete()
		}
		if !decoded || !report.valid(agent, mode, s.Skills) {
			r.Status = "unknown"
			r.Detail = "askill returned an incomplete or incompatible setup report for " + agent + "; run dot ai family update askill"
			return incomplete()
		}
		if mode == "apply" {
			completed = append(completed, agent)
		}
		changed = changed || slices.ContainsFunc(report.Rows, func(row skillSyncRow) bool {
			return row.Change != "unchanged"
		})
	}
	switch {
	case mode == "apply":
		r.Status = "applied"
	case e.opts.DryRun:
		r.Status = "planned"
	case changed:
		r.Status = "missing"
	default:
		r.Status = "up-to-date"
	}
	r.Detail = "askill reported selected skill setup in " + mode + " mode"
	return r
}

type skillSyncReport struct {
	Mode string         `json:"mode"`
	Rows []skillSyncRow `json:"rows"`
}

type skillSyncRow struct {
	Host   string `json:"host"`
	Name   string `json:"name"`
	Change string `json:"change"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
	Next   string `json:"next"`
}

func (r skillSyncReport) valid(agent, mode string, skills []string) bool {
	if r.Mode != mode || r.Rows == nil || len(r.Rows) != len(skills) {
		return false
	}
	seen := make(map[string]bool, len(skills))
	for _, row := range r.Rows {
		if row.Host != agent || !slices.Contains(skills, row.Name) || seen[row.Name] {
			return false
		}
		switch row.Change {
		case "add", "replace", "unchanged":
		default:
			return false
		}
		seen[row.Name] = true
	}
	return true
}

func (e *Engine) gsdManifest(ctx context.Context, root, agent string) (string, bool) {
	skillsRoot := filepath.Join(root, "skills")
	// Query the installed native layout resolver; Codex's shared skills root is
	// deliberately different from CODEX_HOME, including Orca profiles.
	if agent == "codex" {
		node := e.find("node")
		script := filepath.Join(root, "gsd-core", "bin", "gsd-tools.cjs")
		if node != "" && pathExists(script) {
			out, err := e.run(ctx, node, script, "query", "skills-root", "codex", "--raw")
			if err != nil {
				return "", false
			}
			skillsRoot = strings.TrimSpace(out)
			if !filepath.IsAbs(skillsRoot) {
				return "", false
			}
		} else if pathExists(filepath.Join(root, "gsd-file-manifest.json")) {
			return "", false
		}
	}
	return gsdManifestAt(root, skillsRoot)
}

func (e *Engine) pluginOtherSource(ctx context.Context, agent, name, selector string) bool {
	if agent == "claude" {
		var doc struct{ Plugins map[string]json.RawMessage }
		b, err := os.ReadFile(filepath.Join(e.profile(agent), "plugins", "installed_plugins.json"))
		if err != nil {
			return false
		}
		if json.Unmarshal(b, &doc) != nil {
			return true
		}
		for id := range doc.Plugins {
			if strings.HasPrefix(id, name+"@") && id != selector {
				return true
			}
		}
		return false
	}
	bin := e.find(agent)
	if bin == "" {
		return false
	}
	out, err := e.run(ctx, bin, "plugin", "list", "--json")
	if err != nil {
		return true
	}
	var doc struct {
		Installed []struct {
			PluginID string `json:"pluginId"`
			Name     string
		}
	}
	if json.Unmarshal([]byte(out), &doc) != nil {
		return true
	}
	for _, p := range doc.Installed {
		if p.Name == name && p.PluginID != selector {
			return true
		}
	}
	return false
}

func (e *Engine) pluginCandidateVersion(ctx context.Context, agent string, spec pluginSpec) string {
	if agent == "codex" {
		bin := e.find(agent)
		if bin == "" {
			return ""
		}
		out, err := e.run(ctx, bin, "plugin", "list", "--available", "--json")
		if err != nil {
			return ""
		}
		type plugin struct {
			PluginID string `json:"pluginId"`
			Version  string
		}
		var doc struct{ Installed, Available []plugin }
		if json.Unmarshal([]byte(out), &doc) != nil {
			return ""
		}
		for _, p := range append(doc.Available, doc.Installed...) {
			if p.PluginID == spec.selector {
				return p.Version
			}
		}
		return ""
	}
	root := filepath.Join(e.profile(agent), "plugins", "marketplaces", spec.market)
	var doc struct {
		Plugins []struct {
			Name, Version string
			Source        json.RawMessage
		}
	}
	b, err := os.ReadFile(filepath.Join(root, ".claude-plugin", "marketplace.json"))
	if err != nil || json.Unmarshal(b, &doc) != nil {
		return ""
	}
	for _, p := range doc.Plugins {
		if p.Name != strings.Split(spec.selector, "@")[0] {
			continue
		}
		var source string
		if json.Unmarshal(p.Source, &source) != nil || filepath.IsAbs(source) {
			return ""
		}
		source = filepath.Clean(source)
		if source == ".." || strings.HasPrefix(source, "../") {
			return ""
		}
		var manifest struct{ Version string }
		b, err = os.ReadFile(filepath.Join(root, source, ".claude-plugin", "plugin.json"))
		if err == nil && json.Unmarshal(b, &manifest) == nil && manifest.Version != "" {
			return manifest.Version
		}
		return p.Version
	}
	return ""
}

// pluginStepFailed names the native plugin step that failed and, for Claude,
// the profile and the commands that show why: a marketplace policy or Git
// access to the source can block any step.
func (e *Engine) pluginStepFailed(r *ItemResult, agent string, args []string, err error) {
	r.Status = "failed"
	step := agent + " " + strings.Join(args, " ")
	if agent == "codex" {
		r.Detail = fmt.Sprintf("%s failed in the Codex home %s (%v); Git access to the source can block it. Check the marketplaces with %sCODEX_HOME=%s codex plugin marketplace list, fix access to the source, then rerun", step, e.profile("codex"), err, e.SuiteCommandPrefix(), doctorShellQuote(e.profile("codex")))
		return
	}
	if agent != "claude" {
		r.Detail = fmt.Sprintf("%s failed (%v)", step, err)
		return
	}
	r.Detail = fmt.Sprintf("%s failed in the Claude Code profile %s (%v); a marketplace policy or Git access to the source can block it. Check the marketplaces with %s and the installed plugins with %s, then rerun", step, e.profile("claude"), err, e.claudePluginCommand("marketplace list"), e.claudePluginCommand("list --json"))
}

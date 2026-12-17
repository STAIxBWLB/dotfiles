package aitooling

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func writeClaudePlugins(t *testing.T, e *Engine, body string) {
	t.Helper()
	p := filepath.Join(e.profile("claude"), "plugins", "installed_plugins.json")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func findItem(t *testing.T, r Report, id string) ItemResult {
	t.Helper()
	for _, item := range r.Items {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("no item %s in %+v", id, r.Items)
	return ItemResult{}
}

func TestRulesPluginConflictNamesBoth(t *testing.T) {
	err := RulesPluginConflict(config.AIToolingConfig{Tools: []string{"alean", "ponytail"}})
	if err == nil || !strings.Contains(err.Error(), "alean") || !strings.Contains(err.Error(), "ponytail") {
		t.Fatalf("got %v", err)
	}
	for _, tools := range [][]string{{"alean"}, {"ponytail"}, {"alean", "ocr"}} {
		if err := RulesPluginConflict(config.AIToolingConfig{Tools: tools}); err != nil {
			t.Fatalf("%v refused: %v", tools, err)
		}
	}
}

// A saved selection with both rules plugins is reported, and neither plugin changes.
func TestSavedRulesPluginConflictIsReportedNotChanged(t *testing.T) {
	e := testEngine(t)
	e.opts.DryRun = true
	s := config.AIToolingConfig{Agents: []string{"claude"}, Tools: []string{"ponytail", "alean"}}
	r, err := e.Run(context.Background(), s, Ensure)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alean/claude", "ponytail/claude"} {
		if item := findItem(t, r, id); item.Status != "deferred-conflict" || !strings.Contains(item.Detail, "ponytail") {
			t.Fatalf("%s = %+v", id, item)
		}
	}
}

// A conflict still reports the installed plugin versions it leaves alone.
func TestSavedConflictKeepsInstalledVersions(t *testing.T) {
	e := testEngine(t)
	writeClaudePlugins(t, e, `{"plugins":{"alean@agent-lean":[{"scope":"user","version":"0.4.0","installPath":"/a"}],"ponytail@ponytail":[{"scope":"user","version":"1.2.0","installPath":"/p"}]}}`)
	r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"claude"}, Tools: []string{"ponytail", "alean"}}, Inspect)
	if err != nil {
		t.Fatal(err)
	}
	if a := findItem(t, r, "alean/claude"); a.Status != "deferred-conflict" || a.Installed != "0.4.0" {
		t.Fatalf("alean/claude = %+v", a)
	}
	if p := findItem(t, r, "ponytail/claude"); p.Status != "deferred-conflict" || p.Installed != "1.2.0" {
		t.Fatalf("ponytail/claude = %+v", p)
	}
}

// Switching rules plugins with --tools drops the old id from the selection,
// but its plugin stays enabled in the profile: the new one waits for a disable.
func TestEnabledOtherRulesPluginBlocksTheSwitch(t *testing.T) {
	for _, tc := range []struct{ selected, enabled, item string }{
		{"alean", "ponytail@ponytail", "alean/claude"},
		{"ponytail", "alean@agent-lean", "ponytail/claude"},
	} {
		e := testEngine(t)
		e.opts.DryRun = true
		writeClaudeSettings(t, e, `{"enabledPlugins":{"`+tc.enabled+`":true}}`)
		r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"claude"}, Tools: []string{tc.selected}}, Ensure)
		if err != nil {
			t.Fatal(err)
		}
		item := findItem(t, r, tc.item)
		if item.Status != "deferred-conflict" || !strings.Contains(item.Detail, "claude plugin disable "+tc.enabled+" --scope user") {
			t.Fatalf("%s = %+v", tc.item, item)
		}
	}
}

func writeClaudeSettings(t *testing.T, e *Engine, body string) {
	t.Helper()
	settings := filepath.Join(e.profile("claude"), "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// A Suite launcher takes a lease even for --version, and asuite itself may be
// one, so status reads the version link in the launcher's own store and runs
// nothing. A store under another home is the one the link points into.
func TestAleanVersionFromSuiteLauncherRunsNothing(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = true
	store := filepath.Join(e.opts.HomeDir, ".agenthub", "suite")
	launcher := filepath.Join(store, "bin", ".asuite-launcher")
	for _, dir := range []string{filepath.Dir(launcher), filepath.Join(store, "pkgs", "alean", "0.5.0"), filepath.Join(e.opts.HomeDir, ".local", "bin")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(launcher, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("0.5.0", filepath.Join(store, "pkgs", "alean", "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(launcher, filepath.Join(e.opts.HomeDir, ".local", "bin", "alean")); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, store)
	e.exec = func(_ context.Context, c command) (string, error) {
		t.Fatalf("status ran %s", commandDiagnostic(c))
		return "", nil
	}
	r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"codex"}, Tools: []string{"alean"}}, Inspect)
	if err != nil {
		t.Fatal(err)
	}
	if b := findItem(t, r, "alean"); b.Status != "installed" || b.Installed != "0.5.0" {
		t.Fatalf("binary = %+v", b)
	}
	if after := snapshotTree(t, store); after != before {
		t.Fatalf("store changed:\n%s\n---\n%s", before, after)
	}
	// Without Claude there is no plugin to reconcile and nothing is deferred.
	for _, item := range r.Items {
		if strings.HasPrefix(item.ID, "alean/") || strings.HasPrefix(item.Status, "deferred") {
			t.Fatalf("items = %+v", r.Items)
		}
	}
}

func snapshotTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	if err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		b.WriteString(p + " " + info.Mode().String() + "\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The Claude plugin runs a standalone install under the data home ahead of
// PATH, so status reports that binary and says dot ai family does not own it.
func TestAleanStatusPrefersTheStandaloneThePluginRuns(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = true
	standalone := filepath.Join(e.opts.HomeDir, ".local", "share", "alean", "bin", "alean")
	if err := os.MkdirAll(filepath.Dir(standalone), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(standalone, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	fakeBinary(t, e, "alean")
	e.exec = func(_ context.Context, c command) (string, error) {
		if c.Path != standalone {
			t.Fatalf("unexpected command %s", commandDiagnostic(c))
		}
		return "alean 0.4.8\n", nil
	}
	r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"claude"}, Tools: []string{"alean"}}, Inspect)
	if err != nil {
		t.Fatal(err)
	}
	if b := findItem(t, r, "alean"); b.Installed != "0.4.8" || !strings.Contains(b.Detail, "standalone install at "+standalone) {
		t.Fatalf("binary = %+v", b)
	}
}

// Reselecting alean turns a plugin the profile disabled back on.
func TestDisabledAleanPluginIsEnabled(t *testing.T) {
	e := testEngine(t)
	e.opts.DryRun = true
	writeClaudePlugins(t, e, `{"plugins":{"alean@agent-lean":[{"scope":"user","version":"0.5.0","installPath":"/fixture"}]}}`)
	writeClaudeSettings(t, e, `{"enabledPlugins":{"alean@agent-lean":false}}`)
	e.exec = func(_ context.Context, c command) (string, error) { return "", os.ErrNotExist }
	plugin := ItemResult{ID: "alean/claude", Installed: "0.5.0", Status: "installed"}
	e.enableAleanPlugin(context.Background(), &plugin, Ensure)
	if plugin.Status != "planned" || !strings.Contains(plugin.Detail, "claude plugin enable alean@agent-lean --scope user") {
		t.Fatalf("dry run = %+v", plugin)
	}
	plugin = ItemResult{ID: "alean/claude", Installed: "0.5.0", Status: "installed"}
	e.enableAleanPlugin(context.Background(), &plugin, Inspect)
	if plugin.Status != "disabled" {
		t.Fatalf("inspect = %+v", plugin)
	}

	e.opts.DryRun = false
	claude := fakeBinary(t, e, "claude")
	e.exec = func(_ context.Context, c command) (string, error) {
		if c.Path != claude || strings.Join(c.Args, " ") != "plugin enable alean@agent-lean --scope user" {
			t.Fatalf("unexpected command %s", commandDiagnostic(c))
		}
		writeClaudeSettings(t, e, `{"enabledPlugins":{"alean@agent-lean":true}}`)
		return "", nil
	}
	plugin = ItemResult{ID: "alean/claude", Installed: "0.5.0", Status: "installed"}
	e.enableAleanPlugin(context.Background(), &plugin, Ensure)
	if plugin.Status != "pending-trust" {
		t.Fatalf("apply = %+v", plugin)
	}
}

// An unreadable profile leaves the enabled state unknown, so the switch waits.
func TestUnreadableClaudeSettingsBlocksTheSwitch(t *testing.T) {
	e := testEngine(t)
	e.opts.DryRun = true
	writeClaudeSettings(t, e, `{not json`)
	r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"claude"}, Tools: []string{"alean"}}, Ensure)
	if err != nil {
		t.Fatal(err)
	}
	if p := findItem(t, r, "alean/claude"); p.Status != "deferred-conflict" || !strings.Contains(p.Detail, "cannot read") {
		t.Fatalf("plugin = %+v", p)
	}
}

// With an explicit home the printed remedy names that home's profile.
func TestRulesConflictRemedyTargetsTheSelectedProfile(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = true
	e.opts.DryRun = true
	writeClaudeSettings(t, e, `{"enabledPlugins":{"ponytail@ponytail":true}}`)
	r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"claude"}, Tools: []string{"alean"}}, Ensure)
	if err != nil {
		t.Fatal(err)
	}
	p := findItem(t, r, "alean/claude")
	if !strings.Contains(p.Detail, "HOME="+doctorShellQuote(e.opts.HomeDir)) || !strings.Contains(p.Detail, "CLAUDE_CONFIG_DIR="+doctorShellQuote(e.profile("claude"))+" claude plugin disable ponytail@ponytail --scope user") {
		t.Fatalf("plugin = %+v", p)
	}
}

func TestAleanStatusShowsBinaryAndPluginVersions(t *testing.T) {
	e := testEngine(t)
	bin := fakeBinary(t, e, "alean")
	e.exec = func(_ context.Context, c command) (string, error) {
		if c.Path != bin || len(c.Args) != 1 || c.Args[0] != "--version" {
			t.Fatalf("unexpected command %s", commandDiagnostic(c))
		}
		return "alean 0.5.0\n", nil
	}
	writeClaudePlugins(t, e, `{"plugins":{"alean@agent-lean":[{"scope":"user","version":"0.4.0","installPath":"/fixture"}]}}`)
	r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"claude"}, Tools: []string{"alean"}}, Inspect)
	if err != nil {
		t.Fatal(err)
	}
	if b := findItem(t, r, "alean"); b.Installed != "0.5.0" {
		t.Fatalf("binary = %+v", b)
	}
	p := findItem(t, r, "alean/claude")
	if p.Installed != "0.4.0" || !strings.Contains(p.Detail, "plugin 0.4.0 differs from binary 0.5.0") {
		t.Fatalf("plugin = %+v", p)
	}
}

func TestAleanDryRunShowsClaudePluginCommands(t *testing.T) {
	e := testEngine(t)
	e.opts.DryRun = true
	r, err := e.Run(context.Background(), config.AIToolingConfig{Agents: []string{"claude", "codex"}, Tools: []string{"alean"}}, Ensure)
	if err != nil {
		t.Fatal(err)
	}
	p := findItem(t, r, "alean/claude")
	for _, want := range []string{"claude plugin marketplace add STAIxBWLB/agent-lean", "claude plugin install alean@agent-lean --scope user"} {
		if p.Status != "planned" || !strings.Contains(p.Detail, want) {
			t.Fatalf("plugin = %+v, want %q", p, want)
		}
	}
	for _, item := range r.Items {
		if item.ID == "alean/codex" {
			t.Fatalf("alean has no Codex plugin: %+v", item)
		}
	}
	if b := findItem(t, r, "alean"); b.Status != "missing" || !strings.Contains(b.Detail, "dot ai family") {
		t.Fatalf("binary = %+v", b)
	}
}

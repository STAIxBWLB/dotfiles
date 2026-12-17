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

package module

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/template"
)

// Legacy configs may still carry modules.ai.skills.enabled: true. The AI
// module must ignore it. askill deploys new selected skill links and Maru
// retains its existing links until maru#668. Check and Apply leave those
// targets to their owners.
func TestAIModuleIgnoresLegacySkillsConfig(t *testing.T) {
	home := t.TempDir()
	// A configured source skill with no target symlink — the old code would
	// have reported a "apply skills SSOT" change and created the symlink.
	ssot := filepath.Join(home, ".maru", "skills")
	if err := os.MkdirAll(filepath.Join(ssot, "vault-extract"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ssot, "vault-extract", "SKILL.md"), []byte("# Vault Extract\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rc := &RunContext{
		Config: &config.Config{Modules: config.ModulesConfig{AI: config.AIConfig{
			Enabled: true,
			Skills: config.AISkillsConfig{
				Enabled:  true,
				Provider: "maru",
				Tools:    []string{"claude"},
			},
		}}},
		Runner:   dotexec.NewRunner(false, slog.Default()),
		Template: template.NewEngine(),
		HomeDir:  home,
	}

	res, err := (&AIModule{}).Check(context.Background(), rc)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, c := range res.Changes {
		if strings.Contains(c.Description, "skills") || strings.Contains(c.Command, "skills") {
			t.Errorf("Check reported a skills change despite diagnose-only policy: %+v", c)
		}
	}

	if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude", "skills", "vault-extract")); !os.IsNotExist(err) {
		t.Fatalf("Apply created a skill symlink despite diagnose-only policy, stat err=%v", err)
	}
}

// Fresh machines enable modules.ai.agents_ssot by default, so the first
// `dot apply` must scaffold the SSOT instead of failing on a missing file.
func TestAIModuleScaffoldsAgentsSSOTOnFreshApply(t *testing.T) {
	home := t.TempDir()
	rc := &RunContext{
		Config: &config.Config{Modules: config.ModulesConfig{AI: config.AIConfig{
			Enabled:    true,
			AgentsSSOT: true,
		}}},
		Runner:   dotexec.NewRunner(false, slog.Default()),
		Template: template.NewEngine(),
		HomeDir:  home,
	}

	if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
		t.Fatalf("Apply on fresh home: %v", err)
	}
	ssot := filepath.Join(home, ".config", "dotfiles", "agents", "AGENTS.md")
	if _, err := os.Stat(ssot); err != nil {
		t.Fatalf("Apply did not scaffold agents SSOT: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "CLAUDE.md")); err != nil {
		t.Fatalf("Apply did not render scaffolded SSOT to claude target: %v", err)
	}
}

// Dry-run writes nothing, so a fresh home must complete without error and
// without creating the SSOT or any tool target.
func TestAIModuleFreshDryRunSkipsAgentsSSOT(t *testing.T) {
	home := t.TempDir()
	rc := &RunContext{
		Config: &config.Config{Modules: config.ModulesConfig{AI: config.AIConfig{
			Enabled:    true,
			AgentsSSOT: true,
		}}},
		Runner:   dotexec.NewRunner(true, slog.Default()),
		Template: template.NewEngine(),
		HomeDir:  home,
		DryRun:   true,
	}

	if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
		t.Fatalf("dry-run Apply on fresh home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "dotfiles", "agents", "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created agents SSOT, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "CLAUDE.md")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created claude target, stat err=%v", err)
	}
}

func TestAIModuleLeavesFamilyInstructionBlocksUnchanged(t *testing.T) {
	home := t.TempDir()
	ssotDir := filepath.Join(home, ".config", "dotfiles", "agents")
	if err := os.MkdirAll(ssotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(ssotDir, "AGENTS.md")
	body := "# rules\n\n<!-- dotfiles:amem:start -->\ntext from asuite\n<!-- dotfiles:amem:end -->\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rc := &RunContext{
		Config:   &config.Config{Modules: config.ModulesConfig{AI: config.AIConfig{Enabled: true, AgentsSSOT: true}}},
		Runner:   dotexec.NewRunner(false, slog.Default()),
		Template: template.NewEngine(),
		HomeDir:  home,
	}
	if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != body {
		t.Fatalf("dot apply modified family instructions: %q, %v", got, err)
	}
}

func TestAIModuleManagesPrivateClaudeHookSources(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	sourceDir := filepath.Join(home, ".config", "dotfiles", "claude", "hooks")
	source := "#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=5\ncat >/dev/null\n"
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "fixture.sh"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	extraDir := filepath.Join(home, "Orca Profile")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extraSettings := filepath.Join(extraDir, "settings.json")
	if err := os.WriteFile(extraSettings, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deployed := filepath.Join(home, ".claude", "hooks", "fixture.sh")
	if err := os.MkdirAll(filepath.Dir(deployed), 0o755); err != nil {
		t.Fatal(err)
	}
	handEdit := "#!/bin/sh\necho local edit\n"
	if err := os.WriteFile(deployed, []byte(handEdit), 0o755); err != nil {
		t.Fatal(err)
	}
	rc := &RunContext{
		Config: &config.Config{Modules: config.ModulesConfig{AI: config.AIConfig{
			Enabled:          true,
			ClaudeConfigDirs: []string{extraDir},
		}}},
		Runner:   dotexec.NewRunner(false, slog.Default()),
		Template: template.NewEngine(),
		HomeDir:  home,
	}

	check, err := (&AIModule{}).Check(context.Background(), rc)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	commands := map[string]int{}
	for _, change := range check.Changes {
		commands[change.Command]++
	}
	if commands["dot ai hooks apply"] != 2 || commands["dot ai hooks apply --force"] != 1 {
		t.Fatalf("hook changes = %#v; want two ordinary applies and one forced apply", commands)
	}

	// A refused script stops the hooks apply (all-or-nothing): the error names
	// the path and its remedy, and no settings file gains an entry.
	_, err = (&AIModule{}).Apply(context.Background(), rc)
	var stop *aisettings.ClaudeHooksBlockedError
	if !errors.As(err, &stop) || !strings.Contains(err.Error(), deployed+" differs from its source") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("Apply err = %v; want a hooks refusal naming %s", err, deployed)
	}
	settings, err := os.ReadFile(extraSettings)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(settings), "# dot-hook:") {
		t.Fatalf("settings gained hook entries despite the refusal: %s", settings)
	}
	if got, err := os.ReadFile(deployed); err != nil || string(got) != handEdit {
		t.Fatalf("hand-edited deployment changed: %q, %v", got, err)
	}
}

package module

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

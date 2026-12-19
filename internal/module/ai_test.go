package module

import (
	"context"
	"errors"
	"fmt"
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

func TestAIModuleGrokRemovalMessages(t *testing.T) {
	home := t.TempDir()
	rc := aiModuleContext(home, true)
	rc.Config.Modules.AI.AgentsSSOT = true
	m := aisettings.NewAgentsManager(rc.Runner, home, true)
	if err := os.MkdirAll(m.SSOTDirPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	block := "<!-- dotfiles:asuite:alean:start -->\nrules\n<!-- dotfiles:asuite:alean:end -->\n"
	if err := os.WriteFile(m.SSOTPath(), []byte(block), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Apply(aisettings.ApplyOptions{Tools: []string{"grok"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.SSOTPath(), []byte("common\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, _ := m.TargetPath("grok")
	mod := &AIModule{}
	check, err := mod.Check(context.Background(), rc)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, change := range check.Changes {
		if change.Command == "dot ai agents apply --tool grok" {
			found = change.Description == "remove obsolete Grok rules "+rules
		}
	}
	if !found {
		t.Errorf("missing pending removal: %+v", check.Changes)
	}
	for _, dry := range []bool{true, false} {
		rc.DryRun = dry
		rc.Runner = dotexec.NewRunner(dry, slog.Default())
		res, err := mod.Apply(context.Background(), rc)
		if err != nil {
			t.Fatal(err)
		}
		want := "removed obsolete Grok rules " + rules
		if dry {
			want = "would remove obsolete Grok rules " + rules
		}
		got := strings.Join(res.Messages, "\n")
		if !strings.Contains(got, want) || strings.Contains(got, "applied agents SSOT to "+rules) {
			t.Errorf("expected %q, got %s", want, got)
		}
	}
}

func TestAIModuleSharedFile(t *testing.T) {
	home := t.TempDir()
	rc := aiModuleContext(home, true)
	rc.Config.Modules.AI.AgentsSSOT = true
	m := aisettings.NewAgentsManager(rc.Runner, home, true)
	if _, err := m.Init(aisettings.InitOptions{}); err != nil {
		t.Fatal(err)
	}
	claude, _ := m.TargetPath("claude")
	codex, _ := m.TargetPath("codex")
	if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(codex, claude); err != nil {
		t.Fatal(err)
	}
	res, err := (&AIModule{}).Check(t.Context(), rc)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, c := range res.Changes {
		if strings.Contains(c.Description, "shared-file") {
			found++
			if c.Command != "" || !strings.Contains(c.Description, claude) || !strings.Contains(c.Description, codex) {
				t.Errorf("expected both paths and no command: %+v", c)
			}
		}
		if c.Command == "dot ai agents apply --tool claude" || c.Command == "dot ai agents apply --tool codex" {
			t.Errorf("single-agent apply cannot repair the link: %s", c.Command)
		}
	}
	if found != 2 {
		t.Errorf("got %d shared-file rows, want 2", found)
	}
}

func TestAIModuleInvalidAgentSource(t *testing.T) {
	rc := &RunContext{
		Config:       &config.Config{Modules: config.ModulesConfig{AI: config.AIConfig{Enabled: true, AgentsSSOT: true}}},
		Runner:       dotexec.NewRunner(false, slog.Default()),
		Template:     template.NewEngine(),
		HomeDir:      t.TempDir(),
		ExplicitHome: true,
	}
	ssot := aisettings.NewAgentsManager(rc.Runner, rc.HomeDir, true).SSOTPath()
	if err := os.Mkdir(filepath.Join(rc.HomeDir, ".grok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(ssot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ssot, []byte("<!-- dotfiles:asuite:alean:start -->\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := (&AIModule{}).Check(context.Background(), rc)
	if err != nil {
		t.Fatal(err)
	}
	invalid := map[string]int{}
	var codex bool
	for _, change := range res.Changes {
		if change.Command == "dot ai agents apply --tool claude" || change.Command == "dot ai agents apply --tool grok" {
			t.Error("a single-agent apply cannot repair the shared source")
		}
		if change.Command == "dot ai agents apply --tool codex" {
			codex = true
		}
		if strings.Contains(change.Description, "source-invalid") {
			if change.Command != "" {
				t.Errorf("invalid source should have no apply command: %+v", change)
			}
			id, _, _ := strings.Cut(change.Description, " ")
			invalid[id]++
			for _, want := range []string{ssot, "alean", "edit"} {
				if !strings.Contains(change.Description, want) {
					t.Errorf("missing %q in %s", want, change.Description)
				}
			}
		}
	}
	if len(invalid) != 2 || invalid["claude"] != 1 || invalid["grok"] != 1 || !codex {
		t.Fatalf("expected Claude and Grok repair steps and ordinary Codex drift: %+v", res.Changes)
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

// liveClaudeProfileSettings stands in for a live Claude profile: the keys
// dot's settings.json template never writes.
const liveClaudeProfileSettings = `{
  "enabledPlugins": {"market@repo": true},
  "hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "echo profile"}]}]},
  "statusLine": {"type": "command", "command": "echo status"}
}
`

func seedClaudeProfileSettings(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(liveClaudeProfileSettings), 0o644); err != nil {
		t.Fatal(err)
	}
}

func aiModuleContext(home string, explicit bool) *RunContext {
	return &RunContext{
		Config: &config.Config{Modules: config.ModulesConfig{AI: config.AIConfig{
			Enabled: true,
		}}},
		Runner:       dotexec.NewRunner(false, slog.Default()),
		Template:     template.NewEngine(),
		HomeDir:      home,
		ExplicitHome: explicit,
	}
}

// claudeProfileLayout is one profile dot has to leave alone: the profile's
// directory, how the run reaches it (the ambient variable, a
// modules.ai.claude_config_dirs entry, or the default ~/.claude under the
// home), and where the settings.json dot would render lands.
type claudeProfileLayout struct {
	dirs     []string // modules.ai.claude_config_dirs
	ambient  string   // CLAUDE_CONFIG_DIR; "" leaves it unset
	rendered string   // path dot would render settings.json to
	profile  string   // the directory whose settings.json must survive
	absent   bool     // the profile has not written its settings.json yet
}

// A profile dot never chose is still Claude Code's: the default profile under
// the selected home and every modules.ai.claude_config_dirs entry own their
// settings.json whether or not CLAUDE_CONFIG_DIR happens to name them, because
// rendering the template over one drops the enabledPlugins, hooks and
// statusLine keys dot's template does not carry.
func TestAIModuleLeavesEveryClaudeProfileSettingsAlone(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, home string) claudeProfileLayout
	}{
		{
			// The rendered directory is a symlink to the default profile, and
			// the variable names an unrelated third profile.
			name: "default profile reached through a symlinked directory",
			setup: func(t *testing.T, home string) claudeProfileLayout {
				profile := filepath.Join(home, ".claude")
				seedClaudeProfileSettings(t, filepath.Join(profile, "settings.json"))
				third := filepath.Join(home, "third-profile")
				seedClaudeProfileSettings(t, filepath.Join(third, "settings.json"))
				rendered := filepath.Join(home, ".config", "claude")
				if err := os.MkdirAll(filepath.Dir(rendered), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(profile, rendered); err != nil {
					t.Fatal(err)
				}
				return claudeProfileLayout{
					ambient:  third,
					rendered: filepath.Join(rendered, "settings.json"),
					profile:  profile,
				}
			},
		},
		{
			name: "profile listed in claude_config_dirs",
			setup: func(t *testing.T, home string) claudeProfileLayout {
				profile := filepath.Join(home, "Orca Profile")
				seedClaudeProfileSettings(t, filepath.Join(profile, "settings.json"))
				return claudeProfileLayout{
					dirs:     []string{profile},
					rendered: symlinkClaudeProfileSettings(t, home, profile),
					profile:  profile,
				}
			},
		},
		{
			// A profile Claude Code has created but not configured yet: the
			// rendered file is a link into it, so the write that follows would
			// create the profile's settings.json through the dangling link.
			name: "default profile whose settings file does not exist yet",
			setup: func(t *testing.T, home string) claudeProfileLayout {
				profile := filepath.Join(home, ".claude")
				if err := os.MkdirAll(profile, 0o755); err != nil {
					t.Fatal(err)
				}
				return claudeProfileLayout{
					rendered: symlinkClaudeProfileSettings(t, home, profile),
					profile:  profile,
					absent:   true,
				}
			},
		},
		{
			name: "listed profile written with a ~ spelling",
			setup: func(t *testing.T, home string) claudeProfileLayout {
				profile := filepath.Join(home, "Orca Profile")
				seedClaudeProfileSettings(t, filepath.Join(profile, "settings.json"))
				return claudeProfileLayout{
					dirs:     []string{"~/Orca Profile"},
					rendered: symlinkClaudeProfileSettings(t, home, profile),
					profile:  profile,
				}
			},
		},
		{
			// Orca creates its profiles without anything in the config naming
			// them, and the hooks manager registers hooks in each one.
			name: "profile Orca created under the selected home",
			setup: func(t *testing.T, home string) claudeProfileLayout {
				profile := filepath.Join(home, orcaProfilesDir, "p1", "home")
				seedClaudeProfileSettings(t, filepath.Join(profile, "settings.json"))
				return claudeProfileLayout{
					rendered: symlinkClaudeProfileSettings(t, home, profile),
					profile:  profile,
				}
			},
		},
		{
			name: "Orca profile whose settings file does not exist yet",
			setup: func(t *testing.T, home string) claudeProfileLayout {
				profile := filepath.Join(home, orcaProfilesDir, "p2", "home")
				if err := os.MkdirAll(profile, 0o755); err != nil {
					t.Fatal(err)
				}
				return claudeProfileLayout{
					rendered: symlinkClaudeProfileSettings(t, home, profile),
					profile:  profile,
					absent:   true,
				}
			},
		},
		{
			// The profile is `.claude`; the link names it `.CLAUDE`, and macOS
			// only reads the two as one directory when the volume does, so this
			// case runs there and skips elsewhere.
			name: "default profile spelled another case with no settings file yet",
			setup: func(t *testing.T, home string) claudeProfileLayout {
				profile := filepath.Join(home, ".claude")
				if err := os.MkdirAll(profile, 0o755); err != nil {
					t.Fatal(err)
				}
				alias := filepath.Join(home, ".CLAUDE")
				if _, err := os.Stat(alias); err != nil {
					t.Skipf("volume keeps case apart: %v", err)
				}
				return claudeProfileLayout{
					rendered: symlinkClaudeProfileSettings(t, home, alias),
					profile:  profile,
					absent:   true,
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, explicit := range []bool{true, false} {
				name := "ambient home"
				if explicit {
					name = "explicit home"
				}
				t.Run(name, func(t *testing.T) {
					home := t.TempDir()
					layout := tc.setup(t, home)
					t.Setenv("CLAUDE_CONFIG_DIR", layout.ambient)
					t.Setenv("XDG_CONFIG_HOME", "")
					rc := aiModuleContext(home, explicit)
					rc.Config.Modules.AI.ClaudeConfigDirs = layout.dirs

					res, err := (&AIModule{}).Check(context.Background(), rc)
					if err != nil {
						t.Fatalf("Check: %v", err)
					}
					for _, c := range res.Changes {
						if strings.Contains(c.Description, layout.rendered) {
							t.Fatalf("Check reported the profile's settings as pending: %+v", c)
						}
					}

					if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
						t.Fatalf("Apply: %v", err)
					}
					profileSettings := filepath.Join(layout.profile, "settings.json")
					if layout.absent {
						if _, err := os.Stat(profileSettings); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("Apply created the profile's settings through the link: %v", err)
						}
						return
					}
					if got, err := os.ReadFile(profileSettings); err != nil || string(got) != liveClaudeProfileSettings {
						t.Fatalf("%s changed:\n%s\n%v", profileSettings, got, err)
					}
				})
			}
		})
	}
}

func TestAIModuleProtectedSettingsAliases(t *testing.T) {
	for _, name := range []string{"case-folding leaf", "distinct leaf", "chain", "directory link before dotdot"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			profile := filepath.Join(home, ".claude")
			hooks := filepath.Join(profile, "hooks")
			if err := os.MkdirAll(hooks, 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(profile, "settings.json")
			switch name {
			case "case-folding leaf", "distinct leaf":
				_, err := os.Stat(filepath.Join(profile, "HOOKS"))
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if name == "case-folding leaf" && err != nil {
					t.Skip("test volume distinguishes case")
				}
				if name == "distinct leaf" && err == nil {
					t.Skip("test volume folds case")
				}
				target = filepath.Join(profile, "SETTINGS.JSON")
			case "chain":
				target = settingsLinkChain(t, home, target, 8) // plus the rendered link
			case "directory link before dotdot":
				if err := os.MkdirAll(filepath.Join(home, ".config"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(hooks, filepath.Join(home, ".config", "active")); err != nil {
					t.Fatal(err)
				}
				target = "../active/../settings.json"
			}
			write := name == "distinct leaf"
			if name == "case-folding leaf" || write {
				// The probe must also work before the profile has any entries.
				if err := os.Remove(hooks); err != nil {
					t.Fatal(err)
				}
			}
			checkSettingsLink(t, home, target, write)
		})
	}
}

func TestAIModuleProtectedSettingsUnresolved(t *testing.T) {
	t.Run("cycle", func(t *testing.T) {
		checkSettingsLink(t, t.TempDir(), "settings.json", false)
	})
	t.Run("depth", func(t *testing.T) {
		home := t.TempDir()
		checkSettingsLink(t, home, settingsLinkChain(t, home, "other.json", 256), false)
	})
	t.Run("missing intermediate directory", func(t *testing.T) {
		checkSettingsLink(t, t.TempDir(), "missing/../settings.json", false)
	})
}

func settingsLinkChain(t *testing.T, home, target string, count int) string {
	t.Helper()
	for i := range count {
		link := filepath.Join(home, fmt.Sprintf("link-%d", i))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		target = link
	}
	return target
}

func checkSettingsLink(t *testing.T, home, target string, wantWrite bool) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	dest := filepath.Join(home, ".config", "claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dest); err != nil {
		t.Fatal(err)
	}
	rc := aiModuleContext(home, true)
	m := &AIModule{}
	res, err := m.Check(context.Background(), rc)
	if err != nil {
		t.Fatal(err)
	}
	pending := false
	for _, change := range res.Changes {
		if strings.Contains(change.Description, dest) {
			pending = true
		}
	}
	if pending != wantWrite {
		t.Errorf("Check pending = %t, want %t", pending, wantWrite)
	}
	if _, err := m.Apply(context.Background(), rc); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(dest); err != nil || got != target {
		t.Errorf("rendered link changed to %q: %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude", "settings.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Apply created the protected settings file: %v", err)
	}
	if wantWrite {
		if got, err := os.ReadFile(dest); err != nil || !strings.Contains(string(got), "autoCompact") {
			t.Errorf("missing render for distinct filename: %q, %v", got, err)
		}
	}
}

// symlinkClaudeProfileSettings points the rendered settings.json at a profile's
// file, the layout a profile directory registered elsewhere leaves behind.
func symlinkClaudeProfileSettings(t *testing.T, home, profileDir string) string {
	t.Helper()
	dest := filepath.Join(home, ".config", "claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(profileDir, "settings.json"), dest); err != nil {
		t.Fatal(err)
	}
	return dest
}

// A run that chose its home (--home or $DOTFILES_HOME) manages that home's
// profiles only: the invoking user's CLAUDE_CONFIG_DIR names someone else's
// profile, so dot still owns the file it would render there - and Check must
// say so, because the write that follows takes the file over.
func TestAIModuleTreatsAmbientProfileAccordingToTheChosenHome(t *testing.T) {
	cases := []struct {
		name     string
		explicit bool
	}{
		{name: "explicit home ignores the ambient profile", explicit: true},
		{name: "ambient profile is protected without an explicit home"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			profile := filepath.Join(home, "ambient-profile")
			seedClaudeProfileSettings(t, filepath.Join(profile, "settings.json"))
			dest := symlinkClaudeProfileSettings(t, home, profile)
			t.Setenv("CLAUDE_CONFIG_DIR", profile)
			t.Setenv("XDG_CONFIG_HOME", "")
			rc := aiModuleContext(home, tc.explicit)

			res, err := (&AIModule{}).Check(context.Background(), rc)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			pending := false
			for _, c := range res.Changes {
				if strings.Contains(c.Description, dest) {
					pending = true
				}
			}
			if pending != tc.explicit {
				t.Fatalf("Check reported %s as pending = %v, want %v", dest, pending, tc.explicit)
			}

			if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.explicit {
				if string(got) != liveClaudeProfileSettings {
					t.Fatalf("ambient home changed the profile's settings:\n%s", got)
				}
				return
			}
			if !strings.Contains(string(got), "autoCompact") || strings.Contains(string(got), "enabledPlugins") {
				t.Fatalf("explicit home did not take the file over:\n%s", got)
			}
		})
	}
}

// A relative $CLAUDE_CONFIG_DIR names a path in whatever directory dot was
// started from, not a profile the invoking user pointed at, so the ambient read
// takes an absolute path only and the file the template targets stays dot's.
// The variable here spells the profile correctly relative to the working
// directory, which is what a guard that accepted it would resolve.
func TestAIModuleIgnoresRelativeAmbientProfile(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, "ambient-profile")
	seedClaudeProfileSettings(t, filepath.Join(profile, "settings.json"))
	dest := symlinkClaudeProfileSettings(t, home, profile)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Base(profile))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Chdir(home)

	res, err := (&AIModule{}).Check(context.Background(), aiModuleContext(home, false))
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, c := range res.Changes {
		if strings.Contains(c.Description, dest) {
			return
		}
	}
	t.Fatalf("Check hid the render at %s behind a relative $CLAUDE_CONFIG_DIR: %+v", dest, res.Changes)
}

// A settings.json that is the live Claude profile belongs to Claude Code and
// its add-ons: a real apply must leave it alone, and Check must agree so
// --dry-run, dot diff and dot status do not report it as pending. These rows
// spell the profile through CLAUDE_CONFIG_DIR, so the run has no explicit home.
func TestAIModuleLeavesActiveClaudeProfileSettingsAlone(t *testing.T) {
	cases := []struct {
		name string
		// setup seeds the live profile and returns its directory and the path
		// dot would write.
		setup func(t *testing.T, home string) (profileDir, dest string)
	}{
		{
			name: "profile directory is the rendered directory",
			setup: func(t *testing.T, home string) (string, string) {
				dir := filepath.Join(home, ".config", "claude")
				seedClaudeProfileSettings(t, filepath.Join(dir, "settings.json"))
				return dir, filepath.Join(dir, "settings.json")
			},
		},
		{
			name: "profile directory is a symlinked spelling of the rendered directory",
			setup: func(t *testing.T, home string) (string, string) {
				dir := filepath.Join(home, ".config", "claude")
				seedClaudeProfileSettings(t, filepath.Join(dir, "settings.json"))
				alias := filepath.Join(home, "claude-profile")
				if err := os.Symlink(dir, alias); err != nil {
					t.Fatal(err)
				}
				return alias, filepath.Join(dir, "settings.json")
			},
		},
		{
			// A hard link is not a symlink, so this case is what pins the inode
			// comparison on a case-sensitive filesystem too.
			name: "rendered settings.json is a hard link to the profile's file",
			setup: func(t *testing.T, home string) (string, string) {
				dir := filepath.Join(home, "profile")
				profile := filepath.Join(dir, "settings.json")
				seedClaudeProfileSettings(t, profile)
				dest := filepath.Join(home, ".config", "claude", "settings.json")
				if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(profile, dest); err != nil {
					t.Fatalf("hard link: %v", err)
				}
				return dir, dest
			},
		},
		{
			// macOS keeps case apart from case only when the volume asks it to,
			// so this case runs where the directory really is reachable under
			// another spelling and skips elsewhere.
			name: "profile directory differs from the rendered one in case",
			setup: func(t *testing.T, home string) (string, string) {
				dir := filepath.Join(home, ".config", "claude")
				seedClaudeProfileSettings(t, filepath.Join(dir, "settings.json"))
				alias := filepath.Join(home, ".config", "Claude")
				if _, err := os.Stat(alias); err != nil {
					t.Skipf("volume keeps case apart: %v", err)
				}
				return alias, filepath.Join(dir, "settings.json")
			},
		},
		{
			name: "rendered settings.json is a symlink into the default profile",
			// The profile directory is ~/.claude because CLAUDE_CONFIG_DIR is
			// unset, so this case is what pins that fallback.
			setup: func(t *testing.T, home string) (string, string) {
				dir := filepath.Join(home, ".claude")
				seedClaudeProfileSettings(t, filepath.Join(dir, "settings.json"))
				dest := filepath.Join(home, ".config", "claude", "settings.json")
				if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(dir, "settings.json"), dest); err != nil {
					t.Fatal(err)
				}
				return "", dest
			},
		},
		{
			name: "rendered settings.json is a symlink into the profile",
			setup: func(t *testing.T, home string) (string, string) {
				dir := filepath.Join(home, "profile")
				seedClaudeProfileSettings(t, filepath.Join(dir, "settings.json"))
				dest := filepath.Join(home, ".config", "claude", "settings.json")
				if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(dir, "settings.json"), dest); err != nil {
					t.Fatal(err)
				}
				return dir, dest
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			profileDir, dest := tc.setup(t, home)
			t.Setenv("CLAUDE_CONFIG_DIR", profileDir)
			t.Setenv("XDG_CONFIG_HOME", "")
			rc := aiModuleContext(home, false)

			res, err := (&AIModule{}).Check(context.Background(), rc)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			for _, c := range res.Changes {
				if strings.Contains(c.Description, dest) {
					t.Fatalf("Check reported the live profile settings as pending: %+v", c)
				}
			}

			if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if got, err := os.ReadFile(dest); err != nil || string(got) != liveClaudeProfileSettings {
				t.Fatalf("live profile settings changed:\n%s\n%v", got, err)
			}
		})
	}
}

// When CLAUDE_CONFIG_DIR is unset or names another directory, the rendered
// settings.json is neither the live profile nor the home's default profile, and
// dot keeps owning it.
func TestAIModuleWritesSettingsWhenProfileIsElsewhere(t *testing.T) {
	cases := []struct {
		name     string
		otherDir bool
	}{
		{name: "CLAUDE_CONFIG_DIR unset"},
		{name: "CLAUDE_CONFIG_DIR names another directory", otherDir: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			dest := filepath.Join(home, ".config", "claude", "settings.json")
			seedClaudeProfileSettings(t, dest)
			profileDir := ""
			if tc.otherDir {
				profileDir = filepath.Join(home, "other-profile")
				seedClaudeProfileSettings(t, filepath.Join(profileDir, "settings.json"))
			}
			t.Setenv("CLAUDE_CONFIG_DIR", profileDir)
			t.Setenv("XDG_CONFIG_HOME", "")
			rc := aiModuleContext(home, false)

			res, err := (&AIModule{}).Check(context.Background(), rc)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			pending := false
			for _, c := range res.Changes {
				if strings.Contains(c.Description, dest) {
					pending = true
				}
			}
			if !pending {
				t.Fatalf("Check did not report %s as pending: %+v", dest, res.Changes)
			}

			if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), "autoCompact") || strings.Contains(string(got), "enabledPlugins") {
				t.Fatalf("dot did not take over %s:\n%s", dest, got)
			}
			if tc.otherDir {
				other, err := os.ReadFile(filepath.Join(profileDir, "settings.json"))
				if err != nil || string(other) != liveClaudeProfileSettings {
					t.Fatalf("the other profile's settings changed: %q, %v", other, err)
				}
			}
		})
	}
}

// A modules.ai.claude_config_dirs entry written as a relative path names the
// directory beside the run, which is how the hooks manager resolves it, so a
// link into a settings file there that does not exist yet names that profile.
func TestAIModuleTreatsRelativeConfiguredProfileAsTheSameDirectory(t *testing.T) {
	home := t.TempDir()
	t.Chdir(home)
	profile := filepath.Join(home, "relative-profile")
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := symlinkClaudeProfileSettings(t, home, profile)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	rc := aiModuleContext(home, false)
	rc.Config.Modules.AI.ClaudeConfigDirs = []string{"relative-profile"}

	res, err := (&AIModule{}).Check(context.Background(), rc)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, c := range res.Changes {
		if strings.Contains(c.Description, dest) {
			t.Fatalf("Check reported the relative profile's settings as pending: %+v", c)
		}
	}

	if _, err := (&AIModule{}).Apply(context.Background(), rc); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profile, "settings.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Apply created the profile's settings through the link: %v", err)
	}
}

// Orca creates a Claude profile without anything in the config naming it, and
// the hooks manager registers hooks in every profile it finds, so the profiles
// dot leaves alone have to be the ones that manager targets - including one
// that has not written its settings.json yet.
func TestClaudeProfileDirsCoverEveryHookTarget(t *testing.T) {
	home := t.TempDir()
	orcaHome := func(id string) string { return filepath.Join(home, orcaProfilesDir, id, "home") }
	seedClaudeProfileSettings(t, filepath.Join(orcaHome("p1"), "settings.json"))
	if err := os.MkdirAll(orcaHome("p2"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	rc := aiModuleContext(home, false)

	targets := (&aisettings.ClaudeHooksManager{HomeDir: home}).Targets()
	if len(targets) != 2 {
		t.Fatalf("the hooks manager targeted %v, want the default profile and the Orca profile with settings", targets)
	}
	for _, target := range targets {
		if !protectedClaudeProfileSettings(rc, target) {
			t.Errorf("dot would overwrite %s, which the hooks manager targets", target)
		}
	}
	if !protectedClaudeProfileSettings(rc, filepath.Join(orcaHome("p2"), "settings.json")) {
		t.Errorf("an Orca profile that has not written its settings is unprotected")
	}
}

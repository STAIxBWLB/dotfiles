package aisettings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillsManagerStatusClassifiesTargets(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(home, ".agenthub", "skills", "active")
	writeSkillTestFile(t, filepath.Join(source, "in-sync-skill", "SKILL.md"), "# In Sync\n")
	writeSkillTestFile(t, filepath.Join(source, "missing-skill", "SKILL.md"), "# Missing\n")
	writeSkillTestFile(t, filepath.Join(source, "conflict-skill", "SKILL.md"), "# Conflict\n")

	claudeRoot := filepath.Join(home, ".claude", "skills")
	if err := os.MkdirAll(claudeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	// in-sync: symlink to the source
	if err := os.Symlink(filepath.Join(source, "in-sync-skill"), filepath.Join(claudeRoot, "in-sync-skill")); err != nil {
		t.Fatal(err)
	}
	// conflict: real directory instead of a symlink
	writeSkillTestFile(t, filepath.Join(claudeRoot, "conflict-skill", "SKILL.md"), "# Hand Edit\n")

	mgr := NewSkillsManager(home)
	mgr.ExplicitHome = true
	report, err := mgr.Status(SkillsOptions{Provider: SkillsProviderAskill, Tools: []string{"claude"}})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	got := map[string]string{}
	for _, item := range report.Items {
		got[item.SkillName] = item.Status
	}
	want := map[string]string{
		"in-sync-skill":  SkillLinkStatusInSync,
		"missing-skill":  SkillLinkStatusMissing,
		"conflict-skill": SkillLinkStatusConflict,
	}
	for name, status := range want {
		if got[name] != status {
			t.Errorf("skill %s status = %q, want %q (all: %v)", name, got[name], status, got)
		}
	}
	// Status must never create or repair anything.
	if _, err := os.Lstat(filepath.Join(claudeRoot, "missing-skill")); !os.IsNotExist(err) {
		t.Fatalf("status created missing target, stat err=%v", err)
	}
}

func TestSkillsManagerStatusSourceMissing(t *testing.T) {
	home := t.TempDir() // no ~/.agenthub/skills at all
	mgr := NewSkillsManager(home)
	mgr.ExplicitHome = true

	report, err := mgr.Status(SkillsOptions{Provider: SkillsProviderAskill, Tools: []string{"claude"}})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(report.Items) != 1 || report.Items[0].Status != SkillLinkStatusSourceMissing {
		t.Fatalf("items = %#v, want single source-missing item", report.Items)
	}
	if len(report.Warnings) == 0 {
		t.Fatal("missing SSOT root should produce a warning")
	}
}

func TestSkillsManagerRejectsRetiredProviders(t *testing.T) {
	mgr := NewSkillsManager(t.TempDir())
	for _, provider := range []string{"anchor", "maru"} {
		if _, err := mgr.Status(SkillsOptions{Provider: provider, Tools: []string{"claude"}}); err == nil {
			t.Errorf("retired %s provider must be rejected", provider)
		}
	}
}

func TestSkillsManagerAskillProviderDefaults(t *testing.T) {
	home := t.TempDir()
	writeSkillTestFile(t, filepath.Join(home, ".agenthub", "skills", "active", "vault-extract", "SKILL.md"), "# Vault Extract\n")
	mgr := NewSkillsManager(home)
	mgr.ExplicitHome = true

	report, err := mgr.Status(SkillsOptions{Provider: SkillsProviderAskill, Tools: []string{"claude"}})
	if err != nil {
		t.Fatalf("Status with askill provider: %v", err)
	}
	if report.Provider != SkillsProviderAskill {
		t.Fatalf("provider = %q, want %q", report.Provider, SkillsProviderAskill)
	}
	if report.SSOTPath != filepath.Join(home, ".agenthub", "skills") {
		t.Fatalf("ssot = %q, want askill default", report.SSOTPath)
	}
	if len(report.Sources) != 1 || report.Sources[0].Name != "vault-extract" {
		t.Fatalf("sources = %#v", report.Sources)
	}
}

func TestSkillsManagerAskillExplicitRootReadsActive(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".agenthub", "skills")
	for _, name := range []string{"vault-extract", "foo_bar", "foo.bar", "TeamTools"} {
		writeSkillTestFile(t, filepath.Join(root, "active", name, "SKILL.md"), "# x\n")
	}
	mgr := NewSkillsManager(home)
	mgr.ExplicitHome = true
	report, err := mgr.Status(SkillsOptions{Provider: SkillsProviderAskill, SSOTPath: root, Tools: []string{"claude"}})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	got := map[string]bool{}
	for _, s := range report.Sources {
		got[s.Name] = true
	}
	for _, want := range []string{"vault-extract", "foo_bar", "foo.bar", "TeamTools"} {
		if !got[want] {
			t.Errorf("missing askill source %q in %#v (warnings %v)", want, report.Sources, report.Warnings)
		}
	}
}

func TestSkillsManagerPathProviderKeepsLegacyNamePattern(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "skills")
	writeSkillTestFile(t, filepath.Join(root, "ok-skill", "SKILL.md"), "# x\n")
	writeSkillTestFile(t, filepath.Join(root, "Bad_Name", "SKILL.md"), "# x\n")
	mgr := NewSkillsManager(home)
	mgr.ExplicitHome = true
	report, err := mgr.Status(SkillsOptions{Provider: SkillsProviderPath, SSOTPath: root, Tools: []string{"claude"}})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(report.Sources) != 1 || report.Sources[0].Name != "ok-skill" {
		t.Fatalf("sources = %#v", report.Sources)
	}
}

func TestSkillsManagerRejectsRetiredInventoryOnlyTargets(t *testing.T) {
	mgr := NewSkillsManager(t.TempDir())
	for _, tool := range []string{"agents", "antigravity"} {
		if _, err := mgr.Status(SkillsOptions{Provider: SkillsProviderAskill, Tools: []string{tool}}); err == nil {
			t.Errorf("retired skills tool %q must be rejected", tool)
		}
	}
}

func TestSkillsManagerDefaultToolsDetectsPresentSkillRoots(t *testing.T) {
	home := t.TempDir()
	// Create the skills roots themselves (not just the tool homes).
	if err := os.MkdirAll(filepath.Join(home, ".claude", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := NewSkillsManager(home)
	mgr.ExplicitHome = true

	got := mgr.DefaultTools()
	if !defaultToolsHas(got, "claude") {
		t.Fatalf("DefaultTools = %v, want claude", got)
	}
	if !defaultToolsHas(got, "agy") {
		t.Fatalf("DefaultTools did not detect Antigravity: %v", got)
	}
	if defaultToolsHas(got, "codex") {
		t.Fatalf("DefaultTools detected codex without ~/.codex/skills: %v", got)
	}
}

func TestSkillsManagerDefaultToolsFallsBackToAll(t *testing.T) {
	home := t.TempDir() // no skills roots present
	mgr := NewSkillsManager(home)
	mgr.ExplicitHome = true

	want := map[string]bool{}
	for _, tool := range RegisteredSkillTools() {
		want[tool.ID] = true
	}
	got := mgr.DefaultTools()
	if len(got) != len(want) {
		t.Fatalf("fallback DefaultTools = %v, want all %d registered tools", got, len(want))
	}
	for _, id := range got {
		if !want[id] {
			t.Fatalf("fallback returned unexpected tool %q (got %v)", id, got)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Fatalf("fallback omitted registered tools: %v", want)
	}
}

func defaultToolsHas(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func writeSkillTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSkillsManagerTargetRootHonorsProfileOverrides(t *testing.T) {
	home := t.TempDir()
	profile := t.TempDir()
	mgr := NewSkillsManager(home)
	for _, tc := range []struct {
		id, key, value, overridden, fallback string
	}{
		{"pi", "PI_CODING_AGENT_DIR", " " + profile + " ", filepath.Join(profile, "skills"), ".pi/agent/skills"},
		{"gemini", "GEMINI_CLI_HOME", profile, filepath.Join(profile, ".gemini", "skills"), ".gemini/skills"},
		{"qwen", "QWEN_HOME", "~/qwen-alt", filepath.Join(home, "qwen-alt", "skills"), ".qwen/skills"},
		{"jcode", "JCODE_HOME", profile, filepath.Join(profile, "skills"), ".jcode/skills"},
		{"agy", "", "", filepath.Join(home, ".gemini/antigravity/skills"), ".gemini/antigravity/skills"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			if tc.key != "" {
				t.Setenv(tc.key, tc.value)
			}
			mgr.ExplicitHome = false
			if got, err := mgr.TargetRoot(tc.id); err != nil || got != tc.overridden {
				t.Fatalf("TargetRoot = %q, %v, want %q", got, err, tc.overridden)
			}
			mgr.ExplicitHome = true
			want := filepath.Join(home, tc.fallback)
			if got, err := mgr.TargetRoot(tc.id); err != nil || got != want {
				t.Fatalf("explicit-home TargetRoot = %q, %v, want %q", got, err, want)
			}
		})
	}
}

func TestSkillsManagerRejectsRelativeJcodeHome(t *testing.T) {
	t.Setenv("JCODE_HOME", "relative")
	mgr := NewSkillsManager(t.TempDir())
	if _, err := mgr.TargetRoot("jcode"); err == nil || !strings.Contains(err.Error(), "unset it or supply an absolute directory") {
		t.Fatalf("unexpected result for relative JCODE_HOME: %v", err)
	}
}

func TestSkillsManagerRejectsEmptyJcodeHomeUnlessExplicit(t *testing.T) {
	t.Setenv("JCODE_HOME", "")
	mgr := NewSkillsManager(t.TempDir())
	if _, err := mgr.TargetRoot("jcode"); err == nil || err.Error() != "JCODE_HOME is set but empty; unset it or supply an absolute directory" {
		t.Fatalf("unexpected result for empty JCODE_HOME: %v", err)
	}
	mgr.ExplicitHome = true
	want := filepath.Join(mgr.HomeDir, ".jcode", "skills")
	if got, err := mgr.TargetRoot("jcode"); err != nil || got != want {
		t.Fatalf("explicit-home TargetRoot = %q, %v, want %q", got, err, want)
	}
}

func TestSkillsManagerRedirectsOrcaSkillProfiles(t *testing.T) {
	home := t.TempDir()
	orca := filepath.Join(home, "Library", "Application Support", "orca")
	if err := os.MkdirAll(orca, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, "orca-alias")
	if err := os.Symlink(orca, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, key, orcaEnv, profile, want string
	}{
		{"claude", "CLAUDE_CONFIG_DIR", "", filepath.Join(alias, "claude-profiles", "testing", "home"), filepath.Join(home, ".claude", "skills")},
		{"codex", "CODEX_HOME", " " + alias + " ", filepath.Join(orca, "codex-accounts", "testing", "home"), filepath.Join(home, ".codex", "skills")},
		{"codex", "CODEX_HOME", "", filepath.Join(orca, "codex-runtime-home", "home"), filepath.Join(home, ".codex", "skills")},
		{"codex", "CODEX_HOME", "", filepath.Join(home, "regular-profile"), filepath.Join(home, "regular-profile", "skills")},
	} {
		t.Run(tc.id+"/"+filepath.Base(filepath.Dir(tc.profile)), func(t *testing.T) {
			t.Setenv("ORCA_USER_DATA_PATH", tc.orcaEnv)
			t.Setenv(tc.key, tc.profile)
			if got, err := NewSkillsManager(home).TargetRoot(tc.id); err != nil || got != tc.want {
				t.Fatalf("TargetRoot = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

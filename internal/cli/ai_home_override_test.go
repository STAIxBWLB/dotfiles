package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAIHomeOverrideScopesFamilyStatusAndInstallPlan(t *testing.T) {
	actual, selected := t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(actual, ".config"))
	t.Setenv("DOTFILES_HOME", selected)
	t.Setenv("PATH", t.TempDir())
	for _, home := range []string{actual, selected} {
		agents := "kiro"
		if home == selected {
			agents = "copilot"
		}
		writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), "modules:\n  ai:\n    tooling:\n      agents: ["+agents+"]\n")
	}
	for _, tc := range []struct{ command, tool, version string }{
		{"memory", "amem", "0.45.0"},
		{"research", "ares", "0.7.0"},
		{"vault", "vmem", "0.18.0"},
	} {
		bin := filepath.Join(selected, ".local/bin", tc.tool)
		writeCLITestFile(t, bin, "#!/bin/sh\nprintf '%s\\n' '"+tc.version+"'\n")
		if err := os.Chmod(bin, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeCLITestFile(t, ssotFor(t, selected), "<!-- dotfiles:amem:start -->\nM\n<!-- dotfiles:amem:end -->\n<!-- dotfiles:vmem:start -->\nV\n<!-- dotfiles:vmem:end -->\n<!-- dotfiles:ares:start -->\nR\n<!-- dotfiles:ares:end -->\n")
	path := filepath.Join(selected, ".copilot/mcp-config.json")
	entries := []string{}
	for _, tool := range []string{"amem", "ares", "vmem"} {
		entries = append(entries, fmt.Sprintf("%q:{\"command\":%q,\"args\":[\"mcp\"],\"type\":\"local\",\"tools\":[\"*\"]}", tool, filepath.Join(selected, ".local/bin", tool)))
	}
	writeCLITestFile(t, path, "{\"mcpServers\":{"+strings.Join(entries, ",")+"}}")
	before := treeOf(t, actual)
	for _, tc := range []struct{ command, version string }{{"amem", "0.45.0"}, {"ares", "0.7.0"}, {"vmem", "0.18.0"}} {
		out, stderr, err := runDotForTest("ai", "mcp", "status", tc.command)
		if err != nil || !strings.Contains(out, tc.version) || strings.Count(out, "ready") != 2 {
			t.Fatalf("%s status = %q %q, %v", tc.command, out, stderr, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runDotForTest("--dry-run", "ai", "mcp", "install", "amem")
	if err != nil || !strings.Contains(out, path) || strings.Contains(out, filepath.Join(actual, ".kiro")) {
		t.Fatalf("install plan = %q %q, %v", out, stderr, err)
	}
	if !equalMaps(before, treeOf(t, actual)) {
		t.Fatal("actual home changed")
	}
}

func TestAIHomeFlagWinsAndIsolatesProfile(t *testing.T) {
	home, envHome, profile, actual := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("DOTFILES_HOME", envHome)
	t.Setenv("CODEX_HOME", profile)
	t.Setenv("PATH", t.TempDir())
	writeCLITestFile(t, ssotFor(t, home), "# flag home\n")
	out, stderr, err := runDotForTest("--home", home, "ai", "agents", "apply", "--tool", "codex")
	if err != nil || !strings.Contains(out, filepath.Join(home, ".codex", "AGENTS.md")) {
		t.Fatalf("apply = %q %q, %v", out, stderr, err)
	}
	for _, root := range []string{envHome, profile, actual} {
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("unexpected files in %s: %v %v", root, entries, err)
		}
	}
}

func TestAIFamilyDoesNotFindProcessHomeBinaryWithDotfilesHome(t *testing.T) {
	actual, selected := t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("DOTFILES_HOME", selected)
	bin := filepath.Join(actual, ".local/bin", "amem")
	t.Setenv("PATH", filepath.Dir(bin))
	writeCLITestFile(t, bin, "#!/bin/sh\nprintf '0.99.9\\n'\n")
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runDotForTest("ai", "mcp", "status", "amem")
	if err != nil || strings.Contains(out+stderr, "0.99.9") || strings.Contains(out+stderr, bin) ||
		!strings.Contains(out, "amem is not installed for "+selected) || !hasScopedSuiteInstall(out, selected, "amem") {
		t.Fatalf("status = %q %q, %v", out, stderr, err)
	}
	_, _, err = runDotForTest("--dry-run", "ai", "mcp", "install", "amem")
	if err == nil || !strings.Contains(err.Error(), "amem is not installed for "+selected) || !hasScopedSuiteInstall(err.Error(), selected, "amem") {
		t.Fatalf("install returned %v", err)
	}
}

func TestAIEnvHomeIsolatesProfile(t *testing.T) {
	home, actual, profile := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("CODEX_HOME", profile)
	t.Setenv("PATH", t.TempDir())
	writeCLITestFile(t, ssotFor(t, home), "# env home\n")
	if out, stderr, err := runDotForTest("ai", "agents", "apply", "--tool", "codex"); err != nil ||
		!strings.Contains(out, filepath.Join(home, ".codex/AGENTS.md")) {
		t.Fatalf("apply = %q %q, %v", out, stderr, err)
	}
	if len(treeOf(t, profile)) != 0 || len(treeOf(t, actual)) != 0 {
		t.Fatal("ambient home or profile changed")
	}
}

func TestAIInstructionHintKeepsExplicitHomeFlag(t *testing.T) {
	actual, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("PATH", t.TempDir())
	out, stderr, err := runDotForTest("--home", home, "ai", "mcp", "status", "vmem")
	if err != nil || !strings.Contains(out, "dot ai agents apply --home "+shellQuote(home)) ||
		!hasScopedSuiteInstall(out, home, "vmem") {
		t.Fatalf("status = %q %q, %v", out, stderr, err)
	}
}

func hasScopedSuiteInstall(text, home, tool string) bool {
	return strings.Contains(text, "dot admit --class maintenance -- /usr/bin/env -i HOME="+shellQuote(home)+" PATH=") &&
		strings.Contains(text, " asuite install "+tool)
}

package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAIAuthAndScheduleRefuseMixedHomesBeforeProbes(t *testing.T) {
	actual, target := t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("DOTFILES_HOME", target)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	for _, name := range []string{"codex", "claude", "launchctl"} {
		bin := filepath.Join(binDir, name)
		writeCLITestFile(t, bin, "#!/bin/sh\nprintf 'called' > \"$HOME/provider-called\"\n")
		if err := os.Chmod(bin, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"ai", "auth", "status", "--tool", "codex"},
		{"ai", "auth", "status", "--probe"},
		{"ai", "auth", "relogin", "server", "--yes"},
		{"ai", "auth", "login", "server"},
		{"ai", "auth", "login", "--all-needed", "--tool", "codex"},
		{"ai", "update", "schedule", "status"},
	} {
		_, _, err := runDotForTest(args...)
		if err == nil || !strings.Contains(err.Error(), "unset DOTFILES_HOME and drop --home") {
			t.Fatalf("%v = %v", args, err)
		}
	}
	if len(treeOf(t, actual)) != 0 || len(treeOf(t, target)) != 0 {
		t.Fatal("auth or schedule touched a home")
	}
}

func TestAISetupPreselectionUsesOverrideHome(t *testing.T) {
	actual, target := t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("DOTFILES_HOME", target)
	t.Setenv("PATH", filepath.Join(actual, ".local/bin"))
	for _, bin := range []string{filepath.Join(actual, ".local/bin/claude"), filepath.Join(target, ".local/bin/codex")} {
		writeCLITestFile(t, bin, "#!/bin/sh\nexit 0\n")
		if err := os.Chmod(bin, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	before := treeOf(t, actual)
	agents := detectedSetupAgents(newAISetupCmd())
	if !slices.Contains(agents, "codex") || slices.Contains(agents, "claude") || !equalMaps(treeOf(t, actual), before) {
		t.Fatalf("preselection = %v, process home must remain unchanged", agents)
	}
}

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestConfineNodeCLIState(t *testing.T) {
	for _, args := range [][]string{{"apply", "--yes"}, {"apply", "--yes", "--dry-run"}, {"diff", "--summary"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			caller, target := t.TempDir(), t.TempDir()
			t.Setenv("HOME", caller)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(caller, ".config"))
			t.Setenv("PATH", t.TempDir())
			file := config.StatePathForHome(caller)
			const saved = "profile: server\n"
			writeCLITestFile(t, file, saved)
			if err := os.Symlink(filepath.Join(caller, ".config"), filepath.Join(target, ".config")); err != nil {
				t.Fatal(err)
			}
			args = append(args, "--home", target, "--profile", "minimal", "--module", "node")
			_, _, err := runDotForTest(args...)
			if err == nil || !strings.Contains(err.Error(), config.StatePathForHome(target)) || !strings.Contains(err.Error(), "home") {
				t.Errorf("expected a state path refusal, got %v", err)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != saved {
				t.Fatalf("the caller's state was overwritten: %v", err)
			}
		})
	}
}

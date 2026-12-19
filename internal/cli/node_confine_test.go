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

func TestConfineNodePreviewMissingHome(t *testing.T) {
	for _, args := range [][]string{{"diff", "--summary"}, {"apply", "--yes", "--dry-run"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("PATH", t.TempDir())
			target := filepath.Join(t.TempDir(), "fresh", "home")
			args = append(args, "--home", target, "--profile", "minimal", "--module", "node", "--color=never")
			out, stderr, err := runDotForTest(args...)
			if err != nil {
				t.Errorf("preview of a missing home failed: %v, %s", err, stderr)
			} else {
				for _, file := range []string{".bunfig.toml", ".config/pnpm/npmrc"} {
					if !strings.Contains(out, "write "+filepath.Join(target, file)) {
						t.Errorf("missing planned write of %s in %s", file, out)
					}
				}
				for _, dir := range []string{".config/pnpm", ".cache/pnpm", ".local/share/pnpm/store", ".local/share/pnpm/virtual-store"} {
					if !strings.Contains(out, "create directory "+filepath.Join(target, dir)) {
						t.Errorf("missing planned directory %s in %s", dir, out)
					}
				}
			}
			if _, err := os.Lstat(filepath.Dir(target)); !os.IsNotExist(err) {
				t.Errorf("preview initialized the missing home: %v", err)
			}
		})
	}
}

func TestConfineInitPreviewState(t *testing.T) {
	caller, target := t.TempDir(), t.TempDir()
	t.Setenv("HOME", caller)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(caller, ".config"))
	t.Setenv("DOT_SCHEMA_FORCE", "")
	t.Setenv("PATH", t.TempDir())
	source := filepath.Join(t.TempDir(), "export.yaml")
	writeCLITestFile(t, source, "profile: minimal\n")
	preview := func(home string) error {
		_, _, err := runDotForTest("init", "--from", source, "--yes", "--home", home, "--dry-run", "--color=never")
		return err
	}

	missing := filepath.Join(t.TempDir(), "missing")
	if err := preview(missing); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Errorf("init preview created a home: %v", err)
	}

	const newer = "schema_version: 9999\nprofile: server\n"
	other := config.StatePathForHome(caller)
	writeCLITestFile(t, other, newer)
	if err := preview(caller); err == nil || !strings.Contains(err.Error(), "newer dot") {
		t.Fatalf("expected a schema refusal inside the selected home, got %v", err)
	}
	if err := os.Symlink(filepath.Join(caller, ".config"), filepath.Join(target, ".config")); err != nil {
		t.Fatal(err)
	}
	// A newer-schema error here means the preview read the other home's file.
	err := preview(target)
	if err == nil || strings.Contains(err.Error(), "newer dot") || !strings.Contains(err.Error(), config.StatePathForHome(target)) || !strings.Contains(err.Error(), "link") {
		t.Errorf("want a link refusal before checking the schema, got %v", err)
	}
	if got := mustReadFile(t, other); got != newer {
		t.Error("init preview changed the other home's state")
	}
}

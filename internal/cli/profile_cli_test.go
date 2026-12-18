package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// profileCLIFixture sandboxes HOME/XDG and seeds a state file so the
// profile commands resolve everything inside temp dirs.
func newProfileCLIFixture(t *testing.T) (home, root string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DOTFILES_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	root = t.TempDir()
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"), "name: original\n")
	return home, root
}

func TestProfileCLIBackupRestoreRoundtrip(t *testing.T) {
	home, root := newProfileCLIFixture(t)
	statePath := filepath.Join(home, ".config", "dotfiles", "config.yaml")
	keyPath := filepath.Join(home, ".ssh", "age_key")
	writeCLITestFile(t, keyPath, "ORIGINAL-KEY")
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}

	out, errOut, err := runDotForTest("profile", "backup", "--to", root, "--tag", "cli-test", "--include-age-key")
	if err != nil {
		t.Fatalf("backup: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	if !strings.Contains(out, "snapshot created") || !strings.Contains(out, "included (1 file(s))") {
		t.Errorf("backup output unexpected:\n%s", out)
	}

	writeCLITestFile(t, statePath, "name: mutated\n")
	writeCLITestFile(t, keyPath, "MUTATED-KEY")

	if _, stderr, err := runDotForTest("profile", "restore", "--from", root, "--include-age-key", "--yes", "--dry-run"); err != nil {
		t.Fatalf("restore preview: %v\n%s", err, stderr)
	}
	if mustReadFile(t, statePath) != "name: mutated\n" || mustReadFile(t, keyPath) != "MUTATED-KEY" {
		t.Fatal("profile restore preview overwrote the live state or key")
	}

	out, errOut, err = runDotForTest("profile", "restore", "--from", root, "--include-age-key", "--yes")
	if err != nil {
		t.Fatalf("restore: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	if !strings.Contains(out, "restore complete") {
		t.Errorf("restore output unexpected:\n%s", out)
	}
	if !strings.Contains(out, "Previous:") {
		t.Errorf("restore output missing pre-restore backup path:\n%s", out)
	}
	got, _ := os.ReadFile(statePath)
	if string(got) != "name: original\n" {
		t.Errorf("state not restored: %q", got)
	}
	key, _ := os.ReadFile(keyPath)
	if string(key) != "ORIGINAL-KEY" {
		t.Errorf("age_key not restored: %q", key)
	}
}

func TestProfileCLIBackupWarnsWhenNoSecretsFound(t *testing.T) {
	_, root := newProfileCLIFixture(t)

	out, errOut, err := runDotForTest("profile", "backup", "--to", root, "--include-age-key")
	if err != nil {
		t.Fatalf("backup: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	combined := out + errOut
	if !strings.Contains(combined, "no age_key") {
		t.Errorf("expected warning about missing age keys:\n%s", combined)
	}
}

func TestProfileCLIRestoreRejectsDeadLatestFlag(t *testing.T) {
	_, root := newProfileCLIFixture(t)
	if _, _, err := runDotForTest("profile", "backup", "--to", root); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runDotForTest("profile", "restore", "--from", root, "--latest", "--yes"); err == nil || !strings.Contains(err.Error(), "unknown flag: --latest") {
		t.Errorf("removed --latest flag should be rejected with unknown-flag error, got: %v", err)
	}
}

func TestProfileCLICrossHostRestore(t *testing.T) {
	home, root := newProfileCLIFixture(t)
	statePath := filepath.Join(home, ".config", "dotfiles", "config.yaml")

	// Simulate a snapshot taken on another machine by backing up and then
	// renaming the host directory.
	if _, _, err := runDotForTest("profile", "backup", "--to", root, "--tag", "other"); err != nil {
		t.Fatal(err)
	}
	profiles := filepath.Join(root, "profiles")
	entries, err := os.ReadDir(profiles)
	if err != nil || len(entries) != 1 {
		t.Fatalf("profiles dir: %v %v", entries, err)
	}
	if err := os.Rename(filepath.Join(profiles, entries[0].Name()), filepath.Join(profiles, "otherhost")); err != nil {
		t.Fatal(err)
	}

	writeCLITestFile(t, statePath, "name: mutated\n")
	out, errOut, err := runDotForTest("profile", "restore", "--from", root, "--host", "otherhost", "--yes")
	if err != nil {
		t.Fatalf("cross-host restore: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	got, _ := os.ReadFile(statePath)
	if string(got) != "name: original\n" {
		t.Errorf("state not restored cross-host: %q", got)
	}
}

func TestProfileHomePrecedence(t *testing.T) {
	for _, useFlag := range []bool{false, true} {
		name := "environment"
		if useFlag {
			name = "flag"
		}
		t.Run(name, func(t *testing.T) {
			caller, _ := newProfileCLIFixture(t)
			envHome := t.TempDir()
			t.Setenv("DOTFILES_HOME", envHome)
			target := envHome
			var flags []string
			if useFlag {
				target = t.TempDir()
				flags = []string{"--home", target}
				writeCLITestFile(t, config.StatePathForHome(envHome), "name: env\n")
			}
			run := func(args ...string) string {
				t.Helper()
				out, stderr, err := runDotForTest(append(flags, args...)...)
				if err != nil {
					t.Fatalf("%v: %v\n%s%s", args, err, out, stderr)
				}
				return out
			}
			state := config.StatePathForHome(target)
			const seed = "name: chosen\nmodules:\n  macapps:\n    backup_root: ~/archive\n"
			writeCLITestFile(t, state, seed)
			for _, args := range [][]string{{"profile", "root"}, {"profile", "backup", "--dry-run"}} {
				if out := run(args...); !strings.Contains(out, filepath.Join(target, "archive")) {
					t.Errorf("%v missed the selected home: %s", args, out)
				}
			}
			export := filepath.Join(t.TempDir(), "export.yaml")
			run("config", "export", export)
			if out := mustReadFile(t, export); !strings.Contains(out, "name: chosen") {
				t.Errorf("export missed the selected state: %s", out)
			}
			run("profile", "root", "--reset", "--dry-run")
			if got := mustReadFile(t, state); got != seed {
				t.Errorf("preview changed state: %q", got)
			}
			run("profile", "root", "--reset")
			got, err := config.LoadStateForHome(target)
			if err != nil || got.Name != "chosen" || got.Modules.MacApps.BackupRoot != "" {
				t.Errorf("profile root did not reset the selected state: %v", err)
			}
			if got := mustReadFile(t, config.StatePathForHome(caller)); got != "name: original\n" {
				t.Errorf("caller state changed: %q", got)
			}
			if useFlag && mustReadFile(t, config.StatePathForHome(envHome)) != "name: env\n" {
				t.Error("flag override wrote to the environment home")
			}
		})
	}
}

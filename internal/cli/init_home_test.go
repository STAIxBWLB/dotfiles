package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func writeAgeIdentity(t *testing.T, home, name, recipient string) {
	t.Helper()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, name), []byte("AGE-SECRET-KEY-1TEST\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, name+".pub"), []byte(recipient+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInitHomeOverrideUsesTargetAgeKey(t *testing.T) {
	invoker := t.TempDir()
	target := t.TempDir()
	t.Setenv("HOME", invoker)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(invoker, ".config"))
	writeAgeIdentity(t, invoker, "age_key_invoker", "age1invoker")
	writeAgeIdentity(t, target, "age_key_target", "age1target")

	_, errOut, err := runDotForTest("--home", target, "--yes", "init")
	if err != nil {
		t.Fatalf("dot --home init --yes: %v\nstderr=%s", err, errOut)
	}

	state, err := config.LoadStateForHome(target)
	if err != nil {
		t.Fatalf("load target state: %v", err)
	}
	if got, want := state.Secrets.AgeIdentity, "~/.ssh/age_key_target"; got != want {
		t.Fatalf("target age identity = %q, want %q", got, want)
	}
}

func TestInitHomeOverrideDoesNotRecordInvokerAgeKey(t *testing.T) {
	invoker := t.TempDir()
	target := t.TempDir()
	t.Setenv("HOME", invoker)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(invoker, ".config"))
	writeAgeIdentity(t, invoker, "age_key_invoker", "age1invoker")

	_, errOut, err := runDotForTest("--home", target, "--yes", "init")
	if err != nil {
		t.Fatalf("dot --home init --yes: %v\nstderr=%s", err, errOut)
	}

	state, err := config.LoadStateForHome(target)
	if err != nil {
		t.Fatalf("load target state: %v", err)
	}
	if got := state.Secrets.AgeIdentity; got != "" {
		t.Fatalf("target state recorded invoking age identity %q", got)
	}
}

// TestInitDotfilesHomeUsesTargetIdentityAndState covers the environment-only
// override. Distinct age identities make a process-home fallback observable.
func TestInitDotfilesHomeUsesTargetIdentityAndState(t *testing.T) {
	invoker := t.TempDir()
	target := t.TempDir()
	t.Setenv("HOME", invoker)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(invoker, ".config"))
	t.Setenv("DOTFILES_HOME", target)
	writeAgeIdentity(t, invoker, "age_key_invoker", "age1invoker")
	writeAgeIdentity(t, target, "age_key_target", "age1target")

	out, errOut, err := runDotForTest("--yes", "init")
	if err != nil {
		t.Fatalf("DOTFILES_HOME dot init --yes: %v\nstderr=%s", err, errOut)
	}

	state, err := config.LoadStateForHome(target)
	if err != nil {
		t.Fatalf("load target state: %v", err)
	}
	if got, want := state.Secrets.AgeIdentity, "~/.ssh/age_key_target"; got != want {
		t.Fatalf("target age identity = %q, want %q", got, want)
	}
	if got, want := state.Secrets.AgeRecipients, []string{"age1target"}; !slices.Equal(got, want) {
		t.Fatalf("target age recipients = %q, want %q", got, want)
	}
	if _, err := os.Stat(config.StatePathForHome(invoker)); !os.IsNotExist(err) {
		t.Fatalf("invoker state was written, stat err=%v", err)
	}
	if want := config.StatePathForHome(target); !strings.Contains(out, want) {
		t.Fatalf("init output did not report target state path %q:\n%s", want, out)
	}
}

func TestInitHomeFlagOutranksDotfilesHome(t *testing.T) {
	invoker := t.TempDir()
	envTarget := t.TempDir()
	flagTarget := t.TempDir()
	t.Setenv("HOME", invoker)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(invoker, ".config"))
	t.Setenv("DOTFILES_HOME", envTarget)
	writeAgeIdentity(t, envTarget, "age_key_env", "age1env")
	writeAgeIdentity(t, flagTarget, "age_key_flag", "age1flag")

	_, errOut, err := runDotForTest("--home", flagTarget, "--yes", "init")
	if err != nil {
		t.Fatalf("dot --home init --yes: %v\nstderr=%s", err, errOut)
	}

	state, err := config.LoadStateForHome(flagTarget)
	if err != nil {
		t.Fatalf("load flag target state: %v", err)
	}
	if got, want := state.Secrets.AgeIdentity, "~/.ssh/age_key_flag"; got != want {
		t.Fatalf("flag target age identity = %q, want %q", got, want)
	}
	if _, err := os.Stat(config.StatePathForHome(envTarget)); !os.IsNotExist(err) {
		t.Fatalf("DOTFILES_HOME target was written despite --home, stat err=%v", err)
	}
}

// A preview writes no state: `dot init --dry-run` creates no state file, and
// `dot profile root --reset --dry-run` leaves an existing one byte-identical,
// retired add-on and migration note included (dotfiles#582).
func TestStateWritingCommandsHonorDryRun(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), ".config"))

	fresh := t.TempDir()
	if _, errOut, err := runDotForTest("--home", fresh, "--yes", "--dry-run", "init"); err != nil {
		t.Fatalf("dot init --dry-run: %v\nstderr=%s", err, errOut)
	}
	if _, err := os.Stat(config.StatePathForHome(fresh)); !os.IsNotExist(err) {
		t.Fatalf("dot init --dry-run wrote %s (err=%v)", config.StatePathForHome(fresh), err)
	}

	saved := t.TempDir()
	path := config.StatePathForHome(saved)
	body := "name: Test\nprofile: full\nmodules:\n  macapps:\n    backup_root: /srv/backup\n  ai:\n    tooling:\n      agents: [claude]\n      tools: [ponytail]\n      pins:\n        ponytail: 2.0.0\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := runDotForTest("--home", saved, "--dry-run", "profile", "root", "--reset")
	if err != nil {
		t.Fatalf("dot profile root --reset --dry-run: %v\nstderr=%s", err, errOut)
	}
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("the preview rewrote the state file:\n%s", got)
	}
	if !strings.Contains(out, "state not saved") || strings.Contains(out, "backup root cleared") {
		t.Fatalf("the preview must say nothing was saved, not report the root cleared:\n%s", out)
	}

	// reconfigure ends a preview at the summary: there is no saved
	// configuration to apply or to point `dot apply` at.
	out, errOut, err = runDotForTest("--home", saved, "--yes", "--dry-run", "reconfigure")
	if err != nil {
		t.Fatalf("dot reconfigure --dry-run: %v\nstderr=%s", err, errOut)
	}
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("the reconfigure preview rewrote the state file:\n%s", got)
	}
	if strings.Contains(out, "dot apply") || strings.Contains(out, "Apply updated configuration") {
		t.Fatalf("the reconfigure preview offered an apply of unsaved settings:\n%s", out)
	}

	// config export previews the write: an existing file is left as is and
	// a missing directory is not created.
	export := filepath.Join(t.TempDir(), "export.yaml")
	if err := os.WriteFile(export, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "new", "export.yaml")
	for _, target := range []string{export, missing} {
		if _, errOut, err := runDotForTest("--home", saved, "--dry-run", "config", "export", target); err != nil {
			t.Fatalf("dot config export --dry-run %s: %v\nstderr=%s", target, err, errOut)
		}
	}
	if got, _ := os.ReadFile(export); string(got) != "old\n" {
		t.Fatalf("the export preview rewrote %s:\n%s", export, got)
	}
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatalf("the export preview created %s (err=%v)", filepath.Dir(missing), err)
	}

	// A preview refuses what the save would refuse: a state file from a
	// newer dot stays as is and the reason is reported.
	newer := t.TempDir()
	newerPath := config.StatePathForHome(newer)
	newerBody := "schema_version: 999\nname: Test\n"
	if err := os.MkdirAll(filepath.Dir(newerPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newerPath, []byte(newerBody), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut, err = runDotForTest("--home", newer, "--yes", "--dry-run", "init", "--detect", "--force")
	if err == nil || !strings.Contains(err.Error()+errOut, "newer dot") {
		t.Fatalf("dot init --detect --force --dry-run over a newer state: err=%v stderr=%s", err, errOut)
	}
	if got, _ := os.ReadFile(newerPath); string(got) != newerBody {
		t.Fatalf("the init preview rewrote the newer state file:\n%s", got)
	}
}

func TestStateSchemaGuards(t *testing.T) {
	t.Setenv("DOT_SCHEMA_FORCE", "")
	newProfileCLIFixture(t)
	const newer = "schema_version: 999\nname: Future\nunknown: keep\n"
	refused := func(t *testing.T, home, file string, args ...string) {
		t.Helper()
		writeCLITestFile(t, file, newer)
		out, stderr, err := runDotForTest(append([]string{"--home", home}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "newer dot") {
			t.Errorf("%v should refuse a newer schema: %v\n%s%s", args, err, out, stderr)
		}
		if strings.Contains(out, "state not saved") || strings.Contains(out, "write the configuration to") {
			t.Errorf("refused preview still announced a change: %s", out)
		}
		if got := mustReadFile(t, file); got != newer {
			t.Errorf("newer file overwritten: %q", got)
		}
	}
	t.Run("import preview", func(t *testing.T) {
		home := t.TempDir()
		src := filepath.Join(t.TempDir(), "export.yaml")
		refused(t, home, src, "--yes", "--dry-run", "init", "--from", src)
		if _, err := os.Stat(config.StatePathForHome(home)); !os.IsNotExist(err) {
			t.Errorf("import preview created state: %v", err)
		}
	})
	t.Run("profile preview", func(t *testing.T) {
		home := t.TempDir()
		refused(t, home, config.StatePathForHome(home), "profile", "root", "--reset", "--dry-run")
	})
	for _, mode := range []string{"preview", "write"} {
		t.Run("export "+mode, func(t *testing.T) {
			home := t.TempDir()
			writeCLITestFile(t, config.StatePathForHome(home), "name: Source\n")
			dest := filepath.Join(t.TempDir(), "export.yaml")
			args := []string{"config", "export", dest}
			if mode == "preview" {
				args = append(args, "--dry-run")
			}
			refused(t, home, dest, args...)
		})
	}
}

// Exercise the state writers outside the wizard, apply and backup tests.
// A comment catches a rewrite even if saving would preserve every value.
func TestStateWriterPreviews(t *testing.T) {
	t.Setenv("DOTFILES_HOME", "")
	t.Setenv("DOTFILES_PROFILE", "")
	home, _ := goldenAIScheduleFixture(t)
	state := config.StatePathForHome(home)
	const seed = "# unchanged\nname: Preview\nprofile: minimal\nmodules:\n  guard:\n    careful: true\n    freeze_dir: /fixture\n  ai:\n    tooling:\n      agents: [claude]\n"
	bin := t.TempDir()
	for name, response := range map[string]string{
		"brew": "exit 0", "docker": "exit 0", "cloudflared": "exit 0", "sw_vers": "echo 26.0",
	} {
		stub := filepath.Join(bin, name)
		writeCLITestFile(t, stub, "#!/bin/sh\n"+response+"\n")
		if err := os.Chmod(stub, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	cases := [][]string{
		{"guard", "disable"}, {"guard", "freeze", home}, {"guard", "unfreeze"},
		{"ai", "hud", "apply", "--tool", "claude", "--persist"},
		{"ai", "coauthor-guard", "apply", "--persist"},
		{"ai", "update", "schedule", "enable"}, {"ai", "update", "schedule", "disable"},
		{"ai", "setup", "--non-interactive", "--agents="},
		{"secrets", "backup", t.TempDir()},
		{"container", "setup"},
	}
	if runtime.GOOS == "darwin" {
		cases = append(cases,
			[]string{"apps", "install", "raycast"},
			[]string{"apps", "backup", "arc", "--to", t.TempDir()},
			[]string{"tunnel", "setup", "--hostname", "ssh.example.invalid", "--name", "fixture"},
			[]string{"tunnel", "uninstall"})
	}
	for _, args := range cases {
		t.Run(strings.Join(args[:2], " "), func(t *testing.T) {
			writeCLITestFile(t, state, seed)
			out, stderr, err := runDotForTest(append([]string{"--dry-run", "--yes"}, args...)...)
			if err != nil {
				t.Fatalf("%v: %v\n%s%s", args, err, out, stderr)
			}
			if got := mustReadFile(t, state); got != seed {
				t.Fatalf("%v changed state: %q", args, got)
			}
		})
	}
}

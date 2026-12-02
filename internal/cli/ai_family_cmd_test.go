package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

func suiteCLIFixture(t *testing.T) (home, log string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(admission.IgnoreEnv, "pressure,uncovered")
	t.Setenv(admission.NestedEnv, "")
	log = filepath.Join(home, "asuite-log")
	t.Setenv("ASUITE_TEST_LOG", log)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ASUITE_TEST_LOG"
if [ -n "$AGENT_SUITE_HOME" ]; then exit 42; fi
if [ "$1" = --version ]; then printf '%s\n' 'asuite 0.1.3'; exit 0; fi
if [ "$1" = list ]; then
  printf '%s\n' '{"tools":[{"id":"askill","current":"0.1.0","previous":"0.0.9","installed":["0.0.9","0.1.0"]},{"id":"atex","current":null,"previous":null,"installed":[]}]}'
else
  printf '%s\n' 'suite stdout'
  printf '%s\n' 'suite stderr' >&2
  exit "${ASUITE_TEST_EXIT:-0}"
fi
`
	if err := os.WriteFile(filepath.Join(bin, "asuite"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return home, log
}

func TestAIFamilyDelegatesCommands(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		call string
		exit string
		code int
	}{
		{"install", []string{"install", "--all"}, "install --all", "0", 0},
		{"adopt", []string{"install", "amem", "--adopt"}, "install amem --adopt", "0", 0},
		{"update", []string{"update"}, "update", "17", 17},
		{"rollback", []string{"rollback", "askill"}, "rollback askill", "0", 0},
		{"dry run", []string{"--dry-run", "install", "askill", "--version", "v0.1.0"}, "install askill --version 0.1.0 --dry-run", "0", 0},
		{"status", []string{"status"}, "list --json", "0", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, log := suiteCLIFixture(t)
			t.Setenv("ASUITE_TEST_EXIT", tc.exit)
			t.Setenv("AGENT_SUITE_HOME", "/outside-suite")
			out, stderr, err := runDotForTest(append([]string{"--home", home, "ai", "family"}, tc.args...)...)
			if got := ErrorExitCode(err); got != tc.code {
				t.Fatalf("exit code = %d, want %d, error = %v", got, tc.code, err)
			}
			calls, err := os.ReadFile(log)
			if err != nil || string(calls) != "--version\n"+tc.call+"\n" {
				t.Fatalf("asuite calls = %q, %v", calls, err)
			}
			if tc.name == "status" {
				if !strings.Contains(out, "askill: active current 0.1.0, previous 0.0.9 (installed: 0.0.9, 0.1.0)") ||
					!strings.Contains(out, "atex: not-installed") {
					t.Fatalf("status = %q", out)
				}
			} else if out != "suite stdout\n" || !strings.Contains(stderr, "suite stderr") {
				t.Fatalf("stdout=%q stderr=%q", out, stderr)
			}
		})
	}
}

func TestAIFamilyWithoutAsuiteDoesNotInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	for _, args := range [][]string{{"install", "--all"}, {"update"}, {"rollback", "askill"}, {"status"}} {
		_, _, err := runDotForTest(append([]string{"--home", home, "ai", "family"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "asuite binary is missing; run dot ai suite install") {
			t.Fatalf("%v returned %v", args, err)
		}
	}
	files, err := os.ReadDir(home)
	if err != nil || len(files) != 0 {
		t.Fatalf("missing asuite mutated home: %v, %v", files, err)
	}
}

func TestAIFamilyAdmissionDefersBeforeAsuiteStarts(t *testing.T) {
	home, log := suiteCLIFixture(t)
	ctx := context.Background()
	runner := exec.NewProbeRunner()
	store := admission.NewStore(admission.DefaultStateRoot(home), runner)
	lease, err := admission.SelfLease(ctx, runner, home)
	if err != nil {
		t.Fatal(err)
	}
	slot, holder, err := store.Acquire(ctx, admission.MaintenanceScope, admission.ClassMaintenance, lease)
	if err != nil || slot == nil {
		t.Fatalf("occupy maintenance slot: %v, holder=%+v", err, holder)
	}
	t.Cleanup(func() { _ = slot.Release() })
	_, _, err = runDotForTest("--home", home, "ai", "family", "install", "--all")
	if got := ErrorExitCode(err); got != 75 {
		t.Fatalf("exit = %d, error = %v", got, err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("asuite ran under deferral: %v", err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "family", "status")
	if err != nil || !strings.Contains(out, "askill: active") {
		t.Fatalf("status under maintenance contention = %q, %v", out, err)
	}
	out, _, err = runDotForTest("--home", home, "--dry-run", "ai", "family", "install", "--all")
	if err != nil || out != "suite stdout\n" {
		t.Fatalf("dry run under maintenance contention = %q, %v", out, err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || string(calls) != "--version\nlist --json\n--version\ninstall --all --dry-run\n" {
		t.Fatalf("status and dry-run calls = %q, %v", calls, err)
	}
}

func TestAIFamilyReadsSuiteMinimumFromUserConfig(t *testing.T) {
	home, callsPath := suiteCLIFixture(t)
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"), "modules:\n  ai:\n    suite_min_version: 0.1.4\n")
	_, _, err := runDotForTest("--home", home, "ai", "family", "status")
	if err == nil || !strings.Contains(err.Error(), "asuite 0.1.3 is older than required 0.1.4") {
		t.Fatalf("configured minimum was not applied: %v", err)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil || string(calls) != "--version\n" {
		t.Fatalf("asuite calls = %q, %v", calls, err)
	}
}

func TestAIFamilyRejectsAdoptingAllTools(t *testing.T) {
	home, log := suiteCLIFixture(t)
	_, _, err := runDotForTest("--home", home, "ai", "family", "install", "--all", "--adopt")
	if ErrorExitCode(err) != 2 || !strings.Contains(err.Error(), "name the tool IDs to adopt") {
		t.Fatalf("combined flags returned %v", err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("asuite ran despite conflicting flags: %v", err)
	}
}

func TestAIFamilyRejectsFlagsPassedAsToolIDs(t *testing.T) {
	home, log := suiteCLIFixture(t)
	for _, args := range [][]string{{"install", "--", "--all", "--adopt"}, {"update", "--", "--dry-run"}, {"rollback", "--", "--dry-run"}} {
		_, _, err := runDotForTest(append([]string{"--home", home, "ai", "family"}, args...)...)
		if ErrorExitCode(err) != 2 || !strings.Contains(err.Error(), "use a tool ID from dot ai family status") {
			t.Fatalf("%v returned %v", args, err)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("asuite ran with a flag passed as an ID: %v", err)
	}
}

func TestAIFamilyAuditsOnlySuccessfulMutations(t *testing.T) {
	home, _ := suiteCLIFixture(t)
	for _, args := range [][]string{{"install", "askill", "--adopt"}, {"update"}, {"rollback", "askill"}} {
		if _, _, err := runDotForTest(append([]string{"--home", home, "ai", "family"}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := runDotForTest("--home", home, "--dry-run", "ai", "family", "install", "--all"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ASUITE_TEST_EXIT", "17")
	if _, _, err := runDotForTest("--home", home, "ai", "family", "update"); ErrorExitCode(err) != 17 {
		t.Fatalf("update returned %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".local", "share", "dotfiles", "ai", "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d audit events, want 3", len(lines))
	}
	for i, subcommand := range []string{"install", "update", "rollback"} {
		line := lines[i]
		ids := `"ids":["askill"]`
		if subcommand == "update" {
			ids = `"ids":[]`
		}
		for _, want := range []string{`"type":"ai.family.` + subcommand + `"`, `"subcommand":"` + subcommand + `"`, ids, `"exit_code":0`} {
			if !strings.Contains(line, want) {
				t.Errorf("audit event %q lacks %q", line, want)
			}
		}
	}
}

// #483 AC5: dot ai suite doctor flags a host entry inside the legacy store
// without taking admission or writing anything.
func TestAISuiteDoctorFlagsLegacyHostEntry(t *testing.T) {
	home, log := suiteCLIFixture(t)
	kiro := filepath.Join(home, ".kiro", "settings", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(kiro), 0o700); err != nil {
		t.Fatal(err)
	}
	entry := `{"mcpServers":{"amem":{"command":"` + filepath.Join(home, ".local", "share", "dotfiles", "tools", "amem", "current", "bin", "amem") + `"}}}` + "\n"
	if err := os.WriteFile(kiro, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "suite", "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	for _, want := range []string{`"check": "legacy-host-entry"`, kiro, `"version": "0.1.3"`, "dot ai family install amem --adopt"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
	if data, _ := os.ReadFile(log); strings.TrimSpace(string(data)) != "--version" {
		t.Errorf("doctor ran asuite beyond --version: %q", data)
	}
	if got, _ := os.ReadFile(kiro); string(got) != entry {
		t.Error("doctor modified the host config")
	}
}

func TestAISuiteDoctorFailsWithoutAsuite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	out, _, err := runDotForTest("--home", home, "ai", "suite", "doctor")
	if err == nil || !strings.Contains(out, "dot ai suite install") {
		t.Fatalf("doctor without asuite: err=%v\n%s", err, out)
	}
}

func TestAISuiteDoctorShowsRelativeHomeFinding(t *testing.T) {
	out, _, err := runDotForTest("--home", "relative/home", "ai", "suite", "doctor", "--json")
	if ErrorExitCode(err) != 1 || !strings.Contains(out, `"check": "home"`) ||
		!strings.Contains(out, "tooling home is relative") {
		t.Fatalf("doctor = %q, %v", out, err)
	}
	if msg := err.Error(); !strings.HasPrefix(msg, "tooling home is relative") || !strings.Contains(msg, "; next: ") || strings.Contains(msg, "; run ") {
		t.Fatalf("doctor error = %q", msg)
	}
}

// #91 item 2: the doctor's error names the failing cause and its next step.
func TestAISuiteDoctorErrorNamesCauseAndNextStep(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	_, _, err := runDotForTest("--home", home, "ai", "suite", "doctor")
	if err == nil || err.Error() != "asuite binary is missing; next: dot ai suite install --home "+shellQuote(home) {
		t.Fatalf("doctor error = %v", err)
	}
}

// #91 item 5: a prerelease --version is refused before asuite runs.
func TestAIFamilyInstallRejectsUnstableVersion(t *testing.T) {
	home, log := suiteCLIFixture(t)
	for _, version := range []string{"0.2.0-rc.1", "1.2", "latest"} {
		_, _, err := runDotForTest("--home", home, "ai", "family", "install", "amem", "--version", version)
		if err == nil || !strings.Contains(err.Error(), "not a stable X.Y.Z release") {
			t.Fatalf("--version %s: err = %v", version, err)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("asuite ran for an unstable version: %v", err)
	}
}

// #91 item 7: DOTFILES_HOME selects an explicit home exactly like --home, so
// the asuite child gets the same isolated environment either way.
func TestAIFamilyTreatsDotfilesHomeLikeHomeFlag(t *testing.T) {
	home, log := suiteCLIFixture(t)
	t.Setenv("AGENT_SUITE_HOME", "/outside-suite")
	t.Setenv("DOTFILES_HOME", home)
	if _, _, err := runDotForTest("--dry-run", "ai", "family", "install", "amem"); err != nil {
		t.Fatalf("DOTFILES_HOME install: %v", err)
	}
	if calls, _ := os.ReadFile(log); string(calls) != "--version\ninstall amem --dry-run\n" {
		t.Fatalf("asuite calls = %q (AGENT_SUITE_HOME leaked: exit 42 path)", calls)
	}
}

// #91 item 8: an asuite failure ends with a cause and next step, not a bare
// exit-status line.
func TestAIFamilyFailureNamesNextStep(t *testing.T) {
	home, _ := suiteCLIFixture(t)
	t.Setenv("ASUITE_TEST_EXIT", "17")
	_, _, err := runDotForTest("--home", home, "ai", "family", "update")
	if ErrorExitCode(err) != 17 || err.Error() != "asuite exited with status 17; its output above names the cause; check the installation with dot ai suite doctor" {
		t.Fatalf("err = %v", err)
	}
}

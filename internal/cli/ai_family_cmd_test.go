package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func suiteCLIFixture(t *testing.T) (home, log string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	log = filepath.Join(home, "asuite-log")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
printf '%s\n' "$*" >> ` + shellQuote(log) + `
if [ -n "$AGENT_SUITE_HOME" ]; then exit 42; fi
if [ "$1" = --version ]; then printf '%s\n' 'asuite 0.1.3'; exit 0; fi
exit 42
`
	if err := os.WriteFile(filepath.Join(bin, "asuite"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return home, log
}

func TestAISuiteDoctorReadsSuiteMinimumFromUserConfig(t *testing.T) {
	home, log := suiteCLIFixture(t)
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"), "modules:\n  ai:\n    suite_min_version: 0.1.4\n")
	_, _, err := runDotForTest("--home", home, "ai", "suite", "doctor")
	if err == nil || !strings.Contains(err.Error(), "asuite 0.1.3 is older than required 0.1.4") {
		t.Fatalf("configured minimum was not applied: %v", err)
	}
	if got := readFile(t, log); got != "--version\n" {
		t.Fatalf("asuite calls = %q", got)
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
	for _, want := range []string{`"check": "legacy-host-entry"`, kiro, `"version": "0.1.3"`, "dot admit --class maintenance -- /usr/bin/env -i HOME=" + shellQuote(home), "asuite install amem --adopt"} {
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

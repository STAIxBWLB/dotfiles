package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAIFamilyRetired(t *testing.T) {
	const maintenance = "dot admit --class maintenance -- asuite "
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"bare", nil, []string{maintenance + "install", maintenance + "update", maintenance + "rollback", "asuite status"}},
		{"install", []string{"install", "amem"}, []string{maintenance + "install amem"}},
		{"all", []string{"install", "--all"}, []string{maintenance + "install --all"}},
		{"adopt", []string{"install", "amem", "vmem", "--adopt"}, []string{maintenance + "install amem vmem --adopt"}},
		{"update", []string{"update"}, []string{maintenance + "update"}},
		{"selected", []string{"update", "ahub"}, []string{maintenance + "update ahub"}},
		{"rollback", []string{"rollback", "askill"}, []string{maintenance + "rollback askill"}},
		{"status", []string{"status"}, []string{"asuite status"}},
		{"preview", []string{"--dry-run", "install", "amem", "--version", "v1.2.3"}, []string{"asuite install amem --version 1.2.3 --dry-run"}},
		{"preview update", []string{"update", "amem", "--dry-run"}, []string{"asuite update amem --dry-run"}},
		{"preview rollback", []string{"rollback", "amem", "--dry-run"}, []string{"asuite rollback amem --dry-run"}},
		{"preview status", []string{"status", "--dry-run"}, []string{"asuite list --json", "asuite status --read-only", "0.1.26 or later"}},
		{"preview bare", []string{"--dry-run"}, []string{"asuite list --json", "asuite status --read-only", "0.1.26 or later", "asuite update --dry-run"}},
		{"help", []string{"--help"}, []string{"asuite status"}},
		{"unknown", []string{"unknown"}, []string{"asuite status"}},
		{"incompatible", []string{"install", "--adopt", "--all"}, []string{"asuite status"}},
		{"invalid version", []string{"install", "amem", "--version", "latest"}, []string{maintenance + "install <id> --version X.Y.Z"}},
		{"invalid flag", []string{"update", "--unknown"}, []string{"asuite status"}},
		{"invalid id", []string{"install", "--", "--adopt"}, []string{"asuite status"}},
		{"unsafe", []string{"update", "$(unsafe)"}, []string{"asuite status"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, log := suiteCLIFixture(t)
			t.Setenv("DOTFILES_HOME", "")
			out, _, err := runDotForTest(append([]string{"ai", "family"}, tc.args...)...)
			if err == nil || !strings.Contains(err.Error(), "dot ai family") || out != "" {
				t.Errorf("expected retirement error, got output %q, error %v", out, err)
			} else {
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("missing %q in %v", want, err)
					}
				}
				if (tc.name == "status" || strings.HasPrefix(tc.name, "preview")) && strings.Contains(err.Error(), "dot admit") {
					t.Errorf("read-only hint takes admission: %v", err)
				}
				if strings.Contains(err.Error(), "$(unsafe)") {
					t.Errorf("echoed shell input in %v", err)
				}
			}
			for _, file := range []string{log, filepath.Join(home, ".local/share/dotfiles/ai/events.jsonl")} {
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					t.Errorf("unexpected asuite invocation or audit event at %s: %v", file, err)
				}
			}
		})
	}
}

func TestAIFamilyRetiredHome(t *testing.T) {
	_, log := suiteCLIFixture(t)
	home := filepath.Join(t.TempDir(), "selected home")
	other := t.TempDir()
	for _, tc := range []struct {
		env  string
		args []string
		want string
	}{
		{home, []string{"--dry-run", "ai", "family", "update"}, "asuite update --dry-run"},
		{other, []string{"ai", "family", "update", "--home", home, "--dry-run"}, "asuite update --dry-run"},
		{other, []string{"--home", home, "ai", "family", "update", "--dry-run"}, "asuite update --dry-run"},
		{other, []string{"ai", "family", "status", "--home", home}, "asuite status"},
	} {
		t.Setenv("DOTFILES_HOME", tc.env)
		_, _, err := runDotForTest(tc.args...)
		if err == nil || !strings.Contains(err.Error(), "/usr/bin/env -i HOME="+shellQuote(home)) ||
			!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "dot admit") {
			t.Errorf("%v: %v", tc.args, err)
		}
	}
	_, _, err := runDotForTest("--home", home, "ai", "family", "status", "--dry-run")
	if err == nil || strings.Count(err.Error(), "/usr/bin/env -i HOME="+shellQuote(home)+" PATH=") != 2 ||
		!strings.Contains(err.Error(), "asuite list --json") || !strings.Contains(err.Error(), "asuite status --read-only") ||
		strings.Contains(err.Error(), "dot admit") {
		t.Errorf("expected both status previews scoped to the selected home: %v", err)
	}
	_, _, err = runDotForTest("--home", home, "ai", "family", "install", "amem")
	if err == nil || !hasScopedSuiteInstall(err.Error(), home, "amem") {
		t.Errorf("unscoped install: %v", err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Errorf("asuite ran: %v", err)
	}
}

func TestAIFamilyRetiredHidden(t *testing.T) {
	for _, args := range [][]string{{"ai", "--help"}, {"__complete", "ai", "fam"}} {
		out, _, err := runDotForTest(args...)
		if err != nil || strings.Contains(out, "family") {
			t.Errorf("%v still advertises family: %q, %v", args, out, err)
		}
	}
}

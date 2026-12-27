package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A refused home is a refusal like any other: with --json it is a report.
func TestRefusedHomeIsAJSONReport(t *testing.T) {
	home, file := storedDecisionFixture(t)
	t.Setenv("DOTFILES_HOME", home)
	promote := []string{"ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file}
	for _, tc := range []struct {
		name, schema, state string
		dryRun              any
		args                []string
	}{
		{"import", "dot.ai.decisions.import/v1", "outcome", false, []string{"ai", "eval", "decisions", "import", file}},
		{"import preview", "dot.ai.decisions.import/v1", "outcome", true, []string{"ai", "eval", "decisions", "import", file, "--dry-run"}},
		{"promote preview", "dot.ai.gateway.promote/v1", "result", true, append(promote[:len(promote):len(promote)], "--dry-run")},
		{"promote", "dot.ai.gateway.promotion/v1", "outcome", false, append(promote[:len(promote):len(promote)], "--confirm", "x")},
		{"rollback preview", "dot.ai.gateway.promotion/v1", "outcome", true, []string{"ai", "gateway", "rollback", "id", "--dry-run"}},
		{"rollback", "dot.ai.gateway.promotion/v1", "outcome", false, []string{"ai", "gateway", "rollback", "id", "--confirm"}},
	} {
		for selected, want := range map[string]struct {
			code         int
			text, reason string
		}{
			"":                                      {2, "--home is empty", "--home is empty"},
			filepath.Join(home, "absent") + "/../x": {1, "cannot use home", "Check that --home"},
		} {
			t.Run(tc.name+" "+want.text, func(t *testing.T) {
				before := treeOf(t, home)
				args := append([]string{"--home=" + selected}, tc.args...)
				plain, _, err := runDotForTest(args...)
				if err == nil || ErrorExitCode(err) != want.code || strings.Contains(plain, "{") {
					t.Errorf("text: %v\n%s", err, plain)
				}
				out, _, err := runDotForTest(append(args, "--json")...)
				if err == nil || !strings.Contains(err.Error(), want.text) || ErrorExitCode(err) != want.code {
					t.Errorf("json: %v (exit %d)", err, ErrorExitCode(err))
				}
				var report map[string]any
				if err := json.Unmarshal([]byte(out), &report); err != nil {
					t.Fatalf("%v\n%q", err, out)
				}
				reason, _ := report["reason"].(string)
				if report["schema"] != tc.schema || report[tc.state] != "refused" || report["dry_run"] != tc.dryRun || !strings.Contains(reason, want.reason) {
					t.Errorf("%v", report)
				}
				if strings.Contains(out, home) || strings.Contains(out, "absent") {
					t.Errorf("the report names the home: %s", out)
				}
				if list, ok := report["decisions"].([]any); strings.Contains(tc.name, "import") && (!ok || len(list) != 0) {
					t.Errorf("decisions: %v", report["decisions"])
				}
				if after := treeOf(t, home); len(after) != len(before) {
					t.Errorf("a refused command wrote %v", after)
				}
			})
		}
	}
}

// A call that is no preview and no promotion has no report to refuse with.
func TestPromoteChecksTheModeBeforeTheHome(t *testing.T) {
	for want, modes := range map[string][][]string{
		"exactly one of --dry-run and --confirm": {{}, {"--dry-run=false"}, {"--dry-run", "--confirm", "x"}},
		"--send requires --confirm":              {{"--send"}, {"--send", "--dry-run"}},
	} {
		for _, mode := range modes {
			args := append([]string{"--home=", "ai", "gateway", "promote", "--decision", "a", "--deployment", "b", "--json"}, mode...)
			out, _, err := runDotForTest(args...)
			if err == nil || !strings.Contains(err.Error(), want) || ErrorExitCode(err) != 1 || out != "" {
				t.Errorf("%v: %v (exit %d)\n%s", mode, err, ErrorExitCode(err), out)
			}
		}
	}
}

func TestPromoteRefusesRelativeHomeBeforeTheLock(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, mode := range [][]string{{"--confirm", "x"}, {"--dry-run"}} {
		args := append([]string{"--home", ".", "ai", "gateway", "promote", "--decision", "a", "--deployment", "b", "--json"}, mode...)
		out, _, err := runDotForTest(args...)
		if err == nil || !strings.Contains(err.Error(), "absolute path") || !strings.Contains(err.Error(), "--home") || !strings.Contains(out, `"refused"`) {
			t.Errorf("%v: %v\n%s", mode, err, out)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("%v: a refused promotion wrote %v %v", mode, entries, err)
		}
	}
}

func TestExportRefusesTheStateDirectory(t *testing.T) {
	home, _ := decisionFixture(t)
	state := filepath.Join(home, aiStateSubdir)
	if err := os.MkdirAll(filepath.Join(state, "eval", "journal"), 0o700); err != nil {
		t.Fatal(err)
	}
	csv := filepath.Join(t.TempDir(), "judgments.csv")
	if err := os.WriteFile(csv, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commands := [][]string{
		{"ai", "eval", "decisions", "export"},
		{"ai", "models", "profiles", "export"},
		{"ai", "eval", "export"},
		{"ai", "models", "profiles", "convert", csv, "--id-suffix", "-b"},
	}
	fresh, plain := filepath.Join(t.TempDir(), "fresh"), t.TempDir()
	for _, tc := range []struct{ home, output string }{
		{home, filepath.Join(state, "promotions.json")},
		{home, filepath.Join(state, "adoptions.json")},
		{home, filepath.Join(state, "copy.json")},
		{home, filepath.Join(state, "eval", "journal", "copy.json")},
		{plain, filepath.Join(plain, ".local")},
	} {
		for _, command := range commands {
			for _, flags := range [][]string{{"--dry-run"}, nil} {
				args := append([]string{"--home", tc.home}, command...)
				_, _, err := runDotForTest(append(append(args, "--output", tc.output), flags...)...)
				if err == nil || !strings.Contains(err.Error(), "AI state directory") || !strings.Contains(err.Error(), "Choose an --output path") {
					t.Errorf("%v %s %v: %v", command[1:], tc.output, flags, err)
				}
				if _, err := os.Lstat(tc.output); !os.IsNotExist(err) {
					t.Fatalf("%v wrote %s", command[1:], tc.output)
				}
			}
		}
	}
	for _, command := range commands {
		_, _, err := runDotForTest(append([]string{"--home", fresh}, append(command[:len(command):len(command)], "--output", fresh)...)...)
		if err == nil || !strings.Contains(err.Error(), "the home is missing") {
			t.Errorf("%v with a missing home: %v", command[1:], err)
		}
		if _, err := os.Lstat(fresh); !os.IsNotExist(err) {
			t.Fatalf("%v wrote %s", command[1:], fresh)
		}
	}
	out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "convert", csv, "--id-suffix", "-b", "--output", filepath.Join(state, "copy.json"), "--json")
	if err == nil || !strings.Contains(out, `"outcome":"refused"`) {
		t.Errorf("convert --json: %v\n%s", err, out)
	}
	if err := os.Symlink("nowhere", filepath.Join(state, "link")); err != nil {
		t.Fatal(err)
	}
	out, _, err = runDotForTest("--home", home, "ai", "models", "profiles", "convert", csv, "--id-suffix", "-b", "--output", filepath.Join(t.TempDir(), "copy.json"), "--json")
	if err == nil || !strings.Contains(out, "Repair or remove the link") || strings.Contains(out, home) {
		t.Errorf("convert --json with a broken link: %v\n%s", err, out)
	}
}

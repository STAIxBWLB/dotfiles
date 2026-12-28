package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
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

// A call that is no preview and no promotion has no report to refuse with. The
// home is refused first all the same, and as an error only.
func TestPromoteWithoutAValidMode(t *testing.T) {
	home := t.TempDir()
	for want, modes := range map[string][][]string{
		"exactly one of --dry-run and --confirm": {{}, {"--dry-run=false"}, {"--dry-run", "--confirm", "x"}},
		"--send requires --confirm":              {{"--send"}, {"--send", "--dry-run"}},
	} {
		for _, mode := range modes {
			for _, format := range [][]string{nil, {"--json"}} {
				args := append(append([]string{"ai", "gateway", "promote", "--decision", "a", "--deployment", "b"}, format...), mode...)
				out, _, err := runDotForTest(append([]string{"--home="}, args...)...)
				if err == nil || !strings.Contains(err.Error(), "--home is empty") || ErrorExitCode(err) != 2 || out != "" {
					t.Errorf("empty home %v %v: %v (exit %d)\n%s", format, mode, err, ErrorExitCode(err), out)
				}
				out, _, err = runDotForTest(append([]string{"--home", home}, args...)...)
				if err == nil || !strings.Contains(err.Error(), want) || ErrorExitCode(err) != 1 || out != "" {
					t.Errorf("%v %v: %v (exit %d)\n%s", format, mode, err, ErrorExitCode(err), out)
				}
			}
		}
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("no space left") }

// The reason must not get lost with the report that cannot be written.
func TestRefusedHomeWhenTheReportCannotBeWritten(t *testing.T) {
	root := NewRootCmd("dev", "test")
	root.SetOut(fullDisk{})
	root.SetErr(io.Discard)
	root.SetArgs([]string{"--home=", "ai", "gateway", "rollback", "id", "--dry-run", "--json"})
	err := root.Execute()
	if err == nil || ErrorExitCode(err) != 2 || !strings.Contains(err.Error(), "--home is empty") || !strings.Contains(err.Error(), "cannot write the refusal report") {
		t.Errorf("%v (exit %d)", err, ErrorExitCode(err))
	}
}

// The same holds for a home that promote itself refuses.
func TestRelativeHomeWhenThePromotionReportCannotBeWritten(t *testing.T) {
	t.Chdir(t.TempDir())
	promote := []string{"--home", ".", "ai", "gateway", "promote", "--decision", "a", "--deployment", "b"}
	for _, args := range [][]string{
		append(promote[:len(promote):len(promote)], "--dry-run", "--json"),
		append(promote[:len(promote):len(promote)], "--confirm", "x", "--json"),
		append(promote[:len(promote):len(promote)], "--confirm", "x"),
		{"--home", ".", "ai", "gateway", "rollback", "id", "--dry-run", "--json"},
	} {
		root := NewRootCmd("dev", "test")
		root.SetOut(fullDisk{})
		root.SetErr(io.Discard)
		root.SetArgs(args)
		err := root.Execute()
		if err == nil || ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "the home must be an absolute path") || !strings.Contains(err.Error(), "cannot write promotion report") {
			t.Errorf("%v: %v (exit %d)", args[4:], err, ErrorExitCode(err))
		}
	}
}

// A preview that ends in blocked or serving-change is a refusal too.
func TestPreviewResultWhenThePromotionReportCannotBeWritten(t *testing.T) {
	home, file := promoteFixtureCLI(t)
	data, err := os.ReadFile("../../docs/examples/ai-decisions/deployment-serving.json")
	if err != nil {
		t.Fatal(err)
	}
	// The last port in the file belongs to the state after the change.
	cut := strings.LastIndex(string(data), "8000")
	changed := string(data[:cut]) + "8001" + string(data[cut+len("8000"):])
	serving := filepath.Join(t.TempDir(), "deployment.json")
	writeCLITestFile(t, serving, changed)
	for _, tc := range []struct{ result, file, token string }{
		{"serving-change", serving, "oma_synthetic_only"},
		{"blocked", file, ""},
	} {
		t.Setenv("FAKE_PROMOTE_TOKEN", tc.token)
		for _, format := range [][]string{nil, {"--json"}} {
			root := NewRootCmd("dev", "test")
			root.SetOut(fullDisk{})
			root.SetErr(io.Discard)
			root.SetArgs(append([]string{"--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", tc.file, "--dry-run"}, format...))
			err := root.Execute()
			if ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "promotion plan is "+tc.result) || !strings.Contains(err.Error(), "cannot write promotion report") {
				t.Errorf("%s %v: %v (exit %d)", tc.result, format, err, ErrorExitCode(err))
			}
			// Nothing was listed, so the advice must not point at the list.
			if err != nil && (!strings.Contains(err.Error(), "repeat --dry-run") || strings.Contains(err.Error(), "above") || strings.Contains(err.Error(), "listed")) {
				t.Errorf("%s %v: advice for a report nobody saw: %v", tc.result, format, err)
			}
		}
	}
}

// A confirmed change is done even when its report is lost.
func TestConfirmedOutcomeWhenThePromotionReportCannotBeWritten(t *testing.T) {
	for _, format := range [][]string{nil, {"--json"}} {
		home, file := promoteFixtureCombos(t, `{"combos":[]}`, true)
		t.Setenv("FAKE_PROMOTE_TOKEN", "oma_synthetic_only")
		gateway := []string{"--home", home, "ai", "gateway"}
		promote := append(gateway[:len(gateway):len(gateway)], "promote", "--decision", "coding-v1", "--deployment", file)
		out, _, err := runDotForTest(append(promote[:len(promote):len(promote)], "--dry-run", "--json")...)
		var plan struct{ Fingerprint string }
		if err != nil || json.Unmarshal([]byte(out), &plan) != nil || plan.Fingerprint == "" {
			t.Fatalf("%v\n%s", err, out)
		}
		lost := func(outcome string, args ...string) {
			t.Helper()
			root := NewRootCmd("dev", "test")
			root.SetOut(fullDisk{})
			root.SetErr(io.Discard)
			root.SetArgs(append(args, format...))
			err := root.Execute()
			if ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), outcome) || !strings.Contains(err.Error(), "cannot write promotion report") || !strings.Contains(err.Error(), "dot ai gateway promotions") {
				t.Errorf("%v: want %s, got %v (exit %d)", format, outcome, err, ErrorExitCode(err))
			}
		}
		lost("applied", append(promote[:len(promote):len(promote)], "--confirm", plan.Fingerprint)...)
		out, _, err = runDotForTest(append(gateway[:len(gateway):len(gateway)], "promotions", "--json")...)
		var journal struct{ Promotions []struct{ ID, State string } }
		if err != nil || json.Unmarshal([]byte(out), &journal) != nil || len(journal.Promotions) != 1 || journal.Promotions[0].State != "applied" {
			t.Fatalf("%v\n%s", err, out)
		}
		lost("rolled-back", append(gateway[:len(gateway):len(gateway)], "rollback", journal.Promotions[0].ID, "--confirm")...)
	}
}

// The plan command looks up the run ID in the stores. The refusal of the
// output path has to come first, because it names the obstacle.
func TestPlanNamesTheObstacleBeforeTheStores(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".local"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(home, ".local", "share")); err != nil {
		t.Fatal(err)
	}
	_, _, err := runDotForTest("--home", home, "ai", "eval", "plan", "../../docs/examples/ai-eval/trial-cold.json", "--output", filepath.Join(t.TempDir(), "plan.json"))
	if err == nil || !strings.Contains(err.Error(), `".local/share" in the home is a symbolic link`) || !strings.Contains(err.Error(), "Repair or remove the link") {
		t.Error(err)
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
	csv := "../../docs/examples/model-profiles/judgments.csv"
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
		{home, filepath.Join(home, ".local")},
		{plain, filepath.Join(plain, ".local")},
	} {
		for _, command := range commands {
			if tc.home == plain && slices.Contains(command, "convert") {
				continue // No profile, so nothing to write.
			}
			for _, flags := range [][]string{{"--dry-run"}, nil} {
				args := append([]string{"--home", tc.home}, command...)
				_, _, err := runDotForTest(append(append(args, "--output", tc.output), flags...)...)
				if err == nil || !strings.Contains(err.Error(), "AI state directory") || !strings.Contains(err.Error(), "Choose an --output path") {
					t.Errorf("%v %s %v: %v", command[1:], tc.output, flags, err)
				}
				if info, err := os.Lstat(tc.output); err == nil && !info.IsDir() {
					t.Fatalf("%v wrote %s", command[1:], tc.output)
				}
			}
		}
	}
	for _, command := range commands[:3] {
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

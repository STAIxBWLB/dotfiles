package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The home is empty, so the report names the missing profile.
func goldenDecisionExportFixture(t *testing.T) (home, file string) {
	t.Helper()
	src, _ := storedDecisionFixture(t)
	home, file = t.TempDir(), filepath.Join(t.TempDir(), "decisions.json")
	t.Setenv("HOME", home)
	t.Setenv("DOTFILES_HOME", "")
	if _, _, err := runDotForTest("--home", src, "ai", "eval", "decisions", "export", "--output", file); err != nil {
		t.Fatal(err)
	}
	return home, file
}

func TestDecisionTransfer(t *testing.T) {
	src, _ := storedDecisionFixture(t)
	dst, process := t.TempDir(), t.TempDir()
	t.Setenv("HOME", process) // --home decides, not the home of the process.
	run := func(home string, args ...string) (string, string, error) {
		return runDotForTest(append([]string{"--home", home, "ai", "eval", "decisions"}, args...)...)
	}
	must := func(home string, args ...string) string {
		t.Helper()
		out, errOut, err := run(home, args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, errOut)
		}
		return out
	}
	want := must(src, "export")
	file := filepath.Join(t.TempDir(), "decisions.json")
	if _, errOut, err := run(src, "export", "--output", file, "--dry-run"); err != nil || !strings.Contains(errOut, "Would write") {
		t.Fatal(errOut, err)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatal("a dry run wrote the export")
	}
	if out := must(src, "export", "--output", file); out != "" {
		t.Fatal("unexpected output", out)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != want {
		t.Fatal("file and stdout differ", err)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("want mode 0600", err)
	}
	for _, c := range [][]string{{file, "already exists"}, {"", "--output"}} {
		if _, _, err := run(src, "export", "--output", c[0]); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Fatal("want a refused output", err)
		}
	}

	out := must(dst, "import", file, "--dry-run")
	if !strings.Contains(out, "Dry run") || !strings.Contains(out, "coding-v1 (scope example): stored") || !strings.Contains(out, "profile example-model-a-gpu0: missing") {
		t.Fatal(out)
	}
	if files, err := os.ReadDir(dst); err != nil || len(files) > 0 {
		t.Fatal("a dry run wrote", files, err)
	}
	var report struct {
		Schema    string `json:"schema"`
		DryRun    *bool  `json:"dry_run"`
		Outcome   string `json:"outcome"`
		Decisions []struct {
			ID      string `json:"id"`
			Outcome string `json:"outcome"`
		} `json:"decisions"`
	}
	if err := json.Unmarshal([]byte(must(dst, "import", file, "--json")), &report); err != nil || report.Schema != "dot.ai.decisions.import/v1" || report.DryRun == nil || *report.DryRun || report.Outcome != "applied" || len(report.Decisions) != 1 || report.Decisions[0].Outcome != "stored" {
		t.Fatal(report, err)
	}
	if got := must(dst, "export"); got != want {
		t.Fatalf("export changed on the way:\n%s\n%s", want, got)
	}
	if out := must(dst, "import", file); !strings.Contains(out, "coding-v1 (scope example): already recorded") {
		t.Fatal(out)
	}

	bad := filepath.Join(t.TempDir(), "bad.json")
	writeCLITestFile(t, bad, strings.Replace(want, "Use the local variant", "Edited", 1))
	out, _, err = run(dst, "import", bad)
	if err == nil || !strings.Contains(out, "refused") || !strings.Contains(out, "checksum") {
		t.Fatal(out, err)
	}
	if files, err := os.ReadDir(process); err != nil || len(files) > 0 {
		t.Fatal("the process home was used", files, err)
	}

	empty := t.TempDir()
	none := filepath.Join(t.TempDir(), "none.json")
	writeCLITestFile(t, none, must(empty, "export"))
	if out := must(empty, "import", none); !strings.Contains(out, "No decisions in the file") {
		t.Fatal(out)
	}
	if files, err := os.ReadDir(empty); err != nil || len(files) > 0 {
		t.Fatal("an empty export wrote", files, err)
	}
}

func TestDecisionTransferOutputGuidance(t *testing.T) {
	home, _ := storedDecisionFixture(t)
	file := filepath.Join(t.TempDir(), "decisions.json")
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "decisions", "export", "--output", file); err != nil {
		t.Fatal(err)
	}
	closed, err := os.CreateTemp(t.TempDir(), "closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"export"}, {"import", file}, {"import", file, "--json"}} {
		root := NewRootCmd("dev", "test")
		root.SetOut(closed)
		root.SetErr(&strings.Builder{})
		root.SetArgs(append([]string{"--home", home, "ai", "eval", "decisions"}, args...))
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "output destination") {
			t.Fatalf("%v: want output guidance, got %v", args, err)
		}
	}
	root := NewRootCmd("dev", "test")
	root.SetOut(&strings.Builder{})
	root.SetErr(closed)
	root.SetArgs([]string{"--home", home, "ai", "eval", "decisions", "export", "--dry-run", "--output", file + ".new"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "Check where stderr goes") {
		t.Fatalf("want guidance for the preview, got %v", err)
	}
}

// The commands of the guide run as printed: the first block in the old home,
// the second one in the new home.
func TestDecisionTransferGuide(t *testing.T) {
	examples, err := filepath.Abs("../../docs/examples")
	if err != nil {
		t.Fatal(err)
	}
	guide, err := os.ReadFile("../../docs/guides/agents.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(guide), "\n### Move evaluation records to another home\n")
	if !ok {
		t.Fatal("the guide has no section on moving evaluation records")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	blocks := regexp.MustCompile("(?s)```sh\n(.*?)```").FindAllStringSubmatch(section, -1)
	if len(blocks) != 2 {
		t.Fatalf("want two command blocks, got %d", len(blocks))
	}
	dot := func(args ...string) string {
		t.Helper()
		out, errOut, err := runDotForTest(args...)
		if err != nil {
			t.Fatalf("dot %s: %v\n%s%s", strings.Join(args, " "), err, out, errOut)
		}
		return out
	}
	run := func(block string) {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(block), "\n")
		for i, line := range lines {
			// A pasted block has to stop at the first refused command.
			line, chained := strings.CutSuffix(line, " &&")
			if chained != (i < len(lines)-1) {
				t.Fatalf("join the commands of a block with &&: %q", line)
			}
			words := strings.Fields(line)
			if len(words) < 2 || words[0] != "dot" || strings.ContainsAny(line, `"'$|&;<>#`) {
				t.Fatalf("this test runs plain dot commands only: %q", line)
			}
			dot(words[1:]...)
		}
	}
	records := func() string {
		t.Helper()
		return dot("ai", "eval", "export", "--include-private") +
			dot("ai", "eval", "export", "--quarantined", "--include-private") +
			dot("ai", "models", "profiles", "export") +
			dot("ai", "eval", "decisions", "export")
	}

	old, fresh := t.TempDir(), t.TempDir()
	t.Setenv("HOME", old)
	t.Setenv("DOTFILES_HOME", "") // It would win over HOME and be written to.
	history := filepath.Join(examples, "ai-eval/history.json")
	dot("ai", "eval", "import", history)
	data, err := os.ReadFile(history)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["runs"].([]any)[0].(map[string]any)["checksum"] = "sha256:" + strings.Repeat("0", 64)
	if data, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	quarantined := filepath.Join(t.TempDir(), "changed.json")
	writeCLITestFile(t, quarantined, string(data))
	dot("ai", "eval", "import", quarantined)
	if out := dot("ai", "eval", "show", "--quarantined"); !strings.Contains(out, "quarantine:") {
		t.Fatal("no quarantined run", out)
	}
	dot("ai", "models", "profiles", "import", filepath.Join(examples, "model-profiles/profiles.json"))
	dot("ai", "eval", "select", filepath.Join(examples, "ai-decisions/decision.json"))
	want := records()

	t.Chdir(t.TempDir())
	run(blocks[0][1])
	t.Setenv("HOME", fresh)
	run(blocks[1][1])
	if _, err := os.Stat(filepath.Join(fresh, ".local/share/dotfiles/ai/decisions.json")); err != nil {
		t.Fatal("the new home has no decisions", err)
	}
	if got := records(); got != want {
		t.Fatalf("the records changed on the way:\n%s\n%s", want, got)
	}
}

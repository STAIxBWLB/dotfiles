package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func goldenEvalInputFixture(t *testing.T) (home, input string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	input = filepath.Join(t.TempDir(), "fixture.json")
	writeCLITestFile(t, input, `{
  "schema":"dot.ai.eval/v1",
  "runs":[{"id":"fixture-run","cache_state":"cold",
    "provenance":{"source_name":"fixture.json","imported_at":"2026-01-01T00:00:00Z"},
    "config":{"requested_model":"lab/fixture"},
    "cases":[{"id":"fixture-case","kind":"service","status":"missing"}]
  }]
}`)
	return home, input
}

func goldenEvalStoreFixture(t *testing.T) (home, input string) {
	t.Helper()
	home, input = goldenEvalInputFixture(t)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "import", input); err != nil {
		t.Fatal(err)
	}
	return home, input
}

func TestAIEvalCommands(t *testing.T) {
	home := t.TempDir()
	inputs := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	args := []string{"--home", home, "ai", "eval"}
	run := func(extra ...string) (string, string, error) {
		return runDotForTest(append(append([]string{}, args...), extra...)...)
	}
	input := filepath.Join(inputs, "history.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.eval/v1","runs":[{"id":"one","config":{"requested_model":"model\tlabel"},"cases":[{"id":"c","kind":"service","status":"missing","private":{"patch":"fixture-private"}}]}]}`)
	if out, _, err := run("import", "--dry-run", "--json", input); err != nil ||
		!strings.Contains(out, `"schema":"dot.ai.eval.import/v1"`) || !strings.Contains(out, `"dry_run":true`) {
		t.Fatalf("import dry run: %s, %v", out, err)
	}
	if out, _, err := run("show", "--json"); err != nil || !strings.Contains(out, `"runs":[]`) {
		t.Fatalf("show empty: %s, %v", out, err)
	}
	if out, _, err := run("export"); err != nil || !strings.Contains(out, `"runs": []`) {
		t.Fatalf("export empty: %s, %v", out, err)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("read-only commands touched fixture home: %v, %v", entries, err)
	}
	if out, _, err := run("import", input); err != nil || !strings.Contains(out, "one: stored") {
		t.Fatalf("import: %s, %v", out, err)
	}
	if out, _, err := run("show"); err != nil || !strings.Contains(out, "model label [shown altered]") || !strings.Contains(out, "incomplete") {
		t.Fatalf("show: %s, %v", out, err)
	}
	if out, _, err := run("show", "one", "--json"); err != nil || !strings.Contains(out, `"incomplete":true`) ||
		strings.Contains(out, "fixture-private") {
		t.Fatalf("show one: %s, %v", out, err)
	}
	if out, stderr, err := run("export"); err != nil || strings.Contains(out, "fixture-private") ||
		!strings.Contains(stderr, "Private content omitted from 1 cases.") {
		t.Fatalf("public export: %s, %s, %v", out, stderr, err)
	}
	output := filepath.Join(inputs, "export.json")
	if stdout, _, err := run("export", "--include-private", "--output", output); err != nil || stdout != "" {
		t.Fatalf("output export: %s, %v", stdout, err)
	}
	if data, err := os.ReadFile(output); err != nil || !strings.Contains(string(data), "fixture-private") {
		t.Fatalf("private output: %s, %v", data, err)
	}
	if _, _, err := run("export", "--output", output); err == nil || ErrorExitCode(err) != 1 {
		t.Fatalf("existing output was accepted: %v", err)
	}
	if out, _, err := run("--help"); err != nil || !strings.Contains(out, "import") ||
		!strings.Contains(out, "export") || !strings.Contains(out, "show") || strings.Contains(out, "\n  compare") {
		t.Fatalf("eval help: %s, %v", out, err)
	}
}

func TestAIEvalPrivateQuarantineRefusesOutput(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	input := filepath.Join(dir, "quarantine.json")
	output := filepath.Join(dir, "output.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.eval/v1","runs":[{"id":"q","private_checksum":"sha256:`+
		strings.Repeat("0", 64)+`","cases":[{"id":"c","kind":"service","status":"pass","private":{"output":"fixture-only"}}]}]}`)
	t.Setenv("HOME", home)
	if out, _, err := runDotForTest("ai", "eval", "import", input); err != nil || !strings.Contains(out, "q: quarantined") {
		t.Fatalf("quarantine: %s, %v", out, err)
	}
	out, _, err := runDotForTest("ai", "eval", "export", "--quarantined", "--output", output)
	if out != "" || err == nil || ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "q") ||
		!strings.Contains(err.Error(), "--include-private") {
		t.Fatalf("redacted output: %s, %v", out, err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("refused export wrote output: %v", err)
	}
}

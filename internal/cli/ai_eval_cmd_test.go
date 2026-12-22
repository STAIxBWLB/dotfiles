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

func goldenEvalCompareFixture(t *testing.T) (home, input string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	input = filepath.Join(t.TempDir(), "compare.json")
	writeCLITestFile(t, input, `{
  "schema":"dot.ai.eval/v1",
  "runs":[
    {"id":"lab-cold","cache_state":"cold","started_at":"2026-01-01T00:00:00Z",
     "config":{"requested_model":"lab/model","served_model":"lab/model","context_tokens":4096,"max_output_tokens":512,"reasoning":"medium","first_output_definition":"first token"},
     "cases":[{"id":"a","kind":"service","status":"pass","wall_seconds":1.0,"input_tokens":10},
              {"id":"b","kind":"service","status":"pass","wall_seconds":3.0},
              {"id":"c","kind":"service","status":"fail"}]},
    {"id":"lab-warm","cache_state":"warm","started_at":"2026-01-01T01:00:00Z",
     "config":{"requested_model":"lab/model","served_model":"lab/model","context_tokens":4096,"max_output_tokens":512,"reasoning":"medium","first_output_definition":"first token"},
     "cases":[{"id":"a","kind":"service","status":"pass","wall_seconds":2.0,"input_tokens":12},
              {"id":"b","kind":"service","status":"fail","wall_seconds":9.0},
              {"id":"d","kind":"service","status":"pass"}]}
  ]
}`)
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
		!strings.Contains(out, "export") || !strings.Contains(out, "show") || !strings.Contains(out, "compare") {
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

func TestAIEvalCompare(t *testing.T) {
	home, _ := goldenEvalCompareFixture(t)
	run := func(extra ...string) (string, string, error) {
		return runDotForTest(append([]string{"--home", home, "ai", "eval"}, extra...)...)
	}
	first, _, err := run("compare", "lab-cold", "lab-warm")
	if err != nil || !strings.Contains(first, "compare lab-cold vs lab-warm") ||
		!strings.Contains(first, "cache-state-differs") || !strings.Contains(first, "pairs 2") {
		t.Fatalf("compare text: %s, %v", first, err)
	}
	second, _, err := run("compare", "lab-cold", "lab-warm")
	if err != nil || first != second {
		t.Fatalf("compare not deterministic: %v", err)
	}
	if out, _, err := run("compare", "lab-cold", "lab-warm", "--json"); err != nil ||
		!strings.Contains(out, `"schema":"dot.ai.eval.compare/v1"`) || !strings.Contains(out, `"cache-state-differs"`) {
		t.Fatalf("compare json: %s, %v", out, err)
	}
	for _, args := range [][]string{{"compare", "lab-cold", "lab-cold"}, {"compare", "lab-cold", "missing"}} {
		if _, _, err := run(args...); err == nil || ErrorExitCode(err) != 1 {
			t.Fatalf("%v: err = %v, want exit 1", args, err)
		}
	}
	before := snapshotTree(t, home)
	if _, _, err := run("compare", "lab-cold", "lab-warm"); err != nil {
		t.Fatal(err)
	}
	if after := snapshotTree(t, home); before != after {
		t.Fatalf("compare changed the home:\nbefore: %s\nafter: %s", before, after)
	}
}

func TestAIEvalCompareTextGolden(t *testing.T) {
	home, _ := goldenEvalCompareFixture(t)
	out, _, err := runDotForTest("--home", home, "ai", "eval", "compare", "lab-cold", "lab-warm")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/golden/ai-eval-compare.txt")
	if err != nil {
		t.Fatal(err)
	}
	if out != string(want) {
		t.Fatalf("text compare drifted from golden:\ngot:\n%s\nwant:\n%s", out, want)
	}
}

func TestAIEvalCompareOmitsPrivateContent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	input := filepath.Join(t.TempDir(), "private-compare.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.eval/v1","runs":[
		{"id":"priv-a","cache_state":"cold","cases":[{"id":"x","kind":"service","status":"pass","private":{"prompt":"secret prompt","output":"secret output","patch":"secret patch"}}]},
		{"id":"priv-b","cache_state":"cold","cases":[{"id":"x","kind":"service","status":"pass","private":{"prompt":"secret prompt","output":"secret output","patch":"secret patch"}}]}
	]}`)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "import", input); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, home)
	for _, args := range [][]string{{"compare", "priv-a", "priv-b"}, {"compare", "priv-a", "priv-b", "--json"}} {
		out, _, err := runDotForTest(append([]string{"--home", home, "ai", "eval"}, args...)...)
		if err != nil || strings.Contains(out, "secret") {
			t.Fatalf("%v: private content leaked or error: %s, %v", args, out, err)
		}
	}
	if after := snapshotTree(t, home); before != after {
		t.Fatalf("compare changed the home:\nbefore: %s\nafter: %s", before, after)
	}
}

func TestEvalValueTextList(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`["gpu0","gpu1"]`, "[gpu0, gpu1]"},
		{`["first\tdevice","<gpu>&"]`, "[first device [shown altered], <gpu>&]"},
	} {
		if got := evalValueText([]byte(tc.raw)); got != tc.want {
			t.Errorf("evalValueText(%s) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

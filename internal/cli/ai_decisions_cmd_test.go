package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func decisionFixture(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", "../../docs/examples/model-profiles/profiles.json"); err != nil {
		t.Fatal(err)
	}
	return home, "../../docs/examples/ai-decisions/decision.json"
}

func storedDecisionFixture(t *testing.T) (string, string) {
	t.Helper()
	home, file := decisionFixture(t)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "select", file); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".local/share/dotfiles/ai/decisions.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var store struct {
		Records []map[string]any `json:"records"`
	}
	if err = json.Unmarshal(data, &store); err != nil || len(store.Records) != 1 {
		t.Fatal("missing stored record")
	}
	store.Records[0]["recorded_at"] = "2026-01-04T00:00:00Z"
	// Only freeze the local timestamp. The decision checksum must remain valid.
	data, err = json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return home, file
}

func TestDecisionText(t *testing.T) {
	home, file := storedDecisionFixture(t)
	for name, args := range map[string][]string{"select": {"select", file, "--dry-run"}, "decisions-list": {"decisions", "list"}, "decisions-show": {"decisions", "show", "coding-v1"}} {
		out, _, err := runDotForTest(append([]string{"--home", home, "ai", "eval"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(goldenDir, "ai-eval-"+name+".txt")
		if *goldenUpdate {
			if err := os.WriteFile(path, []byte(out), 0600); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil || string(want) != out {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		if name == "decisions-list" && strings.Contains(out, "local variant") {
			t.Fatal("list printed reason")
		}
	}
}

func TestDecisionRefusalRedactsInput(t *testing.T) {
	home, file := decisionFixture(t)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	secret := "sk-" + strings.Repeat("a", 20)
	bad := filepath.Join(t.TempDir(), "bad.json")
	writeCLITestFile(t, bad, strings.Replace(string(data), "Use the local variant for coding.", secret, 1))
	for _, args := range [][]string{{"select", bad}, {"select", bad, "--json"}, {"decisions", "show", secret}} {
		out, stderr, err := runDotForTest(append([]string{"--home", home, "ai", "eval"}, args...)...)
		if err == nil || strings.Contains(out+stderr+err.Error(), secret) {
			t.Fatal("unsafe refusal")
		}
	}
}

func TestDecisionReadOnlyCommands(t *testing.T) {
	home, file := storedDecisionFixture(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(home, ".local/share/dotfiles/ai/decisions.json")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"select", file, "--dry-run", "--json"}, {"decisions", "list", "--json"}, {"decisions", "show", "coding-v1", "--json"}} {
		out, _, err := runDotForTest(append([]string{"--home", home, "ai", "eval"}, args...)...)
		if err != nil || !json.Valid([]byte(out)) {
			t.Fatal(err, out)
		}
		if args[1] == "list" && strings.Contains(out, "reason") {
			t.Fatal("list exposed a reason")
		}
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unexpected write")
	}
}

func TestDecisionOutputGuidance(t *testing.T) {
	home, file := storedDecisionFixture(t)
	closed, err := os.CreateTemp(t.TempDir(), "closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"select", file, "--dry-run"}, {"decisions", "list"}, {"decisions", "show", "coding-v1"}} {
		for _, jsonFlag := range []bool{false, true} {
			argv := append([]string{"--home", home, "ai", "eval"}, args...)
			if jsonFlag {
				argv = append(argv, "--json")
			}
			root := NewRootCmd("dev", "test")
			root.SetArgs(argv)
			root.SetOut(closed)
			root.SetErr(&strings.Builder{})
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), "Check the output destination and retry") || strings.Contains(err.Error(), closed.Name()) {
				t.Errorf("%v json=%t: %v", args, jsonFlag, err)
			}
		}
	}
}

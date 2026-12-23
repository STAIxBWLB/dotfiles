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
	var doc map[string]any
	if err = json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["records"] = store.Records
	data, err = json.Marshal(doc)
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

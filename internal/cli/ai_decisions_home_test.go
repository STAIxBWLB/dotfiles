package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const aiStateSubdir = ".local/share/dotfiles/ai"

// dottedHome returns a path that the kernel resolves to home, and the other
// directory that the same path names when it is cleaned as text.
func dottedHome(t *testing.T, home string) (path, lexical string) {
	t.Helper()
	sub := filepath.Join(home, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	lexical = t.TempDir()
	if err := os.Symlink(sub, filepath.Join(lexical, "link")); err != nil {
		t.Fatal(err)
	}
	return lexical + "/link/..", lexical
}

// jsonField reads one text field of a report: a name or a name in "promotion".
func jsonField(t *testing.T, out, name string) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if in, ok := doc["promotion"].(map[string]any); ok {
		doc = in
	}
	value, _ := doc[name].(string)
	if value == "" {
		t.Fatalf("no %s in %s", name, out)
	}
	return value
}

func onlyTheLink(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Errorf("%s was written: %v %v", dir, entries, err)
	}
}

// Every command here must read and write the home that the shell means.
func TestAIStoresResolveHomeBeforeDotDot(t *testing.T) {
	home, file := storedDecisionFixture(t)
	path, lexical := dottedHome(t, home)
	t.Setenv("HOME", t.TempDir())
	for _, via := range []string{"flag", "DOTFILES_HOME"} {
		t.Run(via, func(t *testing.T) {
			prefix := []string{"--home", path}
			if via != "flag" {
				t.Setenv("DOTFILES_HOME", path)
				prefix = nil
			}
			run := func(want string, args ...string) {
				t.Helper()
				out, _, err := runDotForTest(append(prefix[:len(prefix):len(prefix)], args...)...)
				if err != nil || !strings.Contains(out, want) {
					t.Errorf("%v: want %q, got %v\n%s", args, want, err, out)
				}
			}
			run("coding-v1", "ai", "eval", "decisions", "list")
			run("coding-v1", "ai", "eval", "decisions", "export")
			run("already recorded", "ai", "eval", "select", file, "--dry-run")
			run("example-model-a-gpu0", "ai", "models", "profiles", "list")
			run("lab-cold", "ai", "eval", "import", "../../docs/examples/ai-eval/history.json")
			run("lab-cold", "ai", "eval", "show")
			onlyTheLink(t, lexical)
		})
	}
	if _, err := os.Stat(filepath.Join(home, aiStateSubdir, "eval")); err != nil {
		t.Errorf("the runs are not in the resolved home: %v", err)
	}
}

func TestRecommendReadsOneHome(t *testing.T) {
	home, run := scopedRecommendFixture(t)
	want, err := run("--scope", "team")
	if err != nil {
		t.Fatal(err)
	}
	path, lexical := dottedHome(t, home)
	// The later --home wins.
	got, err := run("--scope", "team", "--home", path)
	if err != nil || got != want {
		t.Errorf("want the answer of the resolved home, got %v\n%s", err, got)
	}
	onlyTheLink(t, lexical)
}

func TestPromoteResolvesHomeBeforeDotDot(t *testing.T) {
	home, file := promoteFixtureCombos(t, `{"combos":[]}`, true)
	path, lexical := dottedHome(t, home)
	promote := []string{"ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run", "--json"}
	want, _, err := runDotForTest(append([]string{"--home", home}, promote...)...)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := runDotForTest(append([]string{"--home", path}, promote...)...)
	if err != nil || jsonField(t, got, "fingerprint") != jsonField(t, want, "fingerprint") {
		t.Fatalf("plan of another home: %v\n%s", err, got)
	}
	applied, _, err := runDotForTest("--home", path, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--confirm", jsonField(t, got, "fingerprint"), "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, applied)
	}
	id := jsonField(t, applied, "id")
	journal, _, err := runDotForTest("--home", home, "ai", "gateway", "promotions")
	if err != nil || !strings.Contains(journal, id) {
		t.Fatalf("no promotion in the resolved home: %v\n%s", err, journal)
	}
	if out, _, err := runDotForTest("--home", path, "ai", "gateway", "promotions"); err != nil || out != journal {
		t.Errorf("promotions of another home: %v\n%s", err, out)
	}
	if out, _, err := runDotForTest("--home", path, "ai", "gateway", "rollback", id, "--dry-run"); err != nil {
		t.Errorf("rollback looked in another home: %v\n%s", err, out)
	}
	onlyTheLink(t, lexical)
}

// The process home has no override to replace, so the command refuses it.
func TestAIStoresRefuseDottedProcessHome(t *testing.T) {
	home, _ := storedDecisionFixture(t)
	path, lexical := dottedHome(t, home)
	t.Setenv("DOTFILES_HOME", "")
	t.Setenv("HOME", path)
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"ai", "eval", "decisions", "list"},
		{"ai", "models", "profiles", "list"},
		{"ai", "gateway", "promotions"},
	} {
		_, _, err := runDotForTest(args...)
		if err == nil || !strings.Contains(err.Error(), "Set HOME to "+resolved) {
			t.Errorf("%v: %v", args, err)
		}
	}
	onlyTheLink(t, lexical)
	t.Setenv("HOME", home+"/sub/..")
	if out, _, err := runDotForTest("ai", "eval", "decisions", "list"); err != nil || !strings.Contains(out, "coding-v1") {
		t.Errorf("a home that is the same either way: %v\n%s", err, out)
	}
}

// A journal holds client paths as the home was spelled, so a spelling that
// names the same directory after cleaning must not change.
func TestHomeKeepsAnEquivalentSpelling(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{Use: "ai"}
	cmd.Flags().String("home", "", "")
	want := alias + "/sub/.."
	if err := cmd.Flags().Set("home", want); err != nil {
		t.Fatal(err)
	}
	if err := resolveAIStoreHome(cmd, nil); err != nil || homeFromCmd(cmd) != want {
		t.Errorf("home = %q, want %q: %v", homeFromCmd(cmd), want, err)
	}
}

func TestRollbackRefusesRelativeHomeBeforeTheLock(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	out, _, err := runDotForTest("--home", ".", "ai", "gateway", "rollback", "id", "--confirm", "--json")
	if err == nil || !strings.Contains(err.Error(), "absolute path") || !strings.Contains(out, `"refused"`) {
		t.Errorf("%v\n%s", err, out)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("a refused rollback wrote %v %v", entries, err)
	}
}

func TestAIStoresRefuseEmptyHome(t *testing.T) {
	home, file := storedDecisionFixture(t)
	t.Setenv("DOTFILES_HOME", home)
	before := treeOf(t, home)
	for _, args := range [][]string{
		{"ai", "eval", "decisions", "export"},
		{"ai", "eval", "decisions", "import", file},
		{"ai", "eval", "select", file},
		{"ai", "eval", "show"},
		{"ai", "models", "profiles", "list"},
		{"ai", "models", "recommend", "--task", "coding"},
		{"ai", "gateway", "promotions"},
		{"ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run"},
		{"ai", "gateway", "rollback", "id", "--dry-run"},
	} {
		_, _, err := runDotForTest(append([]string{"--home="}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "--home is empty") || !strings.Contains(err.Error(), "unset DOTFILES_HOME") || ErrorExitCode(err) != 2 {
			t.Errorf("%v: %v", args, err)
		}
	}
	if !reflect.DeepEqual(before, treeOf(t, home)) {
		t.Error("a refused command changed the home")
	}
	if out, _, err := runDotForTest("ai", "eval", "decisions", "list"); err != nil || !strings.Contains(out, "coding-v1") {
		t.Errorf("an omitted --home must still use DOTFILES_HOME: %v\n%s", err, out)
	}
}

func TestAIStoresAndMissingHome(t *testing.T) {
	root := t.TempDir()
	fresh := filepath.Join(root, "fresh")
	if out, _, err := runDotForTest("--home", fresh, "ai", "eval", "decisions", "list"); err != nil {
		t.Errorf("a home that does not exist yet: %v\n%s", err, out)
	}
	dotted := root + "/absent/../fresh"
	_, _, err := runDotForTest("--home", dotted, "ai", "eval", "decisions", "list")
	if err == nil || !strings.Contains(err.Error(), "cannot use home") || !strings.Contains(err.Error(), "--home") {
		t.Errorf("a home that cannot be resolved: %v", err)
	}
	_, _, err = runDotForTest("--home", "a/../b", "ai", "models", "profiles", "list")
	if err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Errorf("a relative home: %v", err)
	}
}

func TestExportRefusesTheLiveStorePath(t *testing.T) {
	home, _ := decisionFixture(t) // Profiles, but no decision yet.
	state := filepath.Join(home, aiStateSubdir)
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(state, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	subLink := filepath.Join(t.TempDir(), "sub")
	if err := os.Symlink(sub, subLink); err != nil {
		t.Fatal(err)
	}
	decisions := []string{"ai", "eval", "decisions", "export"}
	profiles := []string{"ai", "models", "profiles", "export"}
	runs := []string{"ai", "eval", "export"}
	accepted := filepath.Join(state, "eval", "accepted")
	if err := os.MkdirAll(accepted, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(command []string, output string, flags ...string) error {
		args := append([]string{"--home", home}, command...)
		_, _, err := runDotForTest(append(append(args, "--output", output), flags...)...)
		return err
	}
	for _, output := range []string{
		filepath.Join(state, "decisions.json"),
		filepath.Join(state, "Decisions.JSON"),
		filepath.Join(link, "decisions.json"),
		subLink + "/../decisions.json",
		filepath.Join(accepted, "copy.json"),
	} {
		for _, command := range [][]string{decisions, profiles, runs} {
			for _, flags := range [][]string{{"--dry-run"}, nil} {
				err := run(command, output, flags...)
				if err == nil || !strings.Contains(err.Error(), "live store") || !strings.Contains(err.Error(), "--output") {
					t.Errorf("%v %s %v: %v", command[1:3], output, flags, err)
				}
			}
		}
	}
	t.Chdir(state)
	if err := run(decisions, "decisions.json"); err == nil || !strings.Contains(err.Error(), "live store") {
		t.Errorf("relative output: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(state, "decisions.json")); !os.IsNotExist(err) {
		t.Fatal("an export became the live store")
	}
	// Other names there and the same name elsewhere are ordinary exports.
	for _, output := range []string{"decisions-copy.json", filepath.Join(t.TempDir(), "decisions.json"), filepath.Join(t.TempDir(), "model-profiles.json")} {
		if err := run(decisions, output); err != nil {
			t.Errorf("%s: %v", output, err)
		}
	}
	if err := run(runs, filepath.Join(t.TempDir(), "absent", "runs.json"), "--dry-run"); err == nil || !strings.Contains(err.Error(), "parent directory") {
		t.Errorf("a preview with a missing parent: %v", err)
	}
	// A home without a state directory has no live store to protect.
	home = t.TempDir()
	if err := run(decisions, filepath.Join(t.TempDir(), "decisions.json")); err != nil {
		t.Errorf("fresh home: %v", err)
	}
}

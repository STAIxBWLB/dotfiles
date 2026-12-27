package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/syncer"
)

// rsync reads ; as a comment only in a file it loads itself.
func TestFilterPatternCount_SemicolonComment(t *testing.T) {
	content := "; note\n# note\n*.md\n"
	for kind, want := range map[string]int{"ignore": 1, "Exclude": 1, "allow": 2, "include": 2} {
		if got := filterPatternCount(kind, content); got != want {
			t.Errorf("filterPatternCount(%q) = %d, want %d", kind, got, want)
		}
	}
}

// The kind selects the file and the secret acknowledgement alike.
func TestSyncFiltersSet_PaddedAllowNeedsAcknowledgement(t *testing.T) {
	goldenSyncFixture(t)
	_, _, err := runGoldenSurface(goldenCase{args: []string{"sync", "filters", "set", " Allow "}, stdin: "id_rsa\n"})
	if err == nil || !strings.Contains(err.Error(), "--ack-secret-exposure") {
		t.Errorf("err = %v, want the acknowledgement refusal", err)
	}
	for _, args := range [][]string{{"get", " Allow ", "--json"}, {"set", " Allow ", "--json", "--ack-secret-exposure"}} {
		out, _, err := runGoldenSurface(goldenCase{args: append([]string{"sync", "filters"}, args...), stdin: "id_rsa\n"})
		if err != nil || !strings.Contains(out, `"kind": "allow"`) {
			t.Errorf("%v = %q, %v; want kind allow", args, out, err)
		}
	}
}

// A refused rule is reported as an error before a missing rsync is, since
// installing rsync does not help with it. A paused sync says only that.
func TestSyncCommands_RefuseABadRuleBeforeMissingRsync(t *testing.T) {
	_, root := goldenSyncFixture(t)
	t.Setenv("PATH", t.TempDir())
	store := filepath.Join(root, ".dotfiles", "sync", "config.yaml")
	body, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	// This machine owns the profile, so a push gets past its owner guard.
	config := strings.Replace(string(body), goldenMachineOwner, syncer.PreferredMachineName(), 1)
	writeCLITestFile(t, store, config)
	writeCLITestFile(t, filepath.Join(root, ".dotfiles", "sync", "ignore.txt"), "!\n")
	commands := [][]string{{"sync", "push"}, {"sync", "pull"}, {"sync", "intake"}, {"sync", "fetch", "a.md"}}
	for _, args := range commands {
		out, _, err := runGoldenSurface(goldenCase{args: args})
		if err == nil || !strings.Contains(err.Error(), `filter rule "!"`) || strings.Contains(out+err.Error(), "brew install") {
			t.Errorf("%v = %q, %v; want the refused rule alone", args, out, err)
		}
	}

	writeCLITestFile(t, store, config+"paused: true\n")
	for _, args := range commands {
		out, _, err := runGoldenSurface(goldenCase{args: args})
		if err != nil || !strings.Contains(out, "sync is paused") {
			t.Errorf("paused %v = %q, %v; want the pause alone", args, out, err)
		}
	}
}

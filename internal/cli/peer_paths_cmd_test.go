package cli

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/syncer"
)

func TestPeerSyncWithAPathRefusesRegularSyncFlags(t *testing.T) {
	_, root := goldenPeerPlanFixture(t)
	for _, flag := range []string{"--json", "--skip-home", "--approve-deletes=0123456789abcdef", "--approve-deletes="} {
		_, _, err := runDotForTest("--home", filepath.Dir(root), "peer", "sync", "lab", flag)
		if err == nil || !strings.Contains(err.Error(), "without a path") {
			t.Errorf("%s: err = %v", flag, err)
		}
	}
	_, _, err := runDotForTest("--home", filepath.Dir(root), "peer", "sync", "lab", "--push-only", "--pull-only")
	if err == nil || !strings.Contains(err.Error(), "pass one of them") {
		t.Errorf("both directions: err = %v", err)
	}
}

func TestPeerSyncRefusesBothDirectionFlags(t *testing.T) {
	// A regression in the scheduled case must not redirect the test process.
	prev := redirectStdio
	redirectStdio = func(*os.File) error { return nil }
	t.Cleanup(func() { redirectStdio = prev })

	for _, tc := range []struct {
		name      string
		extra     []string
		scheduled string
	}{
		{name: "regular"},
		{name: "preview", extra: []string{"--dry-run"}},
		{name: "scheduled", scheduled: "1"},
		{name: "named", extra: []string{"lab"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := goldenPeerPlanFixture(t)
			t.Setenv(scheduledRunEnv, tc.scheduled)
			// Bootstrap would populate the fresh store even for a refused run.
			before := treeOf(t, home)
			args := []string{"--home", home, "peer", "sync", "--push-only", "--pull-only"}
			_, _, err := runDotForTest(append(args, tc.extra...)...)
			const want = "--push-only and --pull-only together copy nothing; pass one of them, or neither to copy both ways"
			if err == nil || err.Error() != want {
				t.Errorf("got %v, want %q", err, want)
			}
			if !maps.Equal(before, treeOf(t, home)) {
				t.Error("refused sync changed files in the test home")
			}
		})
	}
}

// The regular sync exits 0 when the peer is away. A named copy that did not
// happen is an error, and it leaves no history and no alert.
func TestPeerSyncWithAPathFailsWhenThePeerIsAway(t *testing.T) {
	_, root := goldenPeerPlanFixture(t)
	store := filepath.Join(root, ".dotfiles", "peer")
	writeCLITestFile(t, filepath.Join(store, "exclude.txt"), "node_modules/\n")
	writeCLITestFile(t, filepath.Join(store, "ignore.txt"), "/lab/\n")
	writeCLITestFile(t, filepath.Join(root, "lab", "a.txt"), "a")
	if _, _, err := runDotForTest("peer", "sync", "lab", "--dry-run"); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
		t.Fatalf("dry run: err = %v", err)
	}
	// The first command on a new store creates its missing files.
	if _, _, err := runDotForTest("peer", "sync", "lab"); err == nil {
		t.Fatal("a missing peer is not an error")
	}
	before := treeOf(t, root)
	if _, _, err := runDotForTest("peer", "sync", "lab"); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
		t.Fatalf("err = %v", err)
	}
	after := treeOf(t, root)
	for path, body := range after {
		if before[path] != body && !strings.HasSuffix(path, ".lock") {
			t.Errorf("%s changed: %q", path, body)
		}
	}
	if _, _, err := runDotForTest("peer", "sync"); err != nil {
		t.Errorf("the regular sync: %v", err)
	}
}

func TestPeerPathsCountNamesEmptyFolders(t *testing.T) {
	for want, names := range map[string][]string{
		"0 file(s)":                       nil,
		"2 file(s)":                       {"lab/a", "lab/b"},
		"1 file(s) and 2 empty folder(s)": {"lab/a", "lab/b/", "lab/c/"},
	} {
		if got := peerPathsCount(names); got != want {
			t.Errorf("%v: got %q, want %q", names, got, want)
		}
	}
}

func TestPeerPathsLinesKeepANameOnOneLine(t *testing.T) {
	got := peerPathsLines([]string{"lab/a b", "lab/c\nd/", `lab/c\nd/`, "lab/e\r/"})
	if want := []string{"  lab/a b", `  lab/c\nd/`, `  lab/c\\nd/`, `  lab/e\r/`}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A terminal narrower than a name must not make two names look the same.
func TestPeerPathsListKeepsANameWholeInANarrowTerminal(t *testing.T) {
	t.Setenv("COLUMNS", "40")
	names := []string{"run/experiments/2026-12-28/model  outputs/", "run/experiments/2026-12-28/model outputs/"}
	var out bytes.Buffer
	printPeerPaths(&Printer{Out: &out, Err: &out}, &syncer.PeerPathsResult{Pulled: names}, true, true, false)
	for _, name := range names {
		if !strings.Contains(out.String(), "\n  "+name+"\n") {
			t.Errorf("%q is not on a line of its own:\n%s", name, out.String())
		}
	}
}

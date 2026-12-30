package cli

import (
	"encoding/json"
	"github.com/STAIxBWLB/dotfiles/internal/syncer"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPeerStatusRefusesWorkspaceRootLink(t *testing.T) {
	home, real := goldenSyncFixture(t)
	root := filepath.Join(home, "alias")
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"),
		"modules:\n  gdrive_sync:\n    local_path: "+root+"\n")
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{"", "1"} {
		t.Setenv(syncer.PeerStatusUnscannedEnv, request)
		out, _, err := runDotForTest("peer", "status", "--json")
		if err == nil || out != "" {
			t.Fatalf("status returned %q, error %v", out, err)
		}
		for _, want := range []string{root, real, "symbolic link", "modules.gdrive_sync.local_path"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("missing %q in %v", want, err)
			}
		}
		if request != "" && ErrorExitCode(err) != 78 {
			t.Errorf("status exit code %d, want 78 for the remote diff", ErrorExitCode(err))
		}
	}
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"),
		"modules:\n  gdrive_sync:\n    local_path: "+real+"\n")
	if _, _, err := runDotForTest("peer", "status", "--json"); err != nil {
		t.Fatalf("after setting the real root: %v", err)
	}
}

// `dot peer status --json` carries the optional worktrees field the remote
// side's sticky union is built from (schemaVersion stays 1; the GUARD-04
// golden pins the field-absent shape for an empty workspace).
func TestPeerStatusJSONIncludesWorktrees(t *testing.T) {
	_, root := goldenSyncFixture(t)

	// A linked-worktree shape: .git FILE -> gitdir with commondir. Detection
	// is filesystem-only, so the sandboxed empty PATH does not matter.
	gitdir := filepath.Join(root, "main", ".git", "worktrees", "wt-x")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(root, "dev", "wt-x")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, errOut, err := runDotForTest("peer", "status", "--json")
	if err != nil {
		t.Fatalf("peer status --json: %v\nstderr=%s", err, errOut)
	}
	var doc struct {
		SchemaVersion int      `json:"schemaVersion"`
		Worktrees     []string `json:"worktrees"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("status document does not parse: %v\n%s", err, out)
	}
	if doc.SchemaVersion != 1 {
		t.Fatalf("schemaVersion = %d, want 1", doc.SchemaVersion)
	}
	if !slices.Equal(doc.Worktrees, []string{"dev/wt-x"}) {
		t.Fatalf("worktrees = %v, want [dev/wt-x]", doc.Worktrees)
	}
}

// The status document feeds the coordinator's sticky union: a directory the
// scan cannot read is reported, never silently left out, so the coordinator
// can refuse it unless its own filters exclude it (#268; the #135 husk class).
func TestPeerStatusJSONReportsUnreadableDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 directory")
	}
	_, root := goldenSyncFixture(t)
	locked := filepath.Join(root, "dev", "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	// A caller that does not ask for the field (an older coordinator) would
	// read the list as complete, so it still gets the fail-closed error.
	if _, _, err := runDotForTest("peer", "status", "--json"); err == nil || !strings.Contains(err.Error(), "worktree detection") {
		t.Fatalf("err = %v, want a fail-closed detection error without %s", err, syncer.PeerStatusUnscannedEnv)
	}
	t.Setenv(syncer.PeerStatusUnscannedEnv, "1")
	out, errOut, err := runDotForTest("peer", "status", "--json")
	if err != nil {
		t.Fatalf("peer status --json: %v\nstderr=%s", err, errOut)
	}
	var doc struct {
		Unscanned []string `json:"unscannedWorktreeDirs"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("status document does not parse: %v\n%s", err, out)
	}
	if !slices.Equal(doc.Unscanned, []string{"dev/locked"}) {
		t.Fatalf("unscannedWorktreeDirs = %v, want [dev/locked]", doc.Unscanned)
	}
}

func TestPeerStatusJSONWorktreeBelowFailedCheck(t *testing.T) {
	_, root := goldenSyncFixture(t)
	const wt = "dev/proj/trial"
	gitdir := t.TempDir()
	writeCLITestFile(t, filepath.Join(gitdir, "commondir"), "..\n")
	writeCLITestFile(t, filepath.Join(root, wt, ".git"), "gitdir: "+gitdir+"\n")
	writeCLITestFile(t, filepath.Join(root, wt, "a.txt"), "a")
	if err := os.Symlink(".git", filepath.Join(root, "dev/proj/.git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv(syncer.PeerStatusUnscannedEnv, "1")
	for _, request := range []string{"", `["dev/proj/trial"]`, `["dev/proj/trial/a.txt"]`} {
		t.Setenv(syncer.PeerStatusNamedEnv, request)
		out, _, err := runDotForTest("peer", "status", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Worktrees, UnscannedWorktreeDirs, NamedPathWorktrees []string
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		var want []string
		if request != "" {
			want = []string{wt}
		}
		if len(doc.Worktrees) != 0 || !slices.Equal(doc.UnscannedWorktreeDirs, []string{"dev/proj"}) || !slices.Equal(doc.NamedPathWorktrees, want) {
			t.Errorf("request %q: got %+v, want only dev/proj unscanned and named roots %q", request, doc, want)
		}
	}
}

// The refusal of the coordinating Mac sends a person to this command on the
// other Mac, so run on its own it names each file that kept a folder from the
// scan and the fix (#860). Asked for the list, it reports those folders
// whatever the cause: the rules of the Mac that asked decide, not this one's.
func TestPeerStatusJSONNamesWhatKeptAFolderFromTheScan(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file")
	}
	_, root := goldenSyncFixture(t)
	gitdir := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"loop", "wt"} {
		if err := os.MkdirAll(filepath.Join(root, "dev", dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A .git that links to itself fails the lookup, and not for permissions.
	loop := filepath.Join("dev", "loop", ".git")
	if err := os.Symlink(".git", filepath.Join(root, loop)); err != nil {
		t.Skipf("no link to test with: %v", err)
	}
	link := filepath.Join("dev", "wt", ".git")
	if err := os.WriteFile(filepath.Join(root, link), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, link), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, link), 0o644) })

	_, _, err := runDotForTest("peer", "status", "--json")
	if err == nil {
		t.Fatalf("an incomplete worktree list was reported without %s", syncer.PeerStatusUnscannedEnv)
	}
	for _, want := range []string{"worktree detection", link, "(chmod u+r)", loop} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}

	t.Setenv(syncer.PeerStatusUnscannedEnv, "1")
	out, errOut, err := runDotForTest("peer", "status", "--json")
	if err != nil {
		t.Fatalf("peer status --json: %v\nstderr=%s", err, errOut)
	}
	var doc struct {
		Unscanned []string `json:"unscannedWorktreeDirs"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("status document does not parse: %v\n%s", err, out)
	}
	if !slices.Equal(doc.Unscanned, []string{"dev/loop", "dev/wt"}) {
		t.Fatalf("unscannedWorktreeDirs = %v, want [dev/loop dev/wt]", doc.Unscanned)
	}
}

// The worktree count is for a person. A scan that failed does not leave the
// line out as if there were no worktrees: it prints the file it could not read
// and the fix. That scan follows no rule, so it names no rule file (#860).
func TestPeerStatusSaysWhyTheWorktreeCountIsMissing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file")
	}
	_, root := goldenSyncFixture(t)
	t.Setenv("COLUMNS", "") // a width wraps the line that is searched below
	link := filepath.Join(root, "dev", "wt", ".git")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("gitdir: "+t.TempDir()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(link, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(link, 0o644) })

	out, errOut, err := runDotForTest("peer", "status")
	if err != nil {
		t.Fatalf("peer status: %v\nstderr=%s", err, errOut)
	}
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "Linked worktrees") {
			line = l
		}
	}
	for _, want := range []string{link, "(chmod u+r)"} {
		if !strings.Contains(line, want) {
			t.Errorf("worktree line %q does not name %q; output:\n%s", line, want, out)
		}
	}
	if strings.Contains(line, "ignore.txt") {
		t.Errorf("worktree line %q points at a rule file the count does not read", line)
	}
}

// The Git folder a .git file names may be closed, and Git gives that folder a
// name of its own. Both forms of dot peer status then name the checkout whose
// check failed, not only the path outside the workspace (#860).
func TestPeerStatusNamesTheCheckoutWhoseGitFolderIsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 folder")
	}
	_, root := goldenSyncFixture(t)
	t.Setenv("COLUMNS", "") // a width wraps the line that is searched below
	wt := filepath.Join(root, "dev", "wt")
	gitdir := filepath.Join(t.TempDir(), "main", ".git", "worktrees", "topic2")
	for _, dir := range []string{wt, gitdir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gitdir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitdir, 0o755) })
	wants := []string{wt, filepath.Join(gitdir, "commondir"), "permission denied", "(chmod u+rx)"}

	out, errOut, err := runDotForTest("peer", "status")
	if err != nil {
		t.Fatalf("peer status: %v\nstderr=%s", err, errOut)
	}
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "Linked worktrees") {
			line = l
		}
	}
	for _, want := range wants {
		if !strings.Contains(line, want) {
			t.Errorf("worktree line %q does not name %q; output:\n%s", line, want, out)
		}
	}

	_, _, err = runDotForTest("peer", "status", "--json")
	if err == nil {
		t.Fatalf("an incomplete worktree list was reported without %s", syncer.PeerStatusUnscannedEnv)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestPeerStatusJSONIncludesResolvedHomeExclusion(t *testing.T) {
	home, _ := goldenSyncFixture(t)
	const excluded = "dotfiles/claude/skills/synced"
	if err := os.MkdirAll(filepath.Join(home, excluded), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dotfiles/claude", filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runDotForTest("peer", "status", "--json")
	if err != nil {
		t.Fatalf("peer status --json: %v\n%s", err, stderr)
	}
	var status struct {
		SkippedHomePaths     []string `json:"skippedHomePaths"`
		HomeSelectionsNeeded bool     `json:"homeSelectionsNeeded"`
	}
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatal(err)
	}
	if !status.HomeSelectionsNeeded || !slices.Equal(status.SkippedHomePaths, []string{excluded}) {
		t.Fatalf("status exclusions = %+v, want [%s] and a selection check", status, excluded)
	}
}

func TestPeerStatusRequestsAsuiteSelectionCheck(t *testing.T) {
	home, _ := goldenSyncFixture(t)
	if err := os.MkdirAll(filepath.Join(home, ".agenthub"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runDotForTest("peer", "status", "--json")
	if err != nil {
		t.Fatalf("peer status --json: %v\nstderr=%s", err, stderr)
	}
	var status struct {
		HomeSelectionsNeeded bool `json:"homeSelectionsNeeded"`
	}
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatal(err)
	}
	if !status.HomeSelectionsNeeded {
		t.Fatal("peer status did not request the covering .agenthub selection check")
	}
}

func TestPeerStatusChecksSelectionsForOutsideHomeExclusion(t *testing.T) {
	home, _ := goldenSyncFixture(t)
	external := t.TempDir()
	if err := os.MkdirAll(filepath.Join(external, "skills", "synced"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{".claude", "alias"} {
		if err := os.Symlink(external, filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	out, stderr, err := runDotForTest("peer", "status", "--json")
	if err != nil {
		t.Fatalf("peer status --json: %v\nstderr=%s", err, stderr)
	}
	var status struct {
		SkippedHomePaths     []string `json:"skippedHomePaths"`
		HomeSelectionsNeeded bool     `json:"homeSelectionsNeeded"`
	}
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatal(err)
	}
	if !status.HomeSelectionsNeeded || len(status.SkippedHomePaths) != 0 {
		t.Fatalf("unexpected status exclusions: %+v", status)
	}
	t.Setenv(syncer.PeerStatusHomeSelectionsEnv, `["alias/skills/","other"]`)
	out, stderr, err = runDotForTest("peer", "status", "--json")
	if err != nil {
		t.Fatalf("peer selection check: %v\nstderr=%s", err, stderr)
	}
	var aliases []string
	if err := json.Unmarshal([]byte(out), &aliases); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(aliases, []string{"alias/skills/synced"}) {
		t.Fatalf("peer selection aliases = %v", aliases)
	}
}

func TestPeerStatusReportsAsuiteHostPathOptIn(t *testing.T) {
	_, root := goldenSyncFixture(t)
	list := filepath.Join(root, ".dotfiles", "peer", "home-paths.txt")
	if err := os.MkdirAll(filepath.Dir(list), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(list, []byte(".agenthub/suite/secrets/token.age\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runDotForTest("peer", "status")
	if err != nil {
		t.Fatalf("peer status: %v\nstderr=%s", err, stderr)
	}
	for _, want := range []string{
		"Sensitive overrides",
		".agenthub/suite/secrets/token.age re-includes .agenthub/suite/secrets",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("peer status missing %q:\n%s", want, out)
		}
	}
}

// A coordinator that names folders gets the worktrees below them, also below the
// folders that the status scan does not enter. Without the request, and for a
// dot that does not know it, the first field is missing; with it, that field is
// a list even when none of the names is a folder here (#855).
func TestPeerStatusJSONAnswersTheNamedFolderScan(t *testing.T) {
	const request = "DOT_PEER_STATUS_NAMED"
	_, root := goldenSyncFixture(t)
	worktree := func(rel string) {
		t.Helper()
		gitdir := filepath.Join(root, "main", ".git", "worktrees", filepath.Base(rel))
		for _, dir := range []string{gitdir, filepath.Join(root, rel)} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for path, body := range map[string]string{filepath.Join(gitdir, "commondir"): "..\n", filepath.Join(root, rel, ".git"): "gitdir: " + gitdir + "\n"} {
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	worktree("run/.worktrees/topic")
	worktree("run/.worktrees/topic/tmp/inner")
	worktree("run/.cache/odd\nname")
	worktree("beside/.worktrees/other")
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	ask := func(names string) map[string]json.RawMessage {
		t.Helper()
		t.Setenv(request, names)
		out, errOut, err := runDotForTest("peer", "status", "--json")
		if err != nil {
			t.Fatalf("peer status --json for %s: %v\nstderr=%s", names, err, errOut)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	list := func(raw json.RawMessage) (got []string) {
		t.Helper()
		if raw != nil {
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
		}
		return got
	}

	doc := ask(`["run","run/.worktrees/topic","file.txt","gone"]`)
	if got, want := list(doc["namedFoldersScanned"]), []string{"run", "run/.worktrees/topic"}; !slices.Equal(got, want) {
		t.Errorf("scanned %q, want %q", got, want)
	}
	if got, want := list(doc["namedFolderWorktrees"]), []string{"run/.cache/odd\nname", "run/.worktrees/topic", "run/.worktrees/topic/tmp/inner"}; !slices.Equal(got, want) {
		t.Errorf("worktrees %q, want %q", got, want)
	}
	if string(doc["schemaVersion"]) != "1" {
		t.Errorf("schemaVersion = %s, want 1", doc["schemaVersion"])
	}
	if doc := ask(`["file.txt","gone"]`); string(doc["namedFoldersScanned"]) != "[]" {
		t.Errorf("no name is a folder here: scanned = %s, want an empty list", doc["namedFoldersScanned"])
	}
	if string(doc["namedSpellingWorktrees"]) != "[]" {
		t.Errorf("exact paths require an explicit empty spelling result: %s", doc["namedSpellingWorktrees"])
	}
	if doc := ask(""); doc["namedFoldersScanned"] != nil || doc["namedSpellingWorktrees"] != nil {
		t.Errorf("without the request: scanned = %s, want no field", doc["namedFoldersScanned"])
	}
	doc = ask(`["RUN/.worktrees/topic/file","run/.worktrees/TOPIC"]`)
	if got, want := list(doc["namedSpellingWorktrees"]), []string{"run/.worktrees/topic"}; !slices.Equal(got, want) {
		t.Errorf("worktree in another spelling %q, want %q", got, want)
	}
	if err := os.Symlink("run", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	doc = ask(`["alias/.worktrees","ALIAS/.worktrees/topic"]`)
	for _, field := range []string{"namedFoldersScanned", "namedFolderWorktrees", "namedSpellingWorktrees"} {
		if got := list(doc[field]); len(got) != 0 {
			t.Errorf("followed a link in %s: %q", field, got)
		}
	}
	for _, bad := range []string{`{"run":1}`, `null`, `["../beside"]`, `["/etc"]`, `[""]`, "[\"a\xff\"]"} {
		t.Setenv(request, bad)
		if _, _, err := runDotForTest("peer", "status", "--json"); err == nil || !strings.Contains(err.Error(), "update dot on both") {
			t.Errorf("request %q: %v, want a refusal with the next step", bad, err)
		}
	}

	if os.Geteuid() == 0 {
		return // root reads a mode-000 directory
	}
	closed := filepath.Join(root, "run", "closed")
	if err := os.MkdirAll(closed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
	t.Setenv(syncer.PeerStatusUnscannedEnv, "1")
	doc = ask(`["run","run/closed"]`)
	if got, want := list(doc["namedFolderUnscannedDirs"]), []string{"run/closed"}; !slices.Equal(got, want) {
		t.Errorf("not read %q, want %q", got, want)
	}
	doc = ask(`["run/CLOSED/topic"]`)
	if got, want := list(doc["namedFolderUnscannedDirs"]), []string{"run/closed"}; !slices.Equal(got, want) {
		t.Errorf("unreadable alternate parent %q, want %q", got, want)
	}
}

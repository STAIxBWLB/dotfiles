package syncer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// makeFakeWorktree plants a linked-worktree shape without running git: a
// .git FILE pointing at a gitdir, with or without a commondir file. A real
// linked worktree's gitdir carries commondir; a submodule's does not.
func makeFakeGitdir(t *testing.T, dir, gitdir string, commondir bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if commondir {
		if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("..\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceRootLinkScans(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "workspace")
	peerWorktree(t, root, "dev/wt")
	link := filepath.Join(parent, "alias")
	if err := os.Symlink("workspace", link); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	_, err := DetectLinkedWorktrees(link)
	wantWords(t, "plain scan", err, link, root, "modules.gdrive_sync.local_path")
	_, _, err = DetectPeerWorktrees(cfg, link+"/", true)
	wantWords(t, "peer status", err, link, root, "modules.gdrive_sync.local_path")
	_, err = DetectNamedPeerWorktrees(link, `["dev"]`)
	wantWords(t, "named status", err, link, root, "modules.gdrive_sync.local_path")

	// A link above the workspace still works, and a link inside is skipped.
	above := filepath.Join(t.TempDir(), "above")
	if err := os.Symlink(parent, above); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dev", filepath.Join(root, "inside")); err != nil {
		t.Fatal(err)
	}
	found, unread, err := DetectPeerWorktrees(cfg, filepath.Join(above, "workspace"), true)
	if err != nil || len(unread) != 0 || !slices.Equal(found, []string{"dev/wt"}) {
		t.Errorf("worktrees %q, unread %q, error %v", found, unread, err)
	}
}

func TestIsLinkedWorktreeDir(t *testing.T) {
	root := t.TempDir()
	linked := func(dir string) bool {
		t.Helper()
		is, err := isLinkedWorktreeDir(dir)
		if err != nil {
			t.Fatalf("isLinkedWorktreeDir(%s): %v", dir, err)
		}
		return is
	}

	worktree := filepath.Join(root, "wt")
	makeFakeGitdir(t, worktree, filepath.Join(root, "main", ".git", "worktrees", "wt"), true)
	if !linked(worktree) {
		t.Error("gitdir with commondir not detected as a linked worktree")
	}

	submodule := filepath.Join(root, "sub")
	makeFakeGitdir(t, submodule, filepath.Join(root, "main", ".git", "modules", "sub"), false)
	if linked(submodule) {
		t.Error("submodule gitdir (no commondir) misdetected as a linked worktree")
	}

	plain := filepath.Join(root, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if linked(plain) {
		t.Error("plain directory misdetected as a linked worktree")
	}

	realRepo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(realRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if linked(realRepo) {
		t.Error("directory .git misdetected as a linked worktree")
	}

	// A gitdir that is gone, or a path through a file, holds no commondir.
	gone := filepath.Join(root, "gone")
	makeFakeGitdir(t, gone, filepath.Join(root, "main", ".git", "worktrees", "gone"), true)
	if err := os.WriteFile(filepath.Join(gone, ".git"), []byte("gitdir: "+filepath.Join(worktree, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if linked(gone) {
		t.Error("a gitdir path that runs through a file counts as a linked worktree")
	}
}

// Detection is by content at any depth, including a worktree of a submodule;
// submodules themselves keep syncing.
func TestDetectLinkedWorktrees(t *testing.T) {
	root := t.TempDir()
	makeFakeGitdir(t, filepath.Join(root, "dev", "repo-wt-1"), filepath.Join(root, "main", ".git", "worktrees", "repo-wt-1"), true)
	makeFakeGitdir(t, filepath.Join(root, "sub", ".worktrees", "y"), filepath.Join(root, "main", ".git", "modules", "sub", "worktrees", "y"), true)
	makeFakeGitdir(t, filepath.Join(root, "sub"), filepath.Join(root, "main", ".git", "modules", "sub"), false)
	// Content inside a detected worktree must not produce entries of its own.
	if err := os.WriteFile(filepath.Join(root, "dev", "repo-wt-1", "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := DetectLinkedWorktrees(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dev/repo-wt-1", "sub/.worktrees/y"}
	if !slices.Equal(got, want) {
		t.Fatalf("DetectLinkedWorktrees = %v, want %v", got, want)
	}
}

// A real git worktree is detected, and a real submodule is not — the
// synthetic fixtures above only model the .git-file shape.
func TestDetectLinkedWorktrees_RealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}

	sub := filepath.Join(root, "subsrc")
	run(root, "init", "-q", "-b", "main", sub)
	if err := os.WriteFile(filepath.Join(sub, "f.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(sub, "add", ".")
	run(sub, "commit", "-qm", "c1")

	ws := filepath.Join(root, "ws")
	run(root, "init", "-q", "-b", "main", ws)
	if err := os.WriteFile(filepath.Join(ws, "keep.txt"), []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(ws, "add", ".")
	run(ws, "commit", "-qm", "root")
	run(ws, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sub")
	run(ws, "worktree", "add", "--detach", filepath.Join(ws, "dev", "ws-wt"), "HEAD")
	run(ws, "worktree", "add", "--detach", filepath.Join(ws, "sub-wt-check"), "HEAD")
	run(filepath.Join(ws, "sub"), "worktree", "add", "--detach", filepath.Join(ws, "sub", ".worktrees", "y"), "HEAD")

	got, err := DetectLinkedWorktrees(ws)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dev/ws-wt", "sub-wt-check", "sub/.worktrees/y"}
	if !slices.Equal(got, want) {
		t.Fatalf("DetectLinkedWorktrees = %v, want %v", got, want)
	}
}

func newPeerWorktreeTestConfig(t *testing.T, workspace string) *Config {
	t.Helper()
	paths := ResolveLocalPathsForProfile(workspace, PeerProfile)
	if err := EnsureLocalLayout(paths); err != nil {
		t.Fatalf("EnsureLocalLayout: %v", err)
	}
	mirror := t.TempDir()
	return &Config{
		Profile:           PeerProfile,
		IncludeSubmodules: true,
		LocalPath:         workspace + "/",
		MirrorPath:        mirror + "/",
		Target:            Target{Kind: TargetSSH, Host: "peer", Path: "/remote/work"},
		ConfigDir:         paths.StoreDir,
		FilterMode:        FilterModeExclude,
		ExcludesFile:      paths.ExcludeFile,
		IgnoreFile:        paths.IgnoreFile,
		MaxDelete:         100,
		Propagation:       DefaultPropagationPolicy(),
		LocalPaths:        paths,
	}
}

func TestMergePeerWorktrees_StickyUnion(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)

	// Stored list: a worktree that no longer exists anywhere.
	if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, []string{"gone/wt"}); err != nil {
		t.Fatal(err)
	}
	// Local detection: a live worktree.
	makeFakeGitdir(t, filepath.Join(workspace, "dev", "local-wt"), filepath.Join(workspace, "main", ".git", "worktrees", "local-wt"), true)

	got, err := MergePeerWorktrees(cfg, []string{"remote/wt", "../evil", ""}, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dev/local-wt", "gone/wt", "remote/wt"}
	if !slices.Equal(got, want) {
		t.Fatalf("union = %v, want %v (invalid remote entries dropped)", got, want)
	}

	// The persisted file carries the union.
	stored, err := LoadPeerWorktrees(cfg.LocalPaths.WorktreesFile)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored, want) {
		t.Fatalf("stored = %v, want %v", stored, want)
	}

	// Stickiness: the live worktree disappears, the entry stays.
	if err := os.RemoveAll(filepath.Join(workspace, "dev")); err != nil {
		t.Fatal(err)
	}
	got, err = MergePeerWorktrees(cfg, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("after the worktree vanished, union = %v, want sticky %v", got, want)
	}
}

func TestMergePeerWorktrees_PreviewDoesNotPersist(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	makeFakeGitdir(t, filepath.Join(workspace, "wt"), filepath.Join(workspace, "main", ".git", "worktrees", "wt"), true)

	got, err := MergePeerWorktrees(cfg, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"wt"}) {
		t.Fatalf("union = %v, want [wt]", got)
	}
	if _, err := os.Stat(cfg.LocalPaths.WorktreesFile); !os.IsNotExist(err) {
		t.Fatal("preview wrote the sticky list into the peer store")
	}
}

// The remote document's worktrees field is optional: a peer on a previous
// release sends nothing and the run must tolerate it (schemaVersion stays 1).
func TestParseRemotePeerStatusWorktreesOptional(t *testing.T) {
	cfg := &Config{
		Owner:     "coordinator.local",
		LocalPath: "/Users/test/work/",
		Target:    Target{Kind: TargetSSH, Host: "peer", Path: "/Users/test/work"},
	}
	withField := `{"schemaVersion":1,"kind":"peer","worktrees":["dev/a-wt"],"profile":{"configured":true,"workspacePath":"/Users/test/work","owner":"coordinator","target":{"path":"/Users/test/work"}}}`
	status, err := parseRemotePeerStatus(cfg, withField)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(status.Worktrees, []string{"dev/a-wt"}) {
		t.Fatalf("worktrees = %v", status.Worktrees)
	}
	withoutField := `{"schemaVersion":1,"kind":"peer","profile":{"configured":true,"workspacePath":"/Users/test/work","owner":"coordinator","target":{"path":"/Users/test/work"}}}`
	status, err = parseRemotePeerStatus(cfg, withoutField)
	if err != nil {
		t.Fatal(err)
	}
	if status.Worktrees != nil {
		t.Fatalf("absent worktrees field decoded as %v, want nil", status.Worktrees)
	}
}

// AC3: a linked worktree at any path on either machine, including a worktree
// of a submodule, is excluded from inventory, transfer and baseline on both
// sides; a husk (plain files where a worktree used to be) is covered by the
// sticky union. The Go-side classification and the real-rsync transfer set
// must agree, and creating/removing a worktree plans zero creates/deletes.
func TestPeerWorktrees_RsyncParity(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync not installed")
	}
	workspace := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(workspace, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Payload that must travel: ordinary files and submodule content.
	write("keep.txt", "k")
	write("docs/a.md", "a")
	makeFakeGitdir(t, filepath.Join(workspace, "sub"), filepath.Join(workspace, "main", ".git", "modules", "sub"), false)
	write("sub/code.py", "print(1)")
	// A live linked worktree: detected locally.
	makeFakeGitdir(t, filepath.Join(workspace, "dev", "repo-wt-1"), filepath.Join(workspace, "main", ".git", "worktrees", "repo-wt-1"), true)
	write("dev/repo-wt-1/src/main.go", "package main")
	// A live worktree whose name carries rsync wildcard syntax: detected
	// locally, excluded through the escaped filter pattern.
	makeFakeGitdir(t, filepath.Join(workspace, "dev", "repo-wt-[x]"), filepath.Join(workspace, "main", ".git", "worktrees", "repo-wt-[x]"), true)
	write("dev/repo-wt-[x]/src/lib.go", "package lib")
	// A worktree of a submodule: detected locally.
	makeFakeGitdir(t, filepath.Join(workspace, "sub", ".worktrees", "y"), filepath.Join(workspace, "main", ".git", "modules", "sub", "worktrees", "y"), true)
	write("sub/.worktrees/y/notes.md", "n")
	// A husk: plain files where the remote's worktree stood. No .git file, so
	// only the remote's report (or the sticky list) covers it.
	write("dev/repo-wt-husk/out.bin", "husk")

	cfg := newPeerWorktreeTestConfig(t, workspace)
	detected, err := DetectLinkedWorktrees(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"dev/repo-wt-1", "dev/repo-wt-[x]", "sub/.worktrees/y"}; !slices.Equal(detected, want) {
		t.Fatalf("detected = %v, want %v", detected, want)
	}
	// The husk arrives through the remote side's report.
	effective, err := MergePeerWorktrees(cfg, []string{"dev/repo-wt-husk"}, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg.WorktreeExcludes = effective
	excludedPrefixes := []string{"dev/repo-wt-1/", "dev/repo-wt-[x]/", "dev/repo-wt-husk/", "sub/.worktrees/y/"}

	// rsync side: the transfer set the peer filters produce.
	rf, err := PreparePeerPlanFilters(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Cleanup()
	if rf.WorktreesDyn == "" {
		t.Fatal("peer runtime filters did not materialize the worktree layer")
	}
	dest := t.TempDir()
	args := append([]string{"-r", "--dry-run", "--out-format=%n"}, PeerFilterArgs(cfg, rf)...)
	args = append(args, workspace+"/", dest+"/")
	out, err := exec.Command("rsync", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("rsync: %v\n%s", err, out)
	}
	var rsyncKept []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" || strings.HasSuffix(line, "/") {
			continue
		}
		if line == "main/.git/modules/sub/" || strings.HasPrefix(line, "main/") {
			t.Errorf("detection scaffold leaked into the transfer set: %q", line)
			continue
		}
		rsyncKept = append(rsyncKept, line)
	}

	// Go side: the same classification through newSyncFilter.
	filter, err := newSyncFilter(cfg, strings.TrimRight(cfg.MirrorPath, "/"))
	if err != nil {
		t.Fatal(err)
	}
	var goKept []string
	err = filepath.WalkDir(workspace, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == workspace {
			return err
		}
		rel, _ := filepath.Rel(workspace, path)
		rel = filepath.ToSlash(rel)
		if rel == ".dotfiles" || strings.HasPrefix(rel, ".dotfiles/") || rel == "main" || strings.HasPrefix(rel, "main/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if filter.shouldSkip(path, rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			goKept = append(goKept, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, rel := range append(append([]string{}, rsyncKept...), goKept...) {
		for _, prefix := range excludedPrefixes {
			if strings.HasPrefix(rel+"/", prefix) || rel == strings.TrimSuffix(prefix, "/") {
				t.Errorf("worktree path %q was classified as transferable", rel)
			}
		}
	}
	wantKept := []string{".gitignore", "docs/a.md", "keep.txt", "sub/code.py"}
	slices.Sort(rsyncKept)
	slices.Sort(goKept)
	if !slices.Equal(rsyncKept, wantKept) {
		t.Errorf("rsync kept %v, want %v", rsyncKept, wantKept)
	}
	if !slices.Equal(goKept, wantKept) {
		t.Errorf("Go filter kept %v, want %v", goKept, wantKept)
	}

	// Inventory and plan: worktree paths produce no creates and no deletes,
	// whether the worktree exists (local detection) or is gone (sticky list).
	snapshot, err := InventoryPeer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertPlanQuiet := func(local PeerSnapshot, label string) {
		t.Helper()
		plan, err := PlanPeerReconcile(nil, local, PeerSnapshot{})
		if err != nil {
			t.Fatal(err)
		}
		for _, group := range [][]string{plan.Push, plan.Pull, plan.DeleteLocal, plan.DeleteRemote} {
			for _, rel := range group {
				for _, prefix := range excludedPrefixes {
					if strings.HasPrefix(rel+"/", prefix) {
						t.Errorf("%s: plan carries worktree path %q", label, rel)
					}
				}
			}
		}
	}
	assertPlanQuiet(snapshot, "worktree present")
	for rel := range snapshot {
		for _, prefix := range excludedPrefixes {
			if strings.HasPrefix(rel+"/", prefix) {
				t.Errorf("inventory carries worktree path %q", rel)
			}
		}
	}
	if _, ok := snapshot["sub/code.py"]; !ok {
		t.Error("submodule content missing from the inventory; submodules must keep syncing")
	}

	// Remove the live worktree; the sticky union keeps its path excluded.
	if err := os.RemoveAll(filepath.Join(workspace, "dev", "repo-wt-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := MergePeerWorktrees(cfg, nil, true); err != nil {
		t.Fatal(err)
	}
	snapshot, err = InventoryPeer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertPlanQuiet(snapshot, "worktree removed")
}

// rsync wildcard syntax in a worktree name must reach the filter file as an
// escaped literal pattern; a line separator in the name is rejected outright
// rather than injecting a second filter rule.
func TestMaterializeWorktreesDynFileEscapesMetacharacters(t *testing.T) {
	dir := t.TempDir()
	out, err := MaterializeWorktreesDynFile(dir, []string{"dev/repo-wt-[x]", "dev/wt-*"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	for _, want := range []string{"/dev/repo-wt-\\[x]\n", "/dev/wt-\\*\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("filter file missing escaped pattern %q:\n%s", want, body)
		}
	}
	if _, err := MaterializeWorktreesDynFile(dir, []string{"dev/bad\nname"}); err == nil {
		t.Fatal("a line separator in a worktree name was written as a filter rule")
	}
}

// A local worktree whose path cannot be represented exactly in the
// line-oriented store stops the run loudly; silently dropping it would sync
// the worktree as regular files.
func TestMergePeerWorktreesRejectsUnrepresentableLocalPath(t *testing.T) {
	workspace := t.TempDir()
	gitdir := filepath.Join(workspace, "main", ".git", "worktrees", "bad")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(workspace, "dev", "bad\rname")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := newPeerWorktreeTestConfig(t, workspace)
	if _, err := MergePeerWorktrees(cfg, nil, false); err == nil || !strings.Contains(err.Error(), "cannot be represented") {
		t.Fatalf("err = %v, want the unrepresentable local path to stop the run", err)
	}
}

// A directory removed after the walk listed it - a temp tree torn down while
// the scan runs - counts as gone and does not fail the run (#268 AC1).
func TestDetectLinkedWorktrees_VanishedDirectory(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "tmp", "session-1")
	if err := os.MkdirAll(filepath.Join(gone, "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeFakeGitdir(t, filepath.Join(root, "dev", "wt"), filepath.Join(root, "main", ".git", "worktrees", "wt"), true)
	// The skip hook runs after the walk listed the directory and before it is
	// read: removing it there is the race the scheduled run lost.
	removeOnVisit := func(rel string) bool {
		if rel == "tmp/session-1" {
			if err := os.RemoveAll(gone); err != nil {
				t.Fatal(err)
			}
		}
		return false
	}
	got, err := detectLinkedWorktrees(root, removeOnVisit, "", nil)
	if err != nil {
		t.Fatalf("vanished directory failed the scan: %v", err)
	}
	if !slices.Equal(got, []string{"dev/wt"}) {
		t.Fatalf("got %v, want [dev/wt]", got)
	}
}

func unreadableDir(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 directory")
	}
	if err := os.MkdirAll(filepath.Join(dir, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

// An unreadable directory inside a tree the peer filters exclude is never
// read: neither the editable ignore.txt layer nor the code-owned volatile
// layer can fail the run (#268 AC2).
func TestMergePeerWorktrees_SkipsExcludedUnreadable(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	if err := os.WriteFile(cfg.IgnoreFile, []byte(".agenthub/state/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeFakeGitdir(t, filepath.Join(workspace, "dev", "wt"), filepath.Join(workspace, "main", ".git", "worktrees", "wt"), true)
	unreadableDir(t, filepath.Join(workspace, "dev", "hub", ".agenthub", "state", "benchmarks"))
	unreadableDir(t, filepath.Join(workspace, "scratchpad", "temp", "runtime"))

	got, err := MergePeerWorktrees(cfg, nil, false)
	if err != nil {
		t.Fatalf("excluded unreadable directory failed the scan: %v", err)
	}
	if !slices.Equal(got, []string{"dev/wt"}) {
		t.Fatalf("got %v, want [dev/wt]", got)
	}
}

// An unreadable directory the transfer would include still fails closed, and
// the error names the path and both fixes (#268 AC3).
func TestMergePeerWorktrees_IncludedUnreadableFailsWithFix(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	locked := filepath.Join(workspace, "docs", "locked")
	unreadableDir(t, locked)

	_, err := MergePeerWorktrees(cfg, nil, false)
	if err == nil {
		t.Fatal("an unreadable included directory must fail the scan")
	}
	for _, want := range []string{locked, "chmod u+rx", cfg.IgnoreFile} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// Stored and peer-reported worktree roots are excluded from every transfer,
// so the scan does not read them either (#268).
func TestMergePeerWorktrees_SkipsKnownRootsUnreadable(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, []string{"dev/old-wt"}); err != nil {
		t.Fatal(err)
	}
	unreadableDir(t, filepath.Join(workspace, "dev", "old-wt", "locked"))
	unreadableDir(t, filepath.Join(workspace, "dev", "remote-wt", "locked"))

	got, err := MergePeerWorktrees(cfg, []string{"dev/remote-wt"}, false)
	if err != nil {
		t.Fatalf("a known worktree root was read: %v", err)
	}
	if !slices.Equal(got, []string{"dev/old-wt", "dev/remote-wt"}) {
		t.Fatalf("got %v", got)
	}
}

// The status list the other Mac reports ignores its own ignore.txt: the
// coordinator's filters decide the transfer, so a worktree hidden only by a
// local rule must still be reported (#268). The code-owned volatile layer,
// identical on both sides, is still pruned.
func TestDetectPeerWorktrees_ReportsWorktreesUnderLocalOnlyRules(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	if err := os.WriteFile(cfg.IgnoreFile, []byte("/dev/feature-wt/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeFakeGitdir(t, filepath.Join(workspace, "dev", "feature-wt"), filepath.Join(workspace, "main", ".git", "worktrees", "feature-wt"), true)
	unreadableDir(t, filepath.Join(workspace, "scratchpad", "temp", "runtime"))

	got, unscanned, err := DetectPeerWorktrees(cfg, workspace, true)
	if err != nil || len(unscanned) != 0 {
		t.Fatalf("the code-owned volatile layer was not pruned: %v, unscanned %v", err, unscanned)
	}
	if !slices.Equal(got, []string{"dev/feature-wt"}) {
		t.Fatalf("got %v, want the worktree a local-only rule hides", got)
	}
}

// The tombstone and name-normalization scans of a peer run prune the
// code-owned volatile layer too, so a churning or unreadable scratch tree
// cannot fail the run one step after the worktree scan (#268). An unreadable
// included directory still fails the tombstone scan closed.
func TestPeerRunScansPruneTheVolatileLayer(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	if err := os.MkdirAll(filepath.Join(workspace, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "notes", "a.md"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Propagation.Delete = true
	if err := SaveBaselineManifest(cfg.LocalPaths.BaselineFile, map[string]Fingerprint{"notes/a.md": {Size: 1, Mtime: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if err := markPeerBaselineTarget(cfg); err != nil {
		t.Fatal(err)
	}
	unreadableDir(t, filepath.Join(workspace, "scratchpad", "temp", "runtime"))

	if _, err := ComputeTombstones(cfg); err != nil {
		t.Fatalf("tombstone scan read the volatile layer: %v", err)
	}
	if _, err := PlanWorkspaceNameNormalization(cfg); err != nil {
		t.Fatalf("name normalization read the volatile layer: %v", err)
	}

	unreadableDir(t, filepath.Join(workspace, "docs", "locked"))
	if _, err := ComputeTombstones(cfg); err == nil {
		t.Fatal("an unreadable included directory must fail the tombstone scan")
	}
}

// The other Mac reports a directory it cannot read instead of failing, and
// the coordinator judges it with its own filters (#268): one its filters, or a
// known worktree root, keep out of the transfer is accepted; any other fails
// closed with the path and the fix.
func TestPeerUnscannedDirsAreJudgedByTheCoordinator(t *testing.T) {
	remote := t.TempDir()
	rcfg := newPeerWorktreeTestConfig(t, remote)
	unreadableDir(t, filepath.Join(remote, "dev", "hub", ".agenthub", "state", "benchmarks"))
	found, unscanned, err := DetectPeerWorktrees(rcfg, remote, true)
	if err != nil || len(found) != 0 || !slices.Equal(unscanned, []string{"dev/hub/.agenthub/state/benchmarks"}) {
		t.Fatalf("remote scan = %v, %v, %v; want the unreadable directory reported", found, unscanned, err)
	}

	cfg := newPeerWorktreeTestConfig(t, t.TempDir())
	if err := CheckPeerUnscanned(cfg, unscanned, nil); err == nil || !strings.Contains(err.Error(), "dev/hub/.agenthub/state/benchmarks") || !strings.Contains(err.Error(), cfg.IgnoreFile) {
		t.Fatalf("an included unscanned directory must fail closed with its path and the fix, got %v", err)
	}
	if err := os.WriteFile(cfg.IgnoreFile, []byte(".agenthub/state/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckPeerUnscanned(cfg, unscanned, nil); err != nil {
		t.Fatalf("a directory the coordinator excludes must pass: %v", err)
	}
	if err := CheckPeerUnscanned(newPeerWorktreeTestConfig(t, t.TempDir()), []string{"dev/wt/locked"}, []string{"dev/wt"}); err != nil {
		t.Fatalf("a directory under a known worktree root must pass: %v", err)
	}
}

// The unscanned check runs against the complete union, so a stored worktree
// root the peer cannot read is accepted; it is excluded from every transfer.
func TestMergePeerWorktreesChecked_AcceptsUnscannedStoredRoots(t *testing.T) {
	cfg := newPeerWorktreeTestConfig(t, t.TempDir())
	if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, []string{"dev/wt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := MergePeerWorktreesChecked(cfg, nil, []string{"dev/wt", "dev/wt/inner"}, false); err != nil {
		t.Fatalf("a stored worktree root reported as unscanned was refused: %v", err)
	}
	if _, err := MergePeerWorktreesChecked(cfg, nil, []string{"docs/locked"}, false); err == nil {
		t.Fatal("an included unscanned directory must still fail closed")
	}
}

// A .git that is no regular file is no worktree link, and it is not opened:
// reading a pipe waits for a writer that never comes.
func TestIsLinkedWorktreeDirDoesNotOpenAPipe(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, ".git")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Skipf("no pipe to test with: %v", err)
	}
	done := make(chan bool, 1)
	go func() {
		linked, err := isLinkedWorktreeDir(dir)
		done <- linked || err != nil
	}()
	select {
	case linked := <-done:
		if linked {
			t.Error("a pipe named .git counts as a linked worktree, or fails the check")
		}
	case <-time.After(5 * time.Second):
		// A writer lets the reader go, so that it does not outlive the test.
		if w, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Fatal("isLinkedWorktreeDir waits on a pipe named .git")
	}
}

// unreadableFile takes every permission from a file for the length of a test.
func unreadableFile(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file")
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

// A .git that is a symlink fails for a folder on the way to its target. The
// checkout itself may be open, so the fix names the link and its target (#860).
func TestWorktreeLinkBehindAClosedFolderNamesTheLinkTarget(t *testing.T) {
	wt := filepath.Join(t.TempDir(), "dev", "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	closed := filepath.Join(t.TempDir(), "closed")
	link := filepath.Join(wt, ".git")
	if err := os.Symlink(filepath.Join(closed, "inner", "gitfile"), link); err != nil {
		t.Fatal(err)
	}
	unreadableDir(t, closed)

	_, err := isLinkedWorktreeDir(wt)
	if err == nil {
		t.Fatal("a .git link behind a closed folder was read as a plain folder")
	}
	for _, want := range []string{"cannot read " + link + ":", "link target", "chmod u+rx"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// A worktree whose .git file cannot be read is not a plain folder: the scan
// stops and names the file and the way out, since nothing else would keep its
// working files out of the transfer (#860). A rule, or a stored worktree
// root, that keeps the folder out leaves the file unread.
func TestWorktreeLinkThatCannotBeReadStopsTheScan(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	wt := filepath.Join(workspace, "dev", "wt")
	makeFakeGitdir(t, wt, filepath.Join(t.TempDir(), "wt"), true)
	link := filepath.Join(wt, ".git")
	unreadableFile(t, link)

	got, err := MergePeerWorktrees(cfg, nil, false)
	if err == nil {
		t.Fatalf("a worktree link that cannot be read scanned as a plain folder: %v", got)
	}
	for _, want := range []string{link, "(chmod u+r)", cfg.IgnoreFile} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}

	if got, err := MergePeerWorktrees(cfg, []string{"dev/wt"}, false); err != nil || !slices.Equal(got, []string{"dev/wt"}) {
		t.Errorf("a known worktree root was read: %v, %v", got, err)
	}
	// A new run reads the rules again.
	cfg = newPeerWorktreeTestConfig(t, workspace)
	if err := os.WriteFile(cfg.IgnoreFile, []byte("/dev/wt/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := MergePeerWorktrees(cfg, nil, false); err != nil || len(got) != 0 {
		t.Errorf("a folder the rules leave out was read: %v, %v", got, err)
	}
}

// The Git folder a .git file names may be closed too. Whether it holds a
// commondir file is then unknown, and the scan stops with that path.
func TestWorktreeLinkWhoseGitFolderIsClosedStopsTheScan(t *testing.T) {
	workspace := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, workspace)
	gitdir := filepath.Join(t.TempDir(), "wt")
	makeFakeGitdir(t, filepath.Join(workspace, "dev", "wt"), gitdir, true)
	unreadableFile(t, gitdir)

	got, err := MergePeerWorktrees(cfg, nil, false)
	if err == nil {
		t.Fatalf("a worktree whose Git folder is closed scanned as a plain folder: %v", got)
	}
	for _, want := range []string{filepath.Join(gitdir, "commondir"), "chmod u+rx", cfg.IgnoreFile} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// The other Mac reports such a folder as unscanned and does not judge it; the
// coordinator refuses it with the folder, the command that names the cause on
// the other Mac and its own way out, unless its own rules or a known worktree
// root keep the folder out.
func TestWorktreeLinkThatCannotBeReadIsReportedByTheOtherMac(t *testing.T) {
	remote := t.TempDir()
	rcfg := newPeerWorktreeTestConfig(t, remote)
	makeFakeGitdir(t, filepath.Join(remote, "dev", "wt"), filepath.Join(t.TempDir(), "wt"), true)
	makeFakeGitdir(t, filepath.Join(remote, "dev", "other"), filepath.Join(t.TempDir(), "other"), true)
	unreadableFile(t, filepath.Join(remote, "dev", "wt", ".git"))

	found, unscanned, err := DetectPeerWorktrees(rcfg, remote, true)
	if err != nil || !slices.Equal(found, []string{"dev/other"}) || !slices.Equal(unscanned, []string{"dev/wt"}) {
		t.Fatalf("remote scan = %v, %v, %v; want dev/other found and dev/wt reported as unscanned", found, unscanned, err)
	}
	link := filepath.Join(remote, "dev", "wt", ".git")
	if _, _, err := DetectPeerWorktrees(rcfg, remote, false); err == nil || !strings.Contains(err.Error(), link) || !strings.Contains(err.Error(), "(chmod u+r)") {
		t.Errorf("the scan without the list = %v; want the .git file and its fix", err)
	}

	cfg := newPeerWorktreeTestConfig(t, t.TempDir())
	err = CheckPeerUnscanned(cfg, []string{"dev/wt"}, nil)
	if err == nil {
		t.Fatal("an unscanned folder the transfer includes must stop the run")
	}
	for _, want := range []string{"dev/wt", "dot peer status --json", cfg.IgnoreFile} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if err := CheckPeerUnscanned(cfg, []string{"dev/wt"}, []string{"dev/wt"}); err != nil {
		t.Errorf("a known worktree root must pass: %v", err)
	}
}

// The scan that answers the other Mac does not know the rules of the Mac that
// asked, so it stops for no folder: one whose check fails is listed whatever
// the cause, not only for a refused read, and the Mac that asked accepts it
// when its rules leave the folder out (#860). Here .git is a link to itself,
// which fails the lookup with "too many levels of symbolic links".
func TestStatusScanListsAFolderWhoseCheckFailsForAnyCause(t *testing.T) {
	remote := t.TempDir()
	rcfg := newPeerWorktreeTestConfig(t, remote)
	makeFakeGitdir(t, filepath.Join(remote, "dev", "other"), filepath.Join(t.TempDir(), "other"), true)
	pkg := filepath.Join(remote, "dev", "hub", "deps", "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(pkg, ".git")
	if err := os.Symlink(".git", loop); err != nil {
		t.Skipf("no link to test with: %v", err)
	}
	if _, err := os.Stat(loop); err == nil || notThere(err) || errors.Is(err, fs.ErrPermission) {
		t.Skipf("a link to itself fails here with %v, which the scan reads another way", err)
	}

	found, unscanned, err := DetectPeerWorktrees(rcfg, remote, true)
	if err != nil || !slices.Equal(found, []string{"dev/other"}) || !slices.Equal(unscanned, []string{"dev/hub/deps/pkg"}) {
		t.Fatalf("remote scan = %v, %v, %v; want dev/other found and dev/hub/deps/pkg listed as unscanned", found, unscanned, err)
	}
	// A caller that does not pass the list on gets the cause and the next step.
	if _, _, err := DetectPeerWorktrees(rcfg, remote, false); err == nil || !strings.Contains(err.Error(), loop) || !strings.Contains(err.Error(), "repair that path") || strings.Contains(err.Error(), "ignore.txt") {
		t.Errorf("the scan without the list = %v; want the link and the next step, and no rule file this scan does not read", err)
	}

	cfg := newPeerWorktreeTestConfig(t, t.TempDir())
	err = CheckPeerUnscanned(cfg, []string{"dev/hub/deps/pkg"}, nil)
	if err == nil {
		t.Fatal("an unscanned folder the transfer includes must stop the run")
	}
	for _, want := range []string{"dev/hub/deps/pkg", "dot peer status --json", cfg.IgnoreFile} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if err := os.WriteFile(cfg.IgnoreFile, []byte("deps/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckPeerUnscanned(cfg, []string{"dev/hub/deps/pkg"}, nil); err != nil {
		t.Errorf("a folder the rules of this Mac leave out must pass: %v", err)
	}
}

// Inject walk results so this check also runs on disks that reject these names.
func TestNamedFolderScanInvalidUTF8Report(t *testing.T) {
	bad := "run/자료/" + string([]byte{255})
	scan := &NamedPeerScan{NamedFoldersScanned: []string{"run"}}
	scan.recordNamedFolder(bad+"/worktree", nil)
	scan.recordNamedFolder(bad+"/unreadable", fs.ErrPermission)
	scan.recordNamedFolder("run/ordinary-worktree", nil)
	raw, err := json.Marshal(scan)
	if err != nil {
		t.Fatal(err)
	}
	var reply remotePeerStatus
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reply.NamedFolderUnscannedDirs, []string{"run/자료"}) ||
		!slices.Equal(reply.NamedFolderWorktrees, []string{"run/ordinary-worktree"}) ||
		!strings.Contains(reply.NamedFolderErrors["run/자료"], "rename") {
		t.Errorf("unexpected named scan: %s", raw)
	}
}

func TestHiddenWorktreeAllMatchingParents(t *testing.T) {
	root := t.TempDir()
	peerWorktree(t, root, ".worktrees/Parent/topic")
	if _, err := os.Lstat(filepath.Join(root, ".worktrees/parent")); err == nil {
		t.Skip("this disk merges the two parents")
	}
	peerWorktree(t, root, ".worktrees/PARENT/topic")
	writeTree(t, root, map[string]string{".worktrees/parent/topic/plain": "exact"})
	scan, err := DetectNamedPeerWorktrees(root, `[".worktrees/parent/topic"]`)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(scan)
	if err != nil {
		t.Fatal(err)
	}
	var reply struct{ NamedSpellingWorktrees []string }
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reply.NamedSpellingWorktrees, []string{".worktrees/PARENT/topic", ".worktrees/Parent/topic"}) ||
		!slices.Equal(scan.NamedFoldersScanned, []string{".worktrees/parent/topic"}) {
		t.Errorf("missing a matching parent: %s", body)
	}
}

func TestWorktreeBelowFailedCheckOnlyNamedAncestors(t *testing.T) {
	root := t.TempDir()
	peerWorktree(t, root, "dev/proj/sub/trial")
	peerWorktree(t, root, "dev/proj/beside")
	peerWorktree(t, root, "dev/other")
	if err := os.Symlink(".git", filepath.Join(root, "dev/proj/sub/.git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(root, "dev/proj/alias")); err != nil {
		t.Fatal(err)
	}
	got := namedPathWorktrees(root, []string{
		"dev/proj/sub/trial/w.txt", "dev/proj/sub/trial/missing", "dev/proj/alias/trial", "dev/other",
	}, []string{"dev/proj"})
	if !slices.Equal(got, []string{"dev/proj/sub/trial"}) {
		t.Errorf("got %q, want the readable ancestor once", got)
	}
}

func TestWorktreeBelowFailedCheckRegularScanStopsOnce(t *testing.T) {
	root := t.TempDir()
	cfg := newPeerWorktreeTestConfig(t, root)
	peerWorktree(t, root, "dev/proj/trial")
	link := filepath.Join(root, "dev/proj/.git")
	if err := os.Symlink(".git", link); err != nil {
		t.Fatal(err)
	}
	got, unread, err := DetectPeerWorktrees(cfg, root, true)
	if err != nil || len(got) != 0 || !slices.Equal(unread, []string{"dev/proj"}) {
		t.Fatalf("regular status: found %q, unread %q, error %v", got, unread, err)
	}
	_, err = MergePeerWorktrees(cfg, nil, true)
	wantWords(t, "regular sync", err, link, "repair that path")
}

// A folder without a .git, and one whose .git is a folder, are plain folders:
// the scan goes on below them.
func TestScanGoesOnBelowAFolderThatIsNoWorktree(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "repo", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeFakeGitdir(t, filepath.Join(root, "repo", "below"), filepath.Join(t.TempDir(), "a"), true)
	makeFakeGitdir(t, filepath.Join(root, "plain", "below"), filepath.Join(t.TempDir(), "b"), true)

	got, err := DetectLinkedWorktrees(root)
	if err != nil || !slices.Equal(got, []string{"plain/below", "repo/below"}) {
		t.Fatalf("DetectLinkedWorktrees = %v, %v; want plain/below and repo/below", got, err)
	}
}

// unjudgedFolder is one step of the worktree check that can fail for a
// checkout: arrange makes that step fail for the folder wt, cause is the error
// of the operating system and fix the next step the message has to name.
type unjudgedFolder struct {
	name    string
	arrange func(t *testing.T, wt string)
	cause   error
	fix     string
	// closed says that the folder itself is closed, so that a path below it
	// cannot be read at all.
	closed bool
}

// unjudgedFolders lists every step of the worktree check that can fail, each
// for a refused read and, where the step looks a path up, for another cause.
func unjudgedFolders() []unjudgedFolder {
	closeTo := func(t *testing.T, path string, mode fs.FileMode) {
		t.Helper()
		if os.Geteuid() == 0 {
			t.Skip("root reads a closed folder")
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	}
	loop := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Symlink(filepath.Base(path), path); err != nil {
			t.Skipf("no link to test with: %v", err)
		}
		if _, err := os.Stat(path); !errors.Is(err, syscall.ELOOP) {
			t.Skipf("a link to itself fails here with %v, which the scan reads another way", err)
		}
	}
	return []unjudgedFolder{
		{"a folder that cannot be listed", func(t *testing.T, wt string) {
			closeTo(t, wt, 0o100)
		}, syscall.EACCES, "chmod u+rx", true},
		{"a folder that cannot be entered", func(t *testing.T, wt string) {
			closeTo(t, wt, 0)
		}, syscall.EACCES, "chmod u+rx", true},
		{"a .git link behind a closed folder", func(t *testing.T, wt string) {
			closed := filepath.Join(t.TempDir(), "closed")
			if err := os.Symlink(filepath.Join(closed, "inner", "gitfile"), filepath.Join(wt, ".git")); err != nil {
				t.Skipf("no link to test with: %v", err)
			}
			unreadableDir(t, closed)
		}, syscall.EACCES, "chmod u+rx", false},
		{"a .git link to itself", func(t *testing.T, wt string) {
			loop(t, filepath.Join(wt, ".git"))
		}, syscall.ELOOP, "repair that path", false},
		{"a .git file that cannot be read", func(t *testing.T, wt string) {
			makeFakeGitdir(t, wt, filepath.Join(t.TempDir(), "gitdir"), true)
			unreadableFile(t, filepath.Join(wt, ".git"))
		}, syscall.EACCES, "chmod u+r", false},
		// Git names the folder below .git/worktrees itself, so its name need
		// not be the name of the checkout.
		{"a closed Git folder with another name", func(t *testing.T, wt string) {
			gitdir := filepath.Join(t.TempDir(), "main", ".git", "worktrees", "topic2")
			makeFakeGitdir(t, wt, gitdir, true)
			closeTo(t, gitdir, 0)
		}, syscall.EACCES, "chmod u+rx", false},
		{"a Git folder that is a link to itself", func(t *testing.T, wt string) {
			gitdir := filepath.Join(t.TempDir(), "topic2")
			loop(t, gitdir)
			if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, syscall.ELOOP, "repair that path", false},
	}
}

// namesFolderCauseAndFix reports what a refusal for a folder no scan could
// judge leaves out: the folder, the cause or the fix (#860).
func namesFolderCauseAndFix(t *testing.T, reader string, err error, wt string, step unjudgedFolder) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: a folder the worktree check failed for passed as a plain folder", reader)
		return
	}
	for _, want := range []string{wt, step.cause.Error(), step.fix} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q does not name %q", reader, err, want)
		}
	}
}

// Whichever step of the worktree check fails, every reader of the scan ends
// with the checkout folder, the cause and the fix: the regular sync and the
// diff, the status scan that is run on its own (the command the refusal of
// the other Mac sends a person to) and the worktree count of dot peer status.
// The scan that answers the other Mac lists the folder (#860).
func TestEveryFailedWorktreeCheckNamesTheFolderTheCauseAndTheFix(t *testing.T) {
	for _, step := range unjudgedFolders() {
		t.Run(step.name, func(t *testing.T) {
			workspace := t.TempDir()
			cfg := newPeerWorktreeTestConfig(t, workspace)
			wt := filepath.Join(workspace, "dev", "wt")
			if err := os.MkdirAll(filepath.Join(wt, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			step.arrange(t, wt)

			_, err := MergePeerWorktreesChecked(cfg, nil, nil, false)
			namesFolderCauseAndFix(t, "the regular sync", err, wt, step)
			_, _, err = DetectPeerWorktrees(cfg, workspace, false)
			namesFolderCauseAndFix(t, "the status scan run on its own", err, wt, step)
			_, err = DetectLinkedWorktrees(workspace)
			namesFolderCauseAndFix(t, "the worktree count", err, wt, step)

			found, unscanned, err := DetectPeerWorktrees(cfg, workspace, true)
			if err != nil || len(found) != 0 || !slices.Equal(unscanned, []string{"dev/wt"}) {
				t.Errorf("the scan that answers the other Mac = %v, %v, %v; want dev/wt listed as unscanned", found, unscanned, err)
			}
		})
	}
}

// rsync drops a rule of 1024 bytes or more with a warning only. The rule with
// the closing slash adds nothing to the one without it, so it is left out where
// it would be the one that is dropped (#855).
func TestMaterializeWorktreesDynFileForTheNamedCopyKeepsBelowTheRuleLimit(t *testing.T) {
	short, long := strings.Repeat("a", rsyncRuleLimit-3), strings.Repeat("b", rsyncRuleLimit-2)
	out, err := MaterializeWorktreesDynFile(t.TempDir(), []string{short, long})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	for rule, want := range map[string]bool{"/" + short: true, "/" + short + "/": true, "/" + long: true, "/" + long + "/": false} {
		if slices.Contains(lines, rule) != want {
			t.Errorf("rule of %d bytes written: %v, want %v", len(rule), !want, want)
		}
	}
}

func TestPeerWorktreeRuleLimit(t *testing.T) {
	for _, run := range regularRuns {
		for _, size := range []int{1023, 1024} {
			t.Run(fmt.Sprintf("%s/%d", run.name, size), func(t *testing.T) {
				cfg, here, there := peerPathsSandbox(t, "")
				rel := longWorktree(t, size)
				peerWorktree(t, there, rel)
				reportWorktrees(t, cfg, here, there, rel)

				// Keep the real client's output, including its inventory. A
				// version probe alone must leave no trace of a run.
				real := shellQuote(requirePeerRsync(t))
				dir := t.TempDir()
				client, log := filepath.Join(dir, "rsync"), filepath.Join(dir, "output")
				writeStub(t, client, "#!/bin/bash\nset -o pipefail\n"+
					"if [ \"$1\" = --version ]; then exec "+real+" \"$@\"; fi\n"+
					real+" \"$@\" | tee -a "+shellQuote(log)+"\n")
				withLocalRsyncCandidates(t, client)

				err := run.run(cfg)
				data, readErr := os.ReadFile(log)
				if size == 1024 {
					wantWords(t, run.name, err, rel, "1024 bytes", "shorter path", ".dotfiles/peer/worktrees.txt", "both Macs")
					if !errors.Is(readErr, fs.ErrNotExist) {
						t.Errorf("rsync ran past the version probe (read error %v)", readErr)
					}
					if got, err := LoadPeerWorktrees(cfg.LocalPaths.WorktreesFile); err != nil || len(got) != 0 {
						t.Errorf("refused run saved worktrees %q, error %v", got, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if readErr != nil || !strings.Contains(string(data), "peer-only.txt") || strings.Contains(string(data), "w.txt") {
					t.Errorf("want only the plain peer file in the listing, got %q, error %v", data, readErr)
				}
				if run.name == "sync" {
					if _, err := os.Stat(filepath.Join(here, "peer-only.txt")); err != nil {
						t.Error(err)
					}
					if _, err := os.Stat(filepath.Join(here, rel)); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("worktree should be absent, got %v", err)
					}
				}
			})
		}
	}
}

func TestPeerWorktreeRuleLimitObsoleteEntry(t *testing.T) {
	cfg, _, _ := peerPathsSandbox(t, "")
	file := cfg.LocalPaths.WorktreesFile
	rel := longWorktree(t, 1024)
	if err := SavePeerWorktrees(file, []string{rel}); err != nil {
		t.Fatal(err)
	}
	diff := regularRuns[0]
	wantWords(t, diff.name, diff.run(cfg), rel, "worktrees.txt", "both Macs")
	if err := SavePeerWorktrees(file, nil); err != nil {
		t.Fatal(err)
	}
	if err := diff.run(cfg); err != nil {
		t.Fatalf("after removing the obsolete line: %v", err)
	}
}

func TestMaterializeWorktreesDynFileRefusesLongFirstRule(t *testing.T) {
	dir := t.TempDir()
	out, err := MaterializeWorktreesDynFile(dir, []string{"keep"})
	if err != nil {
		t.Fatal(err)
	}
	rel := longWorktree(t, 1024)
	_, err = MaterializeWorktreesDynFile(dir, []string{"other", rel})
	wantWords(t, "writing the rules", err, rel, "1024 bytes", "shorter path")
	if data, err := os.ReadFile(out); err != nil || !strings.Contains(string(data), "/keep\n") {
		t.Errorf("previous rules lost: %q, error %v", data, err)
	}
}

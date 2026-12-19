package noindex

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// tree builds a directory layout under a temp root. The root is resolved
// because Scan resolves its walk roots, and on macOS t.TempDir() hands back a
// /var path that is really /private/var.
func tree(t *testing.T, dirs ...string) string {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if Protected(root) {
		t.Skipf("temp dir %s is itself under a dot-prefixed path", root)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// found returns the findings as "kind rel/path" strings, sorted.
func found(root string, fs []Finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		rel, err := filepath.Rel(root, f.Path)
		if err != nil {
			rel = f.Path
		}
		out = append(out, f.Kind+" "+filepath.ToSlash(rel))
	}
	sort.Strings(out)
	return out
}

func equal(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestScanReportsAndPrunes(t *testing.T) {
	root := tree(t,
		"proj/node_modules/left-pad/node_modules",
		"proj/target",
		"proj/src",
	)
	equal(t, found(root, Scan(Options{WalkRoots: []string{root}})), []string{
		"node_modules proj/node_modules",
		"target proj/target",
	})
}

// A dot-prefixed or *.noindex component keeps Spotlight out of the whole
// subtree, so nothing under one is worth reporting: .venv and .next match a
// clean pattern but are already skipped, and so is a node_modules under .git
// or a repo's .worktrees/.
func TestScanSkipsPathsSpotlightSkips(t *testing.T) {
	root := tree(t,
		"proj/.venv/lib",
		"proj/.next",
		"proj/.git/node_modules",
		"proj/.worktrees/feat/node_modules",
		"proj/cache.noindex/node_modules",
	)
	equal(t, found(root, Scan(Options{WalkRoots: []string{root}})), nil)
}

func TestScanDoesNotFollowSymlinks(t *testing.T) {
	root := tree(t, "elsewhere/node_modules", "proj/src")
	if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(root, "proj/link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	equal(t, found(root, Scan(Options{WalkRoots: []string{filepath.Join(root, "proj")}})), nil)
}

// env/ is too common a directory name to report on sight; clean.Pattern's
// NeedProbe makes it conditional on pyvenv.cfg, and that carries over here.
func TestScanProbesEnvDir(t *testing.T) {
	root := tree(t, "plain/env/data", "python/env")
	write(t, filepath.Join(root, "python/env/pyvenv.cfg"), "")
	equal(t, found(root, Scan(Options{WalkRoots: []string{root}})), []string{"env python/env"})
}

// Deliverables land in build/ and out/ (rendered decks, exports), so those are
// not reported even though `dot clean` treats them as junk.
func TestScanLeavesDeliverableDirsAlone(t *testing.T) {
	root := tree(t, "deck/build", "deck/out", "deck/dist", "deck/target")
	equal(t, found(root, Scan(Options{WalkRoots: []string{root}})), []string{
		"dist deck/dist",
		"target deck/target",
	})
}

// A linked worktree under a visible path is a second full copy of a repo that
// Spotlight indexes; a submodule's .git file points into modules/ and its
// checkout is the only copy, so it is left alone.
func TestScanReportsLinkedWorktreesNotSubmodules(t *testing.T) {
	root := tree(t, "wt/feat/node_modules", "repo/sub", "repo/.git")
	write(t, filepath.Join(root, "wt/feat/.git"), "gitdir: "+filepath.Join(root, "repo/.git/worktrees/feat")+"\n")
	write(t, filepath.Join(root, "repo/sub/.git"), "gitdir: ../.git/modules/sub\n")
	equal(t, found(root, Scan(Options{WalkRoots: []string{root}})), []string{"worktree wt/feat"})
}

func TestCacheRootsAreJudgedNotWalked(t *testing.T) {
	root := tree(t, "cache/deep/node_modules", ".npm/deep/node_modules", "real.noindex", "visible")
	link := filepath.Join(root, "visible/store")
	if err := os.Symlink(filepath.Join(root, "real.noindex"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got := Scan(Options{CacheRoots: []string{
		filepath.Join(root, "cache"),
		filepath.Join(root, ".npm"),
		link, // a visible symlink to a *.noindex directory is skipped by Spotlight
		filepath.Join(root, "missing"),
	}})
	equal(t, found(root, got), []string{"cache cache"})
}

// `dot apply` can create ~/workspace as a symlink, and WalkDir lstats its root:
// without resolving it first the entire default scan silently finds nothing.
func TestScanFollowsSymlinkedRoot(t *testing.T) {
	root := tree(t, "real/proj/node_modules", "link-parent")
	link := filepath.Join(root, "link-parent/workspace")
	if err := os.Symlink(filepath.Join(root, "real"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	equal(t, found(root, Scan(Options{WalkRoots: []string{link}})), []string{"node_modules real/proj/node_modules"})
}

// A visible root that links to a dot-prefixed real directory is the layout the
// report recommends (~/orca/workspaces -> .workspaces), so it must come back
// clean.
func TestScanSkipsRootLinkedToHiddenDir(t *testing.T) {
	root := tree(t, ".workspaces/feat/node_modules")
	link := filepath.Join(root, "workspaces")
	if err := os.Symlink(".workspaces", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	equal(t, found(root, Scan(Options{WalkRoots: []string{link, filepath.Join(root, "missing")}})), nil)
}

func TestProtected(t *testing.T) {
	for path, want := range map[string]bool{
		"/home/u/workspace/proj/node_modules": false,
		"/home/u/.cache/x":                    true,
		"/home/u/workspace/x.noindex/y":       true,
		"/home/u/workspace/noindex/y":         false,
		"relative/../path":                    false,
	} {
		if got := Protected(path); got != want {
			t.Errorf("Protected(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestDefaultRootsDropMissingPaths(t *testing.T) {
	home := tree(t, "workspace", "node_modules_store")

	walk := DefaultWalkRoots(home)
	if len(walk) != 1 || walk[0] != filepath.Join(home, "workspace") {
		t.Errorf("DefaultWalkRoots = %v, want just workspace", walk)
	}
	cache := DefaultCacheRoots(home)
	if len(cache) != 1 || cache[0] != filepath.Join(home, "node_modules_store") {
		t.Errorf("DefaultCacheRoots = %v, want just node_modules_store", cache)
	}
}

// Every default root a user can rename is judged on its name, so a root that
// is already dot-prefixed would only ever be skipped: keep the lists free of
// them.
func TestDefaultRootNamesAreVisible(t *testing.T) {
	for _, n := range append(append([]string{}, walkRootNames...), cacheRootNames...) {
		if Protected(n) {
			t.Errorf("default root %q is already skipped by Spotlight", n)
		}
	}
}

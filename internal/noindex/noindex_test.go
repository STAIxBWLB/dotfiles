package noindex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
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

func scan(o Options) []Finding { return Scan(o).Findings }

// unreadable returns the paths Scan could not check.
func unreadable(res Result) []string {
	var out []string
	for _, err := range res.Unreadable {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			out = append(out, pe.Path)
		} else {
			out = append(out, err.Error())
		}
	}
	return out
}

// worktree makes dir a linked worktree of a repository whose gitdir is under
// root/repo/.git, the way git worktree add lays it out.
func worktree(t *testing.T, root, dir, name string) {
	t.Helper()
	gitdir := filepath.Join(root, "repo/.git/worktrees", name)
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(gitdir, "commondir"), "../..\n")
	write(t, filepath.Join(root, dir, ".git"), "gitdir: "+gitdir+"\n")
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
	equal(t, found(root, scan(Options{WalkRoots: []string{root}})), []string{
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
	equal(t, found(root, scan(Options{WalkRoots: []string{root}})), nil)
}

func TestScanDoesNotFollowSymlinks(t *testing.T) {
	root := tree(t, "elsewhere/node_modules", "proj/src")
	if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(root, "proj/link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	equal(t, found(root, scan(Options{WalkRoots: []string{filepath.Join(root, "proj")}})), nil)
}

// env/ is too common a directory name to report on sight; clean.Pattern's
// NeedProbe makes it conditional on pyvenv.cfg, and that carries over here.
func TestScanProbesEnvDir(t *testing.T) {
	root := tree(t, "plain/env/data", "python/env")
	write(t, filepath.Join(root, "python/env/pyvenv.cfg"), "")
	equal(t, found(root, scan(Options{WalkRoots: []string{root}})), []string{"env python/env"})
}

func TestScanNamesFailedEnvProbeAndKeepsWalking(t *testing.T) {
	root := tree(t, "env/target")
	probe := filepath.Join(root, "env/pyvenv.cfg")
	if err := os.Symlink("pyvenv.cfg", probe); err != nil {
		t.Fatal(err)
	}
	res := Scan(Options{WalkRoots: []string{root}})
	equal(t, unreadable(res), []string{probe})
	equal(t, found(root, res.Findings), []string{"target env/target"})
}

// Deliverables land in build/ and out/ (rendered decks, exports), so those are
// not reported even though `dot clean` treats them as junk.
func TestScanLeavesDeliverableDirsAlone(t *testing.T) {
	root := tree(t, "deck/build", "deck/out", "deck/dist", "deck/target")
	equal(t, found(root, scan(Options{WalkRoots: []string{root}})), []string{
		"dist deck/dist",
		"target deck/target",
	})
}

// A linked worktree under a visible path is a second full copy of a repo that
// Spotlight indexes; a submodule's checkout is the only copy, so it is left
// alone and walked. A submodule whose path contains a worktrees component
// still points at a gitdir with no commondir.
func TestScanReportsLinkedWorktreesNotSubmodules(t *testing.T) {
	root := tree(t, "wt/feat/node_modules", "repo/sub", "repo/worktrees/lib/target",
		"repo/.git/modules/sub", "repo/.git/modules/worktrees/lib")
	worktree(t, root, "wt/feat", "feat")
	write(t, filepath.Join(root, "repo/sub/.git"), "gitdir: ../.git/modules/sub\n")
	write(t, filepath.Join(root, "repo/worktrees/lib/.git"), "gitdir: ../../.git/modules/worktrees/lib\n")
	equal(t, found(root, scan(Options{WalkRoots: []string{root}})), []string{
		"target repo/worktrees/lib/target",
		"worktree wt/feat",
	})
}

// A worktree is a checkout whatever it is called: one named env needs no
// pyvenv.cfg to be reported, and one named dist is not build output.
func TestScanClassifiesWorktreesBeforeBuildNames(t *testing.T) {
	root := tree(t, "wt/env", "wt/dist")
	worktree(t, root, "wt/env", "env")
	worktree(t, root, "wt/dist", "dist")
	equal(t, found(root, scan(Options{WalkRoots: []string{filepath.Join(root, "wt")}})), []string{
		"worktree wt/dist",
		"worktree wt/env",
	})
}

// A .git that is a symlink or a special file is not followed or read.
func TestScanIgnoresGitSymlink(t *testing.T) {
	root := tree(t, "wt/feat", "repo/.git/worktrees/feat")
	write(t, filepath.Join(root, "repo/.git/worktrees/feat/commondir"), "../..\n")
	pointer := filepath.Join(root, "pointer")
	write(t, pointer, "gitdir: "+filepath.Join(root, "repo/.git/worktrees/feat")+"\n")
	if err := os.Symlink(pointer, filepath.Join(root, "wt/feat/.git")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	equal(t, found(root, scan(Options{WalkRoots: []string{filepath.Join(root, "wt")}})), nil)
}

// Overlapping roots, or two names for one root, report each directory once.
func TestScanDeduplicatesOverlappingRoots(t *testing.T) {
	root := tree(t, "proj/node_modules")
	link := filepath.Join(root, "alias")
	if err := os.Symlink("proj", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got := scan(Options{WalkRoots: []string{
		filepath.Join(root, "proj"),
		filepath.Join(root, "proj/node_modules"),
		link,
	}})
	equal(t, found(root, got), []string{"node_modules proj/node_modules"})
}

// A directory the scan cannot list is named, so an empty result is not read
// as a clean tree.
func TestScanNamesUnreadableDirs(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list any directory")
	}
	// locked cannot be searched; listless can be searched but not listed.
	root := tree(t, "proj/listless/node_modules", "proj/locked/node_modules")
	listless, locked := filepath.Join(root, "proj/listless"), filepath.Join(root, "proj/locked")
	for dir, mode := range map[string]os.FileMode{listless: 0o311, locked: 0o000} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	res := Scan(Options{WalkRoots: []string{root}})
	equal(t, found(root, res.Findings), nil)
	equal(t, unreadable(res), []string{listless, locked})
}

// A home the caller cannot traverse hides every default root behind a
// permission error, not a missing directory: that is an incomplete scan.
func TestScanNamesDefaultRootsItCannotCheck(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can traverse any directory")
	}
	home := tree(t, "workspace/proj/node_modules")
	if err := os.Chmod(home, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o755) })
	res := Scan(Options{WalkRoots: DefaultWalkRoots(home), CacheRoots: DefaultCacheRoots(home)})
	if len(res.Findings) != 0 || len(res.Unreadable) != len(walkRootNames)+len(cacheRootNames) {
		t.Fatalf("findings %v, unreadable %v: want every default root named as unreadable", res.Findings, res.Unreadable)
	}
}

// A submodule checked out at dist is a checkout, not build output: it is
// walked, so what it holds is still reported.
func TestScanWalksSubmoduleWithBuildName(t *testing.T) {
	root := tree(t, "repo/dist/node_modules", "repo/.git/modules/dist")
	write(t, filepath.Join(root, "repo/dist/.git"), "gitdir: ../.git/modules/dist\n")
	equal(t, found(root, scan(Options{WalkRoots: []string{root}})), []string{"node_modules repo/dist/node_modules"})
}

// On a case-insensitive volume, proj and PROJ are one directory.
func TestScanDeduplicatesCaseSpellings(t *testing.T) {
	root := tree(t, "proj/node_modules")
	upper := filepath.Join(root, "PROJ")
	if _, err := os.Stat(upper); err != nil {
		t.Skip("volume is case-sensitive")
	}
	got := scan(Options{WalkRoots: []string{filepath.Join(root, "proj"), upper}})
	if len(got) != 1 {
		t.Fatalf("got %v, want one finding", got)
	}
}

// link/.. is the parent of the link's target, as the shell's cd -P sees it,
// so a link into a hidden tree does not turn its parent into the caller's
// directory.
func TestRealPathResolvesLinksBeforeDotDot(t *testing.T) {
	root := tree(t, ".projects/current", "here")
	link := filepath.Join(root, "here/workspace")
	if err := os.Symlink(filepath.Join(root, ".projects/current"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got, want := realPath(link+"/.."), filepath.Join(root, ".projects"); got != want {
		t.Fatalf("realPath(link/..) = %s, want %s", got, want)
	}
	if !Protected(link + "/..") {
		t.Fatal("Protected(link/..) = false, want true")
	}
}

// The working directory can be named by a link that is gone by now.
func TestRelativePathNeedsTheWorkingDirectory(t *testing.T) {
	root := tree(t, "a", "b/project")
	link := filepath.Join(root, "a", "link")
	if err := os.Symlink(filepath.Join(root, "b", "project"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	physical, err := filepath.EvalSymlinks(filepath.Join(root, "b"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := absIn(link, ".."); err != nil || got != physical {
		t.Fatalf("absIn(link, ..) = %s, %v, want %s", got, err, physical)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if got, err := absIn(link, ".."); err == nil {
		t.Fatalf("absIn(removed link, ..) = %s, want an error", got)
	}
}

func TestCacheRootsAreJudgedNotWalked(t *testing.T) {
	root := tree(t, "cache/deep/node_modules", ".npm/deep/node_modules", "real.noindex", "visible")
	link := filepath.Join(root, "visible/store")
	if err := os.Symlink(filepath.Join(root, "real.noindex"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got := scan(Options{CacheRoots: []string{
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
	equal(t, found(root, scan(Options{WalkRoots: []string{link}})), []string{"node_modules real/proj/node_modules"})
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
	equal(t, found(root, scan(Options{WalkRoots: []string{link, filepath.Join(root, "missing")}})), nil)
}

func TestProtected(t *testing.T) {
	for path, want := range map[string]bool{
		"/home/u/workspace/proj/node_modules": false,
		"/home/u/.cache/x":                    true,
		"/home/u/workspace/x.noindex/y":       true,
		"/home/u/workspace/noindex/y":         false,
	} {
		if got := Protected(path); got != want {
			t.Errorf("Protected(%q) = %v, want %v", path, got, want)
		}
	}
}

// A relative path is judged on its absolute form: `--home .` from a hidden
// directory must not report what the absolute home would skip.
func TestProtectedJudgesRelativePathsAbsolutely(t *testing.T) {
	root := tree(t, ".home/workspace/proj/node_modules", "visible/workspace")
	t.Chdir(filepath.Join(root, ".home"))
	if !Protected("workspace") {
		t.Error("Protected(workspace) under a dot-prefixed cwd = false, want true")
	}
	equal(t, found(root, scan(Options{WalkRoots: DefaultWalkRoots(".")})), nil)
	t.Chdir(filepath.Join(root, "visible"))
	if Protected("workspace") {
		t.Error("Protected(workspace) under a visible cwd = true, want false")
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
		for _, c := range strings.Split(filepath.ToSlash(n), "/") {
			if hiddenName(c) {
				t.Errorf("default root %q is already skipped by Spotlight", n)
			}
		}
	}
}

// A readable checkout whose gitdir cannot be checked might be a second copy:
// the scan says it could not tell instead of reading as clean.
func TestScanNamesWorktreeItCannotClassify(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can traverse any directory")
	}
	root := tree(t, "wt/src")
	worktree(t, root, "wt", "wt")
	locked := filepath.Join(root, "repo/.git/worktrees")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	res := Scan(Options{WalkRoots: []string{filepath.Join(root, "wt")}})
	equal(t, found(root, res.Findings), nil)
	equal(t, unreadable(res), []string{filepath.Join(locked, "wt/commondir")})
}

func TestScanNamesMissingGitdir(t *testing.T) {
	root := tree(t, "checkout/target")
	write(t, filepath.Join(root, "checkout/.git"), "gitdir: ../offline\n")
	res := Scan(Options{WalkRoots: []string{root}})
	equal(t, unreadable(res), []string{filepath.Join(root, "offline")})
	equal(t, found(root, res.Findings), []string{"target checkout/target"})
}

// Opening through a non-directory fails even as root, independent of mode bits.
func TestReadGitPointerOpenError(t *testing.T) {
	root := tree(t)
	write(t, filepath.Join(root, "file"), "")
	if _, err := readGitPointer(filepath.Join(root, "file/.git")); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("open failure was lost: %v", err)
	}
}

// A .git that is not a small regular file is never read.
func TestReadGitPointerRefusesSpecialFiles(t *testing.T) {
	root := tree(t, "fifo", "big")
	fifo := filepath.Join(root, "fifo/.git")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	write(t, filepath.Join(root, "big/.git"), "gitdir: "+strings.Repeat("x", maxGitPointer+1))
	for _, p := range []string{fifo, filepath.Join(root, "big/.git")} {
		if b, err := readGitPointer(p); b != nil || err != nil {
			t.Errorf("readGitPointer(%s) = %d bytes, %v; want nothing", p, len(b), err)
		}
	}
}

// On a case-insensitive volume cache.NOINDEX names the directory
// cache.noindex, which Spotlight skips.
func TestProtectedUsesOnDiskSpelling(t *testing.T) {
	root := tree(t, "cache.noindex/proj/node_modules")
	alias := filepath.Join(root, "cache.NOINDEX")
	if _, err := os.Stat(alias); err != nil {
		t.Skip("volume is case-sensitive")
	}
	if !Protected(alias) {
		t.Error("Protected(cache.NOINDEX) = false, want true")
	}
	equal(t, found(root, scan(Options{WalkRoots: []string{alias}})), nil)
}

// A relative path is anchored on the physical working directory, not a
// visible $PWD that links to a hidden one.
func TestProtectedAnchorsOnPhysicalWorkingDir(t *testing.T) {
	root := tree(t, ".home/workspace")
	link := filepath.Join(root, "home")
	if err := os.Symlink(".home", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Chdir(link)
	if !Protected("workspace") {
		t.Error("Protected(workspace) under a visible link to a hidden cwd = false, want true")
	}
}

// A directory that cannot be searched may be a checkout or build output, so
// it is named as unreadable, not reported by its name.
func TestScanNamesUnsearchableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can search any directory")
	}
	root := tree(t, "proj/dist")
	dist := filepath.Join(root, "proj/dist")
	if err := os.Chmod(dist, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dist, 0o755) })
	res := Scan(Options{WalkRoots: []string{root}})
	equal(t, found(root, res.Findings), nil)
	equal(t, unreadable(res), []string{dist})
}

// A .git that cannot be opened leaves the checkout unclassified.
func TestScanNamesUnreadableGitFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}
	root := tree(t, "wt/src")
	worktree(t, root, "wt", "wt")
	gitFile := filepath.Join(root, "wt/.git")
	if err := os.Chmod(gitFile, 0o000); err != nil {
		t.Fatal(err)
	}
	res := Scan(Options{WalkRoots: []string{filepath.Join(root, "wt")}})
	equal(t, found(root, res.Findings), nil)
	equal(t, unreadable(res), []string{gitFile})
}

// A scan root's name is the stored one: a directory really named DIST is not
// dist, and on a case-insensitive volume DIST may name the directory dist.
func TestScanJudgesRootByStoredName(t *testing.T) {
	root := tree(t, "a/DIST")
	equal(t, found(root, scan(Options{WalkRoots: []string{filepath.Join(root, "a/DIST")}})), nil)
}

func TestScanJudgesRootAliasByStoredName(t *testing.T) {
	root := tree(t, "b/dist")
	alias := filepath.Join(root, "b/DIST")
	if _, err := os.Stat(alias); err != nil {
		t.Skip("volume is case-sensitive")
	}
	equal(t, found(root, scan(Options{WalkRoots: []string{alias}})), []string{"dist b/DIST"})
}

// The typed name matches a pattern exactly but the on-disk name does not.
func TestScanExactTypedPatternUsesStoredName(t *testing.T) {
	root := tree(t, "DIST/target", "cache.NOINDEX/project/dist")
	if _, err := os.Stat(filepath.Join(root, "dist")); err != nil {
		t.Skip("volume is case-sensitive")
	}
	for _, tc := range []struct{ typed, want string }{
		{"dist", "target dist/target"},
		{"cache.noindex/project", "dist cache.noindex/project/dist"},
	} {
		t.Run(tc.typed, func(t *testing.T) {
			res := Scan(Options{WalkRoots: []string{filepath.Join(root, tc.typed)}})
			equal(t, unreadable(res), nil)
			equal(t, found(root, res.Findings), []string{tc.want})
		})
	}
}

func TestScanLooksUpExactTypedComponents(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list any directory")
	}
	root := tree(t, "parent/dist/sub/target", "parent/cache.noindex/sub", "parent/target")
	parent := filepath.Join(root, "parent")
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	for _, name := range []string{"dist/sub", "cache.noindex/sub", "target"} {
		t.Run(name, func(t *testing.T) {
			res := Scan(Options{WalkRoots: []string{filepath.Join(parent, name)}})
			equal(t, unreadable(res), []string{parent})
			equal(t, found(root, res.Findings), nil)
		})
	}
}

// When the stored spelling of a .noindex name cannot be read, the root is
// named as unreadable instead of being judged on the typed spelling.
func TestScanNamesRootWhoseSpellingItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list any directory")
	}
	root := tree(t, "p/cache.NOINDEX/proj/node_modules")
	parent := filepath.Join(root, "p")
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	res := Scan(Options{WalkRoots: []string{filepath.Join(parent, "cache.NOINDEX")}})
	equal(t, found(root, res.Findings), nil)
	equal(t, unreadable(res), []string{parent})
}

// Resolve answers as the kernel does: missing/.. and file/.. are errors, and
// a relative path starts at the physical working directory.
func TestResolve(t *testing.T) {
	root := tree(t, ".projects/current")
	write(t, filepath.Join(root, "file"), "")
	for _, p := range []string{"missing/..", "file/.."} {
		if got, err := Resolve(root + "/" + p); err == nil {
			t.Errorf("Resolve(%s) = %s, want an error", p, got)
		}
	}
	link := filepath.Join(root, "workspace")
	if err := os.Symlink(".projects/current", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Chdir(link)
	if got, err := Resolve(".."); err != nil || got != filepath.Join(root, ".projects") {
		t.Fatalf("Resolve(..) in a linked cwd = %s, %v; want %s", got, err, filepath.Join(root, ".projects"))
	}
}

// A link that goes away while it is resolved is an error. It never turns
// link/.. into the directory that holds the link.
func TestResolveRefusesALinkThatGoesAway(t *testing.T) {
	root := tree(t, "work", "other/dir")
	link := filepath.Join(root, "work/link")
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_ = os.Symlink(filepath.Join(root, "other/dir"), link)
				_ = os.Remove(link)
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	resolved := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		got, err := Resolve(link + "/..")
		if err != nil {
			continue
		}
		if resolved++; got != filepath.Join(root, "other") {
			t.Fatalf("Resolve = %s, want %s or an error", got, filepath.Join(root, "other"))
		}
	}
	if resolved == 0 {
		t.Skip("the link was never there")
	}
}

// A case variant of .noindex that does not exist is judged as typed, so it
// protects nothing; and a file is not a scan root.
func TestScanSkipsMissingNoindexAndFileRoots(t *testing.T) {
	root := tree(t, "proj/node_modules")
	if Protected(filepath.Join(root, "gone.NOINDEX/x")) {
		t.Fatal("a missing gone.NOINDEX was judged a .noindex directory")
	}
	write(t, filepath.Join(root, "file"), "")
	res := Scan(Options{WalkRoots: []string{filepath.Join(root, "file")}})
	equal(t, found(root, res.Findings), nil)
	equal(t, unreadable(res), nil)
}

// A build-named root whose parent cannot be listed is named as unreadable:
// its stored spelling decides whether it is build output.
func TestScanNamesBuildRootItCannotSpell(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list any directory")
	}
	root := tree(t, "a/DIST")
	parent := filepath.Join(root, "a")
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	res := Scan(Options{WalkRoots: []string{filepath.Join(parent, "DIST")}})
	equal(t, found(root, res.Findings), nil)
	equal(t, unreadable(res), []string{parent})
}

// A .git file that is not a gitdir pointer, or a link, still marks a checkout:
// it is walked, not reported as a worktree.
func TestScanWalksCheckoutWithForeignGitFile(t *testing.T) {
	root := tree(t, "odd/node_modules", "linked/node_modules")
	write(t, filepath.Join(root, "odd/.git"), "not a pointer\n")
	write(t, filepath.Join(root, "pointer"), "gitdir: elsewhere\n")
	if err := os.Symlink(filepath.Join(root, "pointer"), filepath.Join(root, "linked/.git")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	equal(t, found(root, scan(Options{WalkRoots: []string{root}})),
		[]string{"node_modules linked/node_modules", "node_modules odd/node_modules"})
	if b, err := readGitPointer(filepath.Join(root, "linked/.git")); b != nil || err != nil {
		t.Fatalf("readGitPointer followed a link: %q, %v", b, err)
	}
}

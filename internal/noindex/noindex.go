// Package noindex finds regenerable build and cache directories, and linked
// git worktrees, that macOS Spotlight is free to index.
//
// It writes nothing. An empty .metadata_never_index file used to keep mds out
// of a directory, but on macOS 27 it no longer does (#622), and neither do
// `chflags hidden` or `tmutil addexclusion`. What still works, with no UI and
// no extra permission, is the path itself: Spotlight skips every path with a
// dot-prefixed component and every directory whose name ends in .noindex,
// judged on the real path, so a visible symlink to such a directory is skipped
// too. The privacy list in System Settings works as well, but writing it needs
// Full Disk Access, so it stays a manual step.
//
// So this package reports what sits outside those paths and leaves the move to
// the user. Two shapes of target:
//
//   - project roots are walked, and every matching directory or worktree
//     inside them is reported, because they come and go with every install;
//   - cache roots are judged at the top and not walked, because the whole tree
//     is uninteresting.
package noindex

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/clean"
)

// Kinds that are not a clean pattern name.
const (
	KindWorktree = "worktree"
	KindCache    = "cache"
)

// walkRootNames are home-relative trees where projects (and therefore
// short-lived build dirs and worktrees) live.
var walkRootNames = []string{
	"workspace",
	"conductor",
	"CascadeProjects",
	"ZCodeProject",
	"Sites",
	"orca",
	"Fabric",
}

// cacheRootNames are home-relative cache trees whose name does not already
// keep Spotlight out.
var cacheRootNames = []string{
	"node_modules_store",
	filepath.Join("Library", "Caches"),
}

// DefaultWalkRoots returns the project trees to scan, dropping any that do
// not exist on this machine.
func DefaultWalkRoots(home string) []string {
	return existingDirs(home, walkRootNames)
}

// DefaultCacheRoots returns the cache trees to judge at the top.
func DefaultCacheRoots(home string) []string {
	return existingDirs(home, cacheRootNames)
}

func existingDirs(home string, names []string) []string {
	var out []string
	for _, n := range names {
		p := filepath.Join(home, n)
		if isDir(p) {
			out = append(out, p)
		}
	}
	return out
}

// keepIndexed are directory names clean.DefaultPatterns lists but Spotlight
// should still see.
//
// "Regenerable" and "not worth searching" are not the same property. build/ and
// out/ are where finished deliverables land (rendered decks: PDF, PPTX, HTML;
// exported JSON), and a deck you cannot find by name costs more than the
// indexing it saves. dist/ and target/ are reported: their contents are
// compiled or bundled from sources that are indexed anyway.
var keepIndexed = map[string]bool{
	"build": true,
	"out":   true,
}

// dirPatterns is clean.DefaultPatterns filtered to directories, minus
// keepIndexed. Both commands ask a version of the same question, so they
// share one list rather than drifting apart.
func dirPatterns() map[string]clean.Pattern {
	m := make(map[string]clean.Pattern, len(clean.DefaultPatterns))
	for _, p := range clean.DefaultPatterns {
		if p.Kind == clean.KindDirectory && !keepIndexed[p.Name] {
			m[p.Name] = p
		}
	}
	return m
}

// hiddenName reports whether a single path component keeps Spotlight out of
// everything under it.
func hiddenName(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".noindex")
}

// Protected reports whether Spotlight skips path because of its name: some
// component of its real, absolute path is dot-prefixed or ends in .noindex. A
// path that cannot be resolved is judged as given.
func Protected(path string) bool {
	path = realPath(path)
	for _, c := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if c != "" && c != "." && c != ".." && hiddenName(c) {
			return true
		}
	}
	return false
}

// Options configures a scan.
type Options struct {
	WalkRoots  []string
	CacheRoots []string
}

// Finding is one directory Spotlight may index.
type Finding struct {
	Path string
	Kind string // KindWorktree, KindCache or the matched clean pattern name
}

// Result is what a scan found, plus the directories it could not list: with
// any of those, an empty Findings does not mean the tree is clean.
type Result struct {
	Findings   []Finding
	Unreadable []string
}

// Scan judges the cache roots and walks the project roots. It reads only.
// Overlapping roots, or two names for one root, report each directory once.
func Scan(opts Options) Result {
	var res Result
	seen := map[string]bool{}
	add := func(path, kind string) {
		if !seen[path] {
			seen[path] = true
			res.Findings = append(res.Findings, Finding{Path: path, Kind: kind})
		}
	}

	for _, root := range opts.CacheRoots {
		if isDir(root) && !Protected(root) {
			add(realPath(root), KindCache)
		}
	}

	pats := dirPatterns()
	for _, root := range opts.WalkRoots {
		if !isDir(root) || Protected(root) {
			continue
		}
		// WalkDir lstats the root, so a symlinked root (which `dot apply` will
		// happily create for ~/workspace) would be reported as a non-dir and
		// skip the whole tree. Resolve the root only; nested links still stop
		// the walk, which is what keeps it inside the tree.
		root = realPath(root)
		// The callback never returns an error, so WalkDir only fails on a root
		// we already know is a directory.
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if d != nil && d.IsDir() {
					res.Unreadable = append(res.Unreadable, path)
					return fs.SkipDir
				}
				return nil
			}
			// WalkDir reports a symlinked directory as a non-dir entry, so this
			// also stops the walk from following links out of the root.
			if !d.IsDir() {
				return nil
			}
			name := d.Name()
			// .git, .venv, .next, .worktrees and the like are already skipped
			// by Spotlight, and so is everything under them.
			if path != root && hiddenName(name) {
				return fs.SkipDir
			}
			// A checkout first: a worktree named env, dist or target is a
			// worktree, not build output.
			if linkedWorktree(path) {
				add(path, KindWorktree)
				return fs.SkipDir
			}
			if p, ok := pats[name]; ok {
				// env/ is too generic to trust on the name alone.
				if p.NeedProbe {
					if _, err := os.Stat(filepath.Join(path, "pyvenv.cfg")); err != nil {
						return nil
					}
				}
				add(path, name)
				return fs.SkipDir
			}
			return nil
		})
	}
	return res
}

// maxGitPointer bounds the read of a .git file: a real one is one short line.
const maxGitPointer = 8192

// linkedWorktree reports whether dir is a linked git worktree: its .git is a
// regular file whose gitdir carries a commondir file, the same test
// internal/syncer applies. A submodule also has a .git file, but its gitdir
// under modules/ has no commondir, and its checkout is the only copy, so it
// should stay findable. A .git symlink, special file or oversized file is not
// read.
func linkedWorktree(dir string) bool {
	gitFile := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGitPointer {
		return false
	}
	b, err := os.ReadFile(gitFile)
	if err != nil {
		return false
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	gitdir = strings.TrimSpace(gitdir)
	if !ok || gitdir == "" {
		return false
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	info, err = os.Stat(filepath.Join(gitdir, "commondir"))
	return err == nil && info.Mode().IsRegular()
}

// realPath returns path made absolute with its symlinks resolved, or as far
// as that succeeds.
func realPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return path
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

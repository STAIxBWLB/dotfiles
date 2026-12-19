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
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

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
// not exist on this machine. A root that cannot be checked is kept, so Scan
// reports it as unreadable instead of the report reading clean.
func DefaultWalkRoots(home string) []string {
	return presentPaths(home, walkRootNames)
}

// DefaultCacheRoots returns the cache trees to judge at the top.
func DefaultCacheRoots(home string) []string {
	return presentPaths(home, cacheRootNames)
}

func presentPaths(home string, names []string) []string {
	var out []string
	for _, n := range names {
		p := filepath.Join(home, n)
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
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
	hidden, _ := protected(path)
	return hidden
}

// protected is Protected with the error of a stored-name lookup that failed,
// in which case the answer is the one for the name as given.
func protected(path string) (bool, error) {
	path = realPath(path)
	parent := string(filepath.Separator)
	for _, c := range strings.Split(filepath.ToSlash(path), "/") {
		if c == "" {
			continue
		}
		// A dot has no case, but .noindex does: on a case-insensitive volume
		// cache.NOINDEX may be the directory cache.noindex.
		if !hiddenName(c) && strings.HasSuffix(strings.ToLower(c), ".noindex") {
			stored, err := storedName(parent, c)
			if err != nil {
				return false, err
			}
			c = stored
		}
		if hiddenName(c) {
			return true, nil
		}
		parent = filepath.Join(parent, c)
	}
	return false, nil
}

// ponytail: known ceiling. See docs/CEILINGS.md (case variants of a typed
// noindex path): only a typed name that differs from its pattern by case is
// looked up, so a typed spelling can still decide a candidate.
//
// storedName returns the name parent stores for its entry name. EvalSymlinks
// and Lstat keep the caller's spelling, which on a case-insensitive volume may
// differ from the stored one. A name that does not resolve is returned as
// given; a parent that cannot be listed is an error.
func storedName(parent, name string) (string, error) {
	want, err := os.Lstat(filepath.Join(parent, name))
	if err != nil {
		return name, nil
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return name, err
	}
	for _, e := range entries {
		if e.Name() == name {
			return name, nil
		}
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), name) {
			if info, err := os.Lstat(filepath.Join(parent, e.Name())); err == nil && os.SameFile(info, want) {
				return e.Name(), nil
			}
		}
	}
	return name, nil
}

// Resolve returns the real, absolute path the kernel reaches for path: a
// relative path starts at the physical working directory, and link/.. is the
// parent of the link's target, not the directory holding the link. A path that
// cannot be reached returns the kernel's error, so missing/.. is not read as
// the working directory.
func Resolve(path string) (string, error) {
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	return realPath(path), nil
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

// Result is what a scan found, plus the directories it could not check:
// with any of those, an empty Findings does not mean the tree is clean.
type Result struct {
	Findings []Finding
	// Unreadable holds one error per directory that could not be checked or
	// listed; each names its path.
	Unreadable []error
}

// Scan judges the cache roots and walks the project roots. It reads only.
// Overlapping roots, or two names for one directory (a symlink, or another
// letter case on a case-insensitive volume), report each directory once.
func Scan(opts Options) Result {
	var res Result
	seen := map[any]bool{}
	add := func(path, kind string) {
		if k := identity(path); !seen[k] {
			seen[k] = true
			res.Findings = append(res.Findings, Finding{Path: path, Kind: kind})
		}
	}
	// usable stats a root: a missing root or one that is not a directory is
	// skipped, any other failure is recorded, so the report is not read as
	// clean.
	usable := func(root string) bool {
		info, err := os.Stat(root)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				res.Unreadable = append(res.Unreadable, err)
			}
			return false
		}
		if !info.IsDir() {
			return false
		}
		hidden, err := protected(root)
		if err != nil {
			res.Unreadable = append(res.Unreadable, err)
			return false
		}
		return !hidden
	}

	for _, root := range opts.CacheRoots {
		if usable(root) {
			add(realPath(root), KindCache)
		}
	}

	pats := dirPatterns()
	for _, root := range opts.WalkRoots {
		if !usable(root) {
			continue
		}
		// WalkDir lstats the root, so a symlinked root (which `dot apply` will
		// happily create for ~/workspace) would be reported as a non-dir and
		// skip the whole tree. Resolve the root only; nested links still stop
		// the walk, which is what keeps it inside the tree.
		root = realPath(root)
		// The root's own name comes from the caller, not the directory, so
		// DIST on a case-insensitive volume may be dist: look up the stored
		// name when only the case differs from a pattern.
		rootName := filepath.Base(root)
		if foldsToPattern(pats, rootName) {
			stored, err := storedName(filepath.Dir(root), rootName)
			if err != nil {
				res.Unreadable = append(res.Unreadable, err)
				continue
			}
			rootName = stored
		}
		// The callback never returns an error, so WalkDir only fails on a root
		// we already know is a directory.
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				// WalkDir passes an error only for the root or a directory
				// it could not list: either way the scan below it is
				// incomplete.
				res.Unreadable = append(res.Unreadable, err)
				return fs.SkipDir
			}
			// WalkDir reports a symlinked directory as a non-dir entry, so this
			// also stops the walk from following links out of the root.
			if !d.IsDir() {
				return nil
			}
			name := d.Name()
			if path == root {
				name = rootName
			}
			// .git, .venv, .next, .worktrees and the like are already skipped
			// by Spotlight, and so is everything under them.
			if path != root && hiddenName(name) {
				return fs.SkipDir
			}
			// A checkout first: a worktree or submodule named env, dist or
			// target is a checkout, not build output. A linked worktree is a
			// second copy and is reported; any other checkout is walked.
			_, err = os.Lstat(filepath.Join(path, ".git"))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				// A directory that cannot be searched may be a checkout or
				// build output: neither can be told, so name the directory.
				var pe *fs.PathError
				if errors.As(err, &pe) {
					err = &fs.PathError{Op: "search", Path: path, Err: pe.Err}
				}
				res.Unreadable = append(res.Unreadable, err)
				return fs.SkipDir
			}
			if err == nil {
				linked, err := linkedWorktree(path)
				if err != nil {
					// Unknown whether this is a second copy: say so rather
					// than read as clean.
					res.Unreadable = append(res.Unreadable, err)
				}
				if linked {
					add(path, KindWorktree)
					return fs.SkipDir
				}
				return nil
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

// foldsToPattern reports whether name matches a pattern only when letter case
// is ignored.
func foldsToPattern(pats map[string]clean.Pattern, name string) bool {
	if _, ok := pats[name]; ok {
		return false
	}
	for p := range pats {
		if strings.EqualFold(p, name) {
			return true
		}
	}
	return false
}

// maxGitPointer bounds the read of a .git file: a real one is one short line.
const maxGitPointer = 8192

// linkedWorktree reports whether dir is a linked git worktree: its .git is a
// regular file whose gitdir carries a commondir file, the same test
// internal/syncer applies. A submodule also has a .git file, but its gitdir
// under modules/ has no commondir, and its checkout is the only copy, so it
// should stay findable. A .git symlink, special file or oversized file is not
// read. err is set when the answer is unknown: the pointer or the gitdir it
// names could not be read.
func linkedWorktree(dir string) (bool, error) {
	gitFile := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGitPointer {
		return false, nil
	}
	b, err := readGitPointer(gitFile)
	if err != nil || b == nil {
		return false, err
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	gitdir = strings.TrimSpace(gitdir)
	if !ok || gitdir == "" {
		return false, nil
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	info, err = os.Stat(filepath.Join(gitdir, "commondir"))
	switch {
	case err == nil:
		return info.Mode().IsRegular(), nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// readGitPointer reads a .git file through one handle, so a file swapped for
// a link, a FIFO or something larger after the Lstat is not followed, waited
// on or read whole. It returns nil, nil for anything but a small regular file.
func readGitPointer(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, err
		}
		return nil, nil
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, maxGitPointer+1))
	if len(b) > maxGitPointer {
		return nil, nil
	}
	return b, err
}

// realPath returns path with its symlinks resolved and made absolute, or as
// far as that succeeds. Links are resolved before the path is cleaned, so
// link/.. is the link target's parent, not the directory holding the link.
func realPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return physicalAbs(path)
}

// physicalAbs makes path absolute and clean. filepath.Abs would take the
// logical $PWD, which can name a visible link to a hidden directory, so a
// relative path is anchored on the physical working directory instead.
func physicalAbs(path string) string {
	if !filepath.IsAbs(path) {
		if wd, err := os.Getwd(); err == nil {
			if physical, err := filepath.EvalSymlinks(wd); err == nil {
				wd = physical
			}
			path = filepath.Join(wd, path)
		}
	}
	return filepath.Clean(path)
}

// identity keys a directory by device and inode where the platform has them,
// so two spellings of one directory compare equal; otherwise by its path.
func identity(path string) any {
	if info, err := os.Stat(path); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return [2]uint64{uint64(st.Dev), st.Ino} // #nosec G115 -- Dev is a device number, never negative
		}
	}
	return path
}

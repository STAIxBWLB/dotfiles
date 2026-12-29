package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

// PeerPathsResult reports one run of PeerSyncPaths. Under a dry run the lists
// name what a run would write.
type PeerPathsResult struct {
	// Pulled and Pushed are the files written here and on the peer, and with a
	// trailing slash each folder created there without anything else to name it.
	// After an error they are what the run got to, written or not.
	Pulled []string
	Pushed []string
	// ConflictStamp names the .sync-conflicts directory that holds the copies
	// this run replaced.
	ConflictStamp string
}

// The states of a named path on one Mac. peerPathProbeScript prints the same
// words.
const (
	peerPathDir        = "dir"
	peerPathFile       = "file"
	peerPathMissing    = "missing"
	peerPathLink       = "link"       // it, or a folder above it, is a symlink
	peerPathBlocked    = "blocked"    // a file stands where a folder is needed
	peerPathUnreadable = "unreadable" // a folder above it cannot be listed
	peerPathSpelling   = "spelling"   // the disk spells the name another way
	peerPathOther      = "other"      // a device, socket or pipe
	peerPathNoRoot     = "noroot"
)

type peerPath struct {
	rel         string
	here, there string
}

func (p peerPath) isDir() bool { return p.here == peerPathDir || p.there == peerPathDir }

// PeerSyncPaths copies the named paths, which the regular sync leaves out, to
// and from the peer. The newer file wins, nothing is deleted, and a replaced
// copy is kept under .sync-conflicts. It writes no sync state: a path the
// regular sync carries is refused, so no file changes behind its baseline.
func PeerSyncPaths(ctx context.Context, opts PeerSyncOptions, names []string) (*PeerPathsResult, error) {
	// The run changes its filter layers, so it works on a copy. It never filters
	// by include.txt: a named folder is wanted whole.
	scoped := *opts.Config
	scoped.FilterMode = FilterModeExclude
	scoped.Tombstones = nil
	opts.Config = &scoped
	cfg, probe := opts.Config, opts.Probe
	defer cfg.forgetExcludeRules()
	if !cfg.Target.IsSSH() {
		return nil, fmt.Errorf("peer target is not an ssh target; run: dot peer init --host <user@host>")
	}
	if err := CheckOwner(cfg); err != nil {
		return nil, err
	}
	release, err := AcquireLockForRun(cfg.LockDir, opts.DryRun)
	if err != nil {
		return nil, peerLockError(err, cfg.LockDir)
	}
	defer release()
	if opts.WhileLocked != nil {
		defer opts.WhileLocked()()
	}

	if err := requireFilterFiles(cfg); err != nil {
		return nil, fmt.Errorf("peer sync paths: %w", err)
	}
	filter, err := newSyncFilter(cfg, "")
	if err != nil {
		return nil, err
	}
	paths, err := localPeerPaths(cfg, filter, names)
	if err != nil {
		return nil, err
	}

	if err := CheckSSH(ctx, probe, cfg.Target.Host); err != nil {
		return nil, fmt.Errorf("the other Mac cannot be reached, so nothing was copied: %w; run dot peer doctor, then retry", err)
	}
	if err := resolvePeerRsync(ctx, probe, cfg); err != nil {
		return nil, err
	}
	remote, err := fetchRemotePeerStatus(ctx, probe, cfg)
	if err != nil {
		return nil, err
	}
	demote, err := peerFence(cfg, remote)
	if err != nil {
		return nil, err
	}
	if demote {
		return nil, fmt.Errorf("the other Mac holds the higher owner epoch (%d > %d), so it coordinates now and nothing was copied; run dot peer sync without a path so that this Mac steps down, then copy the path from the other Mac", remote.OwnerEpoch, cfg.OwnerEpoch)
	}
	reportPeerDotVersion(opts)
	cfg.WorktreeExcludes, err = MergePeerWorktreesChecked(cfg, remote.Worktrees, remote.UnscannedWorktreeDirs, false)
	if err != nil {
		return nil, err
	}

	if err := probePeerPaths(ctx, probe, cfg, paths); err != nil {
		return nil, err
	}
	filter.worktrees = cfg.WorktreeExcludes
	for _, p := range paths {
		if err := checkPeerPath(p, opts); err != nil {
			return nil, err
		}
		if !peerPathHeldBack(cfg, filter, p) {
			if !p.isDir() {
				return nil, fmt.Errorf("%q is part of the regular sync, so it cannot be copied on its own; run dot peer sync without a path", p.rel)
			}
			advice := ""
			if !slices.ContainsFunc(cfg.AllowPatterns, func(rule string) bool { return allowReachesInto(rule, p.rel) }) {
				advice = ". A rule for the contents only (/folder/*) does not exclude the folder: keep it and add /folder/ to ignore.txt, then check with dot peer diff --list what the regular sync carries"
			}
			return nil, fmt.Errorf("%q is part of the regular sync, so it cannot be copied on its own; run dot peer sync without a path, or name an excluded folder inside it%s", p.rel, advice)
		}
	}
	if err := refusePeerPathTwins(ctx, opts, paths); err != nil {
		return nil, err
	}
	nested, err := nestedPeerWorktrees(cfg, paths)
	if err != nil {
		return nil, err
	}
	// For this run only: the store lists what the regular sync leaves out.
	cfg.WorktreeExcludes = slices.Compact(slices.Sorted(slices.Values(append(nested, cfg.WorktreeExcludes...))))
	return copyPeerPaths(ctx, opts, paths)
}

// nestedPeerWorktrees returns the linked worktrees inside the named folders on
// this Mac. The scan of the regular sync stops at a folder that the regular sync
// leaves out, and the named copy opens that folder. So this scan follows the
// rules of the copy, layer for layer and as the copy spells them: the names
// that no copy carries and the secret names in any letter case, the known
// worktrees, and every rule below the named folder. It reads a folder exactly
// when the copy carries it, so a folder that the copy leaves out may be closed.
// What does not hold is what held the named folder itself back: a rule lifted
// for it, and a known worktree or a submodule that is the named folder or
// lies around it. A worktree folder (.worktrees) in the path of the named
// folder holds nothing back either, since a name is matched where the path
// ends. A named folder that is a worktree itself is not listed: it was asked
// for.
//
// ponytail: this is the scan of this Mac. A worktree that only the other Mac
// has is left out when its status reports it, and that scan stops at the
// worktree folders (.worktrees), at the built-in volatile folders (.cache,
// scratchpad/temp) and at each worktree it finds. So a worktree of the other
// Mac in or below those, or inside a worktree that was named itself, is still
// pulled as plain files, and the length of a rule that comes from the other
// Mac is not checked. Closing that needs a scan in the path probe (issue 855).
func nestedPeerWorktrees(cfg *Config, paths []*peerPath) ([]string, error) {
	root := strings.TrimRight(cfg.LocalPath, "/")
	// The rules that come before allow.txt in the copy, which it cannot reopen.
	first := peerVolatilePatterns(cfg)
	for _, arg := range peerPathFixedExcludes() {
		first = append(first, excludePattern{raw: strings.TrimPrefix(arg, "--exclude=")})
	}
	// The secret names in any letter case, which stand behind allow.txt.
	var secrets []excludePattern
	for _, pattern := range secretExcludePatterns {
		secrets = append(secrets, excludePattern{raw: rsyncCaseFoldPattern(pattern)})
	}
	var found []string
	for _, p := range paths {
		if p.here != peerPathDir {
			continue
		}
		// The scope of the copy opens the named folder and the folders around
		// it before any rule is read.
		around := func(rel string) bool { return p.rel == rel || strings.HasPrefix(p.rel, rel+"/") }
		lifted := *cfg
		lifted.excludeRead = liftPeerPathRules(cfg.excludeRead, p)
		lifted.WorktreeExcludes = slices.DeleteFunc(slices.Clone(cfg.WorktreeExcludes), around)
		filter, err := newSyncFilter(&lifted, "")
		if err != nil {
			return nil, err
		}
		filter.submodules = slices.DeleteFunc(slices.Clone(filter.submodules), around)
		filter.secretPatterns = secrets
		below, err := detectLinkedWorktrees(filepath.Join(root, filepath.FromSlash(p.rel)), func(rel string) bool {
			full := p.rel + "/" + rel
			return matchesAny(first, full, true) || filter.skipPastFixedNames(full, true)
		}, cfg.IgnoreFile, nil)
		if err != nil {
			return nil, err
		}
		for _, rel := range below {
			rel = p.rel + "/" + rel
			if strings.ContainsAny(rel, "\r\n") {
				return nil, fmt.Errorf("the worktree %q in the named folder %q has a line break in its name, so no rule can leave it out of the copy; rename it, or name the folders beside it, then retry", rel, p.rel)
			}
			if rule := "/" + escapeRsyncPattern(rel) + "/"; len(rule) >= rsyncRuleLimit {
				return nil, fmt.Errorf("the worktree %.60q... in the named folder %q cannot be left out of the copy: its filter rule is %d bytes and rsync ignores a rule of %d or more; move the worktree to a shorter path, or name the folders beside it, then retry", rel, p.rel, len(rule), rsyncRuleLimit)
			}
			found = append(found, rel)
		}
	}
	return found, nil
}

// localPeerPaths reads the names against the disk and refuses what no run may
// copy. Every returned path has the spelling of the disk, so a rule for .git
// also holds for .GIT.
func localPeerPaths(cfg *Config, filter *syncFilter, names []string) ([]*peerPath, error) {
	root := strings.TrimRight(cfg.LocalPath, "/")
	var paths []*peerPath
	for _, name := range names {
		rel := name
		if filepath.IsAbs(name) {
			var err error
			if rel, err = filepath.Rel(root, name); err != nil {
				return nil, fmt.Errorf("%q: %w; name a path below %s", name, err, root)
			}
		}
		if rel = treeRel(filepath.ToSlash(rel)); rel == "" {
			return nil, fmt.Errorf("%q is not a path below the workspace root; name a file or folder inside %s", name, root)
		}
		rel, state, err := localPeerPathState(root, rel)
		if err != nil {
			return nil, err
		}
		if err := refusePeerPath(filter, rel, state); err != nil {
			return nil, err
		}
		if _, err := literalRsyncPattern(rel); err != nil {
			return nil, fmt.Errorf("%w; rename it, or name the folder above it", err)
		}
		for _, p := range paths {
			if p.rel == rel || strings.HasPrefix(p.rel, rel+"/") || strings.HasPrefix(rel, p.rel+"/") {
				return nil, fmt.Errorf("%q and %q overlap; name them in separate runs", p.rel, rel)
			}
		}
		paths = append(paths, &peerPath{rel: rel, here: state})
	}
	return paths, nil
}

// localPeerPathState walks rel component by component. It returns rel as the
// disk spells it: a volume that ignores case or Unicode form finds the file
// under another spelling, and the filter rules compare bytes.
func localPeerPathState(root, rel string) (string, string, error) {
	parts := strings.Split(rel, "/")
	dir := root
	for i, name := range parts {
		info, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			return strings.Join(parts, "/"), peerPathMissing, nil
		}
		if err != nil {
			return "", "", fmt.Errorf("%q cannot be read here: %w; make the folders above it readable, then retry", rel, err)
		}
		if parts[i], err = diskSpelling(dir, name, info); err != nil {
			return "", "", fmt.Errorf("%q cannot be read here: %w; make the folders above it readable, then retry", rel, err)
		}
		last := i == len(parts)-1
		state := ""
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			state = peerPathLink
		case info.IsDir() && last:
			state = peerPathDir
		case info.IsDir():
			dir = filepath.Join(dir, parts[i])
			continue
		case !last:
			state = peerPathBlocked
		case info.Mode().IsRegular():
			state = peerPathFile
		default:
			state = peerPathOther
		}
		return strings.Join(parts, "/"), state, nil
	}
	return rel, peerPathMissing, nil // unreachable: the last component returns
}

// diskSpelling returns the entry of dir that name opened.
func diskSpelling(dir, name string, info fs.FileInfo) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	return spelledAmong(dir, entries, name, info)
}

// caseFold folds whole words: a sharp s becomes ss and a ligature its letters.
// It keeps no state, so one serves every caller.
var caseFold = cases.Fold()

// foldKey is the same for two names exactly when a disk that ignores letter
// case keeps them as one: the full case folding of the name, in one Unicode
// form. A disk that folds the ASCII letters is taken to fold this way, as APFS
// does. On one that folds less, two such names are refused though both would
// fit, which costs a rename and no file.
func foldKey(name string) string {
	return norm.NFD.String(caseFold.String(norm.NFD.String(name)))
}

// spelledAmong returns the one of entries, all listed in dir, that name opened.
func spelledAmong(dir string, entries []fs.DirEntry, name string, info fs.FileInfo) (string, error) {
	if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name }) {
		return name, nil
	}
	key := foldKey(name)
	for _, e := range entries {
		if foldKey(e.Name()) != key {
			continue
		}
		if other, err := e.Info(); err == nil && os.SameFile(info, other) {
			return e.Name(), nil
		}
	}
	return "", fmt.Errorf("%s does not list %q", dir, name)
}

// peerPathTwin reports whether a and b part at a name that a disk without
// letter case keeps as one. It returns the folder of that name, and whether the
// Unicode form is all that differs.
func peerPathTwin(a, b string) (folder string, formOnly, ok bool) {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	for i := 0; i < len(as) && i < len(bs); i++ {
		if as[i] == bs[i] {
			continue
		}
		return strings.Join(as[:i], "/"), norm.NFC.String(as[i]) == norm.NFC.String(bs[i]), foldKey(as[i]) == foldKey(bs[i])
	}
	return "", false, false
}

// nameBelow returns rel up to its first name below folder.
func nameBelow(rel, folder string) string {
	rest := strings.TrimPrefix(strings.TrimPrefix(rel, folder), "/")
	name, _, _ := strings.Cut(rest, "/")
	return rel[:len(rel)-len(rest)+len(name)]
}

// refusePeerPathTwins refuses two named paths that the receiving disk keeps as
// one. The first transfer creates the file and the second meets it there: with
// the same size and time it is skipped, and the run ends well with one file
// missing. Each side that receives is asked, since neither has the files yet,
// and once for each folder: the answer of a folder holds for every pair in it.
func refusePeerPathTwins(ctx context.Context, opts PeerSyncOptions, paths []*peerPath) error {
	cfg := opts.Config
	here, there := map[string]bool{}, map[string]bool{}
	for i, a := range paths {
		for _, b := range paths[i+1:] {
			folder, formOnly, ok := peerPathTwin(a.rel, b.rel)
			if !ok {
				continue
			}
			// The two names that meet. Where they are folders around the named
			// paths, nothing is replaced: what is in them lands in one folder.
			x, y := nameBelow(a.rel, folder), nameBelow(b.rel, folder)
			harm, fix := "one would take the place of the other", "rename one of the two"
			if x != a.rel || y != b.rel {
				harm, fix = "the two would become one", fmt.Sprintf("rename %q or %q", x, y)
			}
			if formOnly {
				// A Mac volume reads both forms as one name, whether or not it
				// tells letter case apart, and no look at the disk shows that.
				return fmt.Errorf("%q and %q differ only in Unicode form, which a Mac disk reads as one name, so %s; %s, then retry", x, y, harm, fix)
			}
			where := ""
			if !opts.PushOnly {
				folds, asked := here[folder]
				if !asked {
					folds = foldsLetterCase(filepath.Join(strings.TrimRight(cfg.LocalPath, "/"), filepath.FromSlash(folder)))
					here[folder] = folds
				}
				if folds {
					where = "this Mac"
				}
			}
			if where == "" && !opts.PullOnly {
				folds, asked := there[folder]
				if !asked {
					var err error
					if folds, err = peerFoldsLetterCase(ctx, opts.Probe, cfg, folder); err != nil {
						return err
					}
					there[folder] = folds
				}
				if folds {
					where = "the other Mac"
				}
			}
			if where != "" {
				return fmt.Errorf("%q and %q are one name on a disk that ignores letter case, and the disk of %s is one, so %s; %s, then retry", x, y, where, harm, fix)
			}
		}
	}
	return nil
}

// swapASCIICase returns name with its ASCII letters in the other case. It works
// on bytes: a name need not be valid UTF-8.
func swapASCIICase(name string) string {
	b := []byte(name)
	for i, c := range b {
		switch {
		case 'a' <= c && c <= 'z':
			b[i] = c - 'a' + 'A'
		case 'A' <= c && c <= 'Z':
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

// foldsLetterCase reports whether the disk at dir opens a name in another
// letter case. It writes nothing: it takes a name that the folder lists and
// looks it up with the case swapped. A folder that is missing, or that lists no
// name with a letter, is judged by the folder above it, as far as its volume
// goes: the volume above a mount point has a rule of its own. A volume that
// shows no name with a letter counts as one that ignores case, since a refusal
// costs less than a file.
func foldsLetterCase(dir string) bool {
	for {
		entries, _ := os.ReadDir(dir)
		listed := make(map[string]bool, len(entries))
		for _, e := range entries {
			listed[e.Name()] = true
		}
		for name := range listed {
			other := swapASCIICase(name)
			if other == name {
				continue
			}
			if listed[other] {
				return false
			}
			if _, err := os.Lstat(filepath.Join(dir, other)); err == nil {
				return true
			} else if errors.Is(err, fs.ErrNotExist) {
				return false
			}
		}
		above := filepath.Dir(dir)
		if above == dir || onAnotherVolume(dir, above) {
			return true
		}
		dir = above
	}
}

// onAnotherVolume reports whether dir exists and is not on the volume of the
// folder above it. A folder above that cannot be read counts as another volume.
func onAnotherVolume(dir, above string) bool {
	info, err := os.Stat(dir)
	if err != nil {
		return false
	}
	up, err := os.Stat(above)
	if err != nil {
		return true
	}
	a, ok := info.Sys().(*syscall.Stat_t)
	b, ok2 := up.Sys().(*syscall.Stat_t)
	return !ok || !ok2 || a.Dev != b.Dev
}

// peerCaseProbeScript is foldsLetterCase for the folder $2 below the root $1 on
// the peer. It prints "@@case folds" or "@@case apart" and writes nothing. The
// shell lists the names itself: a name may hold a line break, which the output
// of ls would cut in two.
const peerCaseProbeScript = `root=$1
case "$root" in
  "~/"*) root=$HOME/${root#\~/} ;;
esac
dir=$root${2:+/$2}
dev() { stat -c %d "$1" 2>/dev/null || stat -f %d "$1" 2>/dev/null; }
answer=
while :; do
  for p in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
    name=${p##*/}
    other=$(printf '%s' "$name" | LC_ALL=C tr 'a-zA-Z' 'A-Za-z'; echo .)
    other=${other%.}
    if [ "$other" = "$name" ]; then continue; fi
    if [ ! -e "$p" ] && [ ! -L "$p" ]; then continue; fi
    answer=folds
    for q in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
      if [ "${q##*/}" = "$other" ]; then answer=apart; break; fi
    done
    if [ ! -e "$dir/$other" ] && [ ! -L "$dir/$other" ]; then answer=apart; fi
    break
  done
  if [ -n "$answer" ]; then break; fi
  above=$(dirname "$dir")
  if [ "$above" = "$dir" ]; then answer=folds; break; fi
  if [ -d "$dir" ]; then
    here=$(dev "$dir")
    if [ -z "$here" ] || [ "$here" != "$(dev "$above")" ]; then answer=folds; break; fi
  fi
  dir=$above
done
echo "@@case $answer"`

func peerFoldsLetterCase(ctx context.Context, probe *exec.Runner, cfg *Config, folder string) (bool, error) {
	command := "sh -c " + shellQuote(peerCaseProbeScript) + " sh " + shellQuote(strings.TrimRight(cfg.Target.Path, "/")) + " " + shellQuote(folder)
	res, err := probe.Run(ctx, "ssh", "-o", "BatchMode=yes", cfg.Target.Host, command)
	if err != nil {
		return false, fmt.Errorf("reading how the disk of the other Mac treats letter case: %w; run dot peer doctor, then retry", err)
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if answer, ok := strings.CutPrefix(line, "@@case "); ok {
			return answer != "apart", nil
		}
	}
	return false, fmt.Errorf("the other Mac did not say how its disk treats letter case; run dot peer doctor, then retry")
}

// refusePeerPath refuses the paths that no operator rule can open. The fixed
// names ignore letter case: a path that only the peer has keeps the spelling
// the user typed, and .GIT is the Git folder on a volume that ignores case.
func refusePeerPath(f *syncFilter, rel, state string) error {
	parts := strings.Split(rel, "/")
	fold := strings.ToLower(rel)
	switch {
	case slices.Contains(strings.Split(fold, "/"), ".git"):
		return fmt.Errorf("%q is Git data, which peer sync never copies; use git push and git pull", rel)
	case strings.EqualFold(parts[0], ".dotfiles"), strings.EqualFold(parts[0], conflictsDirName):
		return fmt.Errorf("%q belongs to dot on this Mac and is never copied; name a folder outside %s", rel, parts[0])
	case fold == "inbox/gdrive" || strings.HasPrefix(fold, "inbox/gdrive/"):
		return fmt.Errorf("%q is the Drive intake folder of each Mac and is never copied; name a folder outside inbox/gdrive", rel)
	case isDriveMetadataPath(rel):
		return fmt.Errorf("%q is a Drive placeholder, which only opens on Drive; open it there, or export it to a file", rel)
	}
	for _, s := range f.shared {
		if rel == s || strings.HasPrefix(rel, s+"/") {
			return fmt.Errorf("%q is in the shared folder %q, which its own service copies; name a folder outside it", rel, s)
		}
	}
	// The run's own rules open the named path ahead of the secret layer, so
	// this check is what keeps a named secret here.
	for i := range parts {
		prefix, isDir := strings.Join(parts[:i+1], "/"), i < len(parts)-1
		for _, asDir := range []bool{true, false} {
			if (isDir || state == peerPathDir) && !asDir || state == peerPathFile && !isDir && asDir {
				continue
			}
			if slices.ContainsFunc(secretExcludePatterns, func(p string) bool {
				return excludePattern{raw: rsyncCaseFoldPattern(p)}.matches(prefix, asDir)
			}) && !matchesAny(f.allowPatterns, prefix, asDir) && !matchesAny(f.allowParents, prefix, asDir) {
				return fmt.Errorf("%q is held back as a secret (%q); to sync it, add it to the peer profile's allow.txt, then run dot peer sync without a path", rel, prefix)
			}
		}
	}
	return nil
}

// peerPathProbeScript prints the state of each path on the peer and writes
// nothing. It compares each name with the listing of its folder, because a
// volume that ignores case also finds a name that is spelled another way.
const peerPathProbeScript = `root=$1; shift
case "$root" in
  "~/"*) root=$HOME/${root#\~/} ;;
esac
for rel do
  dir=$root rest=$rel
  if [ ! -d "$root" ]; then echo "@@peer noroot"; continue; fi
  while :; do
    name=${rest%%/*}
    if [ ! -r "$dir" ] || [ ! -x "$dir" ]; then state=unreadable; break; fi
    if [ -L "$dir/$name" ]; then state=link; break; fi
    if [ ! -e "$dir/$name" ]; then state=missing; break; fi
    if ! LC_ALL=C ls -a "$dir/" | LC_ALL=C grep -Fxq -e "$name"; then state=spelling; break; fi
    if [ "$rest" = "$name" ]; then
      if [ -d "$dir/$name" ]; then state=dir
      elif [ -f "$dir/$name" ]; then state=file
      else state=other; fi
      break
    fi
    if [ ! -d "$dir/$name" ]; then state=blocked; break; fi
    dir=$dir/$name rest=${rest#*/}
  done
  echo "@@peer $state"
done`

// probePeerPaths fills in the state of each path on the peer.
func probePeerPaths(ctx context.Context, probe *exec.Runner, cfg *Config, paths []*peerPath) error {
	if err := validateRemoteWorkspaceRoot(cfg.Target.Path); err != nil {
		return err
	}
	command := "sh -c " + shellQuote(peerPathProbeScript) + " sh " + shellQuote(strings.TrimRight(cfg.Target.Path, "/"))
	for _, p := range paths {
		command += " " + shellQuote(p.rel)
	}
	res, err := probe.Run(ctx, "ssh", "-o", "BatchMode=yes", cfg.Target.Host, command)
	if err != nil {
		return fmt.Errorf("reading the named paths on the other Mac: %w; run dot peer doctor, then retry", err)
	}
	var states []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		if state, ok := strings.CutPrefix(line, "@@peer "); ok {
			states = append(states, state)
		}
	}
	if len(states) != len(paths) {
		return fmt.Errorf("the other Mac answered for %d of %d named paths; run dot peer doctor, then retry", len(states), len(paths))
	}
	for i, p := range paths {
		p.there = states[i]
	}
	return nil
}

// checkPeerPath refuses a pair of states that no copy can bring together.
func checkPeerPath(p *peerPath, opts PeerSyncOptions) error {
	for _, side := range []struct{ where, state string }{{"on this Mac", p.here}, {"on the other Mac", p.there}} {
		switch side.state {
		case peerPathDir, peerPathFile, peerPathMissing:
		case peerPathLink:
			return fmt.Errorf("%q is a symlink, or lies behind one, %s; name the real path", p.rel, side.where)
		case peerPathBlocked:
			return fmt.Errorf("a folder above %q is a file %s; rename one of the two, then retry", p.rel, side.where)
		case peerPathUnreadable:
			return fmt.Errorf("a folder above %q cannot be read %s; make it readable there, then retry", p.rel, side.where)
		case peerPathSpelling:
			return fmt.Errorf("%q is spelled another way (letter case or Unicode form) %s; rename one of the two, then retry", p.rel, side.where)
		case peerPathNoRoot:
			return fmt.Errorf("the workspace folder is missing %s; run dot peer doctor", side.where)
		default:
			return fmt.Errorf("%q is not a file or a folder %s; name one", p.rel, side.where)
		}
	}
	switch {
	case p.here == peerPathMissing && p.there == peerPathMissing:
		return fmt.Errorf("%q exists on neither Mac; check the path, which starts at the workspace root", p.rel)
	case p.here == peerPathMissing && opts.PushOnly:
		return fmt.Errorf("%q does not exist on this Mac, so there is nothing to push; run without --push-only to copy it from the other Mac", p.rel)
	case p.there == peerPathMissing && opts.PullOnly:
		return fmt.Errorf("%q does not exist on the other Mac, so there is nothing to pull; run without --pull-only to copy it there", p.rel)
	case p.here != p.there && p.here != peerPathMissing && p.there != peerPathMissing:
		return fmt.Errorf("%q is a %s on this Mac and a %s on the other Mac; rename one of the two, then retry", p.rel, peerPathNoun(p.here), peerPathNoun(p.there))
	}
	return nil
}

func peerPathNoun(state string) string {
	if state == peerPathDir {
		return "folder"
	}
	return "file"
}

// coversPeerFolder reports whether rule matches every name in the folder rel,
// as /folder/** and /folder/* do. It reads this from the form of the rule: no
// set of sample names can tell /folder/* from a rule such as [ -~]*.
func coversPeerFolder(rule excludePattern, rel string) bool {
	raw := filepath.ToSlash(rule.raw)
	head := strings.TrimRight(raw, "*?")
	tail := raw[len(head):]
	if !strings.Contains(tail, "*") || strings.HasSuffix(head, "\\") {
		return false // also an escaped star, which is a plain character
	}
	if (head == "" || strings.HasSuffix(head, "/")) && strings.Count(tail, "?") < 2 {
		// The stars take the whole name, so one name stands for all.
		return rule.matches(rel+"/x", false)
	}
	// A rule that ends in ** and matches the folder matches all that is below.
	// One ? after the ** takes the last character of the name.
	for _, form := range []string{raw, strings.TrimSuffix(strings.TrimRight(raw, "*"), "?")} {
		if strings.HasSuffix(form, "**") && (excludePattern{raw: form, base: rule.base}).matches(rel, false) {
			return true
		}
	}
	return false
}

// peerPathHeldBack reports whether the regular sync leaves the whole path out:
// a rule excludes the path itself or a folder above it, so rsync never enters
// it. A rule for the contents only (/run/*) is not enough, because rsync enters
// the folder and an allow rule can carry a file in it.
func peerPathHeldBack(cfg *Config, f *syncFilter, p *peerPath) bool {
	volatile := peerVolatilePatterns(cfg)
	skipped := func(rel string, isDir bool) bool {
		return matchesAny(volatile, rel, isDir) || f.shouldSkip("", rel, isDir)
	}
	parts := strings.Split(p.rel, "/")
	for i := 1; i < len(parts); i++ {
		if skipped(strings.Join(parts[:i], "/"), true) {
			return true
		}
	}
	return skipped(p.rel, p.isDir())
}

// peerPathFixedExcludes drops the names that no named copy may carry, in any
// letter case: on a volume that ignores case, .GIT in a named folder is the Git
// folder. The rules of the regular sync name them in lower case only.
func peerPathFixedExcludes() []string {
	var args []string
	for _, name := range append([]string{".git", "/.dotfiles/", "/" + conflictsDirName + "/", "/inbox/gdrive/"}, worktreeRoots...) {
		for _, spelling := range foldedSpellings(name) {
			args = append(args, "--exclude="+rsyncCaseFoldPattern(spelling))
		}
	}
	return args
}

// allowReachesInto reports whether an allow.txt rule can match something in the
// folder rel, or the folder itself. A rule without a leading slash can match at
// any depth. A part with a bracket set or an escape counts as a match, since
// the set can hold the slash that parts are split at.
func allowReachesInto(rule, rel string) bool {
	rule, anchored := strings.CutPrefix(filepath.ToSlash(rule), "/")
	if !anchored {
		return true
	}
	parts := strings.Split(rel, "/")
	for i, part := range strings.Split(strings.TrimSuffix(rule, "/"), "/") {
		if i == len(parts) || strings.Contains(part, "**") || strings.ContainsAny(part, `[\`) {
			return true
		}
		if !(excludePattern{raw: "/" + part}).matches(parts[i], true) {
			return false
		}
	}
	return true
}

// peerLockError explains why a peer run did not get the lock at lockDir. Only a
// held lock goes away by waiting. dot sync holds the same lock.
func peerLockError(err error, lockDir string) error {
	if errors.Is(err, errLockFolder) {
		return err // it names the folder and the next step itself
	}
	if errors.Is(err, fileutil.ErrLockHeld) {
		return fmt.Errorf("another sync is already running (dot sync and dot peer sync share one lock): %w; wait for it to finish, then retry", err)
	}
	return fmt.Errorf("the sync lock cannot be taken: %w; check that %s is a folder you can write to, then retry", err, filepath.Dir(lockDir))
}

// liftPeerPathRules returns the list rules without those that hold back
// everything in the named folder p. The scope rules open the folder itself, and
// every other rule still applies inside it.
func liftPeerPathRules(read map[string][]excludePattern, p *peerPath) map[string][]excludePattern {
	lifted := maps.Clone(read)
	for file, rules := range lifted {
		if rules == nil || !p.isDir() {
			continue // nil means that the file is missing
		}
		kept := make([]excludePattern, 0, len(rules))
		for _, rule := range rules {
			if !coversPeerFolder(rule, p.rel) {
				kept = append(kept, rule)
			}
		}
		lifted[file] = kept
	}
	return lifted
}

// writePeerPathScope writes the rules that open the named path and the folders
// above it, and drop everything beside them. They go ahead of every other layer.
// What is below a named folder is left to the later layers.
func writePeerPathScope(dir string, p *peerPath) (string, error) {
	var includes, excludes strings.Builder
	excludes.WriteString("- /*\n")
	pattern, err := literalRsyncPattern(p.rel)
	if err != nil {
		return "", err
	}
	longest := len("/" + pattern + "/")
	for above := path.Dir(p.rel); above != "."; above = path.Dir(above) {
		name, err := literalRsyncPattern(above)
		if err != nil {
			return "", err
		}
		prefix, err := literalRsyncPrefix(above)
		if err != nil {
			return "", err
		}
		longest = max(longest, len("/"+prefix+"/*"))
		includes.WriteString("+ /" + name + "/\n")
		excludes.WriteString("- /" + prefix + "/*\n")
	}
	if longest >= rsyncRuleLimit {
		return "", fmt.Errorf("%.60q... cannot be copied: its filter rule is %d bytes and rsync ignores a rule of %d or more; name a folder above it", p.rel, longest, rsyncRuleLimit)
	}
	if p.isDir() {
		pattern += "/"
	}
	includes.WriteString("+ /" + pattern + "\n")
	out := filepath.Join(dir, "named-paths.dyn.conf")
	if err := os.WriteFile(out, []byte(includes.String()+excludes.String()), 0o644); err != nil {
		return "", fmt.Errorf("writing %s: %w; check that its folder is writable and has free space, then retry", out, err)
	}
	return out, nil
}

// copiedNames lists the files that rsync wrote. A created folder with nothing
// listed in it is named too, with a trailing slash: it can replace a link or a
// file, and no other line would show that.
func copiedNames(stdout string) []string {
	names := writtenFiles(stdout)
	folders := writtenNames(stdout, "cd+")
	named := map[string]bool{} // the folders that a listed name lies in
	for _, set := range []map[string]bool{names, folders} {
		for rel := range set {
			for above := path.Dir(rel); above != "." && !named[above]; above = path.Dir(above) {
				named[above] = true
			}
		}
	}
	for rel := range folders {
		if !named[rel] {
			names[rel+"/"] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// takenByPull returns the paths below root that a pull of names writes over or
// replaces, as this disk spells them. The walk goes down from root and ends at a
// link or a file that turns into a folder: what a link points to stays as it is.
func takenByPull(root string, names []string) ([]string, error) {
	taken := map[string]bool{}
	// The entries of each folder read so far, by foldKey. A folder is read
	// once: a pull can name every file in it in another letter case.
	listed := map[string]map[string][]fs.DirEntry{}
	spelling := func(dir, name string, info fs.FileInfo) (string, error) {
		if listed[dir] == nil {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return "", err
			}
			listed[dir] = make(map[string][]fs.DirEntry, len(entries))
			for _, e := range entries {
				key := foldKey(e.Name())
				listed[dir][key] = append(listed[dir][key], e)
			}
		}
		return spelledAmong(dir, listed[dir][foldKey(name)], name, info)
	}
	for _, name := range names {
		name, isDir := strings.CutSuffix(name, "/")
		parts := strings.Split(name, "/")
		rel := ""
		for i, part := range parts {
			dir := filepath.Join(root, rel)
			info, err := os.Lstat(filepath.Join(dir, part))
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err == nil {
				part, err = spelling(dir, part, info)
			}
			if err != nil {
				return nil, fmt.Errorf("%q cannot be read here: %w; make the folders above it readable, then retry", name, err)
			}
			rel = path.Join(rel, part)
			if !info.IsDir() || i == len(parts)-1 && !isDir {
				taken[rel] = true
				break
			}
		}
	}
	return slices.Sorted(maps.Keys(taken)), nil
}

// takenExcludeArgs keeps the paths in rels out of a transfer. A rule file is
// read by line, so a name with a line break travels as an argument.
func takenExcludeArgs(dir string, rels []string) ([]string, error) {
	out := filepath.Join(dir, "taken-by-pull.dyn.conf")
	args := []string{"--exclude-from=" + out}
	var rules strings.Builder
	for _, rel := range rels {
		rule := "/" + escapeRsyncPattern(rel)
		if len(rule) >= rsyncRuleLimit {
			return nil, fmt.Errorf("%.60q... cannot be previewed: its filter rule is %d bytes and rsync ignores a rule of %d or more; shorten the name, or preview one direction with --pull-only or --push-only", rel, len(rule), rsyncRuleLimit)
		}
		if strings.ContainsAny(rel, "\r\n") {
			args = append(args, "--exclude="+rule)
			continue
		}
		rules.WriteString("- " + rule + "\n")
	}
	if err := os.WriteFile(out, []byte(rules.String()), 0o644); err != nil {
		return nil, fmt.Errorf("writing %s: %w; check that its folder is writable and has free space, then retry", out, err)
	}
	return args, nil
}

// peerPathCopy is one named path with the rsync arguments that carry it.
type peerPathCopy struct {
	*peerPath
	args []string
}

// copyPeerPaths pulls every path, then pushes every path. Each path has its own
// transfers: a list rule that is lifted for one of them holds in the others.
func copyPeerPaths(ctx context.Context, opts PeerSyncOptions, paths []*peerPath) (*PeerPathsResult, error) {
	cfg, runner, probe := opts.Config, opts.Runner, opts.Probe
	// true keeps the filter files in a temporary folder: the store stays as is.
	rf, err := prepareRuntimeFilters(cfg, true)
	defer rf.Cleanup()
	if err != nil {
		return nil, err
	}
	copies := make([]*peerPathCopy, len(paths))
	for i, p := range paths {
		if copies[i], err = preparePeerPathCopy(cfg, rf, p, i); err != nil {
			return nil, err
		}
	}
	if opts.DryRun {
		// The dry-run runner skips the command; rsync itself makes the preview.
		runner = probe
	}
	// A failed transfer keeps the files it got to, so its list is added too.
	transfer := func(c *peerPathCopy, list *[]string, backupRel, from, to string) error {
		args := slices.Clone(c.args)
		if opts.DryRun {
			args = append(args, "--dry-run")
		}
		out, err := runRsyncOutput(ctx, runner, cfg, append(args, "--backup-dir="+backupRel, from, to))
		*list = append(*list, copiedNames(out)...)
		slices.Sort(*list)
		return failOnPartial(opts.Progress, err)
	}

	conflict := NewConflictDir()
	res := &PeerPathsResult{ConflictStamp: conflict.Timestamp}
	if !opts.PushOnly && slices.ContainsFunc(paths, func(p *peerPath) bool { return p.there != peerPathMissing }) {
		if err := refuseUnsafeBackupDir(strings.TrimRight(cfg.LocalPath, "/"), conflict.PullBackupRel()); err != nil {
			return nil, fmt.Errorf("%w; replace it with a folder, then retry", err)
		}
		emitPeer(opts.Progress, PeerEvent{Kind: PeerEventPullStart})
		for _, c := range copies {
			if c.there == peerPathMissing {
				continue
			}
			if err := transfer(c, &res.Pulled, conflict.PullBackupRel(), cfg.Target.RsyncDest(), cfg.LocalPath); err != nil {
				return res, err
			}
		}
	}
	if !opts.PullOnly && slices.ContainsFunc(paths, func(p *peerPath) bool { return p.here != peerPathMissing }) {
		if err := preflightPeerQuarantine(ctx, probe, cfg, conflict, false); err != nil {
			return res, fmt.Errorf("%w; if it names a path on the other Mac, replace that path with a folder there, otherwise run dot peer doctor, then retry", err)
		}
		if !opts.DryRun {
			if err := recheckPeerOwnerBeforeMutation(ctx, probe, cfg); err != nil {
				return res, err
			}
		}
		if opts.DryRun {
			// The pull of a preview changed nothing here, so the push would also
			// offer, or fail on, what a run has already replaced by now.
			taken, err := takenByPull(cfg.LocalPath, res.Pulled)
			if err != nil {
				return res, err
			}
			excludes, err := takenExcludeArgs(filepath.Dir(rf.OperatorDyn), taken)
			if err != nil {
				return res, err
			}
			for _, c := range copies {
				c.args = append(slices.Clone(excludes), c.args...)
			}
		}
		emitPeer(opts.Progress, PeerEvent{Kind: PeerEventPushStart})
		for _, c := range copies {
			if c.here == peerPathMissing {
				continue
			}
			if err := transfer(c, &res.Pushed, conflict.PushBackupRel(), cfg.LocalPath, cfg.Target.RsyncDest()); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// preparePeerPathCopy writes the filter files of the path p, number i, next to
// those of the run rf, and returns the arguments that both directions share.
func preparePeerPathCopy(cfg *Config, rf runtimeFilters, p *peerPath, i int) (*peerPathCopy, error) {
	dir := filepath.Join(filepath.Dir(rf.OperatorDyn), fmt.Sprintf("path-%d", i))
	lifted := *cfg
	lifted.excludeRead = liftPeerPathRules(cfg.excludeRead, p)
	var err error
	if rf.OperatorDyn, err = materializeOperatorExcludes(&lifted, dir, true); err != nil {
		return nil, err
	}
	scope, err := writePeerPathScope(dir, p)
	if err != nil {
		return nil, err
	}
	c := &peerPathCopy{peerPath: p}
	c.args = append([]string{"--exclude-from=" + scope}, peerPathFixedExcludes()...)
	c.args = append(c.args, peerVolatileExcludeArgs(cfg)...)
	// -a in the common arguments also stands for sockets, pipes and devices.
	c.args = append(append(c.args, commonArgs(cfg, rf)...), "--no-D")
	// The secret names in the other letter cases. They come last, so an allow
	// rule still opens the name it spells.
	for _, pattern := range secretExcludePatterns {
		c.args = append(c.args, "--exclude="+rsyncCaseFoldPattern(pattern))
	}
	c.args = append(c.args, rsyncTransportArgs(cfg)...)
	c.args = append(c.args, "--update", "--backup", "--out-format="+writtenOutFormat)
	return c, nil
}

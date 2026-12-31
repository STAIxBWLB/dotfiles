package syncer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"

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
		return nil, peerLockError(err, cfg.LockDir, "dot peer sync"+withoutDryRun)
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
	// A worktree in another spelling can surround even a single file.
	// The status request must cover every name before the first transfer.
	var asked []string
	for _, p := range paths {
		asked = append(asked, p.rel)
	}
	remote, err := fetchRemotePeerStatus(ctx, probe, cfg, asked...)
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
	if err := checkPeerWorkspaceRoot(cfg.LocalPath); err != nil {
		return nil, err
	}
	reportPeerDotVersion(opts)
	// The run carries the named paths only, so a folder that no scan could
	// judge does not stop it for being in the workspace (unjudgedAbove).
	unjudged := map[string]error{}
	cfg.WorktreeExcludes, err = mergePeerWorktrees(cfg, remote.Worktrees, nil, false, func(rel string, cause error) { unjudged[rel] = cause })
	if err != nil {
		return nil, err
	}

	if err := probePeerPaths(ctx, probe, cfg, paths); err != nil {
		return nil, err
	}
	// These roots apply only to this copy. The ordinary scan still stops
	// at the failed check and its store must not change.
	local := namedPathWorktrees(cfg.LocalPaths.WorkspaceRoot, asked, slices.Collect(maps.Keys(unjudged)))
	cfg.WorktreeExcludes = append(cfg.WorktreeExcludes, local.NamedPathWorktrees...)
	if remote.NamedPeerScan != nil {
		for _, wt := range remote.NamedPathWorktrees {
			if validateTombstoneRel(wt) != nil || !underTrackedEntry(parentRel(wt), remote.UnscannedWorktreeDirs) {
				continue
			}
			if slices.ContainsFunc(asked, func(name string) bool { return name == wt || strings.HasPrefix(name, wt+"/") }) {
				cfg.WorktreeExcludes = append(cfg.WorktreeExcludes, wt)
			}
		}
	}
	// The folders that no scan could check for a worktree, with the Mac of each.
	// namedPeerWorktrees adds the ones that only its own scan enters.
	unchecked := map[string]string{}
	for _, rel := range remote.UnscannedWorktreeDirs {
		unchecked[normalizeRel(rel)] = onOtherMac
	}
	for rel := range unjudged {
		unchecked[rel] = onThisMac
	}
	delete(unchecked, "") // the root itself, which unjudgedAbove judges
	if err := refuseOneNameNamed(cfg, paths, unchecked, local, remote.NamedPeerScan); err != nil {
		return nil, err
	}
	filter.worktrees = cfg.WorktreeExcludes
	for _, p := range paths {
		if err := checkPeerPath(p, opts, remote.UnscannedWorktreeDirs); err != nil {
			return nil, err
		}
		if !peerPathHeldBack(cfg, filter, p) {
			if err := unjudgedAbove(cfg, p.rel, unjudged, remote.UnscannedWorktreeDirs); err != nil {
				return nil, err
			}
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
	// For this run only: the store lists what the regular sync leaves out.
	worktrees, apart, err := namedPeerWorktrees(cfg, paths, remote, unchecked)
	if err != nil {
		return nil, err
	}
	cfg.WorktreeExcludes = worktrees
	return copyPeerPaths(ctx, opts, paths, apart, unchecked)
}

// namedPeerWorktrees returns every worktree that the copy leaves out: the known
// ones in cfg, and those inside the named folders on either Mac. The scan of
// the regular sync stops at a folder that the regular sync leaves out, and the
// named copy opens that folder, so each Mac scans the named folders again.
//
// The scan here follows the rules of the copy, layer for layer and as the copy
// spells them: the names that no copy carries and the secret names in any letter
// case, the known worktrees, and every rule below the named folder. It reads a
// folder exactly when the copy carries it, so a folder that the copy leaves out
// may be closed. What does not hold is what held the named folder itself back:
// a rule lifted for it, and a known worktree or a submodule that is the named
// folder or lies around it. A worktree folder (.worktrees) in the path of the
// named folder holds nothing back either, since a name is matched where the
// path ends. A named folder that is a worktree itself is not listed: it was
// asked for.
//
// The scan there follows no rule (DetectNamedPeerWorktrees), so the same rules
// judge here what it found. A worktree that no rule can name, or a folder that
// it could not read, stops the run only where the copy would reach it.
//
// apart are the other worktrees that are known: the copy does not reach them
// under their own spelling, so they need no rule, but it can carry a plain
// folder in another spelling of one (refuseOneNameCopies). The same holds for
// the folders that the copy does not reach and that a scan could not check:
// they are added to unchecked, each with the Mac it is on.
func namedPeerWorktrees(cfg *Config, paths []*peerPath, remote *remotePeerStatus, unchecked map[string]string) (ruled, apart []string, err error) {
	root := strings.TrimRight(cfg.LocalPath, "/")
	scan := remote.NamedPeerScan
	for _, p := range paths {
		if scan == nil || scan.NamedSpellingWorktrees == nil {
			return nil, nil, fmt.Errorf("the dot on the other Mac did not check other spellings of %q for linked worktrees. Nothing was copied. Run dot update on the other Mac, then retry", p.rel)
		}
		if !p.isDir() {
			continue
		}
		if scan.NamedFoldersScanned == nil {
			return nil, nil, fmt.Errorf("the dot on the other Mac is too old to list the worktrees in the named folder %q, so the copy could carry one as plain files and nothing was copied; run dot update on the other Mac, then retry", p.rel)
		}
		if p.there == peerPathDir && !slices.Contains(scan.NamedFoldersScanned, p.rel) {
			return nil, nil, fmt.Errorf("the named folder %q appeared on the other Mac after its scan for worktrees, so nothing was copied; retry", p.rel)
		}
	}
	var known, unruled []string
	reported := slices.Clone(cfg.WorktreeExcludes)
	unread := remote.UnscannedWorktreeDirs
	if scan != nil {
		reported = append(reported, scan.NamedFolderWorktrees...)
		// The named scan knows the cause and the exact parent even when
		// JSON replaced bytes in the regular status.
		unread = slices.Concat(scan.NamedFolderUnscannedDirs, unread)
	}
	for _, rel := range reported {
		if validateTombstoneRel(rel) != nil {
			continue // no path that a scan can report
		}
		if worktreeRuleProblem(rel) == "" {
			known = append(known, rel)
		} else {
			unruled = append(unruled, rel)
		}
	}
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
	found := known
	for _, p := range paths {
		if !p.isDir() {
			continue
		}
		// The scope of the copy opens the named folder and the folders around
		// it before any rule is read.
		around := func(rel string) bool { return p.rel == rel || strings.HasPrefix(p.rel, rel+"/") }
		lifted := *cfg
		lifted.excludeRead = liftPeerPathRules(cfg.excludeRead, p)
		lifted.WorktreeExcludes = slices.DeleteFunc(slices.Clone(known), around)
		filter, err := newSyncFilter(&lifted, "")
		if err != nil {
			return nil, nil, err
		}
		filter.submodules = slices.DeleteFunc(slices.Clone(filter.submodules), around)
		filter.secretPatterns = secrets
		skip := func(full string) bool {
			return matchesAny(first, full, true) || filter.skipPastFixedNames(full, true)
		}
		// reaches reports whether the copy gets to rel, a folder below p.
		reaches := func(rel string) bool {
			if !strings.HasPrefix(rel, p.rel+"/") {
				return false
			}
			for dir := rel; dir != p.rel; dir = parentRel(dir) {
				if skip(dir) {
					return false
				}
			}
			return true
		}
		check := unruled
		if p.here == peerPathDir {
			var skipped []string
			below, err := detectLinkedWorktrees(filepath.Join(root, filepath.FromSlash(p.rel)), func(rel string) bool {
				rel = p.rel + "/" + rel
				if !skip(rel) {
					return false
				}
				skipped = append(skipped, rel)
				return true
			}, cfg.IgnoreFile, nil)
			if err != nil {
				return nil, nil, err
			}
			apart = append(apart, worktreesInSkipped(root, skipped, func(rel string) { unchecked[rel] = onThisMac })...)
			check = nil
			for _, rel := range below {
				rel = p.rel + "/" + rel
				if worktreeRuleProblem(rel) != "" {
					check = append(check, rel)
					continue
				}
				found = append(found, rel)
				filter.worktrees = append(filter.worktrees, rel)
			}
			unruled = append(unruled, check...)
			check = unruled
		}
		for _, rel := range check {
			if reaches(rel) {
				return nil, nil, fmt.Errorf("the worktree %s in the named folder %q %s, or name the folders beside it, then retry", shortQuote(rel), p.rel, worktreeRuleProblem(rel))
			}
		}
		for _, rel := range unread {
			if rel = normalizeRel(rel); rel == p.rel && slices.Contains(scan.NamedFolderUnscannedDirs, rel) || reaches(rel) {
				detail := "Run dot peer status --json on the other Mac for details"
				if cause := scan.NamedFolderErrors[rel]; cause != "" {
					detail = "It reported " + strconv.Quote(cause)
				} else if slices.Contains(scan.NamedFolderUnscannedDirs, rel) {
					detail = "Run dot update on the other Mac to get the cause"
				}
				return nil, nil, fmt.Errorf("the folder %q on the other Mac could not be checked for worktrees, so nothing was copied for %q. %s. Fix the problem or name the folders beside it, then retry", rel, p.rel, detail)
			}
			unchecked[rel] = onOtherMac
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(found))), append(apart, unruled...), nil
}

// worktreesInSkipped returns the worktrees of this Mac at or below folders that
// the copy leaves out, as the scan of the other Mac lists them there. The copy
// carries nothing of these folders, so one that cannot be read stops no run by
// itself and is handed to unchecked.
func worktreesInSkipped(root string, folders []string, unchecked func(rel string)) []string {
	var found []string
	for _, folder := range folders {
		dir := filepath.Join(root, filepath.FromSlash(folder))
		linked, err := isLinkedWorktreeDir(dir)
		if linked {
			found = append(found, folder)
			continue
		}
		var below []string
		if err == nil {
			below, err = detectLinkedWorktrees(dir, nil, "", func(rel string, _ error) { unchecked(folder + "/" + rel) })
		}
		if err != nil {
			unchecked(folder)
		}
		for _, rel := range below {
			found = append(found, folder+"/"+rel)
		}
	}
	return found
}

// worktreeRuleProblem says why no rule can leave the worktree rel out of a copy,
// with the fix, or returns "".
func worktreeRuleProblem(rel string) string {
	if strings.ContainsAny(rel, "\r\n") {
		return "has a line break in its name, so no rule can leave it out of the copy; rename it"
	}
	if size := len("/" + escapeRsyncPattern(rel)); size >= rsyncRuleLimit {
		return fmt.Sprintf("cannot be left out of the copy: its filter rule is %d bytes and rsync ignores a rule of %d or more; move the worktree to a shorter path", size, rsyncRuleLimit)
	}
	return ""
}

// shortQuote quotes a name for a message and cuts one that fills the screen.
func shortQuote(rel string) string {
	if len(rel) > 200 {
		return fmt.Sprintf("%.60q...", rel)
	}
	return strconv.Quote(rel)
}

// localPeerPaths reads the names against the disk and refuses what no run may
// copy. A returned path is spelled as typed, and each part of it that exists
// here is spelled as its folder lists it: only the Unicode form is taken from
// the disk, and a name in another letter case is refused.
func localPeerPaths(cfg *Config, filter *syncFilter, names []string) ([]*peerPath, error) {
	root := strings.TrimRight(cfg.LocalPath, "/")
	rels := make([]string, len(names))
	for i, name := range names {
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
		rels[i] = rel
	}
	// Ahead of every look at a disk: which of two such names exists, and on
	// which Mac, must not change the answer.
	if err := refuseOneNamePairs(rels); err != nil {
		return nil, err
	}
	var paths []*peerPath
	for _, name := range rels {
		entry, err := walkLocalPeerPath(root, name)
		if err != nil {
			return nil, err
		}
		// Allow rules match the bytes on disk. A refusal must name the entry
		// to allow, and a permitted entry still gets the spelling check below.
		if err := refusePeerPath(filter, entry); err != nil {
			return nil, err
		}
		rel, state, listed := entry.walked, entry.state(), entry.listed
		switch {
		case state == peerPathLink:
			// Here and not after the other Mac has answered: a link may have been
			// reached through another spelling, which the other Mac must not be
			// asked for.
			return nil, fmt.Errorf(peerPathLinkRefusal, rel, "on this Mac")
		case state != peerPathSpelling:
		case listed == "":
			return nil, fmt.Errorf("%q is spelled another way (letter case or Unicode form) on this Mac; name the path as its folder lists it, or rename it", rel)
		default:
			// For a checkout, keep the typed spelling and the refusal
			// state until the probe can name the Mac with each spelling.
			scan := namedPathWorktrees(root, []string{rel}, nil)
			if len(scan.NamedSpellingWorktrees) == 0 && len(scan.NamedFolderUnscannedDirs) == 0 ||
				peerProbeIncludesSecret(filter, listed) {
				return nil, fmt.Errorf("%q is spelled %q on this Mac; name the path as its folder lists it, or rename it", rel, listed)
			}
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

// refuseOneNamePairs refuses two paths of one run that are the same up to a
// part with one oneNameKey. Each path has transfers of its own, so a receiver
// that keeps the two parts as one name would end with one file or folder where
// two were named. It reads no disk and holds for every direction. Each part is
// folded once. A parent is the ID of its entry (zero for the root), so the
// map never needs to store a copy of each successively longer prefix.
func refuseOneNamePairs(rels []string) error {
	if len(rels) < 2 {
		return nil
	}
	type entry struct {
		parent int
		key    string
	}
	type spelling struct {
		part, rel string
		id        int
	}
	seen := map[entry]spelling{}
	for _, second := range rels {
		parent, start := 0, 0
		for part := range strings.SplitSeq(second, "/") {
			at := entry{parent, oneNameKey(part)}
			was, ok := seen[at]
			if !ok {
				was = spelling{part, second, len(seen) + 1}
				seen[at] = was
			} else if was.part != part {
				// The first differing part stops the walk, so both parents
				// have the same spelling up to this byte offset.
				meetA, meetB := was.rel[:start+len(was.part)], second[:start+len(part)]
				above := ""
				if meetA != was.rel || meetB != second {
					above = fmt.Sprintf(" (above %q and %q)", was.rel, second)
				}
				return fmt.Errorf("%q and %q%s are one name on a disk that ignores letter case or Unicode form; rename one of the two, or, where both Macs keep the two names apart, name the paths in separate runs", meetA, meetB, above)
			}
			parent = was.id
			start += len(part) + 1
		}
	}
	return nil
}

type localPeerEntry struct {
	walked, listed, kind string
	otherSpelling        bool // also true when a folder does not show the entry
}

// A spelling mismatch stops the copy but does not change the kind used by
// the secret check. A link always stops the walk before the peer is asked.
func (e localPeerEntry) state() string {
	if e.otherSpelling && e.kind != peerPathLink {
		return peerPathSpelling
	}
	return e.kind
}

// localPeerPathState gives the worktree checks the same state as a named copy.
func localPeerPathState(root, rel string) (walked, state, listed string, err error) {
	entry, err := walkLocalPeerPath(root, rel)
	return entry.walked, entry.state(), entry.listed, err
}

// walkLocalPeerPath takes the Unicode form from disk because filters match
// bytes. For any other spelling, keep the typed path and record the listed
// path separately. The other Mac might have both names.
func walkLocalPeerPath(root, rel string) (localPeerEntry, error) {
	var result localPeerEntry
	parts := strings.Split(rel, "/")
	asListed := slices.Clone(parts)
	shown := true
	dir := root
	for i, name := range parts {
		info, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, syscall.ENAMETOOLONG) {
			// A decomposed name can fit on disk but exceed the path limit
			// together with its parents. Look up just this part, still without
			// following a link. Only the retry needs to open the folder.
			var parent *os.Root
			parent, err = os.OpenRoot(dir)
			if err == nil {
				info, err = parent.Lstat(name)
				_ = parent.Close()
				if errors.Is(err, syscall.ENAMETOOLONG) {
					return localPeerEntry{}, fmt.Errorf("%s: %w. Name the path as its folder lists it, or shorten it", shortQuote(rel), syscall.ENAMETOOLONG)
				}
			}
		}
		if errors.Is(err, fs.ErrNotExist) {
			result.kind = peerPathMissing
			break
		}
		if err != nil {
			return localPeerEntry{}, fmt.Errorf("%q cannot be read here: %w; make the folders above it readable, then retry", rel, err)
		}
		entry, sameName, err := listedAs(dir, name, info)
		if err != nil {
			return localPeerEntry{}, fmt.Errorf("%q cannot be read here: %w; make the folders above it readable, then retry", rel, err)
		}
		switch {
		case sameName:
			parts[i], asListed[i] = entry, entry
		case entry != "":
			asListed[i], result.otherSpelling = entry, true
		default:
			result.otherSpelling, shown = true, false
		}
		last := i == len(parts)-1
		if info.IsDir() && !last {
			// As listed: the other Unicode form of a deep path can be longer than
			// the longest path a lookup takes.
			dir = filepath.Join(dir, asListed[i])
			continue
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			result.kind = peerPathLink
		case info.IsDir():
			result.kind = peerPathDir
		case !last:
			result.kind = peerPathBlocked
		case info.Mode().IsRegular():
			result.kind = peerPathFile
		default:
			result.kind = peerPathOther
		}
		break
	}
	result.walked = strings.Join(parts, "/")
	if result.otherSpelling && shown {
		result.listed = strings.Join(asListed, "/")
	}
	return result, nil
}

// listedAs returns the entry of dir that name opened. sameName tells that the
// entry is name byte for byte or in the other Unicode form, and such an entry
// goes ahead of one in another letter case: on a volume that tells letter case
// apart, a hard link can be the same file under a name that only folds like
// it. An entry in another letter case comes back with sameName false, and no
// entry at all when the folder lists none that is the file of info.
func listedAs(dir, name string, info fs.FileInfo) (entry string, sameName bool, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false, err
	}
	if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name }) {
		return name, true, nil
	}
	// Not through the tables of the build, which can be older than the disk.
	canonical, key := string(canonicalRunes(name)), oneNameKey(name)
	folded := ""
	for _, e := range entries {
		sameName := string(canonicalRunes(e.Name())) == canonical
		if !sameName && (folded != "" || oneNameKey(e.Name()) != key) {
			continue
		}
		if other, err := e.Info(); err != nil || !os.SameFile(info, other) {
			continue
		}
		if sameName {
			return e.Name(), true, nil
		}
		folded = e.Name()
	}
	return folded, false, nil
}

// spellingKey is the same for two names exactly when spelledAmong takes the
// one for the other: the same letters in any letter case, one for one, and in
// any Unicode form. It is the smallest letter of each case orbit, so a ligature
// keeps apart from its letters, as strings.EqualFold keeps it.
func spellingKey(name string) string {
	return strings.Map(func(r rune) rune {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			low = min(low, f)
		}
		return low
	}, norm.NFC.String(name))
}

// spelledAmong returns the one of entries, all listed in dir, that name opened.
func spelledAmong(dir string, entries []fs.DirEntry, name string, info fs.FileInfo) (string, error) {
	if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name }) {
		return name, nil
	}
	for _, e := range entries {
		if !strings.EqualFold(norm.NFC.String(e.Name()), norm.NFC.String(name)) {
			continue
		}
		if other, err := e.Info(); err == nil && os.SameFile(info, other) {
			return e.Name(), nil
		}
	}
	return "", fmt.Errorf("%s does not list %q", dir, name)
}

// refusePeerPath refuses the paths that no operator rule can open. The fixed
// names are compared by oneNameKey: a named path keeps the spelling the user
// typed, and .GIT is the Git folder on a volume that ignores case.
func refusePeerPath(f *syncFilter, entry localPeerEntry) error {
	listedLink := entry.kind == peerPathLink && entry.listed != ""
	rel := cmp.Or(entry.listed, entry.walked)
	if listedLink {
		rel = entry.walked
	}
	parts := strings.Split(rel, "/")
	keys := make([]string, len(parts))
	for i, part := range parts {
		keys[i] = oneNameKey(part)
	}
	switch {
	case slices.Contains(keys, ".git"):
		return fmt.Errorf("%q is Git data, which peer sync never copies; use git push and git pull", rel)
	case keys[0] == ".dotfiles", keys[0] == conflictsDirName:
		return fmt.Errorf("%q belongs to dot on this Mac and is never copied; name a folder outside %s", rel, parts[0])
	case len(keys) > 1 && keys[0] == "inbox" && keys[1] == "gdrive":
		return fmt.Errorf("%q is the Drive intake folder of each Mac and is never copied; name a folder outside inbox/gdrive", rel)
	case isDriveMetadataPath(rel):
		return fmt.Errorf("%q is a Drive placeholder, which only opens on Drive; open it there, or export it to a file", rel)
	}
	for _, s := range f.shared {
		if rel == s || strings.HasPrefix(rel, s+"/") {
			return fmt.Errorf("%q is in the shared folder %q, which its own service copies; name a folder outside it", rel, s)
		}
	}
	// Keep the typed name for fixed and shared link refusals above. Secret
	// rules and their exceptions use the listed name even for a link.
	if listedLink {
		rel = entry.listed
		parts = strings.Split(rel, "/")
	}
	for i := range parts {
		prefix, last := strings.Join(parts[:i+1], "/"), i == len(parts)-1
		// Parents are folders. An unknown final kind must pass both checks.
		checkDir := !last || entry.kind != peerPathFile
		checkFile := last && entry.kind != peerPathDir
		if checkDir && peerPathSecret(f, prefix, true) || checkFile && peerPathSecret(f, prefix, false) {
			if listedLink {
				return fmt.Errorf("%q is held back as a secret (%q). It is a symlink or lies behind one on this Mac, so name the real path", rel, prefix)
			}
			return fmt.Errorf("%q is held back as a secret (%q); to sync it, add it to the peer profile's allow.txt, then run dot peer sync without a path", rel, prefix)
		}
	}
	return nil
}

func peerPathSecret(f *syncFilter, rel string, asDir bool) bool {
	return slices.ContainsFunc(secretExcludePatterns, func(p string) bool {
		return excludePattern{raw: rsyncCaseFoldPattern(p)}.matches(rel, asDir)
	}) && !matchesAny(f.allowPatterns, rel, asDir) && !matchesAny(f.allowParents, rel, asDir)
}

// refusePeerPath already checked every parent as a folder. On the other Mac
// any one of them could be a file, which a folder-only rule cannot allow.
func peerProbeIncludesSecret(f *syncFilter, listed string) bool {
	if peerPathSecret(f, listed, true) {
		return true
	}
	for rel := listed; rel != ""; rel = parentRel(rel) {
		if peerPathSecret(f, rel, false) {
			return true
		}
	}
	return false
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

// peerPathLinkRefusal takes the named path and the Mac that holds the link.
const peerPathLinkRefusal = "%q is a symlink, or lies behind one, %s; name the real path"

// checkPeerPath refuses a pair of states that no copy can bring together.
func checkPeerPath(p *peerPath, opts PeerSyncOptions, unscanned []string) error {
	for _, side := range []struct{ where, state string }{{"on this Mac", p.here}, {"on the other Mac", p.there}} {
		switch side.state {
		case peerPathDir, peerPathFile, peerPathMissing:
		case peerPathLink:
			return fmt.Errorf(peerPathLinkRefusal, p.rel, side.where)
		case peerPathBlocked:
			return fmt.Errorf("a folder above %q is a file %s; rename one of the two, then retry", p.rel, side.where)
		case peerPathUnreadable:
			// Only the probe of the other Mac answers this. It knows that a
			// folder is closed, and the worktree scan there where it stopped.
			at := ""
			for _, dir := range unscanned {
				if dir = normalizeRel(dir); len(dir) > len(at) && strings.HasPrefix(p.rel, dir+"/") {
					at = dir
				}
			}
			if at != "" {
				return fmt.Errorf("a folder above %q cannot be read %s, where the worktree scan stopped at %q; run `dot peer status --json` there, which names the file it cannot read and the fix (most often a permission: chmod u+rx for a folder), then retry", p.rel, side.where, at)
			}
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

// unjudgedAbove is asked for a named path that no rule and no known worktree
// holds back. Such a path is part of the regular sync unless a folder at it or
// above it is a worktree, and for a folder that a scan could not read or judge
// nobody can tell: the run ends with that folder, its cause and its fix (#860).
// local holds the folders of this Mac with their causes, remote the ones the
// other Mac reported. Every other such folder lies beside the path or below it:
// beside, it does not travel in a named copy; below, the path is refused as
// part of the regular sync whatever the folder is.
func unjudgedAbove(cfg *Config, rel string, local map[string]error, remote []string) error {
	above := func(dir string) bool { return dir == "" || dir == rel || strings.HasPrefix(rel, dir+"/") }
	for dir, cause := range local {
		if above(dir) {
			return fmt.Errorf("cannot tell whether %q is part of the regular sync or lies in a linked worktree: %w", rel, cause)
		}
	}
	for _, dir := range remote {
		if dir = normalizeRel(dir); above(dir) {
			if err := CheckPeerUnscanned(cfg, []string{dir}, cfg.WorktreeExcludes); err != nil {
				return fmt.Errorf("cannot tell whether %q is part of the regular sync or lies in a linked worktree: %w", rel, err)
			}
		}
	}
	return nil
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
	names := []string{".git"}
	for _, name := range rootFixedNames {
		// A file can occupy the intake name too. A trailing slash would
		// leave out only directories.
		names = append(names, "/"+name)
	}
	var args []string
	for _, name := range append(names, worktreeRoots...) {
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

const withoutDryRun = " with the same arguments except --dry-run"

// peerLockError explains why a sync command did not get the shared lock.
// For previews, command names the real run that can take over a stale lock.
func peerLockError(err error, lockDir, command string) error {
	if errors.Is(err, errLockFolder) || errors.Is(err, fileutil.ErrLockOwner) {
		return err // already names the path and the next step
	}
	if errors.Is(err, fileutil.ErrStaleLock) {
		return fmt.Errorf("%w. Check that no sync is running, then run %s", err, command)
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
	// The entries of each folder read so far, by spellingKey. A folder is read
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
				key := spellingKey(e.Name())
				listed[dir][key] = append(listed[dir][key], e)
			}
		}
		return spelledAmong(dir, listed[dir][spellingKey(name)], name, info)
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
// apart are the worktrees that no rule of the copy names, and unchecked the
// folders that may hold one (namedPeerWorktrees).
func copyPeerPaths(ctx context.Context, opts PeerSyncOptions, paths []*peerPath, apart []string, unchecked map[string]string) (*PeerPathsResult, error) {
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
	if err := refuseOneNameCopies(ctx, probe, opts, copies, slices.Concat(cfg.WorktreeExcludes, apart), unchecked); err != nil {
		return nil, err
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

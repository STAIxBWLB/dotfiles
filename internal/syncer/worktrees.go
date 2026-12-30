package syncer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Linked worktrees are branch checkouts whose content travels through Git,
// never through peer sync (#135 policy: uncommitted work inside one never
// travels). Detection is by content, not by path: a directory whose .git is a
// FILE pointing at a gitdir that contains a commondir file is a linked
// worktree. A submodule's own gitdir has no commondir, so submodules keep
// syncing. The static worktreeRoots list stays as the floor; this detects the
// worktrees that list cannot name, at any depth, including worktrees of
// submodules.
//
// The exclude is a sticky union of the local detected list, the remote
// reported list and the stored previous list, applied identically to the
// local walk, the remote inventory and every transfer. A rule only one side
// applies becomes a propagated delete (#135: 6,867 deletes, max_delete
// stall), so entries are never silently dropped when a worktree disappears.

// ErrPeerRootLink identifies a status refusal that a remote diff must honor.
var ErrPeerRootLink = errors.New("peer workspace root is a symbolic link")

// WalkDir skips a link at the root, but rsync follows it with a trailing
// slash. Check the last component only. A link above it is fine.
func checkPeerWorkspaceRoot(root string) error {
	root = strings.TrimRight(root, "/")
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return peerRootLinkError(root)
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace root %s is not a directory", root)
	}
	return nil
}

func peerRootLinkError(root string) error {
	target, err := filepath.EvalSymlinks(root)
	if err != nil {
		// Even a broken link has a target worth showing.
		target, err = os.Readlink(root)
		if err != nil {
			return fmt.Errorf("%w: cannot read %q (%v). Set modules.gdrive_sync.local_path to the real folder", ErrPeerRootLink, root, err)
		}
	}
	return fmt.Errorf("%w: %q points to %q. Set modules.gdrive_sync.local_path to the real folder and update the peer target on the other Mac", ErrPeerRootLink, root, target)
}

// DetectLinkedWorktrees walks root and returns the sorted workspace-relative
// paths of every linked-worktree root. Detected worktrees are not descended
// into (their content is not scanned), and .git directories are pruned. A
// root that does not exist yields an empty list — there is nothing to scan
// and nothing to sync; an unreadable subtree inside an existing root is an
// error, so callers can fail closed instead of trusting an incomplete list.
// The scan follows no rule, so the error names each file it could not read
// and the fix, and no rule file.
func DetectLinkedWorktrees(root string) ([]string, error) {
	var causes []error
	found, err := detectLinkedWorktrees(root, nil, "", func(_ string, cause error) { causes = append(causes, cause) })
	if err == nil {
		err = errors.Join(causes...)
	}
	return found, err
}

// detectLinkedWorktrees is DetectLinkedWorktrees for a peer run (#268). skip
// names directories the transfer excludes: they are pruned before they are
// read, so an unreadable or churning excluded tree cannot fail the run. A
// directory that vanishes after the walk listed it counts as gone. An
// unreadable included directory still fails closed, naming the path and the
// fix; ignoreFile is the exclude file the message points at. A folder whose
// worktree check fails is handled the same way (#860): taken for a plain
// folder, it would travel with its working files.
//
// With unscanned set, the scan stops for no folder below the root: each one it
// cannot read or judge, whatever the cause, is handed to unscanned with that
// cause and skipped. That is for a caller whose filters are not the ones that
// decide (the other Mac's status, a scan that follows no rule), where pointing
// at ignoreFile would name a file the scan does not read, and for the named
// copy, which stops only for a folder its named paths hang on.
func detectLinkedWorktrees(root string, skip func(rel string) bool, ignoreFile string, unscanned func(rel string, cause error)) ([]string, error) {
	root = strings.TrimRight(root, "/")
	where := "the peer ignore.txt"
	if ignoreFile != "" {
		where = ignoreFile
	}
	var found []string
	err := filepath.WalkDir(root, func(abs string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if abs == root {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return worktreeCheckError(abs, walkErr, "fix its permissions (chmod u+rx), then retry")
			}
			if errors.Is(walkErr, fs.ErrNotExist) {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			cause := worktreeCheckError(abs, walkErr, "fix its permissions (chmod u+rx)")
			if unscanned == nil {
				return fmt.Errorf("%w, or exclude it from peer sync in %s", cause, where)
			}
			rel, err := filepath.Rel(root, abs)
			if err != nil {
				return err
			}
			unscanned(normalizeRel(rel), cause)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if abs == root && d.Type()&os.ModeSymlink != 0 {
			return peerRootLinkError(root)
		}
		if !d.IsDir() || abs == root {
			return nil
		}
		if d.Name() == ".git" {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return err
		}
		rel = normalizeRel(rel)
		if skip != nil && skip(rel) {
			return filepath.SkipDir
		}
		linked, err := isLinkedWorktreeDir(abs)
		if err != nil {
			if unscanned == nil {
				return fmt.Errorf("%w, or exclude %s from peer sync in %s", err, abs, where)
			}
			unscanned(rel, err)
			return filepath.SkipDir
		}
		if linked {
			if rel != "" {
				found = append(found, rel)
			}
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("detecting linked worktrees under %s: %w", root, err)
	}
	sort.Strings(found)
	return found, nil
}

// isLinkedWorktreeDir reports whether dir is a linked worktree checkout: its
// .git is a file (a real repo has a .git directory) whose gitdir target
// carries a commondir file. Only linked worktrees have one — a submodule's
// gitdir under .git/modules does not, and neither does the main checkout.
//
// "No" is an answer only when a step finds nothing there. A step that fails
// for another reason leaves the question open and is an error (#860): the
// caller must not take the folder for a plain one. Every such error names dir
// or a path in it, the cause and the next step, so a caller may pass it on as
// it is; TestEveryFailedWorktreeCheckNamesTheFolderTheCauseAndTheFix holds
// each step to that.
func isLinkedWorktreeDir(dir string) (bool, error) {
	// Only a regular file is read: opening a pipe waits for its writer.
	path := filepath.Join(dir, ".git")
	info, err := os.Stat(path)
	if notThere(err) {
		return false, nil
	}
	if errors.Is(err, fs.ErrPermission) {
		// A .git that is a link fails for a folder on the way to its target.
		if link, lerr := os.Lstat(path); lerr == nil && link.Mode()&fs.ModeSymlink != 0 {
			return false, worktreeCheckError(path, err, "fix the permissions of the folders that lead to its link target (chmod u+rx)")
		}
		// A name in dir may not be looked up: the folder itself is closed.
		return false, worktreeCheckError(dir, err, "fix its permissions (chmod u+rx)")
	}
	if err != nil {
		return false, worktreeCheckError(path, err, "")
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	link, err := os.ReadFile(path)
	if notThere(err) {
		return false, nil
	}
	if err != nil {
		return false, worktreeCheckError(path, err, "fix its permissions (chmod u+r)")
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(link)), "gitdir: ")
	if !ok || target == "" {
		return false, nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	common := filepath.Join(target, "commondir")
	info, err = os.Stat(common)
	if notThere(err) {
		return false, nil
	}
	if err != nil {
		// common lies outside the checkout, in a folder Git names itself, so
		// the .git file that leads there says which checkout this is about.
		return false, worktreeCheckError(common+" in the Git folder that "+path+" names", err, "fix the permissions of the folders above that commondir file (chmod u+rx)")
	}
	return info.Mode().IsRegular(), nil
}

// notThere reports a lookup that found nothing: no such name, or a path that
// runs through a file.
func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// worktreeCheckError names what the worktree scan could not read and the next
// step: the permission to grant when that is the cause, the path to repair
// when the cause is another one.
func worktreeCheckError(path string, err error, permissionFix string) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("cannot read %s: %w; %s", path, err, permissionFix)
	}
	return fmt.Errorf("cannot read %s: %w; repair that path, then retry", path, err)
}

// LoadPeerWorktrees reads the stored sticky worktree list. A missing file is
// an empty list, not an error. Blank lines and comments are skipped.
func LoadPeerWorktrees(path string) ([]string, error) {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading peer worktrees: %w", err)
	}
	var rels []string
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rels = append(rels, line)
	}
	return rels, nil
}

// SavePeerWorktrees writes the sticky worktree list to the peer store. The
// file is machine-local state (the managed .gitignore ignores every
// non-default profile store), so the two machines' lists converge only
// through the remote list exchanged each run.
func SavePeerWorktrees(path string, rels []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating peer store: %w", err)
	}
	var b strings.Builder
	b.WriteString("# Auto-generated by `dot peer sync` — do not edit.\n")
	b.WriteString("# Linked worktrees excluded from peer sync. The list is sticky:\n")
	b.WriteString("# entries are kept even after the worktree disappears, so both\n")
	b.WriteString("# machines apply the identical exclude. Remove a line by hand only\n")
	b.WriteString("# when the path should sync again on BOTH machines.\n")
	for _, rel := range rels {
		fmt.Fprintf(&b, "%s\n", rel)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("writing peer worktrees: %w", err)
	}
	return nil
}

// MergePeerWorktrees computes the effective worktree exclude set for one
// peer run: the stored previous list ∪ the local detected list ∪ the remote
// reported list. The union is sticky — an entry is never dropped because a
// worktree vanished — and persist writes it back to the store. A preview
// (persist=false) changes nothing in the peer store.
//
// Entries that fail relpath validation are dropped rather than aborting the
// run: the remote list is cross-machine input and a single corrupt path must
// not stop every sync.
func MergePeerWorktrees(cfg *Config, remote []string, persist bool) ([]string, error) {
	return mergePeerWorktrees(cfg, remote, nil, persist, nil)
}

// MergePeerWorktreesChecked is MergePeerWorktrees for a remote status that
// listed directories its scan could not read: they are judged against the
// complete union (stored, local, remote) before anything is persisted.
func MergePeerWorktreesChecked(cfg *Config, remote, remoteUnscanned []string, persist bool) ([]string, error) {
	return mergePeerWorktrees(cfg, remote, remoteUnscanned, persist, nil)
}

// mergePeerWorktrees stops at a folder that the scan of this Mac, or the one
// of the other Mac (remoteUnscanned), could not read or judge and that the
// rules carry: the regular sync and the diff would take it for a plain folder.
// A caller that carries less than the rules do passes unjudged: the merge then
// stops for no such folder and hands each one of this Mac to unjudged, with its
// cause. That caller judges both lists itself (unjudgedAbove).
func mergePeerWorktrees(cfg *Config, remote, remoteUnscanned []string, persist bool, unjudged func(rel string, cause error)) ([]string, error) {
	if cfg == nil || cfg.LocalPaths == nil {
		return nil, fmt.Errorf("peer worktrees: local paths unresolved")
	}
	seen := map[string]bool{}
	stored, err := LoadPeerWorktrees(cfg.LocalPaths.WorktreesFile)
	if err != nil {
		return nil, err
	}
	for _, rel := range stored {
		if validateTombstoneRel(rel) == nil {
			seen[normalizeRel(rel)] = true
		}
	}
	for _, rel := range remote {
		rel = normalizeRel(rel)
		if rel != "" && validateTombstoneRel(rel) == nil {
			seen[rel] = true
		}
	}
	// Stored and peer-reported roots are excluded from every transfer, so the
	// scan does not read them either.
	detected, err := detectPeerWorktrees(cfg, cfg.LocalPaths.WorkspaceRoot, seen, unjudged)
	if err != nil {
		return nil, err
	}
	for _, rel := range detected {
		// A local worktree whose path cannot be represented exactly in the
		// line-oriented store and rsync filter must stop the run, loudly:
		// silently dropping it would sync the worktree as regular files.
		if err := validateTombstoneRel(rel); err != nil || strings.ContainsAny(rel, "\r\n") {
			return nil, fmt.Errorf("local linked worktree path %q cannot be represented in the peer worktree store; rename it and realign the store by hand", rel)
		}
		seen[rel] = true
	}
	out := make([]string, 0, len(seen))
	for rel := range seen {
		out = append(out, rel)
	}
	sort.Strings(out)
	if unjudged == nil {
		if err := CheckPeerUnscanned(cfg, remoteUnscanned, out); err != nil {
			return nil, err
		}
		// Stop before saving a rule that would block every later run.
		// A named copy checks only the worktrees it can reach.
		if err := checkWorktreeRules(out); err != nil {
			return nil, err
		}
	}
	if persist {
		if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// refreshPeerWorktrees scans again with the first union still protecting both
// Macs. Retire an old spelling only with evidence of a parent rename. A
// missing checkout on its own must never release a sticky exclusion.
func refreshPeerWorktrees(cfg *Config, before, after *remotePeerStatus, renames []NameRename) ([]string, error) {
	if len(cfg.WorktreeExcludes) == 0 {
		return MergePeerWorktreesChecked(cfg, after.Worktrees, after.UnscannedWorktreeDirs, true)
	}
	parents := make(map[string]string)
	for _, move := range renames {
		parents[move.OldRel] = move.NewRel
	}
	wasRemote, nowRemote := map[string]bool{}, map[string]bool{}
	for _, rel := range before.Worktrees {
		wasRemote[normalizeRel(rel)] = true
	}
	for _, rel := range after.Worktrees {
		nowRemote[normalizeRel(rel)] = true
	}
	unchecked := slices.Concat(before.UnscannedWorktreeDirs, after.UnscannedWorktreeDirs)
	root := cfg.LocalPaths.WorkspaceRoot
	var relocated []string
	retired := map[string]bool{}
	for _, old := range cfg.WorktreeExcludes {
		if NFDPathNormalized(parentRel(old)) {
			continue
		}
		// A rule can hide the new parent from the scan. Follow the applied
		// rename to the excluded directory without entering the checkout.
		localMoved := false
		if next := movedWorktree(old, parents); next != old {
			walked, state, _, err := localPeerPathState(root, next)
			if err == nil && state == peerPathDir && walked == next {
				relocated = append(relocated, next)
				localMoved = true
			}
		}
		if nowRemote[old] || (!localMoved && !wasRemote[old]) {
			continue
		}
		// The old rule may itself be what made an incomplete scan safe.
		if slices.ContainsFunc(unchecked, func(dir string) bool {
			dir = normalizeRel(dir)
			return dir == old || strings.HasPrefix(old, dir+"/") || strings.HasPrefix(dir, old+"/")
		}) {
			continue
		}
		// The peer reports live roots, not its rename plan. Require the old
		// and new spellings in successive reports from that same peer.
		if wasRemote[old] {
			remoteMoved := false
			for dir := parentRel(old); dir != ""; dir = parentRel(dir) {
				next := norm.NFD.String(dir) + old[len(dir):]
				if nowRemote[next] && !wasRemote[next] {
					remoteMoved = true
					break
				}
			}
			if !remoteMoved {
				continue
			}
		}
		// A disk may resolve both spellings to one folder. Compare the
		// actual directory entries before dropping either spelling.
		walked, state, listed, err := localPeerPathState(root, old)
		moved := state == peerPathDir && walked != old ||
			state == peerPathSpelling && listed != "" && parentRel(listed) != parentRel(old)
		if err != nil || (state != peerPathMissing && !moved) {
			continue
		}
		retired[old] = true
	}
	known := slices.Concat(after.Worktrees, relocated)
	roots, err := MergePeerWorktreesChecked(cfg, known, after.UnscannedWorktreeDirs, false)
	if err != nil {
		return nil, err
	}
	roots = slices.DeleteFunc(roots, func(rel string) bool { return retired[rel] })
	if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, roots); err != nil {
		return nil, err
	}
	return roots, nil
}

// A skipped child keeps its spelling even when a parent above it moved.
// The deepest applied rename includes all changes to its own parents.
func movedWorktree(rel string, parents map[string]string) string {
	for dir := parentRel(rel); dir != ""; dir = parentRel(dir) {
		if next, ok := parents[dir]; ok {
			return next + rel[len(dir):]
		}
	}
	return rel
}

// rsync can discard a rule with only a warning and list the checkout as
// plain files. Check the escaped rule even for paths kept only in the store.
func checkWorktreeRules(rels []string) error {
	for _, rel := range rels {
		if problem := worktreeRuleProblem(rel); problem != "" {
			return fmt.Errorf("the linked worktree %q %s. If the worktree no longer exists, delete its line from .dotfiles/peer/worktrees.txt on both Macs", rel, problem)
		}
	}
	return nil
}

// MaterializeWorktreesDynFile writes the linked-worktree exclude layer to
// <dir>/worktrees.dyn.conf, one anchored exclude per worktree root. dir is
// the store directory for a real run and a temp directory for a preview,
// matching the other runtime filter layers.
func MaterializeWorktreesDynFile(dir string, rels []string) (string, error) {
	if err := checkWorktreeRules(rels); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating store dir: %w", err)
	}
	out := filepath.Join(dir, localWorktreesDynName)
	var b strings.Builder
	b.WriteString("# Auto-generated by `dot peer sync` — do not edit.\n")
	b.WriteString("# Linked Git worktrees are excluded from peer sync: they are branch\n")
	b.WriteString("# checkouts whose content travels through Git.\n")
	for _, rel := range rels {
		pattern, err := literalRsyncPattern(rel)
		if err != nil {
			return "", fmt.Errorf("writing worktree excludes: %w", err)
		}
		fmt.Fprintf(&b, "/%s\n", pattern)
		// The first rule already covers a folder. rsync drops a rule at the
		// limit with a warning, so the second one is not written there (#855).
		if len(pattern)+2 < rsyncRuleLimit {
			fmt.Fprintf(&b, "/%s/\n", pattern)
		}
	}
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		return "", fmt.Errorf("writing %s: %w", out, err)
	}
	return out, nil
}

// DetectPeerWorktrees is the scan behind the worktree list the other Mac
// reports in its status (#268). The coordinator applies its own filters to
// the transfer, so this side prunes only the code-owned layers both share,
// never its editable ignore.txt: a worktree hidden by a local-only rule would
// go unreported and its content would travel as regular files. For the same
// reason a directory the scan cannot read, or one whose worktree check fails
// for any cause, is reported as unscanned, not judged here: the coordinator
// decides with its filters (CheckPeerUnscanned).
//
// listUnscanned says whether the caller passes that list on. One that does
// not (a person at a terminal, a coordinator older than the field) would read
// the worktree list as complete, so for it every unscanned directory is an
// error that names the file and the fix; the refusal of CheckPeerUnscanned
// sends a person here for exactly that.
func DetectPeerWorktrees(cfg *Config, root string, listUnscanned bool) (found, unscanned []string, err error) {
	volatile := peerVolatilePatterns(cfg)
	var causes []error
	found, err = detectLinkedWorktrees(root, func(rel string) bool {
		return isAlwaysExcluded(rel) || matchesAny(volatile, rel, true)
	}, "", func(rel string, cause error) {
		unscanned = append(unscanned, rel)
		causes = append(causes, cause)
	})
	if err == nil && !listUnscanned {
		err = errors.Join(causes...)
	}
	return found, unscanned, err
}

// NamedPeerScan is what `dot peer status --json` adds to its answer when the
// request names paths (PeerStatusNamedEnv, #855). The named copy opens folders
// that DetectPeerWorktrees never enters, so it asks for a scan of its own.
type NamedPeerScan struct {
	// NamedPathWorktrees are readable worktrees at or above a named path
	// below a failed check. An older peer supplies no such evidence.
	NamedPathWorktrees []string `json:"namedPathWorktrees,omitempty"`
	// NamedSpellingWorktrees are worktrees at or above a named path in
	// another spelling. An empty list confirms that every spelling was
	// checked. A peer that checks only exact names omits the field.
	NamedSpellingWorktrees []string `json:"namedSpellingWorktrees"`
	// NamedFoldersScanned are the names that are folders on that Mac. The list
	// is written even when it is empty: a missing one is a dot that does not
	// know the request, and its silence says nothing about worktrees.
	NamedFoldersScanned []string `json:"namedFoldersScanned"`
	// NamedFolderWorktrees are the linked worktrees below those folders, also
	// the ones that no rule can name; the coordinator judges them.
	NamedFolderWorktrees []string `json:"namedFolderWorktrees,omitempty"`
	// NamedFolderUnscannedDirs are the folders that the scan could not read or
	// judge. One of them can be a named folder itself.
	NamedFolderUnscannedDirs []string `json:"namedFolderUnscannedDirs,omitempty"`
	// NamedFolderErrors gives the cause and next step for each unscanned
	// folder. Older peers still send and read the list of paths alone.
	NamedFolderErrors map[string]string `json:"namedFolderErrors,omitempty"`
}

// recordNamedFolder adds a worktree (nil cause) or a failed check. JSON
// replaces invalid bytes, so a rule using the decoded name would miss the
// checkout. Report the nearest parent the copy can judge by its exact name.
func (s *NamedPeerScan) recordNamedFolder(rel string, cause error) {
	if !utf8.ValidString(rel) {
		var bad string
		for !utf8.ValidString(rel) {
			bad, rel = rel, parentRel(rel)
		}
		cause = fmt.Errorf("the folder name %q is not valid UTF-8, so rename it", bad)
	}
	if cause == nil {
		s.NamedFolderWorktrees = append(s.NamedFolderWorktrees, rel)
		return
	}
	if s.NamedFolderErrors == nil {
		s.NamedFolderErrors = make(map[string]string)
	}
	if _, seen := s.NamedFolderErrors[rel]; !seen {
		s.NamedFolderUnscannedDirs = append(s.NamedFolderUnscannedDirs, rel)
		s.NamedFolderErrors[rel] = cause.Error()
	}
}

// namedPathWorktrees walks the parts of each name as the disk lists them.
// A case-sensitive disk can have both Parent and parent. Either can hold a
// matching checkout, even when the regular scan skips both (#878). Only the
// exact folder is opened for the subsequent scan of the contents to copy.
func namedPathWorktrees(root string, names, unscanned []string) *NamedPeerScan {
	scan := &NamedPeerScan{NamedFoldersScanned: []string{}, NamedSpellingWorktrees: []string{}}
	var walk func(parent, rest string, exact bool)
	walk = func(parent, rest string, exact bool) {
		dir := filepath.Join(root, filepath.FromSlash(parent))
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !notThere(err) {
				scan.recordNamedFolder(parent, worktreeCheckError(dir, err, "fix its permissions (chmod u+rx)"))
			}
			return
		}
		part, tail, more := strings.Cut(rest, "/")
		key := oneNameKey(part)
		for _, entry := range entries {
			if !entry.IsDir() || oneNameKey(entry.Name()) != key {
				continue // includes links, even in an exact parent
			}
			rel := filepath.ToSlash(filepath.Join(parent, entry.Name()))
			same := exact && entry.Name() == part
			if !same {
				linked, err := isLinkedWorktreeDir(filepath.Join(dir, entry.Name()))
				if err != nil || !utf8.ValidString(rel) {
					scan.recordNamedFolder(rel, err)
					continue
				}
				if linked {
					scan.NamedSpellingWorktrees = append(scan.NamedSpellingWorktrees, rel)
					continue
				}
			} else if underTrackedEntry(parent, unscanned) {
				// Only a positive exact match below a failed check lets
				// the named copy through that check (#873).
				if linked, _ := isLinkedWorktreeDir(filepath.Join(dir, entry.Name())); linked {
					scan.NamedPathWorktrees = append(scan.NamedPathWorktrees, rel)
				}
			}
			if more {
				walk(rel, tail, same)
			} else if same {
				scan.NamedFoldersScanned = append(scan.NamedFoldersScanned, rel)
			}
		}
	}
	for _, name := range names {
		walk("", name, true)
	}
	slices.Sort(scan.NamedPathWorktrees)
	scan.NamedPathWorktrees = slices.Compact(scan.NamedPathWorktrees)
	slices.Sort(scan.NamedSpellingWorktrees)
	scan.NamedSpellingWorktrees = slices.Compact(scan.NamedSpellingWorktrees)
	return scan
}

// DetectNamedPeerWorktrees answers request, the value of PeerStatusNamedEnv, or
// returns nil without one. It follows no rule, neither the editable ones nor the
// fixed ones: only the coordinator knows what its copy leaves out. It stops at
// each worktree it finds, except at a named folder that is a worktree itself.
func DetectNamedPeerWorktrees(root, request string, unscanned ...string) (*NamedPeerScan, error) {
	if request == "" {
		return nil, nil
	}
	if err := checkPeerWorkspaceRoot(root); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal([]byte(request), &names); err != nil || names == nil || !utf8.ValidString(request) {
		return nil, fmt.Errorf("invalid list of named folders in %s; update dot on both machines and retry", PeerStatusNamedEnv)
	}
	for _, name := range names {
		if err := validateTombstoneRel(name); err != nil {
			return nil, fmt.Errorf("invalid named folder in %s: %w; update dot on both machines and retry", PeerStatusNamedEnv, err)
		}
	}
	scan := namedPathWorktrees(root, names, unscanned)
	for _, name := range scan.NamedFoldersScanned {
		dir := filepath.Join(root, filepath.FromSlash(name))
		found, err := detectLinkedWorktrees(dir, nil, "", func(rel string, cause error) {
			scan.recordNamedFolder(name+"/"+rel, cause)
		})
		if err != nil {
			scan.recordNamedFolder(name, err)
		}
		for _, rel := range found {
			scan.recordNamedFolder(name+"/"+rel, nil)
		}
	}
	// One name can lie inside another.
	slices.Sort(scan.NamedFolderWorktrees)
	scan.NamedFolderWorktrees = slices.Compact(scan.NamedFolderWorktrees)
	slices.Sort(scan.NamedFolderUnscannedDirs)
	return scan, nil
}

// CheckPeerUnscanned accepts the directories the other Mac could not read or
// judge during its worktree scan only when this Mac's filters, or a known
// worktree root, keep them and everything beneath them out of the transfer.
// Any other one could hide a worktree that would then travel as regular
// files. The cause stays on the other Mac: the refusal names the command that
// prints it there (DetectPeerWorktrees without the list).
func CheckPeerUnscanned(cfg *Config, unscanned, known []string) error {
	if len(unscanned) == 0 {
		return nil
	}
	skip, err := peerScanSkip(cfg)
	if err != nil {
		return err
	}
	roots := map[string]bool{}
	for _, rel := range known {
		roots[normalizeRel(rel)] = true
	}
	for _, rel := range unscanned {
		rel = normalizeRel(rel)
		excluded := false
		for prefix := rel; prefix != "" && !excluded; prefix = parentRel(prefix) {
			excluded = roots[prefix] || skip(prefix)
		}
		if !excluded {
			where := "the peer ignore.txt"
			if cfg.IgnoreFile != "" {
				where = cfg.IgnoreFile
			}
			// The run ends here and asks for an edit; a retry must see it.
			cfg.forgetExcludeRules()
			return fmt.Errorf("the peer could not check %s for linked worktrees; run `dot peer status --json` on the peer, which names the file it cannot read and the fix (most often a permission: chmod u+rx for a folder, chmod u+r for a .git file), or exclude %s from peer sync in %s on this Mac", rel, rel, where)
		}
	}
	return nil
}

func parentRel(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return ""
}

// detectPeerWorktrees also prunes the already known worktree roots.
func detectPeerWorktrees(cfg *Config, root string, known map[string]bool, unjudged func(rel string, cause error)) ([]string, error) {
	skip, err := peerScanSkip(cfg)
	if err != nil {
		return nil, err
	}
	return detectLinkedWorktrees(root, func(rel string) bool { return known[rel] || skip(rel) }, cfg.IgnoreFile, unjudged)
}

// peerScanSkip reports the directories a peer transfer excludes: the Go twin
// of the filter chain plus the code-owned volatile layer that precedes it.
// The worktree scan prunes them, so it never reads a tree nothing will sync.
func peerScanSkip(cfg *Config) (func(rel string) bool, error) {
	filter, err := newSyncFilter(cfg, strings.TrimRight(cfg.MirrorPath, "/"))
	if err != nil {
		return nil, fmt.Errorf("loading peer filters: %w", err)
	}
	volatile := peerVolatilePatterns(cfg)
	return func(rel string) bool {
		return matchesAny(volatile, rel, true) || filter.shouldSkip("", rel, true)
	}, nil
}

// peerVolatilePatterns is the code-owned volatile exclude layer as patterns.
func peerVolatilePatterns(cfg *Config) []excludePattern {
	var out []excludePattern
	for _, arg := range peerVolatileExcludeArgs(cfg) {
		out = append(out, excludePattern{raw: strings.TrimPrefix(arg, "--exclude=")})
	}
	return out
}

func matchesAny(patterns []excludePattern, rel string, isDir bool) bool {
	for _, p := range patterns {
		if p.matches(rel, isDir) {
			return true
		}
	}
	return false
}

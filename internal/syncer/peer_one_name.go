package syncer

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// rootFixedNames are the folders at the workspace root that no peer run
// carries. .git and worktreeRoots are the names that none carries at any depth.
var rootFixedNames = []string{".dotfiles", conflictsDirName, "inbox/gdrive"}

// Where the plain path of a refusal is.
const (
	onThisMac  = "on this Mac"
	onOtherMac = "on the other Mac"
)

// oneNameCheck finds the paths of a sender that a receiver could keep as one
// name with something that the rules leave out. A rule matches the exact bytes
// of the sender's path, so a plain folder run/feature travels past the rule for
// the worktree run/Feature, and a disk that ignores letter case writes it into
// the checkout (#858). For a named copy both Macs also check each part of the
// path for worktrees hidden from the regular scan (#878).
type oneNameCheck struct {
	worktrees map[string][]string // the spellings of a worktree by the key of its path
	above     map[string]bool     // the keys of the folders around a worktree
	keys      map[string]string   // the key of each part seen
	unchecked map[string]string   // see newOneNameCheck
}

// newOneNameCheck takes the known worktrees, and the folders that no scan could
// check for one, each with the Mac it is on. Such a folder may be a worktree or
// hold one, so it counts as one here.
func newOneNameCheck(worktrees []string, unchecked map[string]string) *oneNameCheck {
	c := &oneNameCheck{worktrees: map[string][]string{}, above: map[string]bool{}, keys: map[string]string{}, unchecked: unchecked}
	for _, rel := range slices.Concat(worktrees, slices.Sorted(maps.Keys(unchecked))) {
		key := c.key(rel)
		c.worktrees[key] = append(c.worktrees[key], rel)
		for i, r := range key {
			if r == '/' {
				c.above[key[:i]] = true
			}
		}
	}
	return c
}

// key is the oneNameKey of each part of rel.
func (c *oneNameCheck) key(rel string) string {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		key, ok := c.keys[part]
		if !ok {
			key = oneNameKey(part)
			c.keys[part] = key
		}
		parts[i] = key
	}
	return strings.Join(parts, "/")
}

// worktree returns the part of rel that is one name with a worktree in another
// spelling, and that worktree. A part may have the spelling of one worktree and
// meet another: the stored list keeps the entry of one that is gone.
func (c *oneNameCheck) worktree(rel string) (plain, worktree string) {
	key := ""
	for at := 0; at < len(rel); at++ {
		part, _, _ := strings.Cut(rel[at:], "/")
		key = strings.TrimPrefix(key+"/"+c.key(part), "/")
		at += len(part)
		for _, known := range c.worktrees[key] {
			if known != rel[:at] {
				return rel[:at], known
			}
		}
		if !c.above[key] {
			break
		}
	}
	return "", ""
}

// below reports whether a worktree lies inside the folder rel, in any spelling.
func (c *oneNameCheck) below(rel string) bool { return c.above[c.key(rel)] }

// fixed returns the part of rel that is one name with a name that every peer
// run leaves out, in another spelling than the rules of the regular sync have.
func (c *oneNameCheck) fixed(rel string) (plain, name string) {
	key := c.key(rel)
	in := func(from int, name string) bool {
		rest, ok := strings.CutPrefix(key[from:], name)
		return ok && (rest == "" || rest[0] == '/')
	}
	spelled := func(from int, name string) (string, bool) {
		first := strings.Count(key[:from], "/")
		parts := strings.Split(rel, "/")[:first+strings.Count(name, "/")+1]
		return strings.Join(parts, "/"), strings.Join(parts[first:], "/") != name
	}
	for _, name := range rootFixedNames {
		if in(0, name) {
			if plain, other := spelled(0, name); other {
				return plain, name
			}
		}
	}
	for from := 0; from < len(key); {
		// Every name that is fixed at any depth starts with a dot.
		if key[from] == '.' {
			for _, name := range append([]string{".git"}, worktreeRoots...) {
				if in(from, name) {
					if plain, other := spelled(from, name); other {
						return plain, name
					}
				}
			}
		}
		next := strings.IndexByte(key[from:], '/')
		if next < 0 {
			break
		}
		from += next + 1
	}
	return "", ""
}

// refuseWorktree stops a run that would carry rel, a path of the Mac named by
// where, into a checkout.
func (c *oneNameCheck) refuseWorktree(rel, where string) error {
	plain, worktree := c.worktree(rel)
	if plain == "" {
		return nil
	}
	if err := c.refuseUnchecked(plain, where, worktree); err != nil {
		return err
	}
	return fmt.Errorf("%q %s and the linked worktree %q are one name on a disk that ignores letter case or Unicode form, so a copy could write into the checkout; rename one of the two, or leave %q out in the peer profile's ignore.txt; if the worktree no longer exists, delete its line from the peer profile's worktrees.txt on both Macs", plain, where, worktree, plain)
}

// refuseUnchecked is the refusal for a folder that no scan could check.
func (c *oneNameCheck) refuseUnchecked(plain, where, folder string) error {
	on := c.unchecked[folder]
	if on == "" {
		return nil
	}
	return fmt.Errorf("%q %s and the folder %q %s are one name on a disk that ignores letter case or Unicode form, and that folder could not be checked for worktrees, so a copy could write into a checkout; fix its permissions (chmod u+rx for a folder, chmod u+r for its .git file), or rename one of the two, then retry", plain, where, folder, on)
}

// refuseOneNamePlan checks the files of both Macs before the regular sync plans
// with them, each name as its Mac listed it: those are the names that the run
// carries. In a workspace with the NFD marker a real run renames before it
// lists; a diff and a preview do not, and can refuse a name that the rename
// would take away (#880). Nothing here guesses at the rename: it skips what the
// rules leave out, so a guess can miss the name that meets a worktree.
func refuseOneNamePlan(cfg *Config, local, remote PeerSnapshot) error {
	c := newOneNameCheck(cfg.WorktreeExcludes, nil)
	for _, side := range []struct {
		where string
		files PeerSnapshot
	}{{onThisMac, local}, {onOtherMac, remote}} {
		for _, rel := range slices.Sorted(maps.Keys(side.files)) {
			if err := c.refuseWorktree(rel, side.where); err != nil {
				return err
			}
			if plain, name := c.fixed(rel); plain != "" {
				return fmt.Errorf("%q %s is one name with %q on a disk that ignores letter case or Unicode form, and peer sync never copies %q; rename it, or leave it out in the peer profile's ignore.txt", plain, side.where, name, name)
			}
		}
	}
	return nil
}

// refuseOneNameNamed checks the names of a named copy on their own. A name in
// the spelling of a worktree asks for that worktree. The Macs were asked for the
// paths before (probePeerPaths), so the refusal says which one has the name.
func refuseOneNameNamed(cfg *Config, paths []*peerPath, unchecked map[string]string, local, remote *NamedPeerScan) error {
	// Alternate spellings are evidence for refusal only. They must never
	// open a path for a named copy or add a rule to the regular sync.
	var matches []string
	location := map[string]string{}
	causes := map[string]string{}
	for _, side := range []struct {
		where string
		scan  *NamedPeerScan
	}{{onThisMac, local}, {onOtherMac, remote}} {
		if side.scan == nil {
			continue
		}
		for _, rel := range side.scan.NamedSpellingWorktrees {
			matches = append(matches, rel)
			location[rel] = side.where
		}
		for _, rel := range side.scan.NamedFolderUnscannedDirs {
			unchecked[rel] = side.where
			causes[rel] = side.scan.NamedFolderErrors[rel]
		}
	}
	c := newOneNameCheck(append(matches, cfg.WorktreeExcludes...), unchecked)
	for _, p := range paths {
		// A failed listing of an exact parent can hide another spelling
		// of the next part. The probe gives its own permission error when
		// it also finds the path unreadable (checkPeerPath).
		if p.there == peerPathUnreadable {
			continue
		}
		for parent := parentRel(p.rel); ; parent = parentRel(parent) {
			if cause := causes[parent]; cause != "" {
				return fmt.Errorf("could not check every spelling of %q %s. The scan reported %q. Repair that path and retry", p.rel, unchecked[parent], cause)
			}
			if parent == "" {
				break
			}
		}
		if plain, worktree := c.worktree(p.rel); plain != "" {
			var on []string
			for _, side := range []struct{ where, state string }{{onThisMac, p.here}, {onOtherMac, p.there}} {
				if side.state == peerPathDir || side.state == peerPathFile {
					on = append(on, side.where)
				}
			}
			where := strings.Join(on, " and ")
			if where == "" {
				where = "as named"
			}
			if side := location[worktree]; side != "" {
				return fmt.Errorf("%q %s and the linked worktree %q %s are one name on a disk that ignores letter case or Unicode form. To avoid writing into the checkout, rename one of the two or name the worktree exactly", plain, where, worktree, side)
			}
			if unchecked[worktree] != "" {
				if cause := causes[worktree]; cause != "" {
					return fmt.Errorf("%q %s and the folder %q %s are one name on a disk that ignores letter case or Unicode form. That folder could not be checked for worktrees, so nothing was copied. %q. Fix that path or rename one of the two, then retry", plain, where, worktree, unchecked[worktree], cause)
				}
				return c.refuseUnchecked(plain, where, worktree)
			}
			return fmt.Errorf("%q %s and the linked worktree %q are one name on a disk that ignores letter case or Unicode form, so a copy could write into the checkout; rename one of the two; if the worktree no longer exists, delete its line from the peer profile's worktrees.txt on both Macs", plain, where, worktree)
		}
	}
	return nil
}

// refuseOneNameCopies checks what each named folder would carry, in every
// direction of the run and before the first transfer. rsync lists it: a dry run
// with the arguments of the copy into an empty folder, so the list has exactly
// the paths that pass the rules of the copy. Only a folder with a worktree
// below it is listed. worktrees are all that are known, also the ones that the
// copy has no rule for; unchecked is as in newOneNameCheck.
func refuseOneNameCopies(ctx context.Context, probe *exec.Runner, opts PeerSyncOptions, copies []*peerPathCopy, worktrees []string, unchecked map[string]string) error {
	cfg, c := opts.Config, newOneNameCheck(worktrees, unchecked)
	list := func(p *peerPathCopy, from, where string) error {
		empty, err := os.MkdirTemp("", "dot-peer-listing-")
		if err != nil {
			return fmt.Errorf("making the empty folder to list the named folder %q into, so nothing was copied: %w; free disk space on this Mac or make %s writable (TMPDIR sets it), then retry", p.rel, err, os.TempDir())
		}
		defer os.RemoveAll(empty)
		// Not runRsyncOutput: with --verbose it would print the list as a copy.
		// The output holds only records: no statistics and no --progress, and
		// links, special files and devices are listed, not warned about, as in
		// peerInventoryArgs (#523).
		args := slices.DeleteFunc(slices.Clone(p.args), func(a string) bool { return a == "--stats" || a == "--progress" })
		res, err := probe.Run(ctx, cfg.rsyncBin(), append(args, "--dry-run", "--links", "-D", "--super", from, empty+"/")...)
		if err != nil {
			return fmt.Errorf("the named folder %q %s could not be listed, so the copy could write into a worktree and nothing was copied: %w; make every folder in it readable there, or name the folders beside it, then retry", p.rel, where, err)
		}
		names, err := listedNames(res.Stdout)
		if err != nil {
			return fmt.Errorf("the list of the named folder %q %s is damaged, so nothing was copied: %w; run dot peer doctor to compare the rsync of both Macs, then retry", p.rel, where, err)
		}
		for _, rel := range names {
			if err := c.refuseWorktree(rel, where); err != nil {
				return err
			}
		}
		return nil
	}
	for _, p := range copies {
		if !p.isDir() || !c.below(p.rel) {
			continue
		}
		if !opts.PushOnly && p.there != peerPathMissing {
			if err := list(p, cfg.Target.RsyncDest(), onOtherMac); err != nil {
				return err
			}
		}
		if !opts.PullOnly && p.here != peerPathMissing {
			if err := list(p, cfg.LocalPath, onThisMac); err != nil {
				return err
			}
		}
	}
	return nil
}

// listedNames returns the folders and files of a listing in writtenOutFormat.
// Any other line, an empty list and a cut last line are errors: a name that is
// lost could be the one that meets a worktree.
func listedNames(stdout string) ([]string, error) {
	records, whole := strings.CutSuffix(stdout, "\n")
	if !whole {
		return nil, fmt.Errorf("rsync output of %d bytes without an end of line", len(stdout))
	}
	var names []string
	for _, line := range strings.Split(records, "\n") {
		rest, tagged := strings.CutPrefix(line, "@@written ")
		item, name, ok := strings.Cut(rest, " ")
		// An item has eleven letters. The second one is the type: file, directory,
		// link, device, special. A directory, and only a directory, ends in "/".
		if !tagged || !ok || len(item) != 11 || name == "" || !strings.ContainsRune("fdLDS", rune(item[1])) || (item[1] == 'd') != strings.HasSuffix(name, "/") {
			return nil, fmt.Errorf("unexpected rsync output %q", line)
		}
		if item[1] == 'f' || item[1] == 'd' {
			names = append(names, normalizeRel(unescapeRsyncName(name)))
		}
	}
	slices.Sort(names)
	return names, nil
}

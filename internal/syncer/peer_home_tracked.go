package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

const (
	homeBaselineName       = "baseline-home.manifest"
	homeBaselineTargetName = "baseline-home.peer-target"

	// homeConflictDirName is the quarantine root under each home for tracked
	// host paths. It is deliberately not conflictsDirName: the workspace
	// conflict tree lives under the synced root, while home paths are synced
	// against $HOME itself, where a ".sync-conflicts" sibling would sit next
	// to the user's Documents. PeerHomeConflictRoot is its remote spelling.
	homeConflictDirName = ".dot-peer-conflicts"

	// homeConflictSubFromPeer is the backup subdirectory for tracked home
	// payloads. One name serves both directions: from the receiver's side the
	// losing or deleted payload was removed because its peer changed.
	homeConflictSubFromPeer = "from-peer"
)

const peerHomeSecretRel = ".agenthub/suite/secrets"

// peerHomeSkippedRels are host paths no pass carries even when a listed
// entry covers them. Each Mac downloads ~/.claude/skills/synced from the
// Claude account on its own, so both copies change independently and every
// download quarantined as a conflict (#533).
var peerHomeSkippedRels = []string{".claude/skills/synced"}

// skippedPeerHomeRel matches the portable ASCII rules used by rsync.
func skippedPeerHomeRel(rel string) bool {
	return underTrackedEntry(peerHomeASCIILower(rel), peerHomeSkippedRels)
}

func peerHomeSkippedRoot(rel string) string {
	rel = peerHomeASCIILower(rel)
	for _, root := range peerHomeSkippedRels {
		if underTrackedEntry(rel, []string{root}) {
			return root
		}
	}
	return ""
}

func peerHomeSelectionSkippedRoot(home, rel string) string {
	if root := peerHomeSkippedRoot(rel); root != "" {
		return root
	}
	selected := resolvePeerHomeSelection(filepath.Join(home, rel))
	for _, excluded := range peerHomeSkippedRels {
		root := resolvePeerHomeSelection(filepath.Join(home, excluded))
		if peerHomePathWithin(selected, root) {
			return excluded
		}
	}
	return ""
}

func peerHomeASCIILower(rel string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return unicode.ToLower(r)
		}
		return r
	}, rel)
}

// resolvePeerHomeSelection follows the existing part of a selection even
// when a leaf is missing. The remaining components stay relative to the
// resolved directory, which may have a different depth from the selection.
func resolvePeerHomeSelection(abs string) string {
	resolved, _ := resolvePeerHomeSelectionChecked(abs)
	return resolved
}

func resolvePeerHomeSelectionChecked(abs string) (string, error) {
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(abs)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(abs)
		if !os.IsNotExist(err) || parent == abs {
			return "", err
		}
		missing = append(missing, filepath.Base(abs))
		abs = parent
	}
}

// peerHomePathWithin compares resolved paths and also checks directory
// identity, since resolving a symlink need not change the spelling of a
// case or Unicode alias on the local volume.
func peerHomePathWithin(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	target, err := os.Stat(root)
	if err != nil || !target.IsDir() {
		return false
	}
	for {
		if info, err := os.Stat(path); err == nil && info.IsDir() && os.SameFile(info, target) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

// peerHomeSelectionExclusion protects direct aliases and selections inside
// excluded host paths. Fold-equivalent names also stay excluded when they
// might resolve together on the peer only.
func peerHomeSelectionExclusion(home string) func(rel string) bool {
	resolved := make(map[string]string, len(peerHomeSkippedRels))
	for _, excluded := range peerHomeSkippedRels {
		resolved[excluded] = resolvePeerHomeSelection(filepath.Join(home, excluded))
	}
	return func(rel string) bool {
		if skippedPeerHomeRel(rel) {
			return true
		}
		for _, excluded := range peerHomeSkippedRels {
			depth := strings.Count(excluded, "/") + 1
			parts := strings.SplitN(rel, "/", depth+1)
			if len(parts) >= depth && strings.EqualFold(strings.Join(parts[:depth], "/"), excluded) {
				return true
			}
		}
		path := resolvePeerHomeSelection(filepath.Join(home, rel))
		for _, root := range resolved {
			if peerHomePathWithin(path, root) {
				return true
			}
		}
		return false
	}
}

// peerHomeExcludedAncestorAdvice refuses a covering alias that can change
// the prefix rsync sees. A canonical directory is a safe replacement only
// if neither it nor any of its parents is a symlink.
func peerHomeExcludedAncestorAdvice(home, rel string) (string, string) {
	selected := resolvePeerHomeSelection(filepath.Join(home, rel))
	for _, excluded := range peerHomeSkippedRels {
		root := resolvePeerHomeSelection(filepath.Join(home, excluded))
		covers := peerHomePathWithin(root, selected)
		for ancestor := filepath.Dir(excluded); ancestor != "."; ancestor = filepath.Dir(ancestor) {
			if peerHomeASCIILower(rel) == ancestor {
				// The portable filters already cover this spelling.
				return "", ""
			}
			canonical := filepath.Join(home, ancestor)
			if !strings.EqualFold(rel, ancestor) && !peerHomePathWithin(resolvePeerHomeSelection(canonical), selected) {
				continue
			}
			covers = true
			info, err := os.Lstat(canonical)
			if (os.IsNotExist(err) || (err == nil && info.IsDir())) &&
				validatePeerHomeAncestors(home, []string{ancestor}) == nil &&
				(strings.EqualFold(rel, ancestor) || peerHomePathWithin(selected, resolvePeerHomeSelection(canonical))) {
				return excluded, fmt.Sprintf("replace that entry with %q to sync the other paths safely", ancestor)
			}
		}
		if covers {
			if physical, err := filepath.Rel(resolvePeerHomeSelection(home), root); err == nil &&
				physical != "." && physical != ".." && !strings.HasPrefix(physical, "../") {
				return excluded, fmt.Sprintf("list the sibling paths you want to sync individually, outside %q", physical)
			}
			return excluded, "list the sibling paths you want to sync individually, outside the excluded directory"
		}
	}
	return "", ""
}

// PeerSkippedHomePaths reports physical roots that can be used as filters.
// The second result indicates that selections need checking against this
// home's aliases, including a covering .agenthub host-path entry.
func PeerSkippedHomePaths(home string) ([]string, bool) {
	paths, roots, err := peerHomeExclusionRoots(home)
	needed := len(roots) != 0 || err != nil
	if !needed {
		if _, err := os.Lstat(filepath.Join(home, ".agenthub")); !os.IsNotExist(err) {
			needed = true
		}
	}
	return paths, needed
}

func peerHomeExclusionRoots(home string) (paths, roots []string, err error) {
	physicalHome, err := resolvePeerHomeSelectionChecked(home)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot resolve the home directory for protected host-path exclusions: %w; check the home path and its permissions, then retry", err)
	}
	for _, excluded := range peerHomeSkippedRels {
		root, err := resolvePeerHomeSelectionChecked(filepath.Join(home, excluded))
		if err != nil {
			if excluded == ".claude/skills/synced" {
				return paths, roots, fmt.Errorf("cannot resolve the synced skills root %q: %w; check its links and permissions, then retry", excluded, err)
			}
			return paths, roots, fmt.Errorf("cannot resolve the protected host path %q: %w; check its links and permissions, then retry", excluded, err)
		}
		rel, err := filepath.Rel(physicalHome, root)
		if err == nil && rel == excluded {
			// Without the top-level directory no alternate spelling can
			// traverse it. Check even when the protected path does not exist:
			// a push could create it through another spelling of its parent.
			top, _, _ := strings.Cut(excluded, "/")
			if _, err := os.Lstat(filepath.Join(home, top)); os.IsNotExist(err) {
				continue
			}
		}
		roots = append(roots, root)
		if err == nil && utf8.ValidString(rel) && !skippedPeerHomeRel(rel) {
			if _, err := literalRsyncPattern(rel); err == nil {
				paths = append(paths, rel)
			}
		}
	}
	return paths, roots, nil
}

// PeerHomeSelectionSkips translates resolved protected roots into filters
// relative to the selected paths on this machine.
func PeerHomeSelectionSkips(home string, entries []string) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	paths, roots, err := peerHomeExclusionRoots(home)
	if err != nil {
		return nil, err
	}
	type selectionRoot struct {
		path   string
		always bool
	}
	selectionRoots := make([]selectionRoot, 0, len(roots)+1)
	for _, root := range roots {
		selectionRoots = append(selectionRoots, selectionRoot{path: root, always: true})
	}
	secretRoot, err := resolvePeerHomeSelectionChecked(filepath.Join(home, peerHomeSecretRel))
	if err != nil && !errors.Is(err, syscall.ENOTDIR) {
		return nil, fmt.Errorf("cannot resolve the peer secrets path %q: %w; check its links and permissions, then retry", peerHomeSecretRel, err)
	}
	if err == nil {
		selectionRoots = append(selectionRoots, selectionRoot{path: secretRoot})
	}
	if len(selectionRoots) == 0 {
		return nil, nil
	}
	var skips []string
	for _, entry := range entries {
		rel := strings.TrimSuffix(entry, "/")
		if _, err := literalRsyncPattern(rel); err != nil {
			return nil, fmt.Errorf("invalid peer home selection: %w; check the home-path lists and retry", err)
		}
		selected, err := resolvePeerHomeSelectionChecked(filepath.Join(home, rel))
		if errors.Is(err, syscall.ENOTDIR) {
			// A non-directory parent cannot lead into a protected tree.
			// Leave the selection in place so rsync reports the conflict.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot resolve listed entry %q: %w; check its links and permissions, or list sibling paths individually, then retry", rel, err)
		}
		for _, protected := range selectionRoots {
			root := protected.path
			selectedInside := peerHomePathWithin(selected, root)
			rootInsideSelected := peerHomePathWithin(root, selected)
			if protected.always {
				if !selectedInside && !rootInsideSelected {
					continue
				}
			} else {
				// An explicit entry at or below the store is the opt-in. A
				// covering entry gets a relative exclusion for the store.
				if selectedInside || !rootInsideSelected {
					continue
				}
			}
			alias := rel
			if !selectedInside {
				// Walk by identity so the selected prefix can have a
				// different spelling from the one in the resolved root.
				var suffix string
				for path := root; !peerHomePathWithin(selected, path); path = filepath.Dir(path) {
					if filepath.Dir(path) == path {
						return nil, fmt.Errorf("protected host path changed while checking %q; verify the links and retry", rel)
					}
					suffix = filepath.Join(filepath.Base(path), suffix)
				}
				alias = filepath.Join(rel, suffix)
			}
			if protected.always && peerHomePathSkipped(alias, paths) {
				continue
			}
			if !utf8.ValidString(alias) {
				return nil, fmt.Errorf("protected host-path exclusion alias %q is not valid UTF-8; rename the path or list sibling paths individually", alias)
			}
			if _, err := literalRsyncPattern(alias); err != nil {
				return nil, fmt.Errorf("cannot exclude a protected host path under %q: %w; list the sibling paths individually with dot peer home-paths set or dot peer home-paths tracked set", rel, err)
			}
			skips = append(skips, alias)
		}
	}
	slices.Sort(skips)
	return slices.Compact(skips), nil
}

// usePeerSkippedHomePaths sets the union only for the lifetime of a run.
func (cfg *Config) usePeerSkippedHomePaths(remote []string) func() {
	local, _ := PeerSkippedHomePaths(cfg.HomeDir())
	cfg.peerSkippedHomePaths = append(local, remote...)
	return func() {
		cfg.peerSkippedHomePaths = nil
		cfg.peerHomeOptInPaths = nil
	}
}

// peerHomePathSkipped keeps configured account-managed roots excluded, then
// lets an explicit asuite secrets selection carve its path out of a covering
// selection's dynamic secrets root.
func peerHomePathSkipped(rel string, extra []string, optIns ...string) bool {
	if skippedPeerHomeRel(rel) {
		return true
	}
	rel = peerHomeASCIILower(rel)
	skipped := false
	for _, root := range extra {
		root = peerHomeASCIILower(root)
		if rel == root || strings.HasPrefix(rel, root+"/") {
			skipped = true
			for _, optIn := range optIns {
				optIn = peerHomeASCIILower(optIn)
				if rel == optIn || strings.HasPrefix(rel, optIn+"/") || strings.HasPrefix(optIn, rel+"/") {
					return false
				}
			}
		}
	}
	return skipped
}

// peerHomeSkipExcludes spells explicit opt-in includes before always-skipped
// roots and the current run's covering-selection filters as rsync rules
// anchored at the home transfer root. The exclusions cover the exact path,
// whatever its type, and every descendant, since a path listed directly in
// --files-from is not reached through its parent. Each letter matches either
// case, as above.
func peerHomeSkipExcludes(extra []string, optIns ...string) []string {
	var out []string
	// Put explicit opt-ins first so they override the covering store exclude.
	// Include every ancestor directory so rsync can reach a selected leaf,
	// then include the selected path and its subtree. For a file or link the
	// subtree pattern has no effect; for a selected directory it carries the
	// whole explicitly opted-in tree.
	for _, rel := range optIns {
		rel = strings.TrimSuffix(filepath.ToSlash(rel), "/")
		parts := strings.Split(rel, "/")
		for i := 1; i < len(parts); i++ {
			pattern, err := peerHomeCaseFoldPattern(strings.Join(parts[:i], "/"))
			if err == nil {
				out = append(out, "--include=/"+pattern+"/")
			}
		}
		pattern, err := peerHomeCaseFoldPattern(rel)
		if err != nil {
			continue
		}
		out = append(out, "--include=/"+pattern, "--include=/"+pattern+"/**")
	}
	roots := append(append([]string{}, peerHomeSkippedRels...), extra...)
	for _, rel := range roots {
		pattern, err := peerHomeCaseFoldPattern(rel)
		if err != nil {
			continue
		}
		out = append(out, "--exclude=/"+pattern, "--exclude=/"+pattern+"/**")
	}
	return out
}

func peerHomeCaseFoldPattern(rel string) (string, error) {
	pattern, err := literalRsyncPrefix(rel)
	if err != nil {
		return "", err
	}
	var folded strings.Builder
	for _, r := range pattern {
		if u, l := unicode.ToUpper(r), unicode.ToLower(r); r <= unicode.MaxASCII && u != l {
			folded.WriteString("[" + string(l) + string(u) + "]")
		} else {
			folded.WriteRune(r)
		}
	}
	return folded.String(), nil
}

// peerHomeBaselineFile is the tracked-home baseline inside the peer store,
// kept separate from the workspace baseline so a host-path failure can never
// retire workspace evidence or vice versa.
func peerHomeBaselineFile(paths *LocalPaths) string {
	return filepath.Join(paths.StoreDir, homeBaselineName)
}

func peerHomeBaselineReady(cfg *Config) (bool, error) {
	if cfg.LocalPaths == nil {
		return false, fmt.Errorf("local paths unresolved")
	}
	return baselineMatchesTarget(peerHomeBaselineFile(cfg.LocalPaths), homeBaselineTargetName, cfg.Target.RsyncDest())
}

// commitPeerHomeBaseline records the tracked-home transaction's converged
// snapshot and target provenance. Like the workspace baseline it is written
// only after the complete transaction succeeds; a partial run must leave the
// old baseline in place so held deletes are retried, not forgotten.
func commitPeerHomeBaseline(cfg *Config, snapshot PeerSnapshot) error {
	if cfg == nil || cfg.Profile != PeerProfile || !cfg.Target.IsSSH() {
		return fmt.Errorf("commit peer home baseline: requires SSH peer profile")
	}
	if cfg.LocalPaths == nil {
		return fmt.Errorf("commit peer home baseline: local paths unresolved")
	}
	entries := make(map[string]Fingerprint, len(snapshot))
	for rel, f := range snapshot {
		if err := validateTombstoneRel(rel); err != nil {
			return fmt.Errorf("commit peer home baseline: %w", err)
		}
		if f.Present {
			entries[rel] = f.FP
		}
	}
	baselineFile := peerHomeBaselineFile(cfg.LocalPaths)
	if err := SaveBaselineManifest(baselineFile, entries); err != nil {
		return peerHomeBaselineSaveError(baselineFile, err)
	}
	if err := markBaselineTarget(baselineFile, homeBaselineTargetName, cfg.Target.RsyncDest()); err != nil {
		return peerHomeBaselineSaveError(baselineFile, err)
	}
	return nil
}

// peerHomeBaselineLoadError names the tracked-home manifest that would not
// load and what to do about it (#545).
func peerHomeBaselineLoadError(file string, err error) error {
	return fmt.Errorf("peer tracked home: loading baseline %s: %w; inspect it with `less %s`, or remove it so the next run re-plans from the current trees on both machines (no deletion propagates until a run records a new baseline)", file, err, shellQuote(file))
}

// peerHomeBaselineSaveError names the tracked-home manifest that would not
// be written and what to check (#545).
func peerHomeBaselineSaveError(file string, err error) error {
	return fmt.Errorf("peer tracked home: saving baseline %s: %w; check that you can write to %s and that its disk has free space, then run this again", file, err, filepath.Dir(file))
}

// peerHomeListEntries splits a home-path list into its entries, untrimmed:
// records end at LF or CR, as in rsync's --files-from, and blanks and "#"
// or ";" comments are skipped.
func peerHomeListEntries(body []byte) []string {
	var out []string
	for _, line := range strings.FieldsFunc(string(body), func(r rune) bool { return r == '\n' || r == '\r' }) {
		entry := strings.TrimSpace(line)
		if entry != "" && !strings.HasPrefix(entry, "#") && !strings.HasPrefix(entry, ";") {
			out = append(out, line)
		}
	}
	return out
}

// validatePeerHomeLists reads both host-path lists the way their passes do,
// so an entry either pass would refuse fails before any workspace write. A
// missing list is not an error. The validated entries stay on cfg for the
// rest of the run: a list replaced while the run goes on changes nothing it
// transfers (#545).
func validatePeerHomeLists(cfg *Config) error {
	if cfg.LocalPaths == nil {
		return fmt.Errorf("peer host paths: local paths unresolved")
	}
	cfg.homeLists = nil
	lists := &peerHomeLists{}
	lists.additive, lists.additiveErr = readPeerHomeAdditiveEntries(PeerHomePathsFile(cfg.LocalPaths), cfg.HomeDir())
	if lists.additiveErr != nil && !os.IsNotExist(lists.additiveErr) {
		return lists.additiveErr
	}
	lists.tracked, lists.trackedSelections, lists.trackedErr = readPeerHomeTrackedEntriesWithSelections(PeerHomeTrackedFile(cfg.LocalPaths), cfg.HomeDir())
	if lists.trackedErr != nil && !os.IsNotExist(lists.trackedErr) {
		return lists.trackedErr
	}
	cfg.homeLists = lists
	cfg.peerHomeOptInPaths = peerHomeExplicitAsuiteOptIns(append(append([]string(nil), lists.additive...), lists.trackedSelections...))
	return nil
}

// peerHomeLists is one run's read of both host-path lists. An error is nil
// or the list's not-exist error.
type peerHomeLists struct {
	additive, tracked, trackedSelections []string
	additiveErr, trackedErr              error
}

// peerHomeAdditiveList returns home-paths.txt's entries: the run's validated
// read when there is one, else a fresh read (peer diff, tests).
func peerHomeAdditiveList(cfg *Config) ([]string, error) {
	if cfg.homeLists != nil {
		return cfg.homeLists.additive, cfg.homeLists.additiveErr
	}
	return readPeerHomeAdditiveEntries(PeerHomePathsFile(cfg.LocalPaths), cfg.HomeDir())
}

// PeerHomeSensitiveOverrides reports explicit host-path entries at or below
// the asuite secrets store. A covering entry is filtered and is not an opt-in.
func PeerHomeSensitiveOverrides(cfg *Config) ([]SensitiveOverride, error) {
	if cfg == nil || cfg.Profile != PeerProfile || cfg.LocalPaths == nil {
		return nil, nil
	}
	additive, err := peerHomeAdditiveList(cfg)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	tracked, err := peerHomeTrackedList(cfg)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	seen := make(map[SensitiveOverride]struct{})
	var overrides []SensitiveOverride
	for _, entry := range append(additive, tracked...) {
		entry = strings.TrimSuffix(filepath.ToSlash(entry), "/")
		if !underTrackedEntry(peerHomeASCIILower(entry), []string{peerHomeSecretRel}) {
			continue
		}
		override := SensitiveOverride{AllowPattern: entry, DenyPattern: peerHomeSecretRel}
		if _, ok := seen[override]; ok {
			continue
		}
		seen[override] = struct{}{}
		overrides = append(overrides, override)
	}
	sort.Slice(overrides, func(i, j int) bool {
		return overrides[i].AllowPattern < overrides[j].AllowPattern
	})
	return overrides, nil
}

// PeerSensitiveOverrides combines workspace allow.txt rules with explicit
// peer host-path entries under the asuite secrets store.
func PeerSensitiveOverrides(cfg *Config) ([]SensitiveOverride, error) {
	if cfg == nil {
		return nil, nil
	}
	workspace := SensitiveOverrides(cfg.AllowPatterns)
	host, err := PeerHomeSensitiveOverrides(cfg)
	if err != nil {
		return nil, err
	}
	return mergeSensitiveOverrides(workspace, host), nil
}

// peerHomeTrackedList is peerHomeAdditiveList for home-paths-tracked.txt.
func peerHomeTrackedList(cfg *Config) ([]string, error) {
	if cfg.homeLists != nil {
		return cfg.homeLists.tracked, cfg.homeLists.trackedErr
	}
	return readPeerHomeTrackedEntries(PeerHomeTrackedFile(cfg.LocalPaths), cfg.HomeDir())
}

// validatePeerHomeListRel refuses a list entry that is not a clean
// home-relative path, naming the list to edit.
func validatePeerHomeListRel(list, rel string) error {
	if validateTombstoneRel(rel) != nil || rel != strings.TrimSpace(rel) {
		return fmt.Errorf("%s: %q is not a clean home-relative path; edit the list to spell it like .claude/skills (no leading /, no . or .. segment, no //, no leading or trailing space)", list, rel)
	}
	return nil
}

// ValidatePeerHomePathSelection rejects excluded entries before a setter saves them.
func ValidatePeerHomePathSelection(home, path, content string, tracked bool) error {
	_, err := parsePeerHomeSelection(home, path, content, tracked, true)
	return err
}

func parsePeerHomeSelection(home, path, content string, tracked, rejectExcluded bool) ([]string, error) {
	var lines []string
	if tracked {
		// LF alone ends a tracked record. TrimSpace handles CRLF without
		// treating an interior CR as a separator (#538).
		lines = strings.Split(content, "\n")
	} else {
		lines = peerHomeListEntries([]byte(content))
	}
	skip := peerHomeSelectionExclusion(home)
	var entries []string
	for _, line := range lines {
		if tracked {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			if strings.ContainsRune(line, '\r') {
				return nil, fmt.Errorf("%s: %q contains a carriage return; edit the list to put each path on its own line", path, line)
			}
		}
		rel := strings.TrimSuffix(filepath.ToSlash(line), "/")
		if err := validatePeerHomeListRel(path, rel); err != nil {
			return nil, err
		}
		if skip(rel) {
			if rejectExcluded {
				switch peerHomeSelectionSkippedRoot(home, rel) {
				case ".claude/skills/synced":
					return nil, fmt.Errorf("%s: %q selects excluded account-managed skills; remove it and list only paths outside .claude/skills/synced", path, rel)
				default:
					return nil, fmt.Errorf("%s: %q selects a protected host path; remove it before syncing host paths", path, rel)
				}
			}
			continue
		}
		if root, advice := peerHomeExcludedAncestorAdvice(home, rel); advice != "" {
			switch root {
			case ".claude/skills/synced":
				return nil, fmt.Errorf("%s: %q contains excluded account-managed skills through an alias; %s", path, rel, advice)
			default:
				return nil, fmt.Errorf("%s: %q covers a protected host path; %s", path, rel, advice)
			}
		}
		if tracked {
			line = rel
		}
		entries = append(entries, line)
	}
	return entries, nil
}

func readPeerHomeAdditiveEntries(path, home string) ([]string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parsePeerHomeSelection(home, path, string(body), false, false)
}

func readPeerHomeTrackedEntries(path, home string) ([]string, error) {
	entries, _, err := readPeerHomeTrackedEntriesWithSelections(path, home)
	return entries, err
}

func readPeerHomeTrackedEntriesWithSelections(path, home string) (entries, selections []string, err error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	selections, err = parsePeerHomeSelection(home, path, string(body), true, false)
	if err != nil {
		return nil, nil, err
	}
	// An entry under another entry is already covered by it; kept, its own
	// ancestor check would refuse a covering entry that became a link. Keep
	// explicit asuite entries too: they are carve-outs from a covering
	// selection's secrets exclusion.
	seen := map[string]bool{}
	var kept []string
	for _, entry := range selections {
		if seen[entry] {
			continue
		}
		seen[entry] = true
		if underTrackedEntry(peerHomeASCIILower(entry), []string{peerHomeSecretRel}) {
			kept = append(kept, entry)
			continue
		}
		if i := strings.LastIndex(entry, "/"); i < 0 || !underTrackedEntry(entry[:i], selections) {
			kept = append(kept, entry)
		}
	}
	return kept, selections, nil
}

func peerHomeExplicitAsuiteOptIns(entries []string) []string {
	var optIns []string
	for _, entry := range entries {
		entry = strings.TrimSuffix(filepath.ToSlash(entry), "/")
		if underTrackedEntry(peerHomeASCIILower(entry), []string{peerHomeSecretRel}) {
			optIns = append(optIns, entry)
		}
	}
	sort.Strings(optIns)
	return slices.Compact(optIns)
}

// inventoryPeerHomeTracked walks only the tracked entries under home and
// fingerprints every regular file and symlink beneath them, keyed home-relative. The
// tracked list is the entire filter: no workspace filter chain applies to
// paths outside the workspace. Symlinks are never followed, matching the
// rsync passes' link-preserving treatment of them.
func inventoryPeerHomeTracked(home string, entries []string, dirs map[string]bool, extraSkipped ...string) (PeerSnapshot, error) {
	return inventoryPeerHomeTrackedWithOptIns(home, entries, dirs, extraSkipped, nil)
}

func inventoryPeerHomeTrackedWithOptIns(home string, entries []string, dirs map[string]bool, extraSkipped, optIns []string) (PeerSnapshot, error) {
	home = strings.TrimRight(home, "/")
	rootInfo, err := os.Lstat(home)
	if err != nil {
		return nil, fmt.Errorf("peer home inventory: %w", err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("peer home inventory: home %s is not a directory", home)
	}
	out := PeerSnapshot{}
	addFile := func(abs, rel string) error {
		fp, err := FingerprintFile(abs, FingerprintFast)
		if err != nil {
			return err
		}
		out[rel] = PeerFile{Present: true, FP: fp}
		return nil
	}
	for _, entry := range entries {
		if peerHomePathSkipped(entry, extraSkipped, optIns...) {
			continue
		}
		if err := validatePeerHomeAncestors(home, []string{entry}); err != nil {
			return nil, err
		}
		abs := filepath.Join(home, filepath.FromSlash(entry))
		info, err := os.Lstat(abs)
		if os.IsNotExist(err) {
			// Same rule as the transfer's --ignore-missing-args: a shared list
			// names paths that legitimately exist on one machine only.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("peer home inventory: %w", err)
		}
		if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			if err := addFile(abs, entry); err != nil {
				return nil, fmt.Errorf("peer home inventory: %w", err)
			}
			continue
		}
		if !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				// Skipping an unreadable subtree would make every file beneath
				// it look deleted. Fail closed, as ComputeTombstones does.
				return walkErr
			}
			rel, err := filepath.Rel(home, p)
			if err != nil {
				return err
			}
			rel = normalizeRel(rel)
			// The quarantine root lives under home; syncing it would quarantine
			// the quarantine on every run.
			if rel == homeConflictDirName || strings.HasPrefix(rel, homeConflictDirName+"/") || peerHomePathSkipped(rel, extraSkipped, optIns...) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if dirs != nil {
					dirs[rel] = true
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
				return nil
			}
			return addFile(p, rel)
		})
		if err != nil {
			return nil, fmt.Errorf("peer home inventory: scanning %s: %w", entry, err)
		}
	}
	return out, nil
}

// computeHomeTombstones diffs the tracked-home snapshot against the home
// baseline. Baseline keys outside the CURRENT tracked entries are not
// deletions: an entry the operator removed from the list retires quietly at
// the next baseline commit, it must not delete the peer's files.
func computeHomeTombstones(snapshot PeerSnapshot, baseline map[string]Fingerprint, entries []string) ([]string, error) {
	var out []string
	for rel := range baseline {
		if err := validateTombstoneRel(rel); err != nil {
			return nil, fmt.Errorf("compute home tombstones: %w", err)
		}
		if f, ok := snapshot[rel]; ok && f.Present {
			continue
		}
		if !underTrackedEntry(rel, entries) {
			continue
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

func underTrackedEntry(rel string, entries []string) bool {
	for _, entry := range entries {
		if rel == entry || strings.HasPrefix(rel, entry+"/") {
			return true
		}
	}
	return false
}

// Leaf links are payloads; a link in any parent would escape the home tree.
// Missing parents are legitimate creates/deletes and stop this walk.
// ponytail: known ceiling. See docs/CEILINGS.md (tracked-home directory mutation window).
func validatePeerHomeAncestors(home string, rels []string) error {
	for _, rel := range rels {
		if err := validateTombstoneRel(rel); err != nil {
			return err
		}
		parts := strings.Split(rel, "/")
		path := home
		for _, part := range parts[:len(parts)-1] {
			path = filepath.Join(path, part)
			info, err := os.Lstat(path)
			if os.IsNotExist(err) {
				break
			}
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("%w: peer home path %q: %w %s", errPeerHomeTransition, rel, errPeerHomeAncestor, path)
			}
		}
	}
	return nil
}

const homeAncestorsPreflightScript = `set -eu
for rel do
  parent=${rel%/*}
  [ "$parent" != "$rel" ] || continue
  while :; do
    path=$HOME/$parent
    if [ -L "$path" ] || { [ -e "$path" ] && [ ! -d "$path" ]; }; then
      echo "unsafe peer home ancestor: $path" >&2
      exit 43
    fi
    next=${parent%/*}
    [ "$next" != "$parent" ] || break
    parent=$next
  done
done`

// Bound the single remote-command argument well below platform argv limits.
// Siblings share the same ancestor check, so send only one representative.
const peerHomePreflightCommandLimit = 32 * 1024

func peerHomeAncestorCommands(rels []string) ([]string, error) {
	prefix := "sh -c " + shellQuote(homeAncestorsPreflightScript) + " sh"
	command := prefix
	seen := map[string]bool{}
	var commands []string
	for _, rel := range rels {
		if err := validateTombstoneRel(rel); err != nil {
			return nil, err
		}
		separator := strings.LastIndexByte(rel, '/')
		if separator < 0 || seen[rel[:separator]] {
			continue
		}
		seen[rel[:separator]] = true
		argument := " " + shellQuote(rel)
		if len(prefix)+len(argument) > peerHomePreflightCommandLimit {
			return nil, fmt.Errorf("peer home ancestor preflight: path %q exceeds command limit", rel)
		}
		if len(command)+len(argument) > peerHomePreflightCommandLimit {
			commands = append(commands, command)
			command = prefix
		}
		command += argument
	}
	if command != prefix {
		commands = append(commands, command)
	}
	return commands, nil
}

func preflightPeerHomeAncestors(ctx context.Context, runner *exec.Runner, cfg *Config, rels []string) error {
	commands, err := peerHomeAncestorCommands(rels)
	if err != nil {
		return err
	}
	for _, command := range commands {
		if err := runPeerHomePreflight(ctx, runner, cfg, command); err != nil {
			var cmdErr *exec.CmdError
			if errors.As(err, &cmdErr) && cmdErr.ExitCode == 43 {
				return fmt.Errorf("%w: peer home ancestor preflight: %w: %w", errPeerHomeTransition, errPeerHomeAncestor, err)
			}
			return fmt.Errorf("peer home ancestor preflight: %w", err)
		}
	}
	return nil
}

// Bound both connection establishment and a stalled remote shell probe.
func runPeerHomePreflight(ctx context.Context, runner *exec.Runner, cfg *Config, command string) error {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := runner.Run(probeCtx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2", cfg.Target.Host, command)
	return err
}

// peerHomeScopedDir returns where the tracked pass stages its per-run list
// files: the store on a real run, a temp directory on a preview, mirroring
// the #103 rule that a dry run never materializes the peer store.
func peerHomeScopedDir(cfg *Config, dryRun bool) (string, func(), error) {
	if !dryRun {
		if cfg.ConfigDir == "" {
			return "", nil, fmt.Errorf("peer tracked home: config dir unresolved")
		}
		return cfg.ConfigDir, func() {}, nil
	}
	tmp, err := os.MkdirTemp("", "dot-peer-home-")
	if err != nil {
		return "", nil, fmt.Errorf("creating preview tracked-home dir: %w", err)
	}
	return tmp, func() { _ = os.RemoveAll(tmp) }, nil
}

// writePeerHomeList writes rels NUL-delimited for rsync --files-from --from0,
// the same encoding the workspace plan lists use.
func writePeerHomeList(cfg *Config, name string, rels []string, dryRun bool) (string, func(), error) {
	dir, cleanup, err := peerHomeScopedDir(cfg, dryRun)
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, name)
	var b strings.Builder
	for _, rel := range rels {
		if err := validateTombstoneRel(rel); err != nil {
			cleanup()
			return "", nil, err
		}
		b.WriteString(rel)
		b.WriteByte(0)
	}
	if err := atomicWrite(path, []byte(b.String())); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// peerHomeUntrackedList writes the additive pass's --files-from list from
// the validated entries of home-paths.txt, minus those the tracked pass owns,
// so the additive --update pass never touches them. rsync never reads
// home-paths.txt itself: Go is the only parser of what is transferred.
func peerHomeUntrackedList(cfg *Config, list string, dryRun bool) (string, func(), error) {
	tracked, err := peerHomeTrackedList(cfg)
	if err != nil && !os.IsNotExist(err) {
		return "", nil, err
	}
	var active []string
	if list == PeerHomePathsFile(cfg.LocalPaths) {
		active, err = peerHomeAdditiveList(cfg)
	} else {
		active, err = readPeerHomeAdditiveEntries(list, cfg.HomeDir())
	}
	if err != nil {
		return "", nil, err
	}
	kept, _ := filterUntrackedHomeEntriesWithOptIns(active, tracked, cfg.peerSkippedHomePaths, cfg.peerHomeOptInPaths)
	dir, cleanup, err := peerHomeScopedDir(cfg, dryRun)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	b.WriteString("# Auto-generated per run by `dot peer sync` from home-paths.txt.\n")
	for _, entry := range kept {
		b.WriteString(entry)
		b.WriteByte('\n')
	}
	path := filepath.Join(dir, "home-paths-untracked.dyn")
	if err := atomicWrite(path, []byte(b.String())); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// filterUntrackedHomeEntries drops additive-list entries the tracked pass
// owns. Ownership covers exact matches and nesting in BOTH directions: the
// additive pass transfers directories recursively, so an untracked ancestor
// of a tracked entry (e.g. `.claude` over `.claude/projects/x/memory`) would
// re-sync the tracked subtree with --update semantics, and an untracked
// descendant of a tracked directory is already walked by the tracked pass.
// Entries under peerHomeSkippedRels are dropped too.
func filterUntrackedHomeEntries(additive, tracked []string, extraSkipped ...string) (kept []string, changed bool) {
	return filterUntrackedHomeEntriesWithOptIns(additive, tracked, extraSkipped, nil)
}

func filterUntrackedHomeEntriesWithOptIns(additive, tracked, extraSkipped, optIns []string) (kept []string, changed bool) {
	for _, entry := range additive {
		normalized := strings.TrimSuffix(filepath.ToSlash(entry), "/")
		if peerHomePathSkipped(normalized, extraSkipped, optIns...) {
			changed = true
			continue
		}
		owned := false
		for _, t := range tracked {
			if peerHomePathSkipped(t, extraSkipped, optIns...) {
				continue
			}
			if normalized == t || strings.HasPrefix(normalized, t+"/") || strings.HasPrefix(t, normalized+"/") {
				owned = true
				break
			}
		}
		if owned {
			changed = true
			continue
		}
		kept = append(kept, entry)
	}
	return kept, changed
}

// peerHomeRemoteInventory lists the peer's tracked home paths by the same
// empty-destination dry-run trick as the workspace inventory. The tracked
// list itself is the whole filter — the workspace runtime filters do not
// apply outside the workspace.
//
// The canonical list file is never handed to rsync: it carries comments,
// which --files-from reads as literal paths, so a file whose name matches a
// comment line would be inventoried and synced. A sanitized NUL-delimited
// copy of the parsed entries is materialized per run instead, temp-dir'd
// under a preview like every other per-run list (#103).
func peerHomeRemoteInventory(ctx context.Context, runner *exec.Runner, cfg *Config, entries []string, baseline map[string]Fingerprint, dryRun bool, dirs map[string]bool) (PeerSnapshot, error) {
	if cfg == nil || !cfg.Target.IsSSH() {
		return nil, fmt.Errorf("peer home inventory: target is not SSH")
	}
	check := append([]string(nil), entries...)
	for rel := range baseline {
		if underTrackedEntry(rel, entries) {
			check = append(check, rel)
		}
	}
	if err := preflightPeerHomeAncestors(ctx, runner, cfg, check); err != nil {
		return nil, err
	}
	listFile, cleanup, err := writePeerHomeList(cfg, "home-tracked-inventory.dyn", entries, dryRun)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	root, err := os.MkdirTemp("", "dot-peer-home-inventory-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)

	args := peerInventoryArgs(append(peerHomeSkipExcludes(cfg.peerSkippedHomePaths, cfg.peerHomeOptInPaths...), "--ignore-missing-args", "--from0",
		"--out-format=@@%i\t%l\t%M\t%n\t%L", "--files-from="+listFile)...)
	remoteRsync := cfg.RemoteRsyncPath
	if remoteRsync == "" {
		remoteRsync = "rsync"
	}
	// Force both rsync processes to render %M in UTC, as the workspace
	// inventory does.
	args = append(args, "--rsync-path=env TZ=UTC "+remoteRsync)
	args = append(args, "-e", "ssh -o BatchMode=yes -o ConnectTimeout=5", cfg.Target.Host+":", root+"/")
	res, err := runner.Run(ctx, "env", append([]string{"TZ=UTC", cfg.rsyncBin()}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("peer home inventory: %w", err)
	}
	return parsePeerHomeRemoteInventory(res.Stdout, baseline, dirs)
}

// Home inventories carry the item type and %L separately from %n. Parsing a
// "name -> target" string would confuse a legal filename containing " -> ".
// Decode target escapes once; the advertised link byte length verifies that
// the parser hashes the target rather than rsync's display spelling.
func parsePeerHomeRemoteInventory(stdout string, baseline map[string]Fingerprint, dirs map[string]bool) (PeerSnapshot, error) {
	out := PeerSnapshot{}
	for _, raw := range strings.Split(stdout, "\n") {
		if raw == "" {
			continue
		}
		parts, err := splitPeerHomeInventoryRecord(raw)
		if err != nil {
			return nil, err
		}
		rel, file, ok, err := peerInventoryEntry(parts[:4], time.UTC, baseline, false, true)
		if err != nil {
			return nil, err
		}
		if !ok {
			if dirs != nil && parts[0][1] == 'd' {
				dir, err := cleanPeerInventoryRel(decodeRsyncHighBytes(parts[3]), true)
				if err != nil {
					return nil, err
				}
				if dir != "" {
					dirs[dir] = true
				}
			}
			continue
		}
		if _, duplicate := out[rel]; duplicate {
			return nil, fmt.Errorf("peer home inventory: duplicate path %q", rel)
		}
		if parts[0][1] == 'L' {
			if !strings.HasPrefix(parts[4], " -> ") {
				return nil, fmt.Errorf("peer home inventory: unsafe link target for %q", rel)
			}
			target, err := decodePeerHomeLinkTarget(strings.TrimPrefix(parts[4], " -> "), file.FP.Size)
			if err != nil {
				return nil, fmt.Errorf("peer home inventory: link target for %q: %w", rel, err)
			}
			file.FP = fingerprintLinkTarget(target, file.FP.Mtime)
		} else if parts[4] != "" {
			return nil, fmt.Errorf("peer home inventory: unexpected regular-file suffix for %q", rel)
		}
		out[rel] = file
	}
	return out, nil
}

// splitPeerHomeInventoryRecord splits @@%i\t%l\t%M\t%n\t%L. Every type but a
// link has an empty %L, so the record ends in the separator before it: split
// that off from the right first so a tab inside %n stays in the name, and the
// name check refuses it as unsafe instead of a cut name matching a baseline
// path (#530). Links keep the left-to-right split; their %n is followed by
// " -> target" and a tab in the name fails the target check.
func splitPeerHomeInventoryRecord(raw string) ([]string, error) {
	if len(raw) > 3 && strings.HasPrefix(raw, "@@") && raw[3] != 'L' && strings.HasSuffix(raw, "\t") {
		parts, err := splitPeerInventoryRecord(strings.TrimSuffix(raw, "\t"), 4)
		if err != nil {
			return nil, err
		}
		return append(parts, ""), nil
	}
	return splitPeerInventoryRecord(raw, 5)
}

// rsync log.c filtered_fwrite escapes control bytes (except TAB) and a
// literal backslash before '#' and three digits. Never recursively decode:
// the output \#134#012 represents the literal target \#012, not a newline.
func decodePeerHomeLinkTarget(raw string, size int64) (string, error) {
	var target strings.Builder
	for i := 0; i < len(raw); i++ {
		if i+4 < len(raw) && raw[i] == '\\' && raw[i+1] == '#' &&
			raw[i+2] >= '0' && raw[i+2] <= '9' && raw[i+3] >= '0' && raw[i+3] <= '9' && raw[i+4] >= '0' && raw[i+4] <= '9' {
			value := 0
			for _, digit := range []byte(raw[i+2 : i+5]) {
				if digit > '7' {
					return "", fmt.Errorf("invalid rsync octal escape")
				}
				value = value*8 + int(digit-'0')
			}
			if value == 0 || value > 255 {
				return "", fmt.Errorf("invalid rsync escaped target byte")
			}
			target.WriteByte(byte(value))
			i += 4
		} else {
			if raw[i] < ' ' && raw[i] != '\t' {
				return "", fmt.Errorf("unexpected raw target control byte")
			}
			target.WriteByte(raw[i])
		}
	}
	if int64(target.Len()) != size {
		return "", fmt.Errorf("decoded target length %d does not match rsync size %d", target.Len(), size)
	}
	return target.String(), nil
}

// peerHomeTransferArgs are the shared flags for the tracked pull and push.
// There is deliberately no --update: the home baseline, not mtime, decides
// what moves. The scoped files-from list replaces the additive pass's
// general exclusion layer, while both passes enforce the home exclusions.
func peerHomeTransferArgs(cfg *Config, listFile string, dryRun bool) []string {
	args := []string{"-aHAX", "--numeric-ids", "-r", "--human-readable", "--stats",
		"--ignore-missing-args", "--chmod=Du+w",
		"--files-from=" + listFile, "--from0"}
	args = append(args, peerHomeSkipExcludes(cfg.peerSkippedHomePaths, cfg.peerHomeOptInPaths...)...)
	if cfg.RemoteRsyncPath != "" {
		args = append(args, "--rsync-path="+cfg.RemoteRsyncPath)
	}
	if dryRun {
		args = append(args, "--dry-run")
	}
	return append(args, "-e", "ssh")
}

func peerHomeRemoteRoot(cfg *Config) string { return cfg.Target.Host + ":" }

func pullPeerHomePaths(ctx context.Context, runner *exec.Runner, cfg *Config, plan *PeerPlan, dryRun bool) error {
	rels := plan.Pull
	if len(rels) == 0 {
		return nil
	}
	if err := validatePeerHomeAncestors(cfg.HomeDir(), rels); err != nil {
		return err
	}
	if err := preflightPeerHomeAncestors(ctx, runner, cfg, rels); err != nil {
		return err
	}
	list, cleanup, err := writePeerHomeList(cfg, "peer-home-pull.dyn", rels, dryRun)
	if err != nil {
		return err
	}
	defer cleanup()
	args := append(peerHomeTransferArgs(cfg, list, dryRun), peerHomeRemoteRoot(cfg), strings.TrimRight(cfg.HomeDir(), "/")+"/")
	if err := validatePeerHomeLocalStable(cfg, plan.LocalBefore, rels); err != nil {
		return err
	}
	return runPeerRsync(ctx, runner, cfg, args)
}

func validatePeerHomeLocalStable(cfg *Config, before PeerSnapshot, rels []string) error {
	if err := validatePeerHomeAncestors(cfg.HomeDir(), rels); err != nil {
		return err
	}
	for _, rel := range rels {
		path := filepath.Join(cfg.HomeDir(), filepath.FromSlash(rel))
		now := PeerFile{}
		info, err := os.Lstat(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
				return fmt.Errorf("peer home local revalidation: path %q became non-payload after planning", rel)
			}
			fp, err := FingerprintFile(path, FingerprintFast)
			if err != nil {
				return err
			}
			now = PeerFile{Present: true, FP: fp}
		}
		previous, ok := before[rel]
		if !peerFilesEqual(previous, ok, now, now.Present) {
			return fmt.Errorf("peer home local revalidation: path %q changed after planning; refusing overwrite or delete", rel)
		}
	}
	return nil
}

// A leaf link cannot coexist with children in either inventory or the
// baseline. Such a directory/link transition needs an explicit decision,
// rather than a scoped rsync pass implicitly replacing a populated tree.
func validatePeerHomeTopology(baseline map[string]Fingerprint, snapshots ...PeerSnapshot) error {
	keys := map[string]bool{}
	leaves := map[string]bool{}
	for rel, fp := range baseline {
		keys[rel] = true
		if strings.HasPrefix(fp.Sha, "link:") {
			leaves[rel] = true
		}
	}
	for _, snapshot := range snapshots {
		for rel, file := range snapshot {
			if file.Present {
				keys[rel], leaves[rel] = true, true
			}
		}
	}
	rels := make([]string, 0, len(keys))
	for rel := range keys {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		child := sort.SearchStrings(rels, rel+"/")
		if leaves[rel] && child < len(rels) && strings.HasPrefix(rels[child], rel+"/") {
			return fmt.Errorf("%w: %w: payload %q conflicts with populated directory descendant %q; refusing scoped effects", errPeerHomeTransition, errPeerHomeTopology, rel, rels[child])
		}
	}
	return nil
}

// peerHomeRemoteBackupRel is the --backup-dir argument for tracked home
// deletes and conflict pushes, relative to the destination home root.
func peerHomeRemoteBackupRel(stamp string) string {
	return homeConflictDirName + "/" + stamp + "/" + homeConflictSubFromPeer
}

func pushPeerHomePlan(ctx context.Context, runner *exec.Runner, cfg *Config, plan *PeerPlan, stamp string, dryRun bool) error {
	if plan == nil {
		return nil
	}
	if len(plan.QuarantineRemote) > 0 {
		// The backup pass writes below the peer's home conflict root. Refuse a
		// symlinked or otherwise unsafe quarantine before rsync interprets
		// --backup-dir.
		if err := preflightPeerHomeQuarantine(ctx, runner, cfg, stamp, !dryRun); err != nil {
			return err
		}
	}
	if err := pushPeerHomePass(ctx, runner, cfg, plan.QuarantineRemote, stamp, true, dryRun); err != nil {
		return err
	}
	quarantine := map[string]bool{}
	for _, rel := range plan.QuarantineRemote {
		quarantine[rel] = true
	}
	normal := make([]string, 0, len(plan.Push))
	for _, rel := range plan.Push {
		if !quarantine[rel] {
			normal = append(normal, rel)
		}
	}
	return pushPeerHomePass(ctx, runner, cfg, normal, stamp, false, dryRun)
}

func pushPeerHomePass(ctx context.Context, runner *exec.Runner, cfg *Config, rels []string, stamp string, backup, dryRun bool) error {
	if len(rels) == 0 {
		return nil
	}
	if err := validatePeerHomeAncestors(cfg.HomeDir(), rels); err != nil {
		return err
	}
	if err := preflightPeerHomeAncestors(ctx, runner, cfg, rels); err != nil {
		return err
	}
	list, cleanup, err := writePeerHomeList(cfg, "peer-home-push.dyn", rels, dryRun)
	if err != nil {
		return err
	}
	defer cleanup()
	args := peerHomeTransferArgs(cfg, list, dryRun)
	if backup {
		args = append(args, "--backup", "--backup-dir="+peerHomeRemoteBackupRel(stamp))
	}
	args = append(args, strings.TrimRight(cfg.HomeDir(), "/")+"/", peerHomeRemoteRoot(cfg))
	return runPeerRsync(ctx, runner, cfg, args)
}

// homeQuarantinePreflightScript is the tracked-home twin of
// quarantinePreflightScript: the root is the receiver's $HOME, the conflict
// root beneath it the whitelisted .dot-peer-conflicts.
const homeQuarantinePreflightScript = `set -eu
stamp=$1
create=$2
q=$HOME/.dot-peer-conflicts
run=$q/$stamp
leaf=$run/from-peer
for p in "$q" "$run" "$leaf"; do
  if [ -L "$p" ] || { [ -e "$p" ] && [ ! -d "$p" ]; }; then
    echo "unsafe peer home quarantine path: $p" >&2
    exit 41
  fi
  if [ "$create" = 1 ] && [ ! -d "$p" ]; then
    mkdir "$p"
  fi
  if [ -e "$p" ] && { [ ! -d "$p" ] || [ -L "$p" ]; }; then
    echo "unsafe peer home quarantine path: $p" >&2
    exit 42
  fi
done`

// preflightPeerHomeQuarantine mirrors preflightPeerQuarantine for the
// whitelisted home conflict root, so a receiver-side symlink cannot turn a
// tracked delete or conflict backup into a write outside $HOME.
func preflightPeerHomeQuarantine(ctx context.Context, runner *exec.Runner, cfg *Config, stamp string, create bool) error {
	if err := validateRemoteConflictRoot(PeerHomeConflictRoot); err != nil {
		return fmt.Errorf("preflight peer home quarantine: %w", err)
	}
	if err := validateConflictStamp(stamp); err != nil {
		return fmt.Errorf("preflight peer home quarantine: %w", err)
	}
	createArg := "0"
	if create {
		createArg = "1"
	}
	command := "sh -c " + shellQuote(homeQuarantinePreflightScript) + " sh " +
		shellQuote(stamp) + " " + createArg
	if err := runPeerHomePreflight(ctx, runner, cfg, command); err != nil {
		return fmt.Errorf("preflight peer home quarantine: %w", err)
	}
	return nil
}

// propagatePeerHomeDeletes removes locally deleted tracked paths from the
// peer's home, quarantining them under its .dot-peer-conflicts. Same shape as
// the workspace propagateDeletes: NUL-delimited --files-from against a temp
// source root of empty parents, --delete-missing-args scoped to the list.
func propagatePeerHomeDeletes(ctx context.Context, runner *exec.Runner, cfg *Config, stamp string, tombstones []string, dryRun bool) error {
	if len(tombstones) == 0 {
		return nil
	}
	if err := checkTombstoneCap(cfg, tombstones); err != nil {
		return err
	}
	if err := preflightPeerHomeAncestors(ctx, runner, cfg, tombstones); err != nil {
		return err
	}
	baselineFile := peerHomeBaselineFile(cfg.LocalPaths)
	baseline, err := LoadBaselineManifest(baselineFile)
	if err != nil {
		return peerHomeBaselineLoadError(baselineFile, err)
	}
	for _, rel := range tombstones {
		if err := validateTombstoneRel(rel); err != nil {
			return fmt.Errorf("propagate home deletes: %w", err)
		}
		if _, ok := baseline[rel]; !ok {
			return fmt.Errorf("propagate home deletes: path %q is not in the home baseline", rel)
		}
	}
	if !dryRun {
		entries := make([]Tombstone, 0, len(tombstones))
		now := time.Now().UTC()
		for _, rel := range tombstones {
			entries = append(entries, Tombstone{RelPath: rel, BaselineFP: baseline[rel], DetectedAt: now})
		}
		if err := AppendTombstones(cfg.LocalPaths.TombstonesFile, entries); err != nil {
			return fmt.Errorf("recording home tombstones: %w", err)
		}
	}
	if err := preflightPeerHomeQuarantine(ctx, runner, cfg, stamp, !dryRun); err != nil {
		return err
	}
	listFile, cleanup, err := writePeerHomeList(cfg, "home-tombstones.list.dyn", tombstones, dryRun)
	if err != nil {
		return err
	}
	defer cleanup()
	sourceRoot, err := prepareTombstoneSource(filepath.Dir(listFile), tombstones)
	if err != nil {
		return err
	}
	defer os.RemoveAll(sourceRoot)
	args := peerHomeDeletePassArgs(cfg, listFile, sourceRoot, stamp, dryRun)
	fmt.Fprintf(cfg.progressOut(), "  %s Delete: %d tracked home path(s) → %s (quarantined under %s)\n",
		ui.MarkerColumn(ui.RenderMarker(ui.MarkPending)), len(tombstones), peerHomeRemoteRoot(cfg), PeerHomeConflictRoot)
	if dryRun {
		for _, rel := range tombstones {
			fmt.Fprintf(cfg.out(), "    %q → %q\n", rel, peerHomeRemoteBackupRel(stamp)+"/"+rel)
		}
	}
	if err := runDeleteRsync(ctx, runner, cfg, args); err != nil {
		return err
	}
	return nil
}

func peerHomeDeletePassArgs(cfg *Config, listFile, sourceRoot, stamp string, dryRun bool) []string {
	args := []string{
		"-r",
		"--human-readable",
		"--stats",
		"--links",
		"--files-from=" + listFile,
		"--from0",
		"--ignore-missing-args",
		"--delete-missing-args",
		"--backup",
		"--backup-dir=" + peerHomeRemoteBackupRel(stamp),
	}
	if dryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, rsyncTransportArgs(cfg)...)
	args = append(args, sourceRoot+"/", peerHomeRemoteRoot(cfg))
	return args
}

// deletePeerHomeLocal accepts a peer-side deletion of a tracked path without
// unlinking the local payload: it is renamed under the local home's
// .dot-peer-conflicts, mirroring DeletePeerLocal with the home as root.
func deletePeerHomeLocal(cfg *Config, stamp string, rels []string, dryRun bool, before PeerSnapshot) error {
	if err := validatePeerHomeLocalStable(cfg, before, rels); err != nil {
		return err
	}
	root := strings.TrimRight(cfg.HomeDir(), "/")
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("peer home local delete: checking home: %w", err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return fmt.Errorf("peer home local delete: home root is not a directory")
	}
	for _, rel := range rels {
		if err := validateTombstoneRel(rel); err != nil {
			return fmt.Errorf("peer home local delete: %w", err)
		}
		src := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(src)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("peer home local delete %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("peer home local delete %s: refusing non-regular payload", rel)
		}
		if dryRun {
			continue
		}
		dst, err := ensurePeerQuarantineDir(root, homeConflictDirName, stamp, rel)
		if err != nil {
			return fmt.Errorf("peer home local delete quarantine %s: %w", rel, err)
		}
		if _, err := os.Lstat(dst); err == nil {
			return fmt.Errorf("peer home local delete quarantine %s: destination already exists", rel)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("peer home local delete quarantine %s: checking destination: %w", rel, err)
		}
		if err := validatePeerHomeLocalStable(cfg, before, []string{rel}); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return fmt.Errorf("peer home local delete quarantine %s: %w", rel, err)
		}
	}
	return nil
}

// peerHomeTrackedSync runs the baseline-aware transaction over the tracked
// host paths. It is the tracked counterpart of the workspace plan flow:
// three-way plan against the home baseline, scoped pull, local quarantine of
// peer deletes, propagated deletes, push with backup for dual-edit conflicts,
// then its own baseline commit. complete=false means destructive transitions
// were held for want of home baseline provenance; the home baseline advances
// only after the complete transaction succeeds.
// homeTrackedPlan is the tracked host-path pass's three-way plan and the
// evidence the transaction needs after it.
type homeTrackedPlan struct {
	entries  []string
	baseline map[string]Fingerprint
	ready    bool
	local    PeerSnapshot
	plan     *PeerPlan
}

// run is what a run with these direction flags does with the tracked plan.
func (tp *homeTrackedPlan) run(pushOnly, pullOnly bool) (planRun, error) {
	evidence, err := computeHomeTombstones(tp.local, tp.baseline, tp.entries)
	return planRun{pushOnly: pushOnly, pullOnly: pullOnly, authorized: tp.ready, evidence: evidence}, err
}

// errPeerHomeTransition marks a refused directory/link transition. Raised
// while planning, it holds the tracked pass instead of failing the run (#522).
var (
	errPeerHomeTransition = errors.New("tracked host path transition")
	errPeerHomeAncestor   = errors.New("unsafe ancestor")
	errPeerHomeTopology   = errors.New("peer home topology")
)

// peerHomeTrackedHold wraps a transition refused while planning. Only it
// holds the tracked pass; the same refusal during the transfer stays fatal.
type peerHomeTrackedHold struct{ error }

func (h peerHomeTrackedHold) Error() string {
	advice := "make the same change on both machines, then run this again"
	switch {
	case errors.Is(h.error, errPeerHomeAncestor):
		advice = "restore the ancestor as a directory or update the tracked selection, then run this again"
	case errors.Is(h.error, errPeerHomeTopology):
		advice = "restore the directory layout or update the tracked selection, then run this again"
	}
	return h.error.Error() + "; " + advice
}

func (h peerHomeTrackedHold) Unwrap() error { return h.error }

func isPeerHomeLink(f PeerFile, ok bool) bool {
	return ok && f.Present && strings.HasPrefix(f.FP.Sha, "link:")
}

// localLinkAncestor returns the proper ancestor of rel that is a link in
// local, or "".
func localLinkAncestor(rel string, local PeerSnapshot) string {
	for i := strings.LastIndex(rel, "/"); i > 0; i = strings.LastIndex(rel[:i], "/") {
		if f, ok := local[rel[:i]]; isPeerHomeLink(f, ok) {
			return rel[:i]
		}
	}
	return ""
}

// planPeerHomeTracked builds the tracked host-path plan without moving
// anything. A nil plan means there is no tracked list, or it is empty.
func planPeerHomeTracked(ctx context.Context, probe *exec.Runner, cfg *Config, progress func(PeerEvent), dryRun bool) (*homeTrackedPlan, error) {
	if cfg.LocalPaths == nil {
		return nil, fmt.Errorf("peer tracked home: local paths unresolved")
	}
	list := PeerHomeTrackedFile(cfg.LocalPaths)
	entries, err := peerHomeTrackedList(cfg)
	if os.IsNotExist(err) {
		emitPeer(progress, PeerEvent{Kind: PeerEventHostPathsMissing, Path: list})
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, rel := range entries {
		if !peerHomePathSkipped(rel, cfg.peerSkippedHomePaths, cfg.peerHomeOptInPaths...) {
			kept = append(kept, rel)
		}
	}
	entries = kept
	if len(entries) == 0 {
		return nil, nil
	}
	emitPeer(progress, PeerEvent{Kind: PeerEventHomeTrackedStart})

	baselineFile := peerHomeBaselineFile(cfg.LocalPaths)
	baseline, err := LoadBaselineManifest(baselineFile)
	if err != nil {
		return nil, peerHomeBaselineLoadError(baselineFile, err)
	}
	ready, err := peerHomeBaselineReady(cfg)
	if err != nil {
		return nil, fmt.Errorf("peer tracked home: checking baseline provenance: %w", err)
	}
	localDirs, remoteDirs := map[string]bool{}, map[string]bool{}
	local, err := inventoryPeerHomeTrackedWithOptIns(cfg.HomeDir(), entries, localDirs, cfg.peerSkippedHomePaths, cfg.peerHomeOptInPaths)
	if err != nil {
		return nil, err
	}
	// #522: baseline files under a path that is now a link here are gone on
	// this side. They retire only when the peer has a link at the same path;
	// any other peer state holds the pass below.
	full := baseline
	baseline = make(map[string]Fingerprint, len(full))
	retiring := map[string]bool{}
	var baselineRels []string
	skip := peerHomeSelectionExclusion(cfg.HomeDir())
	for rel, fp := range full {
		// Dropped, not tombstoned: a skipped path retires from the baseline
		// at the next commit without deleting either Mac's copy.
		if peerHomePathSkipped(rel, cfg.peerSkippedHomePaths, cfg.peerHomeOptInPaths...) || skip(rel) {
			continue
		}
		if link := localLinkAncestor(rel, local); link != "" {
			retiring[link] = true
			continue
		}
		baseline[rel] = fp
		if underTrackedEntry(rel, entries) {
			baselineRels = append(baselineRels, rel)
		}
	}
	if err := validatePeerHomeAncestors(cfg.HomeDir(), baselineRels); err != nil {
		return nil, err
	}
	remote, err := peerHomeRemoteInventory(ctx, probe, cfg, entries, baseline, dryRun, remoteDirs)
	if err != nil {
		return nil, err
	}
	if err := validatePeerHomeTopology(baseline, local, remote); err != nil {
		return nil, err
	}
	// Directories are planning evidence only, so even an empty one can
	// block a link transfer without ever entering the file baseline.
	var dirLink string
	for _, side := range []struct {
		dirs  map[string]bool
		files PeerSnapshot
	}{{localDirs, remote}, {remoteDirs, local}} {
		for rel, file := range side.files {
			if side.dirs[rel] && isPeerHomeLink(file, true) && (dirLink == "" || rel < dirLink) {
				dirLink = rel
			}
		}
	}
	if dirLink != "" {
		return nil, fmt.Errorf("%w: peer home path %q is a directory on one machine and a link on the other", errPeerHomeTransition, dirLink)
	}
	for link := range retiring {
		f, ok := remote[link]
		if !isPeerHomeLink(f, ok) {
			return nil, fmt.Errorf("%w: peer home path %q is a link here but not on the peer", errPeerHomeTransition, link)
		}
		if f.FP.Sha != local[link].FP.Sha {
			return nil, fmt.Errorf("%w: peer home path %q links to a different target on the peer", errPeerHomeTransition, link)
		}
	}
	plan, err := PlanPeerReconcile(baseline, local, remote)
	if err != nil {
		return nil, fmt.Errorf("peer tracked home: %w", err)
	}
	return &homeTrackedPlan{entries: entries, baseline: baseline, ready: ready, local: local, plan: plan}, nil
}

// retireSkippedPeerHomeBaseline drops baseline keys under
// peerHomeSkippedRels and keeps every other key and the target marker. A
// baseline without such keys, or none at all, is left untouched.
func retireSkippedPeerHomeBaseline(cfg *Config) error {
	file := peerHomeBaselineFile(cfg.LocalPaths)
	if _, err := os.Stat(file); os.IsNotExist(err) {
		return nil
	}
	baseline, err := LoadBaselineManifest(file)
	if err != nil {
		return peerHomeBaselineLoadError(file, err)
	}
	kept := make(map[string]Fingerprint, len(baseline))
	skip := peerHomeSelectionExclusion(cfg.HomeDir())
	for rel, fp := range baseline {
		if !peerHomePathSkipped(rel, cfg.peerSkippedHomePaths, cfg.peerHomeOptInPaths...) && !skip(rel) {
			kept[rel] = fp
		}
	}
	if len(kept) == len(baseline) {
		return nil
	}
	if err := SaveBaselineManifest(file, kept); err != nil {
		return peerHomeBaselineSaveError(file, err)
	}
	return nil
}

func peerHomeTrackedSync(ctx context.Context, runner, probe *exec.Runner, cfg *Config, progress func(PeerEvent), dryRun, pushOnly, pullOnly bool) (bool, *homeTrackedPlan, error) {
	// A transition refused while planning comes back as a
	// peerHomeTrackedHold for the caller to hold the pass on.
	tp, err := planPeerHomeTracked(ctx, probe, cfg, progress, dryRun)
	if errors.Is(err, errPeerHomeTransition) {
		return false, nil, peerHomeTrackedHold{err}
	}
	if err != nil {
		return false, nil, err
	}
	if tp == nil {
		// No effective tracked entry, so no plan commits the baseline: a
		// complete two-way run still retires the keys under skipped host
		// paths (#538). One-way runs and previews leave it as it is.
		if !dryRun && !pushOnly && !pullOnly {
			if err := retireSkippedPeerHomeBaseline(cfg); err != nil {
				return false, nil, err
			}
		}
		return true, nil, nil
	}
	entries, baseline, ready, local, plan := tp.entries, tp.baseline, tp.ready, tp.local, tp.plan
	if err := ValidatePeerPlanSafety(cfg, plan); err != nil {
		return false, tp, err
	}
	stamp := NewConflictDir().Timestamp
	complete := true
	// As with the workspace: a target marker authorizes destructive
	// transitions; without one a home deletion stays pending.
	deletesAuthorized := ready

	if !pushOnly {
		if err := pullPeerHomePaths(ctx, runner, cfg, plan, dryRun); err != nil {
			return false, tp, err
		}
		if cfg.Propagation.Delete && deletesAuthorized && len(plan.DeleteLocal) > 0 {
			if err := deletePeerHomeLocal(cfg, stamp, plan.DeleteLocal, dryRun, plan.LocalBefore); err != nil {
				return false, tp, err
			}
		} else if len(plan.DeleteLocal) > 0 {
			complete = false
			emitPeer(progress, PeerEvent{Kind: PeerEventRemoteDeletesHeld})
		}
	}
	if !pullOnly {
		// Deletion evidence comes from the pre-pull snapshot, as in the
		// workspace flow: after a pull, a deletion is indistinguishable from a
		// file this machine never had.
		tombstones, err := computeHomeTombstones(local, baseline, entries)
		if err != nil {
			return false, tp, err
		}
		deleteSet := intersectPeerPaths(tombstones, plan.DeleteRemote)
		if !cfg.Propagation.Delete {
			deleteSet = nil
		}
		if len(deleteSet) > 0 && deletesAuthorized {
			emitPeer(progress, PeerEvent{Kind: PeerEventPropagateDeletesStart})
			if err := propagatePeerHomeDeletes(ctx, runner, cfg, stamp, deleteSet, dryRun); err != nil {
				return false, tp, err
			}
		} else if len(plan.DeleteRemote) > 0 {
			complete = false
			emitPeer(progress, PeerEvent{Kind: PeerEventLocalDeletesHeld})
		}
		if len(plan.Push) > len(plan.QuarantineRemote) {
			// The plan went stale if the peer edited a push path after the
			// inventory; a backup-free overwrite would discard that edit.
			checkBase := make(map[string]Fingerprint, len(baseline)+len(plan.Push))
			for rel, fp := range baseline {
				checkBase[rel] = fp
			}
			for _, rel := range plan.Push {
				if _, ok := checkBase[rel]; !ok {
					checkBase[rel] = Fingerprint{}
				}
			}
			remoteNow, err := peerHomeRemoteInventory(ctx, probe, cfg, entries, checkBase, dryRun, nil)
			if err != nil {
				return false, tp, err
			}
			if err := ValidatePeerPushRemoteStable(plan, remoteNow); err != nil {
				return false, tp, err
			}
		}
		if err := pushPeerHomePlan(ctx, runner, cfg, plan, stamp, dryRun); err != nil {
			return false, tp, err
		}
	}
	if complete && !dryRun && !pullOnly {
		if err := AppendPeerConflictAudit(cfg, plan); err != nil {
			return false, tp, err
		}
	}
	canCommitBaseline := ready ||
		(len(plan.DeleteLocal) == 0 && len(plan.DeleteRemote) == 0)
	if complete && !dryRun && !pushOnly && !pullOnly && canCommitBaseline {
		if err := commitPeerHomeBaseline(cfg, plan.NextBaseline); err != nil {
			return false, tp, err
		}
	}
	return complete, tp, nil
}

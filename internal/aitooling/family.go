package aitooling

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// FamilyRoot is the legacy family store, retained for read-only lookup.
func (e *Engine) FamilyRoot() string {
	return filepath.Join(e.opts.HomeDir, ".local", "share", "dotfiles", "tools")
}

// swapLink points link at target with one rename, so a reader sees the old or the new link, never none.
func swapLink(link, target string) error {
	tmp := fmt.Sprintf("%s.tmp-%d", link, os.Getpid())
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// SwapInstallLink atomically activates a staged link. The caller holds its maintenance slot.
func SwapInstallLink(link, target string) error { return swapLink(link, target) }

// PruneInstallVersions keeps current, previous and versions used by processes.
// If any process cannot be tied to a version, all versions stay. Callers supply
// validated directory names and hold their install's maintenance slot.
func PruneInstallVersions(id, toolDir, current, previous, pathEntry string, versions, lines []string, versioned func(string) bool) []string {
	var notes []string
	if slices.ContainsFunc(lines, func(l string) bool { return !versioned(l) }) {
		for _, v := range versions {
			if v != current && v != previous {
				notes = append(notes, fmt.Sprintf("kept %s %s: a running process started through %s cannot be tied to one version", id, v, pathEntry))
			}
		}
		return notes
	}
	for _, v := range versions {
		if v == current || v == previous {
			continue
		}
		marker := filepath.Join(toolDir, v) + string(os.PathSeparator)
		if slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, marker) }) {
			notes = append(notes, fmt.Sprintf("kept %s %s: a running process uses it", id, v))
			continue
		}
		if err := os.RemoveAll(filepath.Join(toolDir, v)); err != nil {
			notes = append(notes, fmt.Sprintf("could not remove %s %s: %v; check permissions at %s before the next update or rollback", id, v, err, filepath.Join(toolDir, v)))
			continue
		}
		notes = append(notes, fmt.Sprintf("removed %s %s", id, v))
	}
	return notes
}

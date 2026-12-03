package aitooling

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const suitePATHDir = ".local/bin"

var suitePATHNames = [...]string{"asuite", "ast"}
var errForeignSuiteLink = errors.New("entry is not a symlink to the managed asuite binary")

// suiteLinkState compares direct targets so a store launcher or an indirect
// alias is never mistaken for a managed link.
func (e *Engine) suiteLinkState(root *os.Root, name string) (missing bool, err error) {
	rel := filepath.Join(suitePATHDir, name)
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return false, errForeignSuiteLink
	}
	target, err := root.Readlink(rel)
	if err != nil {
		return false, err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(e.opts.HomeDir, suitePATHDir, target)
	}
	if filepath.Clean(target) != filepath.Join(e.opts.HomeDir, suiteBinaryRel) {
		return false, errForeignSuiteLink
	}
	return false, nil
}

func (e *Engine) suiteLinkNext(path string, err error) string {
	install := "run " + e.doctorDotCommand(suiteInstallHint)
	switch {
	case errors.Is(err, errForeignSuiteLink):
		return "remove or rename " + doctorShellQuote(path) + ", then " + install
	case err != nil:
		return "check the path and its permissions, then " + install
	default:
		return install
	}
}

func (e *Engine) withSuitePATHLinks(result SuiteInstallResult, version string) SuiteInstallResult {
	root, err := os.OpenRoot(e.opts.HomeDir)
	dir := filepath.Join(e.opts.HomeDir, suitePATHDir)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("could not inspect %s: %v; %s", dir, err, e.suiteLinkNext(dir, err)))
		return result
	}
	defer root.Close()
	if !e.opts.DryRun {
		if err := e.ensureSuiteDir(root, suitePATHDir); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("could not prepare %s: %v; %s", dir, err, e.suiteLinkNext(dir, err)))
			return result
		}
	}
	target := filepath.Join(e.opts.HomeDir, suiteBinaryRel)
	for _, name := range suitePATHNames {
		path := filepath.Join(dir, name)
		missing, err := e.suiteLinkState(root, name)
		if missing && e.opts.DryRun {
			result.Detail += fmt.Sprintf("\nwould link %s to %s", path, target)
			continue
		}
		if missing {
			// Symlink creation fails if a concurrent writer creates an entry.
			// Never rename over that entry.
			err = root.Symlink("../share/dotfiles/asuite/bin/asuite", filepath.Join(suitePATHDir, name))
			if err == nil {
				result.Path, result.Version = target, version
			} else if errors.Is(err, os.ErrExist) {
				_, err = e.suiteLinkState(root, name)
			}
		}
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("could not link %s: %v; %s", path, err, e.suiteLinkNext(path, err)))
		}
	}
	return result
}

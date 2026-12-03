package aitooling

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const suitePATHDir = ".local/bin"

var suitePATHNames = [...]string{"asuite", "ast"}
var errForeignSuiteLink = errors.New("entry is not a symlink to the managed asuite binary")

// errForeignAsuiteLink names the store launcher that the shared asuite entry also accepts.
var errForeignAsuiteLink = fmt.Errorf("%w or to asuite's store launcher", errForeignSuiteLink)

// openSuitePATHDir returns a nil root when the directory is absent in read-only mode.
func (e *Engine) openSuitePATHDir(create bool) (root *os.Root, dir string, err error) {
	dir = filepath.Join(e.opts.HomeDir, suitePATHDir)
	info, err := os.Lstat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, dir, err
	}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, dir, fmt.Errorf("could not resolve the directory symlink: %w", err)
		}
		root, err := os.OpenRoot(resolved)
		return root, resolved, err
	}
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil, dir, nil
	}
	home, err := os.OpenRoot(e.opts.HomeDir)
	if err != nil {
		return nil, dir, err
	}
	defer home.Close()
	if create {
		if err := e.ensureSuiteDir(home, suitePATHDir); err != nil {
			return nil, dir, err
		}
	}
	root, err = home.OpenRoot(suitePATHDir)
	return root, dir, err
}

// suiteStoreLauncher mirrors asuite's suite-home precedence and explicit-home isolation.
func (e *Engine) suiteStoreLauncher() string {
	store := filepath.Join(e.opts.HomeDir, ".agenthub", "suite")
	if !e.opts.ExplicitHome {
		if suite := strings.TrimSpace(os.Getenv("AGENT_SUITE_HOME")); suite != "" {
			store = suite
		} else if hub := strings.TrimSpace(os.Getenv("AGENTHUB_HOME")); hub != "" {
			store = filepath.Join(hub, "suite")
		}
	}
	if !filepath.IsAbs(store) {
		return ""
	}
	return filepath.Join(store, "bin", "asuite")
}

// suiteLinkTarget normalizes directory aliases while keeping the binary name
// itself, so links through a different launcher remain foreign.
func suiteLinkTarget(path string) string {
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(dir, filepath.Base(path))
	}
	return filepath.Clean(path)
}

func (e *Engine) suiteLinkState(root *os.Root, name string) (missing bool, err error) {
	if root == nil {
		return true, nil
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	foreign := errForeignSuiteLink
	if name == "asuite" {
		foreign = errForeignAsuiteLink
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return false, foreign
	}
	target, err := root.Readlink(name)
	if err != nil {
		return false, err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(root.Name(), target)
	}
	target = suiteLinkTarget(target)
	if target == suiteLinkTarget(filepath.Join(e.opts.HomeDir, suiteBinaryRel)) {
		return false, nil
	}
	if name == "asuite" {
		if launcher := e.suiteStoreLauncher(); launcher != "" && target == suiteLinkTarget(launcher) {
			return false, nil
		}
	}
	return false, foreign
}

func (e *Engine) suitePATHDirNext() string {
	return "make " + doctorShellQuote(filepath.Join(e.opts.HomeDir, suitePATHDir)) +
		" an accessible directory or a symlink to one, then run " + e.doctorDotCommand(suiteInstallHint)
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
	root, dir, err := e.openSuitePATHDir(!e.opts.DryRun)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("could not open asuite PATH directory %s: %v; %s", dir, err, e.suitePATHDirNext()))
		return result
	}
	if root != nil {
		defer root.Close()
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
			err = root.Symlink(target, name)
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

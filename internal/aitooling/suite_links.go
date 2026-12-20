package aitooling

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const suitePATHDir = ".local/bin"

var suitePATHNames = [...]string{"asuite", "ast"}
var errForeignSuiteLink = errors.New("entry is not a symlink to the managed asuite binary")

// errForeignAsuiteLink names the store launcher that the shared asuite entry also accepts.
var errForeignAsuiteLink = fmt.Errorf("%w or to asuite's store launcher", errForeignSuiteLink)

// errForeignAstLink names the store alias that the shared ast entry also accepts.
func errForeignAstLink(alias string) error {
	if alias == "" {
		return errForeignSuiteLink
	}
	return fmt.Errorf("%w or to asuite's store alias %s", errForeignSuiteLink, alias)
}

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

// suiteStoreRoot mirrors asuite's suite-home precedence and explicit-home isolation.
func (e *Engine) suiteStoreRoot() string {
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
	return store
}

// suiteStoreLauncher is the store entry a shared asuite link may point at.
func (e *Engine) suiteStoreLauncher() string {
	if store := e.suiteStoreRoot(); store != "" {
		return filepath.Join(store, "bin", "asuite")
	}
	return ""
}

// suiteStoreAlias is the store entry a shared ast link may point at.
func (e *Engine) suiteStoreAlias() string {
	if store := e.suiteStoreRoot(); store != "" {
		return filepath.Join(store, "bin", "ast")
	}
	return ""
}

// suiteLinkTarget normalizes directory aliases while keeping the binary name
// itself, so links through a different launcher remain foreign. The parent is
// split off without lexical cleaning: the OS follows a symlink before it
// applies a later "..", and filepath.EvalSymlinks does the same.
func suiteLinkTarget(path string) string {
	cut := strings.LastIndex(path, string(filepath.Separator))
	if cut < 0 {
		return filepath.Clean(path)
	}
	dir, name := path[:cut], path[cut+1:]
	if dir == "" {
		dir = string(filepath.Separator)
	}
	if name == "" || name == "." || name == ".." {
		// A trailing separator or dot names a directory, never the binary;
		// keep the raw spelling so it can never equal an accepted target.
		return path
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolved, name)
	}
	// An unresolvable parent with ".." cannot be compared lexically: the
	// OS would follow any symlink before it, so keep the raw spelling.
	if slices.Contains(strings.Split(path, string(filepath.Separator)), "..") {
		return path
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
	switch name {
	case "asuite":
		foreign = errForeignAsuiteLink
	case "ast":
		foreign = errForeignAstLink(e.suiteStoreAlias())
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return false, foreign
	}
	target, err := root.Readlink(name)
	if err != nil {
		return false, err
	}
	if !filepath.IsAbs(target) {
		// Join without filepath.Join, which would drop "hop/.." before hop
		// is resolved.
		target = root.Name() + string(filepath.Separator) + target
	}
	target = suiteLinkTarget(target)
	if target == suiteLinkTarget(filepath.Join(e.opts.HomeDir, suiteBinaryRel)) {
		return false, nil
	}
	shared := ""
	switch name {
	case "asuite":
		shared = e.suiteStoreLauncher()
	case "ast":
		shared = e.suiteStoreAlias()
	}
	if shared != "" && target == suiteLinkTarget(shared) {
		return false, nil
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

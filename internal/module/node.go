package module

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// globalNpmPackages are installed globally when npm is available.
var globalNpmPackages = []string{
	"@tobilu/qmd", // local search engine for markdown/docs
}

// NodeModule manages npm, pnpm and Bun configuration and global tools.
type NodeModule struct{}

func (m *NodeModule) Name() string { return "node" }

// pnpmNpmrcPath returns ~/.config/pnpm/npmrc — the pnpm-dedicated config path.
func pnpmNpmrcPath(rc *RunContext) string {
	return filepath.Join(rc.HomeDir, ".config", "pnpm", "npmrc")
}

func pnpmNpmrcFile(rc *RunContext) templatedFile {
	return templatedFile{
		templatePath: "node/pnpm-npmrc.tmpl",
		destPath:     pnpmNpmrcPath(rc),
		isTemplate:   true,
		perm:         0644,
	}
}

// bunfigXDGDir returns the XDG config directory dot manages the bunfig in, or
// "" when XDG_CONFIG_HOME is unset, relative, or not strictly inside the
// selected home. Bun reads only $XDG_CONFIG_HOME/.bunfig.toml once that
// variable is set, and never falls back to ~/.bunfig.toml then, so a bunfig
// outside the home would be a file dot cannot write and Bun would not read.
func bunfigXDGDir(rc *RunContext) string {
	dir, outside := bunfigXDGPlacement(rc)
	if outside {
		return ""
	}
	return dir
}

// bunfigXDGPlacement reads XDG_CONFIG_HOME once and reports what it means for
// dot's bunfig: dir is the config directory named, and outside says Bun reads a
// bunfig dot cannot manage. An unset, relative, or home-naming value returns
// "" with outside false, because in the last of those Bun reads exactly the
// file dot writes.
func bunfigXDGPlacement(rc *RunContext) (dir string, outside bool) {
	xdg := config.XDGConfigHome()
	if xdg == "" || !filepath.IsAbs(xdg) || rc.HomeDir == "" {
		return "", false
	}
	home, xdgPath := resolveExistingPath(rc.HomeDir), resolveExistingPath(xdg)
	rel, err := filepath.Rel(home, xdgPath)
	if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
		// Spelling is not identity: a volume that ignores letter case answers
		// to every casing of one directory, so a home and a config path spelled
		// in different case are still one place. Compare the directories
		// themselves before calling the path outside the home.
		caseRel, ok := relativeToDirectory(home, xdgPath)
		if !ok {
			return xdg, true
		}
		rel = caseRel
	}
	if rel == "." {
		return "", false
	}
	// Bun reaches the same directory through the selected home's spelling, and
	// keeping that spelling keeps the write inside the root dot opened on it.
	return filepath.Join(rc.HomeDir, rel), false
}

// Match the existing part of the home by directory identity. A preview can
// run before the home exists, so its remaining components need a name check.
func relativeToDirectory(dir, path string) (string, bool) {
	home, ok := resolveExisting(dir)
	if !ok || !home.info.IsDir() {
		return "", false
	}
	for prefix := path; ; prefix = filepath.Dir(prefix) {
		if info, err := os.Stat(prefix); err == nil && os.SameFile(home.info, info) {
			rel, err := filepath.Rel(prefix, path)
			if err != nil || home.missing == "" {
				return rel, err == nil
			}
			return relativeToMissingHome(home, rel)
		}
		if parent := filepath.Dir(prefix); parent == prefix {
			return "", false
		}
	}
}

// Consume whole components so a sibling with the same prefix stays outside.
// Only accept a case alias when the existing directory confirms it. Keep the
// spelling of the XDG suffix for the preview under the selected home.
func relativeToMissingHome(home profileLocation, rel string) (string, bool) {
	caseAlias := false
	for _, want := range strings.Split(home.missing, string(filepath.Separator)) {
		name, rest, _ := strings.Cut(rel, string(filepath.Separator))
		if !strings.EqualFold(name, want) {
			return "", false
		}
		caseAlias = caseAlias || name != want
		rel = rest
	}
	if caseAlias && !homeVolumeFoldsCase(home) {
		return "", false
	}
	return filepath.Clean(rel), true
}

// An empty directory with a numeric name offers no case probe. Look for a
// usable entry higher on the same volume without creating a preview file.
func homeVolumeFoldsCase(home profileLocation) bool {
	var comparison profilePathComparison
	for dir := home.path; ; dir = filepath.Dir(dir) {
		if folds, known := comparison.foldsCase(dir); known {
			return folds
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		info, err := os.Stat(parent)
		if err != nil || info.Sys().(*syscall.Stat_t).Dev != home.info.Sys().(*syscall.Stat_t).Dev {
			return false
		}
	}
}

// resolveExistingPath resolves the symlinks of the longest existing prefix of
// path and keeps the rest as written, so a directory dot is about to create
// compares by where it will really live. A home reached through a symlink and
// the same home spelled through its target are one home.
func resolveExistingPath(path string) string {
	for prefix := path; ; prefix = filepath.Dir(prefix) {
		real, err := filepath.EvalSymlinks(prefix)
		if err == nil {
			if prefix == path {
				return real
			}
			tail, err := filepath.Rel(prefix, path)
			if err != nil {
				return path
			}
			return filepath.Join(real, tail)
		}
		if parent := filepath.Dir(prefix); parent == prefix {
			return path
		}
	}
}

func bunfigPath(rc *RunContext) string {
	if dir := bunfigXDGDir(rc); dir != "" {
		return filepath.Join(dir, ".bunfig.toml")
	}
	return filepath.Join(rc.HomeDir, ".bunfig.toml")
}

// bunfigOutsideHomeWarning reports an XDG_CONFIG_HOME outside the selected
// home, where Bun reads a bunfig dot cannot manage.
func bunfigOutsideHomeWarning(rc *RunContext) string {
	dir, outside := bunfigXDGPlacement(rc)
	if !outside {
		return ""
	}
	return fmt.Sprintf("%s is outside the selected home, so Bun reads %s there instead of %s; set XDG_CONFIG_HOME inside %s to let dot manage the file Bun reads", dir, filepath.Join(dir, ".bunfig.toml"), bunfigPath(rc), rc.HomeDir)
}

func bunfigFile(rc *RunContext) templatedFile {
	return templatedFile{
		templatePath: "node/bunfig.toml.tmpl",
		destPath:     bunfigPath(rc),
		isTemplate:   true,
		perm:         0644,
		owns:         bunfigOwns,
	}
}

// bunfigOwns reports whether an existing bunfig carries dot's header, the
// first line of the file dot would write. Bun reads this file for the user, so
// a bunfig without the header is the user's own config: dot reports it and
// leaves it alone instead of replacing it and backing it up on every run.
func bunfigOwns(old, content []byte) bool {
	header, _, _ := bytes.Cut(content, []byte("\n"))
	first, _, _ := bytes.Cut(old, []byte("\n"))
	return bytes.Equal(first, header)
}

// pnpmDirs returns the directories pnpm expects for its virtual-store/store/cache.
func pnpmDirs(rc *RunContext) []string {
	return []string{
		filepath.Join(rc.HomeDir, ".config", "pnpm"),
		filepath.Join(rc.HomeDir, ".local", "share", "pnpm", "virtual-store"),
		filepath.Join(rc.HomeDir, ".local", "share", "pnpm", "store"),
		filepath.Join(rc.HomeDir, ".cache", "pnpm"),
	}
}

// nodeDirs returns every directory dot has to create before writing node's
// files: pnpm's directories and, when Bun reads the bunfig under
// XDG_CONFIG_HOME, that directory.
func nodeDirs(rc *RunContext) []string {
	dirs := pnpmDirs(rc)
	if dir := bunfigXDGDir(rc); dir != "" {
		dirs = append(dirs, dir)
	}
	return dirs
}

func nodeHome(rc *RunContext) (*os.Root, error) {
	// Without a home every path below would be relative to the working
	// directory, so stop before building the file list at all.
	if rc.HomeDir == "" {
		return nil, errors.New("the node module needs a home to write into: set HOME or DOTFILES_HOME, or pass --home")
	}
	root, err := os.OpenRoot(rc.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("opening node home %q: %w. Check the selected home and its permissions", rc.HomeDir, err)
	}
	return root, nil
}

func nodeTemplates(rc *RunContext) []templatedFile {
	return []templatedFile{pnpmNpmrcFile(rc), bunfigFile(rc)}
}

// Preflight the entire set before creating even the first pnpm directory.
// Keep the root open for all subsequent comparisons and writes.
func nodeTargets(rc *RunContext, root *os.Root) ([]templatedFile, []string, error) {
	files := nodeTemplates(rc)
	for i := range files {
		files[i].root = root
		if err := fileutil.ValidateHomeFile(root, files[i].destPath); err != nil {
			return nil, nil, err
		}
	}

	var missing []string
	for _, dir := range nodeDirs(rc) {
		name, err := fileutil.HomeDirName(root, dir)
		if err != nil {
			return nil, nil, err
		}
		info, err := root.Stat(name)
		switch {
		case errors.Is(err, os.ErrNotExist):
			missing = append(missing, dir)
		case err != nil:
			return nil, nil, fmt.Errorf("checking %s: %w. Check permissions and links inside the selected home", dir, err)
		case !info.IsDir():
			return nil, nil, fmt.Errorf("%s is not a directory. Move it aside and retry", dir)
		}
	}
	return files, missing, nil
}

func checkNodeTargets(rc *RunContext) ([]Change, []string, []string, error) {
	root, err := nodeHome(rc)
	if err != nil {
		// A real apply creates a fresh home when saving state. Preview all
		// targets as missing without creating it or reading unrooted paths.
		if rc.HomeDir != "" && errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(rc.HomeDir); errors.Is(statErr, os.ErrNotExist) {
				var changes []Change
				for _, f := range nodeTemplates(rc) {
					changes = append(changes, f.writeChange())
				}
				return changes, nil, nodeDirs(rc), nil
			}
		}
		return nil, nil, nil, err
	}
	defer root.Close()
	files, missing, err := nodeTargets(rc, root)
	if err != nil {
		return nil, nil, nil, err
	}
	changes, notes, err := checkTemplatedFiles(rc, files)
	return changes, notes, missing, err
}

func (m *NodeModule) Check(ctx context.Context, rc *RunContext) (*CheckResult, error) {
	changes, notes, missing, err := checkNodeTargets(rc)
	if err != nil {
		return nil, err
	}

	for _, dir := range missing {
		changes = append(changes, Change{
			Description: fmt.Sprintf("create directory %s", dir),
			Command:     fmt.Sprintf("mkdir -p %s", dir),
		})
	}
	if warning := bunfigOutsideHomeWarning(rc); warning != "" {
		notes = append(notes, warning)
	}

	// Node.js install via fnm — required so `npm` is usable after apply.
	fnmAvailable := rc.Runner.CommandExists("fnm")
	nodeInstalled := fnmAvailable && fnmHasInstalledVersion(ctx, rc)
	if fnmAvailable && !nodeInstalled {
		changes = append(changes, Change{
			Description: "install Node.js LTS via fnm",
			Command:     "fnm install --lts && fnm default lts-latest",
		})
	}

	// Global npm packages — install through fnm so the apply process resolves npm
	// without depending on shell-injected PATH from `fnm env`.
	if fnmAvailable && nodeInstalled {
		for _, pkg := range globalNpmPackages {
			if !isNpmPackageInstalled(ctx, rc, pkg) {
				changes = append(changes, Change{
					Description: fmt.Sprintf("install global npm package: %s", pkg),
					Command:     fmt.Sprintf("fnm exec --using=default -- npm install -g %s", pkg),
				})
			}
		}
	} else if fnmAvailable && !nodeInstalled {
		// Node will be installed in Apply; the global packages will follow in the same run.
		for _, pkg := range globalNpmPackages {
			changes = append(changes, Change{
				Description: fmt.Sprintf("install global npm package: %s", pkg),
				Command:     fmt.Sprintf("fnm exec --using=default -- npm install -g %s", pkg),
			})
		}
	} else if rc.Runner.CommandExists("npm") {
		// Fallback: fnm not present, but a system npm is available.
		for _, pkg := range globalNpmPackages {
			if !isNpmPackageInstalledViaNpm(ctx, rc, pkg) {
				changes = append(changes, Change{
					Description: fmt.Sprintf("install global npm package: %s", pkg),
					Command:     fmt.Sprintf("npm install -g %s", pkg),
				})
			}
		}
	}

	return &CheckResult{Satisfied: len(changes) == 0, Changes: changes, Notes: notes}, nil
}

// fnmHasInstalledVersion returns true when fnm reports at least one installed Node version.
func fnmHasInstalledVersion(ctx context.Context, rc *RunContext) bool {
	result, err := rc.Runner.RunQuery(ctx, "fnm", "list")
	if err != nil {
		return false
	}
	if result.ExitCode != 0 {
		return false
	}
	return parseFnmHasVersion(result.Stdout)
}

// parseFnmHasVersion inspects `fnm list` output and reports whether any installed
// Node version line is present. fnm prints lines like "* v20.11.0 default" — we
// look for any line containing a "vN" token.
func parseFnmHasVersion(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		for _, tok := range strings.Fields(line) {
			tok = strings.TrimLeft(tok, "*")
			if len(tok) >= 2 && tok[0] == 'v' && tok[1] >= '0' && tok[1] <= '9' {
				return true
			}
		}
	}
	return false
}

// isNpmPackageInstalled checks if a global npm package is installed under the
// fnm-managed default Node version.
func isNpmPackageInstalled(ctx context.Context, rc *RunContext, pkg string) bool {
	result, err := rc.Runner.RunQuery(ctx, "fnm", "exec", "--using=default", "--", "npm", "list", "-g", "--depth=0", pkg)
	if err != nil {
		return false
	}
	return result.ExitCode == 0
}

// isNpmPackageInstalledViaNpm checks via a system-level `npm` (no fnm).
func isNpmPackageInstalledViaNpm(ctx context.Context, rc *RunContext, pkg string) bool {
	result, err := rc.Runner.RunQuery(ctx, "npm", "list", "-g", "--depth=0", pkg)
	if err != nil {
		return false
	}
	return result.ExitCode == 0
}

func (m *NodeModule) Apply(ctx context.Context, rc *RunContext) (*ApplyResult, error) {
	var messages []string

	root, err := nodeHome(rc)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files, missing, err := nodeTargets(rc, root)
	if err != nil {
		return nil, err
	}
	for _, dir := range missing {
		name, err := fileutil.HomeDirName(root, dir)
		if err != nil {
			return nil, err
		}
		if !rc.Runner.DryRun {
			if err := root.MkdirAll(name, 0755); err != nil {
				return nil, fmt.Errorf("creating directory %s: %w. Check write permissions and links inside the selected home", dir, err)
			}
		}
		messages = append(messages, fmt.Sprintf("created %s", dir))
	}

	// Render and write the pnpm npmrc and the global bunfig
	fileMessages, err := applyTemplatedFiles(rc, files)
	if err != nil {
		return nil, err
	}
	messages = append(messages, fileMessages...)
	if warning := bunfigOutsideHomeWarning(rc); warning != "" {
		messages = append(messages, ui.MarkWarn+" "+warning)
	}

	// Ensure a Node.js version is installed via fnm so npm is usable after apply.
	fnmAvailable := rc.Runner.CommandExists("fnm")
	if fnmAvailable && !fnmHasInstalledVersion(ctx, rc) {
		if err := rc.Runner.RunAttached(ctx, "fnm", "install", "--lts"); err != nil {
			messages = append(messages, fmt.Sprintf(ui.MarkWarn+" fnm install --lts failed: %v", err))
		} else {
			messages = append(messages, "installed Node.js LTS via fnm")
			if _, err := rc.Runner.Run(ctx, "fnm", "default", "lts-latest"); err != nil {
				messages = append(messages, fmt.Sprintf(ui.MarkWarn+" fnm default lts-latest failed: %v", err))
			}
		}
	}

	// Install global npm packages — prefer fnm exec so it works even when shell
	// init hasn't been re-sourced for this process.
	switch {
	case fnmAvailable && fnmHasInstalledVersion(ctx, rc):
		for _, pkg := range globalNpmPackages {
			if isNpmPackageInstalled(ctx, rc, pkg) {
				continue
			}
			if _, err := rc.Runner.Run(ctx, "fnm", "exec", "--using=default", "--", "npm", "install", "-g", pkg); err != nil {
				messages = append(messages, fmt.Sprintf(ui.MarkWarn+" failed to install %s: %v", pkg, err))
			} else {
				messages = append(messages, fmt.Sprintf("installed global npm: %s", pkg))
			}
		}
	case rc.Runner.CommandExists("npm"):
		for _, pkg := range globalNpmPackages {
			if isNpmPackageInstalledViaNpm(ctx, rc, pkg) {
				continue
			}
			if _, err := rc.Runner.Run(ctx, "npm", "install", "-g", pkg); err != nil {
				messages = append(messages, fmt.Sprintf(ui.MarkWarn+" failed to install %s: %v", pkg, err))
			} else {
				messages = append(messages, fmt.Sprintf("installed global npm: %s", pkg))
			}
		}
	default:
		messages = append(messages, ui.MarkWarn+" npm not found — skipping global package install (install node via fnm first)")
	}

	return &ApplyResult{Changed: len(messages) > 0, Messages: messages}, nil
}

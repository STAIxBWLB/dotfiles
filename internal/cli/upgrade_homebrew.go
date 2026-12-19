package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// homebrewDot is a dot binary that Homebrew installed, from the formula at
// <prefix>/Cellar/<formula>/<version>/bin/dot or, with cask set, from the cask
// at <prefix>/Caskroom/<formula>/<version>/dot (#344). formula names either.
type homebrewDot struct {
	prefix, formula string
	cask            bool
}

// homebrewDotFor reports whether the resolved executable sits in a Homebrew
// Cellar or Caskroom. Homebrew links prefix/bin/dot into either, so the
// resolved path carries /Cellar/ or /Caskroom/ on every prefix layout
// (/opt/homebrew, /usr/local, linuxbrew) (#233).
func homebrewDotFor(execPath string) (homebrewDot, bool) {
	p := filepath.ToSlash(execPath)
	for _, dir := range []string{"/Cellar/", "/Caskroom/"} {
		i := strings.Index(p, dir)
		if i < 0 {
			continue
		}
		name, _, _ := strings.Cut(p[i+len(dir):], "/")
		return homebrewDot{prefix: filepath.FromSlash(p[:i]), formula: name, cask: dir == "/Caskroom/"}, name != ""
	}
	return homebrewDot{}, false
}

func (h homebrewDot) brew() string { return filepath.Join(h.prefix, "bin", "brew") }

// optDot is the stable link to the installed version. For a formula it is the
// formula's own opt link: unlike prefix/bin/dot, which another formula
// (graphviz) can own, brew always points it at the keg it installed. A cask
// has no opt link; its binary stanza owns prefix/bin/dot, and brew does not
// install the cask while another package holds that path.
func (h homebrewDot) optDot() string {
	if h.cask {
		return filepath.Join(h.prefix, "bin", "dot")
	}
	return filepath.Join(h.prefix, "opt", h.formula, "bin", "dot")
}

// root holds every installed version.
func (h homebrewDot) root() string {
	if h.cask {
		return filepath.Join(h.prefix, "Caskroom", h.formula)
	}
	return filepath.Join(h.prefix, "Cellar", h.formula)
}

// kind is the brew flag that selects the install's type; noun names it.
func (h homebrewDot) kind() string {
	if h.cask {
		return "--cask"
	}
	return "--formula"
}

func (h homebrewDot) noun() string { return strings.TrimPrefix(h.kind(), "--") }

// upgradeRun runs a command for the Homebrew update path and returns its
// stdout; show also streams the output to the terminal. Tests replace it and
// upgradeAcquire to script brew and launchctl.
var upgradeRun = func(ctx context.Context, show bool, name string, args ...string) (string, error) {
	r := exec.NewRunner(false, slog.New(slog.DiscardHandler))
	run := r.RunQuery
	if show {
		run = r.RunTee
	}
	res, err := run(ctx, name, args...)
	if res == nil {
		return "", err
	}
	return res.Stdout, err
}

var upgradeAcquire = resourceguard.Acquire
var upgradeReloadLaunchAgents = reloadDotLaunchAgents

type brewFormula struct {
	FullName string `json:"full_name"`
	Pinned   bool   `json:"pinned"`
	Versions struct {
		Stable string `json:"stable"`
	} `json:"versions"`
}

// upgradeHomebrew upgrades a Homebrew-installed dot through the brew that
// owns it, then reloads the LaunchAgents that run it (#235). dot never writes
// into the Cellar itself.
func upgradeHomebrew(ctx context.Context, p *Printer, h homebrewDot, current, latest string, dryRun bool, wait time.Duration) error {
	if os.Geteuid() == 0 {
		return fmt.Errorf("this dot binary belongs to Homebrew, which does not run as root; run dot update as the user who owns %s", h.prefix)
	}
	if !dryRun {
		release, err := acquireMaintenanceSlot(ctx, p, wait, func(ctx context.Context) (func(), error) {
			return upgradeAcquire(ctx, resourceguard.Options{Purpose: "dot update", ScopeKey: "tooling", Unbounded: true})
		})
		if err != nil {
			return fmt.Errorf("the Homebrew upgrade needs the maintenance slot: %w; %s", err, retrySlotHint(wait))
		}
		defer release()
	}
	// A signal must not SIGKILL brew mid-link: brew gets the terminal's SIGINT
	// itself and cleans up, while dot waits for it.
	work := context.WithoutCancel(ctx)
	brew := func(args ...string) error {
		line := "brew " + strings.Join(args, " ")
		if dryRun {
			p.DryRun("run: %s", line)
			return nil
		}
		p.Line("\nRunning %s...", line)
		if _, err := upgradeRun(work, true, h.brew(), args...); err != nil {
			return fmt.Errorf("%s: %w", line, err)
		}
		return nil
	}

	before, _ := filepath.EvalSymlinks(h.optDot())
	info, err := brewInfo(ctx, h)
	if err != nil {
		return err
	}
	if info.Pinned {
		return fmt.Errorf("the %s formula is pinned; run `brew unpin %s` to let dot update upgrade it", info.FullName, h.formula)
	}
	if compareSemver(info.Versions.Stable, latest) < 0 {
		// Homebrew's auto-update skips a tap fetched within
		// HOMEBREW_AUTO_UPDATE_SECS, so a fresh release is not visible yet.
		if err := brew("update"); err != nil {
			return err
		}
		if !dryRun {
			// Once the tap retires the formula, brew update moves a formula
			// install to the cask itself (tap_migrations.json, #344).
			if cask := (homebrewDot{prefix: h.prefix, formula: h.formula, cask: true}); !h.cask && caskInstalled(cask) {
				p.Line("Homebrew moved %s from the formula to the cask. Guard hooks and the container shim can still run the formula's opt link: re-run `dot guard enable` and `dot apply` where you use them, run `dot noindex uninstall` as each user for whom an older release scheduled the noindex sweep, then remove the old keg with `brew uninstall --formula --force %s`.", h.formula, h.formula)
				h = cask
			}
			if info, err = brewInfo(ctx, h); err != nil {
				return err
			}
			if compareSemver(info.Versions.Stable, latest) < 0 {
				// No Caskroom, or the tap still has both: brew left the formula.
				if _, err := readTapRecipeSource(homebrewDot{prefix: h.prefix, formula: h.formula, cask: true}); err == nil && !h.cask {
					return fmt.Errorf("dot %s ships as the Homebrew cask %s, and this install is the formula, which brew update did not move to the cask; run `brew uninstall --formula --force %s && brew install --cask %s`, then dot update again", latest, info.FullName, h.formula, info.FullName)
				}
				return fmt.Errorf("dot %s is released, but the Homebrew tap still offers %s %s: a release reaches the tap a few minutes later, once the tap's audit passes; run dot update again shortly", latest, info.FullName, info.Versions.Stable)
			}
		}
	}
	upgradeErr := brew("upgrade", h.kind(), info.FullName)
	if upgradeErr == nil && !dryRun {
		var installed string
		if installed, upgradeErr = upgradedVersion(work, h, latest); upgradeErr == nil {
			p.Line("Upgraded: %s "+ui.MarkNext+" %s (Homebrew)", current, installed)
		}
	}
	// brew installs each version in its own keg. Reload whenever the opt link
	// moved, even when brew or the check failed afterwards, since the jobs then
	// fail their next spawn; an unchanged link leaves healthy jobs running.
	if after, _ := filepath.EvalSymlinks(h.optDot()); !dryRun && after == before {
		return upgradeErr
	}
	return errors.Join(upgradeErr, upgradeReloadLaunchAgents(work, p, h, dryRun))
}

// upgradedVersion reads `<optDot> --version` ("dot version X (commit)")
// and accepts X at or above latest: a newer release can reach the tap between
// the GitHub check and brew update.
func upgradedVersion(ctx context.Context, h homebrewDot, latest string) (string, error) {
	dot := h.optDot()
	version, err := readDotBinaryVersion(ctx, dot)
	if err != nil {
		return "", fmt.Errorf("checking %s after brew upgrade: %w", dot, err)
	}
	if compareSemver(version, latest) < 0 {
		return "", fmt.Errorf("brew upgrade returned, but %s reports %q, not %s or newer", dot, version, latest)
	}
	return version, nil
}

// brewInfo reads the formula's or the cask's metadata; a cask's full_token
// and version fill FullName and Versions.Stable.
func brewInfo(ctx context.Context, h homebrewDot) (brewFormula, error) {
	out, err := upgradeRun(ctx, false, h.brew(), "info", "--json=v2", h.kind(), h.formula)
	if err != nil {
		return brewFormula{}, fmt.Errorf("reading Homebrew metadata for %s: %w", h.formula, err)
	}
	var info struct {
		Formulae []brewFormula `json:"formulae"`
		Casks    []struct {
			FullToken string `json:"full_token"`
			Version   string `json:"version"`
		} `json:"casks"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return brewFormula{}, fmt.Errorf("parsing Homebrew metadata for %s: %w", h.formula, err)
	}
	if h.cask {
		if len(info.Casks) != 1 || info.Casks[0].FullToken == "" {
			return brewFormula{}, fmt.Errorf("brew info --cask %s returned %d casks, want 1", h.formula, len(info.Casks))
		}
		var cask brewFormula
		cask.FullName, cask.Versions.Stable = info.Casks[0].FullToken, info.Casks[0].Version
		return cask, nil
	}
	if len(info.Formulae) != 1 || info.Formulae[0].FullName == "" {
		return brewFormula{}, fmt.Errorf("brew info --formula %s returned %d formulae, want 1", h.formula, len(info.Formulae))
	}
	return info.Formulae[0], nil
}

// caskInstalled reports whether the cask's binary link resolves into its
// Caskroom.
func caskInstalled(h homebrewDot) bool {
	_, _, err := managedHomebrewOptBinary(h)
	return err == nil
}

// reloadDotLaunchAgents boots out and bootstraps every loaded dot LaunchAgent
// whose program resolves into this install's Cellar or Caskroom directory.
// After brew replaces the binary, launchd fails the job's next spawn
// (`spawn failed`, `needs LWCR update`) until it is loaded again (#233,
// #235). A job that is not loaded, such as a paused sync, stays unloaded, and
// the sync pause gate is not touched. bootout stops a run in progress with
// SIGTERM, which dot handles as an interrupt; RunAtLoad jobs then run once at
// once. A signal does not cut a reload short: a job booted out is always
// bootstrapped again.
func reloadDotLaunchAgents(ctx context.Context, p *Printer, h homebrewDot, dryRun bool) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("finding LaunchAgents: %w", err)
	}
	plists, err := filepath.Glob(filepath.Join(home, "Library", "LaunchAgents", "com.dotfiles.*.plist"))
	if err != nil {
		return err
	}
	cellar := h.root() + string(filepath.Separator)
	domain := guiTarget()
	var failed []string
	for _, plist := range plists {
		label := strings.TrimSuffix(filepath.Base(plist), ".plist")
		out, err := upgradeRun(ctx, false, "launchctl", "print", domain+"/"+label)
		if err != nil {
			continue // not loaded
		}
		resolved, err := filepath.EvalSymlinks(launchdProgram(out))
		if err != nil || !strings.HasPrefix(resolved, cellar) {
			continue
		}
		if dryRun {
			p.DryRun("reload %s", label)
			continue
		}
		if err := reloadLaunchAgent(ctx, domain, label, plist); err != nil {
			p.Warn("reloading %s: %v; reload it with `launchctl bootout %s/%s; launchctl bootstrap %s %s`", label, err, domain, label, domain, plist)
			failed = append(failed, label)
			continue
		}
		p.Line("Reloaded %s", label)
	}
	if len(failed) > 0 {
		return fmt.Errorf("could not reload %s", strings.Join(failed, ", "))
	}
	return nil
}

// launchdProgram reads the job's top-level `program = ` line from
// `launchctl print`; nested blocks are indented further.
func launchdProgram(dump string) string {
	for _, line := range strings.Split(dump, "\n") {
		if v, ok := strings.CutPrefix(line, "\tprogram = "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// upgradePoll paces the wait for a booted-out job to leave the domain.
var upgradePoll = 200 * time.Millisecond

func reloadLaunchAgent(ctx context.Context, domain, label, plist string) error {
	target := domain + "/" + label
	// bootout can report an error while the job is still exiting; whether
	// the job left the domain is what decides.
	_, _ = upgradeRun(ctx, false, "launchctl", "bootout", target)
	gone := false
	for range 100 { // the job's exit timeout is at most 20s by default
		if _, err := upgradeRun(ctx, false, "launchctl", "print", target); err != nil {
			gone = true
			break
		}
		time.Sleep(upgradePoll)
	}
	if !gone {
		return fmt.Errorf("still loaded after bootout")
	}
	var err error
	for range 3 {
		if _, err = upgradeRun(ctx, false, "launchctl", "bootstrap", domain, plist); err == nil {
			return nil
		}
		if _, printErr := upgradeRun(ctx, false, "launchctl", "print", target); printErr == nil {
			return nil // loaded despite the reported error
		}
		time.Sleep(upgradePoll)
	}
	return err
}

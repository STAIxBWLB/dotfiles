package syncer

import (
	"context"
	"fmt"
	"io"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/template"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// CheckRsync checks if rsync is installed and returns its version.
// RemoteRsyncPath resolves an rsync on the peer that can actually serve a
// modern client, and returns the value for --rsync-path (empty means "the
// default is fine").
//
// ponytail: known ceiling. See docs/CEILINGS.md (preview protocol limit).
// macOS 26 replaced rsync with openrsync, which reports "protocol version 29 /
// rsync 2.6.9 compatible" and cannot receive -aHAX from a 3.x client: the real
// transfer dies with "error in rsync protocol data stream (code 12)". A
// --dry-run does NOT surface this, because it never ships file data - so this
// has to be probed before the transfer, not discovered during it.
//
// Two traps this navigates. A non-interactive ssh shell does not source the
// Homebrew shellenv, so bare `rsync` resolves to /usr/bin/rsync even on a
// machine that has a proper 3.x installed two directories away. And the probe
// must therefore try absolute paths rather than trust PATH.
func RemoteRsyncPath(ctx context.Context, runner *exec.Runner, host string) (string, error) {
	candidates := []string{"rsync", "/opt/homebrew/bin/rsync", "/usr/local/bin/rsync"}
	var lastVer string
	for _, cand := range candidates {
		res, err := runner.Run(ctx, "ssh",
			"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", host,
			cand+" --version 2>&1 | head -2")
		if err != nil {
			continue
		}
		ver := strings.TrimSpace(res.Stdout)
		if ver == "" {
			continue
		}
		lastVer = ver
		if remoteRsyncUsable(ver) {
			if cand == "rsync" {
				return "", nil // default is fine
			}
			return cand, nil
		}
	}
	if lastVer == "" {
		return "", fmt.Errorf("no rsync found on %s", host)
	}
	return "", fmt.Errorf("peer %s only offers openrsync/2.x (%q), which cannot receive -aHAX; install rsync 3.x there (brew install rsync)",
		host, firstLine(lastVer))
}

// localRsyncCandidates are probed in order by LocalRsyncPath. Tests swap them
// for fixtures; production never changes them.
var localRsyncCandidates = []string{"rsync", "/opt/homebrew/bin/rsync", "/usr/local/bin/rsync"}

// LocalRsyncPath resolves the local rsync client a peer run must use and
// returns its absolute path and version banner.
//
// The trap RemoteRsyncPath navigates exists on this side too: a non-login
// shell (an ssh command, `zsh -l -s` fed by a pipe, a plain script) puts
// /usr/bin ahead of Homebrew, so bare `rsync` is openrsync on macOS 26 even
// with rsync 3.x installed. openrsync escapes non-ASCII names in --out-format
// as \#ooo, and the inventory then rejected valid NFD names as unnormalized
// (#175). Every local invocation of a peer run uses the path returned here.
func LocalRsyncPath(ctx context.Context, runner *exec.Runner) (string, string, error) {
	return localRsyncPath(ctx, runner, localRsyncCandidates)
}

func localRsyncPath(ctx context.Context, runner *exec.Runner, candidates []string) (string, string, error) {
	var rejected []string
	seen := map[string]bool{}
	for _, cand := range candidates {
		path := cand
		if !filepath.IsAbs(path) {
			found, err := osexec.LookPath(cand)
			if err != nil {
				continue
			}
			if path, err = filepath.Abs(found); err != nil {
				continue
			}
		}
		if seen[path] {
			continue
		}
		seen[path] = true
		res, err := runner.RunQuery(ctx, path, "--version")
		if err != nil {
			continue
		}
		ver := strings.TrimSpace(res.Stdout)
		if remoteRsyncUsable(ver) {
			return path, firstLine(ver), nil
		}
		rejected = append(rejected, fmt.Sprintf("%s (%s)", path, strings.ReplaceAll(ver, "\n", ", ")))
	}
	if len(rejected) == 0 {
		return "", "", fmt.Errorf("no local rsync found (tried %s); install rsync 3.x (brew install rsync)", strings.Join(candidates, ", "))
	}
	return "", "", fmt.Errorf("local rsync is openrsync or 2.x: %s; sync needs rsync 3.x (brew install rsync)", strings.Join(rejected, "; "))
}

// ResolvePushRsync pins a modern client for a local mirror push that needs one:
// deletes with backups require rsync 3.x, and so does a filter rule an older
// client can read differently (#804). Any other push keeps its client. It runs
// before planning or normalization can change anything.
func ResolvePushRsync(ctx context.Context, runner *exec.Runner, cfg *Config) error {
	return resolveMirrorRsync(ctx, runner, cfg, "push", cfg.Propagation.Delete, cfg.FilterMode)
}

// ResolveFetchRsync is ResolvePushRsync for a fetch, which deletes nothing and
// uses no include.txt.
func ResolveFetchRsync(ctx context.Context, runner *exec.Runner, cfg *Config) error {
	return resolveMirrorRsync(ctx, runner, cfg, "fetch", false, FilterModeExclude)
}

// resolveMirrorRsync refuses a bad filter rule, then pins rsync 3.x on cfg when
// this run needs it. Push and fetch both start here.
func resolveMirrorRsync(ctx context.Context, runner *exec.Runner, cfg *Config, op string, deletes bool, mode FilterMode) error {
	if err := CheckFilterRules(cfg); err != nil {
		return err
	}
	if cfg.Target.IsSSH() {
		return nil
	}
	need, remedy := "to delete with a backup", "brew install rsync"
	if !deletes {
		file, rule, err := modernRsyncRule(cfg, mode)
		if err != nil || rule == "" {
			return err
		}
		need = fmt.Sprintf("for filter rule %q in %s", rule, file)
		remedy += ", or write the rule with plain names, single * and ? only"
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s interrupted: %w", op, err)
	}
	candidates := localRsyncCandidates
	if cfg.RsyncPath != "" {
		candidates = append([]string{cfg.RsyncPath}, candidates...)
	}
	path, _, err := localRsyncPath(ctx, runner, candidates)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s interrupted: %w", op, err)
	}
	if err != nil {
		return fmt.Errorf("rsync 3.x is needed %s; %s: %w", need, remedy, err)
	}
	cfg.RsyncPath = path
	return nil
}

// simpleRule reports whether every rsync client reads the rule the same way:
// plain names, single * and ?. openrsync differs in some of the other forms, and
// nobody has a full list of those, so any other form needs rsync 3.x.
func simpleRule(rule string) bool {
	return !strings.ContainsAny(rule, `[\`) && !strings.Contains(rule, "**")
}

// modernRsyncRule returns the first rule of this run that is not simple, with
// its file. A shipped rule does not count while the plain rule that covers it,
// such as .git for **/.git/, is there too.
func modernRsyncRule(cfg *Config, mode FilterMode) (file, rule string, err error) {
	layers := filterRuleLayers(cfg)
	if normalizeFilterMode(mode) != FilterModeInclude {
		layers = layers[:1]
	}
	for _, layer := range layers {
		for _, rule := range layer.rules {
			if rule = strings.TrimSpace(rule); !strings.HasPrefix(rule, "#") && !simpleRule(rule) {
				return layer.file, rule, nil
			}
		}
	}

	content, err := template.NewEngine().ReadStatic(excludesTemplatePath)
	if err != nil {
		return "", "", fmt.Errorf("reading embedded excludes: %w", err)
	}
	shipped, err := parsePatternLines(content)
	if err != nil {
		return "", "", err
	}
	for _, path := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
		patterns, err := loadExcludeFile(path, "")
		if err != nil {
			return "", "", err
		}
		for _, p := range patterns {
			plain := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(p.raw, "**/"), "/**"), "/")
			covered := slices.Contains(shipped, p.raw) && slices.ContainsFunc(patterns, func(o excludePattern) bool { return o.raw == plain })
			if !simpleRule(p.raw) && !covered {
				return path, p.raw, nil
			}
		}
	}
	return "", "", nil
}

// rsyncBin is the local rsync client for this run: the binary a peer run
// resolved and verified, else the PATH lookup made when the config was
// resolved, else bare "rsync".
func (c *Config) rsyncBin() string {
	if c != nil && c.RsyncPath != "" {
		return c.RsyncPath
	}
	return "rsync"
}

// resolvePeerRsync pins both rsync ends of a peer run: the local client
// (absolute path, 3.x) and the remote --rsync-path. Both fail before any
// transfer.
func resolvePeerRsync(ctx context.Context, probe *exec.Runner, cfg *Config) error {
	local, _, err := LocalRsyncPath(ctx, probe)
	if err != nil {
		return err
	}
	cfg.RsyncPath = local
	rp, err := RemoteRsyncPath(ctx, probe, cfg.Target.Host)
	if err != nil {
		return err
	}
	cfg.RemoteRsyncPath = rp
	return nil
}

func remoteRsyncUsable(version string) bool {
	v := strings.ToLower(version)
	if strings.Contains(v, "openrsync") {
		return false
	}
	// "rsync  version 2.6.9" and the "2.6.9 compatible" banner both disqualify.
	if strings.Contains(v, "version 2.") {
		return false
	}
	return strings.Contains(v, "version 3.") || strings.Contains(v, "version 4.")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func CheckRsync(runner *exec.Runner) (string, bool) {
	if !runner.CommandExists("rsync") {
		return "", false
	}
	result, err := runner.Run(context.Background(), "rsync", "--version")
	if err != nil {
		return "", false
	}
	// First line: "rsync  version 3.3.0  protocol version 31"
	lines := strings.Split(strings.TrimSpace(result.Stdout), "\n")
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0]), true
	}
	return "unknown", true
}

// InstallRsync installs rsync via brew or apt. Progress lines go to out;
// a nil out means process stdout.
func InstallRsync(ctx context.Context, runner *exec.Runner, out io.Writer) error {
	out = ui.Output(outOrStdout(out))
	brew := exec.NewBrew(runner)
	if brew.IsAvailable() {
		fmt.Fprintf(out, "  %s Installing rsync via Homebrew...\n", ui.MarkerColumn(ui.RenderMarker(ui.MarkPending)))
		return brew.Install(ctx, []string{"rsync"})
	}

	if runtime.GOOS == "linux" {
		fmt.Fprintf(out, "  %s Installing rsync via apt...\n", ui.MarkerColumn(ui.RenderMarker(ui.MarkPending)))
		_, err := runner.Run(ctx, "sudo", "apt-get", "install", "-y", "rsync")
		return err
	}

	return fmt.Errorf("cannot auto-install rsync: install Homebrew first or use your package manager")
}

// CheckSSH verifies SSH connectivity to a remote host (5s timeout).
func CheckSSH(ctx context.Context, runner *exec.Runner, host string) error {
	timeoutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := runner.Run(timeoutCtx, "ssh",
		"-o", "ConnectTimeout=5",
		"-o", "BatchMode=yes",
		// ponytail: known ceiling. See docs/CEILINGS.md (first-contact trust).
		"-o", "StrictHostKeyChecking=accept-new",
		host, "echo ok")
	if err != nil {
		if timeoutCtx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("SSH to %s timed out (5s) — check VPN/network", host)
		}
		return fmt.Errorf("SSH to %s failed: %w", host, err)
	}
	return nil
}

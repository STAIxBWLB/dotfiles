package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// PeerStatusSchemaVersion is the schema version of the `dot peer status --json`
// document. The encoder lives in cli (D-12); the version is shared because the
// coordinator check below reads the same document off the remote machine.
const PeerStatusSchemaVersion = 1

// peerInventoryArgs are the dry-run flags both peer inventories share. -l -D
// itemize links, FIFOs, sockets and devices as records instead of warnings
// (#523), and --super keeps a non-root receiver from still warning about
// devices; the parser skips them by type. Nothing is written in a dry run.
func peerInventoryArgs(extra ...string) []string {
	return append([]string{"-r", "-l", "-D", "--super", "-8", "--dry-run"}, extra...)
}

// peerRemoteInventory uses an empty dry-run destination as a portable remote
// listing. `rsync --list-only` ignores --out-format on Apple's rsync, while a
// dry-run against an empty destination emits every remote file through the
// same rsync implementation used by the real transfer. No remote state is
// changed and paths omitted from the listing are unambiguously absent.
func peerRemoteInventory(ctx context.Context, runner *exec.Runner, cfg *Config, rf runtimeFilters, baseline map[string]Fingerprint) (PeerSnapshot, error) {
	if cfg == nil || !cfg.Target.IsSSH() {
		return nil, fmt.Errorf("peer inventory: target is not SSH")
	}
	root, err := os.MkdirTemp("", "dot-peer-inventory-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)

	// -8 keeps rsync 3.x from escaping high-bit bytes as \#ooo, which it does
	// for every non-ASCII name when the locale is C (a bare ssh command, a
	// launchd job). The names must arrive as bytes for the NFD check.
	args := peerInventoryArgs("--out-format=@@%i\t%l\t%M\t%n")
	args = append(args, PeerFilterArgs(cfg, rf)...)
	remoteRsync := cfg.RemoteRsyncPath
	if remoteRsync == "" {
		remoteRsync = "rsync"
	}
	// Force both rsync processes to render %M in UTC. A fixed offset obtained
	// from `date +%z` is wrong for historical timestamps across DST changes.
	args = append(args, "--rsync-path=env TZ=UTC "+remoteRsync)
	args = append(args, "-e", "ssh -o BatchMode=yes -o ConnectTimeout=5", cfg.Target.RsyncDest(), root+"/")
	res, runErr := runner.Run(ctx, "env", append([]string{"TZ=UTC", cfg.rsyncBin()}, args...)...)
	if runErr != nil {
		return nil, fmt.Errorf("peer inventory: %w", runErr)
	}
	requireNFD := NFDMigrationMarked(cfg.LocalPaths.WorkspaceRoot)
	snap, err := parsePeerRemoteInventory(res.Stdout, time.UTC, baseline, requireNFD)
	if errors.Is(err, errPeerNameNotNFD) {
		// The name lives on the peer, so the fix runs there (#182).
		return nil, fmt.Errorf("%w on %s; run there: dot sync names normalize --store=peer --yes (dot peer doctor counts them)", err, cfg.Target.Host)
	}
	return snap, err
}

// errPeerNameNotNFD marks an inventory name the NFD-marked workspace
// requires in NFD but the peer holds in another form.
var errPeerNameNotNFD = errors.New("not NFD-normalized")

// remoteDotCandidates are the shell words the peer probe expands into dot
// candidates, in preference order for equal versions. Tests replace them so
// a probe never reaches a dot installed on the test host.
var remoteDotCandidates = `"$HOME/.local/bin/dot" /opt/homebrew/bin/dot /usr/local/bin/dot /home/linuxbrew/.linuxbrew/bin/dot "$(command -v dot 2>/dev/null || true)"`

// remoteDotProbe lists every executable dot candidate on the peer with the
// first line of its --version banner, one "path<TAB>banner" line each.
func remoteDotProbe(candidates string) string {
	return `# dot-peer: list dot candidates
for c in ` + candidates + `; do
  [ -n "$c" ] && [ -x "$c" ] || continue
  printf '%s\t%s\n' "$c" "$("$c" --version 2>/dev/null | head -n 1)"
done`
}

// remoteDot is the peer's dot binary a run talks to.
type remoteDot struct {
	Path    string
	Banner  string // first --version line, e.g. "dot version 2.70.22 (388a398)"
	release []int  // nil for a dev build or an unreadable banner
	// Pinned says the peer config's remote_dot chose it.
	Pinned bool
	// Passed names the other dot installs the probe passed over, "path
	// (banner)" each; copies of the chosen version are left out.
	Passed []string
}

// Unreleased reports a chosen binary that is not a release build and that no
// remote_dot pin asked for: the fallback when the peer has nothing newer.
func (d *remoteDot) Unreleased() bool {
	return d != nil && d.release == nil && !d.Pinned
}

// String renders the binary for notices: path and version together.
func (d *remoteDot) String() string {
	if d == nil {
		return "unknown"
	}
	banner := d.Banner
	if banner == "" {
		banner = "no version banner"
	}
	return d.Path + " (" + banner + ")"
}

// dotRelease parses "dot version 2.70.22 (sha)" into [2 70 22]. A dev build
// ("dot version dev (sha)") and anything unreadable yield nil.
func dotRelease(banner string) []int {
	fields := strings.Fields(banner)
	if len(fields) < 3 || fields[1] != "version" {
		return nil
	}
	return parseRelease(fields[2])
}

// parseRelease parses "2.70.22" (optionally "v"-prefixed); nil otherwise.
func parseRelease(v string) []int {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return nil
	}
	out := make([]int, 3)
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil
		}
		out[i] = n
	}
	return out
}

// dotVersionsDiffer reports two releases that differ: the local version
// string ("2.70.22 (sha)", as cobra renders it) against the peer's banner. A
// dev build on either side is not compared.
func dotVersionsDiffer(local string, remote *remoteDot) bool {
	fields := strings.Fields(local)
	if len(fields) == 0 || remote == nil || remote.release == nil {
		return false
	}
	mine := parseRelease(fields[0])
	return mine != nil && (releaseNewer(mine, remote.release) || releaseNewer(remote.release, mine))
}

// peerDotOlder names the peer's dot when its release is older than local;
// "" otherwise, and for a dev build on either side.
func peerDotOlder(local string, remote *remoteDot) string {
	fields := strings.Fields(local)
	if len(fields) == 0 || remote == nil || remote.release == nil {
		return ""
	}
	if mine := parseRelease(fields[0]); mine != nil && releaseNewer(mine, remote.release) {
		return remote.String()
	}
	return ""
}

func releaseNewer(a, b []int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// pickRemoteDot chooses the newest release among the probed candidates, so a
// stale dev build at ~/.local/bin/dot no longer shadows the installed
// release (#176). A dev build is used only when nothing else exists; the
// sync and doctor then name it (Unreleased). A candidate whose banner is not
// dot's (Graphviz also installs a `dot`) is ignored unless pinned.
func pickRemoteDot(probe string, pinned bool) (*remoteDot, error) {
	var all []*remoteDot
	seen := map[string]bool{}
	for _, line := range strings.Split(probe, "\n") {
		path, banner, ok := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		banner = strings.TrimSpace(banner)
		if !ok || path == "" || seen[path] || (!pinned && !strings.HasPrefix(banner, "dot version ")) {
			continue
		}
		seen[path] = true
		all = append(all, &remoteDot{Path: path, Banner: banner, release: dotRelease(banner), Pinned: pinned})
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("peer dot binary is missing from supported install locations")
	}
	best := all[0]
	for _, cand := range all[1:] {
		if cand.release != nil && (best.release == nil || releaseNewer(cand.release, best.release)) {
			best = cand
		}
	}
	for _, cand := range all {
		if cand != best && cand.Banner != best.Banner {
			best.Passed = append(best.Passed, cand.String())
		}
	}
	return best, nil
}

// resolveRemoteDot probes the peer once per run and caches the choice on the
// config. The peer profile's remote_dot pins the path (the way to use a dev
// build, read by scheduled runs too); it must still exist and run there.
func resolveRemoteDot(ctx context.Context, runner *exec.Runner, cfg *Config) (*remoteDot, error) {
	if cfg.remoteDot != nil {
		return cfg.remoteDot, nil
	}
	dot, err := probePeerDot(ctx, runner, cfg.Target.Host, cfg.RemoteDot)
	if err != nil {
		return nil, err
	}
	cfg.remoteDot = dot
	return dot, nil
}

// probePeerDot picks the dot on host: pin (a remote_dot) when set, which
// must exist and run there, else the newest release among the candidates.
func probePeerDot(ctx context.Context, runner *exec.Runner, host, pin string) (*remoteDot, error) {
	candidates := remoteDotCandidates
	pinned := strings.TrimSpace(pin)
	if pinned != "" {
		candidates = remoteShellPath(pinned)
	}
	res, err := runner.Run(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", host, remoteDotProbe(candidates))
	if err != nil {
		// The command is the whole probe script; say what failed instead.
		var cmdErr *exec.CmdError
		// %w keeps ssh's exit status for the process exit code.
		if errors.As(err, &cmdErr) {
			if details := cmdErr.Details(); details != "" {
				return nil, fmt.Errorf("peer dot probe on %s: %w: %s", host, cmdErr.Err, details)
			}
			return nil, fmt.Errorf("peer dot probe on %s: %w", host, cmdErr.Err)
		}
		return nil, fmt.Errorf("peer dot probe on %s: %w", host, err)
	}
	dot, err := pickRemoteDot(res.Stdout, pinned != "")
	if err != nil {
		if pinned != "" {
			return nil, fmt.Errorf("remote_dot %q in the peer config is not an executable on %s", pinned, host)
		}
		return nil, fmt.Errorf("%s on %s", err, host)
	}
	return dot, nil
}

// ResolvePeerDotPath is the dot on host that dot peer would run there (#176):
// pin, the peer profile's remote_dot, when set; otherwise the newest release
// among its install locations, so a stale dev build at ~/.local/bin does not
// shadow it. It serves callers outside the peer profile, such as dot ai
// memory sync --peer (#195).
func ResolvePeerDotPath(ctx context.Context, runner *exec.Runner, host, pin string) (string, error) {
	dot, err := probePeerDot(ctx, runner, host, pin)
	if err != nil {
		return "", err
	}
	return dot.Path, nil
}

// remoteShellPath quotes a peer path for the remote shell, letting a leading
// "~/" expand to the peer's home.
func remoteShellPath(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return `"$HOME"/` + shellQuote(rest)
	}
	return shellQuote(path)
}

// remotePeerStatusCommand asks for the status of the other Mac and, with names,
// for a worktree scan of those folders in the same answer.
func remotePeerStatusCommand(dot string, named []string) (string, error) {
	request := ""
	if len(named) > 0 {
		for _, rel := range named {
			if !utf8.ValidString(rel) {
				return "", fmt.Errorf("the name %q is not valid UTF-8, so the other Mac cannot be asked about it; rename the path, then retry", rel)
			}
		}
		raw, err := json.Marshal(named)
		if err != nil {
			return "", err
		}
		request = PeerStatusNamedEnv + "=" + shellQuote(string(raw)) + " "
	}
	return PeerStatusUnscannedEnv + "=1 " + request + "exec " + shellQuote(dot) + " peer status --json", nil
}

// PeerStatusUnscannedEnv asks `dot peer status --json` to report directories
// its worktree scan cannot read in unscannedWorktreeDirs instead of failing
// (#268). Only a coordinator that judges that field sets it: an older one
// keeps the fail-closed status, and an older peer ignores the variable.
const PeerStatusUnscannedEnv = "DOT_PEER_STATUS_UNSCANNED"

// PeerStatusRootLinkExit is EX_CONFIG from the peer's status command.
// A diff must distinguish an unsafe root from an unavailable status.
const PeerStatusRootLinkExit = 78

var errRemoteRootLink = errors.New("check the workspace root on the other Mac")

// PeerStatusNamedEnv carries the requested paths as a JSON list. Status
// reports worktrees inside named folders and checks the paths leading to
// every name, including other spellings. An older peer omits the result
// of checks it does not perform.
const PeerStatusNamedEnv = "DOT_PEER_STATUS_NAMED"

// PeerStatusHomeSelectionsEnv requests only the exclusion aliases visible
// through the coordinator's validated home-path selections.
const PeerStatusHomeSelectionsEnv = "DOT_PEER_STATUS_HOME_SELECTIONS"

func resolvePeerHomeSelectionSkips(ctx context.Context, runner *exec.Runner, cfg *Config, remoteNeedsSelections bool) error {
	trackedSelections := cfg.homeLists.tracked
	if cfg.homeLists.trackedSelections != nil {
		trackedSelections = cfg.homeLists.trackedSelections
	}
	entries := append(append([]string(nil), cfg.homeLists.additive...), trackedSelections...)
	cfg.peerHomeOptInPaths = peerHomeExplicitAsuiteOptIns(entries)
	// The create-only host_merge pass explicitly names covered files,
	// so an implied symlink ancestor there can also reach the root.
	for _, rel := range slices.Sorted(maps.Keys(cfg.HostMerge)) {
		if len(cfg.HostMerge[rel]) > 0 && homeEntriesCover(cfg.homeLists.additive, rel) {
			entries = append(entries, rel)
		}
	}
	local, err := PeerHomeSelectionSkips(cfg.HomeDir(), entries)
	if err != nil {
		return fmt.Errorf("local peer home paths: %w", err)
	}
	cfg.peerSkippedHomePaths = append(cfg.peerSkippedHomePaths, local...)
	if !remoteNeedsSelections || len(entries) == 0 {
		return nil
	}

	for _, entry := range entries {
		if !utf8.ValidString(entry) {
			return fmt.Errorf("peer home exclusions: listed entry %q is not valid UTF-8 and cannot be sent to the peer; rename the path or list sibling paths individually", entry)
		}
	}

	prefix := PeerStatusHomeSelectionsEnv + "="
	suffix := " exec " + shellQuote(cfg.remoteDot.Path) + " peer status --json"
	for len(entries) > 0 {
		size := len(prefix) + len(suffix) + 4
		count := 0
		for _, entry := range entries {
			raw, err := json.Marshal(entry)
			if err != nil {
				return err
			}
			size += len(shellQuote(string(raw))) + 1
			if size > peerHomePreflightCommandLimit {
				break
			}
			count++
		}
		if count == 0 {
			return fmt.Errorf("peer home exclusions: selection %q is too long to check on the peer; shorten it in the home-path lists and retry", entries[0])
		}
		payload, err := json.Marshal(entries[:count])
		if err != nil {
			return err
		}
		command := prefix + shellQuote(string(payload)) + suffix
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		res, err := runner.Run(probeCtx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", cfg.Target.Host, command)
		cancel()
		if err != nil {
			var cmdErr *exec.CmdError
			if errors.As(err, &cmdErr) {
				if details := cmdErr.Details(); details != "" {
					return fmt.Errorf("checking home exclusions on the peer: %w: %s", cmdErr.Err, details)
				}
				err = cmdErr.Err
			}
			return fmt.Errorf("checking home exclusions on the peer: %w; check the SSH connection and dot on the peer, then retry", err)
		}
		// A JSON array distinguishes the answer from a normal status
		// document, including when none of the selections reach the root.
		var skips []string
		if !utf8.ValidString(res.Stdout) {
			return fmt.Errorf("peer home exclusions: the peer's selection report is not valid UTF-8; rename the path or list sibling paths individually")
		}
		if err := json.Unmarshal([]byte(res.Stdout), &skips); err != nil || skips == nil {
			return fmt.Errorf("peer home exclusions: invalid selection report; update dot on both machines and retry")
		}
		for _, rel := range skips {
			if _, err := literalRsyncPattern(rel); err != nil {
				return fmt.Errorf("peer home exclusions: invalid alias in the peer's selection report: %w; list sibling paths individually and retry", err)
			}
		}
		cfg.peerSkippedHomePaths = append(cfg.peerSkippedHomePaths, skips...)
		entries = entries[count:]
	}
	return nil
}

func remotePeerNormalizeCommand(dot, excludes string) string {
	// --store needs a dot from 2.80 or later; the peer runs the same release
	// as this Mac, and --profile is gone as an alias (#394).
	return PeerNormalizeExcludesEnv + "=" + shellQuote(excludes) + " exec " + shellQuote(dot) + " sync names normalize --store=peer"
}

// remotePeerStatus is the narrow view of a remote `dot peer status --json`
// document the coordinator check reads. The full document is assembled by the
// cli encoder (D-12); decoding only the coordinator fields keeps the engine
// off that type. Unknown fields are ignored, as they were before the move.
//
// Worktrees is optional: a remote on a previous release omits it, decoding
// yields nil, and the run falls back to the stored ∪ local union. The schema
// version stays 1; new fields are additive only.
type remotePeerStatus struct {
	*NamedPeerScan
	SchemaVersion        int      `json:"schemaVersion"`
	Kind                 string   `json:"kind"`
	Worktrees            []string `json:"worktrees"`
	SkippedHomePaths     []string `json:"skippedHomePaths"`
	HomeSelectionsNeeded bool     `json:"homeSelectionsNeeded"`
	// UnscannedWorktreeDirs are the directories the remote could not read
	// during its worktree scan; this Mac's filters judge them (#268).
	UnscannedWorktreeDirs []string `json:"unscannedWorktreeDirs"`
	OwnerEpoch            int      `json:"ownerEpoch"`
	FencePending          bool     `json:"fencePending"`
	DotVersion            string   `json:"dotVersion"`
	Profile               struct {
		Configured   bool     `json:"configured"`
		Owner        string   `json:"owner"`
		OwnerAliases []string `json:"ownerAliases"`
		MachineNames []string `json:"machineNames"`
		// CanPush is the remote's own owner guard: true means that machine
		// believes it is the coordinator.
		CanPush       bool   `json:"canPush"`
		WorkspacePath string `json:"workspacePath"`
		Target        struct {
			Path string `json:"path"`
		} `json:"target"`
	} `json:"profile"`
	// Job is the remote's peer scheduler; State is "not installed" when it
	// has none.
	Job struct {
		State string `json:"state"`
	} `json:"job"`
}

// checkRemotePeerOwner makes the single-coordinator invariant bilateral. A
// local owner guard alone is insufficient: two independently initialized Macs
// can each name themselves and both scheduled jobs would pass their own guard.
// The validated document is returned so the run can reuse what it carries
// (the remote's linked-worktree list) without a second ssh round trip.
func checkRemotePeerOwner(ctx context.Context, runner *exec.Runner, cfg *Config) (*remotePeerStatus, error) {
	status, err := fetchRemotePeerStatus(ctx, runner, cfg)
	if strings.TrimSpace(cfg.Owner) == "" {
		// Name the peer's owner when it can be read (#202).
		hint := noLocalOwnerFix(fenceSide{})
		if err == nil {
			hint = noLocalOwnerFix(remoteFenceSide(status))
		}
		return nil, fmt.Errorf("peer coordinator check: local peer owner is empty; %s", hint)
	}
	if err != nil {
		return nil, err
	}
	if err := checkRemotePeerTopology(cfg, status); err != nil {
		return nil, err
	}
	if err := checkRemotePeerOwnerMatch(cfg, status); err != nil {
		return nil, err
	}
	return status, nil
}

// fetchRemotePeerStatus reads the remote `dot peer status --json` document
// and validates only its envelope (schema, kind, configured). Owner and
// topology checks stay with the caller: PeerSchedule wants the bilateral
// owner agreement, while PeerSync resolves owner divergence through the
// epoch fence. named are folders to scan for worktrees in the same request.
func fetchRemotePeerStatus(ctx context.Context, runner *exec.Runner, cfg *Config, named ...string) (*remotePeerStatus, error) {
	if cfg == nil || !cfg.Target.IsSSH() {
		return nil, fmt.Errorf("peer coordinator check: target is not SSH")
	}
	dot, err := resolveRemoteDot(ctx, runner, cfg)
	if err != nil {
		return nil, fmt.Errorf("peer coordinator check: %w", err)
	}
	command, err := remotePeerStatusCommand(dot.Path, named)
	if err != nil {
		return nil, fmt.Errorf("peer coordinator check: %w", err)
	}
	res, err := runner.Run(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", cfg.Target.Host, command)
	if err != nil {
		var cmdErr *exec.CmdError
		if errors.As(err, &cmdErr) && cmdErr.ExitCode == PeerStatusRootLinkExit {
			return nil, fmt.Errorf("%w: %w: %s", errRemoteRootLink, cmdErr.Err, cmdErr.Details())
		}
		return nil, fmt.Errorf("peer coordinator check: reading remote peer status: %w", err)
	}
	return parseRemotePeerStatusDoc(res.Stdout)
}

// parseRemotePeerStatusDoc validates only the document envelope. Epoch
// fields stay zero when a previous release omits them, which the fence reads
// as "no epoch support".
func parseRemotePeerStatusDoc(raw string) (*remotePeerStatus, error) {
	var status remotePeerStatus
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		return nil, fmt.Errorf("peer coordinator check: invalid remote status JSON: %w", err)
	}
	if status.SchemaVersion != PeerStatusSchemaVersion || status.Kind != "peer" || !status.Profile.Configured {
		return nil, fmt.Errorf("peer coordinator check: remote peer profile is not configured with the supported schema")
	}
	for _, rel := range status.SkippedHomePaths {
		if _, err := literalRsyncPattern(rel); err != nil {
			return nil, fmt.Errorf("peer coordinator check: invalid skipped home path %q in remote status; check dot peer status --json on the peer: %w", rel, err)
		}
	}
	return &status, nil
}

// parseRemotePeerStatus is the full pre-epoch validation: envelope, topology
// and owner match. Focused tests use it directly.
func parseRemotePeerStatus(cfg *Config, raw string) (*remotePeerStatus, error) {
	status, err := parseRemotePeerStatusDoc(raw)
	if err != nil {
		return nil, err
	}
	if err := checkRemotePeerTopology(cfg, status); err != nil {
		return nil, err
	}
	if err := checkRemotePeerOwnerMatch(cfg, status); err != nil {
		return nil, err
	}
	return status, nil
}

// checkRemotePeerTopology proves the remote profile points back at this
// workspace: the pair must be exactly two machines, each naming the other.
func checkRemotePeerTopology(cfg *Config, status *remotePeerStatus) error {
	return topologyError(cfg.LocalPath, cfg.Target.Path, status.Profile.WorkspacePath, status.Profile.Target.Path)
}

// topologyError is the fence's first check: the remote profile must point
// back at this workspace. The doctor asks it from the coordinator's side.
func topologyError(localWorkspace, localTarget, remoteWorkspace, remoteTarget string) error {
	wantRemoteWorkspace := filepath.Clean(localTarget)
	wantRemoteTarget := filepath.Clean(strings.TrimRight(localWorkspace, "/"))
	if filepath.Clean(remoteWorkspace) != wantRemoteWorkspace || filepath.Clean(remoteTarget) != wantRemoteTarget {
		return fmt.Errorf(
			"peer coordinator check: remote profile does not point back to this workspace (remote workspace %q target %q; expected %q -> %q)",
			remoteWorkspace, remoteTarget, wantRemoteWorkspace, wantRemoteTarget)
	}
	return nil
}

// checkRemotePeerOwnerMatch is the pre-epoch refusal: without an epoch to
// order them, two different owners can never both proceed.
func checkRemotePeerOwnerMatch(cfg *Config, status *remotePeerStatus) error {
	return ownerMatchError(localFenceSide(cfg), remoteFenceSide(status))
}

func ownerMatchError(local, remote fenceSide) error {
	if strings.TrimSpace(remote.Owner) == "" && strings.TrimSpace(local.Owner) != "" {
		// A cleared peer passes its own guard, but `--set` on both Macs
		// would bump them apart and demote this one (#202).
		return fmt.Errorf("peer coordinator check: the peer records no owner (a `dot sync owner --clear` there?) — %s", noPeerOwnerFix(local, remote))
	}
	if remote.CanPush {
		return fmt.Errorf(
			"peer coordinator check: the peer also passes its own owner guard (its owner %q, local %q); two coordinators would write to each other. Set one owner on both machines with `dot sync owner --store=peer --set <coordinator>`",
			remote.Owner, local.Owner)
	}
	if NormalizeHostname(local.Owner) == "" || !sameOwner(local.Owner, local.Aliases, remote.Owner, remote.Aliases) {
		return fmt.Errorf(
			"peer coordinator check: both profiles must name the same owner (local %q, remote %q); set the remote profile to %q and keep its scheduler off",
			local.Owner, remote.Owner, local.Owner)
	}
	return nil
}

// normalizeRemotePeerNames sends the same exclusions for the preview and
// the real run. Only the latter may rename files or write the marker.
func normalizeRemotePeerNames(ctx context.Context, runner *exec.Runner, cfg *Config, dryRun bool) ([]string, error) {
	dot, err := resolveRemoteDot(ctx, runner, cfg)
	if err != nil {
		return nil, fmt.Errorf("normalizing peer workspace names: %w", err)
	}
	excludes, err := encodePeerNormalizeExcludes(cfg)
	if err != nil {
		return nil, fmt.Errorf("normalizing peer workspace names: %w", err)
	}
	mode := " --yes"
	if dryRun {
		mode = " --dry-run"
	}
	res, err := runner.Run(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", cfg.Target.Host, remotePeerNormalizeCommand(dot.Path, excludes)+mode)
	if err != nil {
		// The command itself contains the coordinator's allow and ignore lists.
		var cmdErr *exec.CmdError
		if errors.As(err, &cmdErr) {
			err = fmt.Errorf("%w: %s", cmdErr.Err, cmdErr.Details())
		}
		return nil, fmt.Errorf("NFD normalization failed on the other Mac: %w. Check the reported paths and run dot update there if the command is unavailable", err)
	}
	if !dryRun {
		return nil, nil
	}
	var names []string
	if !utf8.ValidString(res.Stdout) || json.Unmarshal([]byte(res.Stdout), &names) != nil || names == nil ||
		slices.ContainsFunc(names, func(name string) bool { return validateTombstoneRel(name) != nil || NFDPathNormalized(name) }) {
		return nil, fmt.Errorf("the other Mac did not return a complete list of pending NFD renames. Run dot update on the other Mac, check remote_dot in the peer profile and retry")
	}
	return names, nil
}

func parsePeerRemoteInventory(stdout string, remoteLoc *time.Location, baseline map[string]Fingerprint, requireNFD bool) (PeerSnapshot, error) {
	out := PeerSnapshot{}
	for _, raw := range strings.Split(stdout, "\n") {
		if raw == "" {
			continue
		}
		parts, err := splitPeerInventoryRecord(raw, 4)
		if err != nil {
			return nil, err
		}
		rel, file, ok, err := peerInventoryEntry(parts, remoteLoc, baseline, requireNFD, false)
		if err != nil {
			return nil, err
		}
		if !ok || isDriveMetadataPath(rel) {
			continue
		}
		if _, duplicate := out[rel]; duplicate {
			return nil, fmt.Errorf("peer inventory: duplicate path %q", rel)
		}
		out[rel] = file
	}
	return out, nil
}

// isDriveMetadataPath reports whether rel or a directory above it is named as
// Drive metadata. Both inventories leave such a path out after the filter
// rules, so an allow rule cannot bring it in from one side alone. A directory
// counts, as in the shipped excludes: to create it, rsync would replace the
// other machine's file of that name, which no plan shows (#812).
func isDriveMetadataPath(rel string) bool {
	return slices.ContainsFunc(strings.Split(rel, "/"), isDriveMetadata)
}

// peerInventoryNextStep ends every refusal of a damaged listing.
const peerInventoryNextStep = "run dot peer doctor to compare both machines' rsync, then retry dot peer diff"

// The first two bytes of %i give the update type and the entry type.
// Only directory names end in a slash.
func validPeerRsyncItem(item, name string) bool {
	return len(item) >= 2 && strings.ContainsRune("<>ch.", rune(item[0])) &&
		strings.ContainsRune("fdLDS", rune(item[1])) && (item[1] == 'd') == strings.HasSuffix(name, "/")
}

// splitPeerInventoryRecord splits one itemized --out-format record into its
// tab-separated fields, the %i item first. The listing itemizes every entry
// type (-l -D), so rsync prints no "skipping non-regular file" warning that
// could land inside a record (#523). Stdout is reserved for these records:
// a continuation from a newline-bearing filename, or any other surprise, is
// an incomplete inventory and fails closed.
func splitPeerInventoryRecord(raw string, fields int) ([]string, error) {
	if !strings.HasPrefix(raw, "@@") {
		return nil, fmt.Errorf("peer inventory: unexpected rsync output %q; %s", raw, peerInventoryNextStep)
	}
	parts := strings.SplitN(strings.TrimPrefix(raw, "@@"), "\t", fields)
	if len(parts) != fields || !validPeerRsyncItem(parts[0], parts[3]) {
		return nil, fmt.Errorf("peer inventory: malformed rsync record %q; %s", raw, peerInventoryNextStep)
	}
	return parts, nil
}

// peerInventoryEntry reads the %i, %l, %M and %n fields of one record. It
// returns ok=false for directories and for non-regular entries (links unless
// links is set, FIFOs, sockets, devices): those were never payloads, so they
// cannot be edits or deletions, but a baseline path that became one makes the
// inventory incomplete.
func peerInventoryEntry(parts []string, remoteLoc *time.Location, baseline map[string]Fingerprint, requireNFD, links bool) (string, PeerFile, bool, error) {
	rawRel := decodeRsyncHighBytes(parts[3])
	isDir := strings.HasSuffix(rawRel, "/")
	rel, err := cleanPeerInventoryRel(rawRel, isDir)
	if err != nil {
		return "", PeerFile{}, false, err
	}
	if kind := parts[0][1]; !isDir && kind != 'f' && (kind != 'L' || !links) {
		// Look the baseline up by the fully decoded name: an escape that
		// survives decodeRsyncHighBytes would otherwise miss a tracked path.
		if _, tracked := baseline[strings.TrimPrefix(decodeRsyncEscapes(parts[3]), "./")]; tracked {
			return "", PeerFile{}, false, fmt.Errorf("peer inventory: baseline path %q is non-regular on the peer", rel)
		}
		return "", PeerFile{}, false, nil
	}
	if rsyncEscapeRe.MatchString(rel) {
		return "", PeerFile{}, false, fmt.Errorf("peer inventory: rsync printed the name %q with \\#ooo octal escapes, not an NFD problem: the name holds a control character (Finder's Icon\\r, say) or a literal \\# before digits, which rsync always escapes; rename or exclude that file", rel)
	}
	if requireNFD && rel != "" && !NFDPathNormalized(rel) {
		return "", PeerFile{}, false, fmt.Errorf("peer inventory: path %q is %w", rel, errPeerNameNotNFD)
	}
	// The dry-run listing includes directory traversal records. Inventory is
	// file-only, so skip them before trimming the rsync directory marker.
	// Keeping this check before TrimSuffix is important: treating a directory
	// as a zero-byte file would manufacture a peer change for every subtree.
	if isDir || rel == "" {
		return "", PeerFile{}, false, nil
	}
	size, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", PeerFile{}, false, fmt.Errorf("peer inventory: malformed size %q: %w", parts[1], err)
	}
	if size < 0 {
		return "", PeerFile{}, false, fmt.Errorf("peer inventory: malformed negative size %q", parts[1])
	}
	mtime, err := parsePeerRsyncTime(parts[2], remoteLoc)
	if err != nil {
		return "", PeerFile{}, false, fmt.Errorf("peer inventory: malformed mtime for %q: %w", rel, err)
	}
	return filepath.ToSlash(rel), PeerFile{Present: true, FP: Fingerprint{Size: size, Mtime: mtime}}, true, nil
}

// rsyncEscapeRe matches rsync's \#ooo octal escape in an --out-format name.
// openrsync, and rsync 3.x without -8, print it for every non-ASCII byte;
// rsync 3.5 with -8 still prints it for bytes 0x80-0x9f (#358), and every
// rsync prints it for control characters and for a literal backslash before
// '#' and digits.
var rsyncEscapeRe = regexp.MustCompile(`\\#[0-7]{3}`)

// decodeRsyncHighBytes turns escapes of bytes 0x80-0xff back into those bytes,
// so a UTF-8 name reads the same whichever rsync printed it. rsync escapes a
// literal backslash too, so this is unambiguous. Escapes of control characters
// and of a backslash are kept, and callers still refuse a name that has one.
func decodeRsyncHighBytes(name string) string {
	if !strings.Contains(name, `\#`) {
		return name
	}
	return rsyncEscapeRe.ReplaceAllStringFunc(name, func(m string) string {
		v, err := strconv.ParseUint(m[2:], 8, 8)
		if err != nil || v < 0x80 {
			return m
		}
		return string([]byte{byte(v)})
	})
}

// decodeRsyncEscapes turns every \#ooo escape back into its byte. rsync
// escapes a literal backslash before '#' and digits, so this is unambiguous.
func decodeRsyncEscapes(name string) string {
	return rsyncEscapeRe.ReplaceAllStringFunc(name, func(m string) string {
		v, err := strconv.ParseUint(m[2:], 8, 8)
		if err != nil {
			return m
		}
		return string([]byte{byte(v)})
	})
}

func cleanPeerInventoryRel(raw string, isDir bool) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n\t") {
		return "", fmt.Errorf("peer inventory: unsafe path %q", raw)
	}
	rel := strings.TrimPrefix(raw, "./")
	if isDir {
		rel = strings.TrimSuffix(rel, "/")
	}
	if rel == "" || rel == "." {
		return "", nil
	}
	if filepath.IsAbs(filepath.FromSlash(rel)) {
		return "", fmt.Errorf("peer inventory: unsafe path %q", raw)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != filepath.ToSlash(rel) {
		return "", fmt.Errorf("peer inventory: unsafe path %q", raw)
	}
	return clean, nil
}

func parsePeerRsyncTime(raw string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range []string{"2006/01/02-15:04:05", "2006/01/02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, strings.TrimSpace(raw), loc); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported rsync time %q", raw)
}

func intersectPeerPaths(a, b []string) []string {
	want := make(map[string]bool, len(b))
	for _, rel := range b {
		want[rel] = true
	}
	out := make([]string, 0, len(a))
	for _, rel := range a {
		if want[rel] {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

// peerClockSkew reports peer-time minus local-time.
func peerClockSkew(ctx context.Context, runner *exec.Runner, host string) (time.Duration, error) {
	res, err := runner.Run(ctx, "ssh", "-o", "BatchMode=yes", host, "date -u +%s")
	if err != nil {
		return 0, err
	}
	remote, err := strconv.ParseInt(strings.TrimSpace(res.Stdout), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected peer clock output %q", strings.TrimSpace(res.Stdout))
	}
	return time.Duration(remote-time.Now().UTC().Unix()) * time.Second, nil
}

package admission

// Uncovered heavy work: builds, tests, installs and bulk copies that run
// without holding a slot. The controller cannot see them through its leases,
// so a bounded process-table scan attributes each to a repository and defers
// when one runs in the caller's repository, or when its ownership is unknown
// (moved from internal/resourceguard, #162).

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// HeavyJob is one heavyweight process found outside admission.
type HeavyJob struct {
	PID         int    `json:"pid"`
	ParentPID   int    `json:"parent_pid"`
	Name        string `json:"name"`
	Directory   string `json:"directory,omitempty"`
	Repository  string `json:"repository,omitempty"`
	Maintenance bool   `json:"maintenance,omitempty"`
	// CPUOnly: only the CPU rule matched, not a build, test or install shape.
	CPUOnly bool `json:"cpu_only,omitempty"`
	// OutsideRepository: the cwd was observed and lies outside every repository.
	OutsideRepository bool `json:"outside_repository,omitempty"`
	otherUser         bool // Only true for a known UID different from the caller's.
	cwdProbeComplete  bool // Includes a completed lookup denied by permissions.
}

// Describe renders a job for a defer reason.
func (j HeavyJob) Describe() string {
	return fmt.Sprintf("%s(pid=%d,parent=%d,repo=%s)", j.Name, j.PID, j.ParentPID, j.Repository)
}

// FindUncovered lists heavy work that blocks a slot for projectDir: work in
// the same repository, maintenance-shaped work for the maintenance class,
// and work of unknown ownership. The CPU-only exceptions affect only
// unknown ownership. The caller's own ancestors and
// direct children, and the process trees of the leased PIDs (jobs that hold a
// slot), are never counted. settings decides whether the scan runs at all, the
// CPU-only rule's threshold (0 turns it off) and the process names it never
// counts. A failed scan is an error; callers defer on it rather than assume
// the host is quiet.
func FindUncovered(ctx context.Context, projectDir string, maintenance bool, leased []int, settings UncoveredSettings) ([]string, error) {
	if !settings.Enabled {
		return nil, nil
	}
	jobs, err := scanHeavyJobs(ctx, leased, settings)
	if err != nil {
		return nil, err
	}
	project := ""
	if !maintenance {
		project, _ = repositoryIdentity(projectDir)
	}
	return filterUncovered(jobs, project, maintenance), nil
}

// UnshapedCPU reports whether the CPU-only rule counts this reading at all.
// A threshold of 0 turns the rule off: only a heavy shape defers then.
func (u UncoveredSettings) UnshapedCPU(percent float64) bool {
	return u.CPUPercent > 0 && percent >= u.CPUPercent
}

// Coverage names what the scan enforces, for the lines that describe it.
func (u UncoveredSettings) Coverage() string {
	if !u.Enabled {
		return "scan disabled (admission.uncovered.enabled: false)"
	}
	if u.CPUPercent <= 0 {
		return "shape rule only (admission.uncovered.cpu_percent: 0)"
	}
	return fmt.Sprintf("shapes or %g%% CPU", u.CPUPercent)
}

func filterUncovered(jobs []HeavyJob, project string, maintenance bool) []string {
	var out []string
	for _, j := range jobs {
		// A completed probe can establish host load (#294, #608). Neither
		// exception clears a maintenance collision or a failed probe.
		// ponytail: known ceiling. See docs/CEILINGS.md (cwd as the owner of busy unshaped work).
		unreadable := j.cwdProbeComplete && j.Directory == "" && j.otherUser
		hostLoad := j.CPUOnly && (j.OutsideRepository || unreadable)
		unknown := j.Repository == "" && !hostLoad
		sameRepository := j.Repository != "" && j.Repository == project
		if unknown || (!maintenance && sameRepository) || (maintenance && j.Maintenance) {
			out = append(out, j.Describe())
		}
	}
	return out
}

// cappedBuffer bounds probe output even if a provider emits more than asked.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
	err   error
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.err = fmt.Errorf("probe output exceeds %d bytes", b.limit)
		return 0, b.err
	}
	return b.buf.Write(p)
}

func boundedOutput(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Callers pass only the constants /bin/ps and /usr/sbin/lsof, with fixed
	// flags and integer PIDs; no user input reaches the command.
	c := osexec.CommandContext(ctx, name, args...) // nosemgrep: go.lang.security.audit.dangerous-exec-command
	b := cappedBuffer{limit: 2 << 20}
	c.Stdout = &b // Keep diagnostics out of the machine-readable records.
	err := c.Run()
	// Run can report the exit status in preference to a copy error. Neither
	// a canceled probe nor a truncated buffer is a completed lsof batch.
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if b.err != nil {
		return "", b.err
	}
	return b.buf.String(), err
}

type processRow struct {
	pid, ppid  int
	name, args string
	cpu        float64
	otherUser  bool
}

// processTable is the scan's `ps` read; tests replace it.
var processTable = func(ctx context.Context) (string, error) {
	return boundedOutput(ctx, "/bin/ps", "-axo", "pid=,ppid=,uid=,%cpu=,args=")
}

func scanHeavyJobs(ctx context.Context, leased []int, settings UncoveredSettings) ([]HeavyJob, error) {
	out, err := processTable(ctx)
	if err != nil {
		return nil, fmt.Errorf("process inventory: %w", err)
	}
	rows, parents, err := parseProcessTable(out)
	if err != nil {
		return nil, err
	}
	found, err := unownedHeavyJobs(rows, parents, os.Getpid(), leased, settings)
	if err != nil {
		return nil, err
	}
	return resolveJobDirectories(ctx, found), nil
}

// unownedHeavyJobs picks the heavyweight rows that no admission owner
// accounts for: not self's ancestors or direct children, not inside the
// process tree of a leased PID, and not a name the policy exempts.
func unownedHeavyJobs(rows []processRow, parents map[int]int, self int, leased []int, settings UncoveredSettings) ([]HeavyJob, error) {
	ancestors := map[int]bool{}
	for p := self; p > 0 && !ancestors[p]; p = parents[p] {
		ancestors[p] = true
	}
	owned := map[int]bool{}
	for _, pid := range leased {
		if pid > 0 {
			owned[pid] = true
		}
	}
	underLease := func(pid int) bool {
		for p, depth := pid, 0; p > 0 && depth < 64; p, depth = parents[p], depth+1 {
			if owned[p] {
				return true
			}
		}
		return false
	}
	var found []HeavyJob
	for _, r := range rows {
		if ancestors[r.pid] || r.ppid == self || underLease(r.pid) || settings.Ignored(r.name) {
			continue
		}
		shaped := heavyweight(r.name, r.args)
		if shaped || settings.UnshapedCPU(r.cpu) {
			found = append(found, HeavyJob{
				PID: r.pid, ParentPID: r.ppid, Name: r.name,
				CPUOnly: !shaped, otherUser: r.otherUser,
				Maintenance: containsWord(ownArgs(r.name, r.args), "install", "update", "upgrade", "sync", "ci"),
			})
			if len(found) > 20 {
				return nil, fmt.Errorf("heavy process inventory exceeds 20 jobs; ownership cannot be established safely")
			}
		}
	}
	return found, nil
}

// LeasedPIDs lists the PIDs of the store's live leases, for FindUncovered.
// A lease past its deadline is left out: its holder may be gone and its PID
// reused, and treating that PID's tree as owned would hide uncovered work. A
// read error excludes nothing, which errs toward deferring.
func LeasedPIDs(store *Store) []int {
	leases, err := store.ListLeases()
	if err != nil {
		return nil
	}
	now := store.now()
	pids := make([]int, 0, len(leases))
	for _, l := range leases {
		if now.Before(l.Deadline) {
			pids = append(pids, l.PID)
		}
	}
	return pids
}

// parseProcessTable reads `ps -axo pid=,ppid=,uid=,%cpu=,args=` output. The name
// is argv[0]'s base name: macOS truncates the comm column to 16 characters,
// so /opt/homebrew/bin/go would read as "bi" and escape the name rules.
func parseProcessTable(out string) ([]processRow, map[int]int, error) {
	caller := os.Geteuid()
	var rows []processRow
	parents := map[int]int{}
	scan := bufio.NewScanner(strings.NewReader(out))
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		f := strings.Fields(scan.Text())
		if len(f) < 5 {
			continue
		}
		pid, e := strconv.Atoi(f[0])
		if e != nil {
			continue
		}
		ppid, e := strconv.Atoi(f[1])
		if e != nil {
			continue
		}
		cpu, _ := strconv.ParseFloat(f[3], 64)
		rows = append(rows, processRow{
			pid: pid, ppid: ppid, cpu: cpu, otherUser: otherProcessUser(f[2], caller),
			name: filepath.Base(f[4]), args: strings.Join(f[4:], " "),
		})
		parents[pid] = ppid
	}
	return rows, parents, scan.Err()
}

// macOS ps can print a 32-bit UID as a signed number (e.g. -2 for nobody).
// Compare the same bits in either spelling. An unknown owner gets no exemption.
func otherProcessUser(raw string, caller int) bool {
	uid, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && uid >= math.MinInt32 && uid <= math.MaxUint32 &&
		caller != -1 && uint32(uid) != uint32(caller)
}

func heavyweight(name, args string) bool {
	switch name {
	case "rustc", "xcodebuild", "clang", "clang++", "cc1", "cc1plus", "ld", "ld64", "swift-frontend", "ninja", "make", "cmake":
		return true
	case "cargo":
		return containsWord(args, "build", "test", "check", "clippy", "install")
	case "go":
		return containsWord(args, "build", "test", "install", "generate")
	case "npm", "pnpm", "yarn", "bun", "uv", "pip", "pip3", "brew":
		return containsWord(args, "install", "update", "upgrade", "sync", "build", "test", "ci")
	case "cp", "rsync":
		return strings.Contains(args, "target") || strings.Contains(args, "node_modules") || strings.Contains(args, " -r") || strings.Contains(args, " -R") || strings.Contains(args, " -a") || strings.Contains(args, " -cR")
	case "node", "python", "python3":
		args = ownArgs(name, args)
		return containsWord(args, "vitest", "jest", "playwright", "pytest", "install", "upgrade", "embedding") || strings.Contains(args, "embedding")
	}
	return strings.HasPrefix(name, "maru_lib-") || strings.HasPrefix(name, "rustdoc")
}

// ownArgs drops what a node or python wrapper hands on after a standalone
// "--", such as the command remote_dev.py runs on another host: that is not
// work this process does. Its local children are scanned on their own (#341).
// A "--" before the script or module only ends the interpreter's options
// (`node -- x/playwright test`) and is kept.
func ownArgs(name, args string) string {
	switch name {
	case "node", "python", "python3":
		f := strings.Fields(args)
		script := false
		for i := 1; i < len(f); i++ {
			if f[i] == "--" && script {
				return strings.Join(f[:i], " ")
			}
			if !strings.HasPrefix(f[i], "-") {
				script = true
			}
		}
	}
	return args
}

func containsWord(s string, words ...string) bool {
	for _, field := range strings.Fields(s) {
		for _, word := range words {
			if field == word || filepath.Base(field) == word {
				return true
			}
		}
	}
	return false
}

func resolveJobDirectories(ctx context.Context, jobs []HeavyJob) []HeavyJob {
	if runtime.GOOS == "linux" {
		for i := range jobs {
			jobs[i].setProcCWD(os.Readlink(filepath.Join("/proc", strconv.Itoa(jobs[i].PID), "cwd")))
		}
	}
	if runtime.GOOS == "darwin" && len(jobs) > 0 {
		ids := make([]string, 0, len(jobs))
		for _, j := range jobs {
			ids = append(ids, strconv.Itoa(j.PID))
		}
		// One bounded lsof invocation for at most 20 jobs. A permission
		// failure for one PID leaves just that cwd unobserved.
		out, err := boundedOutput(ctx, "/usr/sbin/lsof", "-a", "-p", strings.Join(ids, ","), "-d", "cwd", "-Fn")
		applyLsofDirectories(jobs, out, err, os.Geteuid())
	}
	type identity struct {
		repo    string
		outside bool
	}
	cache := map[string]identity{}
	for i := range jobs {
		dir := jobs[i].Directory
		if dir == "" {
			continue
		}
		id, ok := cache[dir]
		if !ok {
			repo, err := repositoryIdentity(dir)
			id = identity{repo: repo, outside: errors.Is(err, errNotRepository)}
			cache[dir] = id
		}
		jobs[i].Repository = id.repo
		jobs[i].OutsideRepository = id.outside
	}
	return jobs
}

func (j *HeavyJob) setProcCWD(dir string, err error) {
	j.Directory = dir
	j.cwdProbeComplete = err == nil || errors.Is(err, os.ErrPermission)
}

func applyLsofDirectories(jobs []HeavyJob, out string, probeErr error, callerUID int) {
	cwd := lsofDirectories(out, probeErr, callerUID)
	for i := range jobs {
		jobs[i].Directory = cwd[jobs[i].PID]
		jobs[i].cwdProbeComplete = cwd != nil
	}
}

// lsof exits 1 when some PIDs are unreadable, with no output if all are.
// An empty map means the probe completed. A signal, failed probe or cut-off
// record invalidates the batch and returns nil. A root caller can read every
// cwd, so for it exit 1 with no record at all means lsof itself did not
// complete, and the batch is invalid too (#616).
func lsofDirectories(out string, probeErr error, callerUID int) map[int]string {
	var exitErr *osexec.ExitError
	if probeErr != nil && (!errors.As(probeErr, &exitErr) || exitErr.ExitCode() != 1) {
		return nil
	}
	if out != "" && !strings.HasSuffix(out, "\n") {
		return nil
	}
	cwd := map[int]string{}
	pid := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "p") {
			pid, _ = strconv.Atoi(line[1:])
		}
		if strings.HasPrefix(line, "n") && pid > 0 && filepath.IsAbs(line[1:]) {
			cwd[pid] = line[1:]
		}
	}
	if probeErr != nil && callerUID == 0 && len(cwd) == 0 {
		return nil
	}
	return cwd
}

// errNotRepository: the walk reached the filesystem root without a .git. Any
// other resolution failure leaves ownership unknown.
var errNotRepository = errors.New("not inside a Git repository")

// repositoryIdentity resolves dir to its repository's common Git directory
// with bounded filesystem reads, never Git subprocesses, so every worktree of
// one repository has the same identity.
func repositoryIdentity(dir string) (string, error) {
	current, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	current, err = filepath.EvalSymlinks(current)
	if err != nil {
		return "", err
	}
	for depth := 0; depth < 64; depth++ {
		gitPath := filepath.Join(current, ".git")
		info, err := os.Stat(gitPath)
		if err == nil {
			if !info.IsDir() {
				raw, e := readGitPointer(gitPath)
				if e != nil {
					return "", e
				}
				line := strings.TrimSpace(string(raw))
				if !strings.HasPrefix(line, "gitdir: ") {
					return "", fmt.Errorf("invalid Git indirection at %s", gitPath)
				}
				gitPath = strings.TrimSpace(strings.TrimPrefix(line, "gitdir: "))
				if !filepath.IsAbs(gitPath) {
					gitPath = filepath.Join(current, gitPath)
				}
			}
			if raw, e := readGitPointer(filepath.Join(gitPath, "commondir")); e == nil {
				common := strings.TrimSpace(string(raw))
				if !filepath.IsAbs(common) {
					common = filepath.Join(gitPath, common)
				}
				gitPath = common
			} else if !os.IsNotExist(e) {
				return "", e
			}
			return filepath.EvalSymlinks(gitPath)
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("%w: %s", errNotRepository, dir)
		}
		current = parent
	}
	return "", fmt.Errorf("repository ownership unknown for %s: deeper than 64 levels", dir)
}

// readGitPointer reads a Git indirection file: a single short path, never
// bulk data.
func readGitPointer(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8192 {
		return nil, fmt.Errorf("invalid oversized Git pointer %s", path)
	}
	return os.ReadFile(path)
}

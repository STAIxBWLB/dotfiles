package remote

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

const (
	poolProbeTimeout = 3 * time.Second
	poolRoundTimeout = 8 * time.Second
)

// PoolHostStatus is the read-only evidence used to include or exclude a host.
type PoolHostStatus struct {
	Host         string `json:"host"`
	State        string `json:"state"`
	Reason       string `json:"reason,omitempty"`
	LiveSlots    int    `json:"live_slots"`
	StaleSlots   int    `json:"stale_slots"`
	MaxRuns      int    `json:"max_runs"`
	Running      *int   `json:"running_containers,omitempty"`
	MemoryMiB    *int64 `json:"available_memory_mib,omitempty"`
	WorkspaceMiB *int64 `json:"workspace_free_mib,omitempty"`
	RuntimeMiB   *int64 `json:"runtime_free_mib,omitempty"`
	WarmMirror   bool   `json:"warm_mirror,omitempty"`
}

type poolImage struct {
	id, platform, user string
}

type poolProbe struct {
	belowFloor bool
	load       HostLoad
	image      poolImage
	PoolHostStatus
}

type poolCandidate struct {
	host Host
	poolProbe
}

// The probe neither writes a directory nor starts a container. When the
// workspace root does not exist yet, df measures its nearest existing parent.
const poolProbeScript = `# dot-remote pool probe
export LC_ALL=C
runtime=%s
workspace="$HOME"/%s
mirror=%s
if load=$(cat /proc/loadavg 2>/dev/null) && cpus=$(nproc 2>/dev/null); then
  printf 'load\t%%s\t%%s\n' "$load" "$cpus"
fi
if memory=$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo 2>/dev/null); then
  printf 'memory\t%%s\n' "$memory"
fi
disk_free() {
  df -Pk -- "$1" 2>/dev/null | awk 'NR == 2 {print $4}'
}
while [ ! -d "$workspace" ] && [ "$workspace" != "$HOME" ]; do
  workspace=${workspace%%/*}
done
[ ! -d "$workspace" ] || printf 'workspace\t%%s\n' "$(disk_free "$workspace")"
if root=$("$runtime" info --format %s 2>/dev/null) && [ -n "$root" ]; then
  printf 'runtime\t%%s\n' "$(disk_free "$root")"
fi
if containers=$("$runtime" ps --format '{{.Names}}' 2>/dev/null); then
  count=$(printf '%%s\n' "$containers" | awk -v prefix=%s 'index($0, prefix) == 1 {n++} END {print n+0}')
  printf 'running\t%%s\n' "$count"
fi
if image=$("$runtime" image inspect -f '{{.Id}} {{.Os}}/{{.Architecture}} {{.Config.User}}' %s 2>/dev/null); then
  printf 'image\t%%s\n' "$image"
fi
if [ -n "$mirror" ] && [ -d "$HOME/$mirror" ]; then
  printf 'warm\tyes\n'
fi`

func (d Deps) probePoolHost(ctx context.Context, h Host, rel string, verify bool) poolProbe {
	probe := poolProbe{PoolHostStatus: PoolHostStatus{Host: h.Name, MaxRuns: h.MaxRuns}, load: HostLoad{Err: "load unavailable"}}
	if ctx.Err() != nil {
		return probe
	}
	ctx, cancel := context.WithTimeout(ctx, poolProbeTimeout)
	defer cancel()
	workspace, mirror := h.Root, ""
	if verify {
		workspace = h.GitRoot
	} else if rel != "" {
		mirror = h.MirrorDir(rel)
	}
	rootFormat := "{{.DockerRootDir}}"
	if h.Runtime == "podman" {
		rootFormat = "{{.Store.GraphRoot}}"
	}
	script := fmt.Sprintf(poolProbeScript, ShellQuote(h.Runtime), ShellQuote(workspace), ShellQuote(mirror),
		ShellQuote(rootFormat), ShellQuote(h.Prefix+"-"), ShellQuote(h.Image()))
	out, err := d.capture(ctx, SSHArgv(h.SSH, script), nil)
	if err == nil {
		probe.parse(out)
	}
	return probe
}

func (p *poolProbe) parse(out string) {
	for line := range strings.SplitSeq(out, "\n") {
		key, value, _ := strings.Cut(line, "\t")
		switch key {
		case "load":
			load, cpus, _ := strings.Cut(value, "\t")
			if got, err := ParseLoad(load + "\n" + cpus); err == nil && got.Load1 >= 0 && !math.IsInf(got.Load1, 0) {
				p.load = got
			}
		case "memory":
			p.MemoryMiB = poolMiB(value)
		case "workspace":
			p.WorkspaceMiB = poolMiB(value)
		case "runtime":
			p.RuntimeMiB = poolMiB(value)
		case "running":
			if n, err := strconv.Atoi(value); err == nil && n >= 0 {
				p.Running = &n
			}
		case "image":
			fields := strings.Fields(value)
			if len(fields) == 3 && strings.Contains(fields[1], "/") {
				id, err := hex.DecodeString(strings.TrimPrefix(fields[0], "sha256:"))
				if err == nil && len(id) == 32 {
					p.image = poolImage{fields[0], fields[1], fields[2]}
				}
			}
		case "warm":
			p.WarmMirror = value == "yes"
		}
	}
}

func poolMiB(value string) *int64 {
	if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 {
		mib := n / 1024
		return &mib
	}
	return nil
}

func poolSlotCounts(leases []admission.Lease, h Host) (live, stale int) {
	for _, lease := range leases {
		if lease.Class == admission.ClassRemote && lease.Scope == HostScope(h.Name) {
			if lease.Stale {
				stale++
			} else {
				live++
			}
		}
	}
	return live, stale
}

func (p *poolProbe) assess(h Host, pool config.UserRemotePool, reference poolImage) {
	// Slot exhaustion takes precedence in the reported reason, but a busy
	// plan must still account for every resource floor.
	lowMemory := p.MemoryMiB != nil && *p.MemoryMiB < pool.MinAvailableMemoryMiB
	lowWorkspace := p.WorkspaceMiB != nil && *p.WorkspaceMiB < pool.MinWorkspaceFreeMiB
	lowRuntime := p.RuntimeMiB != nil && *p.RuntimeMiB < pool.MinRuntimeFreeMiB
	p.belowFloor = lowMemory || lowWorkspace || lowRuntime

	p.State = "ineligible"
	switch {
	case !p.load.Available() || p.load.CPUs <= 0 || p.MemoryMiB == nil || p.WorkspaceMiB == nil || p.RuntimeMiB == nil || p.Running == nil:
		p.State, p.Reason = "unavailable", "load, memory, disk or runtime telemetry unavailable"
	case p.image.id == "" || imageRunsAsRoot(p.image.user):
		p.Reason = "image missing or not configured with an unprivileged user"
	case reference.id == "":
		p.State, p.Reason = "unavailable", "reference host image identity unavailable"
	case p.image != reference:
		p.Reason = "image content, platform or user differs from the reference host"
	case max(p.LiveSlots, *p.Running) >= h.MaxRuns:
		p.State, p.Reason = "busy", "no spare host slots"
	case lowMemory:
		p.State, p.Reason = "busy", "available memory below the pool floor"
	case lowWorkspace:
		p.State, p.Reason = "busy", "workspace disk below the pool floor"
	case lowRuntime:
		p.State, p.Reason = "busy", "runtime disk below the pool floor"
	default:
		if reason := h.LoadDefer(p.load, false); reason != "" {
			p.State, p.Reason = "busy", reason
		} else {
			p.State, p.Reason = "eligible", ""
		}
	}
}

func (d Deps) poolReports(ctx context.Context, cfg Config, hosts []Host, rel string, verify bool) ([]poolCandidate, error) {
	if err := d.poolStoreError(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, poolRoundTimeout)
	defer cancel()
	leases, err := d.Store.ObserveLeases(ctx)
	if err != nil {
		return nil, err
	}
	reports := make([]poolCandidate, len(hosts))
	indices := make(chan int, len(hosts))
	for i := range hosts {
		indices <- i
	}
	close(indices)
	var wg sync.WaitGroup
	for range min(4, len(hosts)) {
		wg.Go(func() {
			for i := range indices {
				host := hosts[i]
				probe := d.probePoolHost(ctx, host, rel, verify)
				probe.LiveSlots, probe.StaleSlots = poolSlotCounts(leases, host)
				reports[i] = poolCandidate{host, probe}
			}
		})
	}
	wg.Wait()
	reference := reports[0].image
	for i := range reports {
		reports[i].assess(reports[i].host, *cfg.Pool, reference)
	}
	return reports, nil
}

// An expectation already matched the read-only preview. Losing eligibility
// during admission is transient and cannot select a different launch plan.
func (p *poolProbe) requirePlannedImage(image poolImage) {
	if p.State == "eligible" && p.image != image {
		p.State, p.Reason = "busy", "planned image changed during admission; regenerate the launch plan"
	} else if p.State == "ineligible" {
		p.State = "busy"
	}
}

func poolRank(reports []poolCandidate, verify bool) []poolCandidate {
	var eligible []poolCandidate
	for _, report := range reports {
		if report.State == "eligible" {
			eligible = append(eligible, report)
		}
	}
	slices.SortFunc(eligible, func(a, b poolCandidate) int {
		if !verify && a.WarmMirror != b.WarmMirror {
			if a.WarmMirror {
				return -1
			}
			return 1
		}
		spare := func(p poolCandidate) int { return p.MaxRuns - max(p.LiveSlots, *p.Running) }
		if diff := spare(b) - spare(a); diff != 0 {
			return diff
		}
		return strings.Compare(a.Host, b.Host)
	})
	return eligible
}

func poolRefusal(checkout string, reports []poolCandidate) error {
	reasons := make([]string, 0, len(reports))
	retryable := false
	for _, report := range reports {
		reasons = append(reasons, report.Host+": "+report.Reason)
		retryable = retryable || report.State == "busy" || report.State == "unavailable"
	}
	reason := "no eligible remote pool host (" + strings.Join(reasons, "; ") + ")"
	if retryable {
		return deferFor(PathScope(checkout), reason, 2*time.Second)
	}
	return fmt.Errorf("%s; check `dot remote status` and the pool configuration", reason)
}

// previewPool picks the host a run would take now. With busyOK (--plan) and
// no eligible host, it picks the best busy host instead, so a plan can be
// saved and waited on while the pool is full; busy hosts passed every image
// check, so their image resolves.
func (d Deps) previewPool(ctx context.Context, cfg Config, hosts []Host, checkout, rel string, verify, busyOK bool, timing *Timings) (poolCandidate, error) {
	defer timing.begin(phaseLoad)()
	reports, err := d.poolReports(ctx, cfg, hosts, rel, verify)
	if err != nil {
		return poolCandidate{}, err
	}
	if err := ctx.Err(); err != nil {
		return poolCandidate{}, err
	}
	if ranked := poolRank(reports, verify); len(ranked) > 0 {
		return ranked[0], nil
	}
	if busyOK {
		// A host short only of a slot or load headroom frees up as runs end;
		// one below a memory or disk floor waits for someone to free space,
		// so it ranks after them.
		var transient, floored []poolCandidate
		for _, report := range reports {
			if report.State != "busy" {
				continue
			}
			report.State = "eligible"
			if report.belowFloor {
				floored = append(floored, report)
			} else {
				transient = append(transient, report)
			}
		}
		busy := transient
		if len(busy) == 0 {
			busy = floored
		}
		if ranked := poolRank(busy, verify); len(ranked) > 0 {
			best := ranked[0]
			for _, report := range reports {
				if report.Host == best.Host {
					return report, nil
				}
			}
		}
	}
	return poolCandidate{}, poolRefusal(checkout, reports)
}

// resolvePoolPlan resolves the expected host independently of current
// ranking. A plan file names it directly. A hash can match any configured
// host's current plan, including a host with no spare capacity.
func (d Deps) resolvePoolPlan(ctx context.Context, cfg Config, hosts []Host, checkout, rel string, verify bool, timing *Timings, expected planExpectation, resolve func(Host, poolImage) (LaunchPlan, error)) (poolCandidate, LaunchPlan, error) {
	defer timing.begin(phaseLoad)()
	if expected.file != nil {
		i := slices.IndexFunc(hosts, func(host Host) bool { return host.Name == expected.file.Host })
		if i < 0 {
			return poolCandidate{}, LaunchPlan{}, &PlanMismatch{message: fmt.Sprintf("remote launch plan changed: host %q is no longer in the selected pool. Regenerate the launch plan", expected.file.Host)}
		}
		hosts = hosts[i : i+1]
	}
	reports, err := d.poolReports(ctx, cfg, hosts, rel, verify)
	if err != nil {
		return poolCandidate{}, LaunchPlan{}, err
	}
	if err := ctx.Err(); err != nil {
		return poolCandidate{}, LaunchPlan{}, err
	}

	// In the hash-only mismatch diagnostic, prefer the same current plan
	// an ordinary preview would show. Unranked reports are still checked
	// for a matching identity before reporting a mismatch.
	ranked := poolRank(reports, verify)
	var candidate poolCandidate
	var current LaunchPlan
	unresolved := false
	for _, report := range reports {
		if report.image.id == "" {
			unresolved = true
			continue
		}
		plan, err := resolve(report.host, report.image)
		if err != nil {
			return report, LaunchPlan{}, err
		}
		if expected.file != nil || plan.PlanID == expected.id {
			return report, plan, nil
		}
		if current.PlanID == "" || len(ranked) > 0 && report.Host == ranked[0].Host {
			candidate, current = report, plan
		}
	}
	if unresolved {
		// Without an image proof we cannot tell a stale hash from a
		// temporarily unreachable planned host.
		return poolCandidate{}, LaunchPlan{}, deferFor(PathScope(checkout), "cannot resolve every candidate needed for the expected plan; check dot remote status", 2*time.Second)
	}
	return candidate, current, nil
}

package remote

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// admitOptions is what a verify or src job asks of the admission controller.
type admitOptions struct {
	// Scope is the one-job-at-a-time lease: the checkout's path scope for
	// verify (shared with run), or a src scope per clone.
	Scope     string
	Container string
	// Busy explains a held Scope lease.
	Busy        func(*admission.Lease) string
	Cwd         string
	Wait        time.Duration
	Ignore      admission.IgnoreSet
	IgnoreSrc   string
	IgnoreFrom  []IgnoreOrigin
	Timing      *Timings
	PlannedHost *poolCandidate // Set only after the expectation matched before admission.
}

// srcScope is the lease scope of one third-party clone on one host. It is not
// a local path, so `dot remote status` lists it without a mirror.
func srcScope(h Host, name string) string {
	if name == "" {
		name = "."
	}
	return "remote-src:" + h.Name + "/" + name
}

// admit takes the job's own lease, then one of the host's max_runs leases,
// then reads the host's load - the order and the rules a run follows. Every
// defer releases what it already holds.
func (d Deps) admit(ctx context.Context, h Host, opts admitOptions) (*Leases, error) {
	if d.Store == nil {
		if d.StoreErr != nil {
			return nil, fmt.Errorf("the admission store is unavailable (%w), so a remote job cannot hold its leases: make sure the state directory is writable", d.StoreErr)
		}
		return nil, errors.New("the admission store is unavailable, so a remote job cannot hold its leases: run `dot admit status` to open and check the store")
	}
	runner := d.Runner
	if runner == nil {
		runner = exec.NewProbeRunner()
	}
	self, err := admission.SelfLease(ctx, runner, opts.Cwd)
	if err != nil {
		return nil, err
	}
	self.Host = h.Name
	self.Container = opts.Container
	if self.Session == "" {
		self.Session = "dot remote"
	}
	stop := opts.Timing.begin(phasePathWait)
	own, err := acquire(ctx, d.Store, opts.Scope, self, 1, opts.Wait, false, opts.Busy)
	stop()
	if err != nil {
		return nil, err
	}
	leases := &Leases{Path: own}
	self.Container = "" // The shared host slot has no container of its own.
	stop = opts.Timing.begin(phaseHostWait)
	hostSlot, err := AcquireHost(ctx, d.Store, self, h, opts.Wait, opts.Ignore.Slot)
	stop()
	if err != nil {
		opts.Timing.release(leases)
		return nil, err
	}
	leases.Host = hostSlot
	leases.stop = heartbeat(own, hostSlot)
	admission.NoteOverflowSlot(d.errOut(), hostSlot.Lease(), h.MaxRuns, opts.IgnoreSrc)
	if h.MaxLoadRatio > 0 {
		stop := opts.Timing.begin(phaseLoad)
		load := d.ProbeLoad(ctx, h)
		stop()
		if reason := h.LoadDefer(load, false); reason != "" {
			if !opts.Ignore.RemoteLoad {
				opts.Timing.release(leases)
				return nil, deferFor(HostScope(h.Name), reason, time.Minute)
			}
			source := opts.IgnoreSrc
			if source == "" {
				source = "--ignore"
			}
			ui.WriteWarning(d.errOut(), fmt.Sprintf("admission: remote host load ignored (%s): %s", source, reason))
		}
	}
	return leases, nil
}

func (d Deps) admitFixedRun(ctx context.Context, h Host, checkout string, opts RunOptions) (*Leases, error) {
	if d.Store == nil {
		if d.StoreErr != nil {
			return nil, fmt.Errorf("the admission store is unavailable (%w), so a remote run cannot hold its leases: make sure the state directory is writable (`dot admit status` opens the same store and reports the same error)", d.StoreErr)
		}
		return nil, errors.New("the admission store is unavailable, so a remote run cannot hold its leases: run `dot admit status` to open and check the store")
	}
	return d.admit(ctx, h, admitOptions{
		Scope: PathScope(checkout), Cwd: checkout, Wait: opts.Wait, Ignore: opts.Ignore,
		IgnoreSrc: opts.IgnoreSrc, Timing: opts.Timing,
		Busy: func(holder *admission.Lease) string { return pathBusyReason(checkout, holder) },
	})
}

// admitPool holds one checkout lease across candidates. Attempts that lose a
// host slot race or the read-only recheck are discarded before remote mutation.
func (d Deps) admitPool(ctx context.Context, cfg Config, hosts []Host, checkout, rel string, verify bool, opts admitOptions) (poolCandidate, *Leases, error) {
	if err := d.poolStoreError(); err != nil {
		return poolCandidate{}, nil, err
	}
	if err := poolIgnoreRefusal(opts.Ignore, opts.IgnoreSrc, opts.IgnoreFrom); err != nil {
		return poolCandidate{}, nil, err
	}
	runner := d.Runner
	if runner == nil {
		runner = exec.NewProbeRunner()
	}
	self, err := admission.SelfLease(ctx, runner, checkout)
	if err != nil {
		return poolCandidate{}, nil, err
	}
	deadline := time.Now().Add(opts.Wait)
	// A planned run tries its planned host only (tryPoolHosts narrows the
	// same way), so its deferrals name only that host.
	candidates := hosts
	if opts.PlannedHost != nil {
		candidates = []Host{opts.PlannedHost.host}
	}
	stop := opts.Timing.begin(phasePathWait)
	pathSlot, err := AcquirePath(ctx, d.Store, self, Host{}, checkout, opts.Wait)
	stop()
	if err != nil {
		return poolCandidate{}, nil, poolPathBusy(err, candidates)
	}
	leases := &Leases{Path: pathSlot}
	defer func() {
		if leases.stop == nil {
			opts.Timing.release(leases)
		}
	}()
	budget := ctx
	if opts.Wait > 0 {
		var cancel context.CancelFunc
		budget, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	for {
		chosen, reports, err := d.tryPoolHosts(budget, cfg, hosts, rel, verify, self, leases, opts)
		if ctx.Err() != nil {
			return poolCandidate{}, nil, ctx.Err()
		}
		if budget.Err() != nil {
			return poolCandidate{}, nil, poolBudgetDeferral(checkout, candidates, reports)
		}
		if err != nil {
			return poolCandidate{}, nil, err
		}
		if leases.Host != nil {
			container := ""
			if verify {
				container = chosen.host.VerifyContainer(rel)
			}
			if err := pathSlot.SetRemoteTarget(chosen.Host, container); err != nil {
				return poolCandidate{}, nil, err
			}
			leases.stop = heartbeat(pathSlot, leases.Host)
			return chosen, leases, nil
		}
		refusal := poolRefusal(checkout, reports)
		var deferred *Deferred
		if !errors.As(refusal, &deferred) || time.Until(deadline) <= 0 {
			return poolCandidate{}, nil, refusal
		}
		delay := min(2*time.Second, time.Until(deadline))
		select {
		case <-ctx.Done():
			return poolCandidate{}, nil, ctx.Err()
		case <-budget.Done():
			return poolCandidate{}, nil, refusal
		case <-time.After(delay):
			if budget.Err() != nil {
				return poolCandidate{}, nil, refusal
			}
		}
	}
}

// poolStoreError is the pool's form of the fixed-host store error: it keeps the
// cause the store failed to open with.
func (d Deps) poolStoreError() error {
	if d.Store != nil {
		return nil
	}
	if d.StoreErr != nil {
		return fmt.Errorf("the admission store is unavailable (%w), so the remote pool cannot hold its leases: make sure the state directory is writable (`dot admit status` opens the same store and reports the same error)", d.StoreErr)
	}
	return errors.New("the admission store is unavailable, so the remote pool cannot hold its leases: run `dot admit status` to open and check the store")
}

// IgnoreOrigin is one place admission ignore rules come from: the
// environment variable or the durable `dot admit relax` override.
type IgnoreOrigin struct {
	Source string
	Set    admission.IgnoreSet
}

// poolIgnoreRefusal is the one guard pool run and verify, dry-run, plan and
// execution all pass: the pool ranks hosts by their slots and load, so a rule
// that skips either check refuses the pool. It names where the rule comes from
// and how to clear it, since nothing else tells the person.
// Each source that skips a check is named with its own clearing command,
// since clearing one leaves the other's rule in force.
func poolIgnoreRefusal(ignore admission.IgnoreSet, source string, from []IgnoreOrigin) error {
	if len(from) == 0 {
		from = []IgnoreOrigin{{Source: source, Set: ignore}}
	}
	var causes, clears []string
	for _, origin := range from {
		var rules []string
		if origin.Set.Slot {
			rules = append(rules, "slot")
		}
		if origin.Set.RemoteLoad {
			rules = append(rules, "remote-load")
		}
		if len(rules) == 0 {
			continue
		}
		name, clear := "an admission ignore rule", "drop the ignore rule"
		switch origin.Source {
		case admission.IgnoreEnv:
			name, clear = "the environment variable "+admission.IgnoreEnv, "unset "+admission.IgnoreEnv
		case "dot admit relax":
			name, clear = "the durable override set by `dot admit relax`", "run `dot admit relax --clear`"
		}
		causes = append(causes, name+" skips "+strings.Join(rules, " and "))
		clears = append(clears, clear)
	}
	if len(causes) == 0 {
		return nil
	}
	return fmt.Errorf("the remote pool needs its slot and load checks, but %s: %s, or select an explicit --host",
		strings.Join(causes, ", and "), strings.Join(clears, " and "))
}

// poolPathBusy keeps a path-wait deferral and names every candidate, none of
// which was probed while the checkout path stayed busy.
func poolPathBusy(err error, hosts []Host) error {
	var deferred *Deferred
	if !errors.As(err, &deferred) {
		return err
	}
	reasons := make([]string, 0, len(hosts))
	for _, h := range hosts {
		reasons = append(reasons, h.Name+": not probed, the checkout path stayed busy")
	}
	outcome := deferred.Outcome
	outcome.Reason = fmt.Sprintf("%s (%s)", outcome.Reason, strings.Join(reasons, "; "))
	return &Deferred{Outcome: outcome}
}

// poolBudgetDeferral is the exit-75 deferral when --wait runs out mid-round.
// It keeps each host's exclusion reason from the round that was cut short.
func poolBudgetDeferral(checkout string, hosts []Host, reports []poolCandidate) error {
	reasons := make([]string, 0, len(hosts))
	for _, h := range hosts {
		reason := "not probed before the --wait budget expired"
		for _, report := range reports {
			if report.Host != h.Name {
				continue
			}
			switch {
			case report.Reason != "":
				reason = report.Reason
			case report.State == "eligible":
				reason = "eligible, but the --wait budget expired before its slot was taken"
			}
		}
		reasons = append(reasons, h.Name+": "+reason)
	}
	return deferFor(PathScope(checkout), "remote pool wait budget expired before a host could be admitted ("+strings.Join(reasons, "; ")+"); check `dot remote status`", 2*time.Second)
}

func (d Deps) tryPoolHosts(ctx context.Context, cfg Config, hosts []Host, rel string, verify bool, self admission.Lease, leases *Leases, opts admitOptions) (poolCandidate, []poolCandidate, error) {
	timing := opts.Timing
	if opts.PlannedHost != nil {
		hosts = []Host{opts.PlannedHost.host}
	}
	stop := timing.begin(phaseLoad)
	reports, err := d.poolReports(ctx, cfg, hosts, rel, verify)
	stop()
	if err != nil {
		return poolCandidate{}, nil, err
	}
	reference := reports[0].image
	if planned := opts.PlannedHost; planned != nil {
		reports[0].requirePlannedImage(planned.image)
	}
	for _, candidate := range poolRank(reports, verify) {
		if ctx.Err() != nil {
			break
		}
		stop := timing.begin(phaseHostWait)
		slot, err := AcquireHost(ctx, d.Store, self, candidate.host, 0, false)
		stop()
		if err != nil {
			var deferred *Deferred
			if !errors.As(err, &deferred) {
				return poolCandidate{}, reports, err
			}
			candidate.State, candidate.Reason = "busy", "the host slot was taken during admission"
		} else {
			leases.Host = slot
			stop := timing.begin(phaseLoad)
			probe := d.probePoolHost(ctx, candidate.host, rel, verify)
			stop()
			probe.LiveSlots, probe.StaleSlots = candidate.LiveSlots, candidate.StaleSlots
			probe.assess(candidate.host, *cfg.Pool, reference)
			if planned := opts.PlannedHost; planned != nil {
				probe.requirePlannedImage(planned.image)
			}
			if probe.State == "eligible" {
				return poolCandidate{candidate.host, probe}, reports, nil
			}
			stop = timing.begin(phaseCleanup)
			err := slot.Release()
			stop()
			if err != nil {
				timing.noteCleanup(1)
				return poolCandidate{}, reports, err
			}
			leases.Host = nil
			candidate.poolProbe = probe
		}
		for i := range reports {
			if reports[i].Host == candidate.Host {
				reports[i] = candidate
				break
			}
		}
	}
	return poolCandidate{}, reports, nil
}

// preflightTemplate asks the host, read-only, about one container name and the
// image: whether the name is taken (running or stopped) and which user the image
// runs as. Every runtime query is checked, as a run's inspection is.
const preflightTemplate = `name=%s
runtime=%s
if listed=$("$runtime" ps -a --filter "name=^$name$" --format '{{.Names}}' 2>&1); then
  if [ -z "$listed" ]; then
    printf 'container\tabsent\n'
  elif running=$("$runtime" ps --filter "name=^$name$" --format '{{.Names}}' 2>&1); then
    if [ -n "$running" ]; then printf 'container\trunning\n'; else printf 'container\tstopped\n'; fi
  else
    printf 'container\tquery-failed\t%%s\n' "$running"
  fi
else
  printf 'container\tquery-failed\t%%s\n' "$listed"
fi
if [ -n "$listed" ]; then
  if owner=$("$runtime" inspect -f '{{index .Config.Labels "net.staix.dot.remote-owner"}}' "$name" 2>/dev/null); then
    printf 'owner\t%%s\n' "$owner"
  fi
fi
if user=$("$runtime" image inspect -f '{{.Config.User}}' %s 2>/dev/null); then
  image_known=yes
  printf 'image\tknown\nuser\t%%s\n' "$user"
else
  printf 'image\tunknown\n'
fi`

// containerOwner binds a container to the same machine and local lease scope.
// The admission store identity prevents a separate store from reclaiming a
// still-live job. A matching label is reclaimable only after the lease is held.
func (d Deps) containerOwner(scope string) string {
	store := ""
	if d.Store != nil {
		store = d.Store.Root
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{d.machine(), store, scope}, "\x00"))))
}

// verifyIdentityTemplate checks the host identity and the image account without
// mounting the repository or caches. setpriv --init-groups needs this account.
const verifyIdentityTemplate = `if uid=$(id -u) && gid=$(id -g); then
  if [ "$uid" = 0 ]; then
    printf 'identity\troot\n'
  elif [ "${image_known:-}" != yes ]; then
    printf 'identity\tunknown\n'
  elif %s run --rm --network none --read-only --user 0 --entrypoint getent %s passwd "$uid" >/dev/null 2>&1; then
    printf 'identity\tok\n'
  else
    printf 'identity\tmissing\t%%s:%%s\n' "$uid" "$gid"
  fi
else
  printf 'identity\tunknown\n'
fi`

// prepareContainer makes container's name free for this job: a stopped
// leftover is removed; a running leftover with our ownership label is reclaimed
// while a foreign/unlabelled one defers. A missing or
// root image stops the job before anything is sent.
func (d Deps) prepareContainer(ctx context.Context, h Host, container, scope string, verify bool) error {
	script := fmt.Sprintf(preflightTemplate, ShellQuote(container), ShellQuote(h.Runtime), ShellQuote(h.Image()))
	if verify {
		imageArg := ShellQuote(h.Image())
		if digestPattern.MatchString(h.Image()) || h.Runtime == "podman" && planIDPattern.MatchString(h.Image()) {
			imageArg = "--pull=never " + imageArg
		}
		script += "\n" + fmt.Sprintf(verifyIdentityTemplate, ShellQuote(h.Runtime), imageArg)
	}
	out, err := d.capture(ctx, SSHArgv(h.SSH, script), nil)
	if err != nil {
		return fmt.Errorf("checking %s on %s: %w", container, h.Name, err)
	}
	seen := parseContainerPreflight(out)
	switch seen.Container {
	case containerQueryFailed:
		return fmt.Errorf("%s could not report the container %s (%s): check that %s answers on %s", h.Name, container, seen.ContainerDetail, h.Runtime, h.Name)
	case containerRunning:
		if seen.Owner == d.containerOwner(scope) {
			if err := d.removeContainerStrict(ctx, h, container); err != nil {
				return err
			}
			fmt.Fprintf(d.errOut(), "dot remote: removed this machine's running leftover %s on %s\n", container, h.Name)
			break
		}
		return deferFor(scope, fmt.Sprintf("the container %s is already running on %s, so another machine is running this job; wait for it or remove it with `%s`",
			container, h.Name, sshCommand(h, h.Runtime+" rm -f "+quotedWord(container))), time.Minute)
	case containerStopped:
		if err := d.removeContainerStrict(ctx, h, container); err != nil {
			return err
		}
		fmt.Fprintf(d.errOut(), "dot remote: removed the stopped container %s left on %s\n", container, h.Name)
	}
	return seen.checkImage(h, verify)
}

type containerPreflight struct {
	inspection
	Owner    string
	Identity string
	HostIDs  string
}

func parseContainerPreflight(out string) containerPreflight {
	seen := containerPreflight{inspection: inspection{Container: containerAbsent, Image: imageUnknown}}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "owner":
			seen.Owner = fields[1]
		case "identity":
			seen.Identity = fields[1]
			if len(fields) > 2 {
				seen.HostIDs = fields[2]
			}
		case "container":
			seen.Container = fields[1]
			if len(fields) > 2 {
				seen.ContainerDetail = strings.Join(fields[2:], " ")
			}
		case "image":
			seen.Image = fields[1]
		case "user":
			seen.ImageUser = fields[1]
		}
	}
	return seen
}

func (seen containerPreflight) checkImage(h Host, verify bool) error {
	if verify && seen.Identity == "root" {
		return fmt.Errorf("%s's ssh account has UID 0: change remote.hosts.%s.ssh to an unprivileged account before verifying", h.Name, h.Name)
	}

	if seen.Image == imageUnknown {
		return fmt.Errorf("%s does not have %s yet, so there is nothing to run in: run `dot remote setup`", h.Name, h.Image())
	}
	if imageRunsAsRoot(seen.ImageUser) {
		return fmt.Errorf("%s's image %s runs as root (no USER): give the image an unprivileged user (see docs/guides/servers.md) and re-run `dot remote setup`", h.Name, h.Image())
	}
	if verify && seen.Identity != "ok" {
		if seen.Identity != "missing" {
			return fmt.Errorf("could not determine the ssh account's UID/GID on %s with id -u and id -g: check remote.hosts.%s.ssh and the host's id command before verifying", h.Name, h.Name)
		}
		return fmt.Errorf("%s's image %s has no verified passwd entry for the host UID (%s): the image needs getent to check the account; install getent and build the image with the host UID and GID, then run `dot remote setup`", h.Name, h.Image(), seen.HostIDs)
	}
	return nil
}

// runContainer runs one remote command that starts container, and turns its
// end into dot's: the command's own status, 128+signal after removing the
// container on an interrupt, and a removal after ssh's own 255.
func (d Deps) runContainer(ctx context.Context, h Host, container, remoteCommand string) error {
	return d.runTimedContainer(ctx, h, container, remoteCommand, nil, nil, "", false)
}

func (d Deps) runTimedContainer(ctx context.Context, h Host, container, remoteCommand string, timing *Timings, attempt *launchAttempt, image string, expecting bool) error {
	argv := SSHArgv(h.SSH, remoteCommand)
	stop := timing.begin(phaseExecution)
	attempt.startExecution(d)
	exit, sig, err := d.ex()(ctx, argv, d.in(), d.out(), d.errOut())
	stop()
	attempt.observe(d, image, exit, sig, err)
	if err != nil {
		return err
	}
	if sig != 0 {
		timing.markInterrupted()
		if rerr := d.removeTimedContainer(ctx, h, container, timing, phaseCleanup); rerr != nil {
			return &ExitCode{Code: 128 + int(sig), Err: fmt.Errorf("interrupted by signal %d; %w", int(sig), rerr)}
		}
		return &ExitCode{Code: 128 + int(sig), Err: fmt.Errorf("interrupted by signal %d; removed %s on %s", int(sig), container, h.Name)}
	}
	if exit == sshFailureStatus {
		if rerr := d.removeTimedContainer(ctx, h, container, timing, phaseCleanup); rerr != nil {
			return &ExitCode{Code: exit, Err: fmt.Errorf("ssh or the command exited %d, so the job did not finish; %w", exit, rerr)}
		}
		return &ExitCode{Code: exit, Err: fmt.Errorf("ssh or the command exited %d, so the job did not finish; removed %s if it was left behind", exit, container)}
	}
	if exit != 0 {
		return remoteCommandFailed(exit, expecting)
	}
	return nil
}

func (d Deps) removeTimedContainer(ctx context.Context, h Host, container string, timing *Timings, phase timingPhase) error {
	defer timing.begin(phase)()
	err := d.removeContainerStrict(ctx, h, container)
	if err != nil && phase == phaseCleanup {
		timing.noteCleanup(1)
	}
	return err
}

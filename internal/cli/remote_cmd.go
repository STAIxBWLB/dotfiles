package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/remote"
)

// newRemoteCmd builds `dot remote`: heavy Linux-portable work moved to an
// ssh-reachable host without moving the source off this machine.
func newRemoteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "Run builds and tests in a container on an ssh-reachable host",
		Long: `Mirror a local git checkout to a host you can ssh to and run a command
there in a container. The local machine stays the only place source is edited:
a run sends git's view of the tree (tracked files plus untracked ones no ignore
rule covers), build outputs and secrets never leave the laptop, and nothing is
ever copied back. Results come back as the command's output and exit code.

Nothing is enabled until ~/.config/dotfiles/config.yaml carries a 'remote:'
block (see docs/guides/servers.md). A run holds two admission leases: one per
mirror path, so a repository and each of its worktrees run at most one job at a
time, and one per host, at most max_runs of them. Both show in
'dot admit status'. A run defers with exit 75 (EX_TEMPFAIL) when a lease is
held or the host's own load is at or over its limit; --wait retries a held
lease first, and DOT_ADMISSION_IGNORE=remote-load (or a
'dot admit relax --ignore remote-load' override) steps past the load check for
one run without relaxing anything local.

Interrupting a run removes its container. After a kill the next run of the
same path removes the one left behind.

'dot remote verify' runs a repo's own gate on the exact commit (or, with
--dirty, the working tree as it is) in a fresh checkout on the host, and
'dot remote src' clones and analyzes third-party code only on the host.`,
		SilenceUsage: true,
	}
	cmd.PersistentFlags().String("host", "", "remote host to use (default: the matching project's host, then remote.default)")
	cmd.PersistentFlags().Duration("wait", 0, "retry a held lease for this long before deferring (default 0: defer at once)")
	cmd.AddCommand(newRemoteSetupCmd())
	cmd.AddCommand(newRemoteRunCmd())
	cmd.AddCommand(newRemoteVerifyCmd())
	cmd.AddCommand(newRemoteEvidenceCmd())
	cmd.AddCommand(newRemoteHoldCmd())
	cmd.AddCommand(newRemoteSrcCmd())
	cmd.AddCommand(newRemoteStatusCmd())
	cmd.AddCommand(newRemotePruneCmd())
	cmd.AddCommand(newRemoteJobCmd())
	return cmd
}

// remoteSession loads the config and the seams every 'dot remote' subcommand
// needs, and resolves the host. checkout is the resolved path a job targets,
// which decides the host when --host is not given; it is empty for a command
// that addresses the host itself.
func remoteSession(cmd *cobra.Command, checkout string) (remote.Config, remote.Host, remote.Deps, error) {
	cfg, deps, err := remoteBase(cmd)
	if err != nil {
		return remote.Config{}, remote.Host{}, remote.Deps{}, err
	}
	name, _ := cmd.Flags().GetString("host")
	host, err := cfg.HostFor(name, checkout)
	if err != nil {
		return remote.Config{}, remote.Host{}, remote.Deps{}, err
	}
	return cfg, host, deps, nil
}

// remoteBase loads the config and wires the seams, without choosing a host.
// A run needs it that way round: the checkout it targets is what selects the
// project's host, and resolving the checkout needs the deps.
//
// --config is refused rather than ignored: it names a sync config (profile,
// packages, modules) and the remote block lives in the user state, so reading it
// as the state path would decode a document of the wrong shape, and ignoring it
// would build or pull on the default file's host while the person is reading
// another file. --home is the flag that picks a different state document.
func remoteBase(cmd *cobra.Command) (remote.Config, remote.Deps, error) {
	if configPath, _ := cmd.Flags().GetString("config"); configPath != "" {
		return remote.Config{}, remote.Deps{}, fmt.Errorf("dot remote reads its hosts from the user state, and --config names a sync config, which has no remote block (%s): drop --config, or pass --home (or DOTFILES_HOME) to read another home's state", configPath)
	}
	home := homeFor(cmd)
	var state *config.UserState
	var err error
	if override := homeOverrideFrom(cmd); override != "" {
		state, err = config.LoadStateForHome(override)
	} else {
		state, err = config.LoadState()
	}
	if err != nil {
		return remote.Config{}, remote.Deps{}, fmt.Errorf("loading config: %w", err)
	}
	cfg, err := remote.Load(state.Remote, home)
	if err != nil {
		return remote.Config{}, remote.Deps{}, err
	}
	deps := remote.DefaultDeps(watchdogRunner(false))
	deps.In, deps.Out, deps.Err = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	// Reuse writes the socket directory and starts a master, so read-only
	// and preview paths never turn it on (REVIEW.md: no service or state
	// from a read-only or dry-run command).
	if remoteReuseAllowed(cmd) {
		if note := deps.EnableSSHReuse(cfg); note != "" {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), note)
		}
	}
	return cfg, deps, nil
}

// remoteReuseAllowed reports whether cmd may write the ssh socket directory
// and start a master: not status, job check or a prune listing (no --yes),
// and not under --dry-run or --plan.
func remoteReuseAllowed(cmd *cobra.Command) bool {
	switch cmd.Name() {
	case "status", "check":
		return false
	case "prune":
		if f := cmd.Flags().Lookup("yes"); f == nil || f.Value.String() != "true" {
			return false
		}
	}
	for _, flag := range []string{"dry-run", "plan"} {
		if f := cmd.Flags().Lookup(flag); f != nil && f.Value.String() == "true" {
			return false
		}
	}
	return true
}

// remoteIgnore resolves the rules a remote run steps past. It reads only the
// relax override and the environment, so an unrelated admission key that fails
// validation cannot block remote work.
func remoteIgnore(store *admission.Store) (admission.IgnoreSet, string, []remote.IgnoreOrigin, error) {
	var set admission.IgnoreSet
	var from []remote.IgnoreOrigin
	source := ""
	if spec := strings.TrimSpace(os.Getenv(admission.IgnoreEnv)); spec != "" {
		parsed, err := admission.ParseIgnoreSet(spec)
		if err != nil {
			return admission.IgnoreSet{}, "", nil, fmt.Errorf("%s=%q: %w", admission.IgnoreEnv, spec, err)
		}
		set = set.Union(parsed)
		source = admission.IgnoreEnv
		from = append(from, remote.IgnoreOrigin{Source: admission.IgnoreEnv, Set: parsed})
	}
	if store == nil {
		return set, source, from, nil
	}
	override, err := store.LoadRelaxOverride(false)
	if err != nil {
		return set, source, from, err
	}
	if override == nil {
		return set, source, from, nil
	}
	relaxed, err := override.IgnoreSet()
	if err != nil {
		return set, source, from, err
	}
	if relaxed.Any() {
		if source == "" {
			source = "dot admit relax"
		}
		// Each source is kept with its own rules: a refusal names every
		// source that skips a check, since clearing one leaves the other.
		from = append(from, remote.IgnoreOrigin{Source: "dot admit relax", Set: relaxed})
	}
	return set.Union(relaxed), source, from, nil
}

func newRemoteSetupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Check the host and build or pull the dev image",
		Long: `Check that the host answers over ssh in batch mode and has git, rsync 3.2.3
or newer, and a container runtime, then build the image from your Dockerfile
(with the host user's UID/GID as build arguments) or pull the prebuilt ref.
Re-run it after editing the Dockerfile: it is the only thing that rebuilds the
image. dot ships no image of its own; the servers guide carries a starter.`,
		Args:         cobra.NoArgs,
		RunE:         runRemoteSetup,
		SilenceUsage: true,
	}
	cmd.Flags().Bool("json", false, "print the report as JSON")
	cmd.Flags().String("profile", "", "build or pull a job profile's image instead of the dev image (remote.hosts.<host>.jobs.<profile>)")
	return cmd
}

func runRemoteSetup(cmd *cobra.Command, _ []string) error {
	_, host, deps, err := remoteSession(cmd, "")
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("profile") {
		name, _ := cmd.Flags().GetString("profile")
		profile, perr := host.Profile(name)
		if perr != nil {
			return perr
		}
		host = profile.ImageHost(host)
	}
	p := printerFrom(cmd)
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	asJSON, _ := cmd.Flags().GetBool("json")
	report, err := deps.Setup(cmd.Context(), host, remote.SetupOptions{DryRun: dryRun, JSON: asJSON})
	if err != nil {
		return err
	}
	if asJSON {
		data, merr := json.MarshalIndent(report, "", "  ")
		if merr != nil {
			return merr
		}
		p.Line("%s", data)
		return nil
	}
	if dryRun {
		return nil
	}
	p.Header("dot remote setup")
	p.KV("Host", fmt.Sprintf("%s (%s, %s)", report.Host, report.SSH, report.Runtime))
	p.KV("User", report.User)
	p.KV("CPUs", strconv.Itoa(report.CPUs))
	p.KV("Git", report.Git)
	p.KV("Rsync", report.RsyncVersion)
	p.KV("Runtime", report.RuntimeVersion)
	action := "pulled"
	if report.Built {
		action = "built"
	}
	p.KV("Image", report.Image+" ("+action+", runs as "+report.ImageUser+")")
	p.Success("%s is ready for `dot remote run`", report.Host)
	return nil
}

func newRemoteRunCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run [<path>] -- <command> [<arg>...]",
		Short: "Mirror a checkout and run a command on the host",
		Long: `Mirror the checkout at PATH (default: the current directory) and run CMD in
a container with the mirror at /work/<PATH relative to remote.local_root>. One
CMD argument is a shell script; several are an argv. Caches named in the host's
'caches' block are mounted, so dependency downloads survive between runs.

Everything the command writes stays on the host: the mirror keeps build
outputs between runs and nothing comes back. PATH must be below
remote.local_root, and may not be that root or $HOME.

-p PORT publishes the container's PORT on the host's 127.0.0.1 only and
forwards local 127.0.0.1:PORT to it over the run's own ssh connection, for the
life of the run (repeatable). A port already taken here fails the run.

--cgroup gives the command a writable cgroup v2 subtree, its path in
DOT_REMOTE_CGROUP: the container starts as root with CAP_SYS_ADMIN and a private
cgroup namespace only to set the subtree up, then drops to the image's own user
with every capability removed before the command runs. The host must use
cgroup v2 and let the runtime grant CAP_SYS_ADMIN with AppArmor unconfined.

--plan --json prints the resolved launch environment without acquiring a slot.
For an execution, --json writes one completion receipt to stderr after cleanup.
--correlate ID also keeps local evidence of the command and prints its handle on
the next line; 'dot remote evidence' checks it.`,
		Args:         cobra.ArbitraryArgs,
		RunE:         runRemoteRun,
		SilenceUsage: true,
	}
	addRemoteLaunchFlags(cmd)
	cmd.Flags().Bool("timings", false, "emit one JSON phase timing record to stderr")
	cmd.Flags().IntSliceP("port", "p", nil, "publish PORT on the host loopback and forward it to local 127.0.0.1:PORT (repeatable)")
	cmd.Flags().Bool("cgroup", false, "delegate a writable cgroup v2 subtree to the command (path in DOT_REMOTE_CGROUP)")
	addRemoteInputFlags(cmd)
	return cmd
}

func runRemoteRun(cmd *cobra.Command, _ []string) (err error) {
	launch, err := remoteLaunchFlags(cmd)
	if err != nil {
		return err
	}
	timing := remoteTimings(cmd, false)
	var jobErr error
	if timing != nil {
		defer func() { timing.Finish(cmd.Context(), cmd.ErrOrStderr(), errors.Join(jobErr, err)) }()
	}
	p := printerFrom(cmd)
	path, command, err := splitRemoteArgs(cmd)
	if err != nil {
		return err
	}
	cfg, deps, err := remoteBase(cmd)
	if err != nil {
		return err
	}
	// The checkout is resolved before the host is chosen: with no PATH the
	// default is the checkout the current directory belongs to, and a project
	// entry's host applies to it. Choosing the host first would only ever see
	// remote.default for that case. Resolved here rather than in the run because
	// the config's project match compares resolved paths.
	checkout, err := remote.ResolveCheckout(cmd.Context(), deps, path)
	if err != nil {
		return err
	}
	hostName, _ := cmd.Flags().GetString("host")
	ignore, source, from, err := remoteIgnore(deps.Store)
	if err != nil {
		return err
	}
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	wait, _ := cmd.Flags().GetDuration("wait")
	if wait < 0 {
		return usageError(cmd, fmt.Errorf("--wait must not be negative"))
	}
	ports, _ := cmd.Flags().GetIntSlice("port")
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return usageError(cmd, fmt.Errorf("-p %d is not a TCP port (1-65535)", port))
		}
	}
	cgroup, _ := cmd.Flags().GetBool("cgroup")
	jobErr = deps.Run(cmd.Context(), cfg, remote.RunOptions{
		Path:       checkout,
		HostName:   hostName,
		Command:    command,
		Wait:       wait,
		Ignore:     ignore,
		IgnoreSrc:  source,
		IgnoreFrom: from,
		DryRun:     dryRun,
		Home:       homeFor(cmd),
		Ports:      ports,
		Cgroup:     cgroup,
		Inputs:     remoteInputFlags(cmd),
		Timing:     timing,
		Launch:     launch,
	})
	return remoteDeferred(cmd, p, jobErr)
}

func newRemoteHoldCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hold -- <command> [<arg>...]",
		Short: "Reserve a remote host slot while running a local command",
		Long: `Reserve one of the host's max_runs slots and check the host's load,
then run COMMAND locally with its input and output attached. The slot is
released when COMMAND exits. The host defaults to remote.default.

With --gpus N, one nvidia-smi probe picks N devices with at least
--gpu-min-free-mb MiB free that no other dot lease on this machine holds,
leases each one, and passes their UUIDs to COMMAND as DOT_REMOTE_GPUS
(comma-separated).

A held slot, a host at its load limit or too few eligible GPUs defers with
exit 75 and COMMAND does not start. With --dry-run, show the slot, the host
load and the GPU probe without reserving capacity.`,
		Args:         cobra.ArbitraryArgs,
		RunE:         runRemoteHold,
		SilenceUsage: true,
	}
	cmd.Flags().Bool("json", false, "print the defer or dry-run record as JSON")
	cmd.Flags().Int("gpus", 0, "lease this many GPUs and pass them as DOT_REMOTE_GPUS")
	cmd.Flags().Int("gpu-min-free-mb", 0, "free memory in MiB a GPU needs to be leased")
	return cmd
}

func runRemoteHold(cmd *cobra.Command, args []string) error {
	if cmd.ArgsLenAtDash() != 0 || len(args) == 0 {
		return usageError(cmd, errors.New("pass a command after --: dot remote hold -- COMMAND [ARG...]"))
	}
	wait, _ := cmd.Flags().GetDuration("wait")
	if wait < 0 {
		return usageError(cmd, errors.New("--wait must not be negative"))
	}
	gpus, _ := cmd.Flags().GetInt("gpus")
	minFree, _ := cmd.Flags().GetInt("gpu-min-free-mb")
	if gpus < 0 || minFree < 0 {
		return usageError(cmd, errors.New("--gpus and --gpu-min-free-mb must not be negative"))
	}
	if cmd.Flags().Changed("gpu-min-free-mb") && gpus == 0 {
		return usageError(cmd, errors.New("--gpu-min-free-mb needs --gpus N: pass how many GPUs to lease"))
	}
	_, host, deps, err := remoteSession(cmd, "")
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	asJSON, _ := cmd.Flags().GetBool("json")
	err = deps.Hold(cmd.Context(), host, remote.HoldOptions{
		Command: args, Cwd: cwd, Wait: wait, DryRun: dryRun, JSON: asJSON,
		GPUs: gpus, GPUMinFreeMB: minFree,
	})
	return remoteDeferred(cmd, printerFrom(cmd), err)
}

func newRemoteVerifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify [<path>] [--dirty] [-- <command> [<arg>...]]",
		Short: "Verify an exact commit in a fresh host checkout",
		Long: `Push PATH's exact commit (HEAD, or with --dirty a throwaway commit of the
working tree) to an owner-only bare repository on the host, check it out fresh
in a container next to the base branch, and run COMMAND there. Without a
command, the matching remote.projects entry's 'verify' runs. The real git
history lets a repo's own gate (diff against main, commit checks) run unchanged.

--dirty stages the working tree (tracked files plus untracked ones no ignore
rule covers) in a throwaway index and writes a commit object on top of HEAD:
the checkout's index, branches and refs are untouched. The base is
remote.projects.<path>.base, or the remote's default branch. The pushed ref is
deleted when the job ends. verify and run of one checkout exclude each other.

--plan --json prints the resolved launch environment without acquiring a slot.
For an execution, --json writes one completion receipt to stderr after cleanup.
--correlate ID also keeps local evidence of the command and prints its handle on
the next line; 'dot remote evidence' checks it.`,
		Args:         cobra.ArbitraryArgs,
		RunE:         runRemoteVerify,
		SilenceUsage: true,
	}
	cmd.Flags().Bool("dirty", false, "verify the working tree as it is, not HEAD (index and refs untouched)")
	addRemoteLaunchFlags(cmd)
	cmd.Flags().Bool("timings", false, "emit one JSON phase timing record to stderr")
	addRemoteInputFlags(cmd)
	return cmd
}

func runRemoteVerify(cmd *cobra.Command, _ []string) (err error) {
	launch, err := remoteLaunchFlags(cmd)
	if err != nil {
		return err
	}
	timing := remoteTimings(cmd, true)
	var jobErr error
	if timing != nil {
		defer func() { timing.Finish(cmd.Context(), cmd.ErrOrStderr(), errors.Join(jobErr, err)) }()
	}
	p := printerFrom(cmd)
	args := cmd.Flags().Args()
	dash := cmd.ArgsLenAtDash()
	var path string
	var command []string
	switch {
	case dash < 0 && len(args) > 1:
		if plan, _ := cmd.Flags().GetBool("plan"); plan {
			return fmt.Errorf("--plan takes at most one PATH; put the command after --: dot remote verify --plan [PATH] -- COMMAND")
		}
		return fmt.Errorf("pass the command after --: dot remote verify [PATH] -- COMMAND")
	case dash < 0 && len(args) == 1:
		path = args[0]
	case dash > 1:
		return fmt.Errorf("pass at most one PATH before --: %s", strings.Join(args[:dash], " "))
	case dash >= 0:
		if dash == 1 {
			path = args[0]
		}
		command = args[dash:]
	}
	cfg, deps, err := remoteBase(cmd)
	if err != nil {
		return err
	}
	checkout, err := remote.ResolveCheckout(cmd.Context(), deps, path)
	if err != nil {
		return err
	}
	opts, err := remoteJobFlags(cmd, deps)
	if err != nil {
		return err
	}
	dirty, _ := cmd.Flags().GetBool("dirty")
	opts.Path, opts.Command, opts.Dirty, opts.Home = checkout, command, dirty, homeFor(cmd)
	opts.Inputs = remoteInputFlags(cmd)
	opts.Timing = timing
	opts.Launch = launch
	jobErr = deps.Verify(cmd.Context(), cfg, opts)
	return remoteDeferred(cmd, p, jobErr)
}

func addRemoteLaunchFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("json", false, "emit a JSON plan or completion receipt and preserve JSON deferrals")
	cmd.Flags().Bool("plan", false, "print the launch plan without claiming a slot (requires --json)")
	cmd.Flags().String("expect-plan", "", "require a plan ID or saved plan JSON before launch (mismatch exits 78)")
	cmd.Flags().String("correlate", "", "keep local evidence of this command under your ID and print its handle (requires --json)")
}

func remoteLaunchFlags(cmd *cobra.Command) (remote.LaunchOptions, error) {
	plan, _ := cmd.Flags().GetBool("plan")
	asJSON, _ := cmd.Flags().GetBool("json")
	expect, _ := cmd.Flags().GetString("expect-plan")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if plan && !asJSON {
		return remote.LaunchOptions{}, usageError(cmd, fmt.Errorf("--plan requires --json"))
	}
	if cmd.Flags().Changed("expect-plan") && strings.TrimSpace(expect) == "" {
		return remote.LaunchOptions{}, usageError(cmd, fmt.Errorf("--expect-plan requires a plan ID or file"))
	}
	if (plan && expect != "") || (dryRun && (plan || expect != "")) {
		return remote.LaunchOptions{}, usageError(cmd, fmt.Errorf("--plan, --expect-plan and --dry-run cannot be combined"))
	}
	correlate, _ := cmd.Flags().GetString("correlate")
	if cmd.Flags().Changed("correlate") {
		switch {
		case !remote.ValidCorrelation(correlate):
			return remote.LaunchOptions{}, usageError(cmd, fmt.Errorf("--correlate needs an ID of 1 to 128 letters, digits, '.', '_', ':' or '-'"))
		case !asJSON:
			return remote.LaunchOptions{}, usageError(cmd, fmt.Errorf("--correlate requires --json"))
		case plan || dryRun:
			return remote.LaunchOptions{}, usageError(cmd, fmt.Errorf("--correlate cannot be combined with --plan or --dry-run: neither launches the command"))
		}
	}
	return remote.LaunchOptions{Plan: plan, Expect: expect, Receipt: asJSON && !dryRun, Version: cmd.Root().Version, Correlate: correlate}, nil
}

func newRemoteEvidenceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "evidence <handle> --operation run|verify --expect-plan <id|file> -- <command> [<arg>...]",
		Short: "Check that a launch passed with this plan and command",
		Long: `Check the evidence that 'dot remote run' or 'dot remote verify' kept with
--json --correlate ID. HANDLE is the handle of the dot.remote.correlation/v1
line that launch printed. The check reads only this machine's state and never
contacts a host. Evidence belongs to the user who launched, so --home does not
select it, and --config is refused.

It exits 0 only when the launch passed and its operation, plan and command are
the ones given here. Another operation, plan or command exits 78 and names what
differs. An unknown handle, or a launch that did not pass or never reported,
exits 1. Give COMMAND as it ran: one argument is a shell script, several are an
argv, and a verify without a command ran the project's 'verify' value as one
argument.

The answer says nothing about the source. Compare the commit or tree yourself.`,
		Example: `  dot remote verify --json --expect-plan ./plan.json --correlate ci-42 -- make test
  dot remote evidence 0123456789abcdef0123456789abcdef --operation verify --expect-plan ./plan.json -- make test`,
		Args:         cobra.ArbitraryArgs,
		RunE:         runRemoteEvidence,
		SilenceUsage: true,
	}
	cmd.Flags().String("operation", "", "the operation that was launched: run or verify")
	cmd.Flags().String("expect-plan", "", "the plan ID or saved plan JSON of the launch")
	return cmd
}

func runRemoteEvidence(cmd *cobra.Command, args []string) error {
	if cmd.ArgsLenAtDash() != 1 || len(args) < 2 {
		return usageError(cmd, errors.New("pass one handle, then the command after --: dot remote evidence HANDLE --operation run|verify --expect-plan ID|FILE -- COMMAND [ARG...]"))
	}
	if configPath, _ := cmd.Flags().GetString("config"); configPath != "" {
		return usageError(cmd, errors.New("dot remote evidence reads no config: drop --config"))
	}
	operation, _ := cmd.Flags().GetString("operation")
	if operation != "run" && operation != "verify" {
		return usageError(cmd, errors.New("--operation must be run or verify"))
	}
	expect, _ := cmd.Flags().GetString("expect-plan")
	if strings.TrimSpace(expect) == "" {
		return usageError(cmd, errors.New("--expect-plan requires a plan ID or file"))
	}
	if err := remote.DefaultDeps(watchdogRunner(false)).CheckEvidence(args[0], operation, expect, args[1:]); err != nil {
		return err
	}
	printerFrom(cmd).Success("passed with this operation, plan and command (the source is not checked)")
	return nil
}

func remoteTimings(cmd *cobra.Command, verify bool) *remote.Timings {
	enabled, _ := cmd.Flags().GetBool("timings")
	if !enabled {
		return nil
	}
	return remote.NewTimings(verify, nil)
}

func addRemoteInputFlags(cmd *cobra.Command) {
	cmd.Flags().Int64("max-input-bytes", 0, "limit estimated checkout and artifact bytes (0 means unlimited)")
	cmd.Flags().Bool("allow-large-input", false, "allow this invocation to exceed --max-input-bytes")
	cmd.Flags().StringArray("artifact", nil, "send one build artifact separately from the checkout (repeatable; verify requires --dirty)")
}

func remoteInputFlags(cmd *cobra.Command) remote.InputOptions {
	max, _ := cmd.Flags().GetInt64("max-input-bytes")
	allow, _ := cmd.Flags().GetBool("allow-large-input")
	artifacts, _ := cmd.Flags().GetStringArray("artifact")
	return remote.InputOptions{MaxBytes: max, AllowLarge: allow, Artifacts: artifacts}
}

func newRemoteSrcCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "src [<name>] -- <command> [<arg>...]",
		Short: "Clone or analyze third-party source on the host",
		Long: `Run COMMAND in a container in the host's third-party source area: src_root
(default ~/dot-remote-src) without NAME, which is where a clone is made, or
src_root/NAME with it. Untrusted code is cloned and analyzed only on the host:
nothing local is sent, nothing comes back but output, and no cache volume is
mounted, so it cannot reach the caches trusted builds reuse.

A NAME the host has no clone of exits 66 (EX_NOINPUT).`,
		Example: `  dot remote src -- git clone https://example.com/x.git x
  dot remote src x -- rg -n unsafe`,
		Args:         cobra.ArbitraryArgs,
		RunE:         runRemoteSrc,
		SilenceUsage: true,
	}
	cmd.Flags().Bool("json", false, "print the defer record as JSON")
	return cmd
}

func runRemoteSrc(cmd *cobra.Command, _ []string) error {
	p := printerFrom(cmd)
	name, command, err := splitRemoteArgs(cmd)
	if err != nil {
		return fmt.Errorf("%s", strings.Replace(err.Error(), "dot remote run [PATH]", "dot remote src [NAME]", 1))
	}
	cfg, deps, err := remoteBase(cmd)
	if err != nil {
		return err
	}
	job, err := remoteJobFlags(cmd, deps)
	if err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	err = deps.Src(cmd.Context(), cfg, remote.SrcOptions{
		Name: name, HostName: job.HostName, Command: command, Wait: job.Wait,
		Ignore: job.Ignore, IgnoreSrc: job.IgnoreSrc, DryRun: job.DryRun, Cwd: cwd,
	})
	return remoteDeferred(cmd, p, err)
}

// remoteJobFlags reads the flags every remote job shares.
func remoteJobFlags(cmd *cobra.Command, deps remote.Deps) (remote.VerifyOptions, error) {
	hostName, _ := cmd.Flags().GetString("host")
	ignore, source, from, err := remoteIgnore(deps.Store)
	if err != nil {
		return remote.VerifyOptions{}, err
	}
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	wait, _ := cmd.Flags().GetDuration("wait")
	if wait < 0 {
		return remote.VerifyOptions{}, fmt.Errorf("--wait must not be negative")
	}
	return remote.VerifyOptions{HostName: hostName, Wait: wait, Ignore: ignore, IgnoreSrc: source, IgnoreFrom: from, DryRun: dryRun}, nil
}

// remoteDeferred turns a deferred job into exit 75 and passes anything else on.
func remoteDeferred(cmd *cobra.Command, p *Printer, err error) error {
	var deferred *remote.Deferred
	if errors.As(err, &deferred) {
		asJSON, _ := cmd.Flags().GetBool("json")
		return remoteDeferExit(p, deferred, asJSON)
	}
	return err
}

// splitRemoteArgs separates PATH from CMD at the first `--`. Without one the
// whole argument list is CMD and the path is the current directory, because a
// bare first argument is far more often a command than a checkout.
func splitRemoteArgs(cmd *cobra.Command) (string, []string, error) {
	args := cmd.Flags().Args()
	dash := cmd.ArgsLenAtDash()
	plan, _ := cmd.Flags().GetBool("plan")
	if dash < 0 {
		dash = 0
		if plan {
			// --plan takes no command, so without -- every argument would
			// be read as PATH; say so instead of reporting extra PATHs.
			if len(args) > 1 {
				return "", nil, fmt.Errorf("--plan takes at most one PATH; put the command after --: dot remote run --plan [PATH] -- COMMAND")
			}
			dash = len(args)
		}
	}
	if dash > 1 {
		return "", nil, fmt.Errorf("pass at most one PATH before --: %s", strings.Join(args[:dash], " "))
	}
	command := args[dash:]
	if len(command) == 0 && !plan {
		return "", nil, fmt.Errorf("needs a command: dot remote run [PATH] -- COMMAND [ARG...]")
	}
	if dash == 1 {
		return args[0], command, nil
	}
	return "", command, nil
}

// remoteDeferExit prints why a run did not start and returns exit 75.
func remoteDeferExit(p *Printer, deferred *remote.Deferred, asJSON bool) error {
	outcome := deferred.Outcome
	if asJSON {
		data, err := json.MarshalIndent(outcome, "", "  ")
		if err != nil {
			return err
		}
		p.Line("%s", data)
	} else {
		p.Warn("remote run deferred (scope %s)", outcome.Scope)
		p.KV("Reason", outcome.Reason)
		p.KV("Retry after", fmt.Sprintf("%ds", outcome.RetryAfterSeconds))
	}
	return &ExitCodeError{Code: ExitDeferred, Err: fmt.Errorf("remote run deferred: %s", outcome.Reason)}
}

func newRemoteStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show host load, runs, mirrors and image age",
		Long: `Report the host's own load against its limit, the runs this machine holds
there (mirror path, container, owner, age), external commands holding slots
(program, PID, start time), the size of every mirror and bare
repository, and how old the dev image is. A host that cannot answer still shows
the local half: the leases this machine holds are facts the host does not have
to confirm.`,
		Args:         cobra.NoArgs,
		RunE:         runRemoteStatus,
		SilenceUsage: true,
	}
	cmd.Flags().Bool("json", false, "print the status as JSON")
	return cmd
}

func runRemoteStatus(cmd *cobra.Command, _ []string) error {
	p := printerFrom(cmd)
	cfg, deps, err := remoteBase(cmd)
	if err != nil {
		return err
	}
	name, _ := cmd.Flags().GetString("host")
	if name == "" && cfg.Default == "" {
		if hosts := cfg.PoolHosts("", ""); len(hosts) > 0 {
			name = hosts[0].Name
		}
	}
	host, err := cfg.Host(name)
	if err != nil {
		return err
	}
	status, err := deps.Status(cmd.Context(), cfg, host)
	if err != nil {
		return err
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		data, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			return err
		}
		p.Line("%s", data)
		return nil
	}
	p.Header("dot remote status")
	p.KV("Host", fmt.Sprintf("%s (%s, %s)", status.Host, status.SSH, status.Runtime))
	p.KV("Image", statusImageLine(status))
	load := status.Load.String()
	if status.MaxLoadRatio > 0 {
		load += fmt.Sprintf(", limit %g x CPUs", status.MaxLoadRatio)
	} else {
		load += ", no load limit"
	}
	p.KV("Load", load)
	if status.Verdict != "" {
		p.KV("Gate", "would defer: "+status.Verdict)
	} else {
		p.KV("Gate", "admitting")
	}
	p.KV("Runs", fmt.Sprintf("%d held, at most %d", countRuns(status.Active, "host")+countRuns(status.Active, "hold"), status.MaxRuns))
	if status.PoolUnavailable != "" {
		p.KV("Pool", "unavailable: "+status.PoolUnavailable)
	}
	for _, candidate := range status.Pool {
		line := fmt.Sprintf("%s, %d live of %d slots, %d stale", candidate.State, candidate.LiveSlots, candidate.MaxRuns, candidate.StaleSlots)
		if candidate.Reason != "" {
			line += ", " + candidate.Reason
		}
		p.KV("Pool "+candidate.Host, line)
	}
	for _, run := range status.Active {
		line := fmt.Sprintf("  [%s] %s %s pid %d since %s", run.Kind, run.Scope, run.Owner, run.PID, run.Since.Format("2006-01-02 15:04"))
		if run.Container != "" {
			line += " container " + run.Container
		}
		line = appendHoldDetails(line, run.Program, run.CommandPID, run.GPUs)
		if run.Stale {
			line += " (stale)"
		}
		p.Line("%s", line)
	}
	if status.SizesUnavailable != "" {
		p.KV("Mirrors", "unavailable: "+status.SizesUnavailable)
	} else {
		p.KV("Mirrors", fmt.Sprintf("%d (%s)", len(status.Mirrors), totalSize(status.Mirrors)))
		for _, dir := range status.Mirrors {
			p.Line("  %s %s", sizeLabel(dir.Bytes), dir.Name)
		}
		p.KV("Bare repos", fmt.Sprintf("%d (%s)", len(status.BareRepos), totalSize(status.BareRepos)))
	}
	p.Blank()
	p.Line("%s", admission.UncoveredNote)
	return nil
}

func appendHoldDetails(line, program string, pid int, gpus []string) string {
	if program != "" {
		line += " command " + program
		if pid > 0 {
			line += fmt.Sprintf(" (command pid %d)", pid)
		}
	}
	if len(gpus) > 0 {
		line += " GPUs " + strings.Join(gpus, ", ")
	}
	return line
}

func statusImageLine(status remote.Status) string {
	line := status.Image
	switch {
	case status.ImageAge != "":
		line += " (built " + status.ImageAge + " ago)"
	case status.ImageCreated != "":
		line += " (built " + status.ImageCreated + ")"
	default:
		line += " (the host did not report it; run `dot remote setup`)"
	}
	return line
}

func countRuns(runs []remote.ActiveRun, kind string) int {
	count := 0
	for _, run := range runs {
		if run.Kind == kind && !run.Stale {
			count++
		}
	}
	return count
}

func totalSize(dirs []remote.DirSize) string {
	var total int64
	for _, dir := range dirs {
		total += dir.Bytes
	}
	return sizeLabel(total)
}

// sizeLabel renders a size in the units du reports, so a mirror listing is
// exact rather than 2.4% off from being passed through decimal units.
func sizeLabel(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	value := float64(bytes)
	for _, suffix := range []string{"KiB", "MiB", "GiB", "TiB"} {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%.1f PiB", value)
}

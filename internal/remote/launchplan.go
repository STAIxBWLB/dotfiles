package remote

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
)

const (
	launchPlanSchema     = "dot.remote.launch-plan/v1"
	launchReceiptSchema  = "dot.remote.receipt/v1"
	launchCancelledState = "cancelled" //nolint:misspell // #681 specifies this JSON value.
	launchProbeTimeout   = 30 * time.Second
	maxPlanFileSize      = 64 << 10
	planMismatchExit     = 78
)

// LaunchOptions controls plan output, a stateless expectation, and the optional
// completion receipt. The zero value leaves the existing launch path alone.
type LaunchOptions struct {
	Plan    bool
	Expect  string
	Receipt bool
	Version string
	// Correlate is the caller's ID for this launch. Empty keeps no evidence.
	Correlate string
}

// LaunchPlan describes the resolved environment of one run or verify.
type LaunchPlan struct {
	Schema     string         `json:"schema"`
	PlanID     string         `json:"plan_id"`
	Operation  string         `json:"operation"`
	Host       string         `json:"host"`
	Image      string         `json:"image_digest"`
	Platform   string         `json:"platform"`
	Runtime    string         `json:"runtime"`
	BaseRef    string         `json:"base_ref"`
	BaseCommit string         `json:"base_commit"`
	Version    string         `json:"dot_version"`
	Settings   launchSettings `json:"settings"`
	// Busy is set when every pool host was busy and --plan chose the best
	// busy one: why that host has no room now. It is state, not part of the
	// launch, so plan_id and the field diff leave it out; a saved busy plan
	// matches once the host has room.
	Busy string `json:"busy,omitempty"`
}

type launchSettings struct {
	Wait              time.Duration  `json:"wait_ns"`
	HangTimeout       *time.Duration `json:"hang_timeout_ns"`
	RunTimeout        *time.Duration `json:"run_timeout_ns"`
	ImageProbeTimeout time.Duration  `json:"image_probe_timeout_ns"`
	LoadProbeTimeout  time.Duration  `json:"load_probe_timeout_ns"`
	CPUs              int            `json:"cpus"`
	Memory            string         `json:"memory"`
	MaxRuns           int            `json:"max_runs"`
	MaxLoadRatio      float64        `json:"max_load_ratio"`
	EnvNames          []string       `json:"env_names"`
	Ports             []int          `json:"ports,omitempty"`
	Dirty             bool           `json:"dirty"`
	Cgroup            bool           `json:"cgroup"`
	IgnoreSlot        bool           `json:"ignore_slot"`
	IgnoreRemoteLoad  bool           `json:"ignore_remote_load"`
	MaxInputBytes     int64          `json:"max_input_bytes"`
	AllowLargeInput   bool           `json:"allow_large_input"`
}

func effectiveLaunchSettings(h Host, wait time.Duration, ignore admission.IgnoreSet, inputs InputOptions) launchSettings {
	names := make([]string, 0, len(h.Env))
	for _, pair := range h.EnvPairs() {
		names = append(names, pair.Key)
	}
	settings := launchSettings{
		Wait: wait, ImageProbeTimeout: launchProbeTimeout, CPUs: h.CPUs, Memory: h.Memory,
		MaxRuns: h.MaxRuns, MaxLoadRatio: h.MaxLoadRatio, EnvNames: names,
		IgnoreSlot: ignore.Slot, IgnoreRemoteLoad: ignore.RemoteLoad,
		MaxInputBytes: inputs.MaxBytes, AllowLargeInput: inputs.AllowLarge,
	}
	if h.MaxLoadRatio > 0 {
		settings.LoadProbeTimeout = loadProbeTimeout
	}
	return settings
}

var (
	digestPattern      = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	commitPattern      = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
	platformPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*/[a-z0-9][a-z0-9_.-]*$`)
	planIDPattern      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	planRefPattern     = regexp.MustCompile(`^refs/(heads|remotes)/[^[:space:][:cntrl:]]+$`)
	planVersionPattern = regexp.MustCompile(`^[A-Za-z0-9.+_-]+(?: [(][A-Za-z0-9.+_-]+[)])?$`)
)

// resolveLaunchPlan reuses the image proof from pool selection. Fixed hosts
// need a separate read-only image probe because they have no pool report.
func (d Deps) resolveLaunchPlan(ctx context.Context, h Host, image poolImage, operation, version string, base baseRef, commit string, settings launchSettings) (LaunchPlan, error) {
	if image.id == "" {
		probe, cancel := context.WithTimeout(ctx, launchProbeTimeout)
		defer cancel()
		// A registry digest may be absent or identify a multi-arch index.
		script := h.Runtime + " image inspect --format '{{.Id}} {{.Os}}/{{.Architecture}}' -- " + ShellQuote(h.Image())
		out, err := d.capture(probe, SSHArgv(h.SSH, script), nil)
		fields := strings.Fields(out)
		if err == nil && len(fields) == 2 {
			image.id, image.platform = fields[0], fields[1]
		}
	} else {
		settings.ImageProbeTimeout = poolProbeTimeout
	}
	if h.Runtime == "podman" && planIDPattern.MatchString(image.id) {
		image.id = "sha256:" + image.id
	}
	if !digestPattern.MatchString(image.id) || !platformPattern.MatchString(image.platform) {
		return LaunchPlan{}, fmt.Errorf("could not resolve a local image digest and platform for host %q: check its SSH and runtime, then run dot remote setup if the image is missing", h.Name)
	}
	plan := LaunchPlan{
		Schema: launchPlanSchema, Operation: operation, Host: h.Name, Image: image.id,
		Platform: image.platform, Runtime: h.Runtime, BaseRef: base.Local, BaseCommit: commit,
		Version: version, Settings: settings,
	}
	if !plan.validFields() {
		return LaunchPlan{}, errors.New("could not represent the resolved remote settings in a launch plan: check the configured host alias, runtime settings and dot version")
	}
	plan.PlanID = plan.id()
	return plan, nil
}

func (d Deps) resolveVerifyLaunch(ctx context.Context, h Host, image poolImage, checkout string, base baseRef, version string, settings launchSettings) (LaunchPlan, error) {
	var commit string
	if base.Local != "" {
		var err error
		commit, err = gitIn(ctx, checkout, nil, "rev-parse", "--verify", base.Local+"^{commit}")
		if err != nil || !commitPattern.MatchString(commit) {
			return LaunchPlan{}, errors.New("could not resolve the verify base commit: check the configured base branch and retry")
		}
	}
	return d.resolveLaunchPlan(ctx, h, image, "verify", version, base, commit, settings)
}

func (p LaunchPlan) write(out io.Writer) error {
	return json.NewEncoder(out).Encode(p)
}

func (p LaunchPlan) imageRef() string {
	if p.Runtime == "podman" {
		return strings.TrimPrefix(p.Image, "sha256:")
	}
	return p.Image
}

func appendLaunchPlatform(argv []string, platform string) []string {
	if platform != "" {
		return append(argv, "--pull=never", "--platform", platform)
	}
	return argv
}

func (p LaunchPlan) validFields() bool {
	if p.Schema != launchPlanSchema || (p.Operation != "run" && p.Operation != "verify") ||
		!namePattern.MatchString(p.Host) || !digestPattern.MatchString(p.Image) ||
		!platformPattern.MatchString(p.Platform) || (p.Runtime != "docker" && p.Runtime != "podman") ||
		!planVersionPattern.MatchString(p.Version) {
		return false
	}
	if (p.BaseRef != "" || p.BaseCommit != "") &&
		(p.Operation != "verify" || !planRefPattern.MatchString(p.BaseRef) || !commitPattern.MatchString(p.BaseCommit)) {
		return false
	}
	if !memoryPattern.MatchString(p.Settings.Memory) || p.Settings.EnvNames == nil || !slices.IsSorted(p.Settings.EnvNames) {
		return false
	}
	for _, name := range p.Settings.EnvNames {
		if !envPattern.MatchString(name) {
			return false
		}
	}
	return true
}

func (p LaunchPlan) id() string {
	p.PlanID, p.Busy = "", ""
	data, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type planExpectation struct {
	id   string
	file *LaunchPlan
}

func readPlanExpectation(value string) (planExpectation, error) {
	if value == "" || planIDPattern.MatchString(value) {
		return planExpectation{id: value}, nil
	}
	file, err := os.OpenFile(value, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return planExpectation{}, errors.New("could not open the expected plan file: pass a plan_id or save fresh --plan --json output")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxPlanFileSize {
		return planExpectation{}, errors.New("expected plan file must be a regular JSON file of at most 64 KiB: save fresh --plan --json output")
	}
	decoder := json.NewDecoder(io.LimitReader(file, maxPlanFileSize+1))
	decoder.DisallowUnknownFields()
	var plan LaunchPlan
	var extra json.RawMessage
	if err := decoder.Decode(&plan); err != nil || decoder.Decode(&extra) != io.EOF ||
		!plan.validFields() || !planIDPattern.MatchString(plan.PlanID) || plan.id() != plan.PlanID {
		return planExpectation{}, errors.New("invalid expected plan file: save fresh --plan --json output")
	}
	return planExpectation{id: plan.PlanID, file: &plan}, nil
}

// PlanMismatch is a refusal before remote execution. Exit 78 means a plan no
// longer matches the resolved launch environment.
type PlanMismatch struct {
	message string
}

func (e *PlanMismatch) Error() string { return e.message }
func (e *PlanMismatch) ExitCode() int { return planMismatchExit }

// With an expectation, 78 is reserved for a refusal before admission. The
// receipt still records the original status from the container.
func remoteCommandFailed(exit int, expecting bool) *ExitCode {
	if expecting && exit == planMismatchExit {
		return &ExitCode{Code: 1, Err: fmt.Errorf("remote command exited with status %d (reserved for plan mismatch; returning status 1)", exit)}
	}
	return &ExitCode{Code: exit, Err: fmt.Errorf("remote command exited with status %d", exit)}
}

func (e planExpectation) compare(current LaunchPlan) error {
	if e.id == "" || current.PlanID == e.id {
		return nil
	}
	if e.file == nil {
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		return &PlanMismatch{message: "remote launch plan changed. Pass the saved plan file to --expect-plan for a field diff. Current plan: " + string(data)}
	}
	wanted, observed := planFields(*e.file), planFields(current)
	fields := sortedKeys(observed)
	lines := []string{"remote launch plan changed:"}
	for _, field := range fields {
		if wanted[field] != observed[field] {
			lines = append(lines, fmt.Sprintf("  %s: expected %s, current %s", field, wanted[field], observed[field]))
		}
	}
	lines = append(lines, "Review the changed fields and regenerate the plan to accept them.")
	return &PlanMismatch{message: strings.Join(lines, "\n")}
}

func planFields(plan LaunchPlan) map[string]string {
	plan.Busy = ""
	fields := make(map[string]string)
	for prefix, record := range map[string]any{"": plan, "settings.": plan.Settings} {
		data, err := json.Marshal(record)
		if err != nil {
			continue
		}
		var values map[string]json.RawMessage
		if err := json.Unmarshal(data, &values); err != nil {
			continue
		}
		for key, value := range values {
			if key != "settings" {
				fields[prefix+key] = string(value)
			}
		}
	}
	// Keep absent and empty port lists identical, including in field diffs.
	if _, ok := fields["settings.ports"]; !ok {
		fields["settings.ports"] = "[]"
	}
	return fields
}

// LaunchReceipt records only information the launch itself could observe.
type LaunchReceipt struct {
	Schema    string     `json:"schema"`
	Operation string     `json:"operation"`
	Host      string     `json:"host"`
	PlanID    *string    `json:"plan_id"`
	Image     *string    `json:"image_digest"`
	Reason    string     `json:"reason,omitempty"`
	Exit      *int       `json:"exit_status"`
	Started   *time.Time `json:"started_at"`
	Ended     time.Time  `json:"ended_at"`
	State     string     `json:"state"`
}

type launchAttempt struct {
	receipt     LaunchReceipt
	lost        bool
	interrupted bool
	evidence    *evidenceRecord
}

func startLaunch(operation string, options LaunchOptions) *launchAttempt {
	if !options.Receipt || options.Plan {
		return nil
	}
	return &launchAttempt{receipt: LaunchReceipt{Schema: launchReceiptSchema, Operation: operation}}
}

func (a *launchAttempt) host(h Host) {
	if a != nil {
		a.receipt.Host = h.Name
	}
}

func (a *launchAttempt) resolved(plan LaunchPlan) {
	if a != nil {
		a.receipt.PlanID = &plan.PlanID
	}
}

func (a *launchAttempt) resolveBestEffort(plan LaunchPlan, err error) LaunchPlan {
	if err != nil {
		a.receipt.Reason = "launch-plan-unavailable"
		return LaunchPlan{}
	}
	a.resolved(plan)
	return plan
}

func (a *launchAttempt) startExecution(d Deps) {
	if a != nil {
		now := d.now().UTC()
		a.receipt.Started = &now
	}
}

func (a *launchAttempt) observe(d Deps, image string, exit int, sig syscall.Signal, err error) {
	if a == nil {
		return
	}
	a.receipt.Ended = d.now().UTC()
	a.interrupted = sig != 0
	a.lost = err != nil || exit == sshFailureStatus
	// The runtime's 125-127 codes can report a startup failure rather than
	// a container exit. Even with a known image ID, no receipt can prove use.
	if !a.interrupted && !a.lost && (exit < 125 || exit > 127) {
		a.receipt.Exit = &exit
		if image != "" {
			a.receipt.Image = &image
		}
	}
}

func (a *launchAttempt) finish(ctx context.Context, d Deps, err error) {
	if a == nil {
		return
	}
	var deferred *Deferred
	switch {
	case errors.As(err, &deferred):
		a.receipt.State = "deferred"
	case a.interrupted || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		a.receipt.State = launchCancelledState
	case a.lost:
		a.receipt.State = "lost"
	case a.receipt.Started != nil && a.receipt.Exit != nil && *a.receipt.Exit == 0 && err == nil:
		a.receipt.State = "passed"
	default:
		a.receipt.State = "failed"
	}
	if a.receipt.Ended.IsZero() {
		a.receipt.Ended = d.now().UTC()
	}
	data, err := json.Marshal(a.receipt)
	if err == nil {
		_, _ = d.errOut().Write(append(append([]byte{'\n'}, data...), '\n'))
	}
	a.finishEvidence(d, d.errOut())
}

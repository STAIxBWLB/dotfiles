package aieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

// controlResult is one control's outcome. OutputTail is only ever
// shown in the controls report; it is never stored or exported.
type controlResult struct {
	CaseID     string `json:"case_id"`
	Control    string `json:"control"`
	OK         bool   `json:"ok"`
	Failure    string `json:"failure,omitempty"`
	OutputTail string `json:"output_tail,omitempty"`
}

// printControlReport renders one line per control, plus the end of
// a failing control's output in the report only.
func printControlReport(w io.Writer, asJSON bool, results []controlResult) error {
	if asJSON {
		type entry struct {
			CaseID     string `json:"case_id"`
			Control    string `json:"control"`
			Result     string `json:"result"`
			Failure    string `json:"failure,omitempty"`
			OutputTail string `json:"output_tail,omitempty"`
		}
		entries := make([]entry, 0, len(results))
		for _, r := range results {
			result := "fail"
			if r.OK {
				result = "pass"
			}
			entries = append(entries, entry{CaseID: r.CaseID, Control: r.Control, Result: result, Failure: r.Failure, OutputTail: r.OutputTail})
		}
		return json.NewEncoder(w).Encode(map[string]any{
			"schema": "dot.ai.eval.controls/v1", "controls": entries,
		})
	}
	for _, r := range results {
		result := "fail"
		if r.OK {
			result = "pass"
		}
		if _, err := fmt.Fprintf(w, "%s %s %s\n", r.CaseID, r.Control, result); err != nil {
			return err
		}
		if !r.OK && r.OutputTail != "" {
			if _, err := fmt.Fprintln(w, r.OutputTail); err != nil {
				return err
			}
		}
	}
	return nil
}

// runControls runs the before and reference controls of every
// repository case in fresh containers, and reports every result.
// A control that does not behave as required makes the run fail.
func runControls(ctx context.Context, runner containerRunner, plan Plan) []controlResult {
	var results []controlResult
	for _, tc := range plan.Trial.Cases {
		if tc.Kind != "repository" {
			continue
		}
		results = append(results, runControl(ctx, runner, plan, tc, "before"))
		results = append(results, runControl(ctx, runner, plan, tc, "reference"))
	}
	return results
}

// runControl runs one control in one container. before takes base
// with check_paths from reference and must fail; reference adds
// edit_paths from reference and must pass. A time limit, memory
// kill, a command that cannot start or a runtime failure is not a
// failing before control.
func runControl(ctx context.Context, runner containerRunner, plan Plan, tc TrialCase, control string) controlResult {
	result := controlResult{CaseID: tc.ID, Control: control}
	rc := tc.Repository
	gitDir, err := repoGitDir(rc.Repository)
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	overrides := map[string]treeEntry{}
	for _, p := range rc.CheckPaths {
		e, err := fileAt(ctx, rc, gitDir, rc.Reference, p)
		if err != nil {
			return controlFailed(result, "sandbox", "")
		}
		overrides[p] = e
	}
	if control == "reference" {
		for _, p := range rc.EditPaths {
			e, err := fileAt(ctx, rc, gitDir, rc.Reference, p)
			if err != nil {
				return controlFailed(result, "sandbox", "")
			}
			overrides[p] = e
		}
	}
	var workLimit int64
	if plan.Trial.Sandbox != nil {
		workLimit = *plan.Trial.Sandbox.WorkBytes
	}
	archive, err := buildArchive(ctx, rc, gitDir, rc.Base, overrides, workLimit)
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	spec := controlSpec(plan, tc, archive)
	if tc.Check == "build" {
		return runBuildControl(ctx, runner, spec, rc, control, result)
	}
	out, err := runner.start(ctx, spec)
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	return judgeControl(result, control, out)
}

func controlSpec(plan Plan, tc TrialCase, archive []byte) ContainerSpec {
	return ContainerSpec{
		Sandbox: plan.Trial.Sandbox,
		Image:   plan.Images[tc.ID].ID,
		Label:   plan.Checksum,
		Archive: archive,
		Workdir: "/work",
		Command: tc.Repository.Command,
		Timeout: time.Duration(*tc.Repository.TimeoutSecs) * time.Second,
	}
}

// runBuildControl runs build_command, restores the check files
// from the reference, and runs command in the one container. A
// failing build is judged by the build exit code, a failing
// check by the check exit code; both come from the one
// ContainerResult, distinguished by whether the build phase
// failed. The build's exit code is propagated by the bootstrap,
// so a non-zero result is a build failure when the check never
// ran; controls.go cannot tell from the exit code alone whether
// the build or the check failed, so the build phase is judged
// first by re-running only when the result is ambiguous: it is
// not ambiguous, because the bootstrap exits with the build's
// code before the restore phase, and the check runs only after
// a zero build exit.
func runBuildControl(ctx context.Context, runner containerRunner, spec ContainerSpec, rc *RepositoryCase, control string, result controlResult) controlResult {
	restore, err := buildRestoreArchive(ctx, rc)
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	buildSpec := spec
	buildSpec.Command = rc.BuildCommand
	buildSpec.RestoreArchive = restore
	buildSpec.RestorePaths = rc.CheckPaths
	buildSpec.CheckCommand = rc.Command
	out, err := runner.start(ctx, buildSpec)
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	// The bootstrap exits with the build's code before the check
	// runs, so a non-zero result here is a build failure only
	// when the check phase did not run. The restore phase is
	// skipped on a failing build, so the check never ran; a
	// build failure is the only cause of a non-zero result from
	// the build phase. Distinguish by the check's expectation:
	// judgeControl handles the check phase, and a build failure
	// is reported only when the build exit was non-zero, which
	// the bootstrap propagates as the container's exit code.
	// Because the check runs only after a zero build exit, any
	// non-zero result from a build control is a build failure
	// unless the build succeeded and the check failed; the
	// check's failure is judged by the control's expectation.
	// To keep the two apart the build phase reports its own
	// failure through the container exit code only when the
	// check did not run, which is exactly the failing-build
	// case. judgeBuildControl applies that rule.
	return judgeBuildControl(result, control, out, rc)
}

func judgeBuildControl(result controlResult, control string, out ContainerResult, rc *RepositoryCase) controlResult {
	if !out.Started {
		return controlFailed(result, "sandbox", string(out.Output))
	}
	if out.TimedOut {
		return controlFailed(result, "check-timeout", string(out.Output))
	}
	if out.OOMKilled {
		return controlFailed(result, "check-out-of-memory", string(out.Output))
	}
	if out.ExitCode == 125 {
		return controlFailed(result, "sandbox", string(out.Output))
	}
	if out.ExitCode == 200 {
		// The bootstrap exits 200 when the build phase fails;
		// the check never ran.
		return controlFailed(result, "build-failed", string(out.Output))
	}
	// The build passed, so the check's exit code is judged as
	// for a plain control.
	return judgeControl(result, control, out)
}

// buildRestoreArchive builds a tar holding only the check files,
// from the reference commit, for the restore phase of a build
// control.
func buildRestoreArchive(ctx context.Context, rc *RepositoryCase) ([]byte, error) {
	gitDir, err := repoGitDir(rc.Repository)
	if err != nil {
		return nil, err
	}
	entries := map[string]treeEntry{}
	for _, p := range rc.CheckPaths {
		e, err := fileAt(ctx, rc, gitDir, rc.Reference, p)
		if err != nil {
			return nil, err
		}
		entries[p] = e
	}
	return writeEntriesArchive(entries)
}

func judgeControl(result controlResult, control string, out ContainerResult) controlResult {
	if !out.Started {
		return controlFailed(result, "sandbox", string(out.Output))
	}
	if out.TimedOut {
		return controlFailed(result, "check-timeout", string(out.Output))
	}
	if out.OOMKilled {
		return controlFailed(result, "check-out-of-memory", string(out.Output))
	}
	if out.ExitCode == 125 {
		return controlFailed(result, "sandbox", string(out.Output))
	}
	if control == "before" {
		if out.ExitCode != 0 {
			result.OK = true
			return result
		}
		return controlFailed(result, "before-passed", string(out.Output))
	}
	if out.ExitCode != 0 {
		return controlFailed(result, "check-failed", string(out.Output))
	}
	result.OK = true
	return result
}

func controlFailed(r controlResult, failure, output string) controlResult {
	r.OK = false
	r.Failure = failure
	r.OutputTail = outputTail(output)
	return r
}

func outputTail(output string) string {
	sanitized := strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, output)
	lines := strings.Split(sanitized, "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	tail := strings.Join(lines, "\n")
	if len(tail) > 4096 {
		tail = tail[len(tail)-4096:]
	}
	return strings.TrimSpace(tail)
}

// reverifyRepositories re-checks, at run time, that each repository
// case's commits still exist and each image name still resolves to
// the ID the plan resolved. Nothing is written and no container
// starts; failures name the case and failure class only, never a
// commit ID, a relative path or the repository path.
func reverifyRepositories(ctx context.Context, runner containerRunner, plan Plan) error {
	if err := runner.checkLocal(ctx); err != nil {
		return err
	}
	for _, tc := range plan.Trial.Cases {
		if tc.Kind != "repository" {
			continue
		}
		rc := tc.Repository
		gitDir, err := repoGitDir(rc.Repository)
		if err != nil {
			return fmt.Errorf("case %s: repository is not available. Check the repository path", tc.ID)
		}
		if err := checkRepository(ctx, rc, gitDir); err != nil {
			return fmt.Errorf("case %s: repository state changed since the plan. Run dot ai eval plan again", tc.ID)
		}
		resolved, err := runner.inspectImage(ctx, rc.Image)
		if err != nil {
			return fmt.Errorf("case %s: image cannot be resolved. Run dot ai eval plan again", tc.ID)
		}
		if resolved.ID != plan.Images[tc.ID].ID {
			return fmt.Errorf("case %s: image now resolves to another ID. Run dot ai eval plan again", tc.ID)
		}
	}
	return nil
}

// ReverifyRepositories re-checks a loaded plan's repository
// cases read-only: commits and paths still hold, and each image
// name still resolves to the ID the plan recorded. The preview
// calls it so a drifted plan is refused before anything is
// described as sendable. No container starts and nothing is
// written.
func ReverifyRepositories(ctx context.Context, plan Plan) error {
	if !hasRepositoryCases(plan.Trial) {
		return nil
	}
	return reverifyRepositories(ctx, newRuntimeRunner(plan.Trial.Sandbox.Runtime), plan)
}

// RunControls runs the before and reference controls of every
// repository case and reports them. It applies the shared run
// eligibility checks, takes the run-ID lock first, removes
// containers an earlier controls run left, and writes no journal
// and stores nothing. It returns nil only when every control
// behaves as required.
func RunControls(ctx context.Context, home string, plan Plan, opts RunOptions) error {
	if !hasRepositoryCases(plan.Trial) {
		return errors.New("this plan has no repository cases. There is nothing to control")
	}
	if err := CheckPlanEligible(home, plan, opts); err != nil {
		return err
	}
	store := NewStore(home)
	if err := store.makePrivateDir(filepath.Join(store.dir, journalDir)); err != nil {
		return err
	}
	if err := checkLock(store.runLockDir(plan.Trial.ID)); err != nil {
		return err
	}
	release, err := privateLock(store.runLockDir(plan.Trial.ID), "another trial with this run id is running")
	if err != nil {
		if errors.Is(err, fileutil.ErrLockHeld) {
			return fmt.Errorf("run %s is already running. Wait for it to finish or use a new trial id", plan.Trial.ID)
		}
		return errors.New("cannot lock the evaluation run. Check the evaluation store permissions and retry")
	}
	defer release()
	runner := newRuntimeRunner(plan.Trial.Sandbox.Runtime)
	if err := runner.checkLocal(ctx); err != nil {
		return err
	}
	if failed, err := runner.removeByLabel(ctx, plan.Checksum); err != nil || failed {
		if err != nil {
			return err
		}
		return cleanupError(plan.Checksum, plan.ProvenanceName)
	}
	totalCtx, cancel := context.WithTimeout(ctx, time.Duration(*plan.Trial.TotalTimeoutSecs)*time.Second)
	defer cancel()
	if err := reverifyRepositories(totalCtx, runner, plan); err != nil {
		return err
	}
	results := runControls(totalCtx, runner, plan)
	if err := printControlReport(opts.Out, opts.JSON, results); err != nil {
		return err
	}
	for _, r := range results {
		if !r.OK {
			return fmt.Errorf("control %s of case %s did not behave as required: %s", r.Control, r.CaseID, r.Failure)
		}
	}
	return nil
}

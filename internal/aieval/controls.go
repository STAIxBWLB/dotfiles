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

// runControl runs one control. before takes base with check_paths
// from reference and must fail; reference adds edit_paths from
// reference and must pass. A time limit, memory kill, a command
// that cannot start or a runtime failure is not a failing before
// control.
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
	archive, err := buildArchive(ctx, rc, gitDir, rc.Base, overrides)
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	if tc.Check == "build" {
		return runBuildControl(ctx, runner, plan, tc, control, archive, result)
	}
	out, err := runner.start(ctx, controlSpec(plan, tc, archive, rc.Command))
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	return judgeControl(result, control, out)
}

func controlSpec(plan Plan, tc TrialCase, archive []byte, command []string) ContainerSpec {
	return ContainerSpec{
		Sandbox: plan.Trial.Sandbox,
		Image:   plan.Images[tc.ID].ID,
		Label:   plan.Checksum,
		Archive: archive,
		Workdir: "/work",
		Command: command,
		Timeout: time.Duration(*tc.Repository.TimeoutSecs) * time.Second,
	}
}

// runBuildControl runs build_command, then restores the check
// files in a fresh container and runs command. A build that
// rewrites a check file cannot change the judgement, because the
// check files come from the reference tree again.
func runBuildControl(ctx context.Context, runner containerRunner, plan Plan, tc TrialCase, control string, archive []byte, result controlResult) controlResult {
	rc := tc.Repository
	build, err := runner.start(ctx, controlSpec(plan, tc, archive, rc.BuildCommand))
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	if build.TimedOut {
		return controlFailed(result, "check-timeout", string(build.Output))
	}
	if build.OOMKilled {
		return controlFailed(result, "check-out-of-memory", string(build.Output))
	}
	if build.ExitCode != 0 {
		return controlFailed(result, "build-failed", string(build.Output))
	}
	// Rebuild the archive so the check files are again exactly the
	// reference content; the build ran in its own container and
	// left nothing behind.
	out, err := runner.start(ctx, controlSpec(plan, tc, archive, rc.Command))
	if err != nil {
		return controlFailed(result, "sandbox", "")
	}
	return judgeControl(result, control, out)
}

func judgeControl(result controlResult, control string, out ContainerResult) controlResult {
	if out.TimedOut {
		return controlFailed(result, "check-timeout", string(out.Output))
	}
	if out.OOMKilled {
		return controlFailed(result, "check-out-of-memory", string(out.Output))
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
// starts; a refusal names the case and field only.
func reverifyRepositories(ctx context.Context, runner containerRunner, plan Plan) error {
	if err := runner.checkLocal(ctx); err != nil {
		return err
	}
	if _, err := planRepositoryChecks(ctx, plan.Trial); err != nil {
		return err
	}
	for _, tc := range plan.Trial.Cases {
		if tc.Kind != "repository" {
			continue
		}
		resolved, err := runner.inspectImage(ctx, tc.Repository.Image)
		if err != nil {
			return fmt.Errorf("case %s: %w", tc.ID, err)
		}
		if resolved.ID != plan.Images[tc.ID].ID {
			return fmt.Errorf("case %s: image %s now resolves to %s, not the planned %s. Run dot ai eval plan again", tc.ID, tc.Repository.Image, resolved.ID, plan.Images[tc.ID].ID)
		}
	}
	return nil
}

// RunControls runs the before and reference controls of every
// repository case and reports them. It takes the run-ID lock first,
// removes containers an earlier controls run left, and writes no
// journal and stores nothing. It returns nil only when every
// control behaves as required.
func RunControls(ctx context.Context, home string, plan Plan, opts RunOptions) error {
	if !hasRepositoryCases(plan.Trial) {
		return errors.New("this plan has no repository cases. There is nothing to control")
	}
	store := NewStore(home)
	if err := store.checkHome(); err != nil {
		return err
	}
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
	if failed, err := runner.removeByLabel(ctx, plan.Checksum); err != nil || failed {
		if err != nil {
			return err
		}
		return fmt.Errorf("cannot remove containers with label %s=%s. Run dot ai eval run %s --close and retry", labelKey, plan.Checksum, plan.ProvenanceName)
	}
	if err := reverifyRepositories(ctx, runner, plan); err != nil {
		return err
	}
	results := runControls(ctx, runner, plan)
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

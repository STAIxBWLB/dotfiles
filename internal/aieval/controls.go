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
	"unicode"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

// ControlsSchema names the JSON report of run --controls.
const ControlsSchema = "dot.ai.eval.controls/v1"

// controlResult is one entry of the report. The report is the only place that
// shows the output of a control.
type controlResult struct {
	Case       string `json:"case"`
	Control    string `json:"control"`
	Result     string `json:"result"`
	OutputTail string `json:"output_tail,omitempty"`
}

// controlAsRequired is the result of a control that behaves as it must.
const controlAsRequired = "as-required"

// judgeControl compares how a container ended with what the control requires.
// The commands of before must run and fail. Whatever kept them from running, or
// from ending by themselves, is not such a failure.
func judgeControl(control string, ended outcome) string {
	switch {
	case control == "reference" && ended == outcomePassed,
		control == "before" && (ended == outcomeFailed || ended == outcomeBuild):
		return controlAsRequired
	case ended == outcomePassed:
		return "before-passed"
	}
	return string(ended)
}

// controlHint is the next step after a control with that result.
func controlHint(result string) string {
	if limit, ok := strings.CutPrefix(result, outcomeRefused); ok {
		return "Docker refused this sandbox." + limit + ". Change it in the trial to a value that docker allows here and plan again"
	}
	if limit, ok := strings.CutPrefix(result, outcomeIgnored); ok {
		return "Docker does not enforce the " + limit + " limit of the sandbox here. Enable it in the kernel and for docker, see docker info"
	}
	switch outcome(result) {
	case "before-passed":
		return "Choose check_paths or a command that fail without the solution"
	case outcomeFailed, outcomeBuild:
		return "Correct the commands, check_paths or the reference commit"
	case outcomeRestore:
		return "Correct build_command: it left something at check_paths that cannot be replaced"
	case outcomeNotStarted:
		return "Check that the image has the program that the command names"
	case outcomeTimeout:
		return "Raise timeout_seconds or use a shorter check"
	case outcomeOutput:
		return "Make the commands print less than 1 MiB"
	case outcomeTotal:
		return "Raise total_timeout_seconds and plan again"
	case outcomeInterrupt:
		return "Run the controls again"
	case outcomePages:
		return "The kernel under docker has larger memory pages than dot counts with, so the files may not fit. Use a docker whose kernel has pages of 4 KiB"
	case outcomeMemory:
		return "Raise sandbox.memory_bytes"
	}
	return "Check that docker works, that the image has sh, tar, rm and git, and that git fsck finds nothing missing in the repository"
}

// runControls runs both controls of every repository case. An error means that
// ctx has ended or that a container is left.
func runControls(ctx context.Context, runner containerRunner, plan Plan, repos []repository) ([]controlResult, error) {
	var results []controlResult
	next := 0
	for _, tc := range plan.Trial.Cases {
		if tc.Kind != "repository" {
			continue
		}
		repo, image := repos[next], plan.Images[next]
		next++
		for _, control := range []string{"before", "reference"} {
			spec := containerSpec{
				sandbox: *plan.Trial.Sandbox, image: image.ID, label: plan.Checksum,
				timeout: time.Duration(*tc.Repository.TimeoutSecs) * time.Second,
				build:   tc.Repository.BuildCommand, command: tc.Repository.Command,
				archive: func(ctx context.Context, w io.Writer) error {
					return repo.writeArchive(ctx, w, control == "reference")
				},
			}
			if tc.Check == "build" {
				spec.restore = tc.Repository.CheckPaths
			}
			ended, err := runner.run(ctx, spec)
			if ended.outcome != "" {
				result := controlResult{Case: tc.ID, Control: control, Result: judgeControl(control, ended.outcome)}
				if result.Result != controlAsRequired {
					result.OutputTail = outputTail(ended.output)
				}
				results = append(results, result)
			}
			if err != nil {
				return results, leftContainers(plan, err)
			}
			if err := ctx.Err(); err != nil {
				return results, err
			}
		}
	}
	return results, nil
}

// leftContainers says how to remove containers that dot could not remove, or
// could not look for. It keeps the cause.
func leftContainers(plan Plan, cause error) error {
	return fmt.Errorf("%w\ncontainers with the label %s=%s may be left. Check that docker is running, then run dot ai eval run PLAN-FILE --close with the file of this plan",
		cause, sandboxLabel, plan.Checksum)
}

// outputTail returns the last 20 lines, at most 4 KiB, without the characters
// that a terminal would act on.
func outputTail(output []byte) string {
	text := strings.Map(func(r rune) rune {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(string(output), "\uFFFD"))
	lines := strings.Split(strings.TrimRight(text, "\n "), "\n")
	text = strings.Join(lines[max(0, len(lines)-20):], "\n")
	cut := max(0, len(text)-4096)
	for cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut++
	}
	return text[cut:]
}

func printControls(w io.Writer, asJSON bool, results []controlResult) error {
	if asJSON {
		return json.NewEncoder(w).Encode(struct {
			Schema   string          `json:"schema"`
			Controls []controlResult `json:"controls"`
		}{ControlsSchema, append([]controlResult{}, results...)})
	}
	for _, r := range results {
		text := fmt.Sprintf("%s %s: %s\n", r.Case, r.Control, r.Result)
		if r.OutputTail != "" {
			text += "    " + strings.ReplaceAll(r.OutputTail, "\n", "\n    ") + "\n"
		}
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
	}
	return nil
}

// inspectRepositories checks the commits, paths and images of every repository
// case. It writes nothing and starts no container.
func inspectRepositories(ctx context.Context, runner containerRunner, trial Trial) ([]repository, []ResolvedImage, error) {
	var repos []repository
	var images []ResolvedImage
	for _, tc := range trial.Cases {
		if tc.Kind != "repository" {
			continue
		}
		repo, err := readRepository(ctx, tc, *trial.Sandbox.WorkBytes)
		if err != nil {
			return nil, nil, &repositoryError{tc.ID, false, err}
		}
		image, err := runner.resolveImage(ctx, tc.Repository.Image)
		if err != nil {
			return nil, nil, &repositoryError{tc.ID, true, err}
		}
		image.Case = tc.ID
		repos, images = append(repos, repo), append(images, image)
	}
	return repos, images, nil
}

// repositoryError is a refusal of plan. It names a commit, a path or an image,
// which run must not show.
type repositoryError struct {
	caseID string
	image  bool
	cause  error
}

func (e *repositoryError) Error() string { return "case " + e.caseID + ": " + e.cause.Error() }

// checkUnchanged repeats the checks of plan for run. Its errors name the case
// and the kind of failure only.
func checkUnchanged(ctx context.Context, runner containerRunner, plan Plan) ([]repository, error) {
	repos, images, err := inspectRepositories(ctx, runner, plan.Trial)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if refused, ok := errors.AsType[*repositoryError](err); ok {
		if refused.image {
			return nil, fmt.Errorf("case %s: the image of the plan cannot be read. Check that docker is running and has the image, or run dot ai eval plan again, which names it", refused.caseID)
		}
		return nil, fmt.Errorf("case %s: a commit or a file of the plan cannot be read any more. Run dot ai eval plan again, which names it", refused.caseID)
	}
	for i, image := range images {
		if image != plan.Images[i] {
			return nil, fmt.Errorf("case %s: the image name leads to another image than in the plan. Run dot ai eval plan again", image.Case)
		}
	}
	return repos, err
}

// VerifyRepositories refuses a plan whose commits or images are gone or have
// moved, and returns the details that the preview shows. It writes nothing and
// starts no container.
func VerifyRepositories(ctx context.Context, plan Plan) ([]PlanRepository, error) {
	if !hasRepositoryCases(plan.Trial) {
		return nil, nil
	}
	runner, err := connectRuntime(ctx, plan.KeyEnv)
	if err != nil {
		return nil, err
	}
	repos, err := checkUnchanged(ctx, runner, plan)
	if err != nil {
		return nil, err
	}
	return planRepositories(plan, repos), nil
}

// lockRun takes the lock of a run ID. busy is the next step when another
// process has it.
func (s Store) lockRun(id, busy string) (func(), error) {
	if err := s.makePrivateDir(filepath.Join(s.dir, journalDir)); err != nil {
		return nil, err
	}
	if err := checkLock(s.runLockDir(id)); err != nil {
		return nil, err
	}
	release, err := privateLock(s.runLockDir(id), "another trial with this run id is running")
	if errors.Is(err, fileutil.ErrLockHeld) {
		return nil, fmt.Errorf("run %s is still running. %s", id, busy)
	}
	if err != nil {
		return nil, errors.New("cannot lock the evaluation run. Check the evaluation store permissions and retry")
	}
	return release, nil
}

// RunControls runs the controls of a plan and reports them. It sends no
// request, writes no journal and stores nothing. It returns nil only when every
// control behaves as required.
func RunControls(ctx context.Context, home string, plan Plan, opts RunOptions) error {
	if !hasRepositoryCases(plan.Trial) {
		return errors.New("this plan has no repository cases, so there is no control to run. Omit --controls")
	}
	if err := CheckPlanEligible(home, plan, opts); err != nil {
		return err
	}
	release, err := NewStore(home).lockRun(plan.Trial.ID, "Wait for it to finish, then run the controls")
	if err != nil {
		return err
	}
	defer release()
	total := *plan.Trial.TotalTimeoutSecs
	limited, cancel := context.WithTimeout(ctx, time.Duration(total)*time.Second)
	defer cancel()
	results, err := controlPlan(limited, plan)
	printed := printControls(opts.Out, opts.JSON, results)
	switch {
	case ctx.Err() != nil:
		err = errors.Join(errors.New("the controls were interrupted. Run them again"), withoutContext(err))
	case limited.Err() != nil:
		err = errors.Join(fmt.Errorf("the controls did not end within total_timeout_seconds (%d). Raise it in the trial and plan again", total), withoutContext(err))
	}
	if err = errors.Join(err, printed); err != nil {
		return err
	}
	for _, r := range results {
		if r.Result != controlAsRequired {
			return fmt.Errorf("case %s: control %s did not behave as required (%s). %s", r.Case, r.Control, r.Result, controlHint(r.Result))
		}
	}
	return nil
}

// controlPlan runs the controls of a plan whose lock is held.
func controlPlan(ctx context.Context, plan Plan) ([]controlResult, error) {
	runner, err := connectRuntime(ctx, plan.KeyEnv)
	if err != nil {
		return nil, leftContainers(plan, err)
	}
	// An earlier process may have died and left containers.
	if err := runner.remove(ctx, plan.Checksum); err != nil {
		return nil, leftContainers(plan, err)
	}
	repos, err := checkUnchanged(ctx, runner, plan)
	if err != nil {
		return nil, err
	}
	return runControls(ctx, runner, plan, repos)
}

// withoutContext drops the error of an ended context. The caller says more.
func withoutContext(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

// closeRepositories removes the containers of a plan. No request was sent, so
// there is nothing to store.
func (s Store) closeRepositories(plan Plan) error {
	release, err := s.lockRun(plan.Trial.ID, "Wait for it to finish before closing")
	if err != nil {
		return err
	}
	defer release()
	runner, err := connectRuntime(context.Background(), plan.KeyEnv)
	if err != nil {
		return leftContainers(plan, err)
	}
	if err := runner.remove(context.Background(), plan.Checksum); err != nil {
		return leftContainers(plan, err)
	}
	return nil
}

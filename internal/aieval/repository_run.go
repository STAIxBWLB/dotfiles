package aieval

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

func imageIndex(plan Plan, id string) int {
	return slices.IndexFunc(plan.Images, func(i ResolvedImage) bool { return i.Case == id })
}

func repositorySource(plan Plan, tc TrialCase) string {
	rc := *tc.Repository
	image := plan.Images[imageIndex(plan, tc.ID)]
	rc.Repository = "" // The checkout location does not define a case.
	rc.Image = image.ID
	digest, _ := contentDigest(struct {
		Check, Platform        string
		Case                   RepositoryCase
		Limits                 *Sandbox
		Request, Total, Tokens int64
	}{tc.Check, image.Platform, rc, plan.Trial.Sandbox, *plan.Trial.RequestTimeoutSecs, *plan.Trial.TotalTimeoutSecs, *plan.Trial.MaxOutputTokens})
	return rc.Source + "@" + rc.Base + "#" + strings.TrimPrefix(digest, "sha256:")
}

func (r repository) prompt(ctx context.Context, tc TrialCase) (string, error) {
	rc := tc.Repository
	var b strings.Builder
	b.WriteString(rc.Prompt)
	if len(r.context) > 0 {
		blobs, err := openBlobs(ctx, r.path)
		if err != nil {
			return "", err
		}
		defer blobs.close()
		for _, f := range r.context {
			fmt.Fprintf(&b, "\n\nFile %q (%d bytes):\n", f.path, f.size)
			if err := blobs.copy(&b, f); err != nil {
				return "", err
			}
		}
	}
	fmt.Fprintf(&b, "\n\nEditable files: %q\n", rc.EditPaths)
	if tc.Check == "function" {
		b.WriteString("Return only the full contents of the editable file.")
	} else {
		b.WriteString("Return only a unified diff with a/ and b/ path prefixes.")
	}
	return b.String(), nil
}

// Preserve meaningful whitespace, including a file's final newline.
func repositoryAnswer(reply string) (string, bool) {
	answer := reply
	var fence string
	foundFence := false
	for line := range strings.Lines(reply) {
		text := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(text, fence) && strings.Trim(text, fence[:1]) == "" {
				answer = answer[:len(answer)-len(reply)]
				fence = ""
			}
		} else if strings.HasPrefix(text, "```") || strings.HasPrefix(text, "~~~") {
			if foundFence {
				return "", false
			}
			fence = text[:len(text)-len(strings.TrimLeft(text, text[:1]))]
			answer = reply[len(line):]
			foundFence = true
		}
		reply = reply[len(line):]
	}
	return answer, fence == "" && strings.TrimSpace(answer) != ""
}

// Git strips a leading component. Do not let that conceal an absolute
// path or traversal. Submodule and symlink modes never denote regular files.
var outsidePatch = regexp.MustCompile(`(?m)^((--- |\+\+\+ |diff --git |rename (from|to) |copy (from|to) )([^\n]*[ /])?\.\.(/|$)|(new( file)? mode |index [^ ]+ )(120000|160000)|diff --git /|diff --git [^ ]+ /)`)

func unsafePatch(answer string) bool {
	if outsidePatch.MatchString(answer) {
		return true
	}
	for line := range strings.Lines(answer) {
		if strings.HasPrefix(line, "--- /") || strings.HasPrefix(line, "+++ /") {
			if strings.TrimSpace(line[4:]) != "/dev/null" {
				return true
			}
		}
	}
	return false
}

func (e *executor) runRepository(ctx context.Context, tc TrialCase) (Case, caseEnd) {
	idx := imageIndex(e.plan, tc.ID)
	repo := e.repos[idx]
	out := e.request(ctx, e.firstRequest(tc), false)
	row, end := e.caseResult(tc, tc.Prompt, out.content, out)
	if out.status != "" || out.interrupted || e.saveErr != nil {
		return row, end
	}
	answer, ok := repositoryAnswer(out.content)
	if !ok {
		row.Status, row.FailureType = "fail", "reply-format"
		return row, end
	}
	if row.Private != nil {
		row.Private.Patch = e.redact(answer)
	}
	rc := tc.Repository
	spec := containerSpec{
		sandbox: *e.plan.Trial.Sandbox, image: e.plan.Images[idx].ID, label: e.plan.Checksum,
		timeout: time.Duration(*rc.TimeoutSecs) * time.Second, build: rc.BuildCommand, command: rc.Command, restore: rc.CheckPaths,
		archive: func(ctx context.Context, w io.Writer) error { return repo.writeAnswer(ctx, w, tc.Check, answer) },
	}
	if tc.Check != "function" {
		if unsafePatch(answer) {
			row.Status, row.FailureType = "fail", string(outcomeOutside)
			return row, end
		}
		spec.edits = rc.EditPaths
	}
	result, err := e.runner.run(ctx, spec)
	if err != nil {
		e.cleanupErr = leftContainers(e.plan, err)
		end.stop = true
	}
	switch result.outcome {
	case outcomePassed:
		row.Status = "pass"
	case outcomeRestore:
		row.Status, row.FailureType = "fail", string(outcomeBuild)
	case outcomePatch, outcomeOutside, outcomeBuild, outcomeFailed, outcomeMemory, outcomeTimeout, outcomeOutput:
		row.Status, row.FailureType = "fail", string(result.outcome)
	case outcomeInterrupt, outcomeTotal, "":
		return missingCase(tc), caseEnd{interrupted: true, stop: true}
	default:
		row.Status, row.FailureType = "error", "sandbox"
	}
	return row, end
}

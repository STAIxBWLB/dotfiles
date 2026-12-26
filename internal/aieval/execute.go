package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// executeCase runs one trial case. The second return value reports a
// served-identity stop: the trial must not send further requests.
func (e *executor) executeCase(ctx context.Context, tc TrialCase) (Case, caseEnd) {
	if e.plan.Trial.CacheState == "warm" {
		// One warm-up with the same text as the measured request. Its
		// reply is judged for served identity only and never stored.
		warm := e.warmUp(ctx, tc)
		if e.saveErr != nil {
			return missingCase(tc), caseEnd{}
		}
		if warm != nil {
			return e.warmUpFailure(tc, warm)
		}
	}
	if tc.Kind == "repository" {
		return e.runRepository(ctx, tc)
	}
	if tc.Kind == "load" {
		return e.executeLoad(ctx, tc)
	}
	switch tc.Check {
	case "text":
		return e.runTextLike(ctx, tc, false)
	case "stream":
		return e.runTextLike(ctx, tc, true)
	case "structured":
		return e.runStructured(ctx, tc)
	case "tool":
		return e.runTool(ctx, tc)
	case "retrieval":
		return e.runRetrieval(ctx, tc)
	}
	return Case{ID: tc.ID, Kind: "service", Category: tc.Category, Status: "error", FailureType: "invalid-reply"}, caseEnd{}
}

func (e *executor) coldPrefix(caseID string, round int) string {
	if e.plan.Trial.CacheState == "warm" {
		return "warm-" + caseID
	}
	return fmt.Sprintf("cold-%s-%s-%d", e.plan.RandomToken, caseID, round)
}

func (e *executor) baseRequest(tc TrialCase, stream bool) chatRequest {
	return e.roundRequest(tc, 0, stream)
}

// roundRequest builds the request for one round of a case: round 0 is
// the first prompt, round 1 the tool follow-up. A cold trial gives
// every round its own first line, so no two requests share a prefix.
func (e *executor) roundRequest(tc TrialCase, round int, stream bool) chatRequest {
	return chatRequest{
		Model:           e.plan.Trial.Model,
		Messages:        []chatMessage{{Role: "user", Content: e.coldPrefix(tc.ID, round) + "\n" + tc.Prompt}},
		Stream:          stream,
		Seed:            e.plan.Trial.Seed,
		MaxTokens:       e.plan.Trial.MaxOutputTokens,
		ReasoningEffort: e.plan.Trial.ReasoningEffort,
	}
}

// firstRequest builds the measured request that the warm-up repeats,
// so a warm-up carries the same text as the request it warms for.
// The tool warm-up is only the first request: the follow-up depends
// on the first reply, which the warm-up discards.
func (e *executor) firstRequest(tc TrialCase) chatRequest {
	switch tc.Check {
	case "stream", "load":
		return e.roundRequest(tc, 0, true)
	case "tool":
		req := e.roundRequest(tc, 0, false)
		req.Tools = []toolSpec{{
			Type:     "function",
			Function: toolFunction{Name: tc.Tool.Name, Description: tc.Tool.Description, Parameters: canonicalRaw(tc.Tool.Parameters)},
		}}
		req.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": tc.Tool.Name}}
		return req
	case "retrieval":
		prompt := retrievalPrompt(tc)
		return chatRequest{
			Model:           e.plan.Trial.Model,
			Messages:        []chatMessage{{Role: "user", Content: e.coldPrefix(tc.ID, 0) + "\n" + prompt}},
			Seed:            e.plan.Trial.Seed,
			MaxTokens:       e.plan.Trial.MaxOutputTokens,
			ReasoningEffort: e.plan.Trial.ReasoningEffort,
		}
	}
	return e.roundRequest(tc, 0, false)
}

func (e *executor) runTextLike(ctx context.Context, tc TrialCase, stream bool) (Case, caseEnd) {
	out := e.request(ctx, e.baseRequest(tc, stream), stream)
	if out.status != "" || out.interrupted {
		return e.caseResult(tc, tc.Prompt, "", out)
	}
	if containsAll(out.content, tc.ExpectContains) {
		out.status = "pass"
	} else {
		out.status = "fail"
	}
	return e.caseResult(tc, tc.Prompt, out.content, out)
}

func (e *executor) runStructured(ctx context.Context, tc TrialCase) (Case, caseEnd) {
	out := e.request(ctx, e.baseRequest(tc, false), false)
	if out.status != "" || out.interrupted {
		return e.caseResult(tc, tc.Prompt, "", out)
	}
	trimmed := strings.TrimSpace(out.content)
	if !json.Valid([]byte(trimmed)) {
		out.status, out.failureType = "fail", "invalid-reply"
	} else if jsonEqual(json.RawMessage(trimmed), tc.ExpectJSON) {
		out.status = "pass"
	} else {
		out.status = "fail"
	}
	return e.caseResult(tc, tc.Prompt, out.content, out)
}

func (e *executor) runTool(ctx context.Context, tc TrialCase) (Case, caseEnd) {
	first := e.request(ctx, e.firstRequest(tc), false)
	if first.status != "" || first.interrupted {
		return e.caseResult(tc, tc.Prompt, "", first)
	}
	if len(first.toolCalls) != 1 || first.toolCalls[0].Function.Name != tc.Tool.Name ||
		!jsonEqual(json.RawMessage(first.toolCalls[0].Function.Arguments), tc.ExpectArgs) {
		first.status = "fail"
		return e.caseResult(tc, tc.Prompt, "", first)
	}
	call := first.toolCalls[0]
	if call.ID == "" {
		// The follow-up needs the ID. One that holds the key was refused with
		// the reply.
		first.status, first.failureType = "error", "invalid-reply"
		return e.caseResult(tc, tc.Prompt, "", first)
	}
	if e.saveErr != nil {
		// The run ends with this error, so a second request would be wasted.
		return e.caseResult(tc, tc.Prompt, "", first)
	}
	// Second request: dot plays the tool host and reports the result.
	// The ID is the only part taken from the reply; the call itself is the
	// one the trial expects, which the reply was just found equal to.
	call.Type = "function"
	call.Function = functionCall{Name: tc.Tool.Name, Arguments: string(canonicalRaw(tc.ExpectArgs))}
	follow := chatRequest{
		Model: e.plan.Trial.Model,
		Messages: []chatMessage{
			{Role: "user", Content: e.coldPrefix(tc.ID, 1) + "\n" + tc.Prompt},
			{Role: "assistant", ToolCalls: []toolCallOut{call}},
			{Role: "tool", ToolCallID: call.ID, Name: tc.Tool.Name, Content: tc.ToolResult},
		},
		Seed:            e.plan.Trial.Seed,
		MaxTokens:       e.plan.Trial.MaxOutputTokens,
		ReasoningEffort: e.plan.Trial.ReasoningEffort,
	}
	second := e.request(ctx, follow, false)
	if second.status != "" || second.interrupted {
		return e.caseResult(tc, tc.Prompt, "", first, second)
	}
	if containsAll(second.content, tc.ExpectContains) {
		first.status, second.status = "pass", "pass"
	} else {
		first.status, second.status = "fail", "fail"
	}
	return e.caseResult(tc, tc.Prompt, second.content, first, second)
}

// canonicalRaw gives the form the plan checksum covers, so one checksum stands
// for one request body.
func canonicalRaw(raw json.RawMessage) json.RawMessage {
	data, err := CanonicalJSON(raw, false)
	if err != nil {
		return raw
	}
	return data
}

var fillerWords = []string{
	"alpha", "bravo", "cedar", "delta", "ember", "fable", "grove", "harbor", "iris", "juniper",
	"kelp", "lumen", "maple", "nova", "onyx", "pilot", "quartz", "river", "solar", "tundra",
	"urban", "velvet", "willow", "xenon", "yonder", "zephyr", "amber", "breeze", "copper", "drift",
	"echo", "flint", "grain", "hollow", "ivory", "jasper", "karma", "lagoon", "meadow", "north",
	"ocean", "prairie", "quartet", "ridge", "sable", "timber", "umber", "vapor", "walnut", "xenial",
	"yield", "zenith", "anchor", "birch", "cliff", "dune", "elm", "fern", "glacier", "haven",
}

// retrievalPrompt builds a deterministic filler prompt with the needle
// placed at depth_percent of the filler words.
func retrievalPrompt(tc TrialCase) string {
	total := int(*tc.FillerWords)
	pos := int(float64(total) * float64(*tc.DepthPercent) / 100.0)
	if pos > total {
		pos = total
	}
	var b bytes.Buffer
	for i := 0; i < total; i++ {
		if i == pos {
			b.WriteString(tc.Needle + " ")
		}
		b.WriteString(fillerWords[i%len(fillerWords)] + " ")
	}
	if pos == total {
		b.WriteString(tc.Needle + " ")
	}
	return strings.TrimSpace(b.String()) + "\n" + tc.Question
}

func (e *executor) runRetrieval(ctx context.Context, tc TrialCase) (Case, caseEnd) {
	prompt := retrievalPrompt(tc)
	out := e.request(ctx, e.firstRequest(tc), false)
	if out.status != "" || out.interrupted {
		return e.caseResult(tc, prompt, "", out)
	}
	if containsAll(out.content, tc.ExpectContains) {
		out.status = "pass"
	} else {
		out.status = "fail"
	}
	return e.caseResult(tc, prompt, out.content, out)
}

// runSummary counts the results of a run that was just stored.
func (s Store) runSummary(id string, cachedCases map[string]bool) (RunSummary, error) {
	runs, err := s.Show(id, false)
	if err == nil && len(runs) == 0 {
		err = errors.New("the store does not list it")
	}
	if err != nil {
		return RunSummary{}, withCause(fmt.Sprintf("run %s is stored, but its summary cannot be read: %s. Do not send the plan again. Fix the cause and run dot ai eval show %s", id, reasonOf(err), id), err)
	}
	r := runs[0].Run
	counts := map[string]int{}
	var cached []string
	for _, c := range r.Cases {
		counts[c.Status]++
		if cachedCases[c.ID] && c.Status != "missing" {
			cached = append(cached, c.ID)
		}
	}
	return RunSummary{ID: r.ID, Counts: counts, Cases: len(r.Cases), Cached: cached, CacheState: r.CacheState}, nil
}

type RunSummary struct {
	Controls   []controlResult
	ID         string
	Counts     map[string]int
	Cases      int
	Cached     []string
	CacheState string
}

func printRunSummary(w io.Writer, asJSON bool, s RunSummary) error {
	if asJSON {
		type countsJSON struct {
			Controls    []controlResult `json:"controls,omitempty"`
			Schema      string          `json:"schema"`
			ID          string          `json:"id"`
			Counts      map[string]int  `json:"counts"`
			Cases       int             `json:"cases"`
			CachedCases []string        `json:"cached_cases,omitempty"`
		}
		cached := s.Cached
		if s.CacheState == "warm" {
			// Cached tokens are expected in a warm trial, so the
			// contamination list is a cold-run report only.
			cached = nil
		}
		return json.NewEncoder(w).Encode(countsJSON{Controls: s.Controls, Schema: "dot.ai.eval.run/v1", ID: s.ID, Counts: s.Counts, Cases: s.Cases, CachedCases: cached})
	}
	if len(s.Controls) > 0 {
		if err := printControls(w, false, s.Controls); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(w, "A repository pass means the check passed."); err != nil {
			return err
		}
	}
	parts := []string{}
	for _, status := range []string{"pass", "fail", "error", "missing", "skipped"} {
		if n := s.Counts[status]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", status, n))
		}
	}
	if _, err := fmt.Fprintf(w, "run %s: %s (%d cases)\n", s.ID, strings.Join(parts, ", "), s.Cases); err != nil {
		return err
	}
	if len(s.Cached) > 0 && s.CacheState != "warm" {
		// In a warm trial cached tokens are the point; only a cold
		// run's are a contamination report.
		_, err := fmt.Fprintf(w, "cached tokens reported by cold cases: %s\n", strings.Join(s.Cached, ", "))
		return err
	}
	return nil
}

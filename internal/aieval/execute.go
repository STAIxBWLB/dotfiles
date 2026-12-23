package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// executeCase runs one trial case. The second return value reports a
// served-identity stop: the trial must not send further requests.
func (e *executor) executeCase(ctx context.Context, tc TrialCase) (Case, bool) {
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
	return Case{ID: tc.ID, Kind: "service", Category: tc.Category, Status: "error", FailureType: "invalid-reply"}, false
}

func (e *executor) coldPrefix(caseID string, round int) string {
	return fmt.Sprintf("cold-%s-%s-%d", e.plan.RandomToken, caseID, round)
}

func (e *executor) baseRequest(tc TrialCase, stream bool) chatRequest {
	return chatRequest{
		Model:           e.plan.Trial.Model,
		Messages:        []chatMessage{{Role: "user", Content: e.coldPrefix(tc.ID, 0) + "\n" + tc.Prompt}},
		Stream:          stream,
		Seed:            e.plan.Trial.Seed,
		MaxTokens:       e.plan.Trial.MaxOutputTokens,
		ReasoningEffort: e.plan.Trial.ReasoningEffort,
	}
}

// checkIdentity judges every model name a reply reported, also when the reply
// failed in another way: a reply from another model must end the trial. On a
// gateway route the X-Omniroute-Model header counts too.
func (e *executor) checkIdentity(out *replyOutcome) {
	for _, name := range append([]string{out.gatewayModel}, out.models...) {
		if name != "" && !slices.Contains(e.plan.Trial.AcceptServed, name) {
			out.status, out.failureType, out.stop = "error", "served-not-accepted", true
			return
		}
	}
	if out.status == "error" {
		return
	}
	if len(out.models) == 0 && out.gatewayModel == "" {
		out.status, out.failureType, out.stop = "error", "served-unknown", true
		return
	}
	e.servedModels = append(e.servedModels, out.models...)
}

func (e *executor) runTextLike(ctx context.Context, tc TrialCase, stream bool) (Case, bool) {
	out, err := e.request(ctx, e.baseRequest(tc, stream), stream)
	if err != nil {
		return Case{ID: tc.ID, Kind: "service", Category: tc.Category, Status: "error", FailureType: "connection"}, false
	}
	if out.status == "error" {
		return e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{out}), out.stop
	}
	if containsAll(out.content, tc.ExpectContains) {
		out.status = "pass"
	} else {
		out.status = "fail"
	}
	c := e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{out})
	if e.keepPrivate {
		c.Private = &Private{Prompt: e.redact(tc.Prompt), Output: e.redact(out.content)}
	}
	return c, false
}

func (e *executor) runStructured(ctx context.Context, tc TrialCase) (Case, bool) {
	out, err := e.request(ctx, e.baseRequest(tc, false), false)
	if err != nil {
		return Case{ID: tc.ID, Kind: "service", Category: tc.Category, Status: "error", FailureType: "connection"}, false
	}
	if out.status == "error" {
		return e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{out}), out.stop
	}
	trimmed := strings.TrimSpace(out.content)
	if !json.Valid([]byte(trimmed)) {
		out.status, out.failureType = "fail", "invalid-reply"
	} else if jsonEqual(json.RawMessage(trimmed), tc.ExpectJSON) {
		out.status = "pass"
	} else {
		out.status = "fail"
	}
	c := e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{out})
	if e.keepPrivate {
		c.Private = &Private{Prompt: e.redact(tc.Prompt), Output: e.redact(out.content)}
	}
	return c, false
}

func (e *executor) runTool(ctx context.Context, tc TrialCase) (Case, bool) {
	req := e.baseRequest(tc, false)
	req.Tools = []toolSpec{{
		Type:     "function",
		Function: toolFunction{Name: tc.Tool.Name, Description: tc.Tool.Description, Parameters: canonicalRaw(tc.Tool.Parameters)},
	}}
	req.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": tc.Tool.Name}}
	first, err := e.request(ctx, req, false)
	if err != nil {
		return Case{ID: tc.ID, Kind: "service", Category: tc.Category, Status: "error", FailureType: "connection"}, false
	}
	if first.status == "error" {
		return e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{first}), first.stop
	}
	if len(first.toolCalls) != 1 || first.toolCalls[0].Function.Name != tc.Tool.Name ||
		!jsonEqual(json.RawMessage(first.toolCalls[0].Function.Arguments), tc.ExpectArgs) {
		first.status = "fail"
		return e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{first}), false
	}
	call := first.toolCalls[0]
	if call.ID == "" || e.key != "" && strings.Contains(call.ID, e.key) {
		// The follow-up needs the ID, and an echoed key must not go into a
		// request body.
		first.status, first.failureType = "error", "invalid-reply"
		return e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{first}), false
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
	second, err := e.request(ctx, follow, false)
	if err != nil {
		return Case{ID: tc.ID, Kind: "service", Category: tc.Category, Status: "error", FailureType: "connection"}, false
	}
	if second.status == "error" {
		return e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{first, second}), second.stop
	}
	if containsAll(second.content, tc.ExpectContains) {
		first.status, second.status = "pass", "pass"
	} else {
		first.status, second.status = "fail", "fail"
	}
	c := e.caseResult(tc, []string{tc.Prompt}, []replyOutcome{first, second})
	if e.keepPrivate {
		c.Private = &Private{Prompt: e.redact(tc.Prompt), Output: e.redact(second.content)}
	}
	return c, false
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

func (e *executor) runRetrieval(ctx context.Context, tc TrialCase) (Case, bool) {
	prompt := retrievalPrompt(tc)
	req := chatRequest{
		Model:           e.plan.Trial.Model,
		Messages:        []chatMessage{{Role: "user", Content: e.coldPrefix(tc.ID, 0) + "\n" + prompt}},
		Seed:            e.plan.Trial.Seed,
		MaxTokens:       e.plan.Trial.MaxOutputTokens,
		ReasoningEffort: e.plan.Trial.ReasoningEffort,
	}
	out, err := e.request(ctx, req, false)
	if err != nil {
		return Case{ID: tc.ID, Kind: "service", Category: tc.Category, Status: "error", FailureType: "connection"}, false
	}
	if out.status == "error" {
		return e.caseResult(tc, []string{prompt}, []replyOutcome{out}), out.stop
	}
	if containsAll(out.content, tc.ExpectContains) {
		out.status = "pass"
	} else {
		out.status = "fail"
	}
	c := e.caseResult(tc, []string{prompt}, []replyOutcome{out})
	if e.keepPrivate {
		c.Private = &Private{Prompt: e.redact(prompt), Output: e.redact(out.content)}
	}
	return c, false
}

// runSummary prints a one-line outcome for a stored run after a run.
func (s Store) runSummary(id string, cachedCases map[string]bool) (RunSummary, error) {
	runs, err := s.Show(id, false)
	if err != nil || len(runs) == 0 {
		return RunSummary{}, errors.New("cannot read the stored run summary")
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
	return RunSummary{ID: r.ID, Counts: counts, Cases: len(r.Cases), Cached: cached}, nil
}

type RunSummary struct {
	ID     string
	Counts map[string]int
	Cases  int
	Cached []string
}

func printRunSummary(w io.Writer, asJSON bool, s RunSummary) error {
	if asJSON {
		type countsJSON struct {
			Schema      string         `json:"schema"`
			ID          string         `json:"id"`
			Counts      map[string]int `json:"counts"`
			Cases       int            `json:"cases"`
			CachedCases []string       `json:"cached_cases,omitempty"`
		}
		return json.NewEncoder(w).Encode(countsJSON{Schema: "dot.ai.eval.run/v1", ID: s.ID, Counts: s.Counts, Cases: s.Cases, CachedCases: s.Cached})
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
	if len(s.Cached) > 0 {
		_, err := fmt.Fprintf(w, "cached tokens reported by cold cases: %s\n", strings.Join(s.Cached, ", "))
		return err
	}
	return nil
}

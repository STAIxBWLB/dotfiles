package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mock records requests and answers from a script. respond returns
// status, headers and body for the nth request (1-based).
type mock struct {
	mu       sync.Mutex
	requests []recordedRequest
	respond  func(n int, req recordedRequest) (int, http.Header, string)
}

type recordedRequest struct {
	Method      string
	Path        string
	Auth        string
	Body        []byte
	FirstLine   string
	HasTools    bool
	ToolMessage bool
}

func (m *mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recordedRequest{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body}
	var parsed struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tools []any `json:"tools"`
	}
	_ = json.Unmarshal(body, &parsed)
	if len(parsed.Messages) > 0 {
		rec.FirstLine = strings.SplitN(parsed.Messages[0].Content, "\n", 2)[0]
	}
	rec.HasTools = len(parsed.Tools) > 0
	for _, msg := range parsed.Messages {
		if msg.Role == "tool" {
			rec.ToolMessage = true
		}
	}
	m.mu.Lock()
	m.requests = append(m.requests, rec)
	n := len(m.requests)
	m.mu.Unlock()
	status, headers, out := m.respond(n, rec)
	for k, vs := range headers {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if status == http.StatusFound {
		w.Header().Set("Location", "/elsewhere")
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, out)
}

func (m *mock) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func chatReplyJSON(model, content, finish string, promptTokens, completionTokens int64) string {
	reply := map[string]any{
		"model": model,
		"choices": []any{map[string]any{
			"finish_reason": finish,
			"message":       map[string]any{"role": "assistant", "content": content},
		}},
	}
	if promptTokens >= 0 {
		reply["usage"] = map[string]any{"prompt_tokens": promptTokens, "completion_tokens": completionTokens}
	}
	data, _ := json.Marshal(reply)
	return string(data)
}

func toolCallReplyJSON(model, name, args string) string {
	reply := map[string]any{
		"model": model,
		"choices": []any{map[string]any{
			"finish_reason": "tool_calls",
			"message": map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id": "call-1", "type": "function",
					"function": map[string]any{"name": name, "arguments": args},
				}},
			},
		}},
	}
	data, _ := json.Marshal(reply)
	return string(data)
}

func streamReply(chunks ...string) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString("data: " + c + "\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// trialFor builds a trial JSON against the given base URL with the given
// cases, decoded and planned. id is unique per test.
func trialFor(t *testing.T, baseURL, id, casesJSON string, extra string) Trial {
	t.Helper()
	data := `{
  "schema": "dot.ai.eval.trial/v1",
  "id": "` + id + `",
  "cache_state": "cold",
  "endpoint": {"url": "` + baseURL + `/v1"` + extra + `},
  "model": "served-model",
  "accept_served": ["served-model"],
  "max_output_tokens": 64,
  "request_timeout_seconds": 5,
  "total_timeout_seconds": 30,
  "cases": [` + casesJSON + `]
}`
	return mustTrial(t, data)
}

func planFor(t *testing.T, trial Trial) Plan {
	t.Helper()
	plan, err := NewPlan(resolvedDirect(t, trial), "dev")
	if err != nil {
		t.Fatalf("NewPlan: %v", err)
	}
	return plan
}

func runPlan(t *testing.T, home string, plan Plan, opts RunOptions) error {
	t.Helper()
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	return RunPlan(context.Background(), home, plan, opts)
}

func storedCase(t *testing.T, home, id, caseID string) Case {
	t.Helper()
	runs, err := NewStore(home).Show(id, false)
	if err != nil || len(runs) != 1 {
		t.Fatalf("Show(%s): %v runs=%d", id, err, len(runs))
	}
	for _, c := range runs[0].Cases {
		if c.ID == caseID {
			return c
		}
	}
	t.Fatalf("case %s absent from stored run %+v", caseID, runs[0].Cases)
	return Case{}
}

func loadTrial(t *testing.T, baseURL, id string, cache string, casesJSON string) Trial {
	t.Helper()
	data := `{
  "schema": "dot.ai.eval.trial/v1",
  "id": "` + id + `",
  "cache_state": "` + cache + `",
  "endpoint": {"url": "` + baseURL + `/v1"},
  "model": "served-model",
  "accept_served": ["served-model"],
  "max_output_tokens": 64,
  "request_timeout_seconds": 5,
  "total_timeout_seconds": 30,
  "cases": [` + casesJSON + `]
}`
	return mustTrial(t, data)
}

func TestRunLoadBoundedPass(t *testing.T) {
	home := t.TempDir()
	var mu sync.Mutex
	active, peak := 0, 0
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		mu.Lock()
		active++
		if active > peak {
			peak = active
		}
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		return 200, nil, streamReply(
			`{"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`,
			`{"model":"served-model","choices":[{"delta":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":6,"concurrency":2}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-load", "cold", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	c := storedCase(t, home, "run-load", "l1")
	if c.Status != "pass" || c.Kind != "load" || c.Requests == nil || *c.Requests != 6 || c.FailedRequests == nil || *c.FailedRequests != 0 ||
		c.Concurrency == nil || *c.Concurrency != 2 || c.FirstOutputSeconds == nil || c.LatencySeconds == nil || c.OutputTokensPerSecond == nil {
		t.Fatalf("l1 = %+v", c)
	}
	if peak > 2 {
		t.Fatalf("server saw %d concurrent requests, concurrency 2", peak)
	}
	if m.count() != 6 {
		t.Fatalf("server saw %d requests, want 6", m.count())
	}
}

func TestRunLoadPartialFailure(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 2 {
			return 503, nil, `{"model":"served-model","error":"busy"}`
		}
		return 200, nil, streamReply(
			`{"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`,
			`{"model":"served-model","choices":[{"delta":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		)
	}})
	defer srv.Close()
	cases := `{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":3,"concurrency":3}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-load-partial", "cold", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	c := storedCase(t, home, "run-load-partial", "l1")
	if c.Status != "fail" || c.FailedRequests == nil || *c.FailedRequests != 1 || c.LatencySeconds == nil {
		t.Fatalf("l1 = %+v", c)
	}
}

func TestRunLoadColdPrefixesUnique(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, streamReply(
			`{"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`,
			`{"model":"served-model","choices":[{"delta":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":4,"concurrency":2}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-load-cold", "cold", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	seen := map[string]bool{}
	for _, req := range m.requests {
		if seen[req.FirstLine] {
			t.Fatalf("two cold load requests share first line %q", req.FirstLine)
		}
		seen[req.FirstLine] = true
	}
	if len(seen) != 4 {
		t.Fatalf("want 4 distinct first lines, got %v", seen)
	}
}

func TestRunLoadIdentityStopHalts(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 200, nil, streamReply(`{"model":"other-model","choices":[{"delta":{"content":"hi"}}]}`)
		}
		return 200, nil, streamReply(
			`{"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`,
			`{"model":"served-model","choices":[{"delta":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":4,"concurrency":1}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-load-stop", "cold", cases)), RunOptions{}); err != nil {
		t.Fatalf("the last case has an identity error result, no case is missing: %v", err)
	}
	if m.count() != 1 {
		t.Fatalf("server saw %d requests, want 1: the stop must halt the case", m.count())
	}
	c := storedCase(t, home, "run-load-stop", "l1")
	if c.Status != "error" || c.FailureType != "served-not-accepted" {
		t.Fatalf("l1 = %+v", c)
	}
}

func TestRunLoadServedUnknown(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, streamReply(
			`{"choices":[{"delta":{"content":"hi"}}]}`,
			`{"choices":[{"delta":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		)
	}})
	defer srv.Close()
	cases := `{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":2,"concurrency":1}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-load-unknown", "cold", cases)), RunOptions{}); err != nil {
		t.Fatalf("the last case has an identity error result, no case is missing: %v", err)
	}
	c := storedCase(t, home, "run-load-unknown", "l1")
	if c.Status != "error" || c.FailureType != "served-unknown" {
		t.Fatalf("l1 = %+v", c)
	}
}

func TestRunLoadInterruptKeepsStop(t *testing.T) {
	home := t.TempDir()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if n.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"model\":\"other-model\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	trial := loadTrial(t, srv.URL, "run-load-interrupt", "cold",
		`{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":2,"concurrency":2}`)
	trial.TotalTimeoutSecs = ptrInt64(1)
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err == nil {
		t.Fatal("interrupted load must fail the run")
	}
	c := storedCase(t, home, "run-load-interrupt", "l1")
	if c.Status != "error" || c.FailureType != "served-not-accepted" {
		t.Fatalf("interrupt must not hide the identity stop: l1 = %+v", c)
	}
}

func TestRunLoadInterruptedMissing(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer srv.Close()
	trial := loadTrial(t, srv.URL, "run-load-interrupted", "cold",
		`{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":2,"concurrency":2}`)
	trial.TotalTimeoutSecs = ptrInt64(1)
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err == nil {
		t.Fatal("interrupted load must fail the run")
	}
	if c := storedCase(t, home, "run-load-interrupted", "l1"); c.Status != "missing" || c.Kind != "load" {
		t.Fatalf("l1 = %+v", c)
	}
}

func TestRunLoadMissingTotalsKind(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, streamReply(
			`{"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`,
			`{"model":"served-model","choices":[{"delta":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		)
	}})
	defer srv.Close()
	cases := `{"id":"l1","kind":"load","check":"load","category":"load","prompt":"p","requests":2,"concurrency":2}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-load-totals", "cold", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	runs, err := NewStore(home).Show("run-load-totals", false)
	if err != nil || len(runs) != 1 {
		t.Fatalf("Show: %v runs=%d", err, len(runs))
	}
	if len(runs[0].Totals) != 1 || runs[0].Totals[0].Kind != "load" || *runs[0].Totals[0].Cases != 1 {
		t.Fatalf("totals = %+v", runs[0].Totals)
	}
}

func TestRunWarmupMatchesMeasuredRequest(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("served-model", "the needle is here", "stop", -1, -1)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"r1","kind":"service","check":"retrieval","category":"retrieval","question":"what is the needle?","needle":"NEEDLE-1","filler_words":20,"depth_percent":50,"expect_contains":["needle"]}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-warm-retr", "warm", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if m.count() != 2 {
		t.Fatalf("server saw %d requests, want 2", m.count())
	}
	var warm, measured struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	_ = json.Unmarshal(m.requests[0].Body, &warm)
	_ = json.Unmarshal(m.requests[1].Body, &measured)
	if warm.Messages[0].Content != measured.Messages[0].Content {
		t.Fatalf("warm-up text differs from measured:\nwarm: %q\nmeasured: %q", warm.Messages[0].Content, measured.Messages[0].Content)
	}
	if !strings.Contains(warm.Messages[0].Content, "NEEDLE-1") {
		t.Fatalf("warm-up sent an empty retrieval prompt: %q", warm.Messages[0].Content)
	}
}

func TestRunWarmupToolBodyMatches(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n <= 2 {
			return 200, nil, toolCallReplyJSON("served-model", "lookup", `{"q":"x"}`)
		}
		return 200, nil, chatReplyJSON("served-model", "the answer is 42", "stop", 4, 2)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"t1","kind": "service", "check": "tool", "category":"tool","prompt":"p",` +
		`"tool":{"name":"lookup","description":"d","parameters":{"type":"object","properties":{"q":{"type":"string"}}}},` +
		`"expect_arguments":{"q":"x"},"tool_result":"42","expect_contains":["42"]}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-warm-tool", "warm", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if m.count() != 3 {
		t.Fatalf("server saw %d requests, want 3 (warm-up, first, follow-up)", m.count())
	}
	if !m.requests[0].HasTools || !m.requests[1].HasTools {
		t.Fatalf("warm-up must carry the tool spec: %+v", m.requests)
	}
	if string(m.requests[0].Body) != string(m.requests[1].Body) {
		t.Fatalf("warm-up body differs from the first request")
	}
}

func TestRunWarmupInterruptedMissing(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer srv.Close()
	trial := loadTrial(t, srv.URL, "run-warm-interrupt", "warm",
		`{"id":"w1","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["hello"]}`)
	trial.TotalTimeoutSecs = ptrInt64(1)
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err == nil {
		t.Fatal("interrupted warm-up must fail the run")
	}
	if c := storedCase(t, home, "run-warm-interrupt", "w1"); c.Status != "missing" {
		t.Fatalf("w1 = %+v", c)
	}
}

func TestRunWarmService(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("served-model", "hello there", "stop", 10, 3)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"w1","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["hello"]}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-warm", "warm", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	c := storedCase(t, home, "run-warm", "w1")
	if c.Status != "pass" || c.Requests == nil || *c.Requests != 1 {
		t.Fatalf("warm-up must not enter the row: %+v", c)
	}
	if m.count() != 2 {
		t.Fatalf("server saw %d requests, want 2 (warm-up plus measured)", m.count())
	}
}

func TestRunWarmFailureStopsCase(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 503, nil, `{"model":"served-model","error":"busy"}`
		}
		return 200, nil, chatReplyJSON("served-model", "hello there", "stop", 10, 3)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"w1","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["hello"]}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-warm-fail", "warm", cases)), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	c := storedCase(t, home, "run-warm-fail", "w1")
	if c.Status != "error" || c.FailureType != "http-503" {
		t.Fatalf("w1 = %+v", c)
	}
	if m.count() != 1 {
		t.Fatalf("measured request must not be sent: %d requests", m.count())
	}
}

func TestRunWarmIdentityStop(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("other-model", "hello", "stop", 10, 3)
	}})
	defer srv.Close()
	cases := `{"id":"w1","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["hello"]},` +
		`{"id":"w2","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["hello"]}`
	if err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "run-warm-stop", "warm", cases)), RunOptions{}); err == nil {
		t.Fatal("identity stop must fail the run")
	}
	c := storedCase(t, home, "run-warm-stop", "w1")
	if c.Status != "error" || c.FailureType != "served-not-accepted" {
		t.Fatalf("w1 = %+v", c)
	}
	if c := storedCase(t, home, "run-warm-stop", "w2"); c.Status != "missing" {
		t.Fatalf("w2 = %+v", c)
	}
}

func TestRunTextPassAndFail(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 200, nil, chatReplyJSON("served-model", "hello there", "stop", 10, 3)
		}
		return 200, nil, chatReplyJSON("served-model", "unrelated", "stop", 10, 3)
	}})
	defer srv.Close()
	cases := `{"id":"c1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["hello"]},` +
		`{"id":"c2","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["hello"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-text", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-text", "c1"); c.Status != "pass" || c.InputTokens == nil || *c.InputTokens != 10 {
		t.Fatalf("c1 = %+v", c)
	}
	if c := storedCase(t, home, "run-text", "c2"); c.Status != "fail" {
		t.Fatalf("c2 = %+v", c)
	}
	runs, _ := NewStore(home).Show("run-text", false)
	if runs[0].Config.ServedModel != "served-model" {
		t.Fatalf("served_model = %q", runs[0].Config.ServedModel)
	}
}

func TestRunStreamPassAndFirstOutput(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, streamReply(
			`{"model":"served-model","choices":[{"delta":{"role":"assistant"}}]}`,
			`{"model":"served-model","choices":[{"delta":{"content":"hello "}}]}`,
			`{"model":"served-model","choices":[{"delta":{"content":"world"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		)
	}})
	defer srv.Close()
	cases := `{"id":"s1","kind": "service", "check": "stream", "category":"stream","prompt":"p","expect_contains":["hello world"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-stream", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	c := storedCase(t, home, "run-stream", "s1")
	if c.Status != "pass" || c.FinishReason != "stop" || c.FirstOutputSeconds == nil {
		t.Fatalf("s1 = %+v", c)
	}
}

func TestRunStructuredPassAndInvalid(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 200, nil, chatReplyJSON("served-model", `{"b":2,"a":1}`, "stop", -1, -1)
		}
		return 200, nil, chatReplyJSON("served-model", "not json", "stop", -1, -1)
	}})
	defer srv.Close()
	cases := `{"id":"j1","kind": "service", "check": "structured", "category":"structured","prompt":"p","expect_json":{"a":1,"b":2}},` +
		`{"id":"j2","kind": "service", "check": "structured", "category":"structured","prompt":"p","expect_json":{"a":1}}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-json", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-json", "j1"); c.Status != "pass" || c.InputTokens != nil {
		t.Fatalf("j1 = %+v (usage unreported must stay missing)", c)
	}
	if c := storedCase(t, home, "run-json", "j2"); c.Status != "fail" || c.FailureType != "invalid-reply" {
		t.Fatalf("j2 = %+v", c)
	}
}

func TestRunToolTwoRequests(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 200, nil, toolCallReplyJSON("served-model", "lookup", `{"q":"x"}`)
		}
		return 200, nil, chatReplyJSON("served-model", "the answer is 42", "stop", 4, 2)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"t1","kind": "service", "check": "tool", "category":"tool","prompt":"p",` +
		`"tool":{"name":"lookup","description":"d","parameters":{"type":"object","properties":{"q":{"type":"string"}}}},` +
		`"expect_arguments":{"q":"x"},"tool_result":"42","expect_contains":["42"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-tool", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	c := storedCase(t, home, "run-tool", "t1")
	if c.Status != "pass" || c.Requests == nil || *c.Requests != 2 {
		t.Fatalf("t1 = %+v", c)
	}
	if len(m.requests) != 2 || !m.requests[0].HasTools || !m.requests[1].ToolMessage {
		t.Fatalf("requests = %+v", m.requests)
	}
	// Wrong arguments fail the case after one request.
	m2 := &mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, toolCallReplyJSON("served-model", "lookup", `{"q":"wrong"}`)
	}}
	srv2 := httptest.NewServer(m2)
	defer srv2.Close()
	if err := runPlan(t, home, planFor(t, trialFor(t, srv2.URL, "run-tool-bad", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan bad args: %v", err)
	}
	if c := storedCase(t, home, "run-tool-bad", "t1"); c.Status != "fail" || m2.count() != 1 {
		t.Fatalf("bad-args t1 = %+v count=%d", c, m2.count())
	}
}

func TestRunRetrievalDeterministicNeedle(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("served-model", "the needle is here", "stop", -1, -1)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"r1","kind": "service", "check": "retrieval", "category":"retrieval","question":"what is the needle?","needle":"NEEDLE-1","filler_words":20,"depth_percent":50,"expect_contains":["needle"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-retr", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-retr", "r1"); c.Status != "pass" {
		t.Fatalf("r1 = %+v", c)
	}
	var req struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	_ = json.Unmarshal(m.requests[0].Body, &req)
	if !strings.Contains(req.Messages[0].Content, "NEEDLE-1") {
		t.Fatalf("prompt missing needle: %q", req.Messages[0].Content)
	}
}

func TestRunFailureTypes(t *testing.T) {
	t.Run("http status", func(t *testing.T) {
		home := t.TempDir()
		srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
			return 503, nil, "down"
		}})
		defer srv.Close()
		cases := `{"id":"h1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
		if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-http", cases, "")), RunOptions{}); err != nil {
			t.Fatalf("RunPlan: %v", err)
		}
		if c := storedCase(t, home, "run-http", "h1"); c.Status != "error" || c.FailureType != "http-503" {
			t.Fatalf("h1 = %+v", c)
		}
	})
	t.Run("invalid reply", func(t *testing.T) {
		home := t.TempDir()
		srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
			return 200, nil, `{"model":"served-model","choices":[]}`
		}})
		defer srv.Close()
		cases := `{"id":"i1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
		if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-invalid", cases, "")), RunOptions{}); err != nil {
			t.Fatalf("RunPlan: %v", err)
		}
		if c := storedCase(t, home, "run-invalid", "i1"); c.FailureType != "invalid-reply" {
			t.Fatalf("i1 = %+v", c)
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		home := t.TempDir()
		srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 200, nil, "" }})
		url := srv.URL
		srv.Close()
		cases := `{"id":"x1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
		if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-conn", cases, "")), RunOptions{}); err != nil {
			t.Fatalf("RunPlan: %v", err)
		}
		if c := storedCase(t, home, "run-conn", "x1"); c.FailureType != "connection" {
			t.Fatalf("x1 = %+v", c)
		}
	})
	t.Run("redirect not followed", func(t *testing.T) {
		home := t.TempDir()
		m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 302, nil, "" }}
		srv := httptest.NewServer(m)
		defer srv.Close()
		cases := `{"id":"d1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
		if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-redir", cases, "")), RunOptions{}); err != nil {
			t.Fatalf("RunPlan: %v", err)
		}
		if c := storedCase(t, home, "run-redir", "d1"); c.FailureType != "http-302" || m.count() != 1 {
			t.Fatalf("d1 = %+v count=%d", c, m.count())
		}
	})
	t.Run("timeout", func(t *testing.T) {
		// The trial's timeout fields are whole seconds, so classify a
		// timeout at the executor level with a short client timeout.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(300 * time.Millisecond)
			_, _ = io.WriteString(w, chatReplyJSON("served-model", "late", "stop", -1, -1))
		}))
		defer srv.Close()
		ex := &executor{
			transport: srv.Client().Transport,
			timeout:   50 * time.Millisecond,
			url:       srv.URL + "/v1",
			started:   time.Now().UTC(),
		}
		out := ex.request(context.Background(), chatRequest{Model: "served-model"}, false)
		if out.status != "error" || out.failureType != "timeout" {
			t.Fatalf("out = %+v", out)
		}
	})
}

func TestRunIdentityStopsTrial(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 200, nil, chatReplyJSON("served-model", "ok", "stop", -1, -1)
		}
		return 200, nil, chatReplyJSON("other-model", "ok", "stop", -1, -1)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]},` +
		`{"id":"b","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]},` +
		`{"id":"c","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]}`
	err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-identity", cases, "")), RunOptions{})
	if err == nil {
		t.Fatal("RunPlan accepted a trial stopped by identity")
	}
	if m.count() != 2 {
		t.Fatalf("requests = %d, want 2 (stop after bad identity)", m.count())
	}
	if c := storedCase(t, home, "run-identity", "b"); c.FailureType != "served-not-accepted" {
		t.Fatalf("b = %+v", c)
	}
	if c := storedCase(t, home, "run-identity", "c"); c.Status != "missing" {
		t.Fatalf("c = %+v", c)
	}
}

func TestRunIdentityHeaderAndUnknown(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, http.Header{"X-Omniroute-Model": []string{"surprise"}}, chatReplyJSON("served-model", "ok", "stop", -1, -1)
	}})
	defer srv.Close()
	cases := `{"id":"g1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]}`
	// The header check applies on a gateway route.
	data := strings.Replace(baseTrialJSON, `"url": "http://127.0.0.1:9000/v1"`, `"gateway": "gw"`, 1)
	trial := mustTrial(t, data)
	resolved, err := ResolveTrial(trial, func(string) (string, error) { return srv.URL + "/v1", nil })
	if err != nil {
		t.Fatal(err)
	}
	plan, err := NewPlan(resolved, "dev")
	if err != nil {
		t.Fatal(err)
	}
	// An identity error is a stored result, so the run exits cleanly;
	// the case itself must carry the failure type.
	if err := runPlan(t, home, plan, RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "trial-1", "text-1"); c.Status != "error" || c.FailureType != "served-not-accepted" {
		t.Fatalf("text-1 = %+v", c)
	}

	srv2 := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("", "ok", "stop", -1, -1)
	}})
	defer srv2.Close()
	if err := runPlan(t, home, planFor(t, trialFor(t, srv2.URL, "run-unknown", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-unknown", "g1"); c.FailureType != "served-unknown" {
		t.Fatalf("g1 = %+v", c)
	}
}

func TestRunColdPrefixesUnique(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("served-model", "ok", "stop", -1, -1)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"same","expect_contains":["ok"]},` +
		`{"id":"b","kind": "service", "check": "text", "category":"text","prompt":"same","expect_contains":["ok"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-cold", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	seen := map[string]bool{}
	for _, req := range m.requests {
		if seen[req.FirstLine] {
			t.Fatalf("duplicate first line %q", req.FirstLine)
		}
		seen[req.FirstLine] = true
	}
}

func TestRunKeyIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("EVAL_KEY_RUN", "s3cret-value")
	m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("served-model", "echo s3cret-value back", "stop", -1, -1)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"k1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["echo"]}`
	plan := planFor(t, trialFor(t, srv.URL, "run-key", cases, `, "key_env": "EVAL_KEY_RUN"`))
	var buf bytes.Buffer
	if err := runPlan(t, home, plan, RunOptions{KeepPrivate: true, Out: &buf}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if m.requests[0].Auth != "Bearer s3cret-value" {
		t.Fatalf("Authorization = %q", m.requests[0].Auth)
	}
	if strings.Contains(buf.String(), "s3cret-value") {
		t.Fatalf("summary leaked key: %s", buf.String())
	}
	// The stored private output must be redacted even though the reply
	// echoed the key.
	runs, err := NewStore(home).Show("run-key", false)
	if err != nil || len(runs) != 1 {
		t.Fatalf("Show: %v", err)
	}
	exported, _, err := NewStore(home).Export([]string{"run-key"}, false, true)
	if err != nil || strings.Contains(string(exported), "s3cret-value") {
		t.Fatalf("export leaked key (err=%v): %s", err, exported)
	}
	// Plan file never carries the value.
	planPath := filepath.Join(t.TempDir(), "p.json")
	if err := NewStore(t.TempDir()).WritePlan(planPath, plan); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(planPath)
	if strings.Contains(string(raw), "s3cret-value") {
		t.Fatal("plan file leaked key value")
	}
}

func TestRunKeyUnsetRefusesBeforeRequest(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 200, nil, "" }}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"k1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
	plan := planFor(t, trialFor(t, srv.URL, "run-key-unset", cases, `, "key_env": "EVAL_KEY_UNSET_XYZ"`))
	_ = os.Unsetenv("EVAL_KEY_UNSET_XYZ")
	if err := runPlan(t, home, plan, RunOptions{}); err == nil {
		t.Fatal("RunPlan accepted unset key variable")
	}
	if m.count() != 0 {
		t.Fatalf("requests sent despite unset key: %d", m.count())
	}
}

func TestRunRefusals(t *testing.T) {
	t.Run("harness version", func(t *testing.T) {
		home := t.TempDir()
		srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 200, nil, "" }})
		defer srv.Close()
		cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
		plan := planFor(t, trialFor(t, srv.URL, "run-harness", cases, ""))
		if err := runPlan(t, home, plan, RunOptions{Version: "other"}); err == nil {
			t.Fatal("RunPlan accepted another harness version")
		}
	})
	t.Run("second run of same plan", func(t *testing.T) {
		home := t.TempDir()
		srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
			return 200, nil, chatReplyJSON("served-model", "x", "stop", -1, -1)
		}})
		defer srv.Close()
		cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
		plan := planFor(t, trialFor(t, srv.URL, "run-once", cases, ""))
		if err := runPlan(t, home, plan, RunOptions{}); err != nil {
			t.Fatalf("first run: %v", err)
		}
		if err := runPlan(t, home, plan, RunOptions{}); err == nil {
			t.Fatal("second run of the same plan was accepted")
		}
	})
	t.Run("plain http non-loopback with key", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("EVAL_KEY_HTTP", "v")
		cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
		trial := mustTrial(t, strings.Replace(baseTrialJSON, `http://127.0.0.1:9000/v1`, `http://example.invalid:9000/v1`, 1))
		trial.Endpoint.KeyEnv = "EVAL_KEY_HTTP"
		plan, err := NewPlan(resolvedDirect(t, trial), "dev")
		if err != nil {
			t.Fatal(err)
		}
		_ = cases
		if err := runPlan(t, home, plan, RunOptions{}); err == nil {
			t.Fatal("RunPlan accepted plain HTTP to non-loopback with a key")
		}
	})
	t.Run("gateway moved", func(t *testing.T) {
		home := t.TempDir()
		data := strings.Replace(baseTrialJSON, `"url": "http://127.0.0.1:9000/v1"`, `"gateway": "gw"`, 1)
		trial := mustTrial(t, data)
		resolved, err := ResolveTrial(trial, func(string) (string, error) { return "http://127.0.0.1:9000/v1", nil })
		if err != nil {
			t.Fatal(err)
		}
		plan, err := NewPlan(resolved, "dev")
		if err != nil {
			t.Fatal(err)
		}
		err = runPlan(t, home, plan, RunOptions{Resolve: func(string) (string, error) {
			return "http://127.0.0.1:9999/v1", nil
		}})
		if err == nil || !strings.Contains(err.Error(), "now resolves") {
			t.Fatalf("moved gateway err = %v", err)
		}
	})
}

func TestRunInterruptStoresMissingAndStatus(t *testing.T) {
	home := t.TempDir()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	defer close(release)
	data := strings.Replace(baseTrialJSON, `http://127.0.0.1:9000/v1`, srv.URL+"/v1", 1)
	data = strings.Replace(data, `{"id": "text-1", "kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]}`,
		`{"id": "text-1", "kind": "service", "check": "text", "category": "text", "prompt": "p", "expect_contains": ["ok"]},`+
			`{"id": "text-2", "kind": "service", "check": "text", "category": "text", "prompt": "p", "expect_contains": ["ok"]}`, 1)
	trial := mustTrial(t, data)
	plan := planFor(t, trial)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunPlan(ctx, home, plan, RunOptions{Version: "dev", Out: io.Discard})
	}()
	// Wait for the journal, then cancel: the in-flight request aborts
	// and the remaining case is stored missing.
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, err := NewStore(home).Status("trial-1")
		if err == nil && len(entries) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("journal never appeared")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("interrupted run exited 0")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunPlan did not return after cancel")
	}
	runs, err := NewStore(home).Show("trial-1", false)
	if err != nil || len(runs) != 1 || len(runs[0].Cases) != 2 {
		t.Fatalf("stored run = %+v err=%v", runs, err)
	}
}

func TestJournalLockStatus(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.makePrivateDir(filepath.Join(store.dir, journalDir)); err != nil {
		t.Fatal(err)
	}
	const id = "trial-1"
	if err := store.writeJournal(journalState{PlanID: id}); err != nil {
		t.Fatal(err)
	}
	dir := store.runLockDir(id)
	release, err := privateLock(dir, "trial")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got, err := store.Status(id); err != nil || len(got) != 1 || got[0].State != "running" {
		t.Fatalf("live owner: %v, %v", got, err)
	}
	pid := filepath.Join(dir, "lock.pid")
	if err := os.Remove(pid); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("lock.pid", pid); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Status(id); err == nil || !strings.Contains(err.Error(), "not a regular file") || len(got) != 0 {
		t.Fatalf("journal should refuse a non-regular PID file before reading it: %v, %v", got, err)
	}
}

func TestCloseRunFromJournal(t *testing.T) {
	home := t.TempDir()
	// Simulate a dead process: write a journal with one finished case
	// and no lock holder.
	trial := mustTrial(t, baseTrialJSON)
	plan := planFor(t, trial)
	store := NewStore(home)
	if err := store.makePrivateDir(filepath.Join(store.dir, journalDir)); err != nil {
		t.Fatal(err)
	}
	done := Case{ID: "text-1", Kind: "service", Category: "text", Status: "pass"}
	state := journalState{
		PlanID: "trial-1", Checksum: plan.Checksum, Harness: plan.Harness,
		StartedAt: time.Now().UTC(), Cases: []Case{done}, FinishedIDs: []string{"text-1"}, Total: len(plan.Trial.Cases),
	}
	if err := store.writeJournal(state); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Status("")
	if err != nil || len(entries) != 1 || entries[0].State != "interrupted" || entries[0].Finished != 1 {
		t.Fatalf("status = %+v err=%v", entries, err)
	}
	if err := runPlan(t, home, plan, RunOptions{}); err == nil {
		t.Fatal("run accepted a journaled run id")
	}
	if err := store.CloseRun(plan); err != nil {
		t.Fatalf("CloseRun: %v", err)
	}
	runs, err := NewStore(home).Show("trial-1", false)
	if err != nil || len(runs) != 1 {
		t.Fatalf("Show after close: %v", err)
	}
	if len(runs[0].Cases) != 1 || runs[0].Cases[0].Status != "pass" {
		t.Fatalf("closed run cases = %+v", runs[0].Cases)
	}
	if entries, _ := store.Status(""); len(entries) != 0 {
		t.Fatalf("journal remained after close: %+v", entries)
	}
}

func TestRunExportImportSecondHomeCompare(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("served-model", "hello", "stop", -1, -1)
	}})
	defer srv.Close()
	cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["hello"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-export", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-export-2", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan second: %v", err)
	}
	exported, _, err := NewStore(home).Export([]string{"run-export", "run-export-2"}, false, false)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	path := filepath.Join(t.TempDir(), "runs.json")
	if err := os.WriteFile(path, exported, 0600); err != nil {
		t.Fatal(err)
	}
	home2 := t.TempDir()
	if _, err := NewStore(home2).Import([]string{path}, false); err != nil {
		t.Fatalf("Import into second home: %v", err)
	}
	if _, err := NewStore(home2).Compare("run-export", "run-export-2"); err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if runs, err := NewStore(home2).Show("run-export", false); err != nil || len(runs) != 1 {
		t.Fatalf("Show in second home: %v runs=%d", err, len(runs))
	}
}

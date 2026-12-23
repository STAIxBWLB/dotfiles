package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsLoopbackRejectsHostnamePrefix(t *testing.T) {
	for _, host := range []string{"http://127.example.com:9000/v1", "http://localhost.example.com/v1"} {
		if IsLoopback(host) {
			t.Fatalf("IsLoopback(%s) = true", host)
		}
	}
	for _, host := range []string{"http://127.0.0.1:9000/v1", "http://[::1]:9000/v1", "http://localhost:9000/v1"} {
		if !IsLoopback(host) {
			t.Fatalf("IsLoopback(%s) = false", host)
		}
	}
}

func TestTrialNegativeSeedAndRetrievalBound(t *testing.T) {
	data := strings.Replace(baseTrialJSON, `"max_output_tokens": 64`, `"max_output_tokens": 64, "seed": -1`, 1)
	if _, err := DecodeTrial([]byte(data)); err == nil {
		t.Fatal("DecodeTrial accepted negative seed")
	}
	cases := `{"id":"r1","kind": "service", "check": "retrieval", "category":"retrieval","question":"q","needle":"N","filler_words":100001,"depth_percent":50,"expect_contains":["N"]}`
	if _, err := DecodeTrial([]byte(strings.Replace(baseTrialJSON, `{"id": "text-1", "kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]}`, cases, 1))); err == nil {
		t.Fatal("DecodeTrial accepted filler_words above the bound")
	}
}

func TestToolSecondReplyFailureIsFailNotPass(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 200, nil, toolCallReplyJSON("served-model", "lookup", `{"q":"x"}`)
		}
		return 200, nil, chatReplyJSON("served-model", "nothing useful", "stop", -1, -1)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"t1","kind": "service", "check": "tool", "category":"tool","prompt":"p",` +
		`"tool":{"name":"lookup","description":"d","parameters":{"type":"object"}},` +
		`"expect_arguments":{"q":"x"},"tool_result":"42","expect_contains":["42"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-tool-second-fail", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-tool-second-fail", "t1"); c.Status != "fail" || c.Requests == nil || *c.Requests != 2 {
		t.Fatalf("t1 = %+v", c)
	}
	if len(m.requests) != 2 || m.requests[0].FirstLine == m.requests[1].FirstLine {
		t.Fatalf("tool requests share a cold prefix or missing: %+v", m.requests)
	}
}

func TestToolPrivateOutputIsSecondReply(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		if n == 1 {
			return 200, nil, toolCallReplyJSON("served-model", "lookup", `{"q":"x"}`)
		}
		return 200, nil, chatReplyJSON("served-model", "second reply 42", "stop", -1, -1)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	cases := `{"id":"t1","kind": "service", "check": "tool", "category":"tool","prompt":"p",` +
		`"tool":{"name":"lookup","description":"d","parameters":{"type":"object"}},` +
		`"expect_arguments":{"q":"x"},"tool_result":"42","expect_contains":["42"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-tool-private", cases, "")), RunOptions{KeepPrivate: true}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	exported, _, err := NewStore(home).Export([]string{"run-tool-private"}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	var doc Document
	if json.Unmarshal(exported, &doc) != nil || len(doc.Runs) != 1 || len(doc.Runs[0].Cases) != 1 {
		t.Fatalf("export = %s", exported)
	}
	priv := doc.Runs[0].Cases[0].Private
	if priv == nil || priv.Output != "second reply 42" {
		t.Fatalf("t1 private = %+v", priv)
	}
}

func TestStreamTruncatedAndByteLimit(t *testing.T) {
	home := t.TempDir()
	// No [DONE] and no finish_reason: truncated.
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, "data: {\"model\":\"served-model\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	}})
	defer srv.Close()
	cases := `{"id":"s1","kind": "service", "check": "stream", "category":"stream","prompt":"p","expect_contains":["hi"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-stream-trunc", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-stream-trunc", "s1"); c.Status != "error" || c.FailureType != "invalid-reply" {
		t.Fatalf("s1 = %+v", c)
	}
	// Identity change mid-stream.
	srv2 := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, streamReply(
			`{"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`,
			`{"model":"other","choices":[{"delta":{"content":"!"},"finish_reason":"stop"}]}`,
		)
	}})
	defer srv2.Close()
	if err := runPlan(t, home, planFor(t, trialFor(t, srv2.URL, "run-stream-identity", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-stream-identity", "s1"); c.FailureType != "invalid-reply" {
		t.Fatalf("s1 identity = %+v", c)
	}
}

func TestDirectRouteIgnoresGatewayHeader(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, http.Header{"X-Omniroute-Model": []string{"surprise"}}, chatReplyJSON("served-model", "ok", "stop", -1, -1)
	}})
	defer srv.Close()
	cases := `{"id":"d1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-direct-header", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-direct-header", "d1"); c.Status != "pass" {
		t.Fatalf("d1 = %+v", c)
	}
}

func TestCachedTokensNamedInSummary(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		body := chatReplyJSON("served-model", "ok", "stop", 10, 3)
		var reply map[string]any
		_ = json.Unmarshal([]byte(body), &reply)
		reply["usage"] = map[string]any{"prompt_tokens": 10, "completion_tokens": 3, "prompt_tokens_details": map[string]any{"cached_tokens": 4}}
		data, _ := json.Marshal(reply)
		return 200, nil, string(data)
	}})
	defer srv.Close()
	cases := `{"id":"c1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]}`
	var buf bytes.Buffer
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-cached", cases, "")), RunOptions{Out: &buf}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if !strings.Contains(buf.String(), "cached tokens reported by cold cases: c1") {
		t.Fatalf("summary missing cached line: %s", buf.String())
	}
	if c := storedCase(t, home, "run-cached", "c1"); c.CachedTokens == nil || *c.CachedTokens != 4 {
		t.Fatalf("c1 = %+v", c)
	}
}

func TestMissingUsageStaysMissingNotZero(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, `{"model":"served-model","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{}}`
	}})
	defer srv.Close()
	cases := `{"id":"u1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-usage-empty", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	c := storedCase(t, home, "run-usage-empty", "u1")
	if c.InputTokens != nil || c.OutputTokens != nil || c.CachedTokens != nil {
		t.Fatalf("u1 = %+v (empty usage must stay missing)", c)
	}
}

func TestJSONEqualExactNumbers(t *testing.T) {
	if jsonEqual(json.RawMessage(`{"a":1}`), json.RawMessage(`{"a":1.0}`)) {
		t.Fatal("jsonEqual(1, 1.0) = true")
	}
	if !jsonEqual(json.RawMessage(`{"a":1.0}`), json.RawMessage(`{"a":1.0}`)) {
		t.Fatal("jsonEqual(1.0, 1.0) = false")
	}
}

func TestSourceDigestIsPlanFileDigest(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, chatReplyJSON("served-model", "ok", "stop", -1, -1)
	}})
	defer srv.Close()
	cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["ok"]}`
	plan := planFor(t, trialFor(t, srv.URL, "run-digest", cases, ""))
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := WritePlan(path, plan); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadPlan(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SourceDigest == "" || loaded.SourceDigest == loaded.Checksum {
		t.Fatalf("SourceDigest = %q checksum = %q", loaded.SourceDigest, loaded.Checksum)
	}
	if err := runPlan(t, home, loaded, RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	runs, err := NewStore(home).Show("run-digest", false)
	if err != nil || len(runs) != 1 || runs[0].Provenance == nil {
		t.Fatalf("Show: %v %+v", err, runs)
	}
	if runs[0].Provenance.SourceSHA256 != loaded.SourceDigest || runs[0].Provenance.SourceName != "plan.json" {
		t.Fatalf("provenance = %+v", runs[0].Provenance)
	}
}

func TestCloseRefusesLiveTrial(t *testing.T) {
	home := t.TempDir()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	defer close(release)
	data := strings.Replace(baseTrialJSON, `http://127.0.0.1:9000/v1`, srv.URL+"/v1", 1)
	plan := planFor(t, mustTrial(t, data))
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunPlan(context.Background(), home, plan, RunOptions{Version: "dev", Out: io.Discard})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, err := NewStore(home).Status("trial-1")
		if err == nil && len(entries) == 1 && entries[0].State == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("journal never became running: %+v err=%v", entries, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := NewStore(home).CloseRun(plan); err == nil {
		t.Fatal("CloseRun closed a live trial")
	}
	<-errCh
}

func TestConcurrentSamePlanRefusedByLock(t *testing.T) {
	home := t.TempDir()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	defer close(release)
	data := strings.Replace(baseTrialJSON, `http://127.0.0.1:9000/v1`, srv.URL+"/v1", 1)
	plan := planFor(t, mustTrial(t, data))
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunPlan(context.Background(), home, plan, RunOptions{Version: "dev", Out: io.Discard})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, err := NewStore(home).Status("trial-1")
		if err == nil && len(entries) == 1 && entries[0].State == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first run never became running")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := runPlan(t, home, plan, RunOptions{}); err == nil {
		t.Fatal("second run of the same plan was accepted while the first held the lock")
	}
	<-errCh
}

func TestErrorCaseCarriesWallSeconds(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 503, nil, "down"
	}})
	defer srv.Close()
	cases := `{"id":"h1","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-wall-error", cases, "")), RunOptions{}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if c := storedCase(t, home, "run-wall-error", "h1"); c.WallSeconds == nil {
		t.Fatalf("h1 = %+v (http-error case must carry wall time)", c)
	}
}

func TestPrintRunSummaryJSONCachedCases(t *testing.T) {
	var buf bytes.Buffer
	if err := printRunSummary(&buf, true, RunSummary{ID: "r1", Counts: map[string]int{"pass": 1}, Cases: 1, Cached: []string{"c1"}}); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil || doc["schema"] != "dot.ai.eval.run/v1" {
		t.Fatalf("summary = %s err=%v", buf.String(), err)
	}
	cached, _ := doc["cached_cases"].([]any)
	if len(cached) != 1 || cached[0] != "c1" {
		t.Fatalf("cached_cases = %v", doc["cached_cases"])
	}
}

func TestCheckPlanEligiblePreviewGuards(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(&mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 200, nil, "" }})
	defer srv.Close()
	cases := `{"id":"a","kind": "service", "check": "text", "category":"text","prompt":"p","expect_contains":["x"]}`
	plan := planFor(t, trialFor(t, srv.URL, "run-preview-guard", cases, ""))
	if err := CheckPlanEligible(home, plan, RunOptions{Version: "other"}); err == nil {
		t.Fatal("CheckPlanEligible accepted another harness version")
	}
	if err := CheckPlanEligible(home, plan, RunOptions{Version: "dev"}); err != nil {
		t.Fatalf("CheckPlanEligible: %v", err)
	}
}

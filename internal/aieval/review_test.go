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
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	toolCaseJSON = `{"id":"t1","kind":"service","check":"tool","category":"tool","prompt":"p",` +
		`"tool":{"name":"lookup","description":"d","parameters":{"type":"object"}},` +
		`"expect_arguments":{"q":"x"},"tool_result":"42","expect_contains":["42"]}`
	textCaseJSON   = `{"id":"x1","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["ok"]}`
	streamCaseJSON = `{"id":"s1","kind":"service","check":"stream","category":"stream","prompt":"p","expect_contains":["hi"]}`
)

// replies serves the given bodies in order and repeats the last one.
func replies(t *testing.T, bodies ...string) (*mock, string) {
	t.Helper()
	m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
		return 200, nil, bodies[min(n, len(bodies))-1]
	}}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return m, srv.URL
}

func withUsage(reply, usage string) string {
	return strings.TrimSuffix(reply, "}") + `,"usage":` + usage + `}`
}

func TestToolFollowUpForwardsNoReplyText(t *testing.T) {
	const key = "s3cret-value"
	t.Setenv("EVAL_KEY_ECHO", key)
	good := toolCallReplyJSON("served-model", "lookup", `{ "q" : "x" }`)
	for name, tc := range map[string]struct {
		first string
		sent  int
	}{
		"key in id":        {strings.Replace(good, "call-1", "call-"+key, 1), 1},
		"no id":            {strings.Replace(good, "call-1", "", 1), 1},
		"key in type":      {strings.Replace(good, `"type":"function"`, `"type":"`+key+`"`, 1), 2},
		"key hidden twice": {toolCallReplyJSON("served-model", "lookup", `{"q":"`+key+`","q":"x"}`), 1},
		"trailing object":  {toolCallReplyJSON("served-model", "lookup", `{"q":"x"} {"q":"y"}`), 1},
		"plain":            {good, 2},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			m, url := replies(t, tc.first, chatReplyJSON("served-model", "42", "stop", -1, -1))
			plan := planFor(t, trialFor(t, url, "run-echo", toolCaseJSON, `, "key_env": "EVAL_KEY_ECHO"`))
			if err := runPlan(t, home, plan, RunOptions{}); err != nil {
				t.Fatal(err)
			}
			if m.count() != tc.sent {
				t.Fatalf("sent %d requests, want %d", m.count(), tc.sent)
			}
			for i, req := range m.requests {
				if bytes.Contains(req.Body, []byte(key)) {
					t.Errorf("request %d carries the key in its body: %s", i+1, req.Body)
				}
			}
			c := storedCase(t, home, "run-echo", "t1")
			if (c.Status == "pass") != (tc.sent == 2) {
				t.Fatalf("t1 = %+v", c)
			}
			if tc.sent == 2 && !bytes.Contains(m.requests[1].Body, []byte(`"arguments":"{\"q\":\"x\"}"`)) {
				t.Fatalf("the follow-up must hold the expected call: %s", m.requests[1].Body)
			}
		})
	}
}

// One checksum must stand for one request body.
func TestToolParametersSentInCanonicalForm(t *testing.T) {
	home := t.TempDir()
	m, url := replies(t, toolCallReplyJSON("served-model", "other", `{}`))
	spaced := strings.Replace(toolCaseJSON, `{"type":"object"}`, `{"type":"object", "a":1}`, 1)
	if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-canon", spaced, "")), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(m.requests[0].Body, []byte(`"parameters":{"a":1,"type":"object"}`)) {
		t.Fatalf("body = %s", m.requests[0].Body)
	}
}

func TestUnacceptedModelStopsTrialInEveryReplyForm(t *testing.T) {
	const good = `{"model":"served-model","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`
	const other = `{"model":"other","choices":[{"delta":{"content":"hi"}}]}`
	for name, tc := range map[string]struct{ first, body string }{
		"stream, other first":       {streamCaseJSON, streamReply(other, good)},
		"stream, other last":        {streamCaseJSON, streamReply(good, other)},
		"stream, then cut":          {streamCaseJSON, "data: " + other + "\n\n"},
		"stream, then broken":       {streamCaseJSON, streamReply(other, `{`)},
		"stream, then too large":    {streamCaseJSON, "data: " + other + "\n\n" + strings.Repeat("x", maxReplyBytes)},
		"stream, bad usage":         {streamCaseJSON, streamReply(other, withUsage(good, `{"prompt_tokens":-1}`))},
		"stream, name after break":  {streamCaseJSON, streamReply(good, `{`, other)},
		"stream, cut in the event":  {streamCaseJSON, `data: {"model":"other","choices":[{"del`},
		"stream, two names":         {streamCaseJSON, streamReply(`{"model":"other","model":"served-model","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`)},
		"stream, plain reply":       {streamCaseJSON, "{\n  \"model\":\n  \"other\"\n}"},
		"reply with two names":      {textCaseJSON, `{"model":"other","choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"Model":"served-model"}`},
		"stream, large number":      {streamCaseJSON, streamReply(`{"model":"served-model","x":1e400,"model":"other","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`)},
		"reply with a large number": {textCaseJSON, `{"model":"served-model","x":1e400,"model":"other","choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`},
		"reply cut":                 {textCaseJSON, `{"model":"other","choices":[{"mess`},
		"reply too large":           {textCaseJSON, `{"model":"other","choices":[{"message":{"content":"` + strings.Repeat("x", maxReplyBytes) + `"}}]}`},
		"reply without a choice":    {textCaseJSON, `{"model":"other","choices":[]}`},
		"reply with bad usage":      {textCaseJSON, withUsage(chatReplyJSON("other", "ok", "stop", -1, -1), `{"prompt_tokens":-1}`)},
		"tool, first reply":         {toolCaseJSON, `{"model":"other","choices":[]}`},
		"reply with broken usage":   {textCaseJSON, withUsage(chatReplyJSON("other", "ok", "stop", -1, -1), `{"prompt_tokens":1.5}`)},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			m, url := replies(t, tc.body)
			last := strings.Replace(textCaseJSON, "x1", "last", 1)
			err := runPlan(t, home, planFor(t, trialFor(t, url, "run-other", tc.first+","+last, "")), RunOptions{})
			if err == nil || m.count() != 1 {
				t.Fatalf("the trial must stop after one request: %v, sent %d", err, m.count())
			}
			runs, showErr := NewStore(home).Show("run-other", false)
			if showErr != nil || len(runs) != 1 || runs[0].Config.ServedModel != "" {
				t.Fatalf("stored run: %+v, %v", runs, showErr)
			}
			for _, c := range runs[0].Cases {
				if c.ID == "last" && c.Status != "missing" || c.ID != "last" && c.FailureType != "served-not-accepted" {
					t.Errorf("case %+v", c)
				}
			}
		})
	}
}

func TestStreamWithTwoAcceptedModelsHasNoServedModel(t *testing.T) {
	home := t.TempDir()
	_, url := replies(t, streamReply(`{"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`,
		`{"model":"served-b","choices":[{"delta":{},"finish_reason":"stop"}]}`))
	trial := trialFor(t, url, "run-two", streamCaseJSON, "")
	trial.AcceptServed = append(trial.AcceptServed, "served-b")
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	runs, err := NewStore(home).Show("run-two", false)
	if err != nil || runs[0].Cases[0].Status != "pass" || runs[0].Config.ServedModel != "" {
		t.Fatalf("run = %+v, %v", runs, err)
	}
}

func TestReplySizeLimit(t *testing.T) {
	const end = `{"model":"served-model","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`
	closing := "data: " + end + "\r\n\r\ndata: [DONE]\r\n"
	// Lines of some length, so the case tests the limit and not the speed of
	// millions of short lines.
	comment := ":" + strings.Repeat("x", 997) + "\r\n"
	crlf := strings.Repeat(comment, (maxReplyBytes-len(closing))/len(comment))
	exact := strings.Repeat(":", maxReplyBytes-len(closing)-len(crlf)) + crlf + closing
	for name, tc := range map[string]struct{ body, want string }{
		"one long line":       {"data: " + strings.Repeat("x", maxReplyBytes+1), "reply-too-large"},
		"line endings count":  {strings.Repeat(comment, maxReplyBytes/len(comment)+1) + closing, "reply-too-large"},
		"exactly at the size": {exact, ""},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			_, url := replies(t, tc.body)
			if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-size", streamCaseJSON, "")), RunOptions{}); err != nil {
				t.Fatal(err)
			}
			if c := storedCase(t, home, "run-size", "s1"); c.FailureType != tc.want || (tc.want == "") != (c.Status == "pass") {
				t.Fatalf("s1 = %+v", c)
			}
		})
	}
	home := t.TempDir()
	_, url := replies(t, chatReplyJSON("served-model", strings.Repeat("x", maxReplyBytes), "stop", -1, -1))
	if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-size", textCaseJSON, "")), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if c := storedCase(t, home, "run-size", "x1"); c.FailureType != "reply-too-large" {
		t.Fatalf("x1 = %+v", c)
	}
}

func TestFirstOutputIsTimedBeforeTheReplyEnds(t *testing.T) {
	const pause = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `data: {"model":"served-model","choices":[{"delta":{"content":"hi"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(pause)
		_, _ = io.WriteString(w, streamReply(`{"model":"served-model","choices":[{"delta":{},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-first", streamCaseJSON, "")), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	c := storedCase(t, home, "run-first", "s1")
	if c.FirstOutputSeconds == nil || c.WallSeconds == nil || float64(*c.WallSeconds-*c.FirstOutputSeconds) < pause.Seconds()/2 {
		t.Fatalf("first output must not wait for the end of the reply: %+v", c)
	}
}

func TestToolTotalsNeedBothReplies(t *testing.T) {
	first := toolCallReplyJSON("served-model", "lookup", `{"q":"x"}`)
	second := chatReplyJSON("served-model", "42", "stop", -1, -1)
	const big = `{"prompt_tokens":9223372036854775807}`
	for name, tc := range map[string]struct {
		first, second string
		status        string
		output        *int64
		cached        bool
	}{
		"both":        {withUsage(first, `{"completion_tokens":2}`), withUsage(second, `{"completion_tokens":3}`), "pass", ptrInt64(5), false},
		"one":         {first, withUsage(second, `{"completion_tokens":3}`), "pass", nil, false},
		"one cached":  {withUsage(first, `{"prompt_tokens_details":{"cached_tokens":4}}`), second, "pass", nil, true},
		"overflow":    {withUsage(first, big), withUsage(second, big), "error", nil, false},
		"negative":    {first, withUsage(second, `{"completion_tokens":-3}`), "error", nil, false},
		"other field": {first, withUsage(second, `{"completion_tokens_details":{"reasoning_tokens":-3}}`), "error", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			_, url := replies(t, tc.first, tc.second)
			var out bytes.Buffer
			if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-sum", toolCaseJSON, "")), RunOptions{Out: &out}); err != nil {
				t.Fatal(err)
			}
			c := storedCase(t, home, "run-sum", "t1")
			if c.Status != tc.status || (c.Status == "error") != (c.FailureType == "invalid-reply") || c.InputTokens != nil || c.CachedTokens != nil {
				t.Fatalf("t1 = %+v", c)
			}
			if (c.OutputTokens == nil) != (tc.output == nil) || tc.output != nil && *c.OutputTokens != *tc.output {
				t.Fatalf("output tokens = %v", c.OutputTokens)
			}
			if strings.Contains(out.String(), "cached tokens reported by cold cases: t1") != tc.cached {
				t.Fatalf("summary = %s", out.String())
			}
		})
	}
}

func TestJSONEqual(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{`{"a":1}`, `{"a":1.0}`, true},
		{`{"a":100}`, `{"a":1e2}`, true},
		{`[0.10]`, `[1E-1]`, true},
		{`[0]`, `[-0.0e7]`, true},
		{`[1]`, `[-1]`, false},
		{`[9007199254740993]`, `[9007199254740992]`, false},
		{`[1e999999999]`, `[1e999999998]`, false},
		{`[1e99999999999999999999]`, `[1e99999999999999999999]`, true},
		{`[1e99999999999999999999]`, `[1]`, false},
		{`[1e2147483648]`, `[1.0e2147483648]`, true},
		{`[1e-2147483649]`, `[10E-2147483650]`, true},
		{`[1e2147483648]`, `[1e2147483649]`, false},
		{`[1e+0000000000000000000005]`, `[100000]`, true},
		{`[10e99999999999999999999]`, `[1e100000000000000000000]`, true},
		{`[0.1e100000000000000000000]`, `[1e99999999999999999999]`, true},
		{`[0.1e-99999999999999999999]`, `[1e-100000000000000000000]`, true},
		{`[1e99999999999999999999]`, `[1e-99999999999999999999]`, false},
		{`[0.1e1000000000000000000]`, `[1e999999999999999999]`, true},
		{`{"a":1,"b":2}`, `{"b":2,"a":1}`, true},
		{`{"a":1}`, `{"a":"1"}`, false},
		{`{"a":1}`, `{"a":1} {"a":1}`, false},
		{`{"a":1}`, `{"a":2,"a":1}`, false},
		{`{"a":1}`, `{"a":1`, false},
	} {
		if got := jsonEqual(json.RawMessage(tc.a), json.RawMessage(tc.b)); got != tc.want {
			t.Errorf("jsonEqual(%s, %s) = %v", tc.a, tc.b, got)
		}
	}
}

func TestDecodeTrialRefusesValuesThatHideAProblem(t *testing.T) {
	wrap := func(c string) string {
		return strings.Replace(baseTrialJSON, `{"id": "text-1", "kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]}`, c, 1)
	}
	const retrieval = `{"id":"r1","kind":"service","check":"retrieval","category":"retrieval","question":"q","needle":"N","filler_words":1,"depth_percent":0,"expect_contains":["N"]}`
	const structured = `{"id":"j1","kind":"service","check":"structured","category":"structured","prompt":"p","expect_json":{"a":[{"b":1}]}}`
	for name, doc := range map[string]string{
		"null expectation, text":      wrap(strings.Replace(textCaseJSON, `["ok"]`, `[null]`, 1)),
		"empty expectation, stream":   wrap(strings.Replace(streamCaseJSON, `["hi"]`, `["hi",""]`, 1)),
		"null expectation, tool":      wrap(strings.Replace(toolCaseJSON, `["42"]`, `[null]`, 1)),
		"null expectation, retrieval": wrap(strings.Replace(retrieval, `["N"]`, `[null]`, 1)),
		"repeated key, parameters":    wrap(strings.Replace(toolCaseJSON, `{"type":"object"}`, `{"type":"array","type":"object"}`, 1)),
		"repeated key, arguments":     wrap(strings.Replace(toolCaseJSON, `{"q":"x"}`, `{"q":"y","q":"x"}`, 1)),
		"repeated key, nested":        wrap(strings.Replace(structured, `{"b":1}`, `{"b":2,"b":1}`, 1)),
		"field of another check":      wrap(strings.Replace(textCaseJSON, `"prompt"`, `"expect_json":{"a":1},"prompt"`, 1)),
		"total timeout overflow":      strings.Replace(baseTrialJSON, `"total_timeout_seconds": 30`, `"total_timeout_seconds": 9223372037`, 1),
		"request timeout overflow":    strings.Replace(baseTrialJSON, `"request_timeout_seconds": 5`, `"request_timeout_seconds": 9223372037`, 1),
		"token budget overflow":       strings.Replace(wrap(toolCaseJSON), `"max_output_tokens": 64`, `"max_output_tokens": 4611686018427387904`, 1),
	} {
		if doc == baseTrialJSON {
			t.Fatalf("%s: the fixture did not change", name)
		}
		if _, err := DecodeTrial([]byte(doc)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for name, c := range map[string]string{"tool": toolCaseJSON, "retrieval": retrieval, "structured": structured,
		"same key in two objects": strings.Replace(structured, `[{"b":1}]`, `[{"b":1},{"b":"b"}]`, 1),
		"null field of another":   strings.Replace(textCaseJSON, `"prompt"`, `"expect_json":null,"prompt"`, 1)} {
		if _, err := DecodeTrial([]byte(wrap(c))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func runFile(t *testing.T, id string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "import.json")
	doc := `{"schema":"dot.ai.eval/v1","runs":[{"id":"` + id + `","cases":[{"id":"a","kind":"service","status":"pass"}]}]}`
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportCannotTakeTheIDOfARunningTrial(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	file, other := runFile(t, "run-owned"), runFile(t, "run-free")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for _, dry := range []bool{true, false} {
			summary, err := store.Import([]string{file}, dry)
			if err == nil || len(summary.Files) != 1 || !strings.Contains(summary.Files[0].Reason, "belongs to a trial") {
				t.Errorf("dry run %v: import took the ID: %+v, %v", dry, summary, err)
			}
		}
		if _, err := store.Import([]string{other}, false); err != nil {
			t.Errorf("another ID must import: %v", err)
		}
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-owned", textCaseJSON, "")), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if c := storedCase(t, home, "run-owned", "x1"); c.Status != "pass" {
		t.Fatalf("x1 = %+v", c)
	}
	if summary, err := store.Import([]string{file}, false); err == nil || !strings.Contains(summary.Files[0].Reason, "conflicts with an accepted run") {
		t.Fatalf("after the trial the usual conflict applies: %+v, %v", summary, err)
	}
}

// A lock that another writer holds for a moment must not cost a result.
func TestTrialWaitsForTheStore(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		release, err := store.lock()
		if err != nil {
			t.Errorf("lock: %v", err)
		} else {
			time.AfterFunc(200*time.Millisecond, release)
		}
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-wait", textCaseJSON, "")), RunOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestFailedStoreShowsNoOtherRun(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// An older dot does not know the reservation.
		if _, err := store.importFiles([]string{runFile(t, "run-taken")}, false, "run-taken"); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	var out bytes.Buffer
	err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-taken", textCaseJSON, "")), RunOptions{Out: &out})
	if err == nil || !strings.Contains(err.Error(), "was not stored") || out.Len() != 0 {
		t.Fatalf("err = %v, output %q", err, out.String())
	}
}

func TestJournalThatCannotBeRemovedIsReported(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	journal := store.journalPath("run-keep")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	plan := planFor(t, trialFor(t, srv.URL, "run-keep", textCaseJSON, ""))
	ex := &executor{transport: srv.Client().Transport, timeout: time.Minute, url: plan.URL, plan: plan, started: time.Now().UTC(), cachedCases: map[string]bool{}}
	if stored, err := store.runTrial(t.Context(), plan, ex); !stored || err != nil {
		t.Fatalf("runTrial: %v, %v", stored, err)
	}
	// A directory with an entry stands in for a journal that cannot go away.
	if err := os.MkdirAll(filepath.Join(journal, "x"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.removeJournal("run-keep"); err == nil || !strings.Contains(err.Error(), "is stored, but its journal") || !strings.Contains(err.Error(), "--close") {
		t.Fatalf("removeJournal: %v", err)
	}
}

// The deadline passes while the last case waits for its reply.
func TestTotalTimeoutOnTheLastCase(t *testing.T) {
	home := t.TempDir()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if n++; n == 2 {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	trial := trialFor(t, srv.URL, "run-deadline", textCaseJSON+","+strings.Replace(textCaseJSON, "x1", "x2", 1), "")
	trial.TotalTimeoutSecs = ptrInt64(1)
	err := runPlan(t, home, planFor(t, trial), RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("a trial cut by its total timeout must fail: %v", err)
	}
	if c := storedCase(t, home, "run-deadline", "x1"); c.Status != "pass" {
		t.Fatalf("x1 = %+v", c)
	}
	if c := storedCase(t, home, "run-deadline", "x2"); c.Status != "missing" || c.FailureType != "" {
		t.Fatalf("x2 = %+v", c)
	}
	if entries, err := NewStore(home).Status(""); err != nil || len(entries) != 0 {
		t.Fatalf("journal remained: %+v, %v", entries, err)
	}
}

// deadPID is a process that has already ended.
func deadPID(t *testing.T) int {
	t.Helper()
	p, err := os.StartProcess("/bin/sh", []string{"sh", "-c", "exit 0"}, &os.ProcAttr{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	return p.Pid
}

func TestCloseAfterProcessDeath(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	two := textCaseJSON + "," + strings.Replace(textCaseJSON, "x1", "x2", 1)
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-dead", two, ""))
	if err := store.makePrivateDir(filepath.Join(store.dir, journalDir)); err != nil {
		t.Fatal(err)
	}
	state := journalState{PlanID: "run-dead", Checksum: plan.Checksum, Harness: plan.Harness, StartedAt: time.Now().UTC(), Total: len(plan.Trial.Cases),
		Cases: []Case{{ID: "x1", Kind: "service", Category: "text", Status: "pass"}}, FinishedIDs: []string{"x1"}}
	if err := store.writeJournal(state); err != nil {
		t.Fatal(err)
	}
	lock := store.runLockDir("run-dead")
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lock, "lock.pid"), []byte(strconv.Itoa(deadPID(t))+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Status("run-dead")
	if err != nil || len(entries) != 1 || entries[0].State != "interrupted" || entries[0].Finished != 1 || entries[0].Total != 2 {
		t.Fatalf("status = %+v, %v", entries, err)
	}
	// The plan is random, so planning the same trial again gives another one.
	again := planFor(t, plan.Trial)
	if err := store.CloseRun(again); err == nil || !strings.Contains(err.Error(), plan.Checksum) || strings.Contains(err.Error(), "Run dot ai eval plan") {
		t.Fatalf("another plan must be refused with the way on: %v", err)
	}
	if err := store.CloseRun(plan); err != nil {
		t.Fatal(err)
	}
	if storedCase(t, home, "run-dead", "x1").Status != "pass" || storedCase(t, home, "run-dead", "x2").Status != "missing" {
		t.Fatal("close must keep finished cases and mark the others missing")
	}
	record := filepath.Join(store.setPath(false), "run-dead.json")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	// The process may also die after the run was stored. Then closing needs no
	// temporary file.
	if err := store.writeJournal(state); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", filepath.Join(home, "no-such-directory"))
	if err := store.CloseRun(plan); err != nil {
		t.Fatalf("closing a stored run must only remove the journal: %v", err)
	}
	after, err := os.ReadFile(record)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the stored run changed: %v", err)
	}
	if entries, _ := store.Status(""); len(entries) != 0 {
		t.Fatalf("journal remained: %+v", entries)
	}
}

func TestCloseWithoutJournalCreatesNothing(t *testing.T) {
	home := t.TempDir()
	if err := NewStore(home).CloseRun(planFor(t, trialFor(t, "http://127.0.0.1:9", "run-none", textCaseJSON, ""))); err == nil {
		t.Fatal("nothing to close, but close succeeded")
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("close wrote %v, %v", entries, err)
	}
}

func TestInterruptMarksTheOpenCaseMissing(t *testing.T) {
	home := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
	}))
	defer srv.Close()
	plan := planFor(t, trialFor(t, srv.URL, "run-stop", toolCaseJSON, ""))
	if err := RunPlan(ctx, home, plan, RunOptions{Version: "dev", Out: io.Discard}); err == nil {
		t.Fatal("an interrupted run must fail")
	}
	if c := storedCase(t, home, "run-stop", "t1"); c.Status != "missing" || c.Requests != nil {
		t.Fatalf("t1 = %+v", c)
	}
}

func gatewayPlan(t *testing.T, url, id, cases string, accept ...string) Plan {
	t.Helper()
	trial := trialFor(t, url, id, cases, "")
	trial.Endpoint.URL, trial.Endpoint.Gateway = "", "gw"
	trial.AcceptServed = accept
	resolved, err := ResolveTrial(trial, func(string) (string, error) { return url + "/v1", nil })
	if err != nil {
		t.Fatal(err)
	}
	plan, err := NewPlan(resolved, "dev")
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestGatewayHeaderNamesCountOnEveryStatus(t *testing.T) {
	ok := chatReplyJSON("a", "ok", "stop", -1, -1)
	two := textCaseJSON + "," + strings.Replace(textCaseJSON, "x1", "last", 1)
	for name, tc := range map[string]struct {
		status  int
		headers []string
		body    string
		failure string // of the first case
		served  string // of the run
	}{
		"all agree":              {200, []string{"a"}, ok, "", "a"},
		"other in an HTTP error": {503, []string{"other"}, "down", "served-not-accepted", ""},
		"other in an error body": {503, nil, `{"model":"other"}`, "served-not-accepted", ""},
		"other in a second line": {200, []string{"a", "other"}, ok, "served-not-accepted", ""},
		"header and body differ": {200, []string{"b"}, ok, "", ""},
		"two accepted headers":   {200, []string{"a", "b"}, ok, "", ""},
		"header only":            {200, []string{"b"}, chatReplyJSON("", "ok", "stop", -1, -1), "", "b"},
		"accepted, HTTP error":   {503, []string{"a"}, "down", "http-503", "a"},
		"HTTP error, no name":    {503, nil, "down", "http-503", ""},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) {
				return tc.status, http.Header{"X-Omniroute-Model": tc.headers}, tc.body
			}}
			srv := httptest.NewServer(m)
			defer srv.Close()
			err := runPlan(t, home, gatewayPlan(t, srv.URL, "run-gw", two, "a", "b"), RunOptions{})
			stopped := tc.failure == "served-not-accepted"
			if (err != nil) != stopped || m.count() != map[bool]int{true: 1, false: 2}[stopped] {
				t.Fatalf("sent %d: %v", m.count(), err)
			}
			runs, err := NewStore(home).Show("run-gw", false)
			if err != nil || runs[0].Config.ServedModel != tc.served || storedCase(t, home, "run-gw", "x1").FailureType != tc.failure {
				t.Fatalf("run = %+v, %v", runs, err)
			}
		})
	}
}

// Closing an interrupted run judges the served model from the journal.
func TestCloseKeepsDisagreeingServedNames(t *testing.T) {
	plan := gatewayPlan(t, "http://127.0.0.1:9", "run-served", textCaseJSON, "a", "b")
	for served, want := range map[servedModel]string{{Name: "a"}: "a", {Name: "b", Mixed: true}: ""} {
		state := journalState{Served: served, StartedAt: time.Now()}
		run := buildRun(plan, state, []Case{{ID: "x1", Kind: "service", Status: "pass", Requests: ptrInt64(1)}})
		if run.Config.ServedModel != want {
			t.Errorf("%+v: served model %q, want %q", served, run.Config.ServedModel, want)
		}
	}
}

// The status line of the last reply has arrived, but its body never ends.
func TestTotalTimeoutInAnErrorBody(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "down")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	trial := trialFor(t, srv.URL, "run-stall", textCaseJSON, "")
	trial.TotalTimeoutSecs = ptrInt64(1)
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("a trial cut by its total timeout must fail: %v", err)
	}
	if c := storedCase(t, home, "run-stall", "x1"); c.Status != "missing" || c.FailureType != "" {
		t.Fatalf("x1 = %+v", c)
	}
}

// A malformed event has arrived, and then the last stream stalls.
func TestTotalTimeoutAfterABrokenEvent(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "data: {\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	trial := trialFor(t, srv.URL, "run-stall", streamCaseJSON, "")
	trial.TotalTimeoutSecs = ptrInt64(1)
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("a trial cut by its total timeout must fail: %v", err)
	}
	if c := storedCase(t, home, "run-stall", "s1"); c.Status != "missing" || c.FailureType != "" {
		t.Fatalf("s1 = %+v", c)
	}
}

func TestStreamAnswersAreNotCombined(t *testing.T) {
	part := func(index, text, finish string) string {
		return `{"index":` + index + `,"delta":{"content":"` + text + `"},"finish_reason":"` + finish + `"}`
	}
	event := func(parts ...string) string {
		return `{"model":"served-model","choices":[` + strings.Join(parts, ",") + `]}`
	}
	for name, tc := range map[string]struct{ body, status, failure string }{
		"separate events": {streamReply(event(part("0", "h", "")), event(part("1", "i", "stop"))), "error", "invalid-reply"},
		"one event":       {streamReply(event(part("0", "h", ""), part("1", "i", "stop"))), "error", "invalid-reply"},
		"one answer":      {streamReply(event(part("1", "h", "")), event(), event(part("1", "i", "stop"))), "pass", ""},
	} {
		home := t.TempDir()
		_, url := replies(t, tc.body)
		if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-two", streamCaseJSON, "")), RunOptions{}); err != nil {
			t.Fatal(err)
		}
		if c := storedCase(t, home, "run-two", "s1"); c.Status != tc.status || c.FailureType != tc.failure {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

// A valid reply without the expected text is a failed check, not an error.
func TestMissingTextFailsStreamAndRetrieval(t *testing.T) {
	for id, tc := range map[string]struct{ cases, body string }{
		"s1": {streamCaseJSON, streamReply(`{"model":"served-model","choices":[{"delta":{"content":"bye"},"finish_reason":"stop"}]}`)},
		"r1": {`{"id":"r1","kind":"service","check":"retrieval","category":"retrieval","question":"q","needle":"N","filler_words":5,"depth_percent":50,"expect_contains":["N"]}`,
			chatReplyJSON("served-model", "bye", "stop", -1, -1)},
	} {
		home := t.TempDir()
		_, url := replies(t, tc.body)
		if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-fail", tc.cases, "")), RunOptions{}); err != nil {
			t.Fatalf("a failed check is a result: %v", err)
		}
		if c := storedCase(t, home, "run-fail", id); c.Status != "fail" || c.FailureType != "" {
			t.Errorf("%s = %+v", id, c)
		}
	}
}

// The checksum of a changed plan can be computed again, so the outer fields
// must follow from the trial.
func TestPlanMustMatchItsTrial(t *testing.T) {
	direct := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-x", textCaseJSON, `,"key_env":"EVAL_KEY"`))
	gateway := gatewayPlan(t, "http://127.0.0.1:9", "run-x", textCaseJSON, "a")
	for name, tc := range map[string]struct {
		plan   Plan
		change func(*Plan)
		field  string // refused for this field, or accepted
	}{
		"direct":             {direct, func(*Plan) {}, ""},
		"gateway":            {gateway, func(*Plan) {}, ""},
		"other url":          {direct, func(p *Plan) { p.URL = "http://192.0.2.1/v1" }, "url"},
		"gateway as direct":  {gateway, func(p *Plan) { p.Route = "direct" }, "route"},
		"gateway not named":  {gateway, func(p *Plan) { p.Gateway = "" }, "gateway"},
		"gateway url broken": {gateway, func(p *Plan) { p.URL = "http://user:pw@127.0.0.1/v1" }, "url"},
		"direct as gateway":  {direct, func(p *Plan) { p.Route, p.Gateway = "gateway", "gw" }, ""},
		"other key":          {direct, func(p *Plan) { p.KeyEnv = "OTHER_KEY" }, "key_env"},
		"plain HTTP":         {direct, func(p *Plan) { p.AllowHTTP = true }, "allow_http"},
		"requests":           {direct, func(p *Plan) { p.Requests = 0 }, "requests"},
		"budget":             {direct, func(p *Plan) { p.TokenBudget = 1 }, "token_budget"},
		"token":              {direct, func(p *Plan) { p.RandomToken = "" }, "random_prefix_token"},
	} {
		plan := tc.plan
		tc.change(&plan)
		sum, err := plan.checksum()
		if err != nil {
			t.Fatal(err)
		}
		plan.Checksum = sum
		data, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		_, readErr := DecodePlan(data)
		runErr := CheckPlanEligible(t.TempDir(), plan, RunOptions{Version: "dev"})
		wantOK := name == "direct" || name == "gateway"
		for _, err := range []error{readErr, runErr} {
			if (err == nil) != wantOK || err != nil && !strings.Contains(err.Error(), "plan field "+tc.field) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

func TestPlanMismatchNamesTheFirstField(t *testing.T) {
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-x", textCaseJSON, ""))
	plan.URL, plan.KeyEnv, plan.Requests = "http://192.0.2.1/v1", "OTHER_KEY", 0
	for range 20 {
		if err := plan.checkTrial(); err == nil || !strings.Contains(err.Error(), "plan field url ") {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestCloseKeepsTheSourceAndCountsResults(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-src", textCaseJSON, ""))
	plan.ProvenanceName, plan.SourceDigest = "first.json", strings.Repeat("a", 64)
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ex := &executor{transport: srv.Client().Transport, timeout: time.Minute, url: srv.URL + "/v1", plan: plan, started: time.Now().UTC(), cachedCases: map[string]bool{}}
	// The import fails, so the journal stays with the canceled case in it.
	broken := plan
	broken.SourceDigest = "not a digest"
	if stored, err := store.runTrial(ctx, broken, ex); stored || err == nil {
		t.Fatalf("the store must refuse a bad digest: %v, %v", stored, err)
	}
	entries, err := store.Status("run-src")
	if err != nil || len(entries) != 1 || entries[0].Finished != 0 || entries[0].Total != 1 {
		t.Fatalf("a canceled case is not finished: %+v, %v", entries, err)
	}
	// Give the journal its real source, as a normal run writes it.
	data, err := store.readJournal("run-src")
	var state journalState
	if err != nil || json.Unmarshal(data, &state) != nil || state.SourceName != "first.json" {
		t.Fatalf("journal = %s, %v", data, err)
	}
	state.SourceDigest = plan.SourceDigest
	if err := store.writeJournal(state); err != nil {
		t.Fatal(err)
	}
	renamed := plan
	renamed.ProvenanceName, renamed.SourceDigest = "copy.json", strings.Repeat("b", 64)
	if err := store.CloseRun(renamed); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Show("run-src", false)
	if err != nil || runs[0].Provenance.SourceName != "first.json" || runs[0].Provenance.SourceSHA256 != plan.SourceDigest {
		t.Fatalf("provenance = %+v, %v", runs, err)
	}
}

func TestJournalMustBeARegularFileInTheStore(t *testing.T) {
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-link", textCaseJSON, ""))
	refused := func(t *testing.T, home string) {
		t.Helper()
		done := make(chan [2]error, 1)
		go func() {
			_, err := NewStore(home).Status("")
			done <- [2]error{err, NewStore(home).CloseRun(plan)}
		}()
		select {
		case errs := <-done:
			if errs[0] == nil || errs[1] == nil {
				t.Errorf("status: %v, close: %v", errs[0], errs[1])
			}
		case <-time.After(10 * time.Second):
			t.Fatal("reading the journal does not end")
		}
	}
	other := NewStore(t.TempDir())
	if err := other.makePrivateDir(filepath.Join(other.dir, journalDir)); err != nil {
		t.Fatal(err)
	}
	if err := other.writeJournal(journalState{PlanID: "run-link", Checksum: plan.Checksum, Total: 1}); err != nil {
		t.Fatal(err)
	}
	for name, place := range map[string]func(path string) error{
		"link": func(path string) error { return os.Symlink(other.journalPath("run-link"), path) },
		"FIFO": func(path string) error { return syscall.Mkfifo(path, 0600) },
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			store := NewStore(home)
			if err := store.makePrivateDir(filepath.Join(store.dir, journalDir)); err != nil {
				t.Fatal(err)
			}
			if err := place(store.journalPath("run-link")); err != nil {
				t.Fatal(err)
			}
			refused(t, home)
		})
	}
	t.Run("linked directory", func(t *testing.T) {
		home := t.TempDir()
		store := NewStore(home)
		if err := store.makePrivateDir(store.dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(other.dir, journalDir), filepath.Join(store.dir, journalDir)); err != nil {
			t.Fatal(err)
		}
		refused(t, home)
	})
	if entries, err := other.Status(""); err != nil || len(entries) != 1 {
		t.Fatalf("the journal behind the links must stay: %+v, %v", entries, err)
	}
}

// 1e400 is a JSON number, although no float64 holds it.
func TestTrialKeepsNumbersExact(t *testing.T) {
	for _, c := range []string{
		`{"id":"j","kind":"service","check":"structured","category":"structured","prompt":"p","expect_json":{"a":1e400}}`,
		strings.Replace(toolCaseJSON, `{"q":"x"}`, `{"q":1e400}`, 1),
	} {
		data := strings.Replace(baseTrialJSON, `"cases": [`, `"cases": [`+c+`,`, 1)
		if !strings.Contains(data, "1e400") {
			t.Fatal("the case has no such number")
		}
		if _, err := DecodeTrial([]byte(data)); err != nil {
			t.Error(err)
		}
	}
	if !jsonEqual([]byte(`{"a":10e399}`), []byte(`{"a":1e400}`)) || jsonEqual([]byte(`{"a":1e401}`), []byte(`{"a":1e400}`)) {
		t.Error("numbers are not compared exactly")
	}
}

func TestUnusedEmptyListIsRefused(t *testing.T) {
	const structured = `{"id":"j","kind":"service","check":"structured","category":"structured","prompt":"p","expect_json":{"a":1}`
	for extra, ok := range map[string]bool{
		"": true, `,"expect_contains":null`: true, `,"expect_contains":[]`: false,
		`,"question":null`: true, `,"question":""`: false, `,"needle":""`: false, `,"tool_result":""`: false,
	} {
		data := strings.Replace(baseTrialJSON, `"cases": [`, `"cases": [`+structured+extra+`},`, 1)
		if data == baseTrialJSON {
			t.Fatal("the base trial has no case list")
		}
		if _, err := DecodeTrial([]byte(data)); (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "does not apply to check structured") {
			t.Errorf("%q: %v", extra, err)
		}
	}
}

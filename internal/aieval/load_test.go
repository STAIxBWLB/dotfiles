package aieval

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const loadRow = `{"id":"l","kind":"load","check":"load","category":"load","prompt":"p","requests":3,"concurrency":1}`
const cachedChunk = `{"model":"served-model","choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}`

func TestLoadCacheAndTotals(t *testing.T) {
	for _, cache := range []string{"cold", "warm"} {
		t.Run(cache, func(t *testing.T) {
			home := t.TempDir()
			m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 200, nil, streamReply(cachedChunk) }}
			srv := httptest.NewServer(m)
			defer srv.Close()
			plan := planFor(t, loadTrial(t, srv.URL, "cache-run", cache, loadRow))
			var buf bytes.Buffer
			if err := runPlan(t, home, plan, RunOptions{Out: &buf, JSON: true}); err != nil {
				t.Fatal(err)
			}
			if m.count() != plan.Requests {
				t.Fatalf("sent %d of %d", m.count(), plan.Requests)
			}
			lines := map[string]bool{}
			for _, r := range m.requests {
				lines[r.FirstLine] = true
			}
			if cache == "cold" && len(lines) != 3 || cache == "warm" && len(lines) != 1 {
				t.Errorf("prefixes %v", lines)
			}
			if strings.Contains(buf.String(), `"cached_cases":["l"]`) != (cache == "cold") {
				t.Errorf("summary %s", buf.String())
			}
			runs, err := NewStore(home).Show("cache-run", false)
			if err != nil || len(runs) != 1 {
				t.Fatal(err)
			}
			r := runs[0].Run
			if len(r.Totals) != 1 || r.Totals[0].Kind != "load" || *r.Totals[0].Passed != 1 {
				t.Errorf("totals %+v", r.Totals)
			}
			c := r.Cases[0]
			if c.CachedTokens == nil || *c.CachedTokens != 12 || *c.Requests != 3 {
				t.Errorf("row %+v", c)
			}
		})
	}
}

func TestLoadStop(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{streamReply(`{"model":"other","choices":[]}`), "served-not-accepted"},
		{streamReply(`{"choices":[]}`), "served-unknown"},
	} {
		home := t.TempDir()
		m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 200, nil, tc.body }}
		srv := httptest.NewServer(m)
		defer srv.Close()
		trial := loadTrial(t, srv.URL, "load-stop", "cold", loadRow+","+strings.Replace(loadRow, `"id":"l"`, `"id":"later"`, 1))
		// A large plan with one worker must stop without reserving all replies.
		trial.Cases[0].Requests = ptrInt64(1 << 36)
		if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err == nil {
			t.Fatal("missing later case must fail")
		}
		c := storedCase(t, home, trial.ID, "l")
		later := storedCase(t, home, trial.ID, "later")
		if m.count() != 1 || c.FailureType != tc.want || c.Status != "error" || later.Kind != "load" || later.Status != "missing" {
			t.Errorf("sent %d, first %+v, later %+v", m.count(), c, later)
		}
	}
}

func TestWarmRequestMatchesMeasured(t *testing.T) {
	for _, row := range []string{
		`{"id":"t","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["ok"]}`,
		`{"id":"s","kind":"service","check":"stream","category":"stream","prompt":"p","expect_contains":["ok"]}`,
		`{"id":"j","kind":"service","check":"structured","category":"structured","prompt":"p","expect_json":{}}`,
		`{"id":"k","kind":"service","check":"tool","category":"tool","prompt":"p","tool":{"name":"lookup","parameters":{}},"expect_arguments":{},"tool_result":"ok","expect_contains":["ok"]}`,
		`{"id":"r","kind":"service","check":"retrieval","category":"retrieval","question":"where?","needle":"needle","filler_words":20,"depth_percent":50,"expect_contains":["ok"]}`,
		loadRow,
	} {
		m := &mock{respond: func(_ int, r recordedRequest) (int, http.Header, string) {
			if bytes.Contains(r.Body, []byte(`"stream":true`)) {
				return 200, nil, streamReply(cachedChunk)
			}
			return 200, nil, chatReplyJSON("served-model", "ok", "stop", 2, 1)
		}}
		srv := httptest.NewServer(m)
		defer srv.Close()
		plan := planFor(t, loadTrial(t, srv.URL, "warm-body", "warm", row))
		if err := runPlan(t, t.TempDir(), plan, RunOptions{}); err != nil {
			t.Fatal(err)
		}
		if m.count() < 2 || !bytes.Equal(m.requests[0].Body, m.requests[1].Body) {
			t.Errorf("different warm-up for %s", row)
		}
	}
}

func TestLoadInterrupt(t *testing.T) {
	for _, tc := range []struct{ cache, body, status, failure string }{
		{"warm", "partial", "missing", ""},
		{"cold", "partial", "missing", ""},
		{"cold", `data: {"model":"unexpected"}` + "\n\n", "error", "served-not-accepted"},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		script := &scripted{status: 200, body: tc.body, cancel: cancel}
		trial := loadTrial(t, "http://127.0.0.1:9", "interrupted", tc.cache, loadRow)
		home := t.TempDir()
		ex := executor{transport: script, timeout: time.Second, plan: planFor(t, trial), url: trial.Endpoint.URL, started: time.Now().UTC(), totalCtx: ctx}
		stored, err := NewStore(home).runTrial(ctx, ex.plan, &ex)
		cancel()
		if err != nil || !stored {
			t.Fatal(err)
		}
		c := storedCase(t, home, trial.ID, "l")
		if c.Status != tc.status || c.Kind != "load" || c.FailureType != tc.failure || !ex.interrupted || script.sent != 1 {
			t.Errorf("%s: %+v sent %d", tc.cache, c, script.sent)
		}
	}
}

func TestLoadBudgetOverflow(t *testing.T) {
	tr := loadTrial(t, "http://127.0.0.1:9", "overflow", "cold", loadRow)
	tr.MaxOutputTokens = ptrInt64(1)
	tr.Cases[0].Requests = ptrInt64(math.MaxInt64)
	if tr.validate() != nil || tr.TokenBudget() != math.MaxInt64 {
		t.Fatal("representable count refused")
	}
	tr.CacheState = "warm"
	if tr.validate() == nil || tr.TokenBudget() != 0 {
		t.Error("warm count overflow")
	}
	tr.CacheState = "cold"
	row := tr.Cases[0]
	row.Requests = ptrInt64(1 << 62)
	tr.Cases = nil
	for _, id := range []string{"a", "b", "c", "d"} {
		row.ID = id
		tr.Cases = append(tr.Cases, row)
	}
	if tr.validate() == nil || tr.TokenBudget() != 0 {
		t.Fatal("overflow accepted")
	}
}

func TestLoadIdentityPrecedence(t *testing.T) {
	home := t.TempDir()
	both := make(chan struct{})
	srv := httptest.NewServer(&mock{respond: func(n int, req recordedRequest) (int, http.Header, string) {
		if n == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(3 * time.Second):
			t.Error("expected two concurrent requests")
		}
		if strings.HasSuffix(req.FirstLine, "-1") {
			return 200, nil, streamReply(`{"model":"other","choices":[]}`)
		}
		return 200, nil, streamReply(`{"choices":[]}`)
	}})
	defer srv.Close()
	trial := loadTrial(t, srv.URL, "mixed", "cold", loadRow)
	trial.Cases[0].Requests = ptrInt64(2)
	trial.Cases[0].Concurrency = ptrInt64(2)
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if c := storedCase(t, home, trial.ID, "l"); c.FailureType != "served-not-accepted" {
		t.Fatalf("unexpected priority: %+v", c)
	}
}

func TestLoadJournalFailure(t *testing.T) {
	for _, cache := range []string{"cold", "warm"} {
		t.Run(cache, func(t *testing.T) {
			home := t.TempDir()
			journal := NewStore(home).journalPath("load-journal")
			m := &mock{respond: func(n int, _ recordedRequest) (int, http.Header, string) {
				if n == 1 {
					if err := os.Remove(journal); err != nil {
						t.Error(err)
					}
					if err := os.Mkdir(journal, 0700); err != nil {
						t.Error(err)
					}
				}
				return 200, nil, streamReply(cachedChunk)
			}}
			srv := httptest.NewServer(m)
			defer srv.Close()
			err := runPlan(t, home, planFor(t, loadTrial(t, srv.URL, "load-journal", cache, loadRow)), RunOptions{})
			if err == nil || !strings.Contains(err.Error(), "cannot write the evaluation journal") || m.count() != 1 {
				t.Fatalf("sent %d, error %v", m.count(), err)
			}
		})
	}
}

func TestLoadSentCount(t *testing.T) {
	home := t.TempDir()
	m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) {
		return 200, nil, streamReply(`{"model":"other"}`)
	}}
	srv := httptest.NewServer(m)
	defer srv.Close()
	trial := loadTrial(t, srv.URL, "sent", "cold", loadRow)
	trial.Cases[0].Requests = ptrInt64(12)
	if err := runPlan(t, home, planFor(t, trial), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	c := storedCase(t, home, "sent", "l")
	if c.Requests == nil || *c.Requests != 1 || c.FailedRequests == nil || *c.FailedRequests != 1 || m.count() != 1 {
		t.Errorf("want one failed request, got %+v", c)
	}
}

func TestLoadAndWarmPrivatePrompt(t *testing.T) {
	for _, tc := range []struct {
		cache, row string
		status     int
	}{
		{"cold", loadRow, 200},
		{"warm", loadRow, 503},
		{"warm", `{"id":"r","kind":"service","check":"retrieval","category":"retrieval","question":"where?","needle":"secret","filler_words":2,"depth_percent":50,"expect_contains":["ok"]}`, 503},
	} {
		trial := loadTrial(t, "http://127.0.0.1:9", "privacy", tc.cache, tc.row)
		row := trial.Cases[0]
		want := "prefix [key redacted]"
		if row.Kind == "load" {
			row.Prompt = "prefix secret"
		} else {
			want = strings.ReplaceAll(retrievalPrompt(row), "secret", "[key redacted]")
		}
		for _, keep := range []bool{false, true} {
			ex := executor{transport: &scripted{status: tc.status, body: streamReply(cachedChunk), end: io.EOF}, url: trial.Endpoint.URL, key: "secret", keepPrivate: keep, timeout: time.Second, plan: planFor(t, trial)}
			c, _ := ex.executeCase(t.Context(), row)
			if !keep && c.Private != nil || keep && (c.Private == nil || c.Private.Prompt != want || c.Private.Output != "") {
				t.Errorf("%s %d keep=%t private=%+v", row.Kind, tc.status, keep, c.Private)
			}
		}
	}
}

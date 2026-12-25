package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

const goldenTrialJSON = `{
  "schema": "dot.ai.eval.trial/v1",
  "id": "golden-run",
  "cache_state": "cold",
  "endpoint": {"url": "http://127.0.0.1:9/v1"},
  "model": "golden/model",
  "accept_served": ["golden/model"],
  "max_output_tokens": 64,
  "seed": 1,
  "request_timeout_seconds": 5,
  "total_timeout_seconds": 30,
  "cases": [
    {"id": "echo", "kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]}
  ]
}`

func goldenEvalTrialFixture(t *testing.T) (home, root string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	root = filepath.Join(t.TempDir(), "trial.json")
	writeCLITestFile(t, root, goldenTrialJSON)
	return home, root
}

func goldenEvalPlanFixture(t *testing.T) (home, root string) {
	t.Helper()
	home, root = goldenEvalTrialFixture(t)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", root, "--output", root+"-plan.json", "--json"); err != nil {
		t.Fatal(err)
	}
	return home, root
}

// goldenEvalSendFixture plans two cases against a local server: one passes with
// cached tokens and one fails.
func goldenEvalSendFixture(t *testing.T) (home, root string) {
	t.Helper()
	home, root = goldenEvalTrialFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"model":"golden/model","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":5,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":4}}}`))
	}))
	t.Cleanup(srv.Close)
	trial := strings.Replace(goldenTrialJSON, "http://127.0.0.1:9/v1", srv.URL+"/v1", 1)
	trial = strings.Replace(trial, `"cases": [`, `"cases": [
    {"id": "other", "kind": "service", "check": "text", "category": "text", "prompt": "Say bye", "expect_contains": ["bye"]},`, 1)
	writeCLITestFile(t, root, trial)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", root, "--output", root+"-plan.json"); err != nil {
		t.Fatal(err)
	}
	return home, root
}

// goldenEvalLoadWarmFixture plans a warm load trial against a fixed
// endpoint, so the plan and preview goldens show the load case and its
// warm-up request in the counts.
func goldenEvalLoadWarmFixture(t *testing.T) (home, root string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	trial := strings.Replace(goldenTrialJSON, `"cold"`, `"warm"`, 1)
	trial = strings.Replace(trial, `{"id": "echo", "kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]}`,
		`{"id": "burst", "kind": "load", "check": "load", "category": "load", "prompt": "Say hello", "requests": 3, "concurrency": 2}`, 1)
	root = filepath.Join(t.TempDir(), "trial.json")
	writeCLITestFile(t, root, trial)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", root, "--output", root+"-plan.json"); err != nil {
		t.Fatal(err)
	}
	return home, root
}

// goldenEvalJournalFixture leaves the journal of a trial whose process is gone.
func goldenEvalJournalFixture(t *testing.T) (home, root string) {
	t.Helper()
	home, root = goldenEvalPlanFixture(t)
	plan, err := aieval.ReadPlan(root + "-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"plan_id": plan.Trial.ID, "checksum": plan.Checksum, "harness_version": plan.Harness,
		"started_at": "2026-12-23T00:00:00Z", "cases": []any{}, "finished_ids": []string{}, "total": len(plan.Trial.Cases),
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".local/share/dotfiles/ai/eval/journal")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, plan.Trial.ID+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return home, root
}

func TestAIEvalPlanStatusAndPreviewSendNothing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"golden/model","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	trialPath := filepath.Join(t.TempDir(), "trial.json")
	trial := strings.Replace(goldenTrialJSON, "http://127.0.0.1:9/v1", srv.URL+"/v1", 1)
	writeCLITestFile(t, trialPath, trial)
	planPath := trialPath + "-plan.json"
	out, _, err := runDotForTest("--home", home, "ai", "eval", "plan", trialPath, "--output", planPath, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var summary aieval.PlanSummary
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("plan --json: %v\n%s", err, out)
	}
	if summary.Schema != "dot.ai.eval.plan.summary/v1" || summary.Requests != 1 || summary.TokenBudget != 64 || summary.URL != srv.URL+"/v1" {
		t.Fatalf("plan summary = %+v", summary)
	}
	if hits.Load() != 0 {
		t.Fatalf("plan made %d requests", hits.Load())
	}
	// run without --send previews and sends nothing.
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "run", planPath); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatalf("preview made %d requests", hits.Load())
	}
	// status on a home with no journals is an empty list.
	out, _, err = runDotForTest("--home", home, "ai", "eval", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var report aieval.StatusReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status --json: %v\n%s", err, out)
	}
	if report.Schema != "dot.ai.eval.status/v1" || len(report.Entries) != 0 {
		t.Fatalf("status report = %+v", report)
	}
	if _, err := os.Stat(planPath); err != nil {
		t.Fatal(err)
	}
}

func TestAIEvalRunSendStoresPass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("no key_env in trial, but Authorization was sent")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"golden/model","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hello there"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	trialPath := filepath.Join(t.TempDir(), "trial.json")
	trial := strings.Replace(goldenTrialJSON, "http://127.0.0.1:9/v1", srv.URL+"/v1", 1)
	writeCLITestFile(t, trialPath, trial)
	planPath := trialPath + "-plan.json"
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", trialPath, "--output", planPath); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "eval", "run", planPath, "--send", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Schema string         `json:"schema"`
		ID     string         `json:"id"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("run --json: %v\n%s", err, out)
	}
	if summary.Schema != "dot.ai.eval.run/v1" || summary.ID != "golden-run" || summary.Counts["pass"] != 1 {
		t.Fatalf("run summary = %+v", summary)
	}
	// The stored run is visible via show and the journal is gone.
	out, _, err = runDotForTest("--home", home, "ai", "eval", "show", "golden-run", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"golden-run"`) || !strings.Contains(out, `"pass"`) {
		t.Fatalf("show output missing run:\n%s", out)
	}
	out, _, err = runDotForTest("--home", home, "ai", "eval", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var report aieval.StatusReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Entries) != 0 {
		t.Fatalf("journal remains after a completed run: %+v", report.Entries)
	}
	// A second run of the same plan is refused.
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "run", planPath, "--send"); err == nil {
		t.Fatal("second run of the same plan was accepted")
	}
}

func TestAIEvalDryRunRefusedWhereItWouldHaveEffects(t *testing.T) {
	home, trialPath := goldenEvalTrialFixture(t)
	planPath := trialPath + "-plan.json"
	// --dry-run on plan must not write the plan file.
	if _, _, err := runDotForTest("--dry-run", "--home", home, "ai", "eval", "plan", trialPath, "--output", planPath); err == nil {
		t.Fatal("--dry-run plan was accepted")
	}
	if _, err := os.Stat(planPath); !os.IsNotExist(err) {
		t.Fatalf("--dry-run plan wrote %s", planPath)
	}
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", trialPath, "--output", planPath); err != nil {
		t.Fatal(err)
	}
	// --dry-run on run --send and --close must not run or close.
	if _, _, err := runDotForTest("--dry-run", "--home", home, "ai", "eval", "run", planPath, "--send"); err == nil {
		t.Fatal("--dry-run run --send was accepted")
	}
	if _, _, err := runDotForTest("--dry-run", "--home", home, "ai", "eval", "run", planPath, "--close"); err == nil {
		t.Fatal("--dry-run run --close was accepted")
	}
	// Preview still works without --send, and --dry-run without --send
	// previews without sending.
	if _, _, err := runDotForTest("--dry-run", "--home", home, "ai", "eval", "run", planPath); err != nil {
		t.Fatalf("preview with --dry-run refused: %v", err)
	}
}

func TestAIEvalPreviewRefusesIneligiblePlan(t *testing.T) {
	home, trialPath := goldenEvalTrialFixture(t)
	planPath := trialPath + "-plan.json"
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", trialPath, "--output", planPath); err != nil {
		t.Fatal(err)
	}
	// A harness-version mismatch (the test root reports "dev") is
	// caught by the preview's eligibility check, before any output.
	raw, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	plan["harness_version"] = "other"
	data, _ := json.Marshal(plan)
	if err := os.WriteFile(planPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	// The plan no longer matches its checksum either; either refusal is
	// correct. Pin the harness refusal by re-planning first is not
	// possible, so assert only that the preview refuses.
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "run", planPath); err == nil {
		t.Fatal("preview accepted a plan whose harness version was edited")
	}
}

func TestAIEvalCloseJSONAndText(t *testing.T) {
	home, trialPath := goldenEvalTrialFixture(t)
	planPath := trialPath + "-plan.json"
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", trialPath, "--output", planPath); err != nil {
		t.Fatal(err)
	}
	// Plant an interrupted journal through the store, then close it.
	plan, err := aieval.ReadPlan(planPath)
	if err != nil {
		t.Fatal(err)
	}
	store := aieval.NewStore(home)
	if err := os.MkdirAll(filepath.Join(home, ".local/share/dotfiles/ai/eval/journal"), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"plan_id": plan.Trial.ID, "checksum": plan.Checksum, "harness_version": plan.Harness,
		"started_at": "2026-12-23T00:00:00Z", "cases": []any{}, "finished_ids": []string{}, "total": len(plan.Trial.Cases),
	})
	if err := os.WriteFile(filepath.Join(home, ".local/share/dotfiles/ai/eval/journal", plan.Trial.ID+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "eval", "run", planPath, "--close", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["schema"] != "dot.ai.eval.run/v1" || doc["id"] != plan.Trial.ID || doc["closed"] != true {
		t.Fatalf("--close --json = %s err=%v", out, err)
	}
	// The journal is gone, so a second close refuses.
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "run", planPath, "--close"); err == nil {
		t.Fatal("second --close accepted with no journal")
	}
	_ = store
}

// A trial file must not steer the terminal while its plan is reviewed.
func TestAIEvalPlanTextIsTerminalSafe(t *testing.T) {
	home, root := goldenEvalTrialFixture(t)
	const model = "golden/model\r\x1b[2Kurl https://good.example"
	quoted, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	writeCLITestFile(t, root, strings.Replace(goldenTrialJSON, `"model": "golden/model"`, `"model": `+string(quoted), 1))
	planText, _, err := runDotForTest("--home", home, "ai", "eval", "plan", root, "--output", root+"-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	previewText, _, err := runDotForTest("--home", home, "ai", "eval", "run", root+"-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"plan": planText, "preview": previewText} {
		if strings.ContainsAny(out, "\r\x1b") || !strings.Contains(out, "[shown altered]") || !strings.Contains(out, "http://127.0.0.1:9/v1") {
			t.Errorf("%s: %q", name, out)
		}
	}
	out, _, err := runDotForTest("--home", home, "ai", "eval", "run", root+"-plan.json", "--json")
	var summary aieval.PlanSummary
	if err != nil || json.Unmarshal([]byte(out), &summary) != nil || summary.Model != model {
		t.Errorf("JSON must keep the exact model: %v %q", err, out)
	}
}

func TestAIEvalPlanTextShowsWhatThePlanBinds(t *testing.T) {
	home, root := goldenEvalTrialFixture(t)
	out, _, err := runDotForTest("--home", home, "ai", "eval", "plan", root, "--output", root+"-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := aieval.ReadPlan(root + "-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{plan.Schema, plan.RandomToken, plan.Checksum, plan.URL, plan.Harness} {
		if part == "" || !strings.Contains(out, part) {
			t.Errorf("plan text lacks %q: %s", part, out)
		}
	}
}

func TestAIEvalStatusRefusesInvalidID(t *testing.T) {
	home, _ := goldenEvalJournalFixture(t)
	if out, _, err := runDotForTest("--home", home, "ai", "eval", "status", "no-such-run", "--json"); err != nil || !strings.Contains(out, `"entries":[]`) {
		t.Errorf("status of another run: %q, %v", out, err)
	}
	for _, id := range []string{"", "../x", "Upper"} {
		if out, _, err := runDotForTest("--home", home, "ai", "eval", "status", id); err == nil || out != "" {
			t.Errorf("status %q: %q, %v", id, out, err)
		}
	}
}

func TestAIEvalPlanLeavesNoFileInPlaceOfTheStore(t *testing.T) {
	home, trial := goldenEvalTrialFixture(t)
	data := filepath.Join(home, ".local/share/dotfiles/ai")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(data, "eval")
	_, _, err := runDotForTest("--home", home, "ai", "eval", "plan", trial, "--output", output)
	if err == nil || !strings.Contains(err.Error(), output) || !strings.Contains(err.Error(), "Pass --output with another path") {
		t.Fatalf("err = %v", err)
	}
	if entries, err := os.ReadDir(data); err != nil || len(entries) != 0 {
		t.Fatalf("a refused plan left %v, %v", entries, err)
	}
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "plan", trial, "--output", output+"-plan.json"); err != nil {
		t.Fatalf("a neighbor of the store: %v", err)
	}
}

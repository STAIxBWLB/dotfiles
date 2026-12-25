package aieval

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const baseTrialJSON = `{
  "schema": "dot.ai.eval.trial/v1",
  "id": "trial-1",
  "cache_state": "cold",
  "endpoint": {"url": "http://127.0.0.1:9000/v1"},
  "model": "served-model",
  "accept_served": ["served-model"],
  "max_output_tokens": 64,
  "request_timeout_seconds": 5,
  "total_timeout_seconds": 30,
  "cases": [
    {"id": "text-1", "kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]}
  ]
}`

func mustTrial(t *testing.T, data string) Trial {
	t.Helper()
	trial, err := DecodeTrial([]byte(data))
	if err != nil {
		t.Fatalf("DecodeTrial: %v", err)
	}
	return trial
}

func TestDecodeTrialAcceptsBase(t *testing.T) {
	trial := mustTrial(t, baseTrialJSON)
	if trial.ID != "trial-1" || trial.Model != "served-model" {
		t.Fatalf("decoded trial = %+v", trial)
	}
	if got := trial.Requests(); got != 1 {
		t.Fatalf("Requests() = %d, want 1", got)
	}
	if got := trial.TokenBudget(); got != 64 {
		t.Fatalf("TokenBudget() = %d, want 64", got)
	}
}

func TestDecodeTrialRefusals(t *testing.T) {
	cases := map[string]func(*testing.T, string) string{
		"load without counts": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"kind": "service", "check": "text"`, `"kind": "load", "check": "load"`, 1)
		},
		"load concurrency above requests": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"kind": "service", "check": "text"`, `"kind": "load", "check": "load", "requests": 2, "concurrency": 3`, 1)
		},
		"unknown field": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"id": "trial-1"`, `"id": "trial-1", "bogus": 1`, 1)
		},
		"duplicate field": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"id": "trial-1"`, `"id": "trial-1", "id": "trial-2"`, 1)
		},
		"unknown config field": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"cases"`, `"config": {"gpu_clock": 100}, "cases"`, 1)
		},
		"both endpoint forms": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"url": "http://127.0.0.1:9000/v1"`, `"url": "http://127.0.0.1:9000/v1", "gateway": "gw"`, 1)
		},
		"no endpoint": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"endpoint": {"url": "http://127.0.0.1:9000/v1"},`, ``, 1)
		},
		"url without v1": func(_ *testing.T, s string) string {
			return strings.Replace(s, `http://127.0.0.1:9000/v1`, `http://127.0.0.1:9000`, 1)
		},
		"empty accept_served": func(_ *testing.T, s string) string {
			return strings.Replace(s, `["served-model"]`, `[]`, 1)
		},
		"zero max_output_tokens": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"max_output_tokens": 64`, `"max_output_tokens": 0`, 1)
		},
		"missing cases": func(_ *testing.T, s string) string {
			return strings.Replace(s, `{"id": "text-1", "kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]}`, ``, 1)
		},
		"duplicate case id": func(_ *testing.T, s string) string {
			return strings.Replace(s, `]`, `, {"id": "text-1", "kind": "service", "check": "text", "category": "text", "prompt": "Again", "expect_contains": ["x"]}]`, 1)
		},
		"structured expects non-object": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]`,
				`"kind": "service", "check": "structured", "category": "structured", "prompt": "Give json", "expect_json": [1,2]`, 1)
		},
		"bad schema": func(_ *testing.T, s string) string {
			return strings.Replace(s, `dot.ai.eval.trial/v1`, `dot.ai.eval.trial/v2`, 1)
		},
		"bad id": func(_ *testing.T, s string) string {
			return strings.Replace(s, `"id": "trial-1"`, `"id": "Trial-1"`, 1)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeTrial([]byte(mutate(t, baseTrialJSON))); err == nil {
				t.Fatalf("DecodeTrial accepted %s", name)
			}
		})
	}
}

func TestDecodeTrialLoadAndWarmBudgets(t *testing.T) {
	load := strings.Replace(baseTrialJSON, `"kind": "service", "check": "text", "category": "text", "prompt": "Say hello", "expect_contains": ["hello"]`,
		`"kind": "load", "check": "load", "category": "load", "prompt": "Say hello", "requests": 4, "concurrency": 2`, 1)
	trial := mustTrial(t, load)
	if got := trial.Requests(); got != 4 {
		t.Fatalf("cold load Requests() = %d, want 4", got)
	}
	if got := trial.TokenBudget(); got != 256 {
		t.Fatalf("cold load TokenBudget() = %d, want 256", got)
	}
	warm := strings.Replace(load, `"cold"`, `"warm"`, 1)
	trial = mustTrial(t, warm)
	if got := trial.Requests(); got != 5 {
		t.Fatalf("warm load Requests() = %d, want 5 with the warm-up", got)
	}
	warmService := strings.Replace(baseTrialJSON, `"cold"`, `"warm"`, 1)
	trial = mustTrial(t, warmService)
	if got := trial.Requests(); got != 2 {
		t.Fatalf("warm service Requests() = %d, want 2 with the warm-up", got)
	}
}

func resolvedDirect(t *testing.T, trial Trial) ResolvedTrial {
	t.Helper()
	resolved, err := ResolveTrial(trial, func(name string) (string, error) {
		return "", errUnknownGateway(name)
	})
	if err != nil {
		t.Fatalf("ResolveTrial: %v", err)
	}
	return resolved
}

func errUnknownGateway(name string) error { return &gatewayResolveError{name} }

type gatewayResolveError struct{ name string }

func (e *gatewayResolveError) Error() string { return "gateway " + e.name + " is not configured" }

func TestResolveTrialGateway(t *testing.T) {
	data := strings.Replace(baseTrialJSON, `"url": "http://127.0.0.1:9000/v1"`, `"gateway": "gw"`, 1)
	trial := mustTrial(t, data)
	resolved, err := ResolveTrial(trial, func(name string) (string, error) {
		if name != "gw" {
			return "", errUnknownGateway(name)
		}
		return "http://127.0.0.1:9000/v1", nil
	})
	if err != nil {
		t.Fatalf("ResolveTrial: %v", err)
	}
	if resolved.Route != "gateway" || resolved.Target != "gw" || resolved.URL != "http://127.0.0.1:9000/v1" {
		t.Fatalf("resolved = %+v", resolved)
	}
	if _, err := ResolveTrial(trial, func(string) (string, error) { return "", errUnknownGateway("gw") }); err == nil {
		t.Fatal("ResolveTrial accepted unresolvable gateway")
	}
}

func TestPlanChecksumAndWriteRead(t *testing.T) {
	resolved := resolvedDirect(t, mustTrial(t, baseTrialJSON))
	plan, err := NewPlan(resolved, "dev")
	if err != nil {
		t.Fatalf("NewPlan: %v", err)
	}
	if plan.Requests != 1 || plan.TokenBudget != 64 || plan.Checksum == "" || plan.RandomToken == "" {
		t.Fatalf("plan = %+v", plan)
	}
	if err := plan.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	// Editing after review breaks the checksum.
	edited := plan
	edited.Trial.Model = "other"
	if err := edited.Verify(); err == nil {
		t.Fatal("Verify accepted edited plan")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "trial.plan.json")
	if err := NewStore(t.TempDir()).WritePlan(path, plan); err != nil {
		t.Fatalf("WritePlan: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("plan mode = %v, err %v", info.Mode().Perm(), err)
	}
	if err := NewStore(t.TempDir()).WritePlan(path, plan); err == nil {
		t.Fatal("WritePlan overwrote an existing file")
	}
	back, err := ReadPlan(path)
	if err != nil {
		t.Fatalf("ReadPlan: %v", err)
	}
	if back.Checksum != plan.Checksum || back.ProvenanceName != "trial.plan.json" {
		t.Fatalf("read back = %+v", back)
	}
	// A tampered plan file is refused at load.
	raw, _ := os.ReadFile(path)
	tampered := strings.Replace(string(raw), `"served-model"`, `"tampered"`, 1)
	if err := os.WriteFile(filepath.Join(dir, "tampered.json"), []byte(tampered), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPlan(filepath.Join(dir, "tampered.json")); err == nil {
		t.Fatal("ReadPlan accepted tampered plan")
	}
}

func TestPlanChecksumIgnoresRepositoryFieldsForPlainTrials(t *testing.T) {
	// A trial without repository cases keeps its plan checksum: the
	// Images field stays empty and omits from the canonical form.
	resolved := resolvedDirect(t, mustTrial(t, baseTrialJSON))
	plan, err := NewPlan(resolved, "dev")
	if err != nil {
		t.Fatalf("NewPlan: %v", err)
	}
	if plan.Images != nil || len(plan.Repositories) != 0 {
		t.Fatalf("plain plan carries repository state: %+v", plan)
	}
	data, err := CanonicalJSON(plan, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "images") || strings.Contains(string(data), "sandbox") {
		t.Fatalf("canonical plan carries repository fields:\n%s", data)
	}
}

func TestNewPlanDistinctTokens(t *testing.T) {
	resolved := resolvedDirect(t, mustTrial(t, baseTrialJSON))
	a, _ := NewPlan(resolved, "dev")
	b, _ := NewPlan(resolved, "dev")
	if a.RandomToken == b.RandomToken {
		t.Fatal("two plans share a random prefix token")
	}
}

func TestPlanSummaryNeverCarriesKeyValue(t *testing.T) {
	t.Setenv("EVAL_KEY_TEST", "super-secret-value")
	data := strings.Replace(baseTrialJSON, `"endpoint": {"url":`, `"endpoint": {"key_env": "EVAL_KEY_TEST", "url":`, 1)
	plan, err := NewPlan(resolvedDirect(t, mustTrial(t, data)), "dev")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(plan.Summary(true))
	if strings.Contains(string(raw), "super-secret-value") {
		t.Fatalf("summary leaked key value: %s", raw)
	}
	var summary PlanSummary
	if json.Unmarshal(raw, &summary) != nil || summary.KeyEnv != "EVAL_KEY_TEST" || !summary.KeySet {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestConfigForRunProjectsTrialConfig(t *testing.T) {
	data := strings.Replace(baseTrialJSON, `"cases"`, `"config": {"revision": "r1", "runtime_digest": "sha256:abc", "quantization": "Q4_K_M", "cache_dtype": "fp8", "tensor_parallel": 2, "devices": ["gpu0"], "placement": "local", "context_tokens": 4096, "draft_model": "draft-1", "scenario": "smoke"}, "cases"`, 1)
	trial := mustTrial(t, data)
	cfg := resolvedDirect(t, trial).ConfigForRun("dev")
	if cfg == nil || cfg.Revision != "r1" || cfg.RuntimeDigest != "sha256:abc" || cfg.Quantization != "Q4_K_M" || cfg.CacheDtype != "fp8" || cfg.TensorParallel == nil || *cfg.TensorParallel != 2 || len(cfg.Devices) != 1 || cfg.Placement != "local" || cfg.ContextTokens == nil || *cfg.ContextTokens != 4096 || cfg.DraftModel != "draft-1" || cfg.Scenario != "smoke" {
		t.Fatalf("ConfigForRun = %+v", cfg)
	}
}

func TestURLFromConfig(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"http://host:1234", "http://host:1234/v1"},
		{"http://host:1234/", "http://host:1234/v1"},
		{"http://host:1234/v1", "http://host:1234/v1"},
		{"http://host:1234/v1/", "http://host:1234/v1"},
	} {
		if got := URLFromConfig(tc.in); got != tc.want {
			t.Fatalf("URLFromConfig(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLoadCheckGuidance(t *testing.T) {
	trial := mustTrial(t, baseTrialJSON)
	trial.Cases = []TrialCase{{ID: "l", Kind: "load", Prompt: "hello", Requests: ptrInt64(1), Concurrency: ptrInt64(1)}}
	load := &trial.Cases[0]
	decode := func() error {
		data, err := json.Marshal(trial)
		if err != nil {
			t.Fatal(err)
		}
		_, err = DecodeTrial(data)
		return err
	}
	for _, tc := range []struct{ check, category string }{{"", ""}, {"", "load"}, {"text", "text"}, {"load", "other"}} {
		load.Check, load.Category = tc.check, tc.category
		if err := decode(); err == nil || !strings.Contains(err.Error(), "check and category to load") {
			t.Errorf("check=%q category=%q: %v", tc.check, tc.category, err)
		}
	}
	load.Kind = "unknown"
	if err := decode(); err == nil || !strings.Contains(err.Error(), "service for service checks or load for load trials") {
		t.Fatalf("kind guidance: %v", err)
	}
}

func TestWarmExampleMatchesCold(t *testing.T) {
	read := func(cache string) Trial {
		data, err := os.ReadFile("../../docs/examples/ai-eval/trial-" + cache + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return mustTrial(t, string(data))
	}
	cold, warm := read("cold"), read("warm")
	if warm.CacheState != "warm" || warm.ID == cold.ID {
		t.Fatal("expected distinct warm trial")
	}
	warm.ID, warm.CacheState = cold.ID, cold.CacheState
	if !reflect.DeepEqual(warm, cold) {
		t.Fatal("warm example differs from cold trial")
	}
}

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// promoteFixtureCLI serves one gateway and a stored decision, so the
// promote command can plan against a combo-less binding.
func promoteFixtureCLI(t *testing.T) (string, string) {
	t.Helper()
	return promoteFixtureCombos(t, `{"combos":[]}`, false)
}

func promoteFixtureCombos(t *testing.T, combos string, writable bool) (string, string) {
	t.Helper()
	return promoteFixtureServer(t, combos, writable, nil)
}

func promoteFixtureServer(t *testing.T, combos string, writable bool, inference http.HandlerFunc) (string, string) {
	t.Helper()
	home, _ := storedDecisionFixture(t)
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("HOME", home)
	for _, name := range []string{"JCODE_HOME", "QWEN_HOME", "PI_CODING_AGENT_DIR", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	old := adoptionNow
	adoptionNow = func() time.Time { return time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { adoptionNow = old })
	t.Setenv("FAKE_PROMOTE_TOKEN", "oma_synthetic_only")
	listed := []map[string]any{}
	manual := []map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !writable && r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		switch r.Method + " " + r.URL.Path {
		case http.MethodPost + " /v1/chat/completions":
			if inference == nil {
				t.Error("unexpected inference request")
				return
			}
			inference(w, r)
		case http.MethodPost + " /api/provider-models":
			var req struct {
				ModelID string `json:"modelId"`
				Context int    `json:"max_input_tokens"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			row := map[string]any{"id": req.ModelID, "inputTokenLimit": req.Context}
			manual = append(manual, row)
			listed = append(listed, map[string]any{"provider": "gpu", "fullModel": "example/" + req.ModelID, "model": req.ModelID})
			fmt.Fprint(w, `{}`)
		case http.MethodGet + " /api/settings":
			fmt.Fprint(w, `{}`)
		case http.MethodGet + " /api/monitoring/health":
			fmt.Fprint(w, `{"version":"3.8.55"}`)
		case http.MethodGet + " /api/provider-nodes":
			fmt.Fprint(w, `{"nodes":[{"id":"gpu","prefix":"example","type":"openai-compatible","baseUrl":"https://backend.invalid/v1"}],"total":1}`)
		case http.MethodGet + " /api/providers":
			fmt.Fprint(w, `{"connections":[]}`)
		case http.MethodGet + " /api/combos":
			fmt.Fprint(w, combos)
		case http.MethodGet + " /api/models":
			data, _ := json.Marshal(listed)
			fmt.Fprintf(w, `{"models":%s}`, data)
		case http.MethodGet + " /api/provider-models":
			if r.URL.Query().Get("provider") != "" {
				data, _ := json.Marshal(manual)
				fmt.Fprintf(w, `{"models":%s}`, data)
			} else {
				fmt.Fprint(w, `{"hiddenModelsByProvider":{}}`)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), "ai:\n  gateways:\n    default: lab\n    lab:\n      url: "+server.URL+"/v1\n      version: 3.8.55\n      token_env: FAKE_PROMOTE_TOKEN\n")
	writeCLITestFile(t, filepath.Join(home, ".pi/agent/models.json"), fmt.Sprintf(`{"providers":{"lab":{"baseUrl":%q,"models":[{"id":"example/old"}]}}}`, server.URL+"/v1"))
	writeCLITestFile(t, filepath.Join(home, ".pi/agent/settings.json"), `{"defaultProvider":"lab","defaultModel":"example/old"}`)
	t.Setenv("FAKE_PROMOTE_TOKEN", "oma_synthetic_only")
	return home, "../../docs/examples/ai-decisions/deployment.json"
}

func TestPromoteText(t *testing.T) {
	home, file := promoteFixtureCLI(t)
	before := treeOf(t, home)
	out, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run")
	if err != nil {
		t.Fatalf("promote: %v\n%s", err, out)
	}
	// The fingerprint binds the exact config-file bytes, which embed
	// the ephemeral httptest port, so its value cannot be a golden; its
	// format stays asserted, the rest of the text is golden-protected.
	if !regexp.MustCompile(`(?m)^Fingerprint sha256:[a-f0-9]{64}$`).MatchString(out) {
		t.Fatalf("fingerprint format:\n%s", out)
	}
	out = regexp.MustCompile(`(?m)^Fingerprint sha256:[a-f0-9]{64}$`).ReplaceAllString(out, "Fingerprint @FINGERPRINT@")
	textPath := filepath.Join(goldenDir, "ai-gateway-promote.txt")
	if *goldenUpdate {
		if err := os.WriteFile(textPath, []byte(out), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(textPath)
	if err != nil || string(data) != out {
		t.Fatalf("%v %s", err, out)
	}
	if !maps.Equal(before, treeOf(t, home)) {
		t.Fatal("planning wrote state")
	}
}

func TestPromoteJSON(t *testing.T) {
	home, file := promoteFixtureCLI(t)
	out, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run", "--json")
	if err != nil {
		t.Fatalf("promote: %v\n%s", err, out)
	}
	var plan struct {
		Schema     string `json:"schema"`
		Result     string `json:"result"`
		Operations []struct {
			Kind string `json:"kind"`
		} `json:"operations"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Schema != "dot.ai.gateway.promote/v1" || plan.Result != "ready" || plan.Fingerprint == "" || len(plan.Operations) != 2 || plan.Operations[0].Kind != "model-add" || plan.Operations[1].Kind != "client-model" {
		t.Fatalf("%+v", plan)
	}
	if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(plan.Fingerprint) {
		t.Fatalf("fingerprint format: %q", plan.Fingerprint)
	}
	for _, bad := range []string{"oma_synthetic_only", "http://", "https://", home} {
		if strings.Contains(out, bad) {
			t.Fatal("sensitive content exposed")
		}
	}
	for _, want := range []string{"device", "memory", "port", "route", "variant", "occupant", "interruption", "grants nothing"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q", want)
		}
	}
	// A refused call is exit 1 with a refused JSON document.
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "nope", "--deployment", file, "--dry-run", "--json")
	if ErrorExitCode(err) != 1 || !strings.Contains(out, `"result":"refused"`) {
		t.Fatalf("%s %v", out, err)
	}
	// A mode is required.
	if _, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file); err == nil {
		t.Fatal("accepted without a mode")
	}
}

// TestPromoteServingGolden runs the example deployment file that carries
// a serving field, in text and JSON, and protects both outputs.
func TestPromoteServingGolden(t *testing.T) {
	home, _ := promoteFixtureCLI(t)
	file := "../../docs/examples/ai-decisions/deployment-serving.json"
	text, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run")
	if err != nil {
		t.Fatalf("promote: %v\n%s", err, text)
	}
	out := regexp.MustCompile(`(?m)^Fingerprint sha256:[a-f0-9]{64}$`).ReplaceAllString(text, "Fingerprint @FINGERPRINT@")
	textPath := filepath.Join(goldenDir, "ai-gateway-promote-serving.txt")
	if *goldenUpdate {
		if err := os.WriteFile(textPath, []byte(out), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(textPath)
	if err != nil || string(data) != out {
		t.Fatalf("%v\n%s", err, out)
	}
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run", "--json")
	if err != nil {
		t.Fatalf("promote json: %v\n%s", err, out)
	}
	out = regexp.MustCompile(`"fingerprint":"sha256:[a-f0-9]{64}"`).ReplaceAllString(out, `"fingerprint":"sha256:@FINGERPRINT@"`)
	jsonPath := filepath.Join(goldenDir, "ai-gateway-promote-serving.json")
	if *goldenUpdate {
		if err := os.WriteFile(jsonPath, []byte(out), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err = os.ReadFile(jsonPath)
	if err != nil || string(data) != out {
		t.Fatalf("%v\n%s", err, out)
	}
	var plan struct {
		Result               string   `json:"result"`
		Serving              string   `json:"serving"`
		ServingChecksNotDone []string `json:"serving_checks_not_done"`
		ServingReport        *struct {
			Declared     bool   `json:"declared"`
			Verification string `json:"verification"`
			Transition   string `json:"transition"`
			Checks       []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"checks"`
		} `json:"serving_report"`
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Serving != "declared" || plan.ServingReport == nil || !plan.ServingReport.Declared || plan.ServingReport.Transition != "side-by-side" || plan.ServingReport.Verification != "declared, not verified" {
		t.Fatalf("serving report: %+v", plan)
	}
	if len(plan.ServingChecksNotDone) != 0 || len(plan.ServingReport.Checks) != 7 {
		t.Fatalf("checks listed both done and skipped: %+v", plan)
	}
	for _, c := range plan.ServingReport.Checks {
		if c.Status != "ok" {
			t.Errorf("check %s = %s", c.Name, c.Status)
		}
	}
	if !strings.Contains(text, "declared, not verified") {
		t.Errorf("text missing declared wording:\n%s", text)
	}
}

func TestPromotionRefusesServingChange(t *testing.T) {
	home, _ := promoteFixtureCLI(t)
	data, err := os.ReadFile("../../docs/examples/ai-decisions/deployment-serving.json")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "serving.json")
	writeCLITestFile(t, file, strings.Replace(string(data), `"port": 8000`, `"port": 8001`, 1))
	before := treeOf(t, home)
	out, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--confirm", "wrong", "--json")
	if ErrorExitCode(err) != 1 || !strings.Contains(out, `"outcome":"refused"`) || !strings.Contains(out, "serving change") {
		t.Fatal(out, err)
	}
	after := treeOf(t, home)
	for _, name := range []string{".pi/agent/models.json", ".pi/agent/settings.json", ".local/share/dotfiles/ai/promotions.json"} {
		if before[filepath.Join(home, name)] != after[filepath.Join(home, name)] {
			t.Fatal("refusal wrote", name)
		}
	}
}

func TestPromoteEarlyRefusals(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "unreadable.yaml")
	writeCLITestFile(t, config, "[")
	args := []string{"--home", home, "--config", config, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", "missing", "--json"}
	out, _, err := runDotForTest(append(args, "--dry-run=false")...)
	if ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "--dry-run") {
		t.Fatalf("false dry-run reached config: %s %v", out, err)
	}
	out, _, err = runDotForTest(append(args, "--dry-run")...)
	if ErrorExitCode(err) != 1 || !json.Valid([]byte(out)) || !strings.Contains(out, `"decision":"coding-v1"`) || !strings.Contains(out, `"result":"refused"`) || !strings.Contains(out, `"serving":"unread"`) || strings.Contains(out, home) {
		t.Fatalf("config refusal: %s %v", out, err)
	}
}

func TestPromoteGuidance(t *testing.T) {
	cmd, _, err := NewRootCmd("dev", "test").Find([]string{"ai", "gateway", "promote"})
	if err != nil || cmd.Name() != "promote" {
		t.Fatal("cannot find promote", err)
	}
	flags := regexp.MustCompile(`--[a-zA-Z0-9][a-zA-Z0-9-]*`)
	step := regexp.MustCompile(`\. (Check|Choose|Use|Supply|Name|Select|Give|Change|Review|Configure|Inspect|Create|Move|Bind|Correct|Set|Restore|Run) `)
	check := func(t *testing.T, msg string) {
		t.Helper()
		for _, flag := range flags.FindAllString(msg, -1) {
			if cmd.Flag(flag[2:]) == nil {
				t.Errorf("unregistered flag %s in %q", flag, msg)
			}
		}
		if !step.MatchString(msg) {
			t.Errorf("no next step in %q", msg)
		}
	}
	for _, tc := range []struct{ name, want, adopt string }{
		{"historical", "decision is not current", "decision is not current. Choose the current decision or use --observe"},
		{"profile", "selected profile is not current", "selected profile is not current. Review decisions show or use --observe"},
		{"route", "primary has no route", "primary has no route on the bound gateway. Change the binding or use --observe"},
		{"decision", "cannot read decision", ""},
		{"config", "cannot read gateway settings", ""},
		{"file", "cannot open deployment", ""},
		{"invalid", "invalid deployment", ""},
		{"task", "unknown task", ""},
		{"gateway", "unknown gateway", ""},
		{"client", "unknown client", ""},
		{"empty", "empty binding", ""},
		{"scope", "deployment scope mismatch", ""},
		{"duplicate", "duplicate binding", ""},
		{"unsafe", "invalid combo", ""},
		{"combo", "missing-combo", ""},
		{"wildcard", "undetermined", ""},
		{"other", "other-gateway", ""},
		{"token", "no-token", ""},
		{"unconfigured", "not-configured", ""},
		{"unreadable", "config-unreadable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			combos := `{"combos":[]}`
			if tc.name == "wildcard" {
				combos = `{"combos":[{"id":"c","name":"fast","models":[{"id":"s","kind":"provider-wildcard","provider":"gpu","modelPattern":"*"}]}]}`
			}
			home, file := promoteFixtureCombos(t, combos, false)
			id := "coding-v1"
			config := filepath.Join(home, ".config/dotfiles/config.yaml")
			read := func(name string) string {
				data, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			body := read(file)
			switch tc.name {
			case "historical":
				id = "archived"
				src := filepath.Join(home, "old.json")
				writeCLITestFile(t, src, strings.ReplaceAll(read("../../docs/examples/ai-decisions/decision.json"), "coding-v1", id))
				if _, _, err := runDotForTest("--home", home, "ai", "eval", "select", src, "--historical"); err != nil {
					t.Fatal(err)
				}
			case "profile":
				catalog := filepath.Join(home, ".local/share/dotfiles/ai/model-profiles.json")
				if err := os.Rename(catalog, catalog+".away"); err != nil {
					t.Fatal(err)
				}
			case "route":
				writeCLITestFile(t, config, strings.ReplaceAll(read(config), "lab", "spare"))
				body = strings.ReplaceAll(body, "lab", "spare")
			case "decision":
				id = "absent"
			case "config":
				writeCLITestFile(t, config, "[")
			case "invalid":
				body = "{}"
			case "task":
				body = strings.ReplaceAll(body, "coding", "absent")
			case "gateway":
				body = strings.ReplaceAll(body, "lab", "absent")
			case "client":
				body = strings.ReplaceAll(body, "pi", "absent")
			case "empty":
				body = strings.ReplaceAll(body, `["pi"]`, "[]")
			case "scope":
				body = strings.ReplaceAll(body, "example", "other")
			case "duplicate":
				body = strings.Replace(body, "}", `},{"task":"coding","gateway":"lab","clients":["pi"]}`, 1)
			case "unsafe":
				body = strings.ReplaceAll(body, `"clients"`, `"combo":"/private","clients"`)
			case "other":
				writeCLITestFile(t, filepath.Join(home, ".pi/agent/models.json"), `{"providers":{"lab":{"baseUrl":"https://other.invalid/v1","models":[{"id":"example/old"}]}}}`)
			case "combo", "wildcard":
				body = strings.ReplaceAll(body, `"clients"`, `"combo":"fast","clients"`)
			case "token":
				t.Setenv("FAKE_PROMOTE_TOKEN", "")
			case "unconfigured":
				body = strings.ReplaceAll(body, "pi", "qwen")
			case "unreadable":
				writeCLITestFile(t, filepath.Join(home, ".pi/agent/settings.json"), "{")
			}
			file = filepath.Join(home, "bindings.json")
			if tc.name != "file" {
				writeCLITestFile(t, file, body)
			}
			before := treeOf(t, home)
			out, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", id, "--deployment", file, "--dry-run", "--json")
			var plan struct {
				Result, Reason string
				Blockers       []struct{ Code, Message string }
			}
			if ErrorExitCode(err) != 1 || json.Unmarshal([]byte(out), &plan) != nil {
				t.Fatalf("%s %v", out, err)
			}
			if !maps.Equal(before, treeOf(t, home)) {
				t.Fatal("refusal or blocker wrote to home")
			}
			check(t, err.Error())
			found := plan.Result == "refused" && strings.Contains(plan.Reason, tc.want)
			if plan.Result == "refused" {
				check(t, plan.Reason)
			}
			for _, b := range plan.Blockers {
				check(t, b.Message)
				found = found || plan.Result == "blocked" && b.Code == tc.want
			}
			if !found {
				t.Fatalf("want %s in %s", tc.want, out)
			}
			if tc.adopt != "" {
				out, _, err = runDotForTest("--home", home, "ai", "eval", "adopt", id, "--deployment", file, "--dry-run", "--json")
				if err == nil || err.Error() != tc.adopt || !strings.Contains(out, tc.adopt) {
					t.Fatalf("adopt changed: %s %v", out, err)
				}
			}
		})
	}
}

func TestPromoteConfirmPromotionsRollback(t *testing.T) {
	home, file := promoteFixtureCombos(t, `{"combos":[]}`, true)
	for _, args := range [][]string{nil, {"--dry-run", "--confirm"}, {"--dry-run=false", "--confirm"}, {"--confirm=false"}} {
		if _, _, err := runDotForTest(append([]string{"--home", home, "ai", "gateway", "rollback", "id"}, args...)...); err == nil || !strings.Contains(err.Error(), "exactly one") {
			t.Fatal(args, err)
		}
	}
	if _, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run", "--confirm", "sha256:"+strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("both flags: %v", err)
	}
	if _, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--send"); err == nil {
		t.Fatal("--send accepted")
	}
	// Plan, then confirm with the fingerprint.
	out, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run", "--json")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	var plan struct {
		Result      string `json:"result"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil || plan.Result != "ready" || plan.Fingerprint == "" {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--confirm", plan.Fingerprint, "--json")
	if err != nil {
		t.Fatalf("confirm: %v\n%s", err, out)
	}
	var report struct {
		Schema    string `json:"schema"`
		Outcome   string `json:"outcome"`
		Promotion *struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"promotion"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.Schema != "dot.ai.gateway.promotion/v1" || report.Outcome != "applied" || report.Promotion == nil || report.Promotion.State != "applied" {
		t.Fatalf("report: %+v %v", report, err)
	}
	for _, bad := range []string{"oma_synthetic_only", "http://", "https://", home} {
		if strings.Contains(out, bad) {
			t.Fatal("sensitive content exposed")
		}
	}
	promotionGolden(t, "ai-gateway-promote-confirm.json", out)
	// Listing works offline even when settings cannot be loaded.
	out, _, err = runDotForTest("--home", home, "--config", filepath.Join(home, "unavailable"), "ai", "gateway", "promotions", report.Promotion.ID)
	if err != nil {
		t.Fatal(err)
	}
	promotionGolden(t, "ai-gateway-promotions.txt", out)
	// promotions lists the journal newest first.
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "promotions", "--json")
	if err != nil {
		t.Fatalf("promotions: %v\n%s", err, out)
	}
	var doc struct {
		Schema     string `json:"schema"`
		Promotions []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"promotions"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Schema != "dot.ai.gateway.promotions/v1" || len(doc.Promotions) != 1 || doc.Promotions[0].ID != report.Promotion.ID || doc.Promotions[0].State != "applied" {
		t.Fatalf("promotions: %+v %v", doc, err)
	}
	// Check both output formats without writing.
	before := treeOf(t, home)
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "rollback", report.Promotion.ID, "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	promotionGolden(t, "ai-gateway-rollback.txt", out)
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "rollback", report.Promotion.ID, "--dry-run", "--json")
	if err != nil {
		t.Fatalf("rollback dry run: %v\n%s", err, out)
	}
	if !strings.Contains(out, `"outcome":"dry-run"`) {
		t.Fatalf("dry run outcome: %s", out)
	}
	if !maps.Equal(before, treeOf(t, home)) {
		t.Fatal("rollback dry run wrote")
	}
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "rollback", report.Promotion.ID, "--confirm", "--json")
	if err != nil {
		t.Fatalf("rollback confirm: %v\n%s", err, out)
	}
	if !strings.Contains(out, `"outcome":"rolled-back"`) {
		t.Fatalf("rollback outcome: %s", out)
	}
	if data, _ := os.ReadFile(filepath.Join(home, ".pi/agent/settings.json")); !strings.Contains(string(data), "example/old") {
		t.Fatalf("client config not restored: %s", data)
	}
	promotionGolden(t, "ai-gateway-rollback-confirm.json", out)
	// A second confirm reports already rolled back.
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "rollback", report.Promotion.ID, "--confirm", "--json")
	if err == nil || !strings.Contains(out, `"outcome":"refused"`) {
		t.Fatalf("second rollback: %v %s", err, out)
	}
}

// Timestamps, snapshot names, temporary paths and the fake server port
// affect IDs and digests. Keep the field structure and public values.
func promotionGolden(t *testing.T, name, out string) {
	t.Helper()
	out = regexp.MustCompile(`sha256:[a-f0-9]{64}`).ReplaceAllString(out, "sha256:@DIGEST@")
	out = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z`).ReplaceAllString(out, "@TIME@")
	out = regexp.MustCompile(`[0-9]{8}T[0-9]{6}[.][0-9]+Z`).ReplaceAllString(out, "@STAMP@")
	file := filepath.Join(goldenDir, name)
	if *goldenUpdate {
		if err := os.WriteFile(file, []byte(out), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != out {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
}

func TestPromotionApplyText(t *testing.T) {
	home, file := promoteFixtureCombos(t, `{"combos":[]}`, true)
	args := []string{"--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file}
	out, _, err := runDotForTest(append(args, "--dry-run", "--json")...)
	var plan struct{ Fingerprint string }
	if err != nil || json.Unmarshal([]byte(out), &plan) != nil || plan.Fingerprint == "" {
		t.Fatal(err, out)
	}
	out, _, err = runDotForTest(append(args, "--confirm", plan.Fingerprint)...)
	if err != nil {
		t.Fatal(err)
	}
	promotionGolden(t, "ai-gateway-promote-confirm.txt", out)
}

func TestPromoteSend(t *testing.T) {
	for _, tc := range []struct {
		mode, state, code string
		json              bool
	}{
		{"verified", "verified", "", false},
		{"verified JSON", "verified", "", true},
		{"cached", "applied", "cached", true},
		{"unannounced", "applied", "cached", true},
		{"failed", "applied", "http-503", false},
		{"unexpected", "degraded", "served-not-accepted", true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("LAB_INFERENCE_KEY", "synthetic-inference-key")
			home, _ := promoteFixtureServer(t, `{"combos":[]}`, true, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer synthetic-inference-key" {
					t.Error("wrong request key")
				}
				name, usage := "example/model-a", ""
				switch tc.mode {
				case "failed":
					http.Error(w, "private-reply", http.StatusServiceUnavailable)
					return
				case "cached", "unannounced":
					usage = `,"usage":{"prompt_tokens_details":{"cached_tokens":1}}`
				case "unexpected":
					name = "another-model"
				}
				fmt.Fprintf(w, `{"model":%q,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"private-reply"}}]%s}`, name, usage)
			})
			args := []string{"--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", "../../docs/examples/ai-decisions/deployment-send.json"}
			before := treeOf(t, home)
			if _, _, err := runDotForTest(append(args, "--dry-run", "--send")...); ErrorExitCode(err) != 1 || !maps.Equal(before, treeOf(t, home)) {
				t.Fatal("dry run with --send", err)
			}
			out, _, err := runDotForTest(append(args, "--dry-run", "--json")...)
			var plan struct{ Fingerprint string }
			if err != nil || json.Unmarshal([]byte(out), &plan) != nil || plan.Fingerprint == "" {
				t.Fatal(err, out)
			}
			args = append(args, "--confirm", plan.Fingerprint, "--send")
			if tc.json {
				args = append(args, "--json")
			}
			if tc.mode == "unannounced" {
				// The requests follow applied changes, so a lost list of them
				// must show in the report.
				var report bytes.Buffer
				root := NewRootCmd("dev", "test")
				root.SetOut(&report)
				root.SetErr(fullDisk{})
				root.SetArgs(args)
				_ = root.Execute()
				if !strings.Contains(report.String(), tc.state) || !strings.Contains(report.String(), "could not be written to standard error") || !strings.Contains(report.String(), "dot ai gateway promotions") {
					t.Error("lost announcement:", report.String())
				}
				return
			}
			out, stderr, err := runDotForTest(args...)
			if tc.state == "verified" && err != nil || tc.state != "verified" && ErrorExitCode(err) != 1 ||
				!strings.Contains(out, tc.state) || !strings.Contains(out, tc.code) || !strings.Contains(stderr, "Sending 1 model requests:\n  lab example/model-a-gpu0\n") {
				t.Fatal(err, stderr, out)
			}
			for _, bad := range []string{"LAB_INFERENCE_KEY", "synthetic-inference-key", "private-reply", "oma_", "http:", home} {
				if strings.Contains(out+stderr, bad) {
					t.Fatal("private data in output")
				}
			}
			if tc.json {
				var report struct{ Outcome string }
				if json.Unmarshal([]byte(out), &report) != nil || report.Outcome != tc.state {
					t.Fatal("invalid report", out)
				}
			}
			if tc.state == "verified" {
				ext := ".txt"
				if tc.json {
					ext = ".json"
				}
				promotionGolden(t, "ai-gateway-promote-send"+ext, out)
			}
		})
	}
}

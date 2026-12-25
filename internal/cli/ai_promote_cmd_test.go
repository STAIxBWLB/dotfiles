package cli

import (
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		switch r.URL.Path {
		case "/api/settings":
			fmt.Fprint(w, `{}`)
		case "/api/monitoring/health":
			fmt.Fprint(w, `{"version":"3.8.55"}`)
		case "/api/provider-nodes":
			fmt.Fprint(w, `{"nodes":[{"id":"gpu","prefix":"example","type":"openai-compatible","baseUrl":"https://backend.invalid/v1"}],"total":1}`)
		case "/api/providers":
			fmt.Fprint(w, `{"connections":[]}`)
		case "/api/combos":
			fmt.Fprint(w, `{"combos":[]}`)
		case "/api/models":
			fmt.Fprint(w, `{"models":[]}`)
		case "/api/provider-models":
			if r.URL.Query().Get("provider") != "" {
				fmt.Fprint(w, `{"models":[]}`)
			} else {
				fmt.Fprint(w, `{"hiddenModelsByProvider":{}}`)
			}
		default:
			t.Errorf("unexpected GET %s", r.URL.Path)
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
	// A refused call is exit 1 with a refused JSON document.
	out, _, err = runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "nope", "--deployment", file, "--dry-run", "--json")
	if ErrorExitCode(err) != 1 || !strings.Contains(out, `"result":"refused"`) {
		t.Fatalf("%s %v", out, err)
	}
	// --dry-run is required.
	if _, _, err := runDotForTest("--home", home, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file); err == nil {
		t.Fatal("--dry-run not required")
	}
}

func TestPromoteEarlyRefusals(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "unreadable.yaml")
	args := []string{"--home", home, "--config", config, "ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", "missing", "--json"}
	out, _, err := runDotForTest(append(args, "--dry-run=false")...)
	if ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "--dry-run") {
		t.Fatalf("false dry-run reached config: %s %v", out, err)
	}
	out, _, err = runDotForTest(append(args, "--dry-run")...)
	if ErrorExitCode(err) != 1 || !json.Valid([]byte(out)) || !strings.Contains(out, `"result":"refused"`) || strings.Contains(out, home) {
		t.Fatalf("config refusal: %s %v", out, err)
	}
}

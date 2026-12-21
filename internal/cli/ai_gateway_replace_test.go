package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAIGatewayReplaceServerRejectsConflictingFlags(t *testing.T) {
	t.Setenv("DOTFILES_HOME", t.TempDir())
	_, _, err := runDotForTest("ai", "gateway", "replace-server", "node",
		"--url", "https://standby.example/v1", "--drop-from-combos")
	if ErrorExitCode(err) != 2 || !strings.Contains(err.Error(), "url") || !strings.Contains(err.Error(), "drop-from-combos") {
		t.Fatalf("expected both flag names in refusal: %v", err)
	}
}

func TestAIGatewayReplacementDryRunAndGatewayFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("PATH", t.TempDir())
	const token = "oma_management-fixture-secret"
	const agentSecret = "agent-fixture-secret"
	t.Setenv("OMNIROUTE_LAB_TOKEN", token)
	var mutations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/provider-nodes":
			fmt.Fprint(w, `{"nodes":[]}`)
		case "GET /api/providers":
			fmt.Fprint(w, `[]`)
		case "GET /api/combos":
			fmt.Fprint(w, `[{"id":"coding","name":"coding","models":["g/old"],"apiKey":"`+agentSecret+`"}]`)
		case "GET /api/models":
			fmt.Fprint(w, `[{"fullModel":"g/old"},{"fullModel":"g/new"}]`)
		case "PATCH /api/combos/coding":
			mutations.Add(1)
			http.Error(w, agentSecret, http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), fmt.Sprintf(`ai:
  gateways:
    default: lab
    lab:
      url: %s/v1
      version: 3.8.55
      token_env: OMNIROUTE_LAB_TOKEN
`, server.URL))
	qwen := filepath.Join(home, ".qwen/settings.json")
	initial := fmt.Sprintf(`{"model":{"name":"g/old"},"modelProviders":{"openai":[
	  {"id":"g/old","baseUrl":%q,"apiKey":%q},
	  {"id":"g/old","baseUrl":"https://other.example/v1"}
	]}}`, server.URL+"/v1", agentSecret)
	writeCLITestFile(t, qwen, initial)

	for _, dry := range []bool{true, false} {
		args := []string{"ai", "gateway", "replace-model", "g/old", "g/new"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, diag, err := runDotForTest(args...)
		if dry && err != nil || !dry && err == nil {
			t.Fatalf("dry=%v: %v\n%s%s", dry, err, out, diag)
		}
		report := out + diag + fmt.Sprint(err)
		for _, want := range []string{"/model/name", "/modelProviders/openai/0/id", "/api/combos/coding"} {
			if !strings.Contains(report, want) {
				t.Fatalf("dry=%v: missing %s in %s", dry, want, report)
			}
		}
		for _, secret := range []string{token, agentSecret} {
			if strings.Contains(report, secret) {
				t.Fatalf("dry=%v: plan or error leaked a secret", dry)
			}
		}
		if !strings.Contains(report, "Skip qwen "+qwen+" /modelProviders/openai/1/id") {
			t.Fatalf("dry=%v: plan did not name the skipped field: %s", dry, report)
		}
		if got, err := os.ReadFile(qwen); err != nil || string(got) != initial {
			t.Fatalf("dry=%v: gateway failure or plan changed agent config: %v", dry, err)
		}
		if dry {
			if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
				t.Fatalf("dry run created state: %v", err)
			}
		}
	}
	if got := mutations.Load(); got != 1 {
		t.Fatalf("got %d mutations, expected one failing PATCH", got)
	}
	opencode := filepath.Join(home, ".config/opencode/opencode.json")
	source := fmt.Sprintf(`{"model":"gateway/g/old","provider":{"gateway":{"options":{"baseURL":%q},"models":{"g/old":{}}}}}`, server.URL+"/v1")
	writeCLITestFile(t, opencode, source)
	_, _, err := runDotForTest("ai", "gateway", "replace-model", "g/old", "g/new")
	if err == nil || !strings.Contains(err.Error(), "/provider/gateway/models/g~1new") || mutations.Load() != 1 {
		t.Fatalf("undeclared model should refuse before a gateway write: %v, %d mutations", err, mutations.Load())
	}
	if got, err := os.ReadFile(opencode); err != nil || string(got) != source {
		t.Fatalf("refusal changed the OpenCode fixture: %q, %v", got, err)
	}
	dotState := filepath.Join(home, ".local/share/dotfiles/ai/gateway")
	for _, dir := range []string{"backups", "changes"} {
		files, err := filepath.Glob(filepath.Join(dotState, dir, "*.json"))
		if err != nil || len(files) != 1 {
			t.Fatalf("expected one %s file, got %v (%v)", dir, files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{token, agentSecret} {
			if strings.Contains(string(data), secret) {
				t.Fatalf("%s leaked a secret", dir)
			}
		}
	}
}

func TestAIGatewayReplacementAppliesAndProbesNewModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("PATH", t.TempDir())
	const token = "oma_management-fixture-secret"
	const agentSecret = "agent-fixture-secret"
	t.Setenv("OMNIROUTE_LAB_TOKEN", token)
	var switched, probed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			var body struct{ Model string }
			if !switched.Load() || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+agentSecret ||
				json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "g/new" {
				t.Error("expected a probe with the new model and unchanged fixture key after the combo write")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			probed.Store(true)
			fmt.Fprint(w, `{"model":"g/new"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/provider-nodes":
			fmt.Fprint(w, `{"nodes":[]}`)
		case "GET /api/providers":
			fmt.Fprint(w, `[]`)
		case "GET /api/models":
			fmt.Fprint(w, `[{"fullModel":"g/old"},{"fullModel":"g/new"}]`)
		case "GET /api/combos":
			model := "g/old"
			if switched.Load() {
				model = "g/new"
			}
			fmt.Fprintf(w, `[{"id":"coding","name":"coding","models":[%q]}]`, model)
		case "PATCH /api/combos/coding":
			var body struct{ Models []string }
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Models) != 1 || body.Models[0] != "g/new" {
				t.Error("expected the full ordered replacement array")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switched.Store(true)
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), fmt.Sprintf(`ai:
  gateways:
    default: lab
    lab:
      url: %s/v1
      version: 3.8.55
      token_env: OMNIROUTE_LAB_TOKEN
`, server.URL))
	writeCLITestFile(t, filepath.Join(home, ".qwen/settings.json"), fmt.Sprintf(
		`{"model":{"name":"g/old"},"security":{"auth":{"selectedType":"openai"}},"modelProviders":{"openai":[{"id":"g/old","baseUrl":%q,"apiKey":%q}]}}`,
		server.URL+"/v1", agentSecret,
	))
	writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/ai-locations.yaml"), "locations:\n  g/old: Lab\n")
	out, diag, err := runDotForTest("ai", "gateway", "replace-model", "g/old", "g/new", "--name", "New")
	if err != nil || !switched.Load() || !probed.Load() || !strings.Contains(out, "Change record") {
		t.Fatalf("replacement did not complete: %v\n%s%s", err, out, diag)
	}
	if strings.Contains(out, "Probe differs") {
		t.Fatalf("successful probe differed from the plan: %s", out)
	}
	if strings.Contains(out+diag, token) || strings.Contains(out+diag, agentSecret) {
		t.Fatal("replacement output leaked a fixture secret")
	}
	out, diag, err = runDotForTest("ai", "models", "--json")
	if err != nil || !strings.Contains(out, `"location":"Lab"`) || strings.Contains(out, "unmapped") {
		t.Fatalf("new model's probe did not retain its location: %v\n%s%s", err, out, diag)
	}
}

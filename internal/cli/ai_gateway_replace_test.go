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
	configFile := filepath.Join(home, ".config/dotfiles/config.yaml")
	original, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	writeCLITestFile(t, configFile, string(original)+"      onprem_combos: [coding]\n")
	_, _, guardErr := runDotForTest("ai", "gateway", "replace-model", "g/old", "g/new")
	if guardErr == nil || !strings.Contains(guardErr.Error(), "onprem_combos") || mutations.Load() != 0 {
		t.Fatalf("replacement guard: %v", guardErr)
	}
	if data, err := os.ReadFile(qwen); err != nil || string(data) != initial {
		t.Fatal("guard refusal changed client configuration")
	}
	writeCLITestFile(t, configFile, string(original))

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
	_, _, err = runDotForTest("ai", "gateway", "replace-model", "g/old", "g/new")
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

func TestAIGatewayReplacementAppliesServerAndMove(t *testing.T) {
	const managementToken = "oma_management-fixture-secret"
	const agentKey = "agent-fixture-secret"
	const originalNodeURL = "https://node.example/v1"
	const newNodeURL = "https://standby.example/v1"
	for _, tc := range []struct {
		name, action string
		location     bool
	}{
		{name: "server URL", action: "replace-server"},
		{name: "server URL and location", action: "replace-server", location: true},
		{name: "gateway move", action: "move"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("PATH", "/usr/bin:/bin") // The model-state and endpoint locks use ps on macOS.
			t.Setenv("OMNIROUTE_LAB_TOKEN", managementToken)

			var writes, catalogReads, oldProbes, newProbes atomic.Int32
			probe := func(w http.ResponseWriter, r *http.Request, count *atomic.Int32) {
				var body struct{ Model string }
				if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" ||
					r.Header.Get("Authorization") != "Bearer "+agentKey ||
					json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "g1/qwen" {
					t.Error("unexpected inference probe")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				count.Add(1)
				fmt.Fprint(w, `{"model":"g1/qwen"}`)
			}

			oldGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/chat/completions" {
					if oldProbes.Load() > 0 && writes.Load() != 1 {
						t.Error("the agent was probed again before the node write")
					}
					probe(w, r, &oldProbes)
					return
				}
				if r.Header.Get("Authorization") != "Bearer "+managementToken {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /api/provider-nodes":
					nodeURL := originalNodeURL
					if writes.Load() > 0 {
						nodeURL = newNodeURL
					}
					fmt.Fprintf(w, `{"nodes":[{"id":"gpu1","name":"GPU 1","prefix":"g1","baseUrl":%q}],"total":1}`, nodeURL)
				case "GET /api/providers":
					if tc.action == "replace-server" && !tc.location {
						nodeURL := originalNodeURL
						if writes.Load() > 0 {
							nodeURL = newNodeURL
						}
						fmt.Fprintf(w, `[{"id":"leased","provider":"gpu1","isActive":true,"providerSpecificData":{"baseUrl":%q}}]`, nodeURL)
					} else {
						fmt.Fprint(w, `[]`)
					}
				case "GET /api/cli/tokens":
					fmt.Fprint(w, `{"tokens":[]}`)
				case "POST /api/providers/leased/test":
					fmt.Fprint(w, `{"skipped":true}`)
				case "GET /api/combos", "GET /api/provider-models":
					fmt.Fprint(w, `[]`)
				case "GET /api/models":
					catalogReads.Add(1)
					fmt.Fprint(w, `[{"fullModel":"g1/qwen","provider":"gpu1"}]`)
				case "PUT /api/provider-nodes/gpu1":
					var body struct {
						BaseURL string `json:"baseUrl"`
					}
					if catalogReads.Load() < 2 || json.NewDecoder(r.Body).Decode(&body) != nil || body.BaseURL != newNodeURL {
						t.Error("node URL write did not follow the second route plan")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					writes.Add(1)
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(oldGateway.Close)
			newGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				probe(w, r, &newProbes)
			}))
			t.Cleanup(newGateway.Close)

			oldBase, newBase := oldGateway.URL+"/v1", newGateway.URL+"/v1"
			dotConfig := filepath.Join(home, ".config/dotfiles/config.yaml")
			qwen := filepath.Join(home, ".qwen/settings.json")
			locations := filepath.Join(home, ".config/dotfiles/ai-locations.yaml")
			writeCLITestFile(t, dotConfig, fmt.Sprintf("ai:\n  gateways:\n    default: lab\n    lab:\n      url: %s\n      version: 3.8.55\n      token_env: OMNIROUTE_LAB_TOKEN\n", oldBase))
			writeCLITestFile(t, qwen, fmt.Sprintf(
				`{"model":{"name":"g1/qwen"},"security":{"auth":{"selectedType":"openai"}},"modelProviders":{"openai":[{"id":"g1/qwen","baseUrl":%q,"apiKey":%q},{"id":"unused","baseUrl":%q}]}}`,
				oldBase, agentKey, oldBase+"/another"))
			labelKey := "g1/qwen"
			if tc.action == "move" {
				labelKey = oldBase
			}
			writeCLITestFile(t, locations, fmt.Sprintf("locations:\n  %q: Original\n", labelKey))
			if tc.action == "replace-server" {
				// The label is keyed by observed model. Establish that prior
				// observation so the apply can compare the expected location.
				_, _, err := runDotForTest("--home", home, "ai", "models", "--probe")
				if err != nil || oldProbes.Load() != 1 {
					t.Fatalf("could not establish the initial model observation: %v", err)
				}
			}
			args := []string{"--home", home, "ai", "gateway", tc.action}
			if tc.action == "move" {
				args = append(args, "lab", "--url", newBase)
			} else {
				args = append(args, "gpu1", "--url", newNodeURL)
				if tc.location {
					args = append(args, "--location", "Standby")
				}
			}

			out, diag, err := runDotForTest(args...)
			if err != nil || !strings.Contains(out, "Change record") || strings.Contains(out, "Probe differs") {
				t.Fatalf("apply or probe did not match the plan: %v\n%s%s", err, out, diag)
			}
			if tc.action == "replace-server" && !tc.location && !strings.Contains(out, skippedTestNote) {
				t.Fatal("replacement omitted skipped connection reason or retest command")
			}
			files, err := filepath.Glob(filepath.Join(home, ".local/share/dotfiles/ai/gateway/changes", "*.json"))
			if err != nil || len(files) != 1 {
				t.Fatalf("expected one change record: %v, %v", files, err)
			}
			read := func(path string) string {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			record := read(files[0])
			var change struct {
				Action    string
				Completed bool
				Backups   []string
			}
			if json.Unmarshal([]byte(record), &change) != nil || change.Action != tc.action ||
				!change.Completed || len(change.Backups) == 0 {
				t.Fatal("change record does not describe a completed apply with backups")
			}
			if observed := out + diag + record; strings.Contains(observed, managementToken) || strings.Contains(observed, agentKey) {
				t.Fatal("apply output or change record leaked a fixture credential")
			}
			if tc.action == "move" {
				if oldProbes.Load() != 0 || newProbes.Load() != 1 || writes.Load() != 0 || catalogReads.Load() != 0 ||
					!strings.Contains(read(dotConfig), "url: "+newBase) ||
					!strings.Contains(read(qwen), fmt.Sprintf(`"baseUrl":%q`, newBase)) ||
					!strings.Contains(read(qwen), fmt.Sprintf(`"baseUrl":%q`, oldBase+"/another")) ||
					!strings.Contains(read(locations), newBase) || strings.Contains(read(locations), oldBase) {
					t.Fatal("move did not rewrite and probe the exact endpoint while preserving the prefix-sharing entry")
				}
			} else {
				wantLabel := "Original"
				if tc.location {
					wantLabel = "Standby"
				}
				if catalogReads.Load() < 2 || writes.Load() != 1 || oldProbes.Load() != 2 ||
					!strings.Contains(read(locations), wantLabel) {
					t.Fatal("server replacement did not re-plan, apply and probe the requested change")
				}
			}
		})
	}
}

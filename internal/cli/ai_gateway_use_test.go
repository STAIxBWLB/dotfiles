package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
)

func TestAIGatewayUsePublishesAndMoveRefreshesEndpoint(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PATH", t.TempDir()+":/bin:/usr/bin")
	const key, token, header = "fixture-agent-key-value", "fixture-management-token-value", "fixture-header-value"
	t.Setenv("OMNIROUTE_LOCAL_TOKEN", token)
	var health, probes atomic.Int32
	serve := func() *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "GET /api/monitoring/health":
				if r.Header.Get("Authorization") != "" {
					t.Error("use attached credentials to the anonymous health request")
				}
				health.Add(1)
				fmt.Fprint(w, `{"status":"healthy"}`)
			case "POST /v1/chat/completions", "POST /chat/completions":
				if r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("agent probe did not retain the configured key")
				}
				probes.Add(1)
				fmt.Fprint(w, `{"model":"coding"}`)
			default:
				t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		return server
	}
	target, next := serve(), serve()
	const old, alternate = "https://lab.example/v1", "https://alt.example/v1"
	cfg := filepath.Join(home, ".config/dotfiles/config.yaml")
	writeCLITestFile(t, cfg, fmt.Sprintf(`ai:
  gateways:
    default: lab
    fallback: [lab]
    lab:
      url: %s
      alt_urls: [%s]
      version: 3.8.53
    local:
      url: %s/v1
      version: 3.8.53
      token_env: OMNIROUTE_LOCAL_TOKEN
`, old, alternate, target.URL))
	qwen := filepath.Join(home, ".qwen/settings.json")
	initial := fmt.Sprintf(`{"model":{"name":"coding"},"security":{"auth":{"selectedType":"openai"}},
 "modelProviders":{"openai":[{"id":"coding","baseUrl":%q,"apiKey":%q},{"id":"unused","baseUrl":%q}]}}`, alternate, key, old+"/other")
	writeCLITestFile(t, qwen, initial)
	// The extra OpenCode connection has no selected model and is never probed.
	openCode := filepath.Join(home, ".config/opencode/opencode.json")
	writeCLITestFile(t, openCode, fmt.Sprintf(`{"provider":{"lab":{"options":{"baseURL":%q,"headers":{"X-Fixture":%q}}}}}`, old, header))
	before := treeOf(t, home)
	run := func(args ...string) string {
		t.Helper()
		out, diag, err := runDotForTest(append([]string{"ai", "gateway"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v\n%s%s", args, err, out, diag)
		}
		for _, secret := range []string{key, token, header} {
			if strings.Contains(out+diag, secret) {
				t.Fatalf("%v exposed a fixture credential", args)
			}
		}
		return out
	}
	out := run("use", "local", "--dry-run", "--json")
	var plan gatewayUseReport
	if err := json.Unmarshal([]byte(out), &plan); err != nil || !plan.DryRun || len(plan.Edits) != 2 ||
		len(plan.Unknown) != 1 || len(plan.KeyReferences) != 2 || plan.Edits[0].Old != alternate {
		t.Fatalf("wrong switch preview: %s, %v", out, err)
	}
	if health.Load() != 1 || probes.Load() != 0 || !maps.Equal(before, treeOf(t, home)) {
		t.Fatal("preview modified fixture files or ran a model probe")
	}
	run("use", "local", "--json")
	if probes.Load() != 1 || health.Load() != 2 {
		t.Fatalf("health=%d, model probes=%d after switch", health.Load(), probes.Load())
	}
	recordPath := filepath.Join(home, ".local/share/dotfiles/ai/gateway/endpoint.json")
	verifyEndpoint := func(primary string, flags ...string) {
		t.Helper()
		out := run(append([]string{"endpoint", "--json"}, flags...)...)
		var record aigateway.EndpointRecord
		if err := json.Unmarshal([]byte(out), &record); err != nil || record.Gateway != "local" ||
			!slices.Equal(record.URLs, []string{primary, old, alternate}) {
			t.Fatalf("wrong endpoint record: %s, %v", out, err)
		}
		raw, err := os.ReadFile(recordPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{key, token, header} {
			if strings.Contains(string(raw), secret) {
				t.Fatal("endpoint record leaked a fixture credential")
			}
		}
	}
	verifyEndpoint(target.URL + "/v1")
	run("move", "local", "--url", next.URL)
	verifyEndpoint(next.URL + "/v1")
	if err := os.Remove(recordPath); err != nil {
		t.Fatal(err)
	}
	verifyEndpoint(next.URL+"/v1", "--write")
	patched, err := os.ReadFile(qwen)
	if err != nil || string(patched) != strings.Replace(initial, alternate, next.URL, 1) {
		t.Fatalf("unexpected Qwen edits after switch and move: %s, %v", patched, err)
	}
	records, err := filepath.Glob(filepath.Join(filepath.Dir(recordPath), "changes", "*.json"))
	if err != nil || len(records) != 2 {
		t.Fatalf("expected use and move change records: %v, %v", records, err)
	}
	for _, path := range records {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{key, token, header} {
			if strings.Contains(string(data), secret) {
				t.Fatal("change record leaked a fixture credential")
			}
		}
		var change struct {
			Action  string   `json:"action"`
			Backups []string `json:"backups"`
		}
		if err := json.Unmarshal(data, &change); err != nil {
			t.Fatal(err)
		}
		for _, configPath := range []string{qwen, openCode} {
			targetPath, err := filepath.EvalSymlinks(configPath)
			if err != nil {
				t.Fatal(err)
			}
			index := slices.IndexFunc(change.Backups, func(backup string) bool {
				return strings.HasPrefix(backup, targetPath+".bak-")
			})
			if index < 0 {
				t.Fatalf("%s did not record a recovery copy for %s", change.Action, configPath)
			}
			info, err := os.Lstat(change.Backups[index])
			if err != nil {
				t.Fatal(err)
			}
			if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
				t.Errorf("%s recovery copy for %s has mode %v, want a regular 0600 file", change.Action, configPath, info.Mode())
			}
		}
	}
}

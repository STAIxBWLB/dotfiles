package aigateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestGatewayUseRefusalAndFileDriftPreserveSelection(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != healthPath || req.Header.Get("Authorization") != "" {
			t.Errorf("unexpected use health query: %s %s", req.Method, req.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	m.healthClient = healthHTTP
	settings := config.GatewaysConfig{Default: "lab", Fallback: []string{"lab"}, Entries: map[string]config.GatewayConfig{
		"lab": entry, "local": {URL: server.URL + "/v1", Version: entry.Version},
	}}
	if _, err := m.RefreshEndpoint(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.home, ".qwen/settings.json")
	source := `{"model":{"name":"coding","baseUrl":"` + entry.URL + `"}}`
	put(t, path, source, 0600)
	opts := aimodels.Options{Home: m.home}
	env := func(string) string { return "" }
	endpoint := filepath.Join(m.home, endpointFile)
	before := load(t, endpoint)
	if _, err := m.PlanUse(t.Context(), settings, "local", opts, env, false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("unhealthy target did not refuse: %v", err)
	}
	plan, err := m.PlanUse(t.Context(), settings, "local", opts, env, true)
	if err != nil || len(plan.Edits) != 1 || load(t, path) != source {
		t.Fatalf("forced plan: %+v, %v", plan.Edits, err)
	}
	put(t, path, source+"\n", 0600)
	if _, err := m.ApplyUse(t.Context(), plan); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("stale config was not refused with its path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.home, stateFile)); !os.IsNotExist(err) || load(t, endpoint) != before {
		t.Fatal("file refusal changed the endpoint or host state")
	}
}

func TestGatewayUseKeepsChoiceIfEndpointFails(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	const nextURL = "https://next.example/v1"
	settings := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{
		"lab": entry, "next": {URL: nextURL, Version: entry.Version},
	}}
	if err := m.writeState(hostState{Use: "lab"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.home, ".qwen/settings.json")
	put(t, path, `{"model":{"name":"coding","baseUrl":"`+entry.URL+`"}}`, 0600)
	opts := aimodels.Options{Home: m.home}
	env := func(string) string { return "" }
	plan, err := m.PlanUse(t.Context(), settings, "next", opts, env, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(m.home, endpointFile), 0700); err != nil {
		t.Fatal(err)
	}
	result, err := m.ApplyUse(t.Context(), plan)
	if err == nil || !strings.Contains(err.Error(), "dot ai gateway endpoint --write") {
		t.Fatalf("expected endpoint write failure: %v", err)
	}
	state, err := m.readState()
	if err != nil || state.Use != "next" || !strings.Contains(load(t, path), nextURL) {
		t.Errorf("endpoint failure left configs and host choice inconsistent: %+v, %v", state, err)
	}
	var change struct {
		Completed      bool   `json:"completed"`
		IncompleteStep string `json:"incomplete_step"`
	}
	if err := json.Unmarshal([]byte(load(t, result.Record)), &change); err != nil || change.Completed || change.IncompleteStep != "endpoint" {
		t.Errorf("wrong change record for failed endpoint publication: %+v, %v", change, err)
	}
	if err := os.Remove(filepath.Join(m.home, endpointFile)); err != nil {
		t.Fatal(err)
	}
	if record, err := m.RefreshEndpoint(t.Context(), settings); err != nil || record.Gateway != "next" || len(record.URLs) != 1 || record.URLs[0] != nextURL {
		t.Errorf("endpoint --write did not republish the chosen gateway: %+v, %v", record, err)
	}
}

func TestGatewayUseWritesAreDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "BOUNDARIES.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(raw), "- `dot ai gateway use`")
	if !found {
		t.Fatal("BOUNDARIES.md has no gateway use entry")
	}
	entry, _, _ := strings.Cut(section, "\n- ")
	for _, field := range []string{"`model.baseUrl`", "`baseUrl`", "pi provider/model", "`base_url`", "`options.baseURL`", "`state.json`", "`endpoint.json`"} {
		if !strings.Contains(entry, field) {
			t.Errorf("gateway use boundary omits %s", field)
		}
	}
}

package aigateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// hookContext runs hook at the first Done call, which use makes while it waits
// for the directory lock of an agent config.
type hookContext struct {
	context.Context
	hook func()
}

func (c *hookContext) Done() <-chan struct{} {
	if hook := c.hook; hook != nil {
		c.hook = nil
		hook()
	}
	return c.Context.Done()
}

// slots.maintenance=2 admits a setup beside use, so the fixture always grants
// admission. Both write state.json, so the change lock must keep them apart.
func TestGatewayUseExcludesSetup(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	settings := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{
		"lab": entry, "next": {URL: "https://next.example/v1", Version: entry.Version},
	}}
	if _, err := m.Setup(t.Context(), "lab", entry, "127.0.0.1", false); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(m.home, ".qwen/settings.json"), `{"model":{"name":"coding","baseUrl":"`+entry.URL+`"}}`, 0600)
	plan, err := m.PlanUse(t.Context(), settings, "next", aimodels.Options{Home: m.home}, func(string) string { return "" }, true)
	if err != nil || len(plan.Edits) != 1 {
		t.Fatalf("plan: %+v, %v", plan.Edits, err)
	}
	tree := func() string {
		var all strings.Builder
		if err := filepath.WalkDir(m.home, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				all.WriteString(path + "\n" + load(t, path) + "\n")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return all.String()
	}
	busy := func(err error) bool { return err != nil && strings.Contains(err.Error(), "Retry when it has finished") }

	release, err := m.acquireChange(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before := tree()
	if _, err := m.ApplyUse(t.Context(), plan); !busy(err) || tree() != before {
		t.Errorf("use must refuse during a setup and write nothing: %v", err)
	}
	release()

	dir, err := os.Open(filepath.Join(m.home, ".qwen"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	tried := false
	ctx := &hookContext{Context: t.Context()}
	ctx.hook = func() {
		tried = true
		defer dir.Close()
		if _, err := m.Setup(t.Context(), "lab", entry, "192.0.2.10", false); !busy(err) {
			t.Errorf("setup must refuse while use is at work: %v", err)
		}
	}
	if _, err := m.ApplyUse(ctx, plan); err != nil || !tried {
		t.Fatalf("use: tried %v, %v", tried, err)
	}
	if state, err := m.readState(); err != nil || state.Use != "next" || state.Listen != "127.0.0.1" {
		t.Errorf("state after use: %+v, %v", state, err)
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

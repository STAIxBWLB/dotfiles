package aideploy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// promoteFake is a stateful GET-only gateway: the plan may read, never
// write. It reports one node (gpu, prefix "<gateway>"), one combo
// "fast" and no manual models.
type promoteFake struct {
	name       string
	prefix     string
	comboSteps []any
	models     []string
	manual     map[string][]map[string]any
	server     *httptest.Server
}

func (f *promoteFake) start(t *testing.T) string {
	t.Helper()
	f.manual = map[string][]map[string]any{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("%s: non-GET request %s %s", f.name, r.Method, r.URL.Path)
			http.Error(w, "no writes", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/api/settings":
			fmt.Fprint(w, `{}`)
		case "/api/monitoring/health":
			fmt.Fprint(w, `{"version":"3.8.55"}`)
		case "/api/providers":
			fmt.Fprint(w, `{"connections":[]}`)
		case "/api/provider-nodes":
			fmt.Fprintf(w, `{"nodes":[{"id":"gpu","prefix":%q,"type":"openai-compatible","baseUrl":"https://backend.invalid/v1"}],"total":1}`, f.prefix)
		case "/api/combos":
			rows, _ := json.Marshal([]any{map[string]any{"id": "c", "name": "fast", "models": f.comboSteps}})
			fmt.Fprintf(w, `{"combos":%s}`, rows)
		case "/api/models":
			listed := f.models
			if len(listed) == 0 {
				listed = []string{"gpu/model"}
			}
			var rows []any
			for _, full := range listed {
				_, bare, _ := strings.Cut(full, "/")
				rows = append(rows, map[string]any{"provider": "gpu", "fullModel": full, "model": bare})
			}
			data, _ := json.Marshal(rows)
			fmt.Fprintf(w, `{"models":%s}`, data)
		case "/api/provider-models":
			rows := f.manual[r.URL.Query().Get("provider")]
			if rows == nil {
				rows = []map[string]any{}
			}
			data, _ := json.Marshal(rows)
			fmt.Fprintf(w, `{"models":%s,"hiddenModelsByProvider":{}}`, data)
		default:
			t.Errorf("%s: unexpected GET %s", f.name, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f.server.URL + "/v1"
}

// promoteFixture builds a store with two gateways on one shared backend
// shape, a decision, and a deployment binding one agent per gateway.
// eastCombo binds east's combo "fast"; a combo-less east binding keeps
// the model-add case reachable, since combo-first needs its first target
// listed.
func promoteFixture(t *testing.T, eastCombo bool) (Store, string, string, map[string]*promoteFake) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("LAB_TOKEN", "oma_fixture_promote")
	east := &promoteFake{name: "east", prefix: "east", comboSteps: []any{map[string]any{"kind": "model", "id": "s", "model": "east/model"}}}
	west := &promoteFake{name: "west", prefix: "west", comboSteps: []any{map[string]any{"kind": "model", "id": "s", "model": "west/model"}}}
	entries := map[string]config.GatewayConfig{
		"east": {URL: east.start(t), Version: "3.8.55", TokenEnv: "LAB_TOKEN"},
		"west": {URL: west.start(t), Version: "3.8.55", TokenEnv: "LAB_TOKEN"},
	}
	write := func(name, data string) string {
		file := filepath.Join(home, name)
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	profiles, err := os.ReadFile("../../docs/examples/model-profiles/profiles.json")
	if err != nil {
		t.Fatal(err)
	}
	decision, err := os.ReadFile("../../docs/examples/ai-decisions/decision.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc aiprofiles.Document
	if err = json.Unmarshal(profiles, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Profiles[0].Routes = nil
	doc.Profiles[0].Variant = &aiprofiles.Variant{ContextTokens: new(int64(131072))}
	for _, g := range []string{"east", "west"} {
		doc.Profiles[0].Routes = append(doc.Profiles[0].Routes, aiprofiles.Route{Gateway: g, Model: g + "/model", Fallback: "none"})
	}
	marshal := func(v any) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if _, err = aiprofiles.NewCatalog(home).Import(write("profiles", marshal(doc)), false); err != nil {
		t.Fatal(err)
	}
	var d aidecisions.Decision
	if err = json.Unmarshal(decision, &d); err != nil {
		t.Fatal(err)
	}
	d.Choices[0].Primary.Routes = []aidecisions.Route{
		{Gateway: "east", Model: "east/model"},
		{Gateway: "west", Model: "west/model"},
	}
	d.Choices[0].Primary.Variant = &aiprofiles.Variant{ContextTokens: new(int64(131072))}
	ds := aidecisions.Store{Home: home}
	if _, err = ds.Select(write("decision", marshal(d)), false, false); err != nil {
		t.Fatal(err)
	}
	eastBinding := binding{Task: "coding", Gateway: "east", Clients: []string{"qwen"}}
	if eastCombo {
		eastBinding.Combo = "fast"
	}
	deployment := write("deployment", marshal(deployment{
		Schema: "dot.ai.deployment/v1", Scope: d.Scope,
		Bindings: []binding{
			eastBinding,
			{Task: "coding", Gateway: "west", Combo: "fast", Clients: []string{"pi"}},
		},
	}))
	s := Store{Home: home, Gateways: config.GatewaysConfig{Entries: entries}, Getenv: func(string) string { return "" }, Manager: aigateway.New(home, "linux", true)}
	return s, d.ID, deployment, map[string]*promoteFake{"east": east, "west": west}
}

func writeAgentConfig(t *testing.T, home, rel, body string) {
	t.Helper()
	file := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPromoteReady(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, false)
	home := s.Home
	eastURL := s.Gateways.Entries["east"].URL
	westURL := s.Gateways.Entries["west"].URL
	// qwen requests an old model on east; pi already requests fast on west.
	writeAgentConfig(t, home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"east/old"},"modelProviders":{"openai":[{"id":"east/old","baseUrl":%q}]}}`, eastURL))
	writeAgentConfig(t, home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, westURL))
	writeAgentConfig(t, home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
	// east lists only gpu/other, so east/model is not-listed and the
	// prefix "east" still names the node it can be added to.
	fakes["east"].models = []string{"gpu/other"}
	opts := PlanOptions{Decision: id, Deployment: file, Models: aimodels.Options{Home: home, LocationFile: filepath.Join(home, "locations.yaml")}, Getenv: func(string) string { return "" }}
	p1, err := s.PlanPromotion(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if p1.Result != "ready" || len(p1.Blockers) != 0 {
		t.Fatalf("plan: %+v", p1)
	}
	kinds := []string{}
	for _, op := range p1.Operations {
		kinds = append(kinds, op.Kind)
	}
	if !slices.Equal(kinds, []string{"model-add", "client-model"}) {
		t.Fatalf("operations in order: %v", kinds)
	}
	if p1.Operations[0].Gateway != "east" || p1.Operations[0].Object != "east/model" || p1.Operations[0].Context != 131072 {
		t.Fatalf("model-add: %+v", p1.Operations[0])
	}
	if p1.Operations[1].Gateway != "east" || p1.Operations[1].Object != "qwen" {
		t.Fatalf("client-model: %+v", p1.Operations[1])
	}
	if p1.Fingerprint == "" || strings.Contains(p1.Fingerprint, "/") {
		t.Fatalf("fingerprint: %q", p1.Fingerprint)
	}
	// A second run on the same state has the same fingerprint.
	p2, err := s.PlanPromotion(t.Context(), opts)
	if err != nil || p2.Fingerprint != p1.Fingerprint {
		t.Fatalf("fingerprint not stable: %q vs %q (%v)", p1.Fingerprint, p2.Fingerprint, err)
	}
	// The home is byte-identical after planning.
	for _, rel := range []string{".qwen/settings.json", ".pi/agent/models.json", ".pi/agent/settings.json"} {
		if got := mustRead(t, filepath.Join(home, rel)); strings.Contains(got, "east/model") && rel == ".qwen/settings.json" {
			t.Fatalf("planning wrote %s", rel)
		}
	}
}

func mustRead(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPromoteBlockedUnknownNode(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, false)
	// The node owns prefix "other", so east/model is not listed and no
	// known node can add it.
	fakes["east"].prefix = "other"
	home := s.Home
	writeAgentConfig(t, home, ".qwen/settings.json", `{"model":{"name":"east/model"}}`)
	opts := PlanOptions{Decision: id, Deployment: file, Models: aimodels.Options{Home: home, LocationFile: filepath.Join(home, "locations.yaml")}, Getenv: func(string) string { return "" }}
	p, err := s.PlanPromotion(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if p.Result != "blocked" || p.Fingerprint != "" {
		t.Fatalf("plan: %+v", p)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "unknown-node" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteNothingToDo(t *testing.T) {
	s, id, file, _ := promoteFixture(t, true)
	home := s.Home
	eastURL := s.Gateways.Entries["east"].URL
	westURL := s.Gateways.Entries["west"].URL
	writeAgentConfig(t, home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"fast"},"modelProviders":{"openai":[{"id":"fast","baseUrl":%q}]}}`, eastURL))
	writeAgentConfig(t, home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, westURL))
	writeAgentConfig(t, home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
	opts := PlanOptions{Decision: id, Deployment: file, Models: aimodels.Options{Home: home, LocationFile: filepath.Join(home, "locations.yaml")}, Getenv: func(string) string { return "" }}
	p, err := s.PlanPromotion(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if p.Result != "nothing-to-do" || len(p.Operations) != 0 || len(p.Blockers) != 0 || p.Fingerprint != "" {
		t.Fatalf("plan: %+v", p)
	}
}

package aideploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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
	noCombos   bool
	extraCombo string
	nodeLabel  string
	nodeID     string
	secondNode bool
	active     bool
	models     []string
	manual     map[string][]map[string]any
	server     *httptest.Server
	applying   atomic.Bool
	writes     atomic.Int32
	failure    atomic.Value // string
	afterWrite func()
	onCommit   func()
	post       func(http.ResponseWriter, *http.Request, string)
}

func (f *promoteFake) start(t *testing.T) string {
	t.Helper()
	f.manual = map[string][]map[string]any{}
	f.nodeID = "gpu"
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" && f.post != nil {
			f.post(w, r, f.name)
			return
		}
		// Only the explicit writer phase of the round trip permits mutations.
		if f.applying.Load() && r.Method != http.MethodGet {
			f.writes.Add(1)
			if f.afterWrite != nil {
				f.afterWrite()
			}
			switch f.failure.Load() {
			case "forbidden":
				http.Error(w, "oma_private", http.StatusForbidden)
				return
			case "refused":
				w.WriteHeader(400)
				return
			case "uncertain":
				w.WriteHeader(500)
				return
			case "differs":
				fmt.Fprint(w, "{}")
				return
			case "applied":
				w.WriteHeader(500)
			}
			switch r.Method + " " + r.URL.Path {
			case "POST /api/provider-models":
				var req struct {
					Provider, ModelID string
					Context           int `json:"max_input_tokens"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				f.manual[req.Provider] = append(f.manual[req.Provider], map[string]any{"id": req.ModelID, "inputTokenLimit": req.Context})
				f.models = append(f.models, f.prefix+"/"+req.ModelID)
				fmt.Fprint(w, `{}`)
				return
			case "PATCH /api/combos/c":
				var req struct{ Models []any }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				f.comboSteps = req.Models
				if f.onCommit != nil {
					f.onCommit()
				}
				fmt.Fprint(w, `{}`)
				return
			}
		}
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
			fmt.Fprintf(w, `{"connections":[{"id":"conn","provider":"gpu","isActive":%t}]}`, f.active)
		case "/api/provider-nodes":
			if f.secondNode {
				fmt.Fprint(w, `{"nodes":[{"id":"gpu","prefix":"east","type":"openai-compatible","baseUrl":"https://backend.invalid/v1"},{"id":"gpu2","prefix":"aux","type":"openai-compatible","baseUrl":"https://other.invalid/v1"}],"total":2}`)
				return
			}
			fmt.Fprintf(w, `{"nodes":[{"id":%q,"name":%q,"prefix":%q,"type":"openai-compatible","baseUrl":"https://backend.invalid/v1"}],"total":1}`, f.nodeID, f.nodeLabel, f.prefix)
		case "/api/combos":
			if f.noCombos {
				fmt.Fprint(w, `{"combos":[]}`)
				break
			}
			combos := []map[string]any{{"id": "c", "name": "fast", "models": f.comboSteps}}
			if f.extraCombo != "" {
				combos = append(combos, map[string]any{"id": "other", "name": f.extraCombo, "models": []string{"east/model"}})
			}
			rows, _ := json.Marshal(combos)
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
	return promoteFixtureFallback(t, eastCombo, false)
}

func promoteFixtureFallback(t *testing.T, eastCombo, fallback bool) (Store, string, string, map[string]*promoteFake) {
	return promoteFixtureRoute(t, eastCombo, fallback, "east/model")
}

func promoteFixtureRoute(t *testing.T, eastCombo, fallback bool, eastModel string, extra ...string) (Store, string, string, map[string]*promoteFake) {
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
	doc.Profiles[0].Variant = &aiprofiles.Variant{ContextTokens: new(int64(131072))}
	doc.Profiles[0].Routes = []aiprofiles.Route{{Gateway: "east", Model: eastModel, Fallback: "none"}, {Gateway: "west", Model: "west/model", Fallback: "none"}}
	for _, model := range extra {
		if model != eastModel {
			doc.Profiles[0].Routes = append(doc.Profiles[0].Routes, aiprofiles.Route{Gateway: "east", Model: model, Fallback: "none"})
		}
	}
	if fallback {
		second := doc.Profiles[0]
		second.ID = "fallback-profile"
		second.Routes = []aiprofiles.Route{{Gateway: "east", Model: "east/model", Fallback: "none"}}
		second.Provenance = nil
		second.Variant = nil
		second.Aliases = nil
		doc.Profiles = append(doc.Profiles, second)
	}
	marshal := func(v any) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if res, err := aiprofiles.NewCatalog(home).Import(write("profiles", marshal(doc)), false); err != nil {
		t.Fatalf("import: %v %+v", err, res)
	}
	var d aidecisions.Decision
	if err = json.Unmarshal(decision, &d); err != nil {
		t.Fatal(err)
	}
	d.Choices[0].Primary.Routes = []aidecisions.Route{
		{Gateway: "east", Model: eastModel},
		{Gateway: "west", Model: "west/model"},
	}
	d.Choices[0].Primary.Variant = &aiprofiles.Variant{ContextTokens: new(int64(131072))}
	if fallback {
		d.Choices[0].Fallbacks = []aidecisions.Selection{{Profile: "fallback-profile", Routes: []aidecisions.Route{{Gateway: "east", Model: "east/model"}}}}
		d.Choices[0].Exceptions = append(d.Choices[0].Exceptions, aidecisions.Exception{Profile: "fallback-profile", Code: "no-evidence", Reason: "no run"})
	}
	for _, model := range extra {
		if model != eastModel {
			d.Choices[0].Primary.Routes = append(d.Choices[0].Primary.Routes, aidecisions.Route{Gateway: "east", Model: model})
		}
	}
	if slices.Contains(extra, eastModel) {
		review := d.Choices[0]
		review.Task = "review"
		d.Choices = append(d.Choices, review)
	}
	ds := aidecisions.Store{Home: home}
	if _, err = ds.Select(write("decision", marshal(d)), false, false); err != nil {
		t.Fatal(err)
	}
	eastBinding := binding{Task: "coding", Gateway: "east", Clients: []string{"qwen"}}
	if eastCombo {
		eastBinding.Combo = "fast"
	}
	bindings := []binding{eastBinding, {Task: "coding", Gateway: "west", Combo: "fast", Clients: []string{"pi"}}}
	if slices.Contains(extra, eastModel) {
		review := eastBinding
		review.Task = "review"
		bindings = append(bindings, review)
	}
	deployment := write("deployment", marshal(deployment{
		Schema: "dot.ai.deployment/v1", Scope: d.Scope,
		Bindings: bindings,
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
	fingerprint := func() string {
		t.Helper()
		p, err := s.PlanPromotion(t.Context(), opts)
		if err != nil || p.Result != "ready" || p.Fingerprint == "" {
			t.Fatalf("plan: %+v %v", p, err)
		}
		return p.Fingerprint
	}
	eastFake := fakes["east"]
	eastFake.nodeLabel = "changed"
	if fingerprint() == p1.Fingerprint {
		t.Fatal("node change ignored")
	}
	eastFake.nodeLabel = ""
	eastFake.manual["gpu"] = []map[string]any{{"id": "other"}}
	if fingerprint() == p1.Fingerprint {
		t.Fatal("manual models ignored")
	}
	delete(eastFake.manual, "gpu")
	eastFake.active = true
	eastFake.models = []string{"gpu/another"}
	eastFake.extraCombo = "spare"
	writeAgentConfig(t, s.Home, ".jcode/config.toml", fmt.Sprintf("[provider]\ndefault_provider='g'\ndefault_model='east/model'\n[providers.g]\nbase_url=%q\n", eastURL))
	if fingerprint() != p1.Fingerprint {
		t.Fatal("unbound inventory or connection health changed fingerprint")
	}
	// The home is byte-identical after planning.
	for _, rel := range []string{".qwen/settings.json", ".pi/agent/models.json", ".pi/agent/settings.json"} {
		if got := mustRead(t, filepath.Join(home, rel)); strings.Contains(got, "east/model") && rel == ".qwen/settings.json" {
			t.Fatalf("planning wrote %s", rel)
		}
	}
}

// rewriteDeploymentServing rewrites the fixture deployment file with a
// serving field, keeping the original bindings.
func rewriteDeploymentServing(t *testing.T, file string, serving *Serving) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var d deployment
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	d.Serving = serving
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, out, 0600); err != nil {
		t.Fatal(err)
	}
}

func servingFixture(t *testing.T) (Store, string, string) {
	t.Helper()
	s, id, file, _ := promoteFixture(t, false)
	state := servingState{State: "running", Revision: "r1", Quantization: "q4", ContextTokens: ptr(131072), Port: ptr(8000), Memory: []servingMemoryUse{{Device: "gpu0", Bytes: ptr(50)}}}
	serving := &Serving{
		Transition: "side-by-side",
		Hosts:      []servingHost{{Host: "host-a", Devices: []servingDevice{{Device: "gpu0", MemoryBytes: ptr(100), Allowed: boolPtr(true)}}}},
		Services: []servingService{{
			Service: "svc-a", Host: "host-a",
			Routes: []servingRoute{{Gateway: "east", Model: "east/model"}, {Gateway: "west", Model: "west/model"}},
			Before: state, After: state,
		}},
	}
	rewriteDeploymentServing(t, file, serving)
	return s, id, file
}

func TestPromoteServingChange(t *testing.T) {
	s, id, file := servingFixture(t)
	home := s.Home
	eastURL := s.Gateways.Entries["east"].URL
	westURL := s.Gateways.Entries["west"].URL
	writeAgentConfig(t, home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"east/old"},"modelProviders":{"openai":[{"id":"east/old","baseUrl":%q}]}}`, eastURL))
	writeAgentConfig(t, home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, westURL))
	writeAgentConfig(t, home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
	p, err := s.PlanPromotion(t.Context(), planOpts(home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if p.Serving != "declared" || p.ServingReport == nil {
		t.Fatalf("serving report: %+v", p)
	}
	if p.Result != "ready" || p.ServingReport.Transition != "side-by-side" || len(p.ServingReport.Changes) != 0 || p.Fingerprint == "" {
		t.Fatalf("equal before/after should be ready: %+v", p)
	}
	fp := p.Fingerprint
	// A differing after state is a serving-change, not ready, and has
	// no fingerprint: the operator carries it out first.
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var d deployment
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	d.Serving.Services[0].After.Port = ptr(8001)
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, out, 0600); err != nil {
		t.Fatal(err)
	}
	p, err = s.PlanPromotion(t.Context(), planOpts(home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if p.Result != "serving-change" || p.Fingerprint != "" || len(p.ServingReport.Changes) != 1 || p.ServingReport.Changes[0].Fields[0] != "port" {
		t.Fatalf("serving-change: %+v", p)
	}
	if out, err := s.ApplyPromotion(t.Context(), planOpts(home, id, file), fp); err == nil || !strings.Contains(out.Reason, "serving change") {
		t.Fatal(out, err)
	}
	d.Serving.Transition = "exclusive"
	d.Serving.Services[0].After.Port = ptr(8000)
	d.Serving.Services[0].Before.Revision = "old"
	rewriteDeploymentServing(t, file, d.Serving)
	opts := planOpts(home, id, file)
	p, err = s.PlanPromotion(t.Context(), opts)
	if err != nil || p.Result != "blocked" || p.Fingerprint != "" || !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "serving-interruption" }) {
		t.Fatal("exclusive revision change escaped", p.Blockers, err)
	}
	d.Serving.Services[0].Before = d.Serving.Services[0].After
	d.Serving.Hosts[0].Devices = []servingDevice{}
	d.Serving.Services[0].Before.Memory = []servingMemoryUse{}
	d.Serving.Services[0].After.Memory = []servingMemoryUse{}
	rewriteDeploymentServing(t, file, d.Serving)
	p, err = s.PlanPromotion(t.Context(), opts)
	if err != nil || p.Result != "ready" || p.Fingerprint == "" || p.Fingerprint == fp {
		t.Fatal("empty allocation declaration", p.Blockers, err)
	}
	d.Serving.Services[0].After.Memory = nil
	rewriteDeploymentServing(t, file, d.Serving)
	p, err = s.PlanPromotion(t.Context(), opts)
	if err != nil || p.Result != "blocked" || p.Fingerprint != "" || !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "serving-memory-unknown" }) {
		t.Fatal("missing CPU host allocation escaped", p.Blockers, err)
	}
}

func TestPromoteServingBlocked(t *testing.T) {
	s, id, file := servingFixture(t)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var d deployment
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	d.Serving.Hosts[0].Devices[0].Allowed = boolPtr(false)
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, out, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if p.Result != "blocked" || !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "serving-device" && b.Message != "" }) {
		t.Fatalf("disabled device: %+v", p)
	}
	if p.ServingChecksNotDone != nil {
		t.Fatalf("checks done but skip list present: %+v", p.ServingChecksNotDone)
	}
}

func TestPromoteServingRefusalKeepsPresence(t *testing.T) {
	s, id, file := servingFixture(t)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var d deployment
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	d.Serving.Transition = "rolling"
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, out, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
	if err == nil {
		t.Fatalf("invalid transition accepted: %+v", p)
	}
	if p.Result != "refused" || p.Serving != "declared" || len(p.ServingChecksNotDone) == 0 {
		t.Fatalf("refusal misreports serving: %+v", p)
	}
}

func planOpts(home string, id, file string) PlanOptions {
	return PlanOptions{Decision: id, Deployment: file, Models: aimodels.Options{Home: home, LocationFile: filepath.Join(home, "locations.yaml")}, Getenv: func(string) string { return "" }}
}

func TestPromoteComboSet(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, true)
	home := s.Home
	eastURL := s.Gateways.Entries["east"].URL
	westURL := s.Gateways.Entries["west"].URL
	// west's combo "fast" targets west/model first but then west/extra,
	// so the targets differ and the combo-set branch plans a change.
	// east matches fully.
	fakes["west"].comboSteps = []any{
		map[string]any{"kind": "model", "id": "s", "model": "west/model"},
		map[string]any{"kind": "model", "id": "s2", "model": "west/extra"},
	}
	fakes["west"].models = []string{"west/model", "west/extra"}
	writeAgentConfig(t, home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"fast"},"modelProviders":{"openai":[{"id":"fast","baseUrl":%q}]}}`, eastURL))
	writeAgentConfig(t, home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, westURL))
	writeAgentConfig(t, home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
	p, err := s.PlanPromotion(t.Context(), planOpts(home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if p.Result != "ready" || len(p.Operations) != 1 || p.Operations[0].Kind != "combo-set" || p.Operations[0].Gateway != "west" || p.Operations[0].Object != "fast" {
		t.Fatalf("plan: %+v", p)
	}
	op := p.Operations[0]
	if !slices.Equal(op.Before, []string{"west/model", "west/extra"}) || !slices.Equal(op.After, []string{"west/model"}) || !slices.Equal(op.Removed, []string{"west/extra"}) {
		t.Fatalf("combo-set op: %+v", op)
	}
	if p.Fingerprint == "" {
		t.Fatalf("fingerprint missing: %+v", p)
	}
}

func TestPromoteGatewayNotRead(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, false)
	// A dead east server makes every east check unknown, hence blocked.
	fakes["east"].server.Close()
	opts := planOpts(s.Home, id, file)
	p, err := s.PlanPromotion(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if p.Result != "blocked" || p.Fingerprint != "" {
		t.Fatalf("plan: %+v", p)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "not-read" && b.Gateway == "east" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteClientOtherGateway(t *testing.T) {
	s, id, file, _ := promoteFixture(t, false)
	home := s.Home
	// qwen points at west's URL while east binds it: other-gateway.
	writeAgentConfig(t, home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"east/old"},"modelProviders":{"openai":[{"id":"east/old","baseUrl":%q}]}}`, s.Gateways.Entries["west"].URL))
	opts := planOpts(home, id, file)
	p, err := s.PlanPromotion(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool {
		return b.Code == "other-gateway" && b.Object == "qwen" && strings.Contains(b.Message, "dot ai gateway use east")
	}) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteClientNotConfigured(t *testing.T) {
	s, id, file, _ := promoteFixture(t, false)
	// No qwen config at all: not-configured blocker, no client-model op.
	opts := planOpts(s.Home, id, file)
	p, err := s.PlanPromotion(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "not-configured" && b.Object == "qwen" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteMissingCombo(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, true)
	// west has no combos, so its binding's combo is missing.
	fakes["west"].noCombos = true
	writeAgentConfig(t, s.Home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"fast"},"modelProviders":{"openai":[{"id":"fast","baseUrl":%q}]}}`, s.Gateways.Entries["east"].URL))
	opts := planOpts(s.Home, id, file)
	p, err := s.PlanPromotion(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "missing-combo" && b.Gateway == "west" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestNodeFor(t *testing.T) {
	routes := aigateway.Routes{Nodes: []aigateway.Node{{ID: "gpu", Prefix: "east"}, {ID: "gpu2", Prefix: "west"}}}
	if _, _, ok := nodeFor(routes, "noslash"); ok {
		t.Fatal("no slash must not match")
	}
	if _, _, ok := nodeFor(routes, "/model"); ok {
		t.Fatal("empty prefix must not match")
	}
	if _, _, ok := nodeFor(routes, "east/"); ok {
		t.Fatal("empty bare model must not match")
	}
	if id, bare, ok := nodeFor(routes, "west/model"); !ok || id != "gpu2" || bare != "model" {
		t.Fatalf("nodeFor west: %q %q %v", id, bare, ok)
	}
	if _, _, ok := nodeFor(routes, "other/model"); ok {
		t.Fatal("unknown prefix must not match")
	}
}

func TestPromoteOtherFirst(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, true)
	// west's combo lists an extra first step, so the targets differ:
	// the combo-set replacement removes the old first step, so this is
	// a ready plan, not an other-first blocker.
	fakes["west"].comboSteps = []any{
		map[string]any{"kind": "model", "id": "s", "model": "west/extra"},
		map[string]any{"kind": "model", "id": "s2", "model": "west/model"},
	}
	fakes["west"].models = []string{"west/model", "west/extra"}
	westURL := s.Gateways.Entries["west"].URL
	writeAgentConfig(t, s.Home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"fast"},"modelProviders":{"openai":[{"id":"fast","baseUrl":%q}]}}`, s.Gateways.Entries["east"].URL))
	writeAgentConfig(t, s.Home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, westURL))
	writeAgentConfig(t, s.Home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
	p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if p.Result != "ready" || len(p.Operations) != 1 || p.Operations[0].Kind != "combo-set" {
		t.Fatalf("plan: %+v", p)
	}
	if slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "other-first" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteOtherFirstMatchingTargets(t *testing.T) {
	s, _, _, _ := promoteFixture(t, true)
	b := binding{Task: "coding", Gateway: "west", Combo: "fast", routes: []string{"west/model", "west/extra"}}
	g := gatewayRead{Observation: aigateway.Observation{
		Listed: map[string]bool{"west/model": true, "west/extra": true},
		Combos: map[string]aigateway.ObservedCombo{"fast": {Targets: b.routes, First: "west/extra"}},
	}}
	st := planState{ctx: t.Context(), s: s, reads: map[string]gatewayRead{"west": g}, plan: &PromotionPlan{}}
	st.binding(b)
	if len(st.plan.Blockers) != 1 || st.plan.Blockers[0].Code != "other-first" || !strings.Contains(st.plan.Blockers[0].Message, "dot ai gateway doctor") || len(st.plan.Operations) != 0 {
		t.Fatalf("matching targets cannot repair a different first step: %+v", st.plan)
	}
}

func TestPromoteAmbiguousTarget(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, true)
	// A step with no readable model makes the combo ambiguous.
	fakes["west"].comboSteps = []any{map[string]any{"kind": "model", "id": "s"}}
	writeAgentConfig(t, s.Home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"fast"},"modelProviders":{"openai":[{"id":"fast","baseUrl":%q}]}}`, s.Gateways.Entries["east"].URL))
	p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "ambiguous-target" && b.Gateway == "west" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteNoFallbackOrder(t *testing.T) {
	// A fallback route on the bound gateway, with no combo, makes the
	// client check undetermined: the order cannot be checked.
	s, id, file, _ := promoteFixtureFallback(t, false, true)
	home := s.Home
	writeAgentConfig(t, home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"east/model"},"modelProviders":{"openai":[{"id":"east/model","baseUrl":%q}]}}`, s.Gateways.Entries["east"].URL))
	p, err := s.PlanPromotion(t.Context(), planOpts(home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "no-fallback-order" && b.Object == "qwen" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteUndetermined(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, true)
	// A combo whose first step is a provider wildcard has no
	// determinable first route.
	fakes["west"].comboSteps = []any{map[string]any{"kind": "provider-wildcard", "id": "s", "provider": "gpu", "modelPattern": "*"}}
	writeAgentConfig(t, s.Home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"fast"},"modelProviders":{"openai":[{"id":"fast","baseUrl":%q}]}}`, s.Gateways.Entries["east"].URL))
	p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool {
		return b.Code == "undetermined" && b.Gateway == "west" && strings.Contains(b.Message, "dot ai gateway doctor") && strings.Contains(b.Message, "rerun promote")
	}) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestPromoteConfigUnreadable(t *testing.T) {
	s, id, file, _ := promoteFixture(t, false)
	// A malformed qwen config is unreadable, hence a blocker.
	writeAgentConfig(t, s.Home, ".qwen/settings.json", `{not json`)
	p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Code == "config-unreadable" && b.Object == "qwen" }) {
		t.Fatalf("blockers: %+v", p.Blockers)
	}
}

func TestFileLabel(t *testing.T) {
	if got := fileLabel("/home/x", "/home/x/.pi/agent/models.json"); got != ".pi/agent/models.json" {
		t.Fatalf("relative: %q", got)
	}
	if got := fileLabel("", "/home/x/.pi/agent/models.json"); got != "models.json" {
		t.Fatalf("empty home: %q", got)
	}
	if got := fileLabel("/home/x", "/elsewhere/models.json"); got != "models.json" {
		t.Fatalf("outside home: %q", got)
	}
}

func TestPromoteRefusedBadDeployment(t *testing.T) {
	s, id, _, _ := promoteFixture(t, false)
	opts := planOpts(s.Home, id, filepath.Join(s.Home, "missing.json"))
	p, err := s.PlanPromotion(t.Context(), opts)
	if err == nil || p.Result != "refused" || p.Reason == "" {
		t.Fatalf("plan: %+v err %v", p, err)
	}
}

func TestPromoteRefusedUnknownDecision(t *testing.T) {
	s, _, file, _ := promoteFixture(t, false)
	opts := planOpts(s.Home, "nope", file)
	p, err := s.PlanPromotion(t.Context(), opts)
	if err == nil || p.Result != "refused" {
		t.Fatalf("plan: %+v err %v", p, err)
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

func TestPromoteWriterRoundTrip(t *testing.T) {
	s, opts, fakes := applyFixture(t)
	id, file := opts.Decision, opts.Deployment
	p, err := s.PlanPromotion(t.Context(), opts)
	if err != nil || p.Result != "ready" || len(p.Operations) != 4 {
		t.Fatalf("%+v %v", p, err)
	}
	for i, op := range p.Operations {
		if op.Kind != []string{"model-add", "combo-set", "client-model", "client-model"}[i] {
			t.Fatalf("wrong order: %+v", p.Operations)
		}
		target, err := s.Manager.ResolveGateway(s.Gateways, op.Gateway)
		if err != nil {
			t.Fatal(err)
		}
		fake := fakes[op.Gateway]
		fake.applying.Store(true)
		switch op.Kind {
		case "model-add":
			_, bare, _ := strings.Cut(op.Object, "/")
			_, err = s.Manager.ModelAdd(t.Context(), target, "gpu", bare, op.Context, false)
		case "combo-set":
			_, err = s.Manager.ComboSet(t.Context(), target, op.Object, op.After, false)
		case "client-model":
			if op.Object == "qwen" && len(op.Fields) != 2 || op.Object == "pi" && !slices.Contains(op.Fields, ".pi/agent/settings.json /defaultModel") {
				t.Fatalf("incomplete fields: %+v", op)
			}
			var plan aimodels.GatewayEditPlan
			plan, err = aimodels.PlanGatewayEdits(t.Context(), opts.Models, opts.Getenv, aimodels.GatewayEditRequest{Action: "replace-model", Old: op.Before[0], New: op.After[0], Gateway: op.Gateway, GatewayURL: target.Entry.URL, Agent: op.Object})
			if err == nil {
				_, err = aimodels.ApplyGatewayEdits(t.Context(), plan)
			}
		}
		fake.applying.Store(false)
		if err != nil {
			t.Fatalf("%s: %v", op.Kind, err)
		}
	}
	report, err := s.Adopt(t.Context(), id, file, Options{DryRun: true})
	if err != nil || report.Receipt == nil || report.Receipt.Result != "match" {
		t.Fatalf("adopt: %+v %v", report, err)
	}
	p, err = s.PlanPromotion(t.Context(), opts)
	if err != nil || p.Result != "nothing-to-do" || len(p.Operations) != 0 || len(p.Blockers) != 0 {
		t.Fatalf("after writes: %+v %v", p, err)
	}
}

func TestPromoteBoundInputs(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, false)
	opts := planOpts(s.Home, id, file)
	east, west := s.Gateways.Entries["east"].URL, s.Gateways.Entries["west"].URL
	writeAgentConfig(t, s.Home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, west))
	writeAgentConfig(t, s.Home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
	body := fmt.Sprintf(`{"model":{"name":"old","baseUrl":%q}}`, east)
	writeAgentConfig(t, s.Home, ".qwen/settings.json", body)
	fingerprint := func() string {
		t.Helper()
		p, err := s.PlanPromotion(t.Context(), opts)
		if err != nil || p.Result != "ready" || len(p.Operations) != 1 || p.Fingerprint == "" {
			t.Fatalf("plan: %+v %v", p, err)
		}
		return p.Fingerprint
	}
	initial := fingerprint()
	writeAgentConfig(t, s.Home, ".qwen/settings.json", body+" ")
	if fingerprint() == initial {
		t.Fatal("ignored config bytes")
	}
	writeAgentConfig(t, s.Home, ".qwen/settings.json", body)
	fakes["west"].comboSteps[0] = map[string]any{"kind": "model", "id": "changed", "model": "west/model"}
	if fingerprint() == initial {
		t.Fatal("ignored matching bound combo")
	}
	fakes["west"].comboSteps[0] = map[string]any{"kind": "model", "id": "s", "model": "west/model"}
	fakes["east"].comboSteps = []any{"east/other"}
	if fingerprint() != initial {
		t.Fatal("unbound combo changed plan")
	}
}

func TestPromotePlannerRefusals(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, false)
	opts := planOpts(s.Home, id, file)
	writeAgentConfig(t, s.Home, ".qwen/settings.json", `{"model":{"name":"old","baseUrl":"https://other.invalid/v1"}}`)
	fakes["east"].models = []string{"east/other"}
	fakes["east"].manual["gpu"] = []map[string]any{{"id": "model"}}
	decision, err := s.decision(id, false)
	if err != nil {
		t.Fatal(err)
	}
	// A manual entry added between comparison and planning must stop the add.
	st := planState{ctx: t.Context(), s: s, decision: decision, plan: &PromotionPlan{}, seen: map[[2]string]bool{}}
	st.modelAdd(binding{Gateway: "east", Task: "coding"}, "east/model")
	if len(st.plan.Blockers) != 1 || st.plan.Blockers[0].Code != "refused" {
		t.Fatalf("%+v", st.plan)
	}
	for _, code := range []string{"failed", "no-token"} {
		if code == "failed" {
			fakes["east"].server.Close()
		}
		if code == "no-token" {
			t.Setenv("LAB_TOKEN", "")
		}
		p, err := s.PlanPromotion(t.Context(), opts)
		has := func(want string) bool {
			return slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool { return b.Gateway == "east" && b.Code == want })
		}
		if err != nil || p.Result != "blocked" || p.Fingerprint != "" || !has(code) || !has("other-gateway") {
			t.Errorf("%s: %+v %v", code, p.Blockers, err)
		}
	}
}

func TestPromotePrivateClient(t *testing.T) {
	s, id, file, _ := promoteFixture(t, false)
	dir := t.TempDir()
	s.Getenv = func(key string) string {
		if key == "QWEN_HOME" {
			return dir
		}
		return ""
	}
	opts := planOpts(s.Home, id, file)
	opts.Getenv = nil
	for _, name := range []string{"/private/fake-model", "https://fake.invalid/model", "old"} {
		writeAgentConfig(t, dir, "settings.json", fmt.Sprintf(`{"model":{"name":%q,"baseUrl":%q}}`, name, s.Gateways.Entries["east"].URL))
		p, err := s.PlanPromotion(t.Context(), opts)
		if err != nil || len(p.Operations) != 1 {
			t.Fatalf("missing client edit: %+v %v", p, err)
		}
		data, err := json.Marshal(p)
		if err != nil || strings.Contains(string(data), dir) || strings.Contains(string(data), "fake") || strings.Contains(string(data), "/private/") {
			t.Fatal("private client data in promotion")
		}
	}
}

func TestPromoteClientChangedDuringPlanning(t *testing.T) {
	s, id, file, _ := promoteFixture(t, false)
	opts := planOpts(s.Home, id, file)
	b := binding{Gateway: "east", Combo: "fast"}
	for _, body := range []string{"{", `{"model":{"name":"different"}}`} {
		writeAgentConfig(t, s.Home, ".qwen/settings.json", body)
		st := planState{ctx: t.Context(), s: s, opts: opts, plan: &PromotionPlan{}, seen: map[[2]string]bool{}, clients: map[string]client{"qwen": {model: "/private/old", url: s.Gateways.Entries["east"].URL}}}
		st.clientModel(b, Check{Name: "qwen"})
		if len(st.plan.Operations) != 0 || len(st.plan.Blockers) != 1 || st.plan.Blockers[0].Code != "refused" || strings.Contains(st.plan.Blockers[0].Message, "/private/") || strings.Contains(st.plan.Blockers[0].Message, s.Home) {
			t.Fatalf("unsafe refusal: %+v", st.plan)
		}
	}
	if got := fieldLabel(s.Home, filepath.Join(s.Home, "models.json"), "/providers/https:~1~1private.invalid/id"); got != "models.json (omitted)" {
		t.Fatal(got)
	}
}

func TestPromoteGatewayDisappearsDuringPlanning(t *testing.T) {
	s, _, _, fakes := promoteFixture(t, false)
	fakes["east"].server.Close()
	st := planState{ctx: t.Context(), s: s, plan: &PromotionPlan{}, seen: map[[2]string]bool{}}
	b := binding{Gateway: "east", Combo: "fast", routes: []string{"east/model"}}
	st.modelAdd(b, b.routes[0])
	st.comboSet(b)
	st.boundComboDigest(b)
	if len(st.plan.Operations) != 0 || len(st.plan.Blockers) != 3 {
		t.Fatalf("plan %+v", st.plan)
	}
	for _, blocker := range st.plan.Blockers {
		if blocker.Code != "refused" || strings.Contains(blocker.Message, "://") {
			t.Fatalf("unsafe refusal %+v", blocker)
		}
	}
}

func TestPromoteOpenCodeRefusal(t *testing.T) {
	s, id, file, _ := promoteFixture(t, true)
	writeAgentConfig(t, s.Home, "deployment-opencode", strings.Replace(mustRead(t, file), "qwen", "opencode", 1))
	opts := planOpts(s.Home, id, filepath.Join(s.Home, "deployment-opencode"))
	for _, models := range []string{`{}`, `{"fast":{"id":"different"}}`} {
		writeAgentConfig(t, s.Home, ".config/opencode/opencode.json", fmt.Sprintf(`{"model":"lab/old","provider":{"lab":{"options":{"baseURL":%q},"models":%s}}}`, s.Gateways.Entries["east"].URL, models))
		p, err := s.PlanPromotion(t.Context(), opts)
		if err != nil || p.Result != "blocked" || !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool {
			return b.Code == "refused" && b.Object == "opencode" && strings.Contains(b.Message, "undeclared or mismatched OpenCode model") && strings.Contains(b.Message, "fast") && strings.Contains(b.Message, "Configure") && !strings.Contains(b.Message, s.Home) && !strings.Contains(b.Message, "://")
		}) {
			t.Fatalf("blockers: %+v, %v", p.Blockers, err)
		}
	}
}

func TestPromoteWriterNormalization(t *testing.T) {
	for _, tc := range []struct {
		route  string
		combo  bool
		object string
	}{
		{"east/east/model", false, "east/east/model"},
		{"gpu/east/model", false, "gpu/east/model"},
		{"nested", true, "fast"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			s, id, file, fakes := promoteFixtureRoute(t, tc.combo, false, tc.route)
			selected := tc.route
			if tc.combo {
				fakes["east"].extraCombo = tc.route
				selected = "fast"
			}
			writeAgentConfig(t, s.Home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":%q,"baseUrl":%q}}`, selected, s.Gateways.Entries["east"].URL))
			writeAgentConfig(t, s.Home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, s.Gateways.Entries["west"].URL))
			writeAgentConfig(t, s.Home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
			p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
			if err != nil || p.Result != "blocked" || p.Fingerprint != "" || len(p.Operations) != 0 || len(p.Blockers) != 1 || p.Blockers[0].Object != tc.object || p.Blockers[0].Code != "refused" {
				t.Fatalf("plan: %+v, %v", p, err)
			}
		})
	}
}

func TestPromotionWriterGuidance(t *testing.T) {
	st := planState{plan: &PromotionPlan{}}
	for _, msg := range []string{"invalid --context. Pass a positive token count", "Gateway unavailable. Use --gateway", "GET https://private.invalid failed"} {
		st.plannerRefusal("lab", "model", errors.New(msg))
	}
	for _, b := range st.plan.Blockers {
		if strings.Contains(b.Message, "--") || strings.Contains(b.Message, "private.invalid") || !strings.Contains(b.Message, "rerun promote") {
			t.Errorf("unsafe or incomplete guidance: %s", b.Message)
		}
	}
}

func TestPromoteSharedContext(t *testing.T) {
	s, id, _, fakes := promoteFixture(t, false)
	fakes["east"].models = []string{"gpu/other"}
	for _, tc := range []struct {
		name     string
		second   *int64
		conflict bool
	}{
		{"omitted", nil, false},
		{"equal", new(int64(131072)), false},
		{"different", new(int64(8192)), true},
		{"explicit zero", new(int64(0)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry, err := s.decision(id, false)
			if err != nil {
				t.Fatal(err)
			}
			choice := entry.Decision.Choices[0]
			choice.Task = "second"
			choice.Primary.Variant = &aiprofiles.Variant{ContextTokens: tc.second}
			entry.Decision.Choices = append(entry.Decision.Choices, choice)
			// No binding for this task on east, so its context must not count.
			choice.Task = "elsewhere"
			choice.Primary.Variant = &aiprofiles.Variant{ContextTokens: new(int64(32))}
			entry.Decision.Choices = append(entry.Decision.Choices, choice)
			bindings := []binding{{Task: "coding", Gateway: "east"}, {Task: "second", Gateway: "east"}, {Task: "elsewhere", Gateway: "west"}}
			for range 2 {
				st := planState{ctx: t.Context(), s: s, decision: entry, dep: deployment{Bindings: bindings}, plan: &PromotionPlan{}, seen: map[[2]string]bool{}}
				for _, b := range bindings[:2] {
					st.modelAdd(b, "east/model")
				}
				if tc.conflict {
					if len(st.plan.Operations) != 0 || len(st.plan.Blockers) != 1 || st.plan.Blockers[0].Code != "refused" || !strings.Contains(st.plan.Blockers[0].Message, "context_tokens") {
						t.Errorf("conflict lost: %+v", st.plan)
					}
				} else if len(st.plan.Operations) != 1 || st.plan.Operations[0].Context != 131072 || len(st.plan.Blockers) != 0 {
					t.Errorf("wrong shared context: %+v", st.plan)
				}
				slices.Reverse(bindings[:2])
			}
		})
	}
}

func TestPromoteUnmanaged(t *testing.T) {
	s, id, file, fakes := promoteFixture(t, true)
	fakes["east"].models = []string{"east/model", "east/unrelated", "https://private.invalid"}
	fakes["east"].extraCombo = "spare"
	writeAgentConfig(t, s.Home, ".jcode/config.toml", fmt.Sprintf("[provider]\ndefault_provider = 'east'\ndefault_model = %q\n[providers.east]\nbase_url = %q\n", "east/model", s.Gateways.Entries["east"].URL))
	p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []string{"model east east/unrelated", "combo east spare", "client jcode"} {
		if !slices.Contains(p.Unmanaged, item) {
			t.Errorf("missing %s from %v", item, p.Unmanaged)
		}
	}
	if !slices.IsSorted(p.Unmanaged) || slices.Contains(p.Unmanaged, "model east fast") || slices.Contains(p.Unmanaged, "model east east/model") || strings.Contains(strings.Join(p.Unmanaged, " "), "private.invalid") {
		t.Errorf("unexpected unmanaged: %v", p.Unmanaged)
	}
}

func TestPromoteUnreadChecks(t *testing.T) {
	for _, missing := range []bool{true, false} {
		s, id, file, fakes := promoteFixture(t, true)
		if missing {
			fakes["west"].noCombos = true
		} else {
			fakes["west"].server.Close()
		}
		p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
		if err != nil {
			t.Fatal(err)
		}
		checks := []string{"combo-first"}
		if !missing {
			checks = append(checks, "combo-targets")
		}
		for _, check := range checks {
			if !slices.ContainsFunc(p.Blockers, func(b PromotionBlocker) bool {
				return b.Gateway == "west" && b.Object == "fast" && b.Code == "not-read" && strings.Contains(b.Message, check)
			}) {
				t.Errorf("missing %s for missing=%t: %+v", check, missing, p.Blockers)
			}
		}
	}
}

func TestPromotionFingerprintScope(t *testing.T) {
	p := PromotionPlan{DecisionChecksum: "decision", DeploymentChecksum: "file", Operations: []PromotionOperation{{Kind: "combo-set", Gateway: "g", Object: "c", Before: []string{"a"}, After: []string{"b"}, digests: []string{"stored"}}}}
	st := planState{plan: &p}
	initial := st.fingerprint()
	for _, field := range []*string{&p.DecisionChecksum, &p.DeploymentChecksum, &p.Operations[0].Before[0], &p.Operations[0].After[0], &p.Operations[0].digests[0]} {
		old := *field
		*field += "changed"
		if st.fingerprint() == initial {
			t.Errorf("ignored %s", old)
		}
		*field = old
	}
	p.Unmanaged = []string{"model g other"}
	if st.fingerprint() != initial {
		t.Fatal("unmanaged affects fingerprint")
	}
}

func TestPromoteOneAdditionPerNode(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		extra, want, refused []string
	}{
		{"node ID and prefix", []string{"gpu/model"}, []string{"east/model"}, []string{"gpu/model"}},
		{"two models one node", []string{"east/second"}, []string{"east/model"}, []string{"east/second"}},
		{"each later addition", []string{"east/second", "gpu/third"}, []string{"east/model"}, []string{"east/second", "gpu/third"}},
		{"two nodes", []string{"aux/second"}, []string{"east/model", "aux/second"}, nil},
		{"two bindings same route", []string{"east/model"}, []string{"east/model"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, id, file, fakes := promoteFixtureRoute(t, false, false, "east/model", tc.extra...)
			fakes["east"].models = []string{"east/other"}
			fakes["east"].secondNode = true
			east, west := s.Gateways.Entries["east"].URL, s.Gateways.Entries["west"].URL
			writeAgentConfig(t, s.Home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"east/model","baseUrl":%q}}`, east))
			writeAgentConfig(t, s.Home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"gateway":{"baseUrl":%q,"models":[{"id":"fast"}]}}}`, west))
			writeAgentConfig(t, s.Home, ".pi/agent/settings.json", `{"defaultProvider":"gateway","defaultModel":"fast"}`)
			p, err := s.PlanPromotion(t.Context(), planOpts(s.Home, id, file))
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Operations) != len(tc.want) || len(p.Blockers) != len(tc.refused) {
				t.Fatalf("operations=%+v blockers=%+v", p.Operations, p.Blockers)
			}
			for i, op := range p.Operations {
				if op.Kind != "model-add" || op.Gateway != "east" || op.Object != tc.want[i] {
					t.Fatalf("unexpected addition: %+v", op)
				}
			}
			if len(tc.refused) == 0 {
				if p.Result != "ready" || p.Fingerprint == "" {
					t.Fatalf("want ready: %+v", p)
				}
				return
			}
			if p.Result != "blocked" || p.Fingerprint != "" {
				t.Fatalf("want blocked without fingerprint: %+v", p)
			}
			out, err := s.ApplyPromotion(t.Context(), planOpts(s.Home, id, file), "wrong")
			if err == nil || !strings.Contains(out.Reason, "blocked") || fakes["east"].writes.Load() != 0 || fakes["west"].writes.Load() != 0 {
				t.Fatal(out, err)
			}
			for i, b := range p.Blockers {
				if b.Code != "refused" || b.Gateway != "east" || b.Object != tc.refused[i] || !strings.Contains(b.Message, "node gpu") || !strings.Contains(b.Message, "dot ai gateway model add") || !strings.Contains(b.Message, "--dry-run") {
					t.Fatalf("bad blocker: %+v", b)
				}
			}
		})
	}
}

package aideploy

import (
	"encoding/json"
	"fmt"
	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestComparison(t *testing.T) {
	b := binding{Task: "coding", Gateway: "g", Combo: "fast", Clients: []string{"pi"}, routes: []string{"a", "b"}}
	entry := config.GatewayConfig{URL: "https://example.invalid", AltURLs: []string{"https://alt.invalid/v1"}}
	for _, tc := range []struct {
		targets   []string
		ambiguous bool
		want      string
	}{
		{[]string{"a", "b"}, false, ""}, {[]string{"a", "a"}, false, "missing-target"}, {[]string{"b", "a"}, false, "other-order"}, {[]string{"a", "a", "b"}, false, "extra-target"}, {[]string{"unknown"}, true, "ambiguous-target"},
	} {
		if code := targetCode(b.routes, aigateway.ObservedCombo{Targets: tc.targets, Ambiguous: tc.ambiguous}); code != tc.want {
			t.Fatal(code)
		}
	}
	for _, tc := range []struct {
		c    client
		want string
	}{
		{client{}, "not-configured"}, {client{unreadable: true}, "config-unreadable"}, {client{model: "fast", url: "https://else.invalid"}, "other-gateway"}, {client{model: "a", url: entry.URL}, "other-model"}, {client{model: "fast", url: entry.AltURLs[0]}, ""},
	} {
		if got := b.clientCode(tc.c, entry); got != tc.want {
			t.Fatal(got)
		}
	}
	g := gatewayRead{Observation: aigateway.Observation{Listed: map[string]bool{"a": true, "b": true}, Combos: map[string]aigateway.ObservedCombo{}}}
	check := func(want string, codes ...string) {
		t.Helper()
		r := Report{Receipt: &Receipt{}}
		b.check(&r, g, map[string]client{"pi": {model: b.model(), url: entry.URL}}, entry)
		if result(r.Receipt.Checks) != want {
			t.Fatalf("%s: %+v", want, r)
		}
		for _, code := range codes {
			if !slices.ContainsFunc(r.Receipt.Checks, func(c Check) bool { return c.Code == code }) {
				t.Fatalf("missing %q in %+v", code, r.Receipt.Checks)
			}
		}
	}
	check("differs", "missing-combo", "not-read")
	g.Combos["fast"] = aigateway.ObservedCombo{Targets: b.routes, First: "a"}
	check("match", "")
	g.Combos["fast"] = aigateway.ObservedCombo{Targets: b.routes, First: "b"}
	check("differs", "other-first")
	g.Combos["fast"] = aigateway.ObservedCombo{Targets: b.routes, Reason: "scheduled"}
	check("unknown", "undetermined")
	delete(g.Listed, "a")
	check("differs", "not-listed")
	g.code = "failed"
	check("unknown", "not-read")
	g.code = ""
	g.Listed["a"] = true
	b.Combo = ""
	b.fallback = true
	check("differs", "no-fallback-order")
	b.routes = nil
	check("unknown", "no-route")
}

func TestUnmanaged(t *testing.T) {
	d := deployment{Bindings: []binding{{Gateway: "g", routes: []string{"a"}, Combo: "fast", Clients: []string{"pi"}}}}
	g := gatewayRead{Observation: aigateway.Observation{Combos: map[string]aigateway.ObservedCombo{"other": {Targets: []string{"a"}}, "fast": {Targets: []string{"a"}}}}}
	const url = "https://example.invalid"
	choices := []aidecisions.Choice{{Primary: aidecisions.Selection{Routes: []aidecisions.Route{{Gateway: "g", Model: "a"}}}}, {Fallbacks: []aidecisions.Selection{{Routes: []aidecisions.Route{{Gateway: "g", Model: "unbound"}}}}}}
	g.Combos["extra"] = aigateway.ObservedCombo{Targets: []string{"unbound"}}
	got := d.unmanaged(choices, map[string]gatewayRead{"g": g}, map[string]client{"pi": {model: "a", url: url}, "qwen": {model: "fast", url: url}}, map[string]config.GatewayConfig{"g": {URL: url}})
	if !slices.Equal(got, []string{"client qwen", "combo g extra", "combo g other"}) {
		t.Fatal(got)
	}
}

// Both gateways point at the same synthetic backend. No inference or
// connection test is part of a configuration comparison.
func TestAdoptTwoGateways(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LAB_TOKEN", "oma_fixture_adoption")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("backend contacted") }))
	t.Cleanup(backend.Close)
	entries := map[string]config.GatewayConfig{}
	for _, gateway := range []string{"east", "west", "broken", "empty"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || gateway == "empty" {
				t.Error("unexpected request")
			}
			if gateway == "broken" {
				http.Error(w, "secret-response", 500)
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
				fmt.Fprintf(w, `{"nodes":[{"id":"gpu","prefix":%q,"baseUrl":%q}],"total":1}`, gateway, backend.URL)
			case "/api/combos":
				fmt.Fprintf(w, `{"combos":[{"id":"c","name":"fast","models":[{"kind":"model","id":"s","model":"%s/model"}],"hiddenMembers":[]}]}`, gateway)
			case "/api/models":
				fmt.Fprint(w, `{"models":[{"provider":"gpu","fullModel":"gpu/model","model":"model"}]}`)
			case "/api/provider-models":
				fmt.Fprint(w, `{"models":[],"hiddenModelsByProvider":{}}`)
			default:
				t.Errorf("unexpected GET %s", r.URL.Path)
				w.WriteHeader(404)
			}
		}))
		t.Cleanup(server.Close)
		token := "LAB_TOKEN"
		if gateway == "empty" {
			token = ""
		}
		entries[gateway] = config.GatewayConfig{URL: server.URL + "/v1", Version: "3.8.55", TokenEnv: token}
	}
	s := Store{Home: home, Gateways: config.GatewaysConfig{Entries: entries}, Getenv: func(string) string { return "" }, Manager: aigateway.New(home, "linux", true)}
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
	var routes []aidecisions.Route
	var bindings []binding
	for _, g := range []string{"east", "west", "broken", "empty"} {
		routes = append(routes, aidecisions.Route{Gateway: g, Model: g + "/model"})
		bindings = append(bindings, binding{Gateway: g, Task: "coding", Combo: "fast"})
	}
	var doc aiprofiles.Document
	if err = json.Unmarshal(profiles, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Profiles[0].Routes = nil
	for _, r := range routes {
		doc.Profiles[0].Routes = append(doc.Profiles[0].Routes, aiprofiles.Route{Gateway: r.Gateway, Model: r.Model, Fallback: "none"})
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
	d.Choices[0].Primary.Routes = routes
	ds := aidecisions.Store{Home: home}
	if _, err = ds.Select(write("decision", marshal(d)), false, false); err != nil {
		t.Fatal(err)
	}
	file := func(n int) string {
		return write("deployment", marshal(deployment{Schema: "dot.ai.deployment/v1", Scope: d.Scope, Bindings: bindings[:n]}))
	}
	r, err := s.Adopt(t.Context(), d.ID, file(2), Options{})
	if err != nil || r.Outcome != "adopted" || len(r.Receipt.Checks) != 8 {
		t.Fatalf("adoption: %s %v", marshal(r), err)
	}
	saved := r.Receipt.ID
	r, err = s.Adopt(t.Context(), d.ID, file(4), Options{})
	if err != nil || r.Outcome != "not-adopted" || r.Receipt.Result != "unknown" || strings.Contains(marshal(r), "secret-response") {
		t.Fatalf("failed reads: %s %v", marshal(r), err)
	}
	for _, code := range []string{"", "failed", "no-token"} {
		if !slices.ContainsFunc(r.Receipt.Checks, func(c Check) bool { return c.Type == "gateway" && c.Code == code }) {
			t.Fatal(code)
		}
	}
	d.ID = "old"
	d.Choices[0].Primary.Routes = nil
	if _, err = ds.Select(write("old", marshal(d)), true, false); err != nil {
		t.Fatal(err)
	}
	before, _ := ds.Show(d.ID)
	if _, err = s.Adopt(t.Context(), d.ID, file(2), Options{}); err == nil {
		t.Fatal("historical adoption")
	}
	r, err = s.Adopt(t.Context(), d.ID, file(2), Options{Observe: true})
	after, _ := ds.Show(d.ID)
	if err != nil || r.Outcome != "observed" || !strings.Contains(marshal(r), "no-route") || marshal(before) != marshal(after) {
		t.Fatal(err, r)
	}
	rows, err := s.Adoptions("")
	if err != nil || len(rows) != 2 || rows[1].ID != saved || rows[0].Kind != "observation" {
		t.Fatal(err, rows)
	}
	if err = os.Remove(filepath.Join(home, ".local/share/dotfiles/ai/model-profiles.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Adopt(t.Context(), "coding-v1", file(2), Options{DryRun: true}); err == nil {
		t.Fatal("missing profile adopted")
	}
}

func TestFirstReasonOmitsGatewayValues(t *testing.T) {
	for _, prefix := range []string{"its strategy ", "its config sets ", "comboDefaults ", "the gateway does not list ", "provider ", "the hidden-model list under ", "stripModelPrefix ", "rejected by OmniRoute ", "its steps include "} {
		for _, value := range []string{"~/private-marker", "key=/private-marker", "https://private-marker.invalid", "oma_private-marker"} {
			if reason := firstReason(prefix + value); reason == "" || strings.Contains(reason, "private-marker") {
				t.Errorf("unsafe or empty explanation for %q", prefix)
			}
		}
	}
}

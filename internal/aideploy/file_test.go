package aideploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestReadDeployment(t *testing.T) {
	f := filepath.Join(t.TempDir(), "input")
	if _, err := readDeployment(f); err == nil {
		t.Fatal("missing file")
	}
	const base = `{"schema":"dot.ai.deployment/v1","scope":"lab","bindings":[{"task":"coding","gateway":"g","combo":"x"}]`
	const send = `,"requests":[{"gateway":"g","key_env":"K","allow_http":true}],"served":[{"gateway":"g","model":"m","accept_served":["s"]}]}`
	for _, suffix := range []string{`,"scope":"lab"}`, `,"requests":[{"gateway":"g","key":"x"}]}`, `,"served":[{"gateway":"g","name":"x"}]}`, `,"served":{}}`, `,"other":null}`, `}` + strings.Repeat(" ", 1<<20), `}`, send, `}` + "{}"} {
		if err := os.WriteFile(f, []byte(base+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readDeployment(f); (err == nil) != (suffix == "}" || suffix == send) {
			t.Errorf("unexpected decode, length %d", len(suffix))
		}
	}
}

func TestExpectations(t *testing.T) {
	gates := config.GatewaysConfig{Entries: map[string]config.GatewayConfig{"g": {}, "h": {}}}
	sel := func(model string) aidecisions.Selection {
		return aidecisions.Selection{Routes: []aidecisions.Route{{Gateway: "g", Model: model}}}
	}
	a := aidecisions.Choice{Task: "coding", Primary: sel("a"), Fallbacks: []aidecisions.Selection{sel("b")}}
	b := a
	b.Task = "chat"
	dec := aidecisions.Decision{ID: "id", Scope: "lab", Choices: []aidecisions.Choice{a, b}}
	one := binding{Task: "coding", Gateway: "g", Combo: "x", Clients: []string{"pi"}}
	for _, bad := range []binding{{Task: "unknown", Gateway: "g", Combo: "x"}, {Task: "coding", Gateway: "missing", Combo: "x"}, {Task: "coding", Gateway: "g"}, {Task: "coding", Gateway: "g", Clients: []string{"unknown"}}, {Task: "coding", Gateway: "g", Combo: "https://invalid.example"}, {Task: "coding", Gateway: "h", Combo: "x"}} {
		d := deployment{Scope: "lab", Bindings: []binding{bad}}
		if _, err := d.prepare(dec, gates, false); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	for _, d := range []deployment{{Scope: "wrong", Bindings: []binding{one}}, {Scope: "lab", Bindings: []binding{one, one}}} {
		if _, err := d.prepare(dec, gates, false); err == nil {
			t.Fatal("scope or duplicate accepted")
		}
	}
	two := one
	two.Task = "chat"
	d := deployment{Scope: "lab", Bindings: []binding{one, two}}
	if _, err := d.prepare(dec, gates, false); err != nil || strings.Join(d.Bindings[0].routes, ",") != "a,b" {
		t.Fatal(err)
	}
	dec.Choices[1].Primary = sel("other")
	for _, combo := range []string{"x", "y"} {
		two.Combo = combo
		d.Bindings = []binding{one, two}
		if _, err := d.prepare(dec, gates, false); err == nil || !strings.Contains(err.Error(), "coding and chat") {
			t.Fatalf("missing conflict: %v", err)
		}
	}
	one.Gateway = "h"
	d.Bindings = []binding{one}
	if u, err := d.prepare(dec, gates, true); err != nil || len(u) != 1 || u[0] != "chat" {
		t.Fatal(u, err)
	}
}

func TestSharedClientFallbackConflict(t *testing.T) {
	sel := aidecisions.Selection{Routes: []aidecisions.Route{{Gateway: "g", Model: "a"}}}
	fallback := aidecisions.Selection{Routes: []aidecisions.Route{{Gateway: "g", Model: "b"}}}
	dec := aidecisions.Decision{ID: "id", Scope: "lab", Choices: []aidecisions.Choice{{Task: "coding", Primary: sel}, {Task: "chat", Primary: sel, Fallbacks: []aidecisions.Selection{fallback}}}}
	gates := config.GatewaysConfig{Entries: map[string]config.GatewayConfig{"g": {}}}
	for _, tasks := range [][2]string{{"coding", "chat"}, {"chat", "coding"}} {
		d := deployment{Scope: "lab", Bindings: []binding{{Task: tasks[0], Gateway: "g", Clients: []string{"pi"}}, {Task: tasks[1], Gateway: "g", Clients: []string{"pi"}}}}
		if _, err := d.prepare(dec, gates, false); err == nil || !strings.Contains(err.Error(), tasks[0]+" and "+tasks[1]) {
			t.Fatalf("missing fallback conflict: %v", err)
		}
	}
}

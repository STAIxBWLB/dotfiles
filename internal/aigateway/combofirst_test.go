package aigateway

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// comboFinding returns the combo finding for name.
func comboFinding(got []Finding, name string) (Finding, bool) {
	i := slices.IndexFunc(got, func(f Finding) bool { return f.Check == "combo" && f.Subject == name })
	if i < 0 {
		return Finding{}, false
	}
	return got[i], true
}

// comboCase runs doctor with combos and connections and returns the
// finding for combo "x".
func comboCase(t *testing.T, combos, conns string, setup func(dir string)) Finding {
	t.Helper()
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), combos, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), conns, 0600)
	if setup != nil {
		setup(f.dir)
	}
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	x, ok := comboFinding(got, "x")
	if !ok {
		t.Fatalf("no finding for combo x: %+v", got)
	}
	return x
}

const (
	okConns     = `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active"},{"id":"conn2","provider":"gpu2","isActive":true,"testStatus":"active"}]`
	firstFails  = `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error"},{"id":"conn2","provider":"gpu2","isActive":true,"testStatus":"active"}]`
	secondFails = `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active"},{"id":"conn2","provider":"gpu2","isActive":true,"testStatus":"error"}]`
)

func TestComboFirstPriorityFailingFirstStepFails(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","strategy":"priority","models":["g1/qwen","g2/qwen"]}]`, firstFails, nil)
	if !x.Fails || !strings.Contains(x.Detail, "g1/qwen") || !strings.Contains(x.Detail, "conn1") {
		t.Fatalf("a failing first step fails doctor: %+v", x)
	}
	x = comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen","g2/qwen"]}]`, secondFails, nil)
	if x.Fails || strings.Contains(strings.ToLower(x.Detail), "passed") {
		t.Fatalf("only the first target is judged, and stored status never reads as a pass: %+v", x)
	}
}

func TestComboFirstSkipsHiddenStep(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen","g2/qwen"]}]`, secondFails, func(dir string) {
		put(t, filepath.Join(dir, "hidden.json"), `{"gpu1":["qwen"]}`, 0600)
	})
	if !x.Fails || !strings.Contains(x.Detail, "g2/qwen") {
		t.Fatalf("a hidden first step is skipped: %+v", x)
	}
}

func TestComboFirstUndeterminedWithoutHiddenList(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen"]}]`, firstFails, func(dir string) {
		put(t, filepath.Join(dir, "hidden-absent"), "", 0600)
	})
	if x.Fails || !strings.Contains(x.Detail, "undetermined") || !strings.Contains(x.Detail, "hidden-model list") {
		t.Fatalf("without the hidden list the combo is undetermined: %+v", x)
	}
}

func TestComboFirstScheduleAndStrategyUndetermined(t *testing.T) {
	sched := `{"timezone":"UTC","windows":[{"days":["Mon"],"start":"09:00","end":"17:00"}]}`
	for _, combos := range []string{
		`[{"id":"c","name":"x","models":[{"model":"g1/qwen","schedule":` + sched + `},"g2/qwen"]}]`,
		`[{"id":"c","name":"x","strategy":"round-robin","models":["g1/qwen","g2/qwen"]}]`,
		`[{"id":"c","name":"x","strategy":"weighted","models":["g1/qwen","g2/qwen"]}]`,
		`[{"id":"c","name":"x","models":["g1/*"]}]`,
	} {
		x := comboCase(t, combos, firstFails, nil)
		if x.Fails || !strings.Contains(x.Detail, "undetermined") {
			t.Fatalf("%s: undetermined, not judged: %+v", combos, x)
		}
	}
	// An unknown strategy is priority (normalizeRoutingStrategy).
	if x := comboCase(t, `[{"id":"c","name":"x","strategy":" Bogus ","models":["g1/qwen"]}]`, firstFails, nil); !x.Fails {
		t.Fatalf("an unknown strategy runs as priority: %+v", x)
	}
}

func TestComboFirstCompositeTiers(t *testing.T) {
	steps := `[{"id":"a","model":"g1/qwen"},{"id":"b","model":"g2/qwen"}]`
	cases := []struct {
		name, tiers, conns  string
		fails, undetermined bool
		first               string
	}{
		{"default tier set", `{"defaultTier":"slow","tiers":{"fast":{"stepId":"a"},"slow":{"stepId":"b"}}}`, secondFails, true, false, "g2/qwen"},
		{"keys with spaces", `{"defaultTier":" slow ","tiers":{" fast ":{"stepId":" a "}," slow ":{"stepId":" b "}}}`, secondFails, true, false, "g2/qwen"},
		{"default step fails while array first passes", `{"defaultTier":"slow","tiers":{"slow":{"stepId":"b"}}}`, secondFails, true, false, "g2/qwen"},
		{"default tier missing", `{"defaultTier":"gone","tiers":{"fast":{"stepId":"a"},"slow":{"stepId":"b"}}}`, okConns, false, true, ""},
		{"default tier missing, one tier", `{"defaultTier":"gone","tiers":{"slow":{"stepId":"b"}}}`, secondFails, true, false, "g2/qwen"},
		{"empty tier", `{"defaultTier":"slow","tiers":{"slow":{"stepId":"  "}}}`, firstFails, true, false, "g1/qwen"},
	}
	for _, c := range cases {
		x := comboCase(t, `[{"id":"c","name":"x","models":`+steps+`,"config":{"compositeTiers":`+c.tiers+`}}]`, c.conns, nil)
		if x.Fails != c.fails || strings.Contains(x.Detail, "undetermined") != c.undetermined || !strings.Contains(x.Detail, c.first) {
			t.Errorf("%s: %+v", c.name, x)
		}
	}
}

func TestComboFirstNestedAndInvalid(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":["inner","g2/qwen"]},{"id":"d","name":"inner","models":["g1/qwen"]}]`, firstFails, nil)
	if !x.Fails || !strings.Contains(x.Detail, "g1/qwen") {
		t.Fatalf("a nested combo's first step is the first target: %+v", x)
	}
	x = comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/qwen","schedule":null}]}]`, okConns, nil)
	if !x.Fails || !strings.Contains(x.Detail, "invalid") {
		t.Fatalf("a combo with no usable step is invalid: %+v", x)
	}
}

func TestComboFirstPinnedConnection(t *testing.T) {
	conns := `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active"},{"id":"bad","provider":"gpu1","isActive":false}]`
	if x := comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/qwen","connectionId":"conn1"}]}]`, conns, nil); x.Fails {
		t.Fatalf("a pinned step is judged by its pinned connection only: %+v", x)
	}
	if x := comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen"]}]`, conns, nil); !x.Fails || !strings.Contains(x.Detail, "bad is inactive") {
		t.Fatalf("an unpinned step is judged by every connection of its provider: %+v", x)
	}
}

func TestComboClaimStatedOnce(t *testing.T) {
	f := newRouteFixture(t, "linux")
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	n := 0
	for _, x := range got {
		if strings.Contains(x.Detail, "fresh text chat request") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the claim is stated once: %d in %+v", n, got)
	}
}

func TestComboFirstMediaCatalogRule(t *testing.T) {
	// openai has image and speech catalogs in 3.8.55; gpu2 is a custom node.
	unlistedMedia := `[{"id":"c","name":"x","models":["openai/new-model","g2/qwen"]}]`
	f := func(combos, conns, version string) Finding {
		t.Helper()
		fx := newRouteFixture(t, "linux")
		fx.t.Entry.Version = version
		put(t, filepath.Join(fx.dir, "combos.json"), combos, 0600)
		put(t, filepath.Join(fx.dir, "connections.json"), conns, 0600)
		x, ok := comboFinding(fx.m.Checks(context.Background(), fx.t, DoctorInput{}), "x")
		if !ok {
			t.Fatal("no combo finding")
		}
		return x
	}
	if x := f(unlistedMedia, secondFails, "3.8.55"); x.Fails || !strings.Contains(x.Detail, "undetermined") {
		t.Fatalf("an unlisted step on a media provider is undetermined, exit unchanged: %+v", x)
	}
	// The same unlisted step on a node with no media catalog is chat.
	if x := f(`[{"id":"c","name":"x","models":["gpu2/unlisted","g1/qwen"]}]`, secondFails, "3.8.55"); !x.Fails || !strings.Contains(x.Detail, "gpu2/unlisted") {
		t.Fatalf("an unlisted step on a provider without a media catalog is judged: %+v", x)
	}
	// On another release the provider list does not apply.
	if x := f(`[{"id":"c","name":"x","models":["gpu2/unlisted"]}]`, secondFails, "3.9.0"); x.Fails || !strings.Contains(x.Detail, "undetermined") {
		t.Fatalf("another release leaves an unlisted step undetermined: %+v", x)
	}
	// A listed model is chat even on a media provider's release list.
	if x := f(`[{"id":"c","name":"x","models":["g2/qwen"]}]`, secondFails, "3.9.0"); !x.Fails {
		t.Fatalf("a listed model is a chat model on any release: %+v", x)
	}
}

func TestComboFirstHiddenThenFailingStep(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen","g2/qwen"]}]`, secondFails, func(dir string) {
		put(t, filepath.Join(dir, "hidden.json"), `{"g1":["qwen"]}`, 0600)
	})
	if !x.Fails || !strings.Contains(x.Detail, "g2/qwen") {
		t.Fatalf("a first step hidden under its node prefix is skipped: %+v", x)
	}
}

const deepseekConns = `[{"id":"ds1","provider":"deepseek","isActive":true,"testStatus":"active"},{"id":"conn2","provider":"gpu2","isActive":true,"testStatus":"error"}]`

func TestComboFirstProviderAliasHiddenThenFailingStep(t *testing.T) {
	// ds is deepseek's alias in 3.8.55; the hidden entry is stored under the id.
	x := comboCase(t, `[{"id":"c","name":"x","models":["ds/v3","g2/qwen"]}]`, deepseekConns, func(dir string) {
		put(t, filepath.Join(dir, "hidden.json"), `{"deepseek":["v3"]}`, 0600)
	})
	if !x.Fails || !strings.Contains(x.Detail, "g2/qwen") || strings.Contains(x.Detail, "ds/v3") {
		t.Fatalf("a step hidden under its provider alias is skipped: %+v", x)
	}
}

func TestComboFirstModelAliasProviderUndetermined(t *testing.T) {
	// deepseek has model aliases in 3.8.55, so v3 may equal a hidden entry
	// through one that dot does not carry.
	x := comboCase(t, `[{"id":"c","name":"x","models":["deepseek/v3","g2/qwen"]}]`, deepseekConns, func(dir string) {
		put(t, filepath.Join(dir, "hidden.json"), `{"deepseek":["other"]}`, 0600)
	})
	if x.Fails || !strings.Contains(x.Detail, "undetermined") || !strings.Contains(x.Detail, "model alias") {
		t.Fatalf("a model-alias provider with hidden models is undetermined, exit unchanged: %+v", x)
	}
}

func TestHiddenLookupReleaseAndNodeRules(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "hidden.json"), `{"deepseek":["other"],"gpu1":["qwen"]}`, 0600)
	nodes := []Node{{ID: "gpu1", Prefix: "g1"}, {ID: "gpu2", Prefix: "g2"}}
	for _, c := range []struct {
		release, provider, model string
		hidden, unknown          bool
	}{
		{"3.8.55", "g1", "qwen", true, false},       // node prefix, compared as given
		{"3.8.55", "g2", "qwen", false, false},      // custom node, never undetermined
		{"3.8.55", "kiro", "m", false, false},       // model aliases but no hidden models
		{"3.8.55", "cerebras", "m", false, false},   // built-in, no model aliases
		{"3.9.0", "cerebras", "m", false, true},     // another release, built-in hidden models exist
		{"3.9.0", "g2", "qwen", false, false},       // another release, custom node
		{"3.9.0", "deepseek", "other", true, false}, // an equal entry is hidden on any release
	} {
		hidden, unknown := f.m.hiddenModels(context.Background(), f.t, nodes, c.release)(c.provider, c.model)
		if hidden != c.hidden || unknown != c.unknown {
			t.Errorf("%s %s/%s = hidden %t unknown %t, want %t %t", c.release, c.provider, c.model, hidden, unknown, c.hidden, c.unknown)
		}
	}
}

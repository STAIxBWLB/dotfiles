package aigateway

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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
		// The other tiers follow the stored key order, not the array order.
		{"default tier missing", `{"defaultTier":"gone","tiers":{"slow":{"stepId":"b"},"fast":{"stepId":"a"}}}`, secondFails, true, false, "g2/qwen"},
		{"default step missing, stored order", `{"defaultTier":"fast","tiers":{"fast":{"stepId":"gone"},"slow":{"stepId":"b"},"other":{"stepId":"a"}}}`, secondFails, true, false, "g2/qwen"},
		// Object.entries puts array-index keys first, in numeric order.
		{"index keys first", `{"defaultTier":"gone","tiers":{"z":{"stepId":"a"},"10":{"stepId":"a"},"2":{"stepId":"b"}}}`, secondFails, true, false, "g2/qwen"},
		// A repeated trimmed name keeps its first position and last value.
		{"trimmed names alike", `{"defaultTier":"gone","tiers":{"t":{"stepId":"a"},"u":{"stepId":"a"}," t ":{"stepId":"b"}}}`, secondFails, true, false, "g2/qwen"},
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
		// The release the server reports decides, not the pin.
		put(t, filepath.Join(fx.dir, "running-version"), version, 0600)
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

// An unlisted step given by a provider alias is matched to the provider's
// connections by its id (bugs:provider-alias-connection).
func TestComboFirstAliasStepFindsItsConnections(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":["ds/v3"]}]`, deepseekConns, nil)
	if x.Fails || !strings.Contains(x.Detail, "no failing or inactive connection") {
		t.Fatalf("ds/v3 is judged by the deepseek connections: %+v", x)
	}
}

// The media guard checks the canonical provider id (bugs:media-provider-alias).
func TestComboFirstMediaAliasUndetermined(t *testing.T) {
	alias := ""
	for a, id := range providerAliasIDs {
		if id == "codex" && !mediaCatalogProviders[a] {
			alias = a
		}
	}
	if alias == "" || !mediaCatalogProviders["codex"] {
		t.Fatal("the fixture needs a codex alias missing from the media list")
	}
	x := comboCase(t, `[{"id":"c","name":"x","models":["`+alias+`/unlisted","g2/qwen"]}]`, secondFails, nil)
	if x.Fails || !strings.Contains(x.Detail, "undetermined") {
		t.Fatalf("an unlisted step on a media provider's alias is undetermined: %+v", x)
	}
}

// A pinned step's generated id includes the pin (bugs:pinned-step-generated-id).
func TestComboFirstPinnedStepID(t *testing.T) {
	combos := `[{"id":"c","name":"x","models":[{"model":"g1/qwen"},{"model":"g2/qwen","connectionId":"conn2"}],` +
		`"config":{"compositeTiers":{"defaultTier":"d","tiers":{"d":{"stepId":"x-model-2-g2-qwen-conn2"}}}}}]`
	if x := comboCase(t, combos, secondFails, nil); !x.Fails || !strings.Contains(x.Detail, "g2/qwen") {
		t.Fatalf("the default tier names the pinned step by its generated id: %+v", x)
	}
}

// An object step whose model is a wildcard is a wildcard (bugs:object-wildcard).
func TestComboFirstObjectWildcard(t *testing.T) {
	if x := comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/*"}]}]`, firstFails, nil); x.Fails || !strings.Contains(x.Detail, "wildcard") {
		t.Fatalf("an object wildcard is undetermined like the string form: %+v", x)
	}
}

// Without the model catalog no prefix maps to a node, so combos are
// undetermined rather than missing a connection (bugs:partial-catalog-verdict).
func TestComboFirstCatalogFailureUndetermined(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["g1/qwen"]}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
	put(t, filepath.Join(f.dir, "models-status"), "500", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	x, ok := comboFinding(got, "x")
	if !ok || x.Fails || !strings.Contains(x.Detail, "undetermined") || !slices.ContainsFunc(got, func(f Finding) bool { return f.Check == "routes" && f.Fails }) {
		t.Fatalf("a catalog failure leaves combos undetermined and keeps the routes failure: %+v", got)
	}
}

// The release rules follow what the server reports, not the pin
// (bugs:release-pin-as-runtime).
func TestComboFirstReleaseFromServer(t *testing.T) {
	f := newRouteFixture(t, "linux")
	f.t.Entry.Version = "3.8.55"
	put(t, filepath.Join(f.dir, "running-version"), "3.9.0", 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["gpu2/unlisted"]}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), secondFails, 0600)
	x, _ := comboFinding(f.m.Checks(context.Background(), f.t, DoctorInput{}), "x")
	if x.Fails || !strings.Contains(x.Detail, "undetermined") {
		t.Fatalf("a server on another release than the pin gets the conservative rule: %+v", x)
	}
}

// Execute mode runs a nested combo with its own strategy, and the global
// default can set it (bugs:execute-mode-child-strategy).
func TestComboFirstNestedExecuteMode(t *testing.T) {
	nested := `{"id":"d","name":"inner","strategy":"round-robin","models":["g1/qwen","g2/qwen"]}`
	if x := comboCase(t, `[{"id":"c","name":"x","config":{"nestedComboMode":"execute"},"models":["inner"]},`+nested+`]`, okConns, nil); x.Fails || !strings.Contains(x.Detail, "own strategy") {
		t.Fatalf("an execute-mode child is undetermined: %+v", x)
	}
	x := comboCase(t, `[{"id":"c","name":"x","models":["inner"]},`+nested+`]`, okConns, func(dir string) {
		put(t, filepath.Join(dir, "settings.json"), `{"comboDefaults":{"nestedComboMode":"execute"}}`, 0600)
	})
	if x.Fails || !strings.Contains(x.Detail, "own strategy") {
		t.Fatalf("the global default execute mode applies: %+v", x)
	}
}

// A fresh test that settled nothing is not reported as health
// (bugs:inconclusive-fresh-results).
func TestComboFirstInconclusiveFreshTest(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["g1/qwen"]}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), firstFails, 0600)
	var got []Finding
	add := func(check, subject, detail string, fails bool) {
		got = append(got, Finding{check, subject, detail, fails})
	}
	routes, _ := f.m.Routes(context.Background(), f.t)
	conns, _ := f.m.connections(context.Background(), f.t)
	f.m.judgeCombos(context.Background(), f.t, routes, conns, map[string]string{"conn1": "unavailable"}, map[string]any{}, nil, add)
	x, _ := comboFinding(got, "x")
	if !x.Fails || !strings.Contains(x.Detail, "stored status error") {
		t.Fatalf("an unavailable test leaves the stored error in force: %+v", x)
	}
	put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
	conns, _ = f.m.connections(context.Background(), f.t)
	got = nil
	f.m.judgeCombos(context.Background(), f.t, routes, conns, map[string]string{"conn1": "refused"}, map[string]any{}, nil, add)
	if x, _ := comboFinding(got, "x"); x.Fails || !strings.Contains(x.Detail, "did not establish") {
		t.Fatalf("a refused test does not read as health: %+v", x)
	}
}

// The catalog lists a model under its provider's alias; that owner is
// resolved to the id the connections carry (round 2 of
// bugs:provider-alias-connection).
func TestComboFirstListedAliasModelFindsItsConnections(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":["ds/v4"]}]`, deepseekConns, func(dir string) {
		put(t, filepath.Join(dir, "models.json"), `[{"provider":"ds","model":"v4","fullModel":"ds/v4"}]`, 0600)
	})
	if x.Fails || !strings.Contains(x.Detail, "no failing or inactive connection") {
		t.Fatalf("a listed ds/v4 is judged by the deepseek connections: %+v", x)
	}
}

// In execute mode OmniRoute validates every reachable reference first and
// rejects a graph past maxComboDepth (bugs:execute-depth-validation).
func TestComboFirstExecuteModeRejectsDeepGraph(t *testing.T) {
	combos := `[{"id":"c","name":"x","config":{"nestedComboMode":"execute","maxComboDepth":1},"models":["g1/qwen","child"]},` +
		`{"id":"d","name":"child","models":["grand"]},{"id":"e","name":"grand","models":["g2/qwen"]}]`
	if x := comboCase(t, combos, okConns, nil); !x.Fails || !strings.Contains(x.Detail, "maxComboDepth") {
		t.Fatalf("a graph past maxComboDepth is invalid in execute mode: %+v", x)
	}
	cycle := `[{"id":"c","name":"x","config":{"nestedComboMode":"execute"},"models":["g1/qwen","child"]},{"id":"d","name":"child","models":["x"]}]`
	if x := comboCase(t, cycle, okConns, nil); !x.Fails || !strings.Contains(x.Detail, "refers back") {
		t.Fatalf("a cycle is invalid in execute mode: %+v", x)
	}
}

// Hidden targets are filtered before any strategy picks, so a round-robin
// combo whose every chat step is hidden is invalid (bugs:all-hidden-strategy).
func TestComboFirstAllHiddenInvalidForAnyStrategy(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","strategy":"round-robin","models":["g1/qwen","g2/qwen"]}]`, okConns, func(dir string) {
		put(t, filepath.Join(dir, "hidden.json"), `{"gpu1":["qwen"],"gpu2":["qwen"]}`, 0600)
	})
	if !x.Fails || !strings.Contains(x.Detail, "every chat step is hidden") {
		t.Fatalf("an all-hidden round-robin combo is invalid: %+v", x)
	}
	if x := comboCase(t, `[{"id":"c","name":"x","strategy":"round-robin","models":["g1/qwen","g2/qwen"]}]`, okConns, nil); x.Fails || !strings.Contains(x.Detail, "round-robin") {
		t.Fatalf("a round-robin combo with a visible step stays undetermined: %+v", x)
	}
}

// Repeated references cannot make the walk unbounded (bugs:nested-path-expansion).
func TestComboFirstNestedWalkIsBounded(t *testing.T) {
	var combos []string
	for level := 0; level < 8; level++ {
		refs := strings.Repeat(`"l`+strconv.Itoa(level+1)+`",`, 10)
		combos = append(combos, `{"id":"l`+strconv.Itoa(level)+`","name":"l`+strconv.Itoa(level)+`","config":{"maxComboDepth":10},"models":[`+strings.TrimSuffix(refs, ",")+`]}`)
	}
	combos = append(combos, `{"id":"l8","name":"l8","models":["g1/qwen"]}`)
	combos[0] = strings.Replace(combos[0], `"name":"l0"`, `"name":"x"`, 1)
	combos[0] = strings.Replace(combos[0], `"id":"l0"`, `"id":"c"`, 1)
	done := make(chan Finding, 1)
	go func() {
		done <- comboCase(t, "["+strings.Join(combos, ",")+"]", okConns, func(dir string) {
			put(t, filepath.Join(dir, "hidden.json"), `{"gpu1":["qwen"]}`, 0600)
		})
	}()
	select {
	case x := <-done:
		if x.Fails && !strings.Contains(x.Detail, "hidden") {
			t.Fatalf("unexpected verdict: %+v", x)
		}
	case <-time.After(90 * time.Second):
		t.Fatal("the nested walk did not finish")
	}
}

// Execute-mode validation is bounded too (bugs:execute-dag-fanout).
func TestComboFirstExecuteValidationIsBounded(t *testing.T) {
	var combos []string
	for level := 0; level < 10; level++ {
		refs := strings.Repeat(`"l`+strconv.Itoa(level+1)+`",`, 20)
		combos = append(combos, `{"id":"l`+strconv.Itoa(level)+`","name":"l`+strconv.Itoa(level)+`","models":[`+strings.TrimSuffix(refs, ",")+`]}`)
	}
	combos = append(combos, `{"id":"l10","name":"l10","models":["g1/qwen"]}`)
	combos[0] = `{"id":"c","name":"x","config":{"nestedComboMode":"execute","maxComboDepth":10},"models":[` + strings.Repeat(`"l1",`, 19) + `"l1"]}`
	done := make(chan Finding, 1)
	go func() { done <- comboCase(t, "["+strings.Join(combos, ",")+"]", okConns, nil) }()
	select {
	case x := <-done:
		if x.Fails || !strings.Contains(x.Detail, "undetermined") {
			t.Fatalf("an exhausted validation is undetermined: %+v", x)
		}
	case <-time.After(90 * time.Second):
		t.Fatal("execute-mode validation did not finish")
	}
}

// The graph is validated before strategy support, and jev forces execute
// mode (bugs:execute-validation-strategy).
func TestComboFirstExecuteValidationBeforeStrategy(t *testing.T) {
	for _, head := range []string{
		`"strategy":"round-robin","config":{"nestedComboMode":"execute","maxComboDepth":1}`,
		`"strategy":"jev","config":{"maxComboDepth":1}`,
	} {
		combos := `[{"id":"c","name":"x",` + head + `,"models":["g1/qwen","child"]},` +
			`{"id":"d","name":"child","models":["grand"]},{"id":"e","name":"grand","models":["g2/qwen"]}]`
		if x := comboCase(t, combos, okConns, nil); !x.Fails || !strings.Contains(x.Detail, "maxComboDepth") {
			t.Fatalf("%s: a rejected graph is invalid for any strategy: %+v", head, x)
		}
	}
}

// A certainly hidden step is skipped before schedule and media uncertainty
// (bugs:hidden-step-before-uncertainty).
func TestComboFirstHiddenBeforeUncertainty(t *testing.T) {
	sched := `{"timezone":"UTC","windows":[{"days":["Mon"],"start":"09:00","end":"17:00"}]}`
	noConn := `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active"}]`
	x := comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/qwen","schedule":`+sched+`},"g2/qwen"]}]`, noConn, func(dir string) {
		put(t, filepath.Join(dir, "hidden.json"), `{"gpu1":["qwen"]}`, 0600)
	})
	if !x.Fails || !strings.Contains(x.Detail, "g2/qwen") {
		t.Fatalf("a hidden scheduled step is skipped and the next target judged: %+v", x)
	}
}

// A schedule the release's schema rejects drops its step
// (bugs:invalid-schedule-retained).
func TestComboFirstInvalidScheduleDropsStep(t *testing.T) {
	if x := comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/qwen","schedule":{}}]}]`, okConns, nil); !x.Fails || !strings.Contains(x.Detail, "invalid") {
		t.Fatalf("a lone step with an invalid schedule leaves no target: %+v", x)
	}
	bad := `{"timezone":"UTC","windows":[]}`
	if x := comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/qwen","schedule":`+bad+`},"g2/qwen"]}]`, secondFails, nil); !x.Fails || !strings.Contains(x.Detail, "g2/qwen") {
		t.Fatalf("a step with no windows is dropped and the next one judged: %+v", x)
	}
}

// Without the hidden-model list every combo is undetermined, whatever its
// strategy or listing (compliance:hidden-read-precedence).
func TestComboFirstHiddenReadFirst(t *testing.T) {
	for _, combos := range []string{
		`[{"id":"c","name":"x","models":["g9/unlisted"]}]`,
		`[{"id":"c","name":"x","strategy":"round-robin","models":["g1/qwen"]}]`,
	} {
		x := comboCase(t, combos, okConns, func(dir string) {
			put(t, filepath.Join(dir, "hidden-absent"), "", 0600)
			put(t, filepath.Join(dir, "models.json"), `[]`, 0600)
		})
		if x.Fails || !strings.Contains(x.Detail, "hidden-model list") {
			t.Fatalf("%s: a failed hidden read is reported first: %+v", combos, x)
		}
	}
}

// A timezone the zone database does not know drops the step, as Intl does
// (bugs:invalid-timezone-keeps-step).
func TestComboFirstUnknownTimezoneDropsStep(t *testing.T) {
	sched := `{"timezone":"Invalid/Zone","windows":[{"days":["Mon"],"start":"09:00","end":"17:00"}]}`
	if x := comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/qwen","schedule":`+sched+`}]}]`, okConns, nil); !x.Fails || !strings.Contains(x.Detail, "invalid") {
		t.Fatalf("a lone step with an unknown timezone leaves no target: %+v", x)
	}
}

// Execute validation follows the projected graph: a reference dropped for an
// invalid schedule is no cycle, and a cycle through a scheduled reference
// depends on the time (bugs:validate-projected-combo-graph).
func TestComboFirstExecuteValidatesProjectedGraph(t *testing.T) {
	dropped := `[{"id":"c","name":"x","config":{"nestedComboMode":"execute"},"models":["g1/qwen",{"kind":"combo-ref","comboName":"x","schedule":{"timezone":"UTC","windows":[]}}]}]`
	if x := comboCase(t, dropped, okConns, nil); x.Fails {
		t.Fatalf("a dropped self-reference is no cycle: %+v", x)
	}
	sched := `{"timezone":"UTC","windows":[{"days":["Mon"],"start":"09:00","end":"17:00"}]}`
	timed := `[{"id":"c","name":"x","config":{"nestedComboMode":"execute"},"models":["g1/qwen",{"kind":"combo-ref","comboName":"x","schedule":` + sched + `}]}]`
	if x := comboCase(t, timed, okConns, nil); x.Fails || !strings.Contains(x.Detail, "schedule") {
		t.Fatalf("a cycle through a scheduled reference is undetermined: %+v", x)
	}
}

// With unread settings and no combo depth, a depth-dependent execute verdict
// is undetermined (bugs:unknown-execute-depth).
func TestComboFirstUnknownExecuteDepth(t *testing.T) {
	chain := `[{"id":"c","name":"x","config":{"nestedComboMode":"execute"},"models":["g1/qwen","a"]},` +
		`{"id":"a","name":"a","models":["b"]},{"id":"b","name":"b","models":["g2/qwen"]}]`
	x := comboCase(t, chain, okConns, func(dir string) { put(t, filepath.Join(dir, "settings.json"), `not json`, 0600) })
	if x.Fails || !strings.Contains(x.Detail, "depth limit") {
		t.Fatalf("an unread global depth leaves the verdict undetermined: %+v", x)
	}
}

// Shared prefixes are not guessed (bugs:prefix-owner-selection).
func TestPrefixOwnersSharedAndReserved(t *testing.T) {
	by, contested := prefixOwners([]Node{{ID: "n1", Prefix: "p"}, {ID: "n2", Prefix: "p"}, {ID: "n3", Prefix: "ds"}, {ID: "n4", Prefix: "q"}})
	if by["p"] != "" || !contested["p"] || by["ds"] != "" || by["q"] != "n4" {
		t.Fatalf("by %v contested %v", by, contested)
	}
}

// maxComboDepth is read as Number() and clamped (bugs:depth-coercion).
func TestClampComboDepth(t *testing.T) {
	for _, c := range []struct {
		in   any
		want int
	}{{"1", 1}, {" 2 ", 2}, {2.7, 2}, {1e300, 10}, {0.5, 3}, {"x", 3}, {nil, 3}, {true, 1}} {
		if got := clampComboDepth(c.in); got != c.want {
			t.Errorf("clampComboDepth(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

// The unread hidden list is reported before graph validation
// (compliance:hidden-read-before-graph).
func TestComboFirstHiddenReadBeforeGraph(t *testing.T) {
	cycle := `[{"id":"c","name":"x","config":{"nestedComboMode":"execute"},"models":["g1/qwen","child"]},{"id":"d","name":"child","models":["x"]}]`
	x := comboCase(t, cycle, okConns, func(dir string) { put(t, filepath.Join(dir, "hidden-absent"), "", 0600) })
	if x.Fails || !strings.Contains(x.Detail, "hidden-model list") {
		t.Fatalf("the unread hidden list comes first: %+v", x)
	}
}

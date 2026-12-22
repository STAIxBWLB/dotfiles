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
	f.m.judgeCombos(context.Background(), f.t, routes, conns, map[string]string{"conn1": "unavailable"}, nil, add)
	x, _ := comboFinding(got, "x")
	if !x.Fails || !strings.Contains(x.Detail, "stored status error") {
		t.Fatalf("an unavailable test leaves the stored error in force: %+v", x)
	}
	put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
	conns, _ = f.m.connections(context.Background(), f.t)
	got = nil
	f.m.judgeCombos(context.Background(), f.t, routes, conns, map[string]string{"conn1": "refused"}, nil, add)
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

// Shared prefixes are not guessed (bugs:prefix-owner-selection).
func TestPrefixOwnersSharedAndReserved(t *testing.T) {
	by, contested := prefixOwners([]Node{{ID: "n1", Prefix: "p"}, {ID: "n2", Prefix: "p"}, {ID: "n3", Prefix: "ds"}, {ID: "n4", Prefix: "q"}})
	if by["p"] != "" || !contested["p"] || by["ds"] != "" || by["q"] != "n4" {
		t.Fatalf("by %v contested %v", by, contested)
	}
}

// Each shape doctor does not judge makes the combo undetermined by presence,
// with a healthy plain step before it and with a failing plain step after it,
// and the reason names what was found.
func TestComboFirstUnjudgedShapesUndetermined(t *testing.T) {
	sched := `{"timezone":"UTC","windows":[{"days":["Mon"],"start":"09:00","end":"17:00"}]}`
	cases := []struct {
		name, combo, step, reason string
	}{
		{"composite tiers", `"config":{"compositeTiers":{"defaultTier":"a","tiers":{"a":{"stepId":"s"}}}},`, "", "composite tiers"},
		{"nested combo", "", `"inner"`, "nested combo"},
		{"provider wildcard", "", `"g2/*"`, "provider wildcard"},
		{"well-formed schedule", "", `{"model":"g2/qwen","schedule":` + sched + `}`, "schedule"},
		{"malformed schedule", "", `{"model":"g2/qwen","schedule":{}}`, "schedule"},
		{"non-priority strategy", `"strategy":"round-robin",`, "", "round-robin"},
	}
	inner := `,{"id":"d","name":"inner","models":["g1/qwen"]}`
	for _, c := range cases {
		models := func(before, after string) string {
			list := []string{}
			for _, s := range []string{before, c.step, after} {
				if s != "" {
					list = append(list, s)
				}
			}
			return "[" + strings.Join(list, ",") + "]"
		}
		for _, v := range []struct {
			order, conns string
			models       string
		}{
			{"healthy step before", okConns, models(`"g1/qwen"`, "")},
			{"failing step after", secondFails, models("", `"g2/qwen"`)},
		} {
			combos := `[{"id":"c","name":"x",` + c.combo + `"models":` + v.models + `}` + inner + `]`
			x := comboCase(t, combos, v.conns, nil)
			if x.Fails || !strings.Contains(x.Detail, "undetermined") || !strings.Contains(x.Detail, c.reason) {
				t.Errorf("%s, %s: %+v", c.name, v.order, x)
			}
		}
	}
}

// A plain priority combo whose steps are all hidden is undetermined, not
// invalid.
func TestComboFirstAllHiddenUndetermined(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen","g2/qwen"]}]`, okConns, func(dir string) {
		put(t, filepath.Join(dir, "hidden.json"), `{"gpu1":["qwen"],"gpu2":["qwen"]}`, 0600)
	})
	if x.Fails || !strings.Contains(x.Detail, "undetermined") || !strings.Contains(x.Detail, "no step is left") {
		t.Fatalf("an all-hidden plain combo is undetermined: %+v", x)
	}
}

// A missing strategy is priority (comboSetup.ts:96); a pinned step is judged
// by its pinned connection only.
func TestComboFirstDefaultStrategyAndPins(t *testing.T) {
	if x := comboCase(t, `[{"id":"c","name":"x","strategy":null,"models":["g1/qwen"]}]`, firstFails, nil); !x.Fails {
		t.Fatalf("a null strategy runs as priority: %+v", x)
	}
	if x := comboCase(t, `[{"id":"c","name":"x","strategy":" Priority ","models":["g1/qwen"]}]`, firstFails, nil); !x.Fails {
		t.Fatalf("priority is trimmed and lowercased: %+v", x)
	}
}

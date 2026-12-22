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

const deepseekConns = `[{"id":"ds1","provider":"deepseek","isActive":true,"testStatus":"active"},{"id":"conn2","provider":"gpu2","isActive":true,"testStatus":"error"}]`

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

// undeterminedFor asserts x is undetermined, exit unchanged, naming reason.
func undeterminedFor(t *testing.T, what string, x Finding, reason string) {
	t.Helper()
	if x.Fails || !strings.Contains(x.Detail, "undetermined") || !strings.Contains(x.Detail, reason) {
		t.Errorf("%s: want undetermined naming %q, exit unchanged: %+v", what, reason, x)
	}
}

const (
	deepseekFails = `[{"id":"ds1","provider":"deepseek","isActive":true,"testStatus":"error"}]`
	// dsListed lists ds/v3 and deepseek/v3 so only the hidden rule decides.
	dsListed = `[{"provider":"deepseek","model":"v3","fullModel":"deepseek/v3"},{"provider":"ds","model":"v3","fullModel":"ds/v3"}]`
)

// The hidden-model list is never matched against a model: any entry under an
// identity the first step's provider could have leaves the combo
// undetermined, and an unreadable or malformed list does too (spec #699).
func TestComboFirstHiddenListUndetermined(t *testing.T) {
	plain := `[{"id":"c","name":"x","models":["g1/qwen","g2/qwen"]}]`
	hidden := func(body string) func(string) {
		return func(dir string) { put(t, filepath.Join(dir, "hidden.json"), body, 0600) }
	}
	undeterminedFor(t, "read fails", comboCase(t, plain, firstFails, func(dir string) {
		put(t, filepath.Join(dir, "hidden-fail"), "", 0600)
	}), "hidden-model list could not be read")
	undeterminedFor(t, "field absent", comboCase(t, plain, firstFails, func(dir string) {
		put(t, filepath.Join(dir, "hidden-absent"), "", 0600)
	}), "no hidden-model list")
	undeterminedFor(t, "value not a list", comboCase(t, plain, firstFails, hidden(`{"gpu2":"qwen"}`)), "not a list of strings")
	undeterminedFor(t, "entry not a string", comboCase(t, plain, firstFails, hidden(`{"gpu2":[1]}`)), "not a list of strings")
	undeterminedFor(t, "another model under the node id", comboCase(t, plain, firstFails, hidden(`{"gpu1":["other"]}`)), "entries under gpu1")
	undeterminedFor(t, "entry under the prefix as written", comboCase(t, plain, firstFails, hidden(`{"g1":["other"]}`)), "entries under g1")
	ds := func(step, body string) Finding {
		return comboCase(t, `[{"id":"c","name":"x","models":["`+step+`"]}]`, deepseekFails, func(dir string) {
			put(t, filepath.Join(dir, "models.json"), dsListed, 0600)
			put(t, filepath.Join(dir, "hidden.json"), body, 0600)
		})
	}
	undeterminedFor(t, "entry under the id, step uses the alias", ds("ds/v3", `{"deepseek":["other"]}`), "entries under deepseek")
	undeterminedFor(t, "entry under the alias, step uses the id", ds("deepseek/v3", `{"ds":["other"]}`), "entries under ds")
	// An entry only under a provider the first step cannot be leaves it judged.
	if x := comboCase(t, plain, firstFails, hidden(`{"gpu2":["qwen"],"openai":["m"]}`)); !x.Fails || !strings.Contains(x.Detail, "g1/qwen") {
		t.Errorf("an unrelated hidden entry does not hide the first step: %+v", x)
	}
	if x := ds("ds/v3", `{"openai":["m"]}`); !x.Fails {
		t.Errorf("an alias step with no hidden entry of its own is judged: %+v", x)
	}
}

// On another release than the pinned one, a first step that is no node doctor
// read is undetermined once the list has any entry; the release is the one
// the server reports, not the pin.
func TestComboFirstOtherReleaseHiddenEntries(t *testing.T) {
	run := func(step, conns, models string) Finding {
		f := newRouteFixture(t, "linux")
		f.t.Entry.Version = "3.8.55"
		put(t, filepath.Join(f.dir, "running-version"), "3.9.0", 0600)
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["`+step+`"]}]`, 0600)
		put(t, filepath.Join(f.dir, "connections.json"), conns, 0600)
		put(t, filepath.Join(f.dir, "hidden.json"), `{"openai":["m"]}`, 0600)
		if models != "" {
			put(t, filepath.Join(f.dir, "models.json"), models, 0600)
		}
		x, _ := comboFinding(f.m.Checks(context.Background(), f.t, DoctorInput{}), "x")
		return x
	}
	undeterminedFor(t, "built-in step on another release", run("deepseek/v3", deepseekFails, dsListed), "entries under openai")
	if x := run("g1/qwen", firstFails, ""); !x.Fails {
		t.Errorf("a node step is judged on another release: %+v", x)
	}
}

// A first step is judged only when the gateway lists its model string,
// whatever its provider.
func TestComboFirstUnlistedFirstStepUndetermined(t *testing.T) {
	undeterminedFor(t, "unlisted on a built-in", comboCase(t, `[{"id":"c","name":"x","models":["deepseek/new"]}]`, deepseekFails, nil), "does not list deepseek/new")
	undeterminedFor(t, "unlisted on a node", comboCase(t, `[{"id":"c","name":"x","models":["g1/new","g2/qwen"]}]`, firstFails, nil), "does not list g1/new")
	undeterminedFor(t, "context suffix", comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen[1m]"]}]`, firstFails, nil), "does not list g1/qwen[1m]")
}

// A combo with no entry in models and a non-priority strategy are
// undetermined; doctor reports no combo as invalid.
func TestComboFirstEmptyAndStrategyUndetermined(t *testing.T) {
	undeterminedFor(t, "no entry", comboCase(t, `[{"id":"c","name":"x","models":[]}]`, firstFails, nil), "no entry in models")
	undeterminedFor(t, "no models field", comboCase(t, `[{"id":"c","name":"x"}]`, firstFails, nil), "no entry in models")
	undeterminedFor(t, "round-robin", comboCase(t, `[{"id":"c","name":"x","strategy":"round-robin","models":["g1/qwen"]}]`, firstFails, nil), "round-robin")
}

// Which provider's connections serve the first step is left undetermined
// whenever OmniRoute decides it by a runtime rule doctor does not port
// (routingDoubt). Each case fails doctor before the rule existed.
func TestComboFirstRoutingDoubtUndetermined(t *testing.T) {
	gpu1Only := `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active"}]`
	// An explicit provider other than the model prefix (chat.ts credential
	// redirect).
	undeterminedFor(t, "explicit provider", comboCase(t, `[{"id":"c","name":"x","models":[{"providerId":"gpu1","model":"deepseek/v3"}]}]`, gpu1Only, func(dir string) {
		put(t, filepath.Join(dir, "models.json"), dsListed, 0600)
	}), "names provider gpu1")
	// A node whose prefix is also a provider alias.
	undeterminedFor(t, "node prefix on an alias", comboCase(t, `[{"id":"c","name":"x","models":["ds/m"]}]`, gpu1Only, func(dir string) {
		put(t, filepath.Join(dir, "nodes.json"), `[{"id":"gpu1","name":"GPU 1","prefix":"ds","baseUrl":"http://10.0.0.1:8000/v1"}]`, 0600)
		put(t, filepath.Join(dir, "models.json"), `[{"provider":"gpu1","model":"m","fullModel":"ds/m"}]`, 0600)
	}), "node prefix ds")
	// A prefix that is a provider id and an alias of another provider.
	if providerAliasIDs["agy"] == "" || !builtinProviderIDs["agy"] {
		t.Fatal("the fixture needs agy as both a provider id and an alias")
	}
	undeterminedFor(t, "id and alias", comboCase(t, `[{"id":"c","name":"x","models":["agy/m"]}]`, `[{"id":"a1","provider":"antigravity","isActive":true,"testStatus":"active"}]`, func(dir string) {
		put(t, filepath.Join(dir, "models.json"), `[{"provider":"agy","model":"m","fullModel":"agy/m"}]`, 0600)
	}), "prefix agy is both")
	// stripModelPrefix on, or settings unread, for a prefix no node owns.
	strip := func(settings string) Finding {
		return comboCase(t, `[{"id":"c","name":"x","models":["deepseek/v3"]}]`, deepseekFails, func(dir string) {
			put(t, filepath.Join(dir, "models.json"), dsListed, 0600)
			put(t, filepath.Join(dir, "settings.json"), settings, 0600)
		})
	}
	undeterminedFor(t, "stripModelPrefix", strip(`{"stripModelPrefix":true}`), "stripModelPrefix is on")
	undeterminedFor(t, "settings unread", strip(`"denied"`), "settings could not be read")
	if x := strip(`{"stripModelPrefix":false}`); !x.Fails {
		t.Errorf("with stripModelPrefix off a built-in step is judged: %+v", x)
	}
	// A node step is judged even with stripModelPrefix on.
	if x := comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen"]}]`, firstFails, func(dir string) {
		put(t, filepath.Join(dir, "settings.json"), `{"stripModelPrefix":true}`, 0600)
	}); !x.Fails {
		t.Errorf("a node step is judged with stripModelPrefix on: %+v", x)
	}
}

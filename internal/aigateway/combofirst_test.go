package aigateway

import (
	"context"
	"encoding/json"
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
	if x.Fails || !strings.Contains(x.Detail, "did not establish") || strings.Contains(x.Detail, "stored status") {
		t.Fatalf("a skipped test settles nothing and does not revive the stored error: %+v", x)
	}
	put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
	conns, _ = f.m.connections(context.Background(), f.t)
	got = nil
	f.m.judgeCombos(context.Background(), f.t, routes, conns, map[string]string{"conn1": "refused"}, map[string]any{}, nil, add)
	if x, _ := comboFinding(got, "x"); x.Fails || !strings.Contains(x.Detail, "did not establish") {
		t.Fatalf("a refused test does not read as health: %+v", x)
	}
}

// A skipped test on the first step's connection leaves doctor passing whatever
// the stored status is (bugs:skipped-test-revives-stored-failure).
func TestComboFirstSkippedTestKeepsDoctorPassing(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["g1/qwen"]}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), firstFails, 0600)
	put(t, filepath.Join(f.dir, "settings.json"), `{"modalityBridgeVisionEnabled":false,"modalityBridgeAudioEnabled":false}`, 0600)
	put(t, filepath.Join(f.dir, "skip-conn1"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if x, ok := comboFinding(got, "x"); !ok || !strings.Contains(x.Detail, "did not establish") {
		t.Fatalf("the combo is judged and inconclusive: %+v", got)
	}
	for _, x := range got {
		if x.Fails {
			t.Errorf("a skipped test must not fail doctor: %+v", x)
		}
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

// Each shape doctor does not judge makes the combo undetermined by presence,
// with a healthy plain step before it and with a failing plain step after it,
// and the reason names what was found.
func TestComboFirstUnjudgedShapesUndetermined(t *testing.T) {
	sched := `{"timezone":"UTC","windows":[{"days":["Mon"],"start":"09:00","end":"17:00"}]}`
	cases := []struct {
		name, combo, step, reason string
	}{
		{"composite tiers", `"config":{"compositeTiers":{"defaultTier":"a","tiers":{"a":{"stepId":"s"}}}},`, "", "compositeTiers"},
		{"nested combo", "", `"inner"`, "nested combo"},
		{"provider wildcard", "", `"g2/*"`, "provider wildcard"},
		{"well-formed schedule", "", `{"model":"g2/qwen","schedule":` + sched + `}`, "schedule"},
		{"malformed schedule", "", `{"model":"g2/qwen","schedule":{}}`, "schedule"},
		{"connectionId", "", `{"model":"g2/qwen","connectionId":"conn2"}`, "connectionId"},
		{"empty connectionId", "", `{"model":"g2/qwen","connectionId":""}`, "connectionId"},
		{"allowedConnectionIds", "", `{"model":"g2/qwen","allowedConnectionIds":["conn2"]}`, "allowedConnectionIds"},
		{"empty allowedConnectionIds", "", `{"model":"g2/qwen","allowedConnectionIds":[]}`, "allowedConnectionIds"},
		{"empty model part", "", `"g2/"`, "lacks a provider or a model part"},
		{"empty provider part", "", `" /qwen"`, "lacks a provider or a model part"},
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
	undeterminedFor(t, "a strategy written another way", comboCase(t, `[{"id":"c","name":"x","strategy":" Priority ","models":["g1/qwen"]}]`, firstFails, nil), "is not priority")
	if x := comboCase(t, `[{"id":"c","name":"x","strategy":"","models":["g1/qwen"]}]`, firstFails, nil); !x.Fails {
		t.Fatalf("an empty strategy runs as priority: %+v", x)
	}
	undeterminedFor(t, "two provider fields", comboCase(t, `[{"id":"c","name":"x","models":[{"providerId":"gpu1","provider":"g1","model":"g1/qwen"}]}]`, firstFails, nil), "differ")
	undeterminedFor(t, "a * anywhere", comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen","*"]}]`, firstFails, nil), "wildcard")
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
	run := func(step, conns, models, hidden string) Finding {
		f := newRouteFixture(t, "linux")
		f.t.Entry.Version = "3.8.55"
		put(t, filepath.Join(f.dir, "running-version"), "3.9.0", 0600)
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["`+step+`"]}]`, 0600)
		put(t, filepath.Join(f.dir, "connections.json"), conns, 0600)
		put(t, filepath.Join(f.dir, "hidden.json"), hidden, 0600)
		if models != "" {
			put(t, filepath.Join(f.dir, "models.json"), models, 0600)
		}
		x, _ := comboFinding(f.m.Checks(context.Background(), f.t, DoctorInput{}), "x")
		return x
	}
	undeterminedFor(t, "built-in step on another release", run("deepseek/v3", deepseekFails, dsListed, `{"openai":["m"]}`), "entries under openai")
	undeterminedFor(t, "entry under an empty provider key", run("deepseek/v3", deepseekFails, dsListed, `{"":["m"]}`), "entries under an empty provider key")
	if x := run("g1/qwen", firstFails, "", `{"openai":["m"]}`); !x.Fails {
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

// The provider rule (spec #699): doctor judges only when the prefix, the
// provider field and the model list read as one provider id, and never picks
// between them.
func TestComboFirstProviderRule(t *testing.T) {
	type setup = func(dir string)
	files := func(kv ...string) setup {
		return func(dir string) {
			for i := 0; i < len(kv); i += 2 {
				put(t, filepath.Join(dir, kv[i]), kv[i+1], 0600)
			}
		}
	}
	combo := func(step string) string { return `[{"id":"c","name":"x","models":[` + step + `]}]` }
	ds := files("models.json", dsListed)
	judged := []struct {
		name, step, conns string
		setup             setup
	}{
		{"string step on a node prefix", `"g1/qwen"`, firstFails, nil},
		{"string step on a built-in id", `"deepseek/v3"`, deepseekFails, ds},
		{"string step on an alias", `"ds/v3"`, deepseekFails, ds},
		{"provider field equal to the prefix", `{"providerId":"deepseek","model":"deepseek/v3"}`, deepseekFails, ds},
		{"alias prefix, provider field is its id", `{"providerId":"deepseek","model":"ds/v3"}`, deepseekFails, ds},
	}
	for _, c := range judged {
		if x := comboCase(t, combo(c.step), c.conns, c.setup); !x.Fails {
			t.Errorf("%s is judged and fails: %+v", c.name, x)
		}
	}
	twoNodes := `[{"id":"gpu1","name":"GPU 1","prefix":"g1","baseUrl":"http://10.0.0.1:8000/v1"},{"id":"gpu3","name":"GPU 3","prefix":"g1","baseUrl":"http://10.0.0.3:8000/v1"}]`
	node := func(prefix string) string {
		return `[{"id":"gpu1","name":"GPU 1","prefix":"` + prefix + `","baseUrl":"http://10.0.0.1:8000/v1"}]`
	}
	row := func(provider, full string) string {
		return `[{"provider":"` + provider + `","model":"m","fullModel":"` + full + `"}]`
	}
	undetermined := []struct {
		name, step, conns, reason string
		setup                     setup
	}{
		{"settings read failing", `"deepseek/v3"`, deepseekFails, "settings could not be read", files("models.json", dsListed, "settings.json", `"denied"`)},
		{"stripModelPrefix true", `"deepseek/v3"`, deepseekFails, "stripModelPrefix is on", files("models.json", dsListed, "settings.json", `{"stripModelPrefix":true}`)},
		{"provider field names a node", `{"providerId":"gpu1","model":"deepseek/v3"}`, firstFails, "names provider gpu1", ds},
		{"provider field is another alias", `{"providerId":"ds","model":"deepseek/v3"}`, deepseekFails, "names provider ds", ds},
		{"node prefix starts a catalog model ID", `"Meta-Llama/m"`, firstFails, "also begins model IDs", files("nodes.json", node("Meta-Llama"), "models.json", row("gpu1", "Meta-Llama/m"))},
		{"node prefix is a built-in id", `"openai/m"`, firstFails, "names node gpu1", files("nodes.json", node("openai"), "models.json", row("gpu1", "openai/m"))},
		{"node prefix is an alias", `"ds/m"`, firstFails, "names node gpu1", files("nodes.json", node("ds"), "models.json", row("gpu1", "ds/m"))},
		{"node prefix is an alias with no built-in target", `"aq/m"`, firstFails, "names node gpu1", files("nodes.json", node("aq"), "models.json", row("gpu1", "aq/m"))},
		{"alias with no built-in target", `"aq/m"`, firstFails, "no built-in provider id", files("models.json", row("aq", "aq/m"))},
		{"prefix two nodes share", `"g1/qwen"`, firstFails, "shared by several nodes", files("nodes.json", twoNodes)},
		{"id and alias", `"agy/m"`, `[{"id":"a1","provider":"antigravity","isActive":true,"testStatus":"error"}]`, "both a built-in provider id and an alias", files("models.json", row("agy", "agy/m"))},
		{"model list names another provider", `"g1/qwen"`, firstFails, "model list names provider gpu2", files("models.json", `[{"provider":"gpu2","model":"qwen","fullModel":"g1/qwen"}]`)},
		// Any disagreeing row vetoes, in either order (bugs:catalog-provider-conflict-lost).
		{"conflicting rows, agreeing row last", `"g1/qwen"`, firstFails, "model list names provider gpu2", files("models.json", `[{"provider":"gpu2","model":"qwen","fullModel":"g1/qwen"},{"provider":"gpu1","model":"qwen","fullModel":"g1/qwen"}]`)},
		{"conflicting rows, agreeing row first", `"g1/qwen"`, firstFails, "model list names provider gpu2", files("models.json", `[{"provider":"gpu1","model":"qwen","fullModel":"g1/qwen"},{"provider":"gpu2","model":"qwen","fullModel":"g1/qwen"}]`)},
		{"listed alias whose row names another provider", `"g1/fast"`, firstFails, "model list names provider gpu2", files("models.json", `[{"provider":"gpu2","model":"qwen","fullModel":"gpu2/qwen","alias":"g1/fast"}]`)},
		{"context suffix with a hidden entry", `"deepseek/v3[1m]"`, deepseekFails, "entries under deepseek", files("models.json", `[{"provider":"deepseek","model":"v3[1m]","fullModel":"deepseek/v3[1m]"}]`, "hidden.json", `{"deepseek":["v3"]}`)},
	}
	for _, c := range undetermined {
		undeterminedFor(t, c.name, comboCase(t, combo(c.step), c.conns, c.setup), c.reason)
	}
}

// The combo's own contribution to doctor's result, with an otherwise
// healthy inventory: an undetermined combo adds no failing finding, and a
// judged first step with no connection is the only failing finding.
func TestComboFirstExitContribution(t *testing.T) {
	run := func(step string, setup func(dir string)) []Finding {
		f := newRouteFixture(t, "linux")
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["`+step+`"]}]`, 0600)
		put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
		if setup != nil {
			setup(f.dir)
		}
		return f.m.Checks(context.Background(), f.t, DoctorInput{})
	}
	failing := func(got []Finding) []Finding {
		var out []Finding
		for _, x := range got {
			if x.Fails {
				out = append(out, x)
			}
		}
		return out
	}
	if bad := failing(run("g1/new", nil)); len(bad) != 0 {
		t.Fatalf("an undetermined combo adds no failing finding: %+v", bad)
	}
	bad := failing(run("deepseek/v3", func(dir string) { put(t, filepath.Join(dir, "models.json"), dsListed, 0600) }))
	if len(bad) != 1 || bad[0].Check != "combo" || !strings.Contains(bad[0].Detail, "no connection") {
		t.Fatalf("a judged first step with no connection is the only failure: %+v", bad)
	}
}

// One row, or several rows that all agree, leave the first step judged; the
// veto is about disagreement only (bugs:catalog-provider-conflict-lost).
func TestComboFirstAgreeingCatalogRowsJudged(t *testing.T) {
	for _, rows := range []string{
		`[{"provider":"gpu1","model":"qwen","fullModel":"g1/qwen"}]`,
		`[{"provider":"gpu1","model":"qwen","fullModel":"g1/qwen"},{"provider":"g1","model":"qwen","fullModel":"g1/qwen"},{"provider":"gpu1","model":"qwen","fullModel":"gpu1/qwen"}]`,
	} {
		x := comboCase(t, `[{"id":"c","name":"x","models":["g1/qwen"]}]`, firstFails, func(dir string) {
			put(t, filepath.Join(dir, "models.json"), rows, 0600)
		})
		if !x.Fails || !strings.Contains(x.Detail, "g1/qwen") {
			t.Errorf("%s: agreeing rows leave the step judged: %+v", rows, x)
		}
	}
}

// A configured alias records its row's provider, so an alias owned by
// another provider vetoes, with or without a row for the alias's own
// fullModel (bugs:alias-owner-veto).
func TestComboFirstAliasRowOwnerVetoes(t *testing.T) {
	openaiOK := `[{"id":"o1","provider":"openai","isActive":true,"testStatus":"active"}]`
	aliasRow := `{"provider":"openai","model":"m","fullModel":"openai/m","alias":"ds/v3"}`
	for _, rows := range []string{
		`[` + aliasRow + `]`,
		`[` + aliasRow + `,{"provider":"deepseek","model":"v3","fullModel":"ds/v3"}]`,
	} {
		x := comboCase(t, `[{"id":"c","name":"x","models":["ds/v3"]}]`, openaiOK, func(dir string) {
			put(t, filepath.Join(dir, "models.json"), rows, 0600)
		})
		undeterminedFor(t, rows, x, "model list names provider openai")
	}
}

// On another release, node membership comes from the prefix's own reading,
// not the expanded identity set (bugs:alias-expansion-bypasses-release-guard).
func TestComboFirstOtherReleaseAliasNotOnNode(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "running-version"), "3.9.0", 0600)
	put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"gpu1","name":"GPU 1","prefix":"deepseek","baseUrl":"http://10.0.0.1:8000/v1"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["ds/v3"]}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), deepseekFails, 0600)
	put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"ds","model":"v3","fullModel":"ds/v3"}]`, 0600)
	put(t, filepath.Join(f.dir, "hidden.json"), `{"openai":["m"]}`, 0600)
	x, _ := comboFinding(f.m.Checks(context.Background(), f.t, DoctorInput{}), "x")
	undeterminedFor(t, "alias step off-node on another release", x, "entries under openai")
}

// A null connectionId is no pin: the first step stays judged by every
// connection of its provider.
func TestComboFirstNullConnectionIDJudged(t *testing.T) {
	x := comboCase(t, `[{"id":"c","name":"x","models":[{"model":"g1/qwen","connectionId":null,"allowedConnectionIds":null}]}]`, firstFails, nil)
	if !x.Fails || !strings.Contains(x.Detail, "conn1") {
		t.Fatalf("a null pin is judged: %+v", x)
	}
}

// Any settings key doctor does not know leaves the combo undetermined, in the
// combo's config and in comboDefaults. The keys the dashboard writes do not.
func TestComboFirstSettingsRule(t *testing.T) {
	const (
		dashboard = `{"strategy":"priority","maxRetries":1,"retryDelayMs":2000,"fallbackDelayMs":0,"maxComboDepth":3,"trackMetrics":true,"reasoningTokenBufferEnabled":true,"handoffThreshold":0.85,"handoffModel":"","maxMessagesForSummary":30,"stickyRoundRobinLimit":3,"disableSessionStickiness":false,"resetAwareQuotaCacheTtlMs":0,"resetAwareQuotaCacheMaxStaleMs":0,"zeroLatencyOptimizationsEnabled":false}`
		config    = "its config"
		defaults  = "comboDefaults in the gateway settings"
	)
	ownKeys := strings.Replace(dashboard, `"strategy":"priority",`, "", 1)
	for _, tc := range []struct {
		name, config, settings string
		want                   []string // nil when judged
	}{
		{"context size in config", `{"contextRequirements":{"preferLargeContext":true}}`, "", []string{config, "contextRequirements"}},
		{"context size in comboDefaults", "", `"comboDefaults":{"contextRequirements":{"minContextWindow":9}}`, []string{defaults, "contextRequirements"}},
		{"eval routing off", `{"evalRouting":{"enabled":false}}`, "", []string{config, "evalRouting"}},
		{"eval routing in comboDefaults", "", `"comboDefaults":{"evalRouting":{"enabled":true}}`, []string{defaults, "evalRouting"}},
		{"zero latency on", `{"zeroLatencyOptimizationsEnabled":true}`, "", []string{config, "zeroLatencyOptimizationsEnabled"}},
		{"zero latency as a string", `{"zeroLatencyOptimizationsEnabled":"false"}`, "", []string{config, "zeroLatencyOptimizationsEnabled"}},
		{"expansion in config", `{"connectionAwareExpansion":true}`, "", []string{config, "connectionAwareExpansion"}},
		{"expansion at the top level", `{"connectionAwareExpansion":false}`, `"connectionAwareExpansion":true`, []string{"connectionAwareExpansion is on in the gateway settings"}},
		{"flatten without references", `{"nestedComboMode":"flatten"}`, `"comboDefaults":{"nestedComboMode":"flatten"}`, nil},
		{"unknown mode", `{"nestedComboMode":false}`, "", []string{config, "nestedComboMode"}},
		{"execute in defaults", `{"nestedComboMode":"flatten"}`, `"comboDefaults":{"nestedComboMode":"execute"}`, []string{defaults, "nestedComboMode"}},
		{"tiers in config", `{"compositeTiers":{"tiers":{}}}`, "", []string{config, "compositeTiers"}},
		{"strategy inside config", `{"strategy":"priority"}`, "", []string{config, "strategy"}},
		{"unknown key", `{"futureKnob":0}`, "", []string{config, "futureKnob"}},
		{"config that is a list", `[]`, "", []string{config, "not an object"}},
		{"comboDefaults that is a string", "", `"comboDefaults":"x"`, []string{defaults, "not an object"}},
		{"dashboard defaults in both", ownKeys, `"comboDefaults":` + dashboard, nil},
		{"both absent", "", "", nil},
		{"both null", "null", `"comboDefaults":null`, nil},
		{"unlisted key that is null", `{"contextRequirements":null,"futureKnob":null}`, `"comboDefaults":{"evalRouting":null}`, nil},
		{"values that pass", `{"connectionAwareExpansion":false,"compositeTiers":{}}`, `"connectionAwareExpansion":false`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := `"models":["g1/qwen","g2/qwen"]`
			if tc.config != "" {
				row += `,"config":` + tc.config
			}
			x := comboCase(t, `[{"id":"c","name":"x",`+row+`}]`, firstFails, func(dir string) {
				settings := `"modalityBridgeVisionEnabled":false`
				if tc.settings != "" {
					settings += "," + tc.settings
				}
				put(t, filepath.Join(dir, "settings.json"), "{"+settings+"}", 0600)
			})
			if tc.want == nil {
				if !x.Fails {
					t.Fatalf("the combo must stay judged: %+v", x)
				}
				return
			}
			if x.Fails || !strings.Contains(x.Detail, "undetermined") {
				t.Fatalf("the combo must be undetermined: %+v", x)
			}
			for _, want := range tc.want {
				if !strings.Contains(x.Detail, want) {
					t.Errorf("the reason must hold %q: %s", want, x.Detail)
				}
			}
		})
	}
}

// While any test outcome is unknown or missing, no combo suggests --test.
func TestComboFirstTestOutcomes(t *testing.T) {
	const x = `[{"id":"c","name":"x","models":["g1/qwen"]}]`
	run := func(conns, flag string, tests bool) (Finding, []Finding) {
		t.Helper()
		f := newRouteFixture(t, "linux")
		put(t, filepath.Join(f.dir, "combos.json"), x, 0600)
		put(t, filepath.Join(f.dir, "connections.json"), conns, 0600)
		if flag != "" {
			put(t, filepath.Join(f.dir, flag), "", 0600)
		}
		got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: tests})
		combo, _ := comboFinding(got, "x")
		return combo, got
	}
	const advice = "doctor --test"
	combo, got := run(firstFails, "test-status-500", true)
	if !combo.Fails || strings.Contains(combo.Detail, advice) || !strings.Contains(combo.Detail, testsNext) || !hasFailing(got, "tests", "conn1", unknownTestNext) {
		t.Errorf("a lost reply with a stored failure: %+v", got)
	}
	// conn1 fails its fresh test and conn2, of another provider, loses its reply.
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), x, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
	put(t, filepath.Join(f.dir, "fail-conn1"), "", 0600)
	put(t, filepath.Join(f.dir, "badjson-conn2"), "", 0600)
	got = f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if combo, _ := comboFinding(got, "x"); !combo.Fails || strings.Contains(combo.Detail, advice) || !strings.Contains(combo.Detail, testsNext) || !hasFailing(got, "tests", "conn2", unknownTestNext) {
		t.Errorf("a lost reply of another provider: %+v", got)
	}
	combo, got = run(strings.Replace(okConns, `"isActive":true`, `"isActive":false`, 1), "activate-after-first-read", true)
	if combo.Fails || !strings.Contains(combo.Detail, "did not establish the health of connection conn1") || strings.Contains(combo.Detail, advice) || !hasFailing(got, "tests", "conn1", "no fresh result") {
		t.Errorf("a connection without a result: %+v", got)
	}
	// The same late connection takes the advice from a combo that fails.
	late := strings.Replace(firstFails, `"provider":"gpu2","isActive":true`, `"provider":"gpu2","isActive":false`, 1)
	f = newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), x, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), late, 0600)
	put(t, filepath.Join(f.dir, "fail-conn1"), "", 0600)
	put(t, filepath.Join(f.dir, "activate-after-first-read"), "", 0600)
	got = f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if combo, _ := comboFinding(got, "x"); !combo.Fails || strings.Contains(combo.Detail, advice) {
		t.Errorf("a late connection of another provider: %+v", got)
	}
	// With every outcome known, and without --test, the advice stays.
	if combo, got = run(firstFails, "fail-conn1", true); !combo.Fails || !strings.Contains(combo.Detail, advice) {
		t.Errorf("a failed test: %+v", got)
	}
	if combo, got = run(firstFails, "", false); !combo.Fails || !strings.Contains(combo.Detail, advice) {
		t.Errorf("without --test: %+v", got)
	}
}

// An empty settings reply is not an empty settings object.
func TestComboFirstEmptySettingsReply(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		judged bool
	}{"204": {"", false}, "blank 200": {" \n", false}, "empty object": {"{}", true}} {
		f := newRouteFixture(t, "linux")
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["g1/qwen"]}]`, 0600)
		put(t, filepath.Join(f.dir, "connections.json"), `[]`, 0600)
		put(t, filepath.Join(f.dir, "settings-raw"), tc.body, 0600)
		got := f.m.Checks(context.Background(), f.t, DoctorInput{})
		x, _ := comboFinding(got, "x")
		if x.Fails != tc.judged || strings.Contains(x.Detail, "settings could not be read") == tc.judged {
			t.Errorf("%s: %+v", name, x)
		}
		if hasFailing(got, "bridges", "", "is empty") == tc.judged {
			t.Errorf("%s: the bridge check must fail only without a document: %+v", name, got)
		}
	}
}

// A model step whose model shares a combo's name is still a model step.
func TestComboFirstModelNamedLikeCombo(t *testing.T) {
	for _, tc := range []struct {
		step, other string
		judged      bool
	}{
		{`{"kind":"model","providerId":"g1","model":"qwen"}`, "qwen", true},
		{`{"provider":"g1","model":"qwen"}`, "qwen", true},
		{`"qwen"`, "qwen", false},
		{`{"model":"qwen"}`, "qwen", false},
		{`{"kind":"model","model":"qwen"}`, "qwen", false},
	} {
		x := comboCase(t, `[{"id":"c","name":"x","models":[`+tc.step+`]},{"id":"d","name":"`+tc.other+`","models":["g2/qwen"]}]`, firstFails, nil)
		if x.Fails != tc.judged {
			t.Errorf("%s beside combo %s: want judged %v, got %+v", tc.step, tc.other, tc.judged, x)
		}
	}
}

// A first target without a connection points at the tests finding as well
// while another provider's outcome is unknown.
func TestComboFirstMissingConnectionAfterLostReply(t *testing.T) {
	for _, lost := range []bool{true, false} {
		f := newRouteFixture(t, "linux")
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["g1/qwen"]}]`, 0600)
		put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn2","provider":"gpu2","isActive":true}]`, 0600)
		if lost {
			put(t, filepath.Join(f.dir, "badjson-conn2"), "", 0600)
		}
		x, _ := comboFinding(f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}), "x")
		if !x.Fails || !strings.Contains(x.Detail, "Add a connection") || strings.Contains(x.Detail, testsNext) != lost {
			t.Errorf("lost reply %v: %+v", lost, x)
		}
	}
}

func TestComboListedMarks(t *testing.T) {
	const steps = `"models":[{"kind":"model","id":"a","model":"g1/qwen"},{"kind":"model","id":"b","model":"g2/qwen"}]`
	const mark = `,"hiddenMembers":[{"endpoint":"chat","stepId":"a"}]`
	for _, tc := range []struct {
		name, fields, version, want string
		fails                       bool
	}{
		{"skip", steps + mark, providerAliasRelease, "g2/qwen", true},
		{"pin on another release", strings.Replace(steps, `"id":"a"`, `"id":"a","connectionId":"conn1"`, 1) + mark, "3.9.0", "undetermined", false},
		{"pin without marks", strings.Replace(steps, `"id":"a"`, `"id":"a","connectionId":"conn1"`, 1), providerAliasRelease, "undetermined", false},
		{"other release", steps + mark, "3.9.0", "g1/qwen", false},
		{"legacy", steps, providerAliasRelease, "g1/qwen", false},
		{"exact id", steps + strings.Replace(mark, `"a"`, `" a"`, 1), providerAliasRelease, "undetermined", false},
		{"duplicate id", strings.Replace(steps, `"b"`, `"a"`, 1) + mark, providerAliasRelease, "undetermined", false},
		{"no match", steps + strings.Replace(mark, `"a"`, `"z"`, 1), providerAliasRelease, "undetermined", false},
		{"missing id", steps + `,"hiddenMembers":[{"endpoint":"chat"}]`, providerAliasRelease, "undetermined", false},
		{"other endpoint", steps + strings.Replace(mark, "chat", "images", 1), providerAliasRelease, "g1/qwen", false},
		{"malformed hidden pin", strings.Replace(steps, `"id":"a"`, `"id":"a","connectionId":123`, 1) + mark, providerAliasRelease, "undetermined", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := comboCase(t, `[{"id":"c","name":"x",`+tc.fields+`}]`, secondFails, func(dir string) { put(t, filepath.Join(dir, "running-version"), tc.version, 0600) })
			if x.Fails != tc.fails || !strings.Contains(x.Detail, tc.want) {
				t.Fatalf("%+v", x)
			}
		})
	}
	x := comboCase(t, `[{"id":"c","name":"x",`+steps+mark+`}]`, secondFails, func(dir string) { put(t, filepath.Join(dir, "hidden-absent"), "", 0600) })
	undeterminedFor(t, "unreadable list", x, "hidden-model list")
}

func TestComboListedSearchPrefix(t *testing.T) {
	c := comboFrom(map[string]any{"name": "x", "hiddenMembers": []any{}, "models": []any{
		map[string]any{"id": "a", "kind": "model", "model": "tavily/search"},
		map[string]any{"id": "b", "kind": "model", "model": "codex/gpt-5"},
	}})
	env := comboEnv{release: providerAliasRelease, stripKnown: true, hidden: map[string]int{},
		nodes:            []Node{{ID: "gpu1", Prefix: "tavily"}},
		listed:           func(model string) bool { return model == "codex/gpt-5" },
		catalogProviders: func(string) []string { return nil }}
	if got := resolveComboFirst(c, nil, env); got.outcome != comboUndetermined {
		t.Fatalf("search prefix: %+v", got)
	}
}

func TestListedConnectionPins(t *testing.T) {
	const pool = `[{"id":"good","provider":"gpu1","isActive":true},{"id":"bad","provider":"gpu1","isActive":false},{"id":"other","provider":"gpu2","isActive":true}]`
	for _, tc := range []struct {
		fields, want string
		fail         bool
	}{
		{`"connectionId":"absent-secret"`, "not in the gateway inventory", true},
		{`"connectionId":"good"`, "no failing", false},
		{`"connectionId":"bad"`, "bad is inactive", true},
		{`"allowedConnectionIds":["bad","absent-secret","good"]`, "Another connection", false},
		{`"allowedConnectionIds":[]`, "bad is inactive", true},
		{`"allowedConnectionIds":["other"]`, "undetermined", false},
		{`"connectionId":"noauth"`, "undetermined", false},
		{`"connectionId":"env:test"`, "undetermined", false},
		{`"connectionId":"a|fp|b"`, "undetermined", false},
		{`"connectionId":""`, "undetermined", false},
		{`"connectionId":2`, "undetermined", false},
		{`"allowedConnectionIds":"good"`, "undetermined", false},
		{`"allowedConnectionIds":[""]`, "undetermined", false},
		{`"allowedConnectionIds":[1]`, "undetermined", false},
		{`"connectionId":"good","allowedConnectionIds":["good"]`, "undetermined", false},
		{`"connectionId":"good","allowedConnectionIds":[]`, "no failing", false},
	} {
		stepID := "step"
		if strings.Contains(tc.fields, "absent-secret") {
			stepID += "-absent-secret"
		}
		row := `[{"id":"c","name":"x","hiddenMembers":[],"models":[{"kind":"model","id":"` + stepID + `","model":"g1/qwen",` + tc.fields + `}]}]`
		x := comboCase(t, row, pool, nil)
		if x.Fails != tc.fail || !strings.Contains(x.Detail, tc.want) || strings.Contains(x.Detail, "absent-secret") {
			t.Errorf("%s: %+v", tc.fields, x)
		}
	}
}

func TestListedPinHealth(t *testing.T) {
	r := comboFirst{provider: "openai", step: comboStep{model: "openai/m", pins: []string{"down", "check"}}}
	conns := []connection{{ID: "down", Provider: "openai"}, {ID: "check", Provider: "openai", Active: true}, {ID: "outside", Provider: "openai"}}
	for _, tc := range []struct {
		status, fresh, want string
		fail                bool
	}{
		{"active", "error", "did not establish", false},
		{"credits_exhausted", "", "out of credits", false},
		{"active", "failed", "failed its fresh test", true},
	} {
		conns[1].Test = tc.status
		var fresh map[string]string
		if tc.fresh != "" {
			fresh = map[string]string{"check": tc.fresh}
		}
		detail, fail := judgeFirst(r, conns, fresh, "retry")
		if fail != tc.fail || !strings.Contains(detail, tc.want) || !strings.Contains(detail, "down is inactive") || strings.Contains(detail, "outside") {
			t.Errorf("%s: %s", tc.want, detail)
		}
	}
}

func TestCompositeTierChain(t *testing.T) {
	const chain = `{"defaultTier":"start","tiers":{"end":{"stepId":"a"},"start":{"stepId":"b","fallbackTier":"end"}}}`
	const models = `"models":[{"kind":"model","id":"a","model":"g1/qwen"},{"kind":"model","id":"b","model":"g2/qwen"}]`
	const marks = `,"hiddenMembers":[]`
	config := `"config":{"compositeTiers":` + chain + `}`
	for _, tc := range []struct {
		name, fields, version, defaults, want string
		fails                                 bool
	}{
		{"ordered", config + "," + models + marks, providerAliasRelease, "", "g2/qwen", true},
		{"hidden", config + "," + models + `,"hiddenMembers":[{"endpoint":"chat","stepId":"b"}]`, providerAliasRelease, "", "g1/qwen", false},
		{"other release", config + "," + models + marks, "3.9.0", "", "undetermined", false},
		{"no marks", config + "," + models, providerAliasRelease, "", "undetermined", false},
		{"defaults", models + marks, providerAliasRelease, chain, "comboDefaults", false},
		{"other setting", strings.Replace(config, `"compositeTiers"`, `"unknown":true,"compositeTiers"`, 1) + "," + models + marks, providerAliasRelease, "", "unknown", false},
		{"nested", config + "," + strings.Replace(models, `"kind":"model"`, `"kind":"combo-ref"`, 1) + marks, providerAliasRelease, "", "nested", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := comboCase(t, `[{"id":"c","name":"x",`+tc.fields+`}]`, secondFails, func(dir string) {
				put(t, filepath.Join(dir, "running-version"), tc.version, 0600)
				if tc.defaults != "" {
					put(t, filepath.Join(dir, "settings.json"), `{"comboDefaults":{"compositeTiers":`+tc.defaults+`}}`, 0600)
				}
			})
			if x.Fails != tc.fails || !strings.Contains(x.Detail, tc.want) {
				t.Fatalf("%+v", x)
			}
		})
	}
}

func TestTierStepsInvalid(t *testing.T) {
	for _, raw := range []string{
		`false`, `[]`, `{"tiers":{"t":{"stepId":"a"}}}`,
		`{"defaultTier":"t","tiers":[]}`,
		`{"defaultTier":"t","tiers":{"t":null}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":""}}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":2}}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":"a","extra":null}}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":"a","fallbackTier":""}}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":"a","fallbackTier":2}}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":"a","fallbackTier":"unknown"}}}`,
		`{"defaultTier":" t","tiers":{" t":{"stepId":"a"}}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":" a"}}}`,
		`{"defaultTier":"t","tiers":{"t":{"stepId":"a","fallbackTier":"t"}}}`,
	} {
		var cfg any
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		if _, why := tierSteps(cfg, []comboStep{{id: "a"}}); why == "" {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestNestedComboScope(t *testing.T) {
	const ref = `{"kind":"combo-ref","id":"r","comboName":"inner"}`
	const parent = `{"name":"outer","hiddenMembers":[],"models":[` + ref + `]}`
	const child = `{"name":"inner","hiddenMembers":[],"models":[{"kind":"model","id":"s","model":"openai/m","connectionId":"down"}]}`
	hidden := strings.Replace(child, `"hiddenMembers":[]`, `"hiddenMembers":[{"endpoint":"chat","stepId":"s"}]`, 1)
	for _, tc := range []struct {
		name, outer, inner, defaults string
		want                         comboFirstOutcome
		reason                       string
	}{
		{"pin", parent, child, "flatten", comboResolved, ""},
		{"null", parent, child, "", comboResolved, ""},
		{"defaults execute", parent, child, "execute", comboUndetermined, `nested combo "inner"`},
		{"wrong release", parent, child, "", comboUndetermined, ""},
		{"no parent marks", strings.Replace(parent, `"hiddenMembers":[],`, "", 1), child, "", comboUndetermined, ""},
		{"no child marks", parent, strings.Replace(child, `"hiddenMembers":[],`, "", 1), "", comboUndetermined, `nested combo "inner" lacks hiddenMembers`},
		{"duplicate child", parent, child + "," + child, "", comboUndetermined, `nested combo "inner" is ambiguous`},
		{"self", strings.Replace(parent, "inner", "outer", 1), child, "", comboUndetermined, `nested combo "outer"`},
		{"marked ref", strings.Replace(parent, "[]", `[{"endpoint":"chat","stepId":"r"}]`, 1), child, "", comboUndetermined, `nested combo "inner"`},
		{"child ID also marked on a parent model", `{"name":"outer","hiddenMembers":[{"endpoint":"chat","stepId":"s"}],"models":[{"id":"s","kind":"model","model":"openai/old"},` + ref + `]}`, child, "", comboResolved, ""},
		{"hidden child", parent, hidden, "", comboRejected, `nested combo "inner" contributes no visible chat step`},
		{"empty child", parent, `{"name":"inner","hiddenMembers":[],"models":[]}`, "", comboRejected, `nested combo "inner" contributes no visible chat step`},
		{"missing child", parent, `{"name":"different"}`, "", comboUndetermined, `nested combo "inner" is missing`},
		{"duplicate child steps", parent, `{"name":"inner","hiddenMembers":[],"models":[{"id":"a","kind":"model","model":"openai/m"},{"id":"a","kind":"model","model":"openai/n"}]}`, "", comboUndetermined, `nested combo "inner" has invalid chat steps: two listed steps have the same ID`},
		{"other route", strings.Replace(parent, `"models"`, `"routes":{"embeddings":[]},"models"`, 1), hidden, "", comboUndetermined, ""},
		{"unknown child setting", parent, strings.Replace(child, `"models"`, `"config":{"unknown":true},"models"`, 1), "", comboUndetermined, `nested combo "inner"`},
		{"invalid child models", parent, `{"name":"inner","hiddenMembers":[],"models":false}`, "", comboUndetermined, `nested combo "inner" has no models list`},
		{"scheduled", strings.Replace(parent, `"comboName"`, `"schedule":null,"comboName"`, 1), child, "", comboUndetermined, `nested combo "inner"`},
		{"invalid later child", strings.Replace(parent, ref, `{"id":"m","kind":"model","model":"openai/m"},`+ref, 1), strings.Replace(child, `"kind":"model"`, `"kind":"provider-wildcard"`, 1), "", comboUndetermined, `nested combo "inner"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rows []map[string]any
			if err := json.Unmarshal([]byte("["+tc.outer+","+tc.inner+"]"), &rows); err != nil {
				t.Fatal(err)
			}
			var all []Combo
			for _, row := range rows {
				all = append(all, comboFrom(row))
			}
			env := comboEnv{release: providerAliasRelease, stripKnown: true, hidden: map[string]int{}, listed: func(string) bool { return true }, catalogProviders: func(string) []string { return nil }}
			if tc.name == "wrong release" {
				env.release = "other"
			}
			var mode any
			if tc.defaults != "" {
				mode = tc.defaults
			}
			env.comboDefaultsReason = settingsReason(map[string]any{"nestedComboMode": mode}, "defaults", true)
			got := resolveComboFirst(all[0], all, env)
			if got.outcome != tc.want || !strings.Contains(got.reason, tc.reason) || tc.name == "empty child" && strings.Contains(got.reason, "hidden") {
				t.Fatalf("%+v", got)
			}
			if tc.want == comboResolved {
				detail, fail := judgeFirst(got, []connection{{ID: "down", Provider: "openai"}, {ID: "up", Provider: "openai", Active: true}}, nil, "retry")
				if !fail || !strings.Contains(detail, "down is inactive") {
					t.Fatal(detail)
				}
			}
		})
	}
}

package aigateway

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/unicode"
)

func onpremFixture(t *testing.T, conns string) routeFixture {
	t.Helper()
	f, _ := providerFixture(t, conns)
	put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"openai-compatible-chat-a","prefix":"g1","type":"openai-compatible"},{"id":"anthropic-compatible-b","prefix":"g2","type":"anthropic-compatible"}]`, 0600)
	return f
}

func TestComboSetRefusesCloudTargetOnPrem(t *testing.T) {
	const conns = `[{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true},{"id":"conn1","provider":"openai-compatible-chat-a","isActive":true}]`
	const settings = `{"modelAliases":{"smart":"anthropic/claude-x"},"wildcardAliases":[{"pattern":"team-*","target":"openai/gpt-x"}]}`
	for _, target := range []string{"anthropic/claude-x", "openai/gpt-x", "gpt-9", "claude-new", "smart", "team-a", "combo:cloud", "cloud"} {
		f := onpremFixture(t, conns)
		f.t.Entry.OnpremCombos = []string{"coding"}
		put(t, filepath.Join(f.dir, "settings.json"), settings, 0600)
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/qwen"]},{"id":"c2","name":"cloud","models":["anthropic/claude-x"]}]`, 0600)
		_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"openai-compatible-chat-a/qwen", target}, false)
		if err == nil || !strings.Contains(err.Error(), "onprem_combos") {
			t.Errorf("%s must be refused: %v", target, err)
		}
		if strings.Contains(f.requests(t), "PATCH") || stateFiles(t, f) != "" {
			t.Errorf("%s: the refusal must come before any snapshot or write", target)
		}
	}
	f := onpremFixture(t, conns)
	f.t.Entry.OnpremCombos = []string{"coding"}
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/qwen",{"kind":"combo-ref","comboName":"inner"}]},{"id":"c2","name":"inner","models":["openai-compatible-chat-a/qwen"]},{"id":"c3","name":"cloud","models":["openai-compatible-chat-a/qwen"]}]`, 0600)
	if _, err := f.m.ComboSet(t.Context(), f.t, "inner", []string{"anthropic/claude-x"}, false); err == nil || !strings.Contains(err.Error(), "combo coding is in onprem_combos") {
		t.Errorf("a combo an on-premises combo reaches must be guarded: %v", err)
	}
	// A stored bare name counts as a reference too.
	refs := load(t, filepath.Join(f.dir, "combos.json"))
	put(t, filepath.Join(f.dir, "combos.json"), strings.Replace(refs, `{"kind":"combo-ref","comboName":"inner"}`, `"inner"`, 1), 0600)
	if _, err := f.m.ComboSet(t.Context(), f.t, "inner", []string{"anthropic/claude-x"}, false); err == nil || !strings.Contains(err.Error(), "combo coding is in onprem_combos") {
		t.Errorf("a bare reference must be guarded: %v", err)
	}
	put(t, filepath.Join(f.dir, "combos.json"), refs, 0600)
	if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"anthropic-compatible-b/qwen"}, false); err != nil {
		t.Errorf("a node target must pass: %v", err)
	}
	if _, err := f.m.ComboSet(t.Context(), f.t, "cloud", []string{"anthropic/claude-x"}, false); err != nil {
		t.Errorf("a combo outside onprem_combos may go to the cloud: %v", err)
	}
}

// combo set and doctor accept the same steps, and neither reads an alias route.
// The settings and the alias table here would send several refused names to a
// cloud provider, and must not turn an accepted step away.
func TestOnPremGuardAcceptsOnlyProof(t *testing.T) {
	const (
		cloud    = "is served by the cloud provider"
		unproven = "is not proven to be on-premises"
	)
	const nodes = `[{"id":"openai-compatible-chat-a","type":"openai-compatible","prefix":"g1"},{"id":"anthropic-compatible-b","type":"anthropic-compatible","prefix":"g2"},
		{"id":"n-alias","type":"openai-compatible","prefix":"cc"},{"id":"n-id","type":"openai-compatible","prefix":"deepseek"},
		{"id":"openai-compatible-responses-space","type":"openai-compatible","prefix":"Meta-Llama"},{"id":"twin1","type":"openai-compatible","prefix":"twin"},
		{"id":"twin2","type":"openai-compatible","prefix":"twin"},{"id":"openai-compatible-chat-sys","type":"systemone-compatible","prefix":"s1"}]`
	const conns = `[{"id":"conn1","provider":"openai-compatible-chat-a","isActive":true},{"id":"conn2","provider":"anthropic-compatible-b","isActive":true},{"id":"a1","provider":"anthropic","isActive":true}]`
	const settings = `{"stripModelPrefix":true,"modelAliases":{"Team*":"openai/gpt-4o","qwen":"openai/gpt-4o"},"wildcardAliases":[{"pattern":"*","target":"openai/gpt-4o"}]}`
	for _, tc := range []struct{ name, step, want string }{
		{"node prefix", `"g1/qwen"`, unproven},
		{"node ID", `"openai-compatible-chat-a/qwen"`, ""},
		{"node of the other type", `"anthropic-compatible-b/qwen"`, ""},
		{"model ID with a slash", `"openai-compatible-chat-a/openai/gpt-oss"`, ""},
		{"ID of a node with a catalog prefix", `"openai-compatible-responses-space/llama"`, ""},
		{"provider field by ID", `{"model":"openai-compatible-chat-a/qwen","providerId":"openai-compatible-chat-a"}`, ""},
		{"provider field by prefix", `{"kind":"model","model":"openai-compatible-chat-a/qwen","provider":"g1"}`, unproven},
		{"pinned to its node", `{"model":"openai-compatible-chat-a/qwen","connectionId":"conn1","allowedConnectionIds":["conn1"]}`, ""},
		{"null fields", `{"model":"openai-compatible-chat-a/qwen","providerId":null,"connectionId":null,"allowedConnectionIds":null}`, ""},
		{"reference to proven steps", `{"kind":"combo-ref","comboName":"local"}`, ""},
		{"bare reference", `"local"`, ""},
		{"cloud provider", `"openai/gpt-4o"`, cloud},
		{"reference to a cloud step", `{"kind":"combo-ref","comboName":"cloud"}`, cloud},
		{"bare model", `"qwen-7b"`, unproven},
		{"stored alias", `"team-fast"`, unproven},
		{"wildcard key in modelAliases", `"teamfast"`, unproven},
		{"unknown prefix", `"nope/qwen"`, unproven},
		{"built-in provider", `"mistral/large"`, unproven},
		{"node prefix that is a built-in alias", `"cc/qwen"`, unproven},
		{"node prefix that is a built-in ID", `"deepseek/v3"`, unproven},
		{"node prefix that is a catalog namespace", `"Meta-Llama/llama"`, unproven},
		{"prefix of two nodes", `"twin/qwen"`, unproven},
		{"node of a type OmniRoute does not match", `"openai-compatible-chat-sys/qwen"`, unproven},
		{"no model", `"openai-compatible-chat-a/"`, unproven},
		{"wildcard", `"openai-compatible-chat-a/*"`, unproven},
		{"provider field of another node", `{"model":"openai-compatible-chat-a/qwen","providerId":"anthropic-compatible-b"}`, unproven},
		{"cloud provider field", `{"model":"openai-compatible-chat-a/qwen","provider":"openai"}`, unproven},
		{"provider field that is no string", `{"model":"openai-compatible-chat-a/qwen","provider":7}`, unproven},
		{"bare model with a provider field", `{"model":"qwen","providerId":"openai-compatible-chat-a"}`, unproven},
		{"pinned to another node", `{"model":"openai-compatible-chat-a/qwen","connectionId":"conn2"}`, unproven},
		{"allowed on an unlisted connection", `{"model":"openai-compatible-chat-a/qwen","allowedConnectionIds":["conn1","gone"]}`, unproven},
		{"malformed pin", `{"model":"openai-compatible-chat-a/qwen","allowedConnectionIds":"conn1"}`, unproven},
		{"unknown kind", `{"kind":"router","model":"openai-compatible-chat-a/qwen"}`, unproven},
		{"unknown shape", `7`, unproven},
		{"reference to an empty combo", `{"kind":"combo-ref","comboName":"empty"}`, unproven},
		{"reference to no combo", `{"kind":"combo-ref","comboName":"gone"}`, unproven},
		{"reference to an unproven step", `{"kind":"combo-ref","comboName":"loose"}`, unproven},
		{"cycle", `{"kind":"combo-ref","comboName":"loop"}`, unproven},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := onpremFixture(t, conns)
			f.t.Entry.Providers = nil
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "nodes.json"), nodes, 0600)
			put(t, filepath.Join(f.dir, "settings.json"), settings, 0600)
			put(t, filepath.Join(f.dir, "aliases.json"), `{"team-fast":"openai/gpt-4o"}`, 0600)
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/first",`+tc.step+`]},
				{"id":"c2","name":"local","models":["openai-compatible-chat-a/qwen","anthropic-compatible-b/qwen"]},{"id":"c3","name":"cloud","models":["anthropic/claude-x"]},
				{"id":"c4","name":"empty","models":[]},{"id":"c5","name":"loose","models":["qwen-7b"]},
				{"id":"c6","name":"loop","models":[{"kind":"combo-ref","comboName":"loop"}]}]`, 0600)
			got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem")
			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || !strings.Contains(got[0].Detail, tc.want)) {
				t.Errorf("doctor: want %q, got %+v", tc.want, got)
			}
			combos, err := f.m.combos(t.Context(), f.t)
			if err != nil {
				t.Fatal(err)
			}
			err = f.m.onpremGuard(t.Context(), f.t, combos, combos[0], anyList(combos[0].raw["models"]))
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("guard: want %q, got %v", tc.want, err)
			}
			if strings.Contains(f.requests(t), "/alias") {
				t.Error("an alias route was read")
			}
		})
	}
}

// The command itself takes plain targets.
func TestComboSetOnPremWithAliasesAndStripping(t *testing.T) {
	for target, ok := range map[string]bool{"g2/qwen": false, "anthropic-compatible-b/qwen": true, "combo:local": true, "team-fast": false, "teamfast": false, "openai/gpt-4o": false} {
		f := onpremFixture(t, `[{"id":"conn1","provider":"openai-compatible-chat-a","isActive":true}]`)
		f.t.Entry.OnpremCombos = []string{"coding"}
		put(t, filepath.Join(f.dir, "settings.json"), `{"stripModelPrefix":true,"modelAliases":{"Team*":"openai/gpt-4o"}}`, 0600)
		put(t, filepath.Join(f.dir, "aliases.json"), `{"team-fast":"openai/gpt-4o"}`, 0600)
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/qwen"]},{"id":"c2","name":"local","models":["openai-compatible-chat-a/qwen"]}]`, 0600)
		_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"openai-compatible-chat-a/qwen", target}, false)
		if (err == nil) != ok || strings.Contains(f.requests(t), "PATCH") != ok || strings.Contains(f.requests(t), "/alias") {
			t.Errorf("%s: want accepted %v, got %v\n%s", target, ok, err, f.requests(t))
		}
	}
}

// OmniRoute reads a string step that equals a combo name as that combo, also
// with a slash. Only a new ambiguous target is refused.
func TestOnPremGuardRefusesSlashReferences(t *testing.T) {
	for _, tc := range []struct {
		name, step, target string
		refused            bool
	}{
		{"string", `"openai-compatible-chat-a/chat"`, "openai-compatible-chat-a/chat", false},
		{"explicit model", `{"kind":"model","model":"openai-compatible-chat-a/chat"}`, "openai-compatible-chat-a/chat", false},
		{"string with spaces", `" openai-compatible-chat-a/chat "`, "openai-compatible-chat-a/chat", true},
		{"object is a model", `{"model":"openai-compatible-chat-a/chat"}`, "openai-compatible-chat-a/chat", false},
		{"explicit reference", `{"kind":"combo-ref","comboName":"openai-compatible-chat-a/chat"}`, "combo:openai-compatible-chat-a/chat", false},
		{"by node ID", `"anthropic-compatible-b/chat"`, "anthropic-compatible-b/chat", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := onpremFixture(t, `[]`)
			f.t.Entry.Providers = nil
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[`+tc.step+`]},{"id":"c2","name":"openai-compatible-chat-a/chat","models":["anthropic-compatible-b/qwen"]}]`, 0600)
			got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem")
			if (len(got) != 0) != tc.refused {
				t.Errorf("doctor: want refused %v, got %+v", tc.refused, got)
			}
			_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{tc.target}, true)
			if (err != nil) != tc.refused {
				t.Errorf("combo set: want refused %v, got %v", tc.refused, err)
			}
		})
	}
}

// A missing, malformed, untrimmed or repeated field never proves a route.
func TestOnPremGuardMalformedRows(t *testing.T) {
	const (
		node  = `{"id":"openai-compatible-chat-a","type":"openai-compatible","prefix":"g1"}`
		conn  = `{"id":"conn1","provider":"openai-compatible-chat-a","isActive":true}`
		combo = `{"id":"c2","name":"inner","models":["openai-compatible-chat-a/qwen"]}`
	)
	for _, tc := range []struct {
		name, nodes, conns, combos, step string
		ok                               bool
	}{
		{"well formed", node, conn, combo, `{"model":"openai-compatible-chat-a/qwen","providerId":"openai-compatible-chat-a","connectionId":"conn1"}`, true},
		{"node without an ID", `{"type":"openai-compatible","prefix":"g1"}`, conn, combo, `"openai-compatible-chat-a/qwen"`, false},
		{"node with a numeric ID", `{"id":7,"type":"openai-compatible","prefix":"g1"}`, conn, combo, `"openai-compatible-chat-a/qwen"`, false},
		{"second node without an ID", node + `,{"type":"openai-compatible","prefix":"g1"}`, conn, combo, `"openai-compatible-chat-a/qwen"`, false},
		{"second combo without an ID", node, conn, combo + `,{"name":"inner","models":["openai/x"]}`, `"inner"`, false},
		{"node ID listed twice", node + `,{"id":"openai-compatible-chat-a","type":"systemone-compatible","prefix":"g1"}`, conn, combo, `"openai-compatible-chat-a/qwen"`, false},
		{"untrimmed node type", `{"id":"openai-compatible-chat-a","type":"openai-compatible ","prefix":"g1"}`, conn, combo, `"openai-compatible-chat-a/qwen"`, false},
		{"untrimmed node prefix", `{"id":"openai-compatible-chat-a","type":"openai-compatible","prefix":"g1 "}`, conn, combo, `"openai-compatible-chat-a/qwen"`, false},
		{"untrimmed prefix in the step", node, conn, combo, `"g1 /qwen"`, false},
		{"no prefix in the step", `{"id":"openai-compatible-chat-a","type":"openai-compatible"}`, conn, combo, `"/qwen"`, false},
		{"provider field against a node without a prefix", `{"id":"openai-compatible-chat-a","type":"openai-compatible"}`, conn, combo, `{"model":"openai-compatible-chat-a/qwen","provider":7}`, false},
		{"empty provider field", `{"id":"openai-compatible-chat-a","type":"openai-compatible"}`, conn, combo, `{"model":"openai-compatible-chat-a/qwen","providerId":""}`, false},
		{"untrimmed provider field", node, conn, combo, `{"model":"openai-compatible-chat-a/qwen","providerId":" openai-compatible-chat-a"}`, false},
		{"numeric model", node, conn, combo, `{"model":7}`, false},
		{"empty pin and a connection without an ID", node, `{"provider":"openai-compatible-chat-a","isActive":true}`, combo, `{"model":"openai-compatible-chat-a/qwen","connectionId":""}`, false},
		{"numeric pin", node, `{"id":7,"provider":"openai-compatible-chat-a"}`, combo, `{"model":"openai-compatible-chat-a/qwen","connectionId":7}`, false},
		{"null in the allowed list", node, conn, combo, `{"model":"openai-compatible-chat-a/qwen","allowedConnectionIds":[null]}`, false},
		{"pin listed for two providers", node, conn + `,{"id":"conn1","provider":"openai"}`, combo, `{"model":"openai-compatible-chat-a/qwen","connectionId":"conn1"}`, false},
		{"numeric kind", node, conn, combo, `{"kind":7,"model":"openai-compatible-chat-a/qwen"}`, false},
		{"reference without a name, and a combo without one", node, conn, `{"id":"c2","models":["openai-compatible-chat-a/qwen"]}`, `{"kind":"combo-ref"}`, false},
		{"numeric reference", node, conn, `{"id":"c2","name":7,"models":["openai-compatible-chat-a/qwen"]}`, `{"kind":"combo-ref","comboName":7}`, false},
		{"two combos of one name", node, conn, combo + `,{"id":"c3","name":"inner","models":["openai/x"]}`, `"inner"`, false},
		{"untrimmed combo name", node, conn, combo + `,{"id":"c3","name":" inner ","models":["openai/x"]}`, `"inner"`, false},
		{"models is no list", node, conn, `{"id":"c2","name":"inner","models":"openai-compatible-chat-a/qwen"}`, `"inner"`, false},
		{"null step", node, conn, combo, `null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := onpremFixture(t, `[`+tc.conns+`]`)
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "nodes.json"), `[`+tc.nodes+`]`, 0600)
			// Keep the guarded name valid so the step determines the outcome.
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/first",`+tc.step+`]},`+tc.combos+`]`, 0600)
			if !tc.ok && strings.Contains(tc.name, "node") {
				put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[`+tc.step+`]},`+tc.combos+`]`, 0600)
			}
			r, err := f.m.Routes(t.Context(), f.t)
			if err != nil && !tc.ok {
				// The read itself refuses the row, so doctor fails and
				// combo set stops before a write.
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := onpremFindings(f.t.Entry, r)
			if (len(got) == 0) != tc.ok {
				t.Errorf("doctor: want accepted %v, got %+v", tc.ok, got)
			}
			err = f.m.onpremGuard(t.Context(), f.t, r.Combos, r.Combos[0], anyList(r.Combos[0].raw["models"]))
			if (err == nil) != tc.ok {
				t.Errorf("guard: want accepted %v, got %v", tc.ok, err)
			}
		})
	}
}

// Every name in a step that could be a reference guards the combo it names.
func TestOnPremGuardReachesThroughMalformedSteps(t *testing.T) {
	for name, combos := range map[string]string{
		"untrimmed string":  `{"id":"c1","name":"coding","models":[" inner "]}`,
		"unknown kind":      `{"id":"c1","name":"coding","models":[{"kind":"router","model":"inner"}]}`,
		"empty provider":    `{"id":"c1","name":"coding","models":[{"model":"inner","providerId":""}]}`,
		"unused combo name": `{"id":"c1","name":"coding","models":[{"comboName":"other","model":"inner"}]}`,
		"two of one name":   `{"id":"c1","name":"coding","models":["mid"]},{"id":"c3","name":"mid","models":["openai-compatible-chat-a/a"]},{"id":"c4","name":"mid","models":["inner"]}`,
	} {
		f := onpremFixture(t, `[]`)
		f.t.Entry.OnpremCombos = []string{"coding"}
		put(t, filepath.Join(f.dir, "combos.json"), `[`+combos+`,{"id":"c2","name":"inner","models":["openai-compatible-chat-a/qwen"]}]`, 0600)
		if _, err := f.m.ComboSet(t.Context(), f.t, "inner", []string{"openai/x"}, false); err == nil || !strings.Contains(err.Error(), "onprem_combos") || strings.Contains(f.requests(t), "PATCH") {
			t.Errorf("%s: want a refusal, got %v", name, err)
		}
	}
}

// Only a node that states one of the two compatible types proves a route.
func TestOnPremGuardNeedsNodeType(t *testing.T) {
	for typ, ok := range map[string]bool{`"type":"openai-compatible",`: true, "": false, `"type":"",`: false, `"type":7,`: false, `"type":null,`: false} {
		for _, target := range []string{"g1/qwen", "openai-compatible-chat-a/qwen"} {
			want := ok && target == "openai-compatible-chat-a/qwen"
			f := onpremFixture(t, `[]`)
			f.t.Entry.Providers = nil
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"openai-compatible-chat-a",`+typ+`"prefix":"g1"}]`, 0600)
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["`+target+`"]}]`, 0600)
			if got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem"); (len(got) == 0) != want {
				t.Errorf("doctor, %s with %q: %+v", target, typ, got)
			}
			if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{target}, false); (err == nil) != want || strings.Contains(f.requests(t), "PATCH") != want {
				t.Errorf("combo set, %s with %q: %v", target, typ, err)
			}
		}
	}
}

// The guard reads the combos again before the write, so an edit made after
// the first check counts.
func TestOnPremGuardUsesFreshCombos(t *testing.T) {
	const (
		coding = `{"id":"c1","name":"coding","models":["openai-compatible-chat-a/qwen"]}`
		inner  = `{"id":"c2","name":"inner","models":["openai-compatible-chat-a/qwen"]}`
	)
	for _, tc := range []struct{ name, key, target, next string }{
		{"the target turned to the cloud", "coding", "combo:inner", `[` + coding + `,{"id":"c2","name":"inner","models":["openai/gpt-4o"]}]`},
		{"the combo became reachable", "inner", "openai/gpt-4o", `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/qwen","inner"]},` + inner + `]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := onpremFixture(t, `[]`)
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "combos.json"), `[`+coding+`,`+inner+`]`, 0600)
			put(t, filepath.Join(f.dir, "combos-next.json"), tc.next, 0600)
			_, err := f.m.ComboSet(t.Context(), f.t, tc.key, []string{tc.target}, false)
			if err == nil || !strings.Contains(err.Error(), "onprem_combos") || strings.Contains(f.requests(t), "PATCH") {
				t.Errorf("want a refusal without a write, got %v", err)
			}
		})
	}
}

// Reachability and judgement read a step alike: an explicit model step does
// not guard a combo of the same name.
func TestOnPremGuardIgnoresModelNamedLikeCombo(t *testing.T) {
	for _, step := range []string{`{"kind":"model","model":"openai-compatible-chat-a/chat"}`, `{"model":"openai-compatible-chat-a/chat"}`} {
		f := onpremFixture(t, `[]`)
		f.t.Entry.OnpremCombos = []string{"coding"}
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[`+step+`]},{"id":"c2","name":"openai-compatible-chat-a/chat","models":["openai-compatible-chat-a/qwen"]}]`, 0600)
		if _, err := f.m.ComboSet(t.Context(), f.t, "openai-compatible-chat-a/chat", []string{"openai/x"}, true); err != nil {
			t.Errorf("%s names a model, not the combo: %v", step, err)
		}
	}
}

// A target without a node name is refused, also beside a node without a prefix.
func TestOnPremGuardRefusesEmptyPrefix(t *testing.T) {
	for _, target := range []string{"/chat", " /chat"} {
		f := onpremFixture(t, `[]`)
		f.t.Entry.OnpremCombos = []string{"coding"}
		put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"openai-compatible-chat-a","type":"openai-compatible"}]`, 0600)
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["`+target+`"]}]`, 0600)
		if got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem"); len(got) != 1 {
			t.Errorf("doctor, %q: %+v", target, got)
		}
		if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{strings.TrimSpace(target)}, false); err == nil || !strings.Contains(err.Error(), "onprem_combos") || strings.Contains(f.requests(t), "PATCH") {
			t.Errorf("combo set, %q: %v", target, err)
		}
	}
}

// The policy finding does not depend on the model catalog.
func TestDoctorOnPremWithoutCatalog(t *testing.T) {
	f := onpremFixture(t, `[]`)
	f.t.Entry.OnpremCombos = []string{"coding"}
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/qwen","openai/x"]},{"id":"c2","name":"fast","models":["openai-compatible-chat-a/qwen"]}]`, 0600)
	put(t, filepath.Join(f.dir, "models.json"), `7`, 0600)
	got := f.m.Checks(t.Context(), f.t, DoctorInput{})
	if len(fails(got, "routes")) != 1 {
		t.Fatalf("the fixture must fail the catalog read: %+v", got)
	}
	if on := fails(got, "onprem"); len(on) != 1 || on[0].Subject != "coding" || !strings.Contains(on[0].Detail, "openai/x") {
		t.Errorf("want the cloud fallback of coding reported, got %+v", on)
	}
}

// A combo that many steps reach is judged once.
func TestOnPremGuardSharedReferences(t *testing.T) {
	var combos []Combo
	for i := range 60 {
		next := "c" + strconv.Itoa(i+1)
		steps := []any{next, next}
		if i == 59 {
			steps = []any{"openai-compatible-chat-a/qwen"}
		}
		combos = append(combos, Combo{Name: "c" + strconv.Itoa(i), raw: map[string]any{"models": steps}})
	}
	done := make(chan *stepProblem, 1)
	go func() {
		done <- newOnpremJudge([]Node{{ID: "openai-compatible-chat-a", Prefix: "g1", kind: "openai-compatible"}}, nil, combos).combo("top", []any{"c0"}, nil)
	}()
	select {
	case p := <-done:
		if p != nil {
			t.Fatalf("every combo here is proven: %s", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shared references are expanded again for every path")
	}
}

func TestOnpremPrintableASCII(t *testing.T) {
	bom, err := unicode.UTF8BOM.NewEncoder().String("")
	if err != nil || bom == "" {
		t.Fatal("missing byte order mark")
	}
	f := onpremFixture(t, `[]`)
	f.t.Entry.OnpremCombos = []string{"coding"}
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/chat"]},{"id":"c2","name":"inner","models":["openai-compatible-chat-a/chat"]}]`, 0600)
	for _, bad := range []string{bom, " ", "\t", "\r", "é"} {
		for _, pos := range []int{0, 1, 2} {
			corrupt := func(s string) string { i := []int{0, len(s) / 2, len(s)}[pos]; return s[:i] + bad + s[i:] }
			node := Node{ID: "openai-compatible-chat-a", Prefix: "g1", kind: "openai-compatible"}
			nodes := []Node{node}
			combos := []Combo{{Name: "inner", raw: map[string]any{"models": []any{"openai-compatible-chat-a/chat"}}}}
			conns := []connection{{ID: "conn1", Provider: "openai-compatible-chat-a"}}
			judge := newOnpremJudge(nodes, conns, combos)
			for _, step := range []any{corrupt("openai-compatible-chat-a/chat"), corrupt("inner"), "openai-compatible-chat-a/" + corrupt("chat"), corrupt("g1") + "/chat", corrupt("openai-compatible-chat-a") + "/chat",
				map[string]any{"kind": "combo-ref", "comboName": corrupt("inner")},
				map[string]any{"model": corrupt("openai-compatible-chat-a/chat")}, map[string]any{"model": "openai-compatible-chat-a/chat", "provider": corrupt("g1")},
				map[string]any{"model": "openai-compatible-chat-a/chat", "providerId": corrupt("openai-compatible-chat-a")},
				map[string]any{"model": "openai-compatible-chat-a/chat", "connectionId": corrupt("conn1")},
				map[string]any{"model": "openai-compatible-chat-a/chat", "allowedConnectionIds": []any{corrupt("conn1")}}} {
				if ref, _ := readOnpremStep(step, combos); ref.ref != "" {
					t.Fatalf("invalid reference %q", ref.ref)
				}
				if p := judge.combo("coding", []any{step}, nil); p == nil || p.cloud != "" {
					t.Fatalf("accepted malformed step %#v", step)
				}
			}
			nodes[0].ID = corrupt("openai-compatible-chat-a")
			if judge.combo("coding", []any{"openai-compatible-chat-a/chat"}, nil) == nil {
				t.Fatal("malformed node ID")
			}
			nodes[0] = node
			nodes[0].Prefix = corrupt("g1")
			if judge.combo("coding", []any{"openai-compatible-chat-a/chat"}, nil) == nil {
				t.Fatal("malformed prefix")
			}
			for _, target := range []string{corrupt("openai-compatible-chat-a/chat"), corrupt("openai-compatible-chat-a") + "/chat", corrupt("g1") + "/chat", "combo:" + corrupt("inner")} {
				if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{target}, false); err == nil {
					t.Fatalf("accepted %q", target)
				}
			}
		}
	}
	if strings.Contains(f.requests(t), "PATCH") {
		t.Fatal("invalid target written")
	}
}

func TestOnpremChangedNodeAndAmbiguousTarget(t *testing.T) {
	for _, objects := range []bool{false, true} {
		f := onpremFixture(t, `[]`)
		f.t.Entry.OnpremCombos = []string{"coding"}
		old := `"openai-compatible-chat-a/old"`
		if objects {
			old = `{"model":"openai-compatible-chat-a/old"}`
		}
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[`+old+`]},{"id":"c2","name":"openai-compatible-chat-a/chat","models":["openai-compatible-chat-a/other"]}]`, 0600)
		if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"openai-compatible-chat-a/chat"}, false); err == nil || !strings.Contains(err.Error(), "combo:") {
			t.Fatal(err)
		}
		put(t, filepath.Join(f.dir, "nodes-next.json"), `[{"id":"openai-compatible-chat-a","prefix":"g1","type":"other"}]`, 0600)
		if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"openai-compatible-chat-a/other"}, false); err == nil || !strings.Contains(err.Error(), "onprem_combos") || strings.Contains(f.requests(t), "PATCH") {
			t.Fatal(err)
		}
	}
}

func TestOnpremReplacementDrop(t *testing.T) {
	f := onpremFixture(t, `[]`)
	f.t.Entry.OnpremCombos = []string{"coding"}
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen","openai/example"]}]`, 0600)
	_, err := f.m.PlanReplacement(t.Context(), f.t, ReplacementRequest{Action: "replace-server", Old: "openai-compatible-chat-a", DropFromCombos: true})
	if err == nil || !strings.Contains(err.Error(), "cloud provider") || strings.Contains(f.requests(t), "PATCH") {
		t.Fatal(err)
	}
}

func TestOnpremEndpointSteps(t *testing.T) {
	for _, tc := range []struct{ name, routes, inner, want string }{
		{"null routes", `null`, `{}`, ""},
		{"malformed routes", `[]`, `{}`, "routes"},
		{"null route", `{"images":null}`, `{}`, "images"},
		{"malformed route", `{"images":42}`, `{}`, "images"},
		{"missing models", `{"images":{}}`, `{}`, "images"},
		{"wrong models", `{"images":{"models":"openai-compatible-chat-a/qwen"}}`, `{}`, "images"},
		{"unknown key", `{"new-key":{"models":["openai/x"]}}`, `{}`, "new-key"},
		{"unknown key bare", `{"new-key":{"models":["bare"]}}`, `{}`, "bare"},
		{"nested unknown key", `{}`, `{"new-key":{"models":["bare"]}}`, "new-key"},
		{"chat mirror", `{"chat":{"models":["openai/x"]}}`, `{}`, ""},
		{"local", `{"images":{"models":["openai-compatible-chat-a/x"]}}`, `{}`, ""},
		{"cloud", `{"images":{"models":["openai/x"]}}`, `{}`, "openai/x"},
		{"empty", `{"ocr":{"models":[]}}`, `{}`, "no targets"},
		{"nested", `{"search":{"models":["inner"]}}`, `{"search":{"models":["openai/x"]}}`, "openai/x"},
		{"inherited", `{}`, `{"embeddings":{"models":["openai/x"]}}`, "openai/x"},
		{"all lists even when parent overrides", `{"images":{"models":["openai-compatible-chat-a/x"]}}`, `{"images":{"models":["openai/x"]}}`, "openai/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := onpremFixture(t, `[]`)
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"coding","models":["inner"],"routes":`+tc.routes+`},{"id":"i","name":"inner","models":["openai-compatible-chat-a/qwen"],"routes":`+tc.inner+`}]`, 0600)
			got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem")
			_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"combo:inner"}, true)
			if tc.want == "" {
				if len(got) != 0 || err != nil {
					t.Fatalf("unexpected refusal: %v %v", got, err)
				}
			} else if len(got) != 1 || !strings.Contains(got[0].Detail, tc.want) || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s: %v %v", tc.want, got, err)
			} else if !strings.Contains(got[0].Detail, "dashboard") || !strings.Contains(err.Error(), "dashboard") {
				t.Fatalf("missing route guidance: %v %v", got, err)
			} else if tc.inner != "{}" && (!strings.Contains(got[0].Detail, "inner first") || !strings.Contains(err.Error(), "inner first")) {
				t.Fatalf("missing referenced combo: %v %v", got, err)
			}

		})
	}
}

func TestOnpremEndpointReachability(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		f := onpremFixture(t, `[]`)
		f.t.Entry.OnpremCombos = []string{"coding"}
		const initial = `[{"id":"c","name":"coding","models":["openai-compatible-chat-a/qwen"]},{"id":"i","name":"inner","models":["openai-compatible-chat-a/qwen"]}]`
		next := strings.Replace(initial, `"id":"c"`, `"id":"c","routes":{"embeddings":{"models":[{"kind":"combo-ref","comboName":"inner"}]}}`, 1)
		if fresh {
			put(t, filepath.Join(f.dir, "combos.json"), initial, 0600)
			put(t, filepath.Join(f.dir, "combos-next.json"), next, 0600)
		} else {
			put(t, filepath.Join(f.dir, "combos.json"), next, 0600)
		}
		_, err := f.m.ComboSet(t.Context(), f.t, "inner", []string{"openai/x"}, false)
		if err == nil || !strings.Contains(err.Error(), "onprem_combos") || strings.Contains(f.requests(t), "PATCH") {
			t.Fatalf("fresh=%t: %v", fresh, err)
		}
	}
}

func TestOnpremInventoryFailures(t *testing.T) {
	f := onpremFixture(t, `[]`)
	f.t.Entry.OnpremCombos = []string{"coding"}
	for _, bad := range []string{"nodes.json", "connections.json", "combos.json"} {
		file := filepath.Join(f.dir, bad)
		old := load(t, file)
		put(t, file, `[{"name":"coding"}]`, 0600)
		got := f.m.Checks(t.Context(), f.t, DoctorInput{})
		policy := fails(got, "onprem")
		if len(fails(got, "routes")) == 0 || len(policy) != 1 || !strings.Contains(policy[0].Detail, "could not be checked") || !strings.Contains(policy[0].Detail, "without an id") || strings.Contains(policy[0].Detail, "no combo") {
			t.Errorf("%s: failed inventory reported as absent: %v", bad, fails(got, "onprem"))
		}
		put(t, file, old, 0600)
	}
	put(t, filepath.Join(f.dir, "combos.json"), `[]`, 0600)
	put(t, filepath.Join(f.dir, "models.json"), `7`, 0600)
	if got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem"); len(got) != 1 || !strings.Contains(got[0].Detail, "no combo") {
		t.Fatal(got)
	}
}

func TestOnpremRecoveryInstructions(t *testing.T) {
	f := onpremFixture(t, `[]`)
	f.t.Entry.OnpremCombos = []string{"coding"}
	file := filepath.Join(f.dir, "combos.json")
	put(t, file, `[{"id":"c","name":"coding","models":["openai-compatible-chat-a/qwen"]},{"id":"bad","name":"bad!","models":["openai-compatible-chat-a/qwen"]}]`, 0600)
	got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem")
	_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"openai-compatible-chat-a/qwen"}, true)
	if len(got) != 1 || got[0].Subject == "coding" || !strings.Contains(got[0].Detail, "rename") || err == nil || !strings.Contains(err.Error(), "bad!") || !strings.Contains(err.Error(), "dashboard") {
		t.Fatalf("%v %v", got, err)
	}
	put(t, file, `[{"id":"c","name":"coding","models":["openai/x","inner"]},{"id":"i","name":"inner","models":["openai/x"]}]`, 0600)
	put(t, filepath.Join(f.dir, "models.json"), `[{"fullModel":"openai-compatible-chat-a/qwen"}]`, 0600)
	_, err = f.m.PlanReplacement(t.Context(), f.t, ReplacementRequest{Action: "replace-model", Old: "openai/x", New: "openai-compatible-chat-a/qwen"})
	if err == nil || !strings.Contains(err.Error(), "inner first") || strings.Contains(f.requests(t), "PATCH") {
		t.Fatalf("missing repair order: %v", err)
	}
}

func TestOnpremCrossRouteReachability(t *testing.T) {
	f := onpremFixture(t, `[]`)
	f.t.Entry.OnpremCombos = []string{"coding"}
	put(t, filepath.Join(f.dir, "combos.json"), `[
 {"id":"c","name":"coding","models":["openai-compatible-chat-a/qwen"],"routes":{"images":{"models":["mid"]}}},
 {"id":"m","name":"mid","models":["openai-compatible-chat-a/qwen"],"routes":{"future":{"models":["inner"]}}},
 {"id":"i","name":"inner","models":["openai-compatible-chat-a/qwen"]}]`, 0600)
	_, err := f.m.ComboSet(t.Context(), f.t, "inner", []string{"openai/x"}, false)
	if err == nil || !strings.Contains(err.Error(), "onprem_combos") || strings.Contains(f.requests(t), "PATCH") {
		t.Fatalf("cross-route reference was missed: %v", err)
	}
}

func TestOnpremRequiresNodeID(t *testing.T) {
	const id = "openai-compatible-chat-Lab_1.2-a"
	for _, prefix := range []string{"jina-ai", "lab"} {
		for _, route := range []bool{false, true} {
			for _, name := range []string{prefix, id} {
				f, _ := providerFixture(t, `[]`)
				f.t.Entry.OnpremCombos = []string{"coding"}
				put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"`+id+`","type":"openai-compatible","prefix":"`+prefix+`"}]`, 0600)
				target := name + "/example"
				model, extra := target, ""
				if route {
					model = id + "/chat"
					extra = `,"routes":{"embeddings":{"models":["` + target + `"]}}`
				}
				put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"coding","models":["`+model+`"]`+extra+`}]`, 0600)
				findings := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem")
				_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{model}, false)
				if name == id {
					if err != nil || len(findings) != 0 {
						t.Errorf("ID with prefix %s, route %t: %v %v", prefix, route, err, findings)
					}
					continue
				}
				if err == nil || len(findings) != 1 || strings.Contains(f.requests(t), "PATCH") || stateFiles(t, f) != "" {
					t.Errorf("prefix %s, route %t: want refusal before snapshot, got %v %v", prefix, route, err, findings)
					continue
				}
				for _, msg := range []string{findings[0].Detail, err.Error()} {
					for _, want := range []string{target, id, "<node ID>/<model>", "dot ai gateway routes", "not proven"} {
						if !strings.Contains(msg, want) {
							t.Errorf("missing %q in %s", want, msg)
						}
					}
					if route && !strings.Contains(msg, "embeddings") {
						t.Error(msg)
					}
				}
			}
		}
	}
}

func TestOnpremNodeIDShape(t *testing.T) {
	for id, ok := range map[string]bool{
		"openai-compatible-chat-a": true, "openai-compatible-responses-X_0.1-z": true, "anthropic-compatible-A": true, "anthropic-compatible-cc-a": true,
		"openai-compatible-test": false, "openai-compatible-chat-": false, "anthropic-compatible-": false, "OpenAI-compatible-chat-a": false, "anthropic-compatible-test!": false, "openai-compatible-chat-a b": false,
	} {
		judge := newOnpremJudge([]Node{{ID: id, Prefix: "lab", kind: "openai-compatible"}}, nil, nil)
		if p := judge.combo("coding", []any{id + "/model"}, nil); (p == nil) != ok {
			t.Errorf("ID %q, want allowed %t, got %v", id, ok, p)
		}
	}
	const id = "openai-compatible-chat-a"
	node := Node{ID: id, Prefix: "lab", kind: "openai-compatible"}
	for _, other := range []Node{node, {ID: "anthropic-compatible-b", Prefix: id, kind: "anthropic-compatible"}} {
		if newOnpremJudge([]Node{node, other}, nil, nil).combo("coding", []any{id + "/model"}, nil) == nil {
			t.Errorf("accepted collision with %+v", other)
		}
	}
}

func TestOnpremNodeIDDisjointFromRelease(t *testing.T) {
	check := func(name string) {
		t.Helper()
		if onpremNodeID.MatchString(name) {
			t.Errorf("release name %q has the form of a node ID", name)
		}
	}
	for name := range builtinProviderIDs {
		check(name)
	}
	for alias, id := range providerAliasIDs {
		check(alias)
		check(id)
	}
	for name := range catalogNamespaces {
		check(name)
	}
}

func TestOnPremCycleClosingStep(t *testing.T) {
	for _, tc := range []struct{ name, inner, want string }{
		{"models", `"models":["coding"]`, "Change the targets of combo inner first"},
		{"route", `"models":["openai-compatible-chat-a/chat"],"routes":{"embeddings":{"models":[{"kind":"combo-ref","comboName":"coding"}]}}`, `Change route "embeddings" of combo inner first in the OmniRoute dashboard`},
	} {
		t.Run("direct-"+tc.name, func(t *testing.T) {
			f := onpremFixture(t, `[]`)
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"coding",`+tc.inner+`}]`, 0600)
			findings := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem")
			want := strings.Replace(tc.want, "inner", "coding", 1)
			if len(findings) != 1 || !strings.Contains(findings[0].Detail, want) {
				t.Fatalf("want %q in %+v", want, findings)
			}
		})
		t.Run(tc.name, func(t *testing.T) {
			f := onpremFixture(t, `[]`)
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"coding","models":[{"kind":"combo-ref","comboName":"inner"}]},{"id":"i","name":"inner",`+tc.inner+`}]`, 0600)
			findings := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem")
			_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"combo:inner"}, false)
			if err == nil || len(findings) != 1 || strings.Contains(f.requests(t), "PATCH") || stateFiles(t, f) != "" {
				t.Fatalf("expected refusal before write: %v %+v", err, findings)
			}
			for _, msg := range []string{err.Error(), findings[0].Detail} {
				if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "refers back") {
					t.Error(msg)
				}
			}
		})
	}
}

func TestOnPremUnrelatedModelErrors(t *testing.T) {
	for _, tc := range []struct {
		name, step  string
		unrelatedOK bool
	}{
		{"wildcard", `{"kind":"model","modelPattern":"*","providerId":"openai"}`, true},
		{"pin", `{"kind":"model","model":"inner","connectionId":42}`, true},
		{"slash", `{"model":"openai/m","allowedConnectionIds":false}`, true},
		{"provider", `{"model":"other","provider":"openai","connectionId":42}`, true},
		{"provider ID", `{"model":"other","providerId":"openai","modelPattern":"*"}`, true},
		{"reference", `{"kind":"combo-ref","comboName":"other","connectionId":42}`, false},
		{"bare name", `{"model":" other "}`, false},
		{"unknown kind", `{"kind":"unknown","model":"openai/m","provider":"openai"}`, false},
		{"conflicting name", `{"model":"openai/m","comboName":"other"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := onpremFixture(t, `[]`)
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"coding","models":[`+tc.step+`,{"kind":"combo-ref","comboName":"inner"}]},{"id":"i","name":"inner","models":["openai-compatible-chat-a/local"]},{"id":"o","name":"other","models":["openai-compatible-chat-a/local"]}]`, 0600)
			if findings := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem"); len(findings) != 1 {
				t.Fatalf("doctor must still refuse: %+v", findings)
			}
			for _, name := range []string{"coding", "inner", "other"} {
				_, err := f.m.ComboSet(t.Context(), f.t, name, []string{"openai/x"}, false)
				allowed := name == "other" && tc.unrelatedOK
				if (err == nil) != allowed || strings.Contains(f.requests(t), "PATCH") != allowed {
					t.Fatalf("%s: allowed=%v, got %v", name, allowed, err)
				}
			}
		})
	}
}

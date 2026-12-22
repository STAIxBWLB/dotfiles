package aieval

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func intp(v int64) *int64     { return &v }
func decp(v float64) *decimal { d := decimal(v); return &d }

func baseRun() Run {
	return Run{
		ID: "base", CacheState: "cold", StartedAt: "2026-01-01T00:00:00Z",
		Config: &Config{
			RequestedModel: "lab/model", ServedModel: "lab/model",
			ContextTokens: intp(4096), MaxOutputTokens: intp(512),
			Reasoning: "medium", FirstOutputDefinition: "first token",
		},
		Cases: []Case{
			{ID: "a", Kind: "service", Status: "pass", WallSeconds: decp(1.0), InputTokens: intp(10)},
			{ID: "b", Kind: "service", Status: "pass", WallSeconds: decp(3.0)},
			{ID: "c", Kind: "service", Status: "fail"},
		},
	}
}

func candRun() Run {
	r := baseRun()
	r.ID = "cand"
	r.Cases = []Case{
		{ID: "a", Kind: "service", Status: "pass", WallSeconds: decp(2.0), InputTokens: intp(12)},
		{ID: "b", Kind: "service", Status: "fail", WallSeconds: decp(9.0)},
		{ID: "d", Kind: "service", Status: "pass"},
	}
	return r
}

func warningCodes(r CompareReport) map[string]bool {
	out := map[string]bool{}
	for _, w := range r.Warnings {
		out[w.Code] = true
	}
	return out
}

func TestCompareBasic(t *testing.T) {
	report := Compare(baseRun(), candRun())
	if report.Schema != "dot.ai.eval.compare/v1" {
		t.Fatalf("schema: %s", report.Schema)
	}
	for _, d := range report.Configuration {
		if d.State != "both-missing" {
			t.Fatalf("identical configs must not differ except both-missing: %+v", report.Configuration)
		}
	}
	if got := warningCodes(report); len(got) != 1 || !got["not-paired"] {
		t.Fatalf("unexpected warnings: %+v", report.Warnings)
	}
	if len(report.Kinds) != 1 || report.Kinds[0].Kind != "service" {
		t.Fatalf("kinds: %+v", report.Kinds)
	}
	k := report.Kinds[0]
	if k.Pairs != 2 || k.BothPass != 1 || k.NeitherPass != 0 {
		t.Fatalf("pairs: %+v", k)
	}
	if len(k.OnlyBaselinePass) != 1 || k.OnlyBaselinePass[0] != "b" {
		t.Fatalf("only_baseline_pass: %+v", k.OnlyBaselinePass)
	}
	if len(k.Unpaired) != 2 {
		t.Fatalf("unpaired: %+v", k.Unpaired)
	}
	// c only in baseline, d only in candidate.
	reasons := map[string]string{}
	for _, u := range k.Unpaired {
		reasons[u.ID+":"+u.Run] = u.Reason
	}
	if reasons["c:baseline"] != "only-baseline" || reasons["d:candidate"] != "only-candidate" {
		t.Fatalf("unpaired reasons: %v", reasons)
	}
	if k.Baseline.Cases != 3 || k.Baseline.Pass != 2 || k.Baseline.Fail != 1 {
		t.Fatalf("baseline counts: %+v", k.Baseline)
	}
	// wall_seconds: pair a only (b candidate failed, so not both-pass).
	ws := findMetric(t, k, "wall_seconds")
	if ws.Used != 1 || ws.LeftOut != 1 || *ws.Baseline != 1 || *ws.Candidate != 2 {
		t.Fatalf("wall_seconds metric: %+v", ws)
	}
	it := findMetric(t, k, "input_tokens")
	if it.Used != 1 || it.LeftOut != 1 || *it.Baseline != 10 || *it.Candidate != 12 {
		t.Fatalf("input_tokens metric: %+v", it)
	}
}

func findMetric(t *testing.T, k KindComparison, name string) MetricComparison {
	t.Helper()
	for _, m := range k.Metrics {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("metric %s missing: %+v", name, k.Metrics)
	return MetricComparison{}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func TestCompareWarnings(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(b, c *Run)
		want   []string
		not    []string
	}{
		{
			name: "warm baseline",
			mutate: func(b, c *Run) {
				b.CacheState = "warm"
			},
			want: []string{"warm-baseline"},
			not:  []string{"cache-state-differs"},
		},
		{
			name: "cache differs other way",
			mutate: func(b, c *Run) {
				b.CacheState = "warm"
				c.CacheState = "warm"
				b.CacheState = "cold"
				c.CacheState = "warm"
			},
			want: []string{"cache-state-differs"},
		},
		{
			name: "cache unknown",
			mutate: func(b, c *Run) {
				c.CacheState = "unknown"
			},
			want: []string{"cache-state-unknown"},
		},
		{
			name: "budget differs",
			mutate: func(b, c *Run) {
				c.Config.MaxOutputTokens = intp(1024)
			},
			want: []string{"budget-differs"},
		},
		{
			name: "budget unknown",
			mutate: func(b, c *Run) {
				c.Config.Reasoning = ""
			},
			want: []string{"budget-unknown"},
		},
		{
			name: "served not requested",
			mutate: func(b, c *Run) {
				c.Config.ServedModel = "other/model"
			},
			want: []string{"served-not-requested"},
		},
		{
			name: "served unknown",
			mutate: func(b, c *Run) {
				b.Config.ServedModel = ""
			},
			want: []string{"served-unknown"},
		},
		{
			name: "incomplete",
			mutate: func(b, c *Run) {
				c.Cases = append(c.Cases, Case{ID: "m", Kind: "service", Status: "missing"})
			},
			want: []string{"incomplete"},
		},
		{
			name: "first output definition differs",
			mutate: func(b, c *Run) {
				b.Cases[0].FirstOutputSeconds = decp(0.1)
				c.Cases[0].FirstOutputSeconds = decp(0.2)
				c.Config.FirstOutputDefinition = "first chunk"
			},
			want: []string{"first-output-definition"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, c := baseRun(), candRun()
			tc.mutate(&b, &c)
			got := warningCodes(Compare(b, c))
			for _, want := range tc.want {
				if !got[want] {
					t.Fatalf("want warning %s, got %v", want, got)
				}
			}
			for _, not := range tc.not {
				if got[not] {
					t.Fatalf("unexpected warning %s", not)
				}
			}
		})
	}
}

func TestCompareConfigurationStates(t *testing.T) {
	b, c := baseRun(), candRun()
	c.Config.ContextTokens = intp(8192) // different
	c.Config.DraftModel = "draft"       // one-missing
	c.Config.Seed = nil                 // both-missing (b has none either)
	diffs := map[string]ConfigDifference{}
	for _, d := range Compare(b, c).Configuration {
		diffs[d.Field] = d
	}
	if diffs["context_tokens"].State != "different" || string(diffs["context_tokens"].Baseline) != "4096" ||
		string(diffs["context_tokens"].Candidate) != "8192" {
		t.Fatalf("context_tokens: %+v", diffs["context_tokens"])
	}
	if diffs["draft_model"].State != "one-missing" || diffs["draft_model"].Baseline != nil ||
		string(diffs["draft_model"].Candidate) != `"draft"` {
		t.Fatalf("draft_model: %+v", diffs["draft_model"])
	}
	if diffs["seed"].State != "both-missing" || diffs["seed"].Baseline != nil || diffs["seed"].Candidate != nil {
		t.Fatalf("seed: %+v", diffs["seed"])
	}
	if _, ok := diffs["requested_model"]; ok {
		t.Fatalf("equal field reported: %+v", diffs["requested_model"])
	}
	// devices compared as a list in order.
	b.Config.Devices = []string{"cuda:0"}
	c.Config.Devices = []string{"cuda:1"}
	for _, d := range Compare(b, c).Configuration {
		if d.Field == "devices" && d.State == "different" {
			return
		}
	}
	t.Fatal("devices difference not reported")
}

func TestComparePairingReasons(t *testing.T) {
	mk := func(id, kind, cat, src string, conc *int64) Case {
		return Case{ID: id, Kind: kind, Status: "pass", Category: cat, Source: src, Concurrency: conc}
	}
	b := Run{ID: "b", CacheState: "cold", Config: &Config{RequestedModel: "m", ServedModel: "m"},
		Cases: []Case{
			mk("k1", "service", "a", "", nil), mk("k2", "service", "a", "", nil),
			mk("k3", "service", "", "src1", nil), mk("k4", "service", "", "", intp(1)),
			mk("k5", "service", "", "", nil), mk("k6", "load", "", "", nil),
		}}
	c := Run{ID: "c", CacheState: "cold", Config: &Config{RequestedModel: "m", ServedModel: "m"},
		Cases: []Case{
			mk("k1", "service", "b", "", nil), mk("k2", "service", "a", "", nil),
			mk("k3", "service", "", "src2", nil), mk("k4", "service", "", "", intp(2)),
			mk("k5", "load", "", "", nil), mk("k6", "service", "", "", nil),
		}}
	report := Compare(b, c)
	byKind := map[string]KindComparison{}
	for _, k := range report.Kinds {
		byKind[k.Kind] = k
	}
	// k2 pairs; k1 category, k3 source, k4 concurrency blockers.
	reasons := map[string]string{}
	for _, u := range byKind["service"].Unpaired {
		reasons[u.ID] = u.Reason
	}
	if reasons["k1"] != "category-differs" || reasons["k3"] != "source-differs" || reasons["k4"] != "concurrency-differs" {
		t.Fatalf("blocker reasons: %v", reasons)
	}
	if byKind["service"].Pairs != 1 {
		t.Fatalf("service pairs: %+v", byKind["service"])
	}
	// Each changed kind has an entry on both sides of the comparison.
	loadReasons := map[string]string{}
	for _, u := range byKind["load"].Unpaired {
		loadReasons[u.ID+":"+u.Run] = u.Reason
	}
	if reasons["k5"] != "kind-differs" || reasons["k6"] != "kind-differs" ||
		loadReasons["k6:baseline"] != "kind-differs" || loadReasons["k5:candidate"] != "kind-differs" || len(loadReasons) != 2 {
		t.Fatalf("kind-differs reasons: service=%v load=%v", reasons, loadReasons)
	}
	// With only k5, load has no baseline row to trigger its warning.
	b.Cases, c.Cases = b.Cases[4:5], c.Cases[4:5]
	warnings := 0
	for _, w := range Compare(b, c).Warnings {
		if w.Code == "not-paired" {
			warnings++
		}
	}
	if warnings != 2 {
		t.Fatalf("want a not-paired warning per kind, got %d", warnings)
	}
}

func TestCompareMissingTiming(t *testing.T) {
	b, c := baseRun(), candRun()
	b.Cases, c.Cases = b.Cases[:2], c.Cases[:2]
	c.Cases[1].Status, c.Cases[1].WallSeconds = "pass", nil
	m := findMetric(t, Compare(b, c).Kinds[0], "wall_seconds")
	if m.Used != 1 || m.LeftOut != 1 || *m.Baseline != 1 || *m.Candidate != 2 {
		t.Fatalf("only the complete pair should contribute: %+v", m)
	}
}

func TestCompareUnreadableQuarantine(t *testing.T) {
	s := NewStore(t.TempDir())
	requireOutcome(t, s, `{"id":"base","cases":[{"id":"a","kind":"service","status":"pass"}]}`, "stored")
	requireOutcome(t, s, `{"id":"cand","cases":[{"id":"a","kind":"service","status":"fail"}]}`, "stored")
	if err := os.MkdirAll(s.setPath(true), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, s.setPath(true), "broken.json", "{")
	if _, err := s.Compare("base", "cand"); err != nil {
		t.Fatal(err)
	}
}

func TestCompareDenominatorAndLeftOut(t *testing.T) {
	b := Run{ID: "b", CacheState: "cold", Config: &Config{RequestedModel: "m", ServedModel: "m"},
		Cases: []Case{
			{ID: "p", Kind: "service", Status: "pass", WallSeconds: decp(1)},
			{ID: "f", Kind: "service", Status: "fail"},
			{ID: "e", Kind: "service", Status: "error"},
			{ID: "m", Kind: "service", Status: "missing"},
		}}
	c := Run{ID: "c", CacheState: "cold", Config: &Config{RequestedModel: "m", ServedModel: "m"},
		Cases: []Case{{ID: "p", Kind: "service", Status: "pass"}}} // no wall value
	k := Compare(b, c).Kinds[0]
	if k.Baseline.Cases != 4 || k.Baseline.Pass != 1 || k.Baseline.Fail != 1 || k.Baseline.Error != 1 || k.Baseline.Missing != 1 {
		t.Fatalf("denominator: %+v", k.Baseline)
	}
	// Only pair p; candidate lacks wall_seconds -> left_out, never zero.
	if len(k.Metrics) != 0 || !contains(k.MetricsWithoutEvidence, "wall_seconds") {
		t.Fatalf("missing timing must be left out, not zero: %+v %v", k.Metrics, k.MetricsWithoutEvidence)
	}
}

func TestCompareAggregateTotalsOnly(t *testing.T) {
	b := Run{ID: "b", CacheState: "cold", Config: &Config{RequestedModel: "m", ServedModel: "m"},
		Totals: []Total{{Kind: "service", Cases: intp(5), Passed: intp(4)}}}
	c := Run{ID: "c", CacheState: "cold", Config: &Config{RequestedModel: "m", ServedModel: "m"},
		Totals: []Total{{Kind: "service", Cases: intp(6), Passed: intp(5)}}}
	k := Compare(b, c).Kinds[0]
	if k.Pairs != 0 || k.Baseline.Cases != 0 || len(k.BaselineAggregate) != 1 || len(k.CandidateAggregate) != 1 {
		t.Fatalf("aggregate-only kind: %+v", k)
	}
}

func TestCompareWarningsEmptyJSON(t *testing.T) {
	// Identical known cache state, budget and served model, all cases
	// paired: the warnings field must serialize as [], never null.
	b, c := baseRun(), candRun()
	c.Cases = []Case{
		{ID: "a", Kind: "service", Status: "pass", WallSeconds: decp(2.0), InputTokens: intp(12)},
		{ID: "b", Kind: "service", Status: "pass", WallSeconds: decp(9.0)},
		{ID: "c", Kind: "service", Status: "pass"},
	}
	data, err := json.Marshal(Compare(b, c))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"warnings":[]`) {
		t.Fatalf("empty warnings must encode as []: %s", data)
	}
}

func TestCompareMedianEven(t *testing.T) {
	if median([]float64{1, 3}) != 2 {
		t.Fatal("even median")
	}
	if median([]float64{1, 2, 9}) != 2 {
		t.Fatal("odd median")
	}
}

func TestCompareStoreRefusals(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	if _, err := store.Compare("one", "one"); err == nil {
		t.Fatal("same ID accepted")
	}
	if _, err := store.Compare("missing", "other"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("unknown ID: %v", err)
	}
}

func TestCompareStoreQuarantinedMentioned(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	// Seed a quarantined record directly through the store's load path:
	// import a run with a wrong declared checksum.
	doc := `{"schema":"dot.ai.eval/v1","runs":[{"id":"q","checksum":"sha256:` + strings.Repeat("0", 64) + `","cases":[{"id":"c","kind":"service","status":"pass"}]}]}`
	input := home + "/q.json"
	if err := writeTestFile(input, doc); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Import([]string{input}, false); err != nil {
		t.Fatal(err)
	}
	_, err := store.Compare("q", "q2")
	if err == nil || !strings.Contains(err.Error(), "quarantined") {
		t.Fatalf("quarantined ID not mentioned: %v", err)
	}
}

func writeTestFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0600)
}

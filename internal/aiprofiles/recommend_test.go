package aiprofiles

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

func requestFixture() Filters {
	return Filters{Task: "coding", Limit: 5, MaxAge: 2, AsOf: "2026-01-03"}
}
func candidateFixture(id string) Profile {
	return Profile{ID: id, Model: "example", Routes: []Route{{Gateway: "lab", Model: "request", Fallback: "none"}}, Judgments: []Judgment{{Task: "coding", Fit: "preferred", Date: "2026-01-01", Reason: "trial"}}}
}
func recommendFixture(t *testing.T, f Filters, ps ...Profile) Recommendation {
	t.Helper()
	r, err := Recommend(ReportWithEvidence(ps, map[string]string{"changed": "new"}, true), []string{"lab", "other"}, f)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestRecommendRequirements(t *testing.T) {
	f := requestFixture()
	f.Tools = true
	f.Streaming = true
	f.Locality = "local"
	f.Input = []string{"image", "text"}
	f.Output = []string{"audio"}
	f.MinContext = new(int64(128))
	f.Concurrency = new(int64(2))
	f.MaxFirstOutput = new(1.0)
	f.MinOutputRate = new(4.0)
	p := candidateFixture("one")
	p.Roles = []Role{{Task: "coding", Role: "primary"}}
	check := func(code string) {
		t.Helper()
		r := recommendFixture(t, f, p)
		var reasons []Reason
		if code == "met" && r.Recommended == p.ID {
			reasons = r.Candidates[0].Reasons
		} else if code != "met" && len(r.Excluded) == 1 {
			reasons = r.Excluded[0].Reasons
		} else {
			t.Fatalf("%s: %+v", code, r)
		}
		for _, name := range []string{"tools", "streaming", "locality", "input-modality", "output-modality", "min-context", "concurrency", "max-first-output", "min-output-rate"} {
			if name == "concurrency" && code == "not-met" {
				continue
			} // Checked separately before adding qualifying timings.
			if !slices.ContainsFunc(reasons, func(x Reason) bool { return x.Code == code && x.Filter == name }) {
				t.Errorf("%s %s: %+v", code, name, reasons)
			}
		}
	}
	check("unknown")
	p.Declared = &Declared{Tools: new(false), Streaming: new(false), Locality: "cloud", InputModalities: []string{"audio"}, OutputModalities: []string{"text"}}
	p.Variant = &Variant{ContextTokens: new(int64(32))}
	obs := func(metric string, n float64, con int64) Observation {
		return Observation{Metric: metric, Value: aieval.Decimal(n), Concurrency: &con, State: "measured", ObservedAt: "2026-01-01T01:00:00Z"}
	}
	p.Observations = []Observation{obs("wall_seconds", 3, 1), obs("first_output_seconds", 2, 1), obs("output_tokens_per_second", 1, 1)}
	r := recommendFixture(t, f, p)
	if !slices.ContainsFunc(r.Excluded[0].Reasons, func(x Reason) bool { return x.Filter == "concurrency" && x.Code == "not-met" }) {
		t.Fatal(r)
	}
	p.Observations = append(p.Observations, obs("first_output_seconds", 1, 2), obs("output_tokens_per_second", 4, 3), obs("first_output_seconds", 2, 2), obs("output_tokens_per_second", 3, 2))
	check("not-met")
	p.Observations = p.Observations[:5]
	p.Declared = &Declared{Tools: new(true), Streaming: new(true), Locality: "local", InputModalities: f.Input, OutputModalities: f.Output}
	p.Variant.ContextTokens = f.MinContext
	check("met")
	for _, state := range []string{"simulated", "unverified", "measured"} {
		p.Observations = []Observation{obs("first_output_seconds", 0, 2)}
		p.Observations[0].State = state
		if state == "measured" {
			p.Observations[0].ObservedAt = "2025-12-31T23:59:59Z"
		}
		r := recommendFixture(t, f, p)
		if len(r.Excluded) != 1 || !slices.ContainsFunc(r.Excluded[0].Reasons, func(x Reason) bool { return x.Code == "unknown" && x.Filter == "max-first-output" }) {
			t.Fatal(r)
		}
	}
}

func TestRecommendRoutes(t *testing.T) {
	p := candidateFixture("a")
	p.Declared = &Declared{Locality: "local"}
	p.Routes = nil
	f := requestFixture()
	if r := recommendFixture(t, f, p); r.Excluded[0].Reasons[0].Code != "no-route" {
		t.Fatal(r)
	}
	for _, v := range []string{"none", "local", "any", ""} {
		p.Routes = append(p.Routes, Route{Gateway: "lab", Model: "model-" + v, Fallback: v})
	}
	p.Routes = append(p.Routes, Route{Gateway: "other", Model: "other", Fallback: "none"}, Route{Gateway: "lab", Model: "private", Fallback: "none", Restricted: true}, Route{Gateway: "absent", Model: "missing", Fallback: "none"})
	f.Locality = "local"
	f.Gateway = "lab"
	c := recommendFixture(t, f, p).Candidates[0]
	if len(c.Routes) != 2 || c.Routes[1].Fallback != "local" {
		t.Fatal(c)
	}
	for model, code := range map[string]string{"model-any": "not-met", "model-": "unknown", "other": "not-met", "private": "not-met", "missing": "not-met"} {
		if !slices.ContainsFunc(c.Reasons, func(x Reason) bool { return x.Route != nil && x.Route.Model == model && x.Code == code }) {
			t.Fatal(model, c.Reasons)
		}
	}
	f.NoFallback = true
	if c := recommendFixture(t, f, p).Candidates[0]; len(c.Routes) != 1 || c.Routes[0].Fallback != "none" {
		t.Fatal(c)
	}
	f.AllowRestricted = true
	if c := recommendFixture(t, f, p).Candidates[0]; len(c.Routes) != 2 || !c.Routes[1].Restricted {
		t.Fatal(c)
	}
}

func TestRecommendOrderAndBounds(t *testing.T) {
	f := requestFixture()
	f.Limit = 20
	var ps []Profile
	for _, id := range []string{"z", "y", "x", "w", "v", "u", "b", "a"} {
		ps = append(ps, candidateFixture(id))
	}
	ps[0].Roles = []Role{{Task: "coding", Role: "primary"}}
	ps[0].Judgments[0].Fit = "limited"
	ps[1].Roles = []Role{{Task: "coding", Role: "fallback", Order: new(int64(1))}}
	ps[1].Judgments[0].Fit = "limited"
	ps[2].Roles = []Role{{Task: "coding", Role: "fallback", Order: new(int64(2))}}
	ps[3].Judgments[0].Date = "2026-01-02"
	ps[4].Judgments[0].Task = "general"
	ps[4].Judgments[0].Date = "2026-01-03"
	ps[4].Roles = []Role{{Task: "general", Role: "primary"}}
	ps[5].Judgments[0].Fit = "suitable"
	r := recommendFixture(t, f, ps...)
	if r.Recommended != "z" || strings.Join(r.FallbackOrder, ",") != "y,x" || strings.Join(r.Alternatives, ",") != "w,a,b,v,u" {
		t.Fatal(r)
	}
	before, _ := json.Marshal(r)
	slices.Reverse(ps)
	after, _ := json.Marshal(recommendFixture(t, f, ps...))
	if string(before) != string(after) {
		t.Fatal("import order changed report")
	}
	ps[0].Provenance = &Provenance{SourceName: "different"}
	f.Limit = 2
	f.NoFallback = true
	short := recommendFixture(t, f, ps...)
	if short.CatalogSHA256 != r.CatalogSHA256 || len(short.FallbackOrder) != 0 || strings.Join(short.Alternatives, ",") != "y" || short.CandidatesTotal != 8 {
		t.Fatal(short)
	}
}

func TestRecommendJudgmentsAndEvidence(t *testing.T) {
	a, b := candidateFixture("a"), candidateFixture("b")
	a.Variant = &Variant{Devices: []string{"gpu0"}}
	b.Variant = &Variant{Devices: []string{"gpu1"}}
	a.Judgments[0].Evidence = []Evidence{{Reference: "first"}}
	b.Judgments = append(b.Judgments, Judgment{Task: "review", Date: "2026-01-02", Fit: "preferred", Evidence: []Evidence{{Reference: "second"}}}, Judgment{Task: "coding", Date: "2026-01-01", Fit: "unsuitable"}, Judgment{Task: "general", Date: "2026-01-03", Fit: "preferred"})
	f := requestFixture()
	r := recommendFixture(t, f, a, b)
	if r.Recommended != "a" || r.Candidates[0].Judgment.Evidence[0].Reference != "first" || r.Excluded[0].Reasons[0].Code != "unsuitable" {
		t.Fatal(r)
	}
	f.Task = "review"
	r = recommendFixture(t, f, a, b)
	if r.Recommended != "b" || r.Candidates[0].Judgment.Evidence[0].Reference != "second" || r.Excluded[0].Reasons[0].Code != "no-judgment" {
		t.Fatal(r)
	}
	b.Judgments = append(b.Judgments, Judgment{Task: "coding", Date: "2026-01-02", Fit: "suitable"})
	if r := recommendFixture(t, requestFixture(), b); r.Candidates[0].Judgment.Fit != "suitable" {
		t.Fatal(r)
	}
}

func TestRecommendCaveats(t *testing.T) {
	f := requestFixture()
	f.MinContext = new(int64(100))
	f.Limit = 1
	p := candidateFixture("a")
	p.Supersedes = "missing"
	p.Variant = &Variant{ContextTokens: f.MinContext}
	p.Roles = []Role{{Task: "coding", Role: "primary"}}
	long := strings.Repeat("가", 501)
	j := Judgment{Task: "general", Fit: "limited", Reason: long, Date: "2025-12-31", Evidence: []Evidence{{Run: "changed", Checksum: "old"}, {Run: "missing", Checksum: "old"}}}
	for i := 1; i <= 11; i++ {
		j.Evidence = append(j.Evidence, Evidence{Reference: "note"})
		day := fmt.Sprintf("2026-01-%02d", i)
		p.Observations = append(p.Observations, Observation{Metric: "cases", State: "simulated", ObservedAt: day + "T00:00:00Z"})
		p.Limitations = append(p.Limitations, Limitation{Date: day, Text: long})
	}
	p.Judgments = []Judgment{j}
	p.Observations = append(p.Observations, Observation{Metric: "cases", State: "unverified", ObservedAt: "2025-12-30T00:00:00Z"})
	b := p
	b.ID = "b"
	b.Supersedes = ""
	c := recommendFixture(t, f, p, b).Candidates[0]
	for _, code := range strings.Fields("general-judgment limited-fit stale-judgment future-date stale-observation simulated-observation unverified-observation context-not-tested evidence-missing evidence-changed role-conflict supersedes-unresolved") {
		if !slices.Contains(c.Caveats, code) {
			t.Error(code, c.Caveats)
		}
	}
	if len(c.Observations) != 10 || len(c.Limitations) != 10 || len(c.Judgment.Evidence) != 10 || c.ObservationsTotal != 12 || c.LimitationsTotal != 11 || c.Judgment.EvidenceTotal != 13 || !c.Judgment.Truncated || len([]rune(c.Judgment.Reason)) != 500 || !c.Limitations[0].Truncated || c.Limitations[0].Date != "2026-01-11" || c.Observations[0].ObservedAt != "2026-01-11T00:00:00Z" {
		t.Fatal(c)
	}
	r, err := Recommend(ReportWithEvidence([]Profile{p}, nil, false), []string{"lab"}, f)
	if err != nil || !slices.Contains(r.Candidates[0].Caveats, "evidence-unreadable") {
		t.Fatal(r, err)
	}
}

func TestRecommendExcludedBound(t *testing.T) {
	var ps []Profile
	for i := 21; i >= 0; i-- {
		ps = append(ps, Profile{ID: fmt.Sprintf("p%02d", i), Model: "example"})
	}
	ps[0].Supersedes = "p00"
	r := recommendFixture(t, requestFixture(), ps...)
	if r.SupersededLeftOut != 1 || r.ExcludedTotal != 21 || len(r.Excluded) != 20 || r.Excluded[0].ID != "p01" || r.Excluded[19].ID != "p20" {
		t.Fatal(r)
	}
}

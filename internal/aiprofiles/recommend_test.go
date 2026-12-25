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

func scopedFixture(t *testing.T, f Filters, choice ScopeChoice, ps ...Profile) Recommendation {
	t.Helper()
	r, err := RecommendScoped(ReportWithEvidence(ps, nil, false), []string{"lab", "other"}, f, choice)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func scopedSelection(t *testing.T, p Profile, routes ...ScopeRoute) ScopeSelection {
	t.Helper()
	d, err := ProfileDigest(p)
	if err != nil {
		t.Fatal(err)
	}
	return ScopeSelection{Profile: p.ID, ProfileChecksum: d, Routes: routes}
}

func TestRecommendScopedDecisionBeatsRoles(t *testing.T) {
	f := requestFixture()
	a, b := candidateFixture("a"), candidateFixture("b")
	a.Roles = []Role{{Task: "coding", Role: "primary"}}
	b.Roles = []Role{{Task: "coding", Role: "primary"}}
	choice := ScopeChoice{Primary: scopedSelection(t, b, ScopeRoute{Gateway: "lab", Model: "request"}), Fallbacks: []ScopeSelection{scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"})}}
	r := scopedFixture(t, f, choice, a, b)
	if r.Recommended != "b" || !slices.Equal(r.FallbackOrder, []string{"a"}) {
		t.Fatalf("decision must win: %+v", r)
	}
	byID := map[string]Candidate{}
	for _, c := range r.Candidates {
		byID[c.ID] = c
	}
	if slices.Contains(byID["b"].Caveats, "role-differs") || !slices.Contains(byID["a"].Caveats, "role-differs") {
		t.Fatalf("role-differs caveats: %+v", r.Candidates)
	}
}

func TestRecommendScopedFilteredPrimaryFallsBack(t *testing.T) {
	f := requestFixture()
	f.Tools = true
	a, b := candidateFixture("a"), candidateFixture("b")
	a.Declared = &Declared{Tools: new(false)}
	b.Declared = &Declared{Tools: new(true)}
	choice := ScopeChoice{Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"}), Fallbacks: []ScopeSelection{scopedSelection(t, b, ScopeRoute{Gateway: "lab", Model: "request"})}}
	r := scopedFixture(t, f, choice, a, b)
	if r.Recommended != "b" {
		t.Fatalf("first eligible fallback: %+v", r)
	}
}

func TestRecommendScopedRestrictedRoute(t *testing.T) {
	f := requestFixture()
	a, b := candidateFixture("a"), candidateFixture("b")
	a.Routes = []Route{{Gateway: "lab", Model: "request", Fallback: "none", Restricted: true}}
	b.Routes = []Route{{Gateway: "lab", Model: "request", Fallback: "none"}}
	choice := ScopeChoice{Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"}), Fallbacks: []ScopeSelection{scopedSelection(t, b, ScopeRoute{Gateway: "lab", Model: "request"})}}
	r := scopedFixture(t, f, choice, a, b)
	if r.Recommended != "b" {
		t.Fatalf("restricted route must not rescue the primary: %+v", r)
	}
}

func TestRecommendScopedRouteRestrictionAndRejection(t *testing.T) {
	f := requestFixture()
	a, b, c := candidateFixture("a"), candidateFixture("b"), candidateFixture("c")
	a.Routes = []Route{{Gateway: "lab", Model: "request", Fallback: "none"}, {Gateway: "other", Model: "elsewhere", Fallback: "none"}}
	choice := ScopeChoice{DecisionID: "dec-9", Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"}), Rejected: []string{"b"}}
	r := scopedFixture(t, f, choice, a, b, c)
	var first *Candidate
	for i := range r.Candidates {
		if r.Candidates[i].ID == "a" {
			first = &r.Candidates[i]
		}
	}
	if first == nil || len(first.Routes) != 1 || first.Routes[0].Gateway != "lab" {
		t.Fatalf("only decision routes offered: %+v", r.Candidates)
	}
	if !slices.ContainsFunc(first.Reasons, func(x Reason) bool {
		return x.Code == "not-met" && x.Filter == "scope" && x.Route != nil && x.Route.Model == "elsewhere"
	}) {
		t.Fatal("scope route reason missing", r.Candidates[0].Reasons)
	}
	if !slices.ContainsFunc(r.Excluded, func(e Exclusion) bool {
		return e.ID == "b" && slices.ContainsFunc(e.Reasons, func(x Reason) bool { return x.Code == "rejected" && strings.Contains(x.Detail, "dec-9") })
	}) {
		t.Fatal("rejected reason must name the decision", r.Excluded)
	}
	if !slices.Contains(r.Alternatives, "c") {
		t.Fatal("unselected eligible profile is an alternative", r.Alternatives)
	}
}

func TestRecommendScopedChangedAndSuperseded(t *testing.T) {
	f := requestFixture()
	a, b := candidateFixture("a"), candidateFixture("b")
	changed := scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"})
	a.Judgments[0].Reason = "edited after the decision"
	r := scopedFixture(t, f, ScopeChoice{Primary: changed, Fallbacks: []ScopeSelection{scopedSelection(t, b, ScopeRoute{Gateway: "lab", Model: "request"})}}, a, b)
	if !slices.ContainsFunc(r.Excluded, func(e Exclusion) bool {
		return e.ID == "a" && slices.ContainsFunc(e.Reasons, func(x Reason) bool { return x.Code == "changed-since-decision" })
	}) {
		t.Fatal("changed-since-decision", r.Excluded)
	}
	b2 := candidateFixture("b2")
	b2.Supersedes = "b"
	r = scopedFixture(t, f, ScopeChoice{Primary: scopedSelection(t, b, ScopeRoute{Gateway: "lab", Model: "request"})}, b, b2)
	if r.SupersededLeftOut != 1 || r.Recommended != "" || !slices.Contains(r.Alternatives, "b2") ||
		!slices.ContainsFunc(r.Excluded, func(e Exclusion) bool {
			return e.ID == "b" && slices.ContainsFunc(e.Reasons, func(x Reason) bool { return x.Code == "superseded" })
		}) {
		t.Fatal("superseded selection stays out, no successor followed", r)
	}
}

func TestRecommendScopedNoneSelectedEligible(t *testing.T) {
	f := requestFixture()
	f.Tools = true
	a, b := candidateFixture("a"), candidateFixture("b")
	a.Declared = &Declared{Tools: new(false)}
	b.Declared = &Declared{Tools: new(true)}
	r := scopedFixture(t, f, ScopeChoice{Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"})}, a, b)
	if r.Recommended != "" || !slices.Contains(r.Alternatives, "b") {
		t.Fatal("no selected eligible, alternative remains", r)
	}
}

func TestRecommendScopedDecisionReference(t *testing.T) {
	a, b := candidateFixture("a"), candidateFixture("b")
	choice := ScopeChoice{Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"}), Fallbacks: []ScopeSelection{scopedSelection(t, b, ScopeRoute{Gateway: "lab", Model: "request"})}}
	ref := DecisionReferenceFor("dec-1", "team", "sha256:abc", "2026-01-01T00:00:00Z", choice, ReportWithEvidence([]Profile{a, b}, nil, false))
	if ref.ID != "dec-1" || len(ref.Selected) != 2 || ref.Selected[0].Role != "primary" || ref.Selected[1].Role != "fallback" || ref.Selected[1].Order == nil || *ref.Selected[1].Order != 1 || ref.Selected[0].Status != "current" {
		t.Fatalf("reference: %+v", ref)
	}
	gone := DecisionReferenceFor("dec-1", "team", "sha256:abc", "2026-01-01T00:00:00Z", ScopeChoice{Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"})}, nil)
	if gone.Selected[0].Status != "missing" {
		t.Fatal(gone)
	}
}

func TestRecommendScopedScopeReasonBesideGatewayFailure(t *testing.T) {
	f := requestFixture()
	f.Gateway = "lab"
	a := candidateFixture("a")
	a.Routes = []Route{{Gateway: "lab", Model: "request", Fallback: "none"}, {Gateway: "other", Model: "elsewhere", Fallback: "none"}}
	choice := ScopeChoice{DecisionID: "dec-1", Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"})}
	r := scopedFixture(t, f, choice, a)
	if len(r.Candidates) != 1 || len(r.Candidates[0].Routes) != 1 {
		t.Fatalf("only the decision route is offered: %+v", r.Candidates)
	}
	// The unchosen other-gateway route must carry both reasons.
	if !slices.ContainsFunc(r.Candidates[0].Reasons, func(x Reason) bool {
		return x.Code == "not-met" && x.Filter == "gateway" && x.Route != nil && x.Route.Model == "elsewhere"
	}) {
		t.Fatal("gateway reason missing", r.Candidates[0].Reasons)
	}
	if !slices.ContainsFunc(r.Candidates[0].Reasons, func(x Reason) bool {
		return x.Code == "not-met" && x.Filter == "scope" && x.Route != nil && x.Route.Model == "elsewhere"
	}) {
		t.Fatal("scope reason missing", r.Candidates[0].Reasons)
	}
}

func excludedCodes(r Recommendation, id string) []string {
	var out []string
	for _, e := range r.Excluded {
		if e.ID == id {
			for _, reason := range e.Reasons {
				out = append(out, strings.TrimSuffix(reason.Code+" "+reason.Filter, " "))
			}
		}
	}
	return out
}

func TestRecommendScopedExclusionsKeepEveryReason(t *testing.T) {
	f := requestFixture()
	f.Tools = true
	f.Gateway = "other"
	route := ScopeRoute{Gateway: "lab", Model: "request"}
	a, b := candidateFixture("a"), candidateFixture("b")
	changed := scopedSelection(t, a, route)
	a.Judgments[0].Fit = "unsuitable"
	r := scopedFixture(t, f, ScopeChoice{DecisionID: "dec-1", Primary: changed, Rejected: []string{"b"}}, a, b)
	if got, want := excludedCodes(r, "a"), []string{"changed-since-decision", "unsuitable", "unknown tools", "not-met gateway", "no-route"}; !slices.Equal(got, want) {
		t.Errorf("changed: %v, want %v", got, want)
	}
	if got, want := excludedCodes(r, "b"), []string{"rejected", "unknown tools", "not-met gateway", "no-route"}; !slices.Equal(got, want) {
		t.Errorf("rejected: %v, want %v", got, want)
	}
	if len(r.Candidates) != 0 || r.Recommended != "" {
		t.Error("a changed or rejected profile became a candidate", r)
	}
}

func TestRecommendScopedChangedCountsBeforeSuperseded(t *testing.T) {
	a, next := candidateFixture("a"), candidateFixture("a2")
	next.Supersedes = "a"
	choice := ScopeChoice{DecisionID: "dec-1", Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab", Model: "request"})}
	status := func(ps ...Profile) string {
		return DecisionReferenceFor("dec-1", "team", "", "", choice, ReportWithEvidence(ps, nil, false)).Selected[0].Status
	}
	if got := status(a, next); got != "superseded" {
		t.Error(got)
	}
	a.Judgments[0].Reason = "edited after the decision"
	if got := status(a, next); got != "changed" {
		t.Error("decisions show reports changed first, got", got)
	}
	r := scopedFixture(t, requestFixture(), choice, a, next)
	if got := excludedCodes(r, "a"); !slices.Equal(got, []string{"changed-since-decision", "superseded"}) || r.Recommended != "" {
		t.Error(got, r.Recommended)
	}
}

func TestRecommendScopedRoutesDoNotCollide(t *testing.T) {
	a := candidateFixture("a")
	a.Routes = []Route{{Gateway: "lab", Model: "x\x00y", Fallback: "none"}}
	r := scopedFixture(t, requestFixture(), ScopeChoice{Primary: scopedSelection(t, a, ScopeRoute{Gateway: "lab\x00x", Model: "y"})}, a)
	if r.Recommended != "" || !slices.Contains(excludedCodes(r, "a"), "not-met scope") {
		t.Fatal("a route that the decision does not name was offered", r)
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

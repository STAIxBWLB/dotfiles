package aieval

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
)

// CompareReport is the dot.ai.eval.compare/v1 document. It carries no
// private content and no overall score: two stored runs, the facts that
// differ between them, and per-kind paired evidence.
type CompareReport struct {
	Schema        string             `json:"schema"`
	Baseline      CompareRun         `json:"baseline"`
	Candidate     CompareRun         `json:"candidate"`
	Configuration []ConfigDifference `json:"configuration"`
	Warnings      []CompareWarning   `json:"warnings"`
	Kinds         []KindComparison   `json:"kinds"`
}

type CompareRun struct {
	ID         string `json:"id"`
	Checksum   string `json:"checksum,omitempty"`
	RerunOf    string `json:"rerun_of,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	CacheState string `json:"cache_state,omitempty"`
	Incomplete bool   `json:"incomplete"`
}

type ConfigDifference struct {
	Field     string          `json:"field"`
	State     string          `json:"state"`
	Baseline  json.RawMessage `json:"baseline,omitempty"`
	Candidate json.RawMessage `json:"candidate,omitempty"`
}

type CompareWarning struct {
	Code   string `json:"code"`
	Run    string `json:"run"`
	Detail string `json:"detail"`
}

type KindComparison struct {
	Kind                   string             `json:"kind"`
	Baseline               RunCounts          `json:"baseline"`
	Candidate              RunCounts          `json:"candidate"`
	Pairs                  int                `json:"pairs"`
	BothPass               int                `json:"both_pass"`
	OnlyBaselinePass       []string           `json:"only_baseline_pass,omitempty"`
	OnlyCandidatePass      []string           `json:"only_candidate_pass,omitempty"`
	NeitherPass            int                `json:"neither_pass"`
	Unpaired               []UnpairedCase     `json:"unpaired,omitempty"`
	BaselineAggregate      []Total            `json:"baseline_aggregate_totals,omitempty"`
	CandidateAggregate     []Total            `json:"candidate_aggregate_totals,omitempty"`
	Metrics                []MetricComparison `json:"metrics,omitempty"`
	MetricsWithoutEvidence []string           `json:"metrics_without_evidence,omitempty"`
}

type RunCounts struct {
	Cases           int    `json:"cases"`
	Pass            int    `json:"pass"`
	Fail            int    `json:"fail"`
	Error           int    `json:"error"`
	Skipped         int    `json:"skipped"`
	Missing         int    `json:"missing"`
	Requests        *int64 `json:"requests,omitempty"`
	RequestsMissing int    `json:"requests_missing"`
	FailedRequests  *int64 `json:"failed_requests,omitempty"`
	FailedMissing   int    `json:"failed_requests_missing"`
}

type UnpairedCase struct {
	ID     string `json:"id"`
	Run    string `json:"run"`
	Reason string `json:"reason"`
}

type MetricComparison struct {
	Name      string   `json:"name"`
	Used      int      `json:"used"`
	LeftOut   int      `json:"left_out"`
	Baseline  *Decimal `json:"baseline,omitempty"`
	Candidate *Decimal `json:"candidate,omitempty"`
}

// Decimal exposes the exchange format's decimal type to the CLI layer.
type Decimal = decimal

// String renders the decimal in its shortest round-trip form for display.
func (d Decimal) String() string { return strconv.FormatFloat(float64(d), 'f', -1, 64) }

var compareKinds = []string{"service", "repository", "load"}

var compareMetricNames = []string{
	"first_output_seconds", "wall_seconds", "latency_seconds",
	"output_tokens_per_second", "input_tokens", "output_tokens",
	"reasoning_tokens", "cached_tokens", "memory_available_bytes",
}

// Compare builds the report for two stored runs. It reads only the public
// shape of each run; private content never reaches the report.
func Compare(baseline, candidate Run) CompareReport {
	report := CompareReport{
		Schema:        "dot.ai.eval.compare/v1",
		Baseline:      compareRun(baseline),
		Candidate:     compareRun(candidate),
		Configuration: []ConfigDifference{},
		Warnings:      []CompareWarning{},
		Kinds:         []KindComparison{},
	}
	report.Configuration = compareConfiguration(baseline, candidate)
	for _, kind := range compareKinds {
		if kc, ok := compareKind(baseline, candidate, kind, report.Configuration); ok {
			report.Kinds = append(report.Kinds, kc)
		}
	}
	report.Warnings = compareWarnings(baseline, candidate, report.Kinds)
	return report
}

func compareRun(r Run) CompareRun {
	return CompareRun{
		ID: r.ID, Checksum: r.Checksum, RerunOf: r.RerunOf,
		StartedAt: r.StartedAt, CacheState: r.CacheState, Incomplete: r.Incomplete(),
	}
}

// Compare loads two accepted runs and compares them. An ID that is not
// accepted is refused, naming a quarantined record when one has that ID.
func (s Store) Compare(baselineID, candidateID string) (CompareReport, error) {
	if baselineID == candidateID {
		return CompareReport{}, errors.New("evaluation comparison needs two different run IDs. Give a baseline and a candidate")
	}
	if err := s.checkHome(); err != nil {
		return CompareReport{}, err
	}
	accepted, err := s.loadSet(false)
	if err != nil {
		return CompareReport{}, err
	}
	// Quarantine only supplies a more specific refusal for an absent ID.
	var quarantined map[string]StoredRun
	_, hasBaseline := accepted[baselineID]
	_, hasCandidate := accepted[candidateID]
	if !hasBaseline || !hasCandidate {
		quarantined, err = s.loadSet(true)
		if err != nil {
			return CompareReport{}, err
		}
	}
	baseline, err := compareSelect(accepted, quarantined, baselineID, "baseline")
	if err != nil {
		return CompareReport{}, err
	}
	candidate, err := compareSelect(accepted, quarantined, candidateID, "candidate")
	if err != nil {
		return CompareReport{}, err
	}
	return Compare(baseline, candidate), nil
}

func compareSelect(accepted, quarantined map[string]StoredRun, id, side string) (Run, error) {
	if !validID.MatchString(id) {
		return Run{}, fmt.Errorf("invalid evaluation run ID %s. Use an ID listed by dot ai eval show", id)
	}
	if run, found := accepted[id]; found {
		return run.Run, nil
	}
	if _, found := quarantined[id]; found {
		return Run{}, fmt.Errorf("evaluation run %s is quarantined, not accepted. Compare accepted runs only, or inspect it with dot ai eval show --quarantined %s", id, id)
	}
	return Run{}, fmt.Errorf("evaluation run %s is not accepted. List accepted runs with dot ai eval show", id)
}

func (c *Config) fieldValues() map[string]any {
	if c == nil {
		return nil
	}
	return map[string]any{
		"target":                  c.Target,
		"route":                   c.Route,
		"requested_model":         c.RequestedModel,
		"served_model":            c.ServedModel,
		"revision":                c.Revision,
		"runtime_digest":          c.RuntimeDigest,
		"quantization":            c.Quantization,
		"cache_dtype":             c.CacheDtype,
		"tensor_parallel":         c.TensorParallel,
		"devices":                 c.Devices,
		"placement":               c.Placement,
		"context_tokens":          c.ContextTokens,
		"concurrency":             c.Concurrency,
		"draft_model":             c.DraftModel,
		"reasoning":               c.Reasoning,
		"seed":                    c.Seed,
		"max_output_tokens":       c.MaxOutputTokens,
		"first_output_definition": c.FirstOutputDefinition,
		"scenario":                c.Scenario,
		"harness_version":         c.HarnessVersion,
	}
}

func configFieldOrder() []string {
	return []string{
		"target", "route", "requested_model", "served_model", "revision",
		"runtime_digest", "quantization", "cache_dtype", "tensor_parallel",
		"devices", "placement", "context_tokens", "concurrency", "draft_model",
		"reasoning", "seed", "max_output_tokens", "first_output_definition",
		"scenario", "harness_version",
	}
}

// known reports whether a config field value is present. A nil pointer, an
// empty string, or an empty list is a missing value, never zero or empty.
func known(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []string:
		return len(v) > 0
	case *int64:
		return v != nil
	}
	return false
}

func rawValue(value any) json.RawMessage {
	switch v := value.(type) {
	case string:
		data, _ := json.Marshal(v)
		return data
	case []string:
		data, _ := json.Marshal(v)
		return data
	case *int64:
		if v == nil {
			return nil
		}
		return json.RawMessage(strconv.FormatInt(*v, 10))
	}
	return nil
}

func valuesEqual(a, b any) bool {
	switch av := a.(type) {
	case string:
		bv, _ := b.(string)
		return av == bv
	case []string:
		bv, _ := b.([]string)
		return slices.Equal(av, bv)
	case *int64:
		bv, _ := b.(*int64)
		if av == nil || bv == nil {
			return av == bv
		}
		return *av == *bv
	}
	return false
}

func compareConfiguration(baseline, candidate Run) []ConfigDifference {
	bVals, cVals := baseline.Config.fieldValues(), candidate.Config.fieldValues()
	var diffs []ConfigDifference
	add := func(field string, b, c any) {
		if field == "cache_state" {
			if s, _ := b.(string); s == "unknown" {
				b = ""
			}
			if s, _ := c.(string); s == "unknown" {
				c = ""
			}
		}
		bKnown, cKnown := known(b), known(c)
		switch {
		case bKnown && cKnown && valuesEqual(b, c):
			return
		case bKnown && cKnown:
			diffs = append(diffs, ConfigDifference{Field: field, State: "different", Baseline: rawValue(b), Candidate: rawValue(c)})
		case bKnown || cKnown:
			entry := ConfigDifference{Field: field, State: "one-missing"}
			if bKnown {
				entry.Baseline = rawValue(b)
			} else {
				entry.Candidate = rawValue(c)
			}
			diffs = append(diffs, entry)
		default:
			diffs = append(diffs, ConfigDifference{Field: field, State: "both-missing"})
		}
	}
	for _, field := range configFieldOrder() {
		add(field, bVals[field], cVals[field])
	}
	add("cache_state", baseline.CacheState, candidate.CacheState)
	if diffs == nil {
		diffs = []ConfigDifference{}
	}
	return diffs
}

func servedOf(r Run) string {
	if r.Config == nil {
		return ""
	}
	return r.Config.ServedModel
}

func requestedOf(r Run) string {
	if r.Config == nil {
		return ""
	}
	return r.Config.RequestedModel
}

func configStr(r Run, pick func(*Config) string) string {
	if r.Config == nil {
		return ""
	}
	return pick(r.Config)
}

func compareWarnings(baseline, candidate Run, kinds []KindComparison) []CompareWarning {
	warnings := []CompareWarning{}
	add := func(code, run, detail string) {
		warnings = append(warnings, CompareWarning{Code: code, Run: run, Detail: detail})
	}
	// Cache state.
	switch {
	case baseline.CacheState == "warm" && candidate.CacheState == "cold":
		add("warm-baseline", "both", "the baseline is warm and the candidate is cold, so the comparison may favor the baseline")
	case baseline.CacheState != "" && baseline.CacheState != "unknown" &&
		candidate.CacheState != "" && candidate.CacheState != "unknown" &&
		baseline.CacheState != candidate.CacheState:
		add("cache-state-differs", "both", fmt.Sprintf("cache states differ: baseline %s, candidate %s", baseline.CacheState, candidate.CacheState))
	}
	if baseline.CacheState == "" || baseline.CacheState == "unknown" {
		add("cache-state-unknown", "baseline", "the baseline cache state is unknown or missing")
	}
	if candidate.CacheState == "" || candidate.CacheState == "unknown" {
		add("cache-state-unknown", "candidate", "the candidate cache state is unknown or missing")
	}
	// Budget fields.
	budgetKnown := func(r Run, pick func(*Config) *int64) bool {
		return r.Config != nil && pick(r.Config) != nil
	}
	budgetValue := func(r Run, pick func(*Config) *int64) *int64 {
		if r.Config == nil {
			return nil
		}
		return pick(r.Config)
	}
	budgetDiffers, budgetUnknown := false, false
	for _, field := range []struct {
		name string
		pick func(*Config) *int64
	}{
		{"max_output_tokens", func(c *Config) *int64 { return c.MaxOutputTokens }},
		{"context_tokens", func(c *Config) *int64 { return c.ContextTokens }},
	} {
		bk, ck := budgetKnown(baseline, field.pick), budgetKnown(candidate, field.pick)
		switch {
		case bk && ck && *budgetValue(baseline, field.pick) != *budgetValue(candidate, field.pick):
			budgetDiffers = true
		case bk != ck:
			budgetUnknown = true
		}
	}
	if (baseline.Config != nil && baseline.Config.Reasoning != "") &&
		(candidate.Config != nil && candidate.Config.Reasoning != "") &&
		baseline.Config.Reasoning != candidate.Config.Reasoning {
		budgetDiffers = true
	} else if (baseline.Config != nil && baseline.Config.Reasoning != "") !=
		(candidate.Config != nil && candidate.Config.Reasoning != "") {
		budgetUnknown = true
	}
	if budgetDiffers {
		add("budget-differs", "both", "max_output_tokens, reasoning or context_tokens differs between the runs")
	}
	if budgetUnknown {
		add("budget-unknown", "both", "max_output_tokens, reasoning or context_tokens is missing on exactly one side")
	}
	// Served identity, per run.
	for _, side := range []struct {
		name string
		run  Run
	}{{"baseline", baseline}, {"candidate", candidate}} {
		if servedOf(side.run) == "" {
			add("served-unknown", side.name, "the run has no served_model")
		} else if requestedOf(side.run) != "" && servedOf(side.run) != requestedOf(side.run) {
			add("served-not-requested", side.name, "served_model differs from requested_model; the record cannot tell an alias from a fallback")
		}
	}
	// Completeness, per run.
	if baseline.Incomplete() {
		add("incomplete", "baseline", "the baseline run is incomplete")
	}
	if candidate.Incomplete() {
		add("incomplete", "candidate", "the candidate run is incomplete")
	}
	// First-output definition: warn when a kind has first output times on
	// both sides but the definition differs or is missing on either side.
	bDef := configStr(baseline, func(c *Config) string { return c.FirstOutputDefinition })
	cDef := configStr(candidate, func(c *Config) string { return c.FirstOutputDefinition })
	if bDef == "" || cDef == "" || bDef != cDef {
		for _, kind := range kinds {
			if hasFirstOutput(baseline, kind.Kind) && hasFirstOutput(candidate, kind.Kind) {
				add("first-output-definition", "both", "first_output_definition differs or is missing on one side, so first output times are not compared for "+kind.Kind)
			}
		}
	}
	for _, kind := range kinds {
		if len(kind.Unpaired) > 0 {
			add("not-paired", "both", "some "+kind.Kind+" cases could not be paired")
		}
	}
	return warnings
}

func hasFirstOutput(r Run, kind string) bool {
	for _, c := range r.Cases {
		if c.Kind == kind && c.FirstOutputSeconds != nil {
			return true
		}
	}
	return false
}

func compareKind(baseline, candidate Run, kind string, diffs []ConfigDifference) (KindComparison, bool) {
	bCases, cCases := casesOfKind(baseline, kind), casesOfKind(candidate, kind)
	if len(bCases) == 0 && len(cCases) == 0 && !hasTotalsOfKind(baseline, kind) && !hasTotalsOfKind(candidate, kind) {
		return KindComparison{}, false
	}
	kc := KindComparison{
		Kind:      kind,
		Baseline:  runCounts(bCases),
		Candidate: runCounts(cCases),
	}
	for _, total := range baseline.Totals {
		if total.Kind == kind && baseline.Aggregate(total) {
			kc.BaselineAggregate = append(kc.BaselineAggregate, total)
		}
	}
	for _, total := range candidate.Totals {
		if total.Kind == kind && candidate.Aggregate(total) {
			kc.CandidateAggregate = append(kc.CandidateAggregate, total)
		}
	}
	pairs, unpaired := pairCases(bCases, cCases, baseline.Cases, candidate.Cases)
	kc.Pairs = len(pairs)
	kc.Unpaired = unpaired
	for _, pair := range pairs {
		switch {
		case pair.baseline.Status == "pass" && pair.candidate.Status == "pass":
			kc.BothPass++
		case pair.baseline.Status == "pass":
			kc.OnlyBaselinePass = append(kc.OnlyBaselinePass, pair.baseline.ID)
		case pair.candidate.Status == "pass":
			kc.OnlyCandidatePass = append(kc.OnlyCandidatePass, pair.candidate.ID)
		default:
			kc.NeitherPass++
		}
	}
	sort.Strings(kc.OnlyBaselinePass)
	sort.Strings(kc.OnlyCandidatePass)
	kc.Metrics, kc.MetricsWithoutEvidence = compareMetrics(baseline, candidate, kind, pairs)
	return kc, true
}

func casesOfKind(r Run, kind string) []Case {
	var out []Case
	for _, c := range r.Cases {
		if c.Kind == kind {
			out = append(out, c)
		}
	}
	return out
}

func hasTotalsOfKind(r Run, kind string) bool {
	for _, t := range r.Totals {
		if t.Kind == kind {
			return true
		}
	}
	return false
}

func runCounts(cases []Case) RunCounts {
	counts := RunCounts{RequestsMissing: 0}
	for _, c := range cases {
		counts.Cases++
		switch c.Status {
		case "pass":
			counts.Pass++
		case "fail":
			counts.Fail++
		case "error":
			counts.Error++
		case "skipped":
			counts.Skipped++
		case "missing":
			counts.Missing++
		}
		if c.Requests != nil {
			if counts.Requests == nil {
				v := int64(0)
				counts.Requests = &v
			}
			*counts.Requests += *c.Requests
		} else {
			counts.RequestsMissing++
		}
		if c.FailedRequests != nil {
			if counts.FailedRequests == nil {
				v := int64(0)
				counts.FailedRequests = &v
			}
			*counts.FailedRequests += *c.FailedRequests
		} else {
			counts.FailedMissing++
		}
	}
	if counts.Requests == nil {
		counts.RequestsMissing = counts.Cases
	}
	if counts.FailedRequests == nil {
		counts.FailedMissing = counts.Cases
	}
	return counts
}

type casePair struct{ baseline, candidate Case }

func pairCases(baseline, candidate []Case, allBaseline, allCandidate []Case) ([]casePair, []UnpairedCase) {
	byID := make(map[string]Case, len(candidate))
	for _, c := range candidate {
		byID[c.ID] = c
	}
	otherByID := make(map[string]Case, len(allCandidate))
	for _, c := range allCandidate {
		otherByID[c.ID] = c
	}
	baselineByID := make(map[string]Case, len(allBaseline))
	for _, c := range allBaseline {
		baselineByID[c.ID] = c
	}
	var pairs []casePair
	var unpaired []UnpairedCase
	matched := make(map[string]bool, len(candidate))
	for _, b := range baseline {
		c, found := byID[b.ID]
		if !found {
			if _, ok := otherByID[b.ID]; ok {
				unpaired = append(unpaired, UnpairedCase{ID: b.ID, Run: "baseline", Reason: "kind-differs"})
				continue
			}
			unpaired = append(unpaired, UnpairedCase{ID: b.ID, Run: "baseline", Reason: "only-baseline"})
			continue
		}
		if reason := pairBlocker(b, c); reason != "" {
			unpaired = append(unpaired, UnpairedCase{ID: b.ID, Run: "baseline", Reason: reason})
			continue
		}
		matched[c.ID] = true
		pairs = append(pairs, casePair{b, c})
	}
	for _, c := range candidate {
		if !matched[c.ID] {
			if hasUnpaired(unpaired, c.ID) {
				continue
			}
			if other, ok := baselineByID[c.ID]; ok && other.Kind != c.Kind {
				unpaired = append(unpaired, UnpairedCase{ID: c.ID, Run: "candidate", Reason: "kind-differs"})
				continue
			}
			unpaired = append(unpaired, UnpairedCase{ID: c.ID, Run: "candidate", Reason: "only-candidate"})
		}
	}
	return pairs, unpaired
}

func hasUnpaired(unpaired []UnpairedCase, id string) bool {
	for _, u := range unpaired {
		if u.ID == id {
			return true
		}
	}
	return false
}

func pairBlocker(b, c Case) string {
	switch {
	case b.Kind != c.Kind:
		return "kind-differs"
	case b.Category != "" && c.Category != "" && b.Category != c.Category:
		return "category-differs"
	case b.Source != "" && c.Source != "" && b.Source != c.Source:
		return "source-differs"
	case b.Concurrency != nil && c.Concurrency != nil && *b.Concurrency != *c.Concurrency:
		return "concurrency-differs"
	}
	return ""
}

func metricValue(c Case, name string) (float64, bool) {
	switch name {
	case "first_output_seconds":
		if c.FirstOutputSeconds != nil {
			return float64(*c.FirstOutputSeconds), true
		}
	case "wall_seconds":
		if c.WallSeconds != nil {
			return float64(*c.WallSeconds), true
		}
	case "latency_seconds":
		if c.LatencySeconds != nil {
			return float64(*c.LatencySeconds), true
		}
	case "output_tokens_per_second":
		if c.OutputTokensPerSecond != nil {
			return float64(*c.OutputTokensPerSecond), true
		}
	case "input_tokens":
		if c.InputTokens != nil {
			return float64(*c.InputTokens), true
		}
	case "output_tokens":
		if c.OutputTokens != nil {
			return float64(*c.OutputTokens), true
		}
	case "reasoning_tokens":
		if c.ReasoningTokens != nil {
			return float64(*c.ReasoningTokens), true
		}
	case "cached_tokens":
		if c.CachedTokens != nil {
			return float64(*c.CachedTokens), true
		}
	case "memory_available_bytes":
		if c.MemoryAvailableBytes != nil {
			return float64(*c.MemoryAvailableBytes), true
		}
	}
	return 0, false
}

func compareMetrics(baseline, candidate Run, kind string, pairs []casePair) ([]MetricComparison, []string) {
	firstOutputOK := configStr(baseline, func(c *Config) string { return c.FirstOutputDefinition }) != "" &&
		configStr(baseline, func(c *Config) string { return c.FirstOutputDefinition }) ==
			configStr(candidate, func(c *Config) string { return c.FirstOutputDefinition })
	var metrics []MetricComparison
	var without []string
	for _, name := range compareMetricNames {
		if name == "first_output_seconds" && !firstOutputOK {
			without = append(without, name)
			continue
		}
		var bVals, cVals []float64
		for _, pair := range pairs {
			if pair.baseline.Status != "pass" || pair.candidate.Status != "pass" {
				continue
			}
			bv, bok := metricValue(pair.baseline, name)
			cv, cok := metricValue(pair.candidate, name)
			if bok && cok {
				bVals = append(bVals, bv)
				cVals = append(cVals, cv)
			}
		}
		if len(bVals) == 0 {
			without = append(without, name)
			continue
		}
		bm, cm := median(bVals), median(cVals)
		metrics = append(metrics, MetricComparison{
			Name: name, Used: len(bVals), LeftOut: len(pairs) - len(bVals),
			Baseline: &bm, Candidate: &cm,
		})
	}
	return metrics, without
}

func median(values []float64) decimal {
	sorted := slices.Clone(values)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return decimal(sorted[n/2])
	}
	return decimal((sorted[n/2-1] + sorted[n/2]) / 2)
}

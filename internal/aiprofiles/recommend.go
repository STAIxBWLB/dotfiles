package aiprofiles

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

type Filters struct {
	Scope           string   `json:"scope,omitempty"`
	Task            string   `json:"task"`
	Tools           bool     `json:"tools,omitempty"`
	Streaming       bool     `json:"streaming,omitempty"`
	Input           []string `json:"input_modality,omitempty"`
	Output          []string `json:"output_modality,omitempty"`
	MinContext      *int64   `json:"min_context,omitempty"`
	Locality        string   `json:"locality,omitempty"`
	NoFallback      bool     `json:"no_fallback,omitempty"`
	Gateway         string   `json:"gateway,omitempty"`
	AllowRestricted bool     `json:"allow_restricted,omitempty"`
	Concurrency     *int64   `json:"concurrency,omitempty"`
	MaxFirstOutput  *float64 `json:"max_first_output,omitempty"`
	MinOutputRate   *float64 `json:"min_output_rate,omitempty"`
	Limit           int      `json:"limit"`
	AsOf            string   `json:"-"`
	MaxAge          int      `json:"-"`
}

type Recommendation struct {
	Schema             string  `json:"schema"`
	AsOf               string  `json:"as_of"`
	MaxAge             int     `json:"max_age_days"`
	Request            Filters `json:"request"`
	CatalogSHA256      string  `json:"catalog_sha256"`
	AvailabilitySource string  `json:"availability_source"`
	// Availability is nil unless the caller asked the gateways. It never
	// changes the answer.
	Availability      []GatewayAvailability `json:"availability,omitzero"`
	Decision          *DecisionReference    `json:"decision,omitempty"`
	Recommended       string                `json:"recommended,omitempty"`
	FallbackOrder     []string              `json:"fallback_order"`
	Alternatives      []string              `json:"alternatives"`
	Candidates        []Candidate           `json:"candidates"`
	CandidatesTotal   int                   `json:"candidates_total"`
	Excluded          []Exclusion           `json:"excluded"`
	ExcludedTotal     int                   `json:"excluded_total"`
	SupersededLeftOut int                   `json:"superseded_left_out"`
}

// ScopeRoute is one gateway and model a decision selected for a profile.
type ScopeRoute struct {
	Gateway string `json:"gateway"`
	Model   string `json:"model"`
}

// ScopeSelection is one decision selection, as plain data: a profile,
// its checksum at decision time and the routes the decision names.
type ScopeSelection struct {
	Profile         string
	ProfileChecksum string
	Routes          []ScopeRoute
}

// ScopeChoice is one task choice of a decision: a primary, fallbacks in
// order and rejected profile IDs, plus the decision's own ID.
type ScopeChoice struct {
	DecisionID string
	Primary    ScopeSelection
	Fallbacks  []ScopeSelection
	Rejected   []string
}

// DecisionReference is the decision metadata a scoped report carries.
// Reason texts are not included; they belong to decisions show.
type DecisionReference struct {
	ID        string             `json:"id"`
	Scope     string             `json:"scope"`
	Checksum  string             `json:"checksum"`
	DecidedAt string             `json:"decided_at"`
	Selected  []DecisionSelected `json:"selected"`
}

// DecisionSelected is one selection of the task, in decision order, with
// the profile status at report time.
type DecisionSelected struct {
	Profile string `json:"profile"`
	Role    string `json:"role"`
	Order   *int64 `json:"order,omitempty"`
	Status  string `json:"status"`
}

// GatewayAvailability is what one gateway answered at CheckedAt.
type GatewayAvailability struct {
	Gateway   string              `json:"gateway"`
	CheckedAt string              `json:"checked_at"`
	Health    string              `json:"health"`
	Listing   string              `json:"listing"`
	Detail    string              `json:"detail,omitempty"`
	Models    []ModelAvailability `json:"models"`
}

// ModelAvailability says whether the gateway lists a model ID, or nothing when
// the listing was not read. A listed model may still not answer.
type ModelAvailability struct {
	Model  string `json:"model"`
	Listed *bool  `json:"listed,omitempty"`
}

type Reason struct {
	Code   string `json:"code"`
	Filter string `json:"filter,omitempty"`
	Route  *Route `json:"route,omitempty"`
	Detail string `json:"detail"`
}

type Exclusion struct {
	ID      string   `json:"id"`
	Model   string   `json:"model"`
	Reasons []Reason `json:"reasons"`
}

type Candidate struct {
	Exclusion
	Aliases           []string              `json:"aliases"`
	Role              string                `json:"role"`
	Order             *int64                `json:"order"`
	Provenance        *Provenance           `json:"provenance"`
	Routes            []Route               `json:"routes"`
	Judgment          SelectedJudgment      `json:"judgment"`
	Observations      []SelectedObservation `json:"observations"`
	ObservationsTotal int                   `json:"observations_total,omitempty"`
	Limitations       []SelectedLimitation  `json:"limitations"`
	LimitationsTotal  int                   `json:"limitations_total,omitempty"`
	Caveats           []string              `json:"caveats"`
}

type ItemStatus struct {
	Stale         bool `json:"stale"`
	Truncated     bool `json:"truncated,omitempty"`
	EvidenceTotal int  `json:"evidence_total,omitempty"`
}

type SelectedJudgment struct {
	JudgmentReport
	ItemStatus
}
type SelectedObservation struct {
	ObservationReport
	ItemStatus
}
type SelectedLimitation struct {
	LimitationReport
	ItemStatus
}

func (f Filters) validate(gateways []string) (time.Time, error) {
	day, err := time.Parse(time.DateOnly, f.AsOf)
	switch {
	case !slices.Contains(tasks, f.Task):
		return day, errors.New("supply --task with one of " + strings.Join(tasks, ", "))
	case err != nil:
		return day, errors.New("use YYYY-MM-DD for --as-of")
	case f.MaxAge < 0:
		return day, errors.New("use a non-negative --max-age")
	case f.Limit < 1 || f.Limit > 20:
		return day, errors.New("use --limit between 1 and 20")
	case f.Gateway != "" && !slices.Contains(gateways, f.Gateway):
		return day, errors.New("choose a configured --gateway from the dot configuration")
	case f.Locality != "" && !slices.Contains(localities, f.Locality):
		return day, errors.New("use local or cloud for --locality")
	case f.MinContext != nil && *f.MinContext < 0:
		return day, errors.New("use a non-negative --min-context")
	case f.Concurrency != nil && *f.Concurrency < 1:
		return day, errors.New("use a positive --concurrency")
	}
	for _, v := range []*float64{f.MaxFirstOutput, f.MinOutputRate} {
		if v != nil && (*v < 0 || math.IsNaN(*v) || math.IsInf(*v, 0)) {
			return day, errors.New("use finite non-negative values for --max-first-output and --min-output-rate")
		}
	}
	for _, ms := range [][]string{f.Input, f.Output} {
		for _, m := range ms {
			if !slices.Contains(modalities, m) {
				return day, errors.New("choose modalities from " + strings.Join(modalities, ", "))
			}
		}
	}
	return day, nil
}

// Recommend uses only the supplied snapshot. Rank before applying the display limit.
func Recommend(profiles []ProfileReport, gateways []string, f Filters) (Recommendation, error) {
	return recommend(profiles, gateways, f, nil)
}

// RecommendScoped answers from a decision choice instead of stored roles.
// The decision supplies roles, routes and rejections for the whole answer;
// roles never mix with it. Only selected profiles can be recommended, and
// only over the decision's routes.
func RecommendScoped(profiles []ProfileReport, gateways []string, f Filters, choice ScopeChoice) (Recommendation, error) {
	return recommend(profiles, gateways, f, &choice)
}

// scopedStatus is the #708 profile status of a selection: superseded when
// the catalog has a successor, changed when the content digest differs
// from the decision's, missing when the ID is absent, unreadable when the
// digest cannot be computed, unverified without a decision checksum.
func scopedStatus(p ProfileReport, ok bool, checksum string) string {
	switch {
	case !ok:
		return "missing"
	case !p.Current:
		return "superseded"
	case checksum == "":
		return "unverified"
	default:
		d, err := ProfileDigest(p.Profile)
		if err != nil {
			return "unreadable"
		}
		if d != checksum {
			return "changed"
		}
		return "current"
	}
}

func recommend(profiles []ProfileReport, gateways []string, f Filters, choice *ScopeChoice) (Recommendation, error) {
	r := Recommendation{
		Schema: "dot.ai.models.recommend/v1", AsOf: f.AsOf, MaxAge: f.MaxAge,
		Request: f, AvailabilitySource: "not-checked",
		FallbackOrder: []string{}, Alternatives: []string{},
		Candidates: []Candidate{}, Excluded: []Exclusion{},
	}
	day, err := f.validate(gateways)
	if err != nil {
		return r, err
	}
	// No supported calendar date is farther than four million days away.
	cutoff := day.AddDate(0, 0, -min(f.MaxAge, 4000000))
	var sel map[string]ScopeSelection
	var rejected map[string]bool
	if choice != nil {
		sel = map[string]ScopeSelection{}
		if choice.Primary.Profile != "" {
			sel[choice.Primary.Profile] = choice.Primary
		}
		for _, fb := range choice.Fallbacks {
			if _, dup := sel[fb.Profile]; dup {
				continue
			}
			sel[fb.Profile] = fb
		}
		rejected = map[string]bool{}
		for _, id := range choice.Rejected {
			rejected[id] = true
		}
	}
	catalog := make([]Profile, len(profiles))
	for i, p := range profiles {
		catalog[i] = p.Profile
		catalog[i].Provenance = nil
		if !p.Current {
			r.SupersededLeftOut++
			if choice != nil && slices.ContainsFunc([]string{choice.Primary.Profile}, func(id string) bool { return id == p.ID }) || choice != nil && slices.ContainsFunc(choice.Fallbacks, func(fb ScopeSelection) bool { return fb.Profile == p.ID }) {
				r.Excluded = append(r.Excluded, Exclusion{ID: p.ID, Model: p.Model, Reasons: []Reason{{Code: "superseded", Detail: "The decision selected this profile, but it is not current. Record a new decision that names the current profile"}}})
			}
			continue
		}
		if choice != nil {
			if rejected[p.ID] {
				r.Excluded = append(r.Excluded, Exclusion{ID: p.ID, Model: p.Model, Reasons: []Reason{{Code: "rejected", Detail: "Decision " + choice.DecisionID + " rejected this profile. Record a new decision to select it again"}}})
				continue
			}
			if s, ok := sel[p.ID]; ok && scopedStatus(p, true, s.ProfileChecksum) != "current" {
				code := "changed-since-decision"
				if !p.Current {
					code = "superseded"
				}
				r.Excluded = append(r.Excluded, Exclusion{ID: p.ID, Model: p.Model, Reasons: []Reason{{Code: code, Detail: "The decision selected this profile, but it is not current. Record a new decision that names the current profile"}}})
				continue
			}
		}
		c, ok := selectCandidate(p, gateways, f, cutoff, choice)
		if ok {
			r.Candidates = append(r.Candidates, c)
		} else {
			c.Reasons = slices.DeleteFunc(c.Reasons, func(reason Reason) bool {
				return reason.Code == "met" || reason.Code == "judgment"
			})
			r.Excluded = append(r.Excluded, c.Exclusion)
		}
	}
	sortProfiles(catalog)
	data, err := aieval.CanonicalJSON(catalog, false)
	if err != nil {
		return r, err
	}
	r.CatalogSHA256 = aieval.FileDigest(data)
	slices.SortFunc(r.Excluded, func(a, b Exclusion) int { return cmp.Compare(a.ID, b.ID) })
	r.ExcludedTotal = len(r.Excluded)
	r.Excluded = r.Excluded[:min(20, len(r.Excluded))]
	slices.SortFunc(r.Candidates, func(a, b Candidate) int {
		return cmp.Or(compareRole(a, b), cmp.Compare(slices.Index(fits, a.Judgment.Fit), slices.Index(fits, b.Judgment.Fit)),
			compareSpecificity(a, b, f.Task),
			cmp.Compare(b.Judgment.Date, a.Judgment.Date), cmp.Compare(a.ID, b.ID))
	})
	r.CandidatesTotal = len(r.Candidates)
	for i := range r.Candidates {
		c := &r.Candidates[i]
		if i > 0 && c.Role != "" && compareRole(*c, r.Candidates[i-1]) == 0 {
			c.warn("role-conflict")
			r.Candidates[i-1].warn("role-conflict")
		}
	}
	r.Candidates = r.Candidates[:min(f.Limit, len(r.Candidates))]
	// With a decision only selected profiles are recommended or listed as
	// fallback; the rest are alternatives. Without one the first candidate
	// is recommended and fallbacks are followed as before.
	for i := range r.Candidates {
		c := r.Candidates[i]
		switch {
		case choice == nil && i == 0:
			r.Recommended = c.ID
		case choice != nil && r.Recommended == "" && (c.Role == "primary" || c.Role == "fallback"):
			// The first eligible selection is recommended, even when the
			// decision's primary was filtered out.
			r.Recommended = c.ID
		case c.Role == "fallback" && !f.NoFallback:
			r.FallbackOrder = append(r.FallbackOrder, c.ID)
		default:
			r.Alternatives = append(r.Alternatives, c.ID)
		}
	}
	return r, nil
}

func compareSpecificity(a, b Candidate, task string) int {
	if a.Judgment.Task == b.Judgment.Task {
		return 0
	}
	if a.Judgment.Task == task {
		return -1
	}
	return 1
}

func compareRole(a, b Candidate) int {
	roles := []string{"primary", "fallback", ""}
	if a.Role == "fallback" && b.Role == "fallback" {
		return cmp.Compare(*a.Order, *b.Order)
	}
	return cmp.Compare(slices.Index(roles, a.Role), slices.Index(roles, b.Role))
}

func (c *Candidate) warn(code string) {
	if !slices.Contains(c.Caveats, code) {
		c.Caveats = append(c.Caveats, code)
	}
}

func selectCandidate(p ProfileReport, gateways []string, f Filters, cutoff time.Time, choice *ScopeChoice) (Candidate, bool) {
	c := Candidate{
		Exclusion: Exclusion{ID: p.ID, Model: p.Model},
		Aliases:   append([]string{}, p.Aliases...), Provenance: p.Provenance,
		Caveats: []string{}, Observations: []SelectedObservation{}, Limitations: []SelectedLimitation{},
	}
	if choice != nil {
		// The decision replaces roles. A stored role that differs from
		// the decision's gets the caveat, never the role.
		stored := Role{}
		for _, r := range p.Roles {
			if r.Task == f.Task {
				stored = r
			}
		}
		if choice.Primary.Profile == p.ID {
			c.Role = "primary"
		} else {
			for i, fb := range choice.Fallbacks {
				if fb.Profile == p.ID {
					c.Role = "fallback"
					order := int64(i + 1)
					c.Order = &order
					break
				}
			}
		}
		if stored.Role != "" && (stored.Role != c.Role || stored.Role == "fallback" && c.Role == "fallback" && (stored.Order == nil || c.Order == nil || *stored.Order != *c.Order)) {
			c.warn("role-differs")
		}
	} else {
		for _, r := range p.Roles {
			if r.Task == f.Task {
				c.Role, c.Order = r.Role, r.Order
			}
		}
	}
	if len(p.SupersedesUnresolved) > 0 {
		c.warn("supersedes-unresolved")
	}
	for _, j := range p.Judgments {
		best := c.Judgment
		if j.Task != f.Task && (j.Task != "general" || best.Task == f.Task) {
			continue
		}
		if j.Task != best.Task || j.Date > best.Date || j.Date == best.Date && slices.Index(fits, j.Fit) > slices.Index(fits, best.Fit) {
			c.Judgment.JudgmentReport = j
		}
	}
	j := &c.Judgment
	switch j.Fit {
	case "":
		c.Reasons = append(c.Reasons, Reason{Code: "no-judgment", Detail: "No judgment for this task or general use"})
	case "unsuitable":
		c.Reasons = append(c.Reasons, Reason{Code: "unsuitable", Detail: "The selected judgment rules out this task"})
	default:
		c.Reasons = append(c.Reasons, Reason{Code: "judgment", Detail: j.Task + " fit is " + j.Fit})
		if j.Task != f.Task {
			c.warn("general-judgment")
		}
		if j.Fit == "limited" {
			c.warn("limited-fit")
		}
		j.ItemStatus = c.item(j.Date, f.AsOf, cutoff, &j.Evidence, &j.Reason)
		if j.Stale {
			c.warn("stale-judgment")
		}
	}
	eligible := j.Fit != "" && j.Fit != "unsuitable"
	check := func(filter string, known, met bool, detail string) {
		if !known || !met {
			eligible = false
		}
		c.check(filter, known, met, detail, nil)
	}
	d := p.Declared
	if d == nil {
		d = &Declared{}
	}
	if f.Tools {
		check("tools", d.Tools != nil, d.Tools != nil && *d.Tools, "Tools required")
	}
	if f.Streaming {
		check("streaming", d.Streaming != nil, d.Streaming != nil && *d.Streaming, "Streaming required")
	}
	if f.Locality != "" {
		check("locality", d.Locality != "", d.Locality == f.Locality, "Required locality: "+f.Locality)
	}
	for _, m := range f.Input {
		check("input-modality", len(d.InputModalities) > 0, slices.Contains(d.InputModalities, m), m)
	}
	for _, m := range f.Output {
		check("output-modality", len(d.OutputModalities) > 0, slices.Contains(d.OutputModalities, m), m)
	}
	if f.MinContext != nil {
		known := p.Variant != nil && p.Variant.ContextTokens != nil
		check("min-context", known, known && *p.Variant.ContextTokens >= *f.MinContext, "Declared context capacity")
	}
	c.measurements(p, f, cutoff, check)
	for _, route := range p.Routes {
		usable := true
		require := func(filter string, known, met bool, detail string) {
			if !known || !met {
				usable = false
				c.check(filter, known, met, detail, &route)
			}
		}
		require("gateway", true, slices.Contains(gateways, route.Gateway), "Gateway must be configured")
		if f.Gateway != "" {
			require("gateway", true, route.Gateway == f.Gateway, "Gateway must match the request")
		}
		if !f.AllowRestricted {
			require("allow-restricted", true, !route.Restricted, "Restricted route requires --allow-restricted")
		}
		if f.Locality == "local" {
			require("locality", route.Fallback != "", route.Fallback == "none" || route.Fallback == "local", "Local use requires none or local fallback")
		}
		if f.NoFallback {
			require("no-fallback", route.Fallback != "", route.Fallback == "none", "Fallback must be none")
		}
		if choice != nil && c.Role != "" {
			// A selected profile is offered only over the decision's
			// routes. Every unchosen route is reported here, even when
			// another requirement already failed for it.
			allowed := map[string]bool{}
			for _, s := range append([]ScopeSelection{choice.Primary}, choice.Fallbacks...) {
				if s.Profile != p.ID {
					continue
				}
				for _, r := range s.Routes {
					allowed[r.Gateway+"\x00"+r.Model] = true
				}
			}
			if !allowed[route.Gateway+"\x00"+route.Model] {
				usable = false
				c.check("scope", true, false, "The decision does not select this route", &route)
			}
		}
		if usable {
			c.Routes = append(c.Routes, route)
		}
	}
	if len(c.Routes) == 0 {
		c.Reasons = append(c.Reasons, Reason{Code: "no-route", Detail: "No usable route"})
	}
	return c, eligible && len(c.Routes) > 0
}

func (c *Candidate) check(filter string, known, met bool, detail string, route *Route) {
	code := "met"
	if !known {
		code = "unknown"
	} else if !met {
		code = "not-met"
	}
	c.Reasons = append(c.Reasons, Reason{Code: code, Filter: filter, Route: route, Detail: detail})
}

// DecisionReferenceFor builds the report's decision block from plain
// choice data and the catalog reports, so the command layer never needs
// a decision-specific type here.
func DecisionReferenceFor(id, scope, checksum, decidedAt string, choice ScopeChoice, profiles []ProfileReport) DecisionReference {
	byID := make(map[string]ProfileReport, len(profiles))
	for _, p := range profiles {
		byID[p.ID] = p
	}
	status := func(s ScopeSelection) string {
		p, ok := byID[s.Profile]
		return scopedStatus(p, ok, s.ProfileChecksum)
	}
	ref := DecisionReference{ID: id, Scope: scope, Checksum: checksum, DecidedAt: decidedAt, Selected: []DecisionSelected{}}
	if choice.Primary.Profile != "" {
		ref.Selected = append(ref.Selected, DecisionSelected{Profile: choice.Primary.Profile, Role: "primary", Status: status(choice.Primary)})
	}
	for i, fb := range choice.Fallbacks {
		order := int64(i + 1)
		ref.Selected = append(ref.Selected, DecisionSelected{Profile: fb.Profile, Role: "fallback", Order: &order, Status: status(fb)})
	}
	return ref
}

func (c *Candidate) item(date, asOf string, cutoff time.Time, evidence *[]EvidenceReport, text *string) ItemStatus {
	var s ItemStatus
	if date != "" {
		d, _ := time.Parse(time.DateOnly, date)
		s.Stale = d.Before(cutoff)
		if date > asOf {
			c.warn("future-date")
		}
	}
	if text != nil {
		runes := []rune(*text)
		if len(runes) > 500 {
			*text = string(runes[:500])
			s.Truncated = true
		}
	}
	for _, e := range *evidence {
		if e.Status != "" && e.Status != StatusAvailable {
			c.warn("evidence-" + string(e.Status))
		}
	}
	if len(*evidence) > 10 {
		s.EvidenceTotal = len(*evidence)
		*evidence = (*evidence)[:10]
	}
	return s
}

func (c *Candidate) measurements(p ProfileReport, f Filters, cutoff time.Time, check func(string, bool, bool, string)) {
	var first, rate *float64
	var concurrency *int64
	tested := false
	for _, o := range p.Observations {
		date := ""
		if o.ObservedAt != "" {
			date = o.ObservedAt[:10]
		}
		s := c.item(date, f.AsOf, cutoff, &o.Evidence, nil)
		c.Observations = append(c.Observations, SelectedObservation{o, s})
		if s.Stale {
			c.warn("stale-observation")
		}
		if o.State != "measured" {
			c.warn(o.State + "-observation")
			continue
		}
		if s.Stale {
			continue
		}
		switch o.Metric {
		case "tested_context_tokens":
			if f.MinContext != nil && o.Value.(int64) >= *f.MinContext {
				tested = true
			}
		case "wall_seconds", "latency_seconds", "first_output_seconds", "output_tokens_per_second":
			if o.Concurrency != nil && (concurrency == nil || *o.Concurrency > *concurrency) {
				concurrency = o.Concurrency
			}
			if f.Concurrency != nil && (o.Concurrency == nil || *o.Concurrency < *f.Concurrency) {
				continue
			}
			value := float64(o.Value.(aieval.Decimal))
			if o.Metric == "first_output_seconds" && (first == nil || value > *first) {
				first = &value
			}
			if o.Metric == "output_tokens_per_second" && (rate == nil || value < *rate) {
				rate = &value
			}
		}
	}
	if f.MinContext != nil && !tested {
		c.warn("context-not-tested")
	}
	if f.Concurrency != nil {
		check("concurrency", concurrency != nil, concurrency != nil && *concurrency >= *f.Concurrency, "Measured timing concurrency")
	}
	if f.MaxFirstOutput != nil {
		check("max-first-output", first != nil, first != nil && *first <= *f.MaxFirstOutput, "Slowest measured first output")
	}
	if f.MinOutputRate != nil {
		check("min-output-rate", rate != nil, rate != nil && *rate >= *f.MinOutputRate, "Lowest measured output rate")
	}
	for _, l := range p.Limitations {
		s := c.item(l.Date, f.AsOf, cutoff, &l.Evidence, &l.Text)
		c.Limitations = append(c.Limitations, SelectedLimitation{l, s})
	}
	slices.SortStableFunc(c.Observations, func(a, b SelectedObservation) int {
		x, _ := time.Parse(time.RFC3339, a.ObservedAt)
		y, _ := time.Parse(time.RFC3339, b.ObservedAt)
		return y.Compare(x)
	})
	slices.SortStableFunc(c.Limitations, func(a, b SelectedLimitation) int { return cmp.Compare(b.Date, a.Date) })
	if len(c.Observations) > 10 {
		c.ObservationsTotal = len(c.Observations)
		c.Observations = c.Observations[:10]
	}
	if len(c.Limitations) > 10 {
		c.LimitationsTotal = len(c.Limitations)
		c.Limitations = c.Limitations[:10]
	}
}

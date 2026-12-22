package aigateway

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// This file reproduces, from the combo rows alone, which target OmniRoute
// 3.8.55 tries first for one request: a fresh text chat request with no
// session, no tags and no cache history, while the provider's circuit
// breaker is closed (spec #699). Breaker state, model availability,
// continuity stickiness, prompt-cache affinity and task-aware ordering are
// outside that claim by definition. Each rule cites the 3.8.55 npm package
// source (open-sse/ and src/ ship as TypeScript).

// comboFirstOutcome is how far doctor could resolve a combo.
type comboFirstOutcome int

const (
	// comboResolved: first is the target OmniRoute tries first.
	comboResolved comboFirstOutcome = iota
	// comboUndetermined: the order depends on state doctor cannot read.
	comboUndetermined
	// comboInvalid: OmniRoute rejects the combo for chat.
	comboInvalid
)

// comboStep is one normalized step (src/lib/combos/steps.ts normalizeComboStep).
type comboStep struct {
	id        string
	kind      string // model, combo-ref or provider-wildcard
	model     string // provider/model for a model step
	provider  string
	comboName string
	// scheduled is set for any step with a schedule. Whether it is active
	// depends on the request time (open-sse/services/combo/targetSchedule.ts
	// createComboScheduleMatcher), so a path through it is undetermined.
	scheduled bool
	// pins are the step's connection allowlist (steps.ts implicitPinAllowlist).
	pins []string
}

// comboFirst is the resolution of one combo.
type comboFirst struct {
	outcome comboFirstOutcome
	step    comboStep
	reason  string
}

// chatEligibility answers whether a model step can serve chat. 3.8.55
// drops a media-only step before ordering (endpointCapabilities.ts:103
// targetSupportsEndpoint, :92 isMediaOnlyTarget). Ruling of 2026-12-22 on
// #699: dot carries no media model lists.
type chatEligibility int

const (
	eligibleChat chatEligibility = iota
	eligibleUnknown
)

// stepChatEligibility is the one place that decides chat eligibility.
//   - A model the gateway lists in GET /api/models is a chat model. That
//     list is built from PROVIDER_MODELS (dist chunks/81653.js module 572262,
//     Object.entries(PROVIDER_MODELS)), the registry isMediaOnlyTarget checks
//     first through getModelsByProviderId (providerModels.ts:439), so a
//     listed model is never dropped as media-only.
//   - An unlisted model on a provider with a media, search or fetch catalog
//     may be media-only: dot cannot tell.
//   - targetProvider resolves a provider by id or alias and otherwise keeps
//     the raw id (comboStructure.ts:68 resolveComboProviderId), so a custom
//     node id has no media catalog and its models are chat models.
//   - Without a provider prefix the image alias table could still match,
//     and on another release the catalog list may differ: dot cannot tell.
func stepChatEligibility(s comboStep, listed func(model string) bool, release string) chatEligibility {
	if listed(s.model) {
		return eligibleChat
	}
	if release != mediaCatalogRelease || s.provider == "" || mediaCatalogProviders[s.provider] {
		return eligibleUnknown
	}
	return eligibleChat
}

// hiddenLookup reports whether a step is hidden from combos, or that dot
// cannot tell, or is nil when the hidden-model list could not be read.
type hiddenLookup func(provider, model string) (hidden, unknown bool)

// declaredStrategy reports whether a strategy keeps the declared order.
// normalizeRoutingStrategy (src/shared/constants/routingStrategies.ts:71)
// trims and lowercases, and maps a missing or unknown value to priority.
// Of the strategies whose traits keep ordering "declared"
// (open-sse/services/combo/strategyRegistry.ts), priority and context-relay
// take no other branch. weighted picks by weight, round-robin rotates, jev
// reorders, and fusion and pipeline dispatch before ordering.
func declaredStrategy(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "usage":
		s = "least-used"
	case "context":
		s = "context-optimized"
	case "weekly-reset", "reset-window-order":
		s = "reset-window"
	}
	if !knownStrategies[s] {
		s = "priority"
	}
	return s, s == "priority" || s == "context-relay"
}

// knownStrategies are the 3.8.55 strategies (strategyRegistry.ts
// STRATEGY_TRAIT_OVERRIDES).
var knownStrategies = map[string]bool{
	"priority": true, "weighted": true, "round-robin": true, "context-relay": true,
	"fill-first": true, "p2c": true, "random": true, "least-used": true,
	"cost-optimized": true, "reset-aware": true, "reset-window": true,
	"expiry-first": true, "headroom": true, "quota-weighted": true,
	"strict-random": true, "auto": true, "lkgp": true, "jev": true,
	"context-optimized": true, "cache-optimized": true, "fusion": true,
	"pipeline": true, "quota-share": true,
}

var slugRun = regexp.MustCompile(`[^a-z0-9]+`)

// slugify follows steps.ts slugify.
func slugify(v string) string {
	s := slugRun.ReplaceAllString(strings.ToLower(v), "-")
	s = strings.TrimPrefix(strings.TrimSuffix(s, "-"), "-")
	if s == "" {
		return "step"
	}
	return s
}

// stepID follows steps.ts buildStepId.
func stepID(kind, comboName string, index int, seed string) string {
	k := "model"
	switch kind {
	case "combo-ref":
		k = "ref"
	case "provider-wildcard":
		k = "wildcard"
	}
	if comboName == "" {
		comboName = "combo"
	}
	id := strings.Join([]string{slugify(comboName), k, strconv.Itoa(index + 1), slugify(seed)}, "-")
	if len(id) > 200 {
		id = id[:200]
	}
	return id
}

func trimmed(row map[string]any, key string) string {
	s, _ := row[key].(string)
	return strings.TrimSpace(s)
}

// fullModel follows steps.ts toFullModelString.
func fullModel(model, provider string) string {
	if strings.Contains(model, "/") || provider == "" {
		return model
	}
	return provider + "/" + model
}

func providerOf(model string) string {
	if p, _, ok := strings.Cut(model, "/"); ok {
		return p
	}
	return ""
}

// normalizeStep follows steps.ts normalizeComboStep; nil drops the step.
func normalizeStep(entry any, comboName string, index int, comboNames map[string]bool) *comboStep {
	if s, ok := entry.(string); ok {
		target := strings.TrimSpace(s)
		if target == "" {
			return nil
		}
		// shouldTreatAsComboRef: a bare string naming a combo.
		if comboNames[target] || target == comboName {
			return &comboStep{id: stepID("combo-ref", comboName, index, target), kind: "combo-ref", comboName: target}
		}
		// parseProviderWildcardPattern: provider/pattern with a *.
		if p, pattern, ok := strings.Cut(target, "/"); ok && strings.TrimSpace(p) != "" && strings.Contains(pattern, "*") {
			return &comboStep{id: stepID("provider-wildcard", comboName, index, strings.TrimSpace(p)+"/"+strings.TrimSpace(pattern)), kind: "provider-wildcard", provider: strings.TrimSpace(p)}
		}
		return &comboStep{id: stepID("model", comboName, index, target), kind: "model", model: target, provider: providerOf(target)}
	}
	row, ok := entry.(map[string]any)
	if !ok {
		return nil
	}
	// readScheduleMeta: an absent schedule is none; any other value must
	// pass comboTargetScheduleSchema or the step is dropped. null fails it.
	sched, hasSchedule := row["schedule"]
	if hasSchedule && sched == nil {
		return nil
	}
	step := &comboStep{id: trimmed(row, "id"), scheduled: hasSchedule}
	switch row["kind"] {
	case "combo-ref":
		name := trimmed(row, "comboName")
		if name == "" {
			return nil
		}
		step.kind, step.comboName = "combo-ref", name
		if step.id == "" {
			step.id = stepID("combo-ref", comboName, index, name)
		}
		return step
	case "provider-wildcard":
		step.kind = "provider-wildcard"
		step.provider = firstNonEmpty(trimmed(row, "providerId"), trimmed(row, "provider"), providerOf(trimmed(row, "model")))
		if step.provider == "" {
			return nil
		}
		if step.id == "" {
			pattern := firstNonEmpty(trimmed(row, "modelPattern"), "*")
			step.id = stepID("provider-wildcard", comboName, index, step.provider+"/"+pattern)
		}
		return step
	}
	raw := trimmed(row, "model")
	if raw == "" {
		return nil
	}
	provider := firstNonEmpty(trimmed(row, "providerId"), trimmed(row, "provider"), providerOf(raw))
	// A non-explicit model step naming a combo is a combo reference.
	if row["kind"] != "model" && provider == "" && (comboNames[raw] || raw == comboName) {
		step.kind, step.comboName = "combo-ref", raw
		if step.id == "" {
			step.id = stepID("combo-ref", comboName, index, raw)
		}
		return step
	}
	step.kind, step.model, step.provider = "model", fullModel(raw, provider), provider
	if step.id == "" {
		step.id = stepID("model", comboName, index, step.model)
	}
	// implicitPinAllowlist: a non-empty allowlist wins, else the pin.
	for _, id := range anyList(row["allowedConnectionIds"]) {
		if s, _ := id.(string); strings.TrimSpace(s) != "" {
			step.pins = append(step.pins, strings.TrimSpace(s))
		}
	}
	if len(step.pins) == 0 {
		if pin := trimmed(row, "connectionId"); pin != "" {
			step.pins = []string{pin}
		}
	}
	return step
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// tierOrder follows comboStructure.ts getCompositeTierStepOrder (208-256):
// tier names, defaultTier, stepId and fallbackTier are trimmed, and the
// default tier's fallbackTier chain comes first. The remaining tiers follow
// in Object.entries order of the stored JSON, which a Go map does not keep,
// so they are returned as a set. ok is false without a usable defaultTier
// or tiers map: then OmniRoute keeps the array order.
func tierOrder(config map[string]any) (chain []string, rest map[string]bool, ok bool) {
	ct, _ := config["compositeTiers"].(map[string]any)
	if ct == nil {
		return nil, nil, false
	}
	def, _ := ct["defaultTier"].(string)
	def = strings.TrimSpace(def)
	tiers, _ := ct["tiers"].(map[string]any)
	if def == "" || tiers == nil {
		return nil, nil, false
	}
	type tier struct{ step, fallback string }
	entries := map[string]tier{}
	for name, v := range tiers {
		raw, _ := v.(map[string]any)
		n, step := strings.TrimSpace(name), trimmed(raw, "stepId")
		if raw == nil || n == "" || step == "" {
			continue
		}
		entries[n] = tier{step, trimmed(raw, "fallbackTier")}
	}
	// hasCompositeTierRuntimeOrder: an empty order means array order.
	if len(entries) == 0 {
		return nil, nil, false
	}
	seen, visited := map[string]bool{}, map[string]bool{}
	for cur := def; cur != ""; {
		e, found := entries[cur]
		if !found || visited[cur] {
			break
		}
		visited[cur] = true
		if !seen[e.step] {
			chain, seen[e.step] = append(chain, e.step), true
		}
		cur = e.fallback
	}
	rest = map[string]bool{}
	for _, e := range entries {
		if !seen[e.step] {
			rest[e.step] = true
		}
	}
	return chain, rest, true
}

// resolveComboFirst resolves combo c among all, following comboStructure.ts
// resolveNestedComboTargets (322-356) and resolveComboTargets (1054-1068).
func resolveComboFirst(c Combo, all []Combo, hidden hiddenLookup, listed func(string) bool, release string) comboFirst {
	strategy, declared := declaredStrategy(str(c.raw, "strategy"))
	if !declared {
		return comboFirst{outcome: comboUndetermined, reason: "strategy " + strategy + " picks its order at request time"}
	}
	names := map[string]bool{}
	byName := map[string]Combo{}
	for _, o := range all {
		if o.Name != "" {
			names[o.Name] = true
			byName[o.Name] = o
		}
	}
	// clampComboDepth (comboPredicates.ts:212): config.maxComboDepth floored,
	// 3 when missing or below 1, at most 10.
	maxDepth := maxComboDepth
	if cfg, _ := c.raw["config"].(map[string]any); cfg != nil {
		if f, ok := cfg["maxComboDepth"].(float64); ok && f >= 1 {
			maxDepth = min(int(f), 10)
		}
	}
	var undetermined string
	sawChat := false
	var walk func(c Combo, visited map[string]bool, depth int) (*comboStep, bool)
	walk = func(c Combo, visited map[string]bool, depth int) (*comboStep, bool) {
		// resolveNestedComboTargets (322-356): past the depth cap a combo
		// gives its own model steps; otherwise a combo already on the path
		// gives nothing.
		if visited[c.Name] && depth <= maxDepth {
			return nil, false
		}
		visited[c.Name] = true
		config, _ := c.raw["config"].(map[string]any)
		var steps []comboStep
		for i, entry := range anyList(c.raw["models"]) {
			if s := normalizeStep(entry, c.Name, i, names); s != nil {
				steps = append(steps, *s)
			}
		}
		if depth > maxDepth {
			// Past the depth cap only the combo's own model steps count, in
			// array order (resolveNestedComboTargets directTargets).
			var direct []comboStep
			for _, s := range steps {
				if s.kind == "model" {
					direct = append(direct, s)
				}
			}
			steps = direct
		} else {
			var unknown bool
			if steps, unknown = orderByTiers(steps, config); unknown {
				undetermined = "its default tier names no step, and the other tiers follow the stored key order"
				return nil, true
			}
		}
		for _, s := range steps {
			if s.scheduled {
				undetermined = "step " + s.id + " has a schedule, so whether it is active depends on the request time"
				return nil, true
			}
			switch s.kind {
			case "provider-wildcard":
				undetermined = "step " + s.id + " is a provider wildcard, expanded at request time"
				return nil, true
			case "combo-ref":
				// expandRuntimeStep (297-320): a missing or already visited
				// combo contributes nothing.
				nested, ok := byName[s.comboName]
				if !ok || visited[s.comboName] {
					continue
				}
				next := map[string]bool{}
				for k := range visited {
					next[k] = true
				}
				if first, stop := walk(nested, next, depth+1); first != nil || stop {
					return first, stop
				}
				continue
			}
			if stepChatEligibility(s, listed, release) == eligibleUnknown {
				undetermined = "the gateway does not list " + s.model + " as a chat model, and OmniRoute may skip it as media-only (dot carries no media model lists)"
				return nil, true
			}
			sawChat = true
			if hidden == nil {
				undetermined = "the hidden-model list could not be read"
				return nil, true
			}
			isHidden, unknown := hidden(s.provider, s.model)
			if unknown {
				undetermined = "OmniRoute may hide " + s.model + " through a model alias compiled into the release, which dot does not carry"
				return nil, true
			}
			if isHidden {
				continue
			}
			return &s, false
		}
		return nil, false
	}
	first, _ := walk(c, map[string]bool{}, 0)
	switch {
	case undetermined != "":
		return comboFirst{outcome: comboUndetermined, reason: undetermined}
	case first != nil:
		return comboFirst{outcome: comboResolved, step: *first}
	case sawChat:
		return comboFirst{outcome: comboInvalid, reason: "every chat step is hidden, so OmniRoute has no target for chat"}
	}
	return comboFirst{outcome: comboInvalid, reason: "no step serves chat, so OmniRoute rejects the combo for chat"}
}

// maxComboDepth is MAX_COMBO_DEPTH in 3.8.55 (comboPredicates.ts:170).
const maxComboDepth = 3

// orderByTiers follows orderRuntimeStepsByCompositeTiers (262-287): the
// default chain's steps, then the other tiered steps, then untiered steps in
// array order. unknown is set when the first step falls among the other
// tiered steps and more than one of them exists, since their order is the
// stored key order.
func orderByTiers(steps []comboStep, config map[string]any) (out []comboStep, unknown bool) {
	chain, rest, ok := tierOrder(config)
	if !ok {
		return steps, false
	}
	byID := map[string]int{}
	for i, s := range steps {
		if _, dup := byID[s.id]; !dup {
			byID[s.id] = i
		}
	}
	used := map[string]bool{}
	for _, id := range chain {
		if i, found := byID[id]; found && !used[id] {
			out, used[id] = append(out, steps[i]), true
		}
	}
	var middle []comboStep
	for _, s := range steps {
		if rest[s.id] && !used[s.id] {
			middle, used[s.id] = append(middle, s), true
		}
	}
	if len(out) == 0 && len(middle) > 1 {
		unknown = true
	}
	out = append(out, middle...)
	for _, s := range steps {
		if !used[s.id] {
			out, used[s.id] = append(out, s), true
		}
	}
	return out, unknown
}

// comboClaim is the request every combo verdict is about (spec #699).
const comboClaim = "Combo verdicts are for a fresh text chat request with no session, no tags and no cache history, with the provider's circuit breaker closed; runtime reordering is outside them"

// hiddenModels reads the hidden-model list combos honor: GET
// /api/provider-models returns hiddenModelsByProvider, built by
// getHiddenModelsByProvider() (src/lib/db/models.ts) with modality chat,
// the same list comboVisibility.ts isComboModelVisible checks. nil means the
// read failed or the field is absent.
func (m *Manager) hiddenModels(ctx context.Context, t Target, nodes []Node, release string) hiddenLookup {
	v, err := m.api(ctx, t, http.MethodGet, "/api/provider-models", nil)
	if err != nil {
		return nil
	}
	obj, _ := v.(map[string]any)
	raw, ok := obj["hiddenModelsByProvider"].(map[string]any)
	if !ok {
		return nil
	}
	// createHiddenModelLookup (src/lib/hiddenModelLookup.ts) maps a node
	// prefix to its node id on both sides before comparing.
	byPrefix := map[string]string{}
	for _, n := range nodes {
		if n.Prefix != "" {
			byPrefix[n.Prefix] = n.ID
		}
	}
	// resolve keeps a registered provider id, and a custom node id, as given
	// and turns a provider alias into its id (hiddenModelLookup.ts resolve:
	// identity in PROVIDER_ID_TO_ALIAS ? identity : resolveProviderAlias).
	// A node id is no alias key, so resolveProviderAlias returns it unchanged.
	identity := func(p string) string {
		if id := byPrefix[p]; id != "" {
			p = id
		}
		if builtinProviderIDs[p] {
			return p
		}
		if id := providerAliasIDs[p]; id != "" {
			return id
		}
		return p
	}
	hidden := map[string]map[string]bool{}
	for provider, list := range raw {
		key := identity(provider)
		for _, item := range anyList(list) {
			if id, _ := item.(string); id != "" {
				if hidden[key] == nil {
					hidden[key] = map[string]bool{}
				}
				hidden[key][id] = true
			}
		}
	}
	builtinHidden := false
	for provider, models := range hidden {
		builtinHidden = builtinHidden || builtinProviderIDs[provider] && len(models) > 0
	}
	return func(provider, model string) (bool, bool) {
		// isComboModelVisible compares the model without its provider
		// prefix (parseModel), under the step's provider.
		if p, rest, ok := strings.Cut(model, "/"); ok && (p == provider || identity(p) == identity(provider)) {
			model = rest
		}
		id := identity(provider)
		if hidden[id][model] {
			return true, false
		}
		// resolveCanonicalProviderModel also maps provider-scoped model
		// aliases (PROVIDER_MODEL_ALIASES) on both sides, which dot does not
		// carry. Without an equal entry, a provider with such aliases and
		// hidden models cannot be judged, and on another release no built-in
		// provider can once any of them has hidden models.
		if release != providerAliasRelease {
			return false, builtinProviderIDs[id] && builtinHidden
		}
		return false, modelAliasProviders[id] && len(hidden[id]) > 0
	}
}

// judgeCombos adds one finding per combo: its first target and the state of
// that target's connections, or why it is undetermined or invalid.
func (m *Manager) judgeCombos(ctx context.Context, t Target, routes Routes, conns []connection, fresh map[string]string, add func(check, subject, detail string, fails bool)) {
	add("combo", "", comboClaim, false)
	hidden := m.hiddenModels(ctx, t, routes.Nodes, t.Entry.Version)
	served := map[string]bool{}
	for _, id := range routes.Models {
		served[id] = true
	}
	listed := func(model string) bool { return served[model] }
	byPrefix := map[string]string{}
	for _, n := range routes.Nodes {
		if n.Prefix != "" {
			byPrefix[n.Prefix] = n.ID
		}
	}
	for _, c := range routes.Combos {
		r := resolveComboFirst(c, routes.Combos, hidden, listed, t.Entry.Version)
		switch r.outcome {
		case comboUndetermined:
			add("combo", c.label(), "first target undetermined: "+r.reason, false)
			continue
		case comboInvalid:
			add("combo", c.label(), "invalid for chat: "+r.reason+". Fix its steps in OmniRoute", true)
			continue
		}
		provider := r.step.provider
		if id := byPrefix[provider]; id != "" {
			provider = id
		}
		if full := routes.aliases[r.step.model]; full != "" && routes.providers[full] != "" {
			provider = routes.providers[full]
		} else if p := routes.providers[r.step.model]; p != "" {
			provider = p
		}
		var bad, judged []string
		for _, conn := range conns {
			if conn.Provider != provider || len(r.step.pins) > 0 && !slices.Contains(r.step.pins, conn.ID) {
				continue
			}
			judged = append(judged, conn.ID)
			// --test results replace stored status; stored status is evidence
			// of failure only, never of a pass.
			if f, tested := fresh[conn.ID]; tested && conn.Active && !conn.Malformed {
				if f == "failed" {
					bad = append(bad, conn.ID+" failed its fresh test")
				}
				continue
			}
			switch {
			case conn.Malformed:
				bad = append(bad, conn.ID+" has no boolean isActive")
			case !conn.Active:
				bad = append(bad, conn.ID+" is inactive")
			case failingStatus(conn.Test):
				bad = append(bad, conn.ID+" has stored status "+conn.Test)
			}
		}
		first := "first target " + r.step.model + " (step " + r.step.id + ")"
		switch {
		case len(judged) == 0:
			add("combo", c.label(), first+" has no connection in the gateway inventory. Add a connection for "+provider+" in OmniRoute or change the combo", true)
		case len(bad) > 0:
			add("combo", c.label(), first+": connection "+strings.Join(bad, ", connection ")+". Fix the connection, then run dot ai gateway doctor --test with the same --gateway, --config and --home as this command", true)
		default:
			add("combo", c.label(), first+": no failing or inactive connection", false)
		}
	}
}

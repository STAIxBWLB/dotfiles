package aigateway

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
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
//   - endpointCapabilities.ts resolves a provider alias to its id before it
//     checks the catalogs, so membership is tested on the canonical id.
func stepChatEligibility(s comboStep, listed func(model string) bool, release string, canon func(string) string) chatEligibility {
	if listed(s.model) {
		return eligibleChat
	}
	if release != mediaCatalogRelease || s.provider == "" || mediaCatalogProviders[s.provider] || mediaCatalogProviders[canon(s.provider)] {
		return eligibleUnknown
	}
	return eligibleChat
}

// comboEnv is what combo resolution reads besides the combo rows.
type comboEnv struct {
	hidden  hiddenLookup
	listed  func(model string) bool
	release string
	canon   func(provider string) string
	// defaults is settings.comboDefaults; defaultsRead is false when
	// GET /api/settings failed.
	defaults     map[string]any
	defaultsRead bool
	// contested are node prefixes dot cannot map to one node.
	contested map[string]bool
}

// prefixOwners maps each node prefix to its node. hiddenModelLookup.ts and
// the runtime skip a prefix that is a built-in provider id or alias (it routes
// to the built-in provider), and when several nodes share a prefix the
// runtime picks the first openai-compatible node, else the first
// anthropic-compatible one (providerNodePrefixes.ts
// selectCompatibleNodeForPrefix). dot does not read node types, so a shared
// prefix is contested rather than guessed.
func prefixOwners(nodes []Node) (byPrefix map[string]string, contested map[string]bool) {
	byPrefix, contested = map[string]string{}, map[string]bool{}
	for _, n := range nodes {
		p := n.Prefix
		if p == "" || builtinProviderIDs[p] || providerAliasIDs[p] != "" {
			continue
		}
		if owner, taken := byPrefix[p]; taken && owner != n.ID {
			contested[p] = true
		}
		byPrefix[p] = n.ID
	}
	for p := range contested {
		delete(byPrefix, p)
	}
	return byPrefix, contested
}

// setting returns a combo config key after the cascade, and whether it is
// known: a value set on the combo wins, then the global default.
func (e comboEnv) setting(config map[string]any, key string) (any, bool) {
	if v, ok := config[key]; ok && v != nil {
		return v, true
	}
	if !e.defaultsRead {
		return nil, false
	}
	if v, ok := e.defaults[key]; ok && v != nil {
		return v, true
	}
	return nil, true
}

// canonicalProvider follows hiddenModelLookup.ts resolve: a node prefix
// becomes its node id; a registered provider id, or a custom node id, stays as
// given; a provider alias becomes its id (resolveProviderAlias). A node id is
// no alias key, so it passes through unchanged.
func canonicalProvider(p string, byPrefix map[string]string) string {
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
	// readScheduleMeta: an absent schedule is none; any other value must
	// pass comboTargetScheduleSchema or the step is dropped.
	sched, hasSchedule := row["schedule"]
	if hasSchedule && scheduleShape(sched) == scheduleInvalid {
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
			seed := step.provider + "/" + firstNonEmpty(trimmed(row, "modelPattern"), "*")
			if pin := trimmed(row, "connectionId"); pin != "" {
				seed += ":" + pin
			}
			step.id = stepID("provider-wildcard", comboName, index, seed)
		}
		return step
	}
	raw := trimmed(row, "model")
	if raw == "" {
		return nil
	}
	// A null connectionId is no pin; a blank one is none either.
	pin := trimmed(row, "connectionId")
	// parseProviderWildcardPattern applies to an object's model too
	// (steps.ts:402), before the combo-reference check.
	if p, pattern, ok := strings.Cut(raw, "/"); ok && strings.TrimSpace(p) != "" && strings.Contains(pattern, "*") {
		step.kind, step.provider = "provider-wildcard", strings.TrimSpace(p)
		if step.id == "" {
			seed := step.provider + "/" + strings.TrimSpace(pattern)
			if pin != "" {
				seed += ":" + pin
			}
			step.id = stepID("provider-wildcard", comboName, index, seed)
		}
		return step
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
		// buildStepId seeds a pinned step with model:connectionId (steps.ts:459).
		seed := step.model
		if pin != "" {
			seed += ":" + pin
		}
		step.id = stepID("model", comboName, index, seed)
	}
	// implicitPinAllowlist: a non-empty allowlist wins, else the pin.
	for _, id := range anyList(row["allowedConnectionIds"]) {
		if s, _ := id.(string); strings.TrimSpace(s) != "" {
			step.pins = append(step.pins, strings.TrimSpace(s))
		}
	}
	if len(step.pins) == 0 && pin != "" {
		step.pins = []string{pin}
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
// tier names, defaultTier, stepId and fallbackTier are trimmed; tiers are
// read in Object.entries order (keys, from the stored JSON) into a Map keyed
// by the trimmed name, so a name keeps its first position and its last
// value. The default tier's fallbackTier chain comes first, then the other
// tiers' steps in that order. An empty result means array order
// (hasCompositeTierRuntimeOrder). ordered is false when the key order is not
// known.
func tierOrder(config map[string]any, keys []string) (order []string, ordered bool) {
	ct, _ := config["compositeTiers"].(map[string]any)
	if ct == nil {
		return nil, true
	}
	def, _ := ct["defaultTier"].(string)
	def = strings.TrimSpace(def)
	tiers, _ := ct["tiers"].(map[string]any)
	if def == "" || tiers == nil {
		return nil, true
	}
	ordered = keys != nil
	if !ordered {
		for k := range tiers {
			keys = append(keys, k)
		}
		slices.Sort(keys)
	}
	type tier struct{ step, fallback string }
	entries := map[string]tier{}
	var names []string
	for _, name := range keys {
		raw, _ := tiers[name].(map[string]any)
		n, step := strings.TrimSpace(name), trimmed(raw, "stepId")
		if raw == nil || n == "" || step == "" {
			continue
		}
		if _, dup := entries[n]; !dup {
			names = append(names, n)
		}
		entries[n] = tier{step, trimmed(raw, "fallbackTier")}
	}
	seen, visited := map[string]bool{}, map[string]bool{}
	for cur := def; cur != ""; {
		e, found := entries[cur]
		if !found || visited[cur] {
			break
		}
		visited[cur] = true
		if !seen[e.step] {
			order, seen[e.step] = append(order, e.step), true
		}
		cur = e.fallback
	}
	chained := len(order)
	rest := 0
	for _, n := range names {
		if e := entries[n]; !seen[e.step] {
			order, seen[e.step] = append(order, e.step), true
			rest++
		}
	}
	// Without the key order only a chain that names a step, or a single
	// remaining tier, fixes the first step.
	return order, ordered || chained > 0 || rest <= 1
}

// resolveComboFirst resolves combo c among all, following comboStructure.ts
// resolveNestedComboTargets (322-356) and resolveComboTargets (1054-1068).
//
// env.release is the release the gateway was verified to serve, "" when
// unknown; the release-specific rules then take their conservative branch.
func resolveComboFirst(c Combo, all []Combo, env comboEnv) comboFirst {
	hidden, listed, release, canon := env.hidden, env.listed, env.release, env.canon
	// The hidden-model list decides which steps exist at all (#699): without
	// it every combo is undetermined, before anything else is judged.
	if hidden == nil {
		return comboFirst{outcome: comboUndetermined, reason: "the hidden-model list could not be read"}
	}
	strategy, declared := declaredStrategy(str(c.raw, "strategy"))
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
	// The value cascades from the combo's config over settings.comboDefaults
	// over the default (comboConfig.ts resolveComboConfig, null and undefined
	// dropped), as does nestedComboMode.
	cfg, _ := c.raw["config"].(map[string]any)
	depthRaw, depthKnown := env.setting(cfg, "maxComboDepth")
	maxDepth := clampComboDepth(depthRaw)
	modeRaw, modeKnown := env.setting(cfg, "nestedComboMode")
	// Execute mode applies only to strategies whose runtime units keep the
	// declared order (strategyRegistry.ts runtimeUnitOrder); of the declared
	// strategies that is priority, while context-relay flattens.
	// tryRuntimeUnitDispatch (dispatchPrelude.ts:1208) forces execute mode
	// for jev and validates the graph (resolveComboRuntimeUnits ->
	// validateComboDAG) before it checks whether the strategy supports
	// runtime units, so a rejected graph fails the request for any strategy.
	executeMode := strategy == "jev" || modeKnown && modeRaw == "execute"
	if executeMode || !modeKnown {
		validated := maxComboWalk
		dag := validateComboDAG(c.Name, byName, names, map[string]bool{}, 0, maxDepth, &validated, false)
		switch {
		case dag.spent:
			return comboFirst{outcome: comboUndetermined, reason: "its nested combos fan out past what doctor walks"}
		case dag.reason == "":
		case !executeMode:
			return comboFirst{outcome: comboUndetermined, reason: "the global combo defaults could not be read, and in execute mode OmniRoute rejects this combo: " + dag.reason}
		case dag.scheduled:
			return comboFirst{outcome: comboUndetermined, reason: "whether OmniRoute rejects this combo depends on a step schedule: " + dag.reason}
		case dag.depth && !depthKnown:
			return comboFirst{outcome: comboUndetermined, reason: "the global combo defaults could not be read, and they set the depth limit this combo's nesting depends on"}
		default:
			return comboFirst{outcome: comboInvalid, reason: dag.reason}
		}
		// A graph that passes at the default depth may still exceed an unread
		// global limit.
		if executeMode && !depthKnown && dag.refs {
			return comboFirst{outcome: comboUndetermined, reason: "the global combo defaults could not be read, and they set the depth limit this combo's nesting depends on"}
		}
	}
	// Runtime units then keep the declared order only for priority; other
	// strategies, context-relay included, flatten.
	execute := executeMode && strategy == "priority"
	// budget bounds the walk: repeated references can multiply paths, and
	// past it the order is reported as undetermined.
	budget := maxComboWalk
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
			if steps, unknown = orderByTiers(steps, config, c.tierKeys); unknown {
				undetermined = "its tier order follows the stored key order, which dot could not read"
				return nil, true
			}
		}
		for _, s := range steps {
			// resolveComboTargets filters hidden targets before schedules and
			// endpoint eligibility, so a step that is certainly hidden is
			// skipped first.
			if s.kind == "model" && env.contested[s.provider] {
				undetermined = "prefix " + s.provider + " is shared by several nodes, and OmniRoute picks one by node type, which dot does not read"
				return nil, true
			}
			if s.kind == "model" {
				if isHidden, unknown := hidden(s.provider, s.model); isHidden && !unknown {
					sawChat = true
					continue
				}
			}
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
				// In execute mode dispatchPrelude.ts tryRuntimeUnitDispatch
				// runs a nested combo as its own unit with its own strategy,
				// after validateComboDAG.
				if budget--; budget < 0 {
					undetermined = "its nested combos fan out past what doctor walks"
					return nil, true
				}
				if !modeKnown || !depthKnown {
					undetermined = "the global combo defaults could not be read, and they set how nested combo " + s.comboName + " runs"
					return nil, true
				}
				if execute {
					undetermined = "nested combo " + s.comboName + " runs as its own unit with its own strategy (nestedComboMode execute)"
					return nil, true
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
			if stepChatEligibility(s, listed, release, canon) == eligibleUnknown {
				undetermined = "the gateway does not list " + s.model + " as a chat model, and OmniRoute may skip it as media-only (dot carries no media model lists)"
				return nil, true
			}
			sawChat = true
			if _, unknown := hidden(s.provider, s.model); unknown {
				undetermined = "OmniRoute may hide " + s.model + " through a model alias compiled into the release, which dot does not carry"
				return nil, true
			}
			return &s, false
		}
		return nil, false
	}
	first, _ := walk(c, map[string]bool{}, 0)
	// Hidden targets are filtered before any strategy orders them
	// (resolveComboTargets), and combo.ts rejects an empty set, so an empty
	// set is invalid whatever the strategy. Otherwise a strategy that picks
	// at request time leaves the first target undetermined.
	if !declared && (undetermined != "" || first != nil) {
		return comboFirst{outcome: comboUndetermined, reason: "strategy " + strategy + " picks its order at request time"}
	}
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

// dagBudgetSpent is validateComboDAG's result when its visit budget ran out.
const dagBudgetSpent = "budget spent"

// scheduleShape classifies a stored step schedule against targetSchedule.ts
// comboTargetScheduleSchema: a strict object with a timezone (trimmed, 1 to
// 80 characters, known to Intl), an optional mode "allow_only" and 1 to
// MAX_COMBO_SCHEDULE_WINDOWS (32) windows. Each window is strict: days are 1
// to 7 of Sun..Sat, start is HH:mm, end is HH:mm or 24:00, and they differ.
// Go's zone database stands in for Intl.
type scheduleCheck int

const (
	scheduleValid scheduleCheck = iota
	scheduleInvalid
)

var clockTime = regexp.MustCompile(`^(?:[01][0-9]|2[0-3]):[0-5][0-9]$`)

func scheduleShape(v any) scheduleCheck {
	obj, ok := v.(map[string]any)
	if !ok {
		return scheduleInvalid
	}
	for k := range obj {
		if k != "timezone" && k != "mode" && k != "windows" {
			return scheduleInvalid
		}
	}
	if mode, has := obj["mode"]; has && mode != "allow_only" {
		return scheduleInvalid
	}
	windows, ok := obj["windows"].([]any)
	if !ok || len(windows) < 1 || len(windows) > 32 {
		return scheduleInvalid
	}
	days := map[string]bool{"Sun": true, "Mon": true, "Tue": true, "Wed": true, "Thu": true, "Fri": true, "Sat": true}
	for _, w := range windows {
		win, ok := w.(map[string]any)
		if !ok {
			return scheduleInvalid
		}
		for k := range win {
			if k != "days" && k != "start" && k != "end" {
				return scheduleInvalid
			}
		}
		list, ok := win["days"].([]any)
		if !ok || len(list) < 1 || len(list) > 7 {
			return scheduleInvalid
		}
		for _, d := range list {
			if name, _ := d.(string); !days[name] {
				return scheduleInvalid
			}
		}
		start, _ := win["start"].(string)
		end, okEnd := win["end"].(string)
		if !clockTime.MatchString(start) || !okEnd || end != "24:00" && !clockTime.MatchString(end) || start == end {
			return scheduleInvalid
		}
	}
	tzRaw, ok := obj["timezone"].(string)
	tz := strings.TrimSpace(tzRaw)
	if !ok || tz == "" || len([]rune(tz)) > 80 {
		return scheduleInvalid
	}
	// isValidTimeZone asks Intl; Go's zone database stands in for it.
	if _, err := time.LoadLocation(tz); err != nil {
		return scheduleInvalid
	}
	return scheduleValid
}

// maxComboWalk bounds how many nested combo references one resolution visits.
const maxComboWalk = 2000

// dagCheck is validateComboDAG's result.
type dagCheck struct {
	reason    string // why OmniRoute rejects the graph, "" when it does not
	depth     bool   // the rejection is the depth limit
	scheduled bool   // the rejected path runs through a scheduled step
	refs      bool   // the graph has a nested reference
	spent     bool   // the visit budget ran out
}

// validateComboDAG follows comboStructure.ts validateComboDAG over the graph
// combo.ts has already projected for chat (projectComboChatOptions), so a
// step normalizeComboStep drops, such as one with an invalid schedule, is
// not followed. A depth past maxDepth or a combo already on the path is
// rejected. A path through a scheduled step depends on the request time.
func validateComboDAG(name string, byName map[string]Combo, names, visited map[string]bool, depth, maxDepth int, budget *int, scheduled bool) dagCheck {
	if *budget--; *budget < 0 {
		return dagCheck{spent: true}
	}
	if depth > maxDepth {
		return dagCheck{reason: fmt.Sprintf("nested combos exceed maxComboDepth %d at %s, so OmniRoute rejects the request in execute mode", maxDepth, name), depth: true, scheduled: scheduled}
	}
	if visited[name] {
		return dagCheck{reason: "nested combo " + name + " refers back to itself, so OmniRoute rejects the request in execute mode", scheduled: scheduled}
	}
	visited[name] = true
	c, ok := byName[name]
	if !ok {
		return dagCheck{}
	}
	refs := false
	for i, entry := range anyList(c.raw["models"]) {
		step := normalizeStep(entry, name, i, names)
		if step == nil || step.kind != "combo-ref" {
			continue
		}
		if _, nested := byName[step.comboName]; !nested {
			continue
		}
		refs = true
		next := map[string]bool{}
		for k := range visited {
			next[k] = true
		}
		if r := validateComboDAG(step.comboName, byName, names, next, depth+1, maxDepth, budget, scheduled || step.scheduled); r.reason != "" || r.spent {
			r.refs = true
			return r
		}
	}
	return dagCheck{refs: refs}
}

// clampComboDepth follows comboPredicates.ts clampComboDepth:
// Math.floor(Number(value)), the default when not finite or below 1, at most
// 10. Number() reads a numeric string and a boolean as JavaScript does.
func clampComboDepth(v any) int {
	n := math.NaN()
	switch x := v.(type) {
	case float64:
		n = x
	case bool:
		n = 0
		if x {
			n = 1
		}
	case string:
		t := strings.TrimSpace(x)
		if t == "" {
			n = 0
		} else if f, err := strconv.ParseFloat(t, 64); err == nil {
			n = f
		}
	case nil:
		n = 0
	}
	n = math.Floor(n)
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 1 {
		return maxComboDepth
	}
	return int(math.Min(n, 10))
}

// orderByTiers follows orderRuntimeStepsByCompositeTiers (262-287): steps
// in tier order, then untiered steps in array order. Steps are found by id
// through a Map, so the last step with an id stands for it. unknown is set
// when the first step depends on a key order dot could not read.
func orderByTiers(steps []comboStep, config map[string]any, keys []string) (out []comboStep, unknown bool) {
	order, ordered := tierOrder(config, keys)
	if !ordered {
		return nil, true
	}
	if len(order) == 0 {
		return steps, false
	}
	byID := map[string]int{}
	for i, s := range steps {
		byID[s.id] = i
	}
	used := map[string]bool{}
	for _, id := range order {
		if i, found := byID[id]; found && !used[id] {
			out, used[id] = append(out, steps[i]), true
		}
	}
	for _, s := range steps {
		if !used[s.id] {
			out, used[s.id] = append(out, s), true
		}
	}
	return out, false
}

// comboClaim is the request every combo verdict is about (spec #699).
const comboClaim = "Combo verdicts are for a fresh text chat request with no session, no tags and no cache history, with the provider's circuit breaker closed; the model availability pre-screen, session continuity, prompt-cache affinity and task-aware ordering are outside them"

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
	byPrefix, _ := prefixOwners(nodes)
	identity := func(p string) string { return canonicalProvider(p, byPrefix) }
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
// The release-specific rules apply only when the gateway reports it serves
// that release (runningVersion); otherwise they take their conservative
// branch. settings is
// GET /api/settings, nil when it failed. catalogErr is set when the node or
// model catalog could not be read, which leaves no prefix or model to match.
func (m *Manager) judgeCombos(ctx context.Context, t Target, routes Routes, conns []connection, fresh map[string]string, settings map[string]any, catalogErr error, add func(check, subject, detail string, fails bool)) {
	add("combo", "", comboClaim, false)
	if catalogErr != nil {
		for _, c := range routes.Combos {
			add("combo", c.label(), "first target undetermined: the gateway's node and model catalog could not be read (see the routes finding)", false)
		}
		return
	}
	// The release the server reports, not the configured pin: a remote or
	// mismatched installation may run another one.
	release, _ := m.runningVersion(ctx, t)
	hidden := m.hiddenModels(ctx, t, routes.Nodes, release)
	served := map[string]bool{}
	for _, id := range routes.Models {
		served[id] = true
	}
	byPrefix, contested := prefixOwners(routes.Nodes)
	defaults, _ := settings["comboDefaults"].(map[string]any)
	env := comboEnv{
		hidden:       hidden,
		listed:       func(model string) bool { return served[model] },
		release:      release,
		canon:        func(p string) string { return canonicalProvider(p, byPrefix) },
		defaults:     defaults,
		defaultsRead: settings != nil,
		contested:    contested,
	}
	for _, c := range routes.Combos {
		r := resolveComboFirst(c, routes.Combos, env)
		switch r.outcome {
		case comboUndetermined:
			add("combo", c.label(), "first target undetermined: "+r.reason, false)
			continue
		case comboInvalid:
			add("combo", c.label(), "invalid for chat: "+r.reason+". Fix its steps in OmniRoute", true)
			continue
		}
		// The connection inventory names canonical provider ids, so the step's
		// prefix or alias is resolved first; the catalog's own owner wins.
		provider := env.canon(r.step.provider)
		// The catalog lists a model under the provider's alias
		// (providerRegistry.ts generateModels), so its owner is resolved too.
		if full := routes.aliases[r.step.model]; full != "" && routes.providers[full] != "" {
			provider = env.canon(routes.providers[full])
		} else if p := routes.providers[r.step.model]; p != "" {
			provider = env.canon(p)
		}
		var bad, unsettled, judged []string
		for _, conn := range conns {
			if conn.Provider != provider || len(r.step.pins) > 0 && !slices.Contains(r.step.pins, conn.ID) {
				continue
			}
			judged = append(judged, conn.ID)
			// --test results replace stored status; stored status is evidence
			// of failure only, never of a pass. A test that was refused, was
			// unavailable or errored settles nothing, so stored status still
			// counts for it.
			if f, tested := fresh[conn.ID]; tested && conn.Active && !conn.Malformed {
				switch f {
				case "failed":
					bad = append(bad, conn.ID+" failed its fresh test")
					continue
				case "ok":
					continue
				}
				unsettled = append(unsettled, conn.ID)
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
		case len(unsettled) > 0:
			add("combo", c.label(), first+": the fresh test of connection "+strings.Join(unsettled, ", ")+" did not establish its health (see the tests finding)", false)
		default:
			add("combo", c.label(), first+": no failing or inactive connection", false)
		}
	}
}

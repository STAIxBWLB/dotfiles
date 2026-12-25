package aigateway

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// This file judges, from the combo rows alone, which target OmniRoute 3.8.55
// tries first for a fresh text chat request with no session, no tags and no
// cache history, while the provider's circuit breaker is closed, taking the
// combo as one OmniRoute accepts (spec #699). Only a plain priority combo is
// judged: stored strategy priority, no settings key outside neutralSettings,
// except for a complete tier chain or one level of flattening on listed rows.
// Every leaf must be a plain provider/model step with no schedule.
// Partial tier chains, deeper nesting, execute mode and
// schedules are not ported (#723). Each rule cites the 3.8.55 npm package
// source (open-sse/ and src/ ship as TypeScript).

// comboFirstOutcome is how far doctor could resolve a combo.
type comboFirstOutcome int

const (
	// comboResolved: first is the target OmniRoute tries first.
	comboResolved comboFirstOutcome = iota
	// comboUndetermined: doctor does not judge this combo.
	comboUndetermined
	comboRejected
)

// comboStep is one plain model step (src/lib/combos/steps.ts
// normalizeComboStep for a model step).
type comboStep struct {
	pins     []string
	id       string
	model    string // provider/model
	provider string
	// explicit is the provider the step names in its own field, "" when it
	// takes the provider from the model prefix.
	explicit string
}

// comboFirst is the resolution of one combo.
type comboFirst struct {
	outcome comboFirstOutcome
	step    comboStep
	// provider is the one id every source reads the first step's provider as.
	provider string
	reason   string
}

// comboEnv is what combo resolution reads besides the combo rows.
type comboEnv struct {
	conns []connection
	// hidden is the hidden-model list by provider key as stored, nil when it
	// could not be read; hiddenReason then says why.
	hidden       map[string]int
	hiddenReason string
	listed       func(model string) bool
	release      string
	nodes        []Node
	// stripPrefix is settings.stripModelPrefix; stripKnown is false when
	// GET /api/settings failed.
	stripPrefix, stripKnown bool
	// comboDefaultsReason is the settingsReason for settings.comboDefaults,
	// computed once per run so a repeated reason shows the same cut key.
	comboDefaultsReason string
	expansion           bool
	// catalogProviders are every provider the gateway's model list names
	// for an exact model string, none when it lists none.
	catalogProviders func(model string) []string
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

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// Only the pinned release's listed rows have known restriction semantics.
func stepPins(row map[string]any, listed bool) ([]string, string) {
	var pins []string
	if v := row["connectionId"]; v != nil {
		id, ok := v.(string)
		if !listed || !ok || strings.TrimSpace(id) == "" {
			return nil, "a step with connectionId"
		}
		pins = []string{id}
	}
	if v := row["allowedConnectionIds"]; v != nil {
		ids, ok := v.([]any)
		if !listed || !ok || len(ids) > 0 && len(pins) > 0 {
			return nil, "a step with allowedConnectionIds"
		}
		for _, item := range ids {
			id, ok := item.(string)
			if !ok || strings.TrimSpace(id) == "" {
				return nil, "a step with invalid allowedConnectionIds"
			}
			pins = append(pins, id)
		}
	}
	return pins, ""
}

// plainStep reads one models entry as a plain model step, or says what it
// is instead. Presence decides, never validity: a schedule key of any value,
// a combo reference, a provider wildcard or an unknown shape is not plain.
// Shapes follow steps.ts normalizeComboStep: a string is a combo reference
// when it names a combo (shouldTreatAsComboRef) and a wildcard when its model
// part has a * (parseProviderWildcardPattern); an object's kind, model,
// providerId or provider, id, connectionId and allowedConnectionIds are read.
func plainStep(entry any, comboName string, index int, comboNames map[string]bool, listed bool) (*comboStep, string) {
	if listed {
		row, _ := entry.(map[string]any)
		if trimmed(row, "id") == "" || trimmed(row, "kind") == "" {
			return nil, "a listed step without a kind or ID"
		}
	}
	var raw, provider, id string
	var pins []string
	switch v := entry.(type) {
	case string:
		raw = strings.TrimSpace(v)
	case map[string]any:
		if _, has := v["schedule"]; has {
			return nil, "a step with a schedule"
		}
		switch v["kind"] {
		case nil, "model":
		case "combo-ref":
			return nil, "a nested combo step"
		case "provider-wildcard":
			return nil, "a provider wildcard step"
		default:
			return nil, "a step doctor does not recognize"
		}
		var why string
		pins, why = stepPins(v, listed)
		if why != "" {
			return nil, why
		}
		raw = trimmed(v, "model")
		// Doctor picks no precedence between two provider fields.
		if a, b := trimmed(v, "providerId"), trimmed(v, "provider"); a != "" && b != "" && a != b {
			return nil, "a step doctor does not recognize (providerId " + a + " and provider " + b + " differ)"
		}
		provider = firstNonEmpty(trimmed(v, "providerId"), trimmed(v, "provider"))
		id = trimmed(v, "id")
		if listed {
			id = str(v, "id")
		}
	default:
		return nil, "a step doctor does not recognize"
	}
	if raw == "" {
		return nil, "a step doctor does not recognize"
	}
	// steps.ts looks for a combo of that name only when an object entry has
	// neither the kind model nor a provider.
	row, _ := entry.(map[string]any)
	if (comboNames[raw] || raw == comboName) && provider == "" && row["kind"] != "model" {
		return nil, "a nested combo step"
	}
	// Any * counts, by presence; doctor ports no wildcard pattern rules.
	if strings.Contains(raw, "*") {
		return nil, "a provider wildcard step"
	}
	provider = firstNonEmpty(provider, providerOf(raw))
	model := fullModel(raw, provider)
	// Both parts around the first slash must be non-empty (spec #699).
	if p, m, ok := strings.Cut(model, "/"); !ok || strings.TrimSpace(p) == "" || strings.TrimSpace(m) == "" {
		return nil, "a step doctor does not recognize (" + model + " lacks a provider or a model part)"
	}
	step := &comboStep{id: id, model: model, provider: provider, pins: pins}
	if m, ok := entry.(map[string]any); ok {
		step.explicit = firstNonEmpty(trimmed(m, "providerId"), trimmed(m, "provider"))
	}
	if step.id == "" {
		// Display only: buildStepId (steps.ts:459) names the step in messages.
		step.id = stepID("model", comboName, index, model)
	}
	return step, ""
}

// neutralSettings are the combo settings that do not choose a priority combo's
// first target in 3.8.55 (names from src/shared/validation/schemas/combo.ts).
// Doctor knows no other key: any other one leaves the combo undetermined.
var neutralSettings = map[string]bool{
	// Retries, waits and budgets, which apply once a target was tried
	// (combo/comboAttemptLoop.ts, combo/executeTargetAttempt.ts, combo.ts,
	// comboConfig.ts resolveComboTargetTimeoutMs, isComboCooldownWaitEligible).
	"maxRetries": true, "retryDelayMs": true, "fallbackDelayMs": true, "targetTimeoutMs": true,
	"comboTimeoutMs": true, "maxGlobalAttempts": true, "maxSetRetries": true, "setRetryDelayMs": true,
	"failoverBeforeRetry": true, "comboCooldownWaitEnabled": true,
	// The depth is at least 1 (combo/comboPredicates.ts clampComboDepth), and a
	// child at depth one is expanded even at that minimum.
	"maxComboDepth": true,
	// Only round-robin and quota-share queue (combo/roundRobinCombo.ts,
	// combo/quotaShareConcurrency.ts).
	"queueTimeoutMs": true, "queueDepth": true, "concurrencyPerModel": true,
	// Metrics, and max_tokens of a chosen target (executeTargetAttempt.ts).
	"trackMetrics": true, "reasoningTokenBufferEnabled": true,
	// Context relay hands over between sessions (executeTargetAttempt.ts).
	"handoffThreshold": true, "handoffModel": true, "handoffProviders": true, "maxMessagesForSummary": true,
	// Other strategies and session stickiness (combo/rrState.ts,
	// combo/targetResolution.ts, combo/sessionStickiness.ts,
	// combo/quotaScoring.ts, combo/dispatchPrelude.ts for fusion).
	"stickyRoundRobinLimit": true, "stickyWeightedLimit": true, "disableSessionStickiness": true,
	"resetAwareSessionWeight": true, "resetAwareWeeklyWeight": true, "resetAwareTieBandPercent": true,
	"resetAwareExhaustionGuardPercent": true, "resetAwareNoQuotaFloor": true,
	"resetAwareQuotaCacheTtlMs": true, "resetAwareQuotaCacheMaxStaleMs": true,
	"judgeModel": true, "fusionTuning": true,
	// Only the dashboard reads it (schemas/combo.ts).
	"modelSort": true,
	// resolveComboConfig drops these (LEGACY_COMBO_RESILIENCE_KEYS).
	"timeoutMs": true, "healthCheckEnabled": true, "healthCheckTimeoutMs": true,
}

// settingsReason says why a combo settings object leaves the first target
// undetermined, "" when it does not. resolveComboConfig (comboConfig.ts) merges
// the release's defaults, comboDefaults and the combo's config, and drops null
// values. It applies providerOverrides only for a provider, and the combo setup
// path passes none (resolveComboSetupConfig). Presence decides, never the
// value, except for the keys below. Some other keys do choose the first
// target: contextRequirements and evalRouting (combo/targetResolution.ts
// applyContinuityFilters), and hedging and predictiveTtftMs once
// zeroLatencyOptimizationsEnabled is true.
func settingsReason(obj any, where string, defaults bool) string {
	if obj == nil {
		return ""
	}
	cfg, ok := obj.(map[string]any)
	if !ok {
		return where + " is not an object"
	}
	for _, key := range slices.Sorted(maps.Keys(cfg)) {
		v := cfg[key]
		if v == nil || neutralSettings[key] {
			continue
		}
		switch key {
		case "strategy":
			// The combo's own strategy is settled before this.
			if defaults {
				continue
			}
		case "zeroLatencyOptimizationsEnabled", "connectionAwareExpansion":
			// The dashboard stores the first as false.
			if v == false {
				continue
			}
		case "nestedComboMode":
			if v == "flatten" {
				continue
			}
		case "compositeTiers":
			if tiers, ok := v.(map[string]any); ok && len(tiers) == 0 {
				continue
			}
		}
		return where + " sets " + shortKey(key) + ", which can change the first target or is unknown to doctor"
	}
	return ""
}

// tierSteps follows comboStructure.ts getCompositeTierStepOrder only when
// the chain exhausts the tiers and steps. Otherwise the release can append
// entries in stored key order, which the decoded map does not preserve.
func tierSteps(raw any, steps []comboStep) ([]comboStep, string) {
	const why = "its config sets compositeTiers without a complete fallback chain over every tier and step"
	cfg, ok := raw.(map[string]any)
	if raw == nil || ok && len(cfg) == 0 {
		return steps, ""
	}
	tiers, ok := cfg["tiers"].(map[string]any)
	if !ok || len(cfg) != 2 || len(tiers) != len(steps) || len(tiers) == 0 {
		return nil, why
	}
	remaining := make(map[string]comboStep, len(steps))
	for _, step := range steps {
		remaining[step.id] = step
	}
	ordered := make([]comboStep, 0, len(steps))
	name := str(cfg, "defaultTier")
	for {
		tier, _ := tiers[name].(map[string]any)
		id := str(tier, "stepId")
		step, found := remaining[id]
		if name == "" || name != strings.TrimSpace(name) || id == "" || id != strings.TrimSpace(id) || !found {
			return nil, why
		}
		// Consuming a step also rejects cycles and shared step IDs.
		delete(remaining, id)
		ordered = append(ordered, step)
		fallback, has := tier["fallbackTier"]
		if len(tier) > 2 || len(tier) == 2 && !has {
			return nil, why
		}
		if fallback == nil {
			break
		}
		name = str(tier, "fallbackTier")
	}
	if len(ordered) != len(steps) {
		return nil, why
	}
	return ordered, ""
}

// shortKey caps a displayed settings key so a very long unknown key cannot
// bloat every repeated reason. The cut stays on a rune boundary.
func shortKey(key string) string {
	const max = 40
	if len(key) <= max {
		return key
	}
	cut := 0
	for _, r := range key {
		if len(string(r)) > max-cut {
			break
		}
		cut += len(string(r))
	}
	return key[:cut] + "..."
}

func comboSettingsReason(c Combo, env comboEnv, tiersChecked bool) string {
	// comboSetup.ts:96 normalizeRoutingStrategy(combo.strategy || "priority"):
	// a missing, null or empty strategy is priority. Only the exact stored
	// string priority is judged; doctor ports no other normalization.
	if raw, has := c.raw["strategy"]; has && raw != nil && raw != "" && raw != "priority" {
		return fmt.Sprintf("its strategy %v is not priority", raw)
	}
	config := c.raw["config"]
	if cfg, ok := config.(map[string]any); tiersChecked && ok && cfg["compositeTiers"] != nil {
		rest := maps.Clone(cfg)
		delete(rest, "compositeTiers")
		config = rest
	}
	if why := settingsReason(config, "its config", false); why != "" {
		return why
	}
	if env.comboDefaultsReason != "" {
		return env.comboDefaultsReason
	}
	// connectionAwareExpansion.ts shouldApplyConnectionAwareExpansion falls
	// back to the top level of the settings.
	if env.expansion {
		return "connectionAwareExpansion is on in the gateway settings"
	}
	return ""
}

// listedChatSteps uses only chat marks. Other endpoints have their own steps.
// Require a unique ID for each step so a mark cannot skip two targets.
func listedChatSteps(steps []comboStep, marks []any) ([]comboStep, string) {
	hidden := make(map[string]bool, len(steps))
	for _, step := range steps {
		if _, duplicate := hidden[step.id]; duplicate {
			return nil, "two listed steps have the same ID"
		}
		hidden[step.id] = false
	}
	for _, mark := range marks {
		row, _ := mark.(map[string]any)
		endpoint := str(row, "endpoint")
		if endpoint == "" {
			return nil, "a hidden member has no endpoint"
		}
		if endpoint != "chat" {
			continue
		}
		id := str(row, "stepId")
		if _, ok := hidden[id]; !ok {
			return nil, "a hidden chat member has no matching step ID"
		}
		hidden[id] = true
	}
	return slices.DeleteFunc(steps, func(step comboStep) bool { return hidden[step.id] }), ""
}

// childSteps follows comboStructure.ts resolveNestedComboTargets for one
// level only. The child owns its step IDs and marks. A second reference
// fails plainStep, so no recursive traversal or cycle recovery is needed.
func childSteps(name string, parent Combo, all []Combo, env comboEnv) ([]comboStep, string) {
	if name == "" {
		return nil, "has no child name. Set comboName on the reference"
	}
	if name == parent.Name {
		return nil, "references itself. Choose a different child"
	}
	var child Combo
	for _, c := range all {
		if c.Name == name {
			if child.raw != nil {
				return nil, "is ambiguous. Give the matching combos distinct names"
			}
			child = c
		}
	}
	if child.raw == nil {
		return nil, "is missing. Check the reference in the parent combo"
	}
	marks, listed := child.raw["hiddenMembers"].([]any)
	if !listed {
		return nil, "lacks hiddenMembers. Check the child listing in the gateway"
	}
	models, ok := child.raw["models"].([]any)
	if !ok {
		return nil, "has no models list. Check the child steps in the dashboard"
	}
	if why := comboSettingsReason(child, env, false); why != "" {
		return nil, "cannot be judged because " + why
	}
	var steps []comboStep
	for i, entry := range models {
		step, what := plainStep(entry, child.Name, i, nil, true)
		if step == nil {
			return nil, "includes " + what
		}
		steps = append(steps, *step)
	}
	visible, why := listedChatSteps(steps, marks)
	if why != "" {
		return nil, "has invalid chat steps: " + why
	}
	return visible, ""
}

// resolveComboFirst uses the pinned release's chat marks when available.
// The model list is still required: an unmarked step can be non-chat.
func resolveComboFirst(c Combo, all []Combo, env comboEnv) comboFirst {
	undetermined := func(reason string) comboFirst {
		return comboFirst{outcome: comboUndetermined, reason: reason}
	}
	marks, listed := c.raw["hiddenMembers"].([]any)
	listed = listed && env.release == providerAliasRelease
	if !listed {
		if reason := comboSettingsReason(c, env, false); reason != "" {
			return undetermined(reason)
		}
	}
	names := map[string]bool{}
	for _, o := range all {
		if o.Name != "" {
			names[o.Name] = true
		}
	}
	// Every entry is checked before any is judged: doctor never skips a
	// shape it does not judge to reach a later step.
	var steps []comboStep
	// Keep the reference ID until parent marks have been checked. Only
	// the first visible step of each child can become the first target.
	type childTarget struct {
		label string
		first comboStep
	}
	children := map[string]childTarget{}
	var emptyChild string
	for i, entry := range anyList(c.raw["models"]) {
		if row, ok := entry.(map[string]any); listed && ok && row["kind"] == "combo-ref" {
			id := str(row, "id")
			name := str(row, "comboName")
			label := fmt.Sprintf("nested combo %q", name)
			if name == "" {
				label = fmt.Sprintf("nested combo reference at step %d", i+1)
			}
			if _, scheduled := row["schedule"]; scheduled || trimmed(row, "id") == "" || row["connectionId"] != nil || row["allowedConnectionIds"] != nil {
				return undetermined(label + " step lacks an ID or has a schedule or connection restriction")
			}
			// With a reference, even a complete tier chain is outside the contract.
			if why := comboSettingsReason(c, env, false); why != "" {
				return undetermined(label + " cannot be flattened in the parent combo: " + why)
			}
			visible, why := childSteps(name, c, all, env)
			if why != "" {
				return undetermined(label + " " + why)
			}
			var first comboStep
			if len(visible) > 0 {
				first = visible[0]
			} else if emptyChild == "" {
				emptyChild = label
			}
			children[id] = childTarget{label, first}
			steps = append(steps, comboStep{id: id})
			continue
		}
		step, what := plainStep(entry, c.Name, i, names, listed)
		if step == nil {
			return undetermined("its steps include " + what)
		}
		steps = append(steps, *step)
	}
	if listed {
		if env.hidden == nil {
			return undetermined(env.hiddenReason)
		}
		if _, ok := c.raw["models"].([]any); !ok {
			return undetermined("its models field is not a list")
		}
		empty := len(steps) == 0
		var reason string
		cfg, _ := c.raw["config"].(map[string]any)
		steps, reason = tierSteps(cfg["compositeTiers"], steps)
		if reason != "" {
			return undetermined(reason)
		}
		for _, mark := range marks {
			row, _ := mark.(map[string]any)
			if child, ref := children[str(row, "stepId")]; ref {
				return undetermined("a hidden member names the reference to " + child.label)
			}
		}
		steps, reason = listedChatSteps(steps, marks)
		if reason != "" {
			return undetermined(reason)
		}
		// Child IDs are local to the child. Apply parent marks before
		// substituting its first step, dropping references with no visible step.
		if len(children) > 0 {
			for i, step := range steps {
				if child, ref := children[step.id]; ref {
					steps[i] = child.first
				}
			}
			steps = slices.DeleteFunc(steps, func(s comboStep) bool { return s.model == "" })
		}
		if len(steps) == 0 {
			routes, _ := c.raw["routes"].(map[string]any)
			for endpoint := range routes {
				if endpoint != "chat" {
					return undetermined("it has no visible chat step but has a route for another endpoint")
				}
			}
			why := "all chat steps are hidden"
			if emptyChild != "" {
				why = emptyChild + " contributes no visible chat step"
			} else if empty {
				why = "it has no chat steps"
			}
			return comboFirst{outcome: comboRejected, reason: "rejected by OmniRoute because " + why + ". Add a visible chat step in the dashboard"}
		}
		if reason := comboSettingsReason(c, env, true); reason != "" {
			return undetermined(reason)
		}
	} else if len(steps) == 0 {
		return undetermined("it has no entry in models")
	}
	first := steps[0]
	provider, why := stepProvider(first, env)
	if why != "" {
		return undetermined(why)
	}
	for _, id := range first.pins {
		if id == "noauth" || strings.HasPrefix(id, "env:") || strings.Contains(id, "|fp|") {
			return undetermined("its first step uses a synthetic connection ID")
		}
		for _, c := range env.conns {
			if c.ID == id && c.Provider != provider {
				return undetermined("a first-step connection belongs to another provider")
			}
		}
	}
	if env.hidden == nil {
		return undetermined(env.hiddenReason)
	}
	if !listed {
		if key, found, fallback := hiddenUnder(first, env); found {
			if key == "" {
				key = "an empty provider key"
			}
			if fallback {
				running := env.release
				if running == "" {
					running = "unknown"
				}
				return undetermined("the gateway runs release " + running + ", not " + providerAliasRelease + ", the release the provider alias map was taken from, and the hidden-model list has entries under " + key + ", so doctor cannot tell whether its first step " + first.model + " is hidden")
			}
			return undetermined("the hidden-model list has entries under " + key + ", a provider its first step " + first.model + " could be, and doctor does not match models against that list")
		}
	}
	if !env.listed(first.model) {
		return undetermined("the gateway does not list " + first.model + ", so doctor cannot tell whether OmniRoute serves it for chat")
	}
	return comboFirst{outcome: comboResolved, step: first, provider: provider}
}

// providerReading reads a provider name without precedence (specs #699 and
// #737). It has one reading when exactly one of these holds: it is the id or prefix of
// exactly one node doctor read; it is a built-in provider id of the pinned
// release; it is a provider alias of that release whose target is a built-in
// id. A node prefix that begins model IDs in the release's catalog has none,
// because parseModel may read the whole string as one model; a node ID does.
// Doctor ports none of the release's node precedence, reserved-prefix or
// grandfathering rules (reservedProviderPrefixes.ts,
// providerPrefixCollision.ts): any overlap is reported, never resolved.
func providerReading(name string, nodes []Node) (string, string) {
	var nodeIDs []string
	byID := false
	for _, n := range nodes {
		byID = byID || n.ID == name
		if (n.ID == name || n.Prefix == name) && !slices.Contains(nodeIDs, n.ID) {
			nodeIDs = append(nodeIDs, n.ID)
		}
	}
	builtin := builtinProviderIDs[name]
	target := providerAliasIDs[name]
	switch {
	case len(nodeIDs) > 1:
		return "", "provider " + name + " is shared by several nodes (" + strings.Join(nodeIDs, ", ") + ")"
	case len(nodeIDs) == 1 && (builtin || target != ""):
		return "", "provider " + name + " names node " + nodeIDs[0] + " and is also a built-in provider id or alias"
	case len(nodeIDs) == 1 && !byID && catalogNamespaces[strings.ToLower(name)]:
		return "", "provider " + name + " is the prefix of node " + nodeIDs[0] + " and also begins model IDs in OmniRoute's own catalog"
	case len(nodeIDs) == 1:
		return nodeIDs[0], ""
	case builtin && target != "" && target != name:
		return "", "provider " + name + " is both a built-in provider id and an alias of " + target
	case builtin:
		return name, ""
	case target != "" && !builtinProviderIDs[target]:
		return "", "provider alias " + name + " points at " + target + ", which is no built-in provider id"
	case target != "":
		return target, ""
	}
	return "", "provider " + name + " is no node doctor read and no built-in provider id or alias"
}

// stepProvider returns the one provider id everything doctor reads names for
// step, or why there is none. The step's provider is the reading of its
// model string's prefix. The step's provider field must be that prefix or
// the id it reads as: the release treats any other value as an explicit
// credential redirect (src/sse/handlers/chat.ts handleSingleModelChat). The
// gateway's model list is a veto only, never a resolver. With
// stripModelPrefix on, the release may resolve the bare model again
// (src/sse/services/model.ts getModelInfo, settings.stripModelPrefix ===
// true, so an absent field is off; GET /api/settings returns the stored
// settings as they are).
func stepProvider(step comboStep, env comboEnv) (string, string) {
	prefix := providerOf(step.model)
	id, why := providerReading(prefix, env.nodes)
	if why != "" {
		return "", why
	}
	if step.explicit != "" && step.explicit != prefix && step.explicit != id {
		return "", "its first step names provider " + step.explicit + " for model " + step.model + ", which is neither the prefix " + prefix + " nor " + id
	}
	// Every row counts, in any order: one disagreeing row is a veto.
	for _, listed := range env.catalogProviders(step.model) {
		if lid, _ := providerReading(listed, env.nodes); lid != id {
			return "", "the gateway's model list names provider " + listed + " for " + step.model + ", which does not read as " + id
		}
	}
	if !env.stripKnown {
		return "", "the gateway settings could not be read, so doctor cannot tell whether stripModelPrefix is on"
	}
	if env.stripPrefix {
		return "", "stripModelPrefix is on, and OmniRoute may route " + step.model + " by its bare model name"
	}
	return id, ""
}

// providerIdentities are the provider ids step could have: the provider as
// written (its provider field and its model prefix), the id a provider alias
// of the pinned release resolves to (resolveProviderAlias), and every node
// whose prefix or id equals one of them. Counting one the release would not
// use is within spec #699.
func providerIdentities(step comboStep, nodes []Node) map[string]bool {
	ids := map[string]bool{}
	add := func(p string) {
		if p == "" || ids[p] {
			return
		}
		ids[p] = true
		if id := providerAliasIDs[p]; id != "" {
			ids[id] = true
		}
	}
	add(step.provider)
	add(providerOf(step.model))
	for p := range maps.Clone(ids) {
		for _, n := range nodes {
			if n.Prefix == p || n.ID == p {
				add(n.ID)
				add(n.Prefix)
			}
		}
	}
	return ids
}

// hiddenUnder returns a hidden-list provider key with entries that the first
// step's provider could be, whether there is one, and whether the match is
// the fallback for a release other than the one the alias map was taken
// from, where a step whose provider is no node doctor read counts any entry.
// A stored key can itself be empty.
func hiddenUnder(step comboStep, env comboEnv) (string, bool, bool) {
	// The expanded identity set is for hidden-key matching only. Whether the
	// step is on a node comes from the prefix's own single reading.
	ids := providerIdentities(step, env.nodes)
	onNode := false
	if id, why := providerReading(providerOf(step.model), env.nodes); why == "" {
		for _, n := range env.nodes {
			onNode = onNode || n.ID == id
		}
	}
	keys := slices.Sorted(maps.Keys(env.hidden))
	for _, k := range keys {
		if env.hidden[k] == 0 {
			continue
		}
		if ids[k] || ids[providerAliasIDs[k]] {
			return k, true, false
		}
		if env.release != providerAliasRelease && !onNode {
			return k, true, true
		}
	}
	return "", false, false
}

// testsNext sends the reader to the tests finding, which knows the next step.
const testsNext = "See the tests finding for the next step"

// comboClaim is the request every combo verdict is about (spec #699).
const comboClaim = "Combo verdicts are for a fresh text chat request with no session, no tags and no cache history, with the provider's circuit breaker closed. Doctor assumes the gateway lists its chat models. On the pinned release with listed chat marks it follows composite tiers only when the fallback chain covers every tier and step exactly once, then skips steps marked hidden for chat. In flatten mode it follows one level of listed priority combos without tiers on either side, using each child's own chat marks. It reads the first remaining step as written, a provider prefix and then a model (OmniRoute can read a model string another way that doctor does not check: as one model id from its own catalogs, a model alias or a retired provider, and then the provider judged is not the one that serves the request). What OmniRoute decides from the request, from runtime history or from routing rules kept outside the combo is outside them. Examples, not a full list: an open circuit breaker, connection cooldowns, model lockouts and quota cutoffs, the model availability pre-screen, the check that a target fits the request (tools, images, context and output size), session continuity, prompt-cache affinity, task-aware ordering, request tags and reasoning routing rules"

// hiddenModels reads GET /api/provider-models hiddenModelsByProvider, built
// by getHiddenModelsByProvider() (src/lib/db/models.ts) with modality chat,
// the list comboVisibility.ts isComboModelVisible checks. It returns the
// entry count under each provider key as stored, or why it cannot be used.
func (m *Manager) hiddenModels(ctx context.Context, t Target) (map[string]int, string) {
	v, err := m.api(ctx, t, http.MethodGet, "/api/provider-models", nil)
	if err != nil {
		return nil, "the hidden-model list could not be read: " + err.Error()
	}
	obj, _ := v.(map[string]any)
	raw, ok := obj["hiddenModelsByProvider"].(map[string]any)
	if !ok {
		return nil, "the gateway reported no hidden-model list"
	}
	counts := map[string]int{}
	for provider, list := range raw {
		items, ok := list.([]any)
		if !ok {
			return nil, "the hidden-model list under " + provider + " is not a list of strings"
		}
		for _, item := range items {
			if _, ok := item.(string); !ok {
				return nil, "the hidden-model list under " + provider + " is not a list of strings"
			}
		}
		counts[provider] = len(items)
	}
	return counts, ""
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
	env, _ := m.comboEnvironment(ctx, t, routes, settings)
	// A repeated test can change routing, so no combo suggests one while any
	// outcome of this run is unknown or missing, whatever its provider.
	next := "Fix the connection, then run dot ai gateway doctor --test with the same --gateway, --config and --home as this command"
	for _, conn := range conns {
		if _, tested := fresh[conn.ID]; fresh != nil && !tested && conn.Active && !conn.Malformed {
			next = testsNext
		}
	}
	for _, outcome := range fresh {
		if outcome == "error" {
			next = testsNext
		}
	}
	for _, c := range routes.Combos {
		r := resolveComboFirst(c, routes.Combos, env)
		switch r.outcome {
		case comboRejected:
			add("combo", c.label(), r.reason, true)
			continue
		case comboUndetermined:
			add("combo", c.label(), "first target undetermined: "+r.reason, false)
			continue
		}
		detail, fails := judgeFirst(r, conns, fresh, next)
		add("combo", c.label(), detail, fails)
	}
}

func judgeFirst(r comboFirst, conns []connection, fresh map[string]string, next string) (detail string, fails bool) {
	provider := r.provider
	var bad, unsettled, judged, spent []string
	for _, conn := range conns {
		if conn.Provider != provider || len(r.step.pins) > 0 && !slices.Contains(r.step.pins, conn.ID) {
			continue
		}
		judged = append(judged, conn.ID)
		// Without a settled result the combo's health is not established,
		// also for a connection the test inventory did not have.
		f := fresh[conn.ID]
		if fresh != nil && f != "failed" && f != "ok" && conn.Active && !conn.Malformed {
			unsettled = append(unsettled, conn.ID)
		}
		switch v := conn.judge(f); {
		case v.health == healthOutOfCredits:
			spent = append(spent, conn.ID)
		case v.reason == reasonMalformed:
			bad = append(bad, conn.ID+" has no boolean isActive")
		case v.reason == reasonInactive:
			bad = append(bad, conn.ID+" is inactive")
		case v.reason == reasonTest:
			bad = append(bad, conn.ID+" failed its fresh test")
		case v.health == healthFailing:
			bad = append(bad, conn.ID+" has stored status "+conn.Test)
		}
	}
	first := "first target " + r.step.model
	// A generated step ID can include a missing connection ID.
	if len(r.step.pins) == 0 {
		first += " (step " + r.step.id + ")"
	}
	if len(spent) > 0 {
		first += ", out of credits on connection " + strings.Join(spent, ", ")
	}
	switch {
	case len(judged) == 0 && len(r.step.pins) > 0:
		return first + ": the connections the step is limited to are not in the gateway inventory under " + provider + ". Check the step in OmniRoute", true
	case len(judged) == 0:
		detail := first + " has no connection in the gateway inventory. Add a connection for " + provider + " in OmniRoute or change the combo"
		if next == testsNext {
			detail += ". " + testsNext
		}
		return detail, true
	case len(bad) > 0 && len(r.step.pins) > 0 && len(bad) < len(judged):
		detail = first + ": connection " + strings.Join(bad, ", connection ") + ". Another connection the step is limited to is not failing"
		if len(unsettled) > 0 {
			detail += ". The fresh tests did not establish the health of connection " + strings.Join(unsettled, ", ") + " (see the tests finding)"
		}
		return detail, false
	case len(bad) > 0:
		return first + ": connection " + strings.Join(bad, ", connection ") + ". " + next, true
	case len(unsettled) > 0:
		return first + ": the fresh tests did not establish the health of connection " + strings.Join(unsettled, ", ") + " (see the tests finding)", false
	case len(spent) > 0:
		return first + ": no other problem with its connections", false
	default:
		return first + ": no failing or inactive connection", false
	}
}

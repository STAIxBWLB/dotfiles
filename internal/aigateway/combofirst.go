package aigateway

import (
	"context"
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
// judged: stored strategy priority, no composite tiers, and every models
// entry a plain provider/model step with no schedule. Any other shape is
// undetermined by presence; tier ordering, nested combos, execute mode and
// schedules are not ported (#723). Each rule cites the 3.8.55 npm package
// source (open-sse/ and src/ ship as TypeScript).

// comboFirstOutcome is how far doctor could resolve a combo.
type comboFirstOutcome int

const (
	// comboResolved: first is the target OmniRoute tries first.
	comboResolved comboFirstOutcome = iota
	// comboUndetermined: doctor does not judge this combo.
	comboUndetermined
)

// comboStep is one plain model step (src/lib/combos/steps.ts
// normalizeComboStep for a model step).
type comboStep struct {
	id       string
	model    string // provider/model
	provider string
	// pins are the step's connection allowlist (steps.ts implicitPinAllowlist).
	pins []string
	// explicit is the provider the step names in its own field, "" when it
	// takes the provider from the model prefix.
	explicit string
}

// comboFirst is the resolution of one combo.
type comboFirst struct {
	outcome comboFirstOutcome
	step    comboStep
	reason  string
}

// comboEnv is what combo resolution reads besides the combo rows.
type comboEnv struct {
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

// plainStep reads one models entry as a plain model step, or says what it
// is instead. Presence decides, never validity: a schedule key of any value,
// a combo reference, a provider wildcard or an unknown shape is not plain.
// Shapes follow steps.ts normalizeComboStep: a string is a combo reference
// when it names a combo (shouldTreatAsComboRef) and a wildcard when its model
// part has a * (parseProviderWildcardPattern); an object's kind, model,
// providerId or provider, id, connectionId and allowedConnectionIds are read.
func plainStep(entry any, comboName string, index int, comboNames map[string]bool) (*comboStep, string) {
	var raw, provider, id, pin string
	var allowed []any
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
		raw = trimmed(v, "model")
		provider = firstNonEmpty(trimmed(v, "providerId"), trimmed(v, "provider"))
		id, pin = trimmed(v, "id"), trimmed(v, "connectionId")
		allowed = anyList(v["allowedConnectionIds"])
	default:
		return nil, "a step doctor does not recognize"
	}
	if raw == "" {
		return nil, "a step doctor does not recognize"
	}
	if comboNames[raw] || raw == comboName {
		return nil, "a nested combo step"
	}
	if p, pattern, ok := strings.Cut(raw, "/"); ok && strings.TrimSpace(p) != "" && strings.Contains(pattern, "*") {
		return nil, "a provider wildcard step"
	}
	provider = firstNonEmpty(provider, providerOf(raw))
	model := fullModel(raw, provider)
	if provider == "" || !strings.Contains(model, "/") {
		return nil, "a step that names no provider"
	}
	step := &comboStep{id: id, model: model, provider: provider}
	if m, ok := entry.(map[string]any); ok {
		step.explicit = firstNonEmpty(trimmed(m, "providerId"), trimmed(m, "provider"))
	}
	if step.id == "" {
		// buildStepId seeds a pinned step with model:connectionId (steps.ts:459).
		seed := model
		if pin != "" {
			seed += ":" + pin
		}
		step.id = stepID("model", comboName, index, seed)
	}
	// implicitPinAllowlist: a non-empty allowlist wins, else the pin.
	for _, a := range allowed {
		if s, _ := a.(string); strings.TrimSpace(s) != "" {
			step.pins = append(step.pins, strings.TrimSpace(s))
		}
	}
	if len(step.pins) == 0 && pin != "" {
		step.pins = []string{pin}
	}
	return step, ""
}

// resolveComboFirst judges combo c among all. Only a plain priority combo is
// judged, and only by its first entry: the priority strategy keeps the stored
// order (comboSetup.ts:96), and doctor neither skips hidden steps nor drops
// non-chat ones, so that entry is judged only when no hidden-list entry could
// apply to its provider and the gateway lists its model. Anything else is
// undetermined (spec #699).
func resolveComboFirst(c Combo, all []Combo, env comboEnv) comboFirst {
	undetermined := func(reason string) comboFirst {
		return comboFirst{outcome: comboUndetermined, reason: reason}
	}
	// comboSetup.ts:96 normalizeRoutingStrategy(combo.strategy || "priority"):
	// a missing or empty strategy is priority. Any other stored value than
	// priority is not judged.
	if raw, has := c.raw["strategy"]; has && raw != nil {
		s, _ := raw.(string)
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" && s != "priority" {
			return undetermined("its strategy " + s + " is not priority")
		}
	}
	if cfg, _ := c.raw["config"].(map[string]any); cfg != nil {
		if ct, has := cfg["compositeTiers"]; has && ct != nil {
			if m, ok := ct.(map[string]any); !ok || len(m) > 0 {
				return undetermined("it has composite tiers")
			}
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
	for i, entry := range anyList(c.raw["models"]) {
		step, what := plainStep(entry, c.Name, i, names)
		if step == nil {
			return undetermined("its steps include " + what)
		}
		steps = append(steps, *step)
	}
	if len(steps) == 0 {
		return undetermined("it has no entry in models")
	}
	// Doctor looks at entry 0 only and never skips a step (spec #699).
	first := steps[0]
	if env.contested[first.provider] {
		return undetermined("prefix " + first.provider + " is shared by several nodes, and OmniRoute picks one by node type, which dot does not read")
	}
	if why := routingDoubt(first, env); why != "" {
		return undetermined(why)
	}
	if env.hidden == nil {
		return undetermined(env.hiddenReason)
	}
	if key := hiddenUnder(first, env); key != "" {
		return undetermined("the hidden-model list has entries under " + key + ", a provider its first step " + first.model + " could be, and doctor does not match models against that list")
	}
	if !env.listed(first.model) {
		return undetermined("the gateway does not list " + first.model + ", so doctor cannot tell whether OmniRoute serves it for chat")
	}
	return comboFirst{outcome: comboResolved, step: first}
}

// routingDoubt names why doctor cannot tell which provider's connections
// serve step, or returns "". Doctor ports none of these runtime rules; each
// case is undetermined instead (spec #699: a rule that needs a table or logic
// copied from the release leaves the combo undetermined).
//   - src/sse/handlers/chat.ts keeps an explicit credential redirect when the
//     model does not start with that provider and a slash.
//   - A node whose prefix is also a provider id or alias may win or lose
//     against the built-in (reservedProviderPrefixes.ts manual overrides,
//     model.ts canGrandfatherProviderPrefix).
//   - A prefix that is both a provider id and an alias of another provider
//     is resolved by parseModel through resolveProviderAlias (model.ts).
//   - With settings.stripModelPrefix, a prefix no node owns is stripped and
//     the bare model resolved again (model.ts getModelInfo).
func routingDoubt(step comboStep, env comboEnv) string {
	prefix := providerOf(step.model)
	if step.explicit != "" && step.explicit != prefix {
		return "its first step names provider " + step.explicit + " for model " + step.model + ", and OmniRoute may route it with either provider's credentials"
	}
	onNode := false
	for _, p := range []string{prefix, step.provider} {
		for _, n := range env.nodes {
			if n.Prefix != p && n.ID != p {
				continue
			}
			onNode = true
			if n.Prefix == p && (builtinProviderIDs[p] || providerAliasIDs[p] != "") {
				return "node prefix " + p + " is also a built-in provider id or alias, and OmniRoute decides between them at runtime"
			}
		}
		if builtinProviderIDs[p] && providerAliasIDs[p] != "" && providerAliasIDs[p] != p {
			return "prefix " + p + " is both a provider id and an alias of " + providerAliasIDs[p]
		}
	}
	if !onNode && (!env.stripKnown || env.stripPrefix) {
		if !env.stripKnown {
			return "the gateway settings could not be read, and with stripModelPrefix on OmniRoute may route " + step.model + " by its bare model name"
		}
		return "stripModelPrefix is on, and OmniRoute may route " + step.model + " by its bare model name"
	}
	return ""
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
// step's provider could be, or "" when there is none. On a release other than
// the one the alias map was taken from, a step whose provider is no node doctor
// read counts any entry.
func hiddenUnder(step comboStep, env comboEnv) string {
	ids := providerIdentities(step, env.nodes)
	onNode := false
	for _, n := range env.nodes {
		onNode = onNode || ids[n.ID]
	}
	keys := slices.Sorted(maps.Keys(env.hidden))
	for _, k := range keys {
		if env.hidden[k] == 0 {
			continue
		}
		if ids[k] || ids[providerAliasIDs[k]] {
			return k
		}
		if env.release != providerAliasRelease && !onNode {
			return k
		}
	}
	return ""
}

// comboClaim is the request every combo verdict is about (spec #699).
const comboClaim = "Combo verdicts are for a fresh text chat request with no session, no tags and no cache history, with the provider's circuit breaker closed, take each combo as one OmniRoute accepts, and take the gateway's model list as naming the chat models it serves; the model availability pre-screen, session continuity, prompt-cache affinity and task-aware ordering are outside them"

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
	// The release the server reports, not the configured pin: a remote or
	// mismatched installation may run another one.
	release, _ := m.runningVersion(ctx, t)
	hidden, hiddenReason := m.hiddenModels(ctx, t)
	served := map[string]bool{}
	for _, id := range routes.Models {
		served[id] = true
	}
	byPrefix, contested := prefixOwners(routes.Nodes)
	env := comboEnv{
		hidden:       hidden,
		hiddenReason: hiddenReason,
		listed:       func(model string) bool { return served[model] },
		release:      release,
		nodes:        routes.Nodes,
		contested:    contested,
		stripKnown:   settings != nil,
	}
	env.stripPrefix, _ = settings["stripModelPrefix"].(bool)
	canon := func(p string) string { return canonicalProvider(p, byPrefix) }
	for _, c := range routes.Combos {
		r := resolveComboFirst(c, routes.Combos, env)
		switch r.outcome {
		case comboUndetermined:
			add("combo", c.label(), "first target undetermined: "+r.reason, false)
			continue
		}
		// The connection inventory names canonical provider ids, so the step's
		// prefix or alias is resolved first; the catalog's own owner wins.
		provider := canon(r.step.provider)
		// The catalog lists a model under the provider's alias
		// (providerRegistry.ts generateModels), so its owner is resolved too.
		if full := routes.aliases[r.step.model]; full != "" && routes.providers[full] != "" {
			provider = canon(routes.providers[full])
		} else if p := routes.providers[r.step.model]; p != "" {
			provider = canon(p)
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

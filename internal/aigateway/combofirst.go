package aigateway

import (
	"context"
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

// hiddenLookup reports whether a step is hidden from combos, or that dot
// cannot tell, or is nil when the hidden-model list could not be read.
type hiddenLookup func(provider, model string) (hidden, unknown bool)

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
// resolved; its first target is the first step in stored order that is not
// hidden and serves chat (comboStructure.ts resolveComboTargets filters
// hidden targets, endpointCapabilities.ts drops media-only ones, and the
// priority strategy keeps the stored order).
//
// env.release is the release the gateway reports serving, "" when unknown;
// the release-specific rules then take their conservative branch.
func resolveComboFirst(c Combo, all []Combo, env comboEnv) comboFirst {
	undetermined := func(reason string) comboFirst {
		return comboFirst{outcome: comboUndetermined, reason: reason}
	}
	// The hidden-model list decides which steps exist at all (#699).
	if env.hidden == nil {
		return undetermined("the hidden-model list could not be read")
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
	for _, s := range steps {
		if env.contested[s.provider] {
			return undetermined("prefix " + s.provider + " is shared by several nodes, and OmniRoute picks one by node type, which dot does not read")
		}
		isHidden, unknown := env.hidden(s.provider, s.model)
		if unknown {
			return undetermined("OmniRoute may hide " + s.model + " through a model alias compiled into the release, which dot does not carry")
		}
		if isHidden {
			continue
		}
		if stepChatEligibility(s, env.listed, env.release, env.canon) == eligibleUnknown {
			return undetermined("the gateway does not list " + s.model + " as a chat model, and OmniRoute may skip it as media-only (dot carries no media model lists)")
		}
		return comboFirst{outcome: comboResolved, step: s}
	}
	return undetermined("no step is left after hidden steps are removed")
}

// comboClaim is the request every combo verdict is about (spec #699).
const comboClaim = "Combo verdicts are for a fresh text chat request with no session, no tags and no cache history, with the provider's circuit breaker closed, and take each combo as one OmniRoute accepts; the model availability pre-screen, session continuity, prompt-cache affinity and task-aware ordering are outside them"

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
func (m *Manager) judgeCombos(ctx context.Context, t Target, routes Routes, conns []connection, fresh map[string]string, catalogErr error, add func(check, subject, detail string, fails bool)) {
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
	env := comboEnv{
		hidden:    hidden,
		listed:    func(model string) bool { return served[model] },
		release:   release,
		canon:     func(p string) string { return canonicalProvider(p, byPrefix) },
		contested: contested,
	}
	for _, c := range routes.Combos {
		r := resolveComboFirst(c, routes.Combos, env)
		switch r.outcome {
		case comboUndetermined:
			add("combo", c.label(), "first target undetermined: "+r.reason, false)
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

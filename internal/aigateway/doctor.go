package aigateway

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// Finding is one doctor or status check result. Fails marks a doctor failure.
type Finding struct {
	Check   string `json:"check"`
	Subject string `json:"subject,omitempty"`
	Detail  string `json:"detail"`
	Fails   bool   `json:"fails"`
}

// AgentRoute is the endpoint and model one agent config names.
type AgentRoute struct {
	Agent, BaseURL, Model string
}

// DoctorInput carries the agent and location map facts the CLI discovered.
type DoctorInput struct {
	Gateways     config.GatewaysConfig
	Agents       []AgentRoute
	UnusedLabels []string // location map keys no agent matched (#663 unused)
	// InputErrors name agent configs or the location map that could not be read.
	InputErrors []string
	// RunTests (doctor --test) first runs POST /api/providers/{id}/test on
	// every active connection; OmniRoute stores each result on the gateway.
	// Without it doctor and status send no POST and read the stored results
	// from GET /api/providers (#665 Reads).
	RunTests bool
}

// Checks reports the route-level doctor findings for one gateway.
func (m *Manager) Checks(ctx context.Context, t Target, in DoctorInput) []Finding {
	var out []Finding
	add := func(check, subject, detail string, fails bool) {
		out = append(out, Finding{check, subject, detail, fails})
	}
	for _, msg := range in.InputErrors {
		add("inputs", "", msg+". Fix the file so doctor can check it", true)
	}
	if m.platform == "darwin" {
		if state, err := m.readState(); err == nil && state.RunsHere && state.Gateway == t.Name {
			if ip, err := netip.ParseAddr(state.Listen); err == nil && !ip.IsLoopback() {
				add("bind", state.Listen, "macOS gateway is bound outside loopback. Rerun dot ai gateway setup --listen 127.0.0.1", true)
			}
		}
	}
	v, err := m.api(ctx, t, http.MethodGet, "/api/settings", nil)
	var settings map[string]any
	if err == nil {
		settings, err = object(v, "settings")
	}
	if err != nil {
		add("bridges", "", "bridge settings could not be checked: "+err.Error(), true)
	} else {
		vision := bridgeFlag(settings, "modalityBridgeVisionEnabled", "visionBridgeEnabled")
		audio := bridgeFlag(settings, "modalityBridgeAudioEnabled", "")
		mode := str(settings, "modalityBridgeVisionMode", "visionBridgeMode")
		if vision {
			detail := "vision modality bridge is enabled and can send user images to outside services"
			if mode == "" {
				mode = "auto, the default" // 3.8.55 default when unset
			}
			detail += " (mode " + mode + ")"
			add("bridges", "vision", detail+". Disable it in the OmniRoute settings", true)
		}
		if audio {
			add("bridges", "audio", "audio modality bridge is enabled and can send user audio to outside services. Disable it in the OmniRoute settings", true)
		}
	}
	// fresh holds each POST outcome of --test: ok, failed, or unavailable
	// for a skipped or refused test. The stored status is not consulted, as
	// a skipped test leaves an older result in place.
	var fresh map[string]string
	if in.RunTests {
		fresh = map[string]string{}
		if err := m.checkTestScope(ctx, t); err != nil {
			// Any failed probe fails doctor --test: the requested tests did not run.
			add("tests", "", "connection tests did not run: "+err.Error(), true)
		} else if all, err := m.connections(ctx, t); err != nil {
			// The requested tests did not run, so the check fails.
			add("tests", "", "connection tests did not run: "+err.Error(), true)
		} else {
			for _, c := range all {
				if !c.Active || c.ID == "" {
					continue
				}
				raw, err := m.api(ctx, t, http.MethodPost, "/api/providers/"+url.PathEscape(c.ID)+"/test", map[string]any{})
				if isRefused(err) {
					// A refusal is a failed check, not a test that could not run.
					fresh[c.ID] = "refused"
					add("tests", c.ID, "the test of connection "+c.ID+" was refused: "+err.Error(), true)
					continue
				}
				if err != nil {
					// A failed request is not a test that answered skipped.
					fresh[c.ID] = "error"
					add("tests", c.ID, "the test of connection "+c.ID+" failed to run: "+err.Error(), true)
					continue
				}
				v, _ := raw.(map[string]any)
				fresh[c.ID] = testOutcome(v)
				// Every definitive failure counts, not only first targets.
				if fresh[c.ID] == "failed" {
					add("tests", c.ID, "connection "+c.ID+" ("+c.Provider+") failed its fresh test. Fix the upstream or deactivate the connection in OmniRoute", true)
				}
			}
		}
	}
	routes, err := m.Routes(ctx, t)
	var conns []connection
	if err == nil {
		conns, err = m.connections(ctx, t)
	}
	if err != nil {
		add("routes", "", err.Error(), true)
		return out
	}
	for _, c := range routes.Combos {
		if len(c.Targets) == 0 {
			continue
		}
		// Follow nested combo references to the step that actually runs first.
		first, owner, target, why := firstStep(routes.Combos, c)
		if why != "" {
			add("combo", c.label(), "first target "+c.Targets[0]+" cannot be evaluated: "+why, false)
			continue
		}
		node, ok := nodeForTarget(routes.Nodes, target)
		if !ok {
			// A bare first target may be a catalog alias; check its backing node.
			if full, isAlias := routes.aliases[target]; isAlias {
				node, ok = nodeForTarget(routes.Nodes, full)
				if !ok {
					node, ok = builtinNode(conns, routes.providers, full)
				}
			}
		}
		if !ok {
			// A built-in provider has connections but no provider node.
			node, ok = builtinNode(conns, routes.providers, target)
		}
		if !ok {
			continue
		}
		allowed := stepConnections(first, owner.raw)
		active := node.Active
		if len(allowed) > 0 {
			active = slices.ContainsFunc(conns, func(x connection) bool { return slices.Contains(allowed, x.ID) && x.Provider == node.ID && x.Active })
		}
		var result, when, kind string
		if fresh != nil {
			result, kind = freshResult(fresh, conns, node.ID, allowed), "fresh"
		} else {
			result, when = storedResult(conns, node.ID, allowed)
			kind = "last stored"
		}
		switch {
		case !active:
			add("combo", c.label(), fmt.Sprintf("first target %s is on an inactive node or connection (%s). Reorder it with dot ai gateway combo set", c.Targets[0], node.ID), true)
		case result == "failed":
			add("combo", c.label(), fmt.Sprintf("first target %s failed its %s test on %s%s. Reorder it with dot ai gateway combo set, or run dot ai gateway doctor --test", c.Targets[0], kind, node.ID, recordedIf(fresh == nil, when)), true)
		case result == "unavailable":
			// No result means the test could not run, not a failure.
			add("combo", c.label(), fmt.Sprintf("first target %s has no %s test result on %s, so its test could not run. Run dot ai gateway doctor --test", c.Targets[0], kind, node.ID), false)
		default:
			add("combo", c.label(), fmt.Sprintf("first target %s passed its %s test on %s%s", c.Targets[0], kind, node.ID, recordedIf(fresh == nil, when)), false)
		}
	}
	served := map[string]bool{}
	for _, id := range routes.Models {
		served[id] = true
	}
	for _, c := range routes.Combos {
		served[c.Name] = true
	}
	urls := map[string]string{}
	for name, g := range in.Gateways.Entries {
		urls[normalURL(g.URL)] = name
	}
	for _, a := range in.Agents {
		_, ok := urls[normalURL(a.BaseURL)]
		// Compare with the selected gateway's URL directly: two entries can
		// share a URL, and the map keeps only one of their names.
		onThis := normalURL(a.BaseURL) == normalURL(t.Entry.URL)
		switch {
		case !ok && !onThis:
			add("agent", a.Agent, "base URL matches no gateway in ai.gateways. Point the agent at a defined gateway or add its gateway", true)
		case onThis && a.Model != "" && !served[a.Model]:
			add("agent", a.Agent, fmt.Sprintf("model %s is not listed by the gateway %s (its configured catalog). Change the agent model or add it to the gateway", a.Model, t.Name), true)
		}
	}
	known := map[string]bool{}
	for _, n := range routes.Nodes {
		known[n.ID], known[n.Prefix] = true, true
	}
	for id := range served {
		known[id] = true
	}
	for url := range urls {
		known[url] = true
	}
	// Model labels key endpoints by scheme and host, so a gateway's origin
	// is a valid label too.
	for _, g := range in.Gateways.Entries {
		if origin, err := gatewayOrigin(g.URL); err == nil {
			known[origin] = true
			known[normalURL(origin)] = true
		}
	}
	var unchecked []string
	if len(in.UnusedLabels) > 0 {
		names := make([]string, 0, len(in.Gateways.Entries))
		for name := range in.Gateways.Entries {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if name == t.Name {
				continue
			}
			// Validate the entry as --gateway would before sending a request.
			_, entry, err := in.Gateways.Resolve(name)
			if err != nil {
				unchecked = append(unchecked, name)
				continue
			}
			other, err := m.Routes(ctx, Target{Name: name, Entry: entry})
			if err != nil {
				unchecked = append(unchecked, name)
				continue
			}
			for _, n := range other.Nodes {
				known[n.ID], known[n.Prefix] = true, true
			}
			for _, id := range other.Models {
				known[id] = true
			}
			for _, c := range other.Combos {
				known[c.Name] = true
			}
		}
	}
	for _, key := range in.UnusedLabels {
		if known[key] || known[normalURL(key)] {
			continue
		}
		// Compare with the raw key, but print a URL key without credentials.
		shown := labelShown(key)
		if len(unchecked) > 0 {
			add("labels", shown, "location map key matches no checked gateway, but gateway "+strings.Join(unchecked, ", ")+" could not be read. Check it before removing the key", false)
		} else {
			add("labels", shown, "location map key matches no node, model or gateway. Remove it with dot ai models labels unset", true)
		}
	}
	slices.SortStableFunc(out, func(a, b Finding) int { return strings.Compare(a.Check, b.Check) })
	return out
}

func (c Combo) label() string {
	if c.Name == "" {
		return c.ID
	}
	return c.Name
}

func bridgeFlag(settings map[string]any, primary, legacy string) bool {
	if v, ok := settings[primary].(bool); ok {
		return v
	}
	if legacy != "" {
		if v, ok := settings[legacy].(bool); ok {
			return v
		}
	}
	// OmniRoute 3.8.55 omits unset bridge flags from GET /api/settings and
	// enables both bridges by default (chunks 33170 and 11072), so an absent
	// flag counts as enabled.
	return true
}

// labelShown hides userinfo, query and fragment of a URL-shaped label key.
func labelShown(key string) string {
	if !strings.Contains(key, "://") {
		return key
	}
	if shown := redactURL(key); shown != "" {
		return shown
	}
	return "(unparseable URL key)"
}

func normalURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// storedResult reads the last stored test status without running a test.
// storedResult reads the last stored test result of a node's eligible
// connections and when it was recorded.
func storedResult(conns []connection, node string, allowed []string) (string, string) {
	result, when := "unavailable", ""
	for _, c := range conns {
		if c.Provider != node || !c.Active || len(allowed) > 0 && !slices.Contains(allowed, c.ID) {
			continue
		}
		switch strings.ToLower(c.Test) {
		case "error", "failed", "expired", "unavailable", "invalid":
			return "failed", c.Tested
		case "active", "ok", "success", "valid":
			// Import also sets active without a test (3.8.55), so only a
			// recorded test time counts as a passed stored test.
			if c.Tested != "" {
				result, when = "ok", c.Tested
			}
		}
	}
	return result, when
}

// builtinNode stands in for a built-in provider (no provider node) that
// serves target through its connections.
//
// The target prefix can be a provider alias (3.8.55 lists friendli for the
// friendliai connections, chunks/34386.js), so the catalog's provider ID for
// the listed model is used when it differs.
func builtinNode(conns []connection, providers map[string]string, target string) (Node, bool) {
	provider, _, ok := strings.Cut(target, "/")
	if !ok || provider == "" {
		return Node{}, false
	}
	if canonical := providers[target]; canonical != "" {
		provider = canonical
	}
	n := Node{ID: provider}
	// A provider the catalog lists is known even with no connection left;
	// it is then inactive rather than skipped.
	_, found := providers[target]
	for _, c := range conns {
		if c.Provider == provider {
			found = true
			n.Active = n.Active || c.Active
		}
	}
	return n, found
}

// firstStep returns the raw step that runs first for a combo, the combo that
// holds it and its target, following combo references. why is set when the
// route cannot be resolved (missing or cyclic reference).
func firstStep(combos []Combo, c Combo) (any, Combo, string, string) {
	seen := map[string]bool{}
	for depth := 0; depth < 16; depth++ {
		if seen[c.ID] {
			return nil, c, "", "combo references form a cycle"
		}
		seen[c.ID] = true
		var step any
		for _, item := range anyList(c.raw["models"]) {
			if targetOf(item) != "" {
				step = item
				break
			}
		}
		target := targetOf(step)
		if target == "" {
			return nil, c, "", "combo " + c.label() + " has no target"
		}
		name, nested := strings.CutPrefix(target, "combo:")
		if !nested {
			return step, c, target, ""
		}
		// A stored reference names its combo by name, never by ID.
		next, ok := comboByName(combos, name)
		if !ok {
			return nil, c, "", "nested combo " + name + " is not on the gateway"
		}
		c = next
	}
	return nil, c, "", "combo references are nested too deeply"
}

// freshResult judges the --test outcomes of a node's eligible connections.
func freshResult(fresh map[string]string, conns []connection, node string, allowed []string) string {
	result := "unavailable"
	for _, c := range conns {
		if c.Provider != node || !c.Active || len(allowed) > 0 && !slices.Contains(allowed, c.ID) {
			continue
		}
		switch fresh[c.ID] {
		case "failed":
			return "failed"
		case "ok":
			result = "ok"
		}
	}
	return result
}

func recordedIf(stored bool, when string) string {
	if !stored {
		return ""
	}
	return recorded(when)
}

func recorded(when string) string {
	if when == "" {
		return " (recorded at an unknown time)"
	}
	return " (recorded " + when + ")"
}

// stepConnections names the connections a combo step may route through: the
// step's explicit allowedConnectionIds, else its pinned connectionId, else the
// combo's. OmniRoute 3.8.55 implicitPinAllowlist (src/lib/combos/steps.ts)
// keeps a nonempty explicit allowlist ahead of the pin for fallback.
func stepConnections(step any, combo map[string]any) []string {
	for _, source := range []any{step, combo} {
		row, ok := source.(map[string]any)
		if !ok {
			continue
		}
		var ids []string
		for _, v := range anyList(row["allowedConnectionIds"]) {
			if id, ok := v.(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			return ids
		}
		if id := str(row, "connectionId", "connection_id"); id != "" {
			return []string{id}
		}
	}
	return nil
}

// comboByName resolves a stored combo reference, which names a unique combo.
func comboByName(combos []Combo, name string) (Combo, bool) {
	var found []Combo
	for _, c := range combos {
		if c.Name == name {
			found = append(found, c)
		}
	}
	if len(found) != 1 {
		return Combo{}, false
	}
	return found[0], true
}

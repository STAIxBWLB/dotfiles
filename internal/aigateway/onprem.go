package aigateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// This file guards the combos named by onprem_combos. It accepts a step only
// when it identifies a listed compatible node by its generated ID (spec #737).
// A prefix can name a local node in chat and a cloud provider on another
// endpoint. An ID avoids that ambiguity but may fail on prefix-only endpoints.

// stepProblem says why a step is not accepted. target is the refused step and
// cloud its cloud provider, "" when the step is only unproven.
type stepProblem struct {
	target, cloud, why string
	route, dependency  string
}

func (p *stepProblem) String() string {
	if p.cloud != "" {
		return "target " + p.target + " is served by the cloud provider " + p.cloud
	}
	target := p.target
	if !plainOnpremValue(target) {
		target = fmt.Sprintf("%q", target)
	}
	return "target " + target + " is not proven to be on-premises: " + p.why
}

// next names the way on, without a command built from the target.
func (p *stepProblem) next() string {
	const guide = "Write each target as <node ID>/<model>, with a node ID shown by dot ai gateway routes"
	var action string
	switch {
	case p.route != "" && p.dependency != "":
		action = fmt.Sprintf("Change %s of combo %s first in the OmniRoute dashboard, then retry", p.route, p.dependency)
	case p.route != "":
		action = "Change " + p.route + " in the OmniRoute dashboard, then retry"
	case p.dependency != "":
		action = "Change the targets of combo " + p.dependency + " first with dot ai gateway combo set, then retry"
	case p.cloud != "":
		return "Put cloud targets in a combo of their own"
	default:
		return guide
	}
	if p.cloud == "" {
		return action + ". " + guide
	}
	return action
}

type onpremJudge struct {
	nodes  []Node
	conns  []connection
	combos []Combo
	// proven names the combos that passed in this evaluation, so a combo that
	// several steps reach is read once.
	proven map[string]bool
}

func newOnpremJudge(nodes []Node, conns []connection, combos []Combo) onpremJudge {
	return onpremJudge{nodes: nodes, conns: conns, combos: combos, proven: map[string]bool{}}
}

type onpremList struct {
	route  string
	models []any
}

// The policy checks the union of stored step lists, including unknown keys.
// Only routes.chat is a mirror. Writes replace the top-level models alone.
func onpremLists(c Combo, models []any) ([]onpremList, *stepProblem) {
	lists := []onpremList{{models: models}}
	if c.raw["routes"] == nil {
		return lists, nil
	}
	routes, ok := c.raw["routes"].(map[string]any)
	if !ok {
		return nil, &stepProblem{target: "combo:" + c.Name, why: "routes is not an object", route: "routes"}
	}
	for _, key := range slices.Sorted(maps.Keys(routes)) {
		if key == "chat" {
			continue
		}
		row, _ := routes[key].(map[string]any)
		steps := anyList(row["models"])
		route := fmt.Sprintf("route %q", key)
		if len(steps) == 0 {
			return nil, &stepProblem{target: "combo:" + c.Name, why: route + " has no targets in a valid models list", route: route}
		}
		lists = append(lists, onpremList{route: route, models: steps})
	}
	return lists, nil
}

func (j onpremJudge) checkCombo(c Combo, models []any, path []string) *stepProblem {
	lists, p := onpremLists(c, models)
	if p != nil {
		return p
	}
	for _, list := range lists {
		if p := j.combo(c.Name, list.models, path); p != nil {
			if p.route == "" && (p.dependency == "" || p.dependency == c.Name) {
				p.route = list.route
			}
			return p
		}
	}
	return nil
}

// combo judges the steps of the combo called name. path holds the combos that
// led here: a cycle proves nothing, and neither does an empty combo.
func (j onpremJudge) combo(name string, steps []any, path []string) *stepProblem {
	if len(steps) == 0 {
		return &stepProblem{target: "combo:" + name, why: "it has no targets"}
	}
	path = append(slices.Clone(path), name)
	for _, step := range steps {
		parsed, problem := readOnpremStep(step, j.combos)
		if problem != nil {
			return problem
		}
		if ref := parsed.ref; ref != "" {
			// A direct self-reference has no caller to name the containing combo.
			if slices.Contains(path, ref) {
				return &stepProblem{target: "combo:" + ref, why: "it refers back to itself", dependency: name}
			}
			if j.proven[ref] {
				continue
			}
			found := false
			for _, c := range j.combos {
				if c.Name != ref {
					continue
				}
				found = true
				if p := j.checkCombo(c, anyList(c.raw["models"]), path); p != nil {
					if p.dependency == "" {
						p.dependency = ref
					}
					return p
				}
			}
			if !found {
				return &stepProblem{target: "combo:" + ref, why: "the gateway has no such combo"}
			}
			j.proven[ref] = true
			continue
		}
		if p := j.model(parsed); p != nil {
			return p
		}
	}
	return nil
}

func plainOnpremValue(v any) bool {
	s, ok := v.(string)
	return ok && s != "" && strings.Trim(s, " ") == s && !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r > '~' })
}

type onpremStep struct {
	modelOnly bool // even a malformed step of this shape cannot refer to a combo
	ref       string
	target    string
	prefix    string
	providers []string
	pins      []string
}

// readOnpremStep follows normalizeComboStep in src/lib/combos/steps.ts.
// Never trim: JavaScript and Go disagree on which characters to discard.
// An unreadable reference cannot prove a changed combo is outside the guard.
func readOnpremStep(step any, combos []Combo) (onpremStep, *stepProblem) {
	var parsed onpremStep
	invalid := func(why string) (onpremStep, *stepProblem) {
		target := targetOf(step)
		if target == "" {
			target = "of an unknown shape"
		}
		return onpremStep{modelOnly: parsed.modelOnly}, &stepProblem{target: target, why: why}
	}
	const badText = "the step requires trimmed printable ASCII"
	name, plain := step.(string)
	canRefer := plain
	if !plain {
		row, ok := step.(map[string]any)
		if !ok {
			return invalid("it is not a model or combo reference")
		}
		// Decide before parsing pins or wildcards. An empty or malformed
		// provider alone does not rule out a bare combo reference.
		if row["comboName"] == nil {
			switch row["kind"] {
			case "model":
				parsed.modelOnly = true
			case nil:
				parsed.modelOnly = strings.Contains(str(row, "model"), "/") || plainOnpremValue(row["provider"]) || plainOnpremValue(row["providerId"])
			}
		}
		for _, key := range []string{"provider", "providerId"} {
			if v := row[key]; v != nil {
				if !plainOnpremValue(v) {
					return invalid(badText)
				}
				parsed.providers = append(parsed.providers, v.(string))
			}
		}
		if pin := row["connectionId"]; pin != nil {
			if !plainOnpremValue(pin) {
				return invalid(badText)
			}
			parsed.pins = append(parsed.pins, pin.(string))
		}
		if pins := row["allowedConnectionIds"]; pins != nil {
			list, ok := pins.([]any)
			if !ok {
				return invalid("allowedConnectionIds must be a list")
			}
			for _, pin := range list {
				if !plainOnpremValue(pin) {
					return invalid(badText)
				}
				parsed.pins = append(parsed.pins, pin.(string))
			}
		}
		if row["modelPattern"] != nil {
			return invalid("it is a wildcard")
		}
		switch row["kind"] {
		case "combo-ref":
			name, _ = row["comboName"].(string)
			if !config.ValidOnpremComboName(name) || row["model"] != nil || len(parsed.providers)+len(parsed.pins) != 0 {
				return invalid("the combo reference is malformed")
			}
			return onpremStep{ref: name}, nil
		case "model", nil:
			if row["comboName"] != nil {
				return invalid("the model step also names a combo")
			}
			name, _ = row["model"].(string)
			// An object's slash implies a provider, even when kind is omitted.
			canRefer = !parsed.modelOnly
		default:
			return invalid("the step kind is unknown")
		}
	}
	if !plainOnpremValue(name) {
		return invalid(badText)
	}
	if canRefer && slices.ContainsFunc(combos, func(c Combo) bool { return c.Name == name }) {
		if !config.ValidOnpremComboName(name) || len(parsed.pins) != 0 {
			return invalid("the combo reference is malformed")
		}
		return onpremStep{ref: name}, nil
	}
	parsed.target = name
	prefix, model, ok := strings.Cut(name, "/")
	if ok && plainOnpremValue(prefix) && plainOnpremValue(model) {
		parsed.prefix = prefix
	}
	return parsed, nil
}

// model requires a unique compatible node and agreement from every provider and pin.
func (j onpremJudge) model(step onpremStep) *stepProblem {
	refuse := func(why string) *stepProblem { return &stepProblem{target: step.target, why: why} }
	if step.prefix == "" {
		return refuse("it does not name a node and model")
	}
	if slices.Contains(config.CloudProviders, step.prefix) {
		return &stepProblem{target: step.target, cloud: step.prefix}
	}
	if strings.Contains(step.target, "*") {
		return refuse("it is a wildcard")
	}
	node, why := j.node(step.prefix)
	if why != "" {
		return refuse(why)
	}
	for _, name := range step.providers {
		if name != node {
			return refuse("its provider field does not name node " + node)
		}
	}
	for _, pin := range step.pins {
		if !j.pinned(pin, node) {
			return refuse("it is pinned to a connection that is not listed for node " + node)
		}
	}
	return nil
}

// pinned reports whether pin is the ID of a listed connection and every row
// with that ID belongs to node.
func (j onpremJudge) pinned(id, node string) bool {
	found := false
	for _, c := range j.conns {
		if c.ID != id {
			continue
		}
		if c.Provider != node {
			return false
		}
		found = true
	}
	return found && id != ""
}

// Match the ID forms generated by OmniRoute 3.8.55 (compatibleProviderId.ts),
// requiring the literal lowercase prefixes used when creating a node.
var onpremNodeID = regexp.MustCompile(`^(openai-compatible-(chat|responses)-|anthropic-compatible-(cc-)?)[A-Za-z0-9_.-]+$`)

func (j onpremJudge) node(name string) (string, string) {
	var node *Node
	var prefixID string
	prefixes := 0
	for i := range j.nodes {
		n := &j.nodes[i]
		if n.Prefix == name {
			prefixes++
			prefixID = n.ID
		}
		if n.ID == name {
			if node != nil {
				return "", "the gateway lists node " + name + " more than once"
			}
			node = n
		}
	}
	if node == nil {
		if prefixes == 1 && plainOnpremValue(prefixID) {
			return "", "it uses the prefix of node " + prefixID + " instead of its ID"
		}
		return "", "it does not name a unique listed node ID"
	}
	if !onpremNodeID.MatchString(name) {
		return "", "the node ID does not have a generated compatible provider ID form"
	}
	// Keep the shared ambiguity checks, including another node using this ID
	// as its prefix. Never use providerReading to turn a prefix into proof.
	if _, why := providerReading(name, j.nodes); why != "" {
		return "", why
	}
	if !plainOnpremValue(node.Prefix) {
		return "", "the node has no trimmed printable ASCII prefix"
	}
	switch node.kind {
	case "openai-compatible", "anthropic-compatible":
		return name, ""
	case "":
		return "", "the gateway reports no type for node " + name
	}
	return "", "node " + name + " is not an OpenAI-compatible or Anthropic-compatible node"
}

func invalidComboName(combos []Combo) string {
	for _, c := range combos {
		if !config.ValidOnpremComboName(c.Name) {
			return fmt.Sprintf("cannot check onprem_combos because combo %q (ID %q) has an invalid name. In the OmniRoute dashboard, rename it to a valid combo name and retry", c.Name, c.ID)
		}
	}
	return ""
}

// onpremFindings reports each on-premises combo with a step the guard does
// not accept.
func onpremFindings(entry config.GatewayConfig, r Routes) []Finding {
	if len(entry.OnpremCombos) == 0 {
		return nil
	}
	if problem := invalidComboName(r.Combos); problem != "" {
		return []Finding{{"onprem", "", problem, true}}
	}
	var out []Finding
	j := newOnpremJudge(r.Nodes, r.conns, r.Combos)
	for _, name := range entry.OnpremCombos {
		found := false
		for _, c := range r.Combos {
			if c.Name != name {
				continue
			}
			found = true
			if p := j.checkCombo(c, anyList(c.raw["models"]), nil); p != nil {
				out = append(out, Finding{"onprem", name, "this combo is in onprem_combos, but its " + p.String() + ". " + p.next(), true})
			}
		}
		if !found {
			out = append(out, Finding{"onprem", name, "onprem_combos lists this name but the gateway has no combo by that name. Check dot ai gateway routes and correct onprem_combos", true})
		}
	}
	return out
}

// comboReaches reports whether from leads to the combo named to. seen holds
// combo names. Combos that share one are all followed.
func comboReaches(combos []Combo, from Combo, to string, seen map[string]bool) (bool, *stepProblem) {
	lists, p := onpremLists(from, anyList(from.raw["models"]))
	if p != nil {
		return false, p
	}
	for _, list := range lists {
		for _, step := range list.models {
			parsed, problem := readOnpremStep(step, combos)
			name := parsed.ref
			if problem != nil {
				if parsed.modelOnly {
					continue
				}
				problem.route = list.route
				return false, problem
			}
			if name == "" || seen[name] {
				continue
			}
			if name == to {
				return true, nil
			}
			seen[name] = true
			for _, c := range combos {
				if c.Name == name {
					if reached, p := comboReaches(combos, c, to, seen); reached || p != nil {
						if p != nil && p.dependency == "" {
							p.dependency = c.Name
						}
						return reached, p
					}
				}
			}
		}
	}
	return false, nil
}

// onpremGuard refuses a step it does not accept when the combo is in
// onprem_combos or an on-premises combo reaches it by reference.
func (m *Manager) onpremGuard(ctx context.Context, t Target, combos []Combo, combo Combo, models []any) error {
	if len(t.Entry.OnpremCombos) == 0 {
		return nil
	}
	if problem := invalidComboName(combos); problem != "" {
		return errors.New(problem)
	}
	guard := ""
	for _, c := range combos {
		if !slices.Contains(t.Entry.OnpremCombos, c.Name) {
			continue
		}
		if c.ID == combo.ID {
			guard = c.Name
			break
		}
		reached, p := comboReaches(combos, c, combo.Name, map[string]bool{})
		if p != nil {
			return fmt.Errorf("cannot check onprem_combos for %s: %s. %s", c.Name, p, p.next())
		}
		if reached {
			guard = c.Name
			break
		}
	}
	if guard == "" {
		return nil
	}
	// An existing explicit model object keeps its meaning. A new slash
	// target must not silently become a reference, even in an object list.
	existing := map[string]int{}
	for _, step := range anyList(combo.raw["models"]) {
		existing[targetOf(step)]++
	}
	for _, step := range models {
		target := targetOf(step)
		existing[target]--
		if existing[target] < 0 && strings.Contains(target, "/") && !strings.HasPrefix(target, "combo:") && slices.ContainsFunc(combos, func(c Combo) bool { return c.Name == target }) {
			return fmt.Errorf("target %s is not proven for onprem_combos: a combo has the same name. Use combo: before its name or a node ID from dot ai gateway routes", target)
		}
	}
	nodes, conns, err := m.nodesWithConns(ctx, t)
	if err != nil {
		return err
	}
	if p := newOnpremJudge(nodes, conns, combos).checkCombo(combo, models, nil); p != nil {
		return fmt.Errorf("combo %s was not changed: %s, and combo %s is in onprem_combos. %s", combo.label(), p, guard, p.next())
	}
	return nil
}

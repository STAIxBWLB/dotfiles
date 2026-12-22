package aigateway

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// This file guards the combos named by onprem_combos. It accepts a step only
// when it proves that OmniRoute 3.8.55 serves it from an on-premises node, and
// ports none of the release's alias or wildcard rules (spec #665). In
// getModelInfo (src/sse/services/model.ts) a node match comes before the alias
// tables and before stripModelPrefix, so neither is read here.

// stepProblem says why a step is not accepted. target is the refused step and
// cloud its cloud provider, "" when the step is only unproven.
type stepProblem struct {
	target, cloud, why string
}

func (p *stepProblem) String() string {
	if p.cloud != "" {
		return "target " + p.target + " is served by the cloud provider " + p.cloud
	}
	return "target " + p.target + " is not proven to be on-premises: " + p.why
}

// next names the way on, without a command built from the target.
func (p *stepProblem) next() string {
	if p.cloud != "" {
		return "Put cloud targets in a combo of their own"
	}
	return "Write each target as <node>/<model>, with a node prefix or ID shown by dot ai gateway routes"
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
	return onpremJudge{nodes, conns, combos, map[string]bool{}}
}

// combo judges the steps of the combo called name. path holds the combos that
// led here: a cycle proves nothing, and neither does an empty combo.
func (j onpremJudge) combo(name string, steps []any, path []string) *stepProblem {
	if slices.Contains(path, name) {
		return &stepProblem{target: "combo:" + name, why: "it refers back to itself"}
	}
	if len(steps) == 0 {
		return &stepProblem{target: "combo:" + name, why: "it has no targets"}
	}
	path = append(slices.Clone(path), name)
	for _, step := range steps {
		if ref, ok := j.reference(step); ok {
			if j.proven[ref] {
				continue
			}
			found := false
			for _, c := range j.combos {
				if c.Name != ref {
					continue
				}
				found = true
				if p := j.combo(ref, anyList(c.raw["models"]), path); p != nil {
					return p
				}
			}
			if !found {
				return &stepProblem{target: "combo:" + ref, why: "the gateway has no such combo"}
			}
			j.proven[ref] = true
			continue
		}
		if p := j.model(step); p != nil {
			return p
		}
	}
	return nil
}

// reference reads a step as a reference to another combo: a combo-ref step, or
// the name of an existing combo in a step that names neither a kind nor a
// provider (src/lib/combos/steps.ts normalizeComboStep). A combo name may hold
// a slash. In a string step the combo name comes first; in an object the part
// before the slash counts as a provider.
func (j onpremJudge) reference(step any) (string, bool) {
	name, _ := step.(string)
	if row, ok := step.(map[string]any); ok {
		if row["kind"] == "combo-ref" {
			return trimmed(row, "comboName"), true
		}
		if row["kind"] != nil || row["providerId"] != nil || row["provider"] != nil {
			return "", false
		}
		if name = trimmed(row, "model"); strings.Contains(name, "/") {
			return "", false
		}
	}
	name = strings.TrimSpace(name)
	known := slices.ContainsFunc(j.combos, func(c Combo) bool { return c.Name == name })
	return name, known && name != ""
}

// model accepts <node>/<model> only, where <node> has one reading and every
// provider field and connection pin agrees with it.
func (j onpremJudge) model(step any) *stepProblem {
	refuse := func(why string) *stepProblem {
		target := targetOf(step)
		if target == "" {
			target = "of an unknown shape"
		}
		return &stepProblem{target: target, why: why}
	}
	row, isRow := step.(map[string]any)
	id, isString := step.(string)
	if isRow {
		if kind := row["kind"]; kind != nil && kind != "model" {
			return refuse("it is not a plain model step")
		}
		if row["modelPattern"] != nil {
			return refuse("it is a wildcard")
		}
		id = trimmed(row, "model")
	} else if !isString {
		return refuse("it is not a plain model step")
	}
	prefix, model, ok := strings.Cut(strings.TrimSpace(id), "/")
	if prefix = strings.TrimSpace(prefix); ok && slices.Contains(config.CloudProviders, prefix) {
		return &stepProblem{target: id, cloud: prefix}
	}
	if !ok || strings.TrimSpace(model) == "" {
		return refuse("it names no node, so the gateway's aliases and model lists decide where it goes")
	}
	if strings.Contains(id, "*") {
		return refuse("it is a wildcard")
	}
	node, why := j.node(prefix)
	if why != "" {
		return refuse(why)
	}
	for _, field := range []string{"providerId", "provider"} {
		v := row[field]
		if v == nil {
			continue
		}
		name, _ := v.(string)
		if named, _ := j.node(strings.TrimSpace(name)); named != node {
			return refuse("its provider field does not name node " + node)
		}
	}
	var pins []any
	if v := row["connectionId"]; v != nil {
		pins = append(pins, v)
	}
	if v := row["allowedConnectionIds"]; v != nil {
		list, ok := v.([]any)
		if !ok {
			return refuse("its allowedConnectionIds is not a list")
		}
		pins = append(pins, list...)
	}
	for _, pin := range pins {
		if !slices.ContainsFunc(j.conns, func(c connection) bool { return c.ID == pin && c.Provider == node }) {
			return refuse("it is pinned to a connection that is not listed for node " + node)
		}
	}
	return nil
}

// node returns the ID of the one compatible node a provider name reads as.
func (j onpremJudge) node(name string) (string, string) {
	id, why := providerReading(name, j.nodes)
	if why != "" {
		return "", why
	}
	for _, n := range j.nodes {
		if n.ID != id {
			continue
		}
		// getModelInfo looks up nodes of these two types only.
		switch n.kind {
		case "openai-compatible", "anthropic-compatible":
			return id, ""
		case "":
			return "", "the gateway reports no type for node " + id
		}
		return "", "node " + id + " has type " + n.kind + ", which OmniRoute does not match by prefix"
	}
	return "", "provider " + name + " is built into OmniRoute and is no node"
}

func guarded(onprem []string, c Combo) bool {
	return slices.Contains(onprem, c.Name) || slices.Contains(onprem, c.ID)
}

// onpremFindings reports each on-premises combo with a step the guard does
// not accept.
func onpremFindings(entry config.GatewayConfig, r Routes) []Finding {
	var out []Finding
	j := newOnpremJudge(r.Nodes, r.conns, r.Combos)
	for _, c := range r.Combos {
		if !guarded(entry.OnpremCombos, c) {
			continue
		}
		if p := j.combo(c.Name, anyList(c.raw["models"]), nil); p != nil {
			out = append(out, Finding{"onprem", c.label(), "this combo is in onprem_combos, but its " + p.String() + ". " + p.next() + ". Change the targets with dot ai gateway combo set, or take the combo out of onprem_combos", true})
		}
	}
	return out
}

// comboReaches reports whether from leads to the combo named to. It follows
// every step that could be a reference, so it may only guard too much.
func comboReaches(combos []Combo, from Combo, to string, seen map[string]bool) bool {
	if seen[from.ID] {
		return false
	}
	seen[from.ID] = true
	for _, step := range anyList(from.raw["models"]) {
		name := strings.TrimPrefix(targetOf(step), "combo:")
		if name == to {
			return true
		}
		for _, c := range combos {
			if c.Name == name && comboReaches(combos, c, to, seen) {
				return true
			}
		}
	}
	return false
}

// onpremGuard refuses a step it does not accept when the combo is in
// onprem_combos or an on-premises combo reaches it by reference.
func (m *Manager) onpremGuard(ctx context.Context, t Target, combos []Combo, combo Combo, models []any) error {
	guard := ""
	for _, c := range combos {
		if guarded(t.Entry.OnpremCombos, c) && (c.ID == combo.ID || comboReaches(combos, c, combo.Name, map[string]bool{})) {
			guard = c.label()
			break
		}
	}
	if guard == "" {
		return nil
	}
	nodes, conns, err := m.nodesWithConns(ctx, t)
	if err != nil {
		return err
	}
	if p := newOnpremJudge(nodes, conns, combos).combo(combo.Name, models, nil); p != nil {
		return fmt.Errorf("combo %s was not changed: %s, and combo %s is in onprem_combos. %s", combo.label(), p, guard, p.next())
	}
	return nil
}

package aigateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
)

// ReplacementRequest describes one of the gateway migration commands.
type ReplacementRequest struct {
	Action, Old, New string
	DropFromCombos   bool
}

// ReplacementPlan keeps the original route state private. Operations contains
// only the fields needed to review the planned changes.
type ReplacementPlan struct {
	Operations   []WriteResult
	LocationKeys []string
	target       Target
	request      ReplacementRequest
	combos       []replacementCombo
}

type replacementCombo struct {
	before Combo
	after  []string
}

// ReplacementResult lists gateway writes attempted and the recovery snapshots
// created before them, including a write whose read-back failed.
type ReplacementResult struct {
	Writes []WriteResult
}

func (m *Manager) PlanReplacement(ctx context.Context, t Target, request ReplacementRequest) (ReplacementPlan, error) {
	plan := ReplacementPlan{target: t, request: request}
	switch request.Action {
	case "move":
		// Moving a gateway updates client references and its local definition.
		return plan, nil
	case "replace-server", "replace-model":
	default:
		return plan, errors.New("unknown gateway replacement. Choose replace-server, replace-model or move")
	}
	routes, err := m.Routes(ctx, t)
	if err != nil {
		return plan, err
	}
	var matches func(string) bool
	if request.Action == "replace-server" {
		var node Node
		for _, n := range routes.Nodes {
			if n.ID == request.Old {
				node = n
				break
			}
		}
		if node.ID == "" {
			return plan, fmt.Errorf("gateway has no node %s. Check its ID with dot ai gateway routes", request.Old)
		}
		matches = func(id string) bool { return routes.modelOnNode(id, node) }
		if node.Prefix != "" {
			plan.LocationKeys = append(plan.LocationKeys, node.Prefix)
		}
		for _, id := range routes.Models {
			if matches(id) {
				plan.LocationKeys = append(plan.LocationKeys, id)
			}
		}
		if !request.DropFromCombos {
			write, err := m.NodeSetURL(ctx, t, node.ID, request.New, true)
			if err != nil {
				return plan, err
			}
			plan.Operations = append(plan.Operations, write)
			return plan, nil
		}
	} else {
		if !validTarget(request.Old) || !validTarget(request.New) || request.Old == request.New {
			return plan, errors.New("replacement requires two distinct model IDs. Use IDs shown by dot ai gateway routes")
		}
		if !slices.Contains(routes.Models, request.New) {
			return plan, errors.New("replacement model is absent from the gateway catalog. Choose a model listed by dot ai gateway routes")
		}
		matches = func(id string) bool { return id == request.Old }
	}
	var emptied []string
	for _, combo := range routes.Combos {
		var after []string
		changed := false
		for _, id := range combo.Targets {
			if strings.HasPrefix(id, "combo:") || !matches(id) {
				after = append(after, id)
				continue
			}
			changed = true
			if !request.DropFromCombos {
				after = append(after, request.New)
			}
		}
		if !changed {
			continue
		}
		if len(combo.Targets) != len(anyList(combo.raw["models"])) {
			return plan, fmt.Errorf("combo %s has an unrecognized target. Review it in the OmniRoute dashboard before retrying", combo.ID)
		}
		if len(after) == 0 {
			label := combo.Name
			if label == "" {
				label = combo.ID
			}
			emptied = append(emptied, label)
			continue
		}
		plan.combos = append(plan.combos, replacementCombo{before: combo, after: after})
	}
	if len(emptied) > 0 {
		slices.Sort(emptied)
		return plan, fmt.Errorf("removing this node would leave these combos with no targets: %s. Add a replacement target with dot ai gateway combo set first", strings.Join(emptied, ", "))
	}
	for _, change := range plan.combos {
		write, err := m.comboSet(ctx, t, change.before.ID, change.after, true, change.before.raw, nil)
		if err != nil {
			return plan, err
		}
		plan.Operations = append(plan.Operations, write)
	}
	return plan, nil
}

func (r Routes) modelOnNode(id string, node Node) bool {
	if full := r.aliases[id]; full != "" {
		id = full
	}
	if r.providers[id] == node.ID {
		return true
	}
	prefix, _, qualified := strings.Cut(id, "/")
	return qualified && (prefix == node.ID || prefix == node.Prefix)
}

func (m *Manager) ApplyReplacement(ctx context.Context, plan ReplacementPlan) (ReplacementResult, error) {
	var result ReplacementResult
	if plan.request.Action == "move" {
		return result, nil
	}
	// Re-plan before writing any route. This also checks that a new combo
	// would not retain the removed node or lose its last target.
	fresh, err := m.PlanReplacement(ctx, plan.target, plan.request)
	if err != nil {
		return result, err
	}
	if !slices.EqualFunc(plan.Operations, fresh.Operations, sameReplacementOperation) || !reflect.DeepEqual(plan.combos, fresh.combos) ||
		!slices.Equal(plan.LocationKeys, fresh.LocationKeys) {
		return result, errors.New("gateway routes changed after planning. Rerun the replacement to review the current routes")
	}
	if plan.request.Action == "replace-server" && !plan.request.DropFromCombos {
		write, err := m.NodeSetURL(ctx, plan.target, plan.request.Old, plan.request.New, false)
		result.Writes = append(result.Writes, write)
		if err == nil && write.Test == "failed" {
			err = fmt.Errorf("the updated node failed a connection test. Check the replacement server or restore its prior URL from %s", write.Snapshot)
		}
		return result, err
	}
	for _, change := range plan.combos {
		write, err := m.comboSet(ctx, plan.target, change.before.ID, change.after, false, change.before.raw, nil)
		result.Writes = append(result.Writes, write)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func sameReplacementOperation(before, after WriteResult) bool {
	// Test observations can change without changing the route or its activation.
	for _, value := range []*any{&before.Before, &before.After, &after.Before, &after.After} {
		if node, ok := (*value).(Node); ok {
			node.LastTest, node.LastTestedAt = "", ""
			node.HealthCheckedAt, node.lastTestID = "", ""
			*value = node
		}
	}
	return reflect.DeepEqual(before, after)
}

// RecordReplacement stores only operation names and recovery paths, never
// the agent config bytes or HTTP payloads.
func (m *Manager) RecordReplacement(plan ReplacementPlan, backups []string, completed bool) (string, error) {
	return m.writeChangeRecord(changeRecordName(plan.request.Action), gatewayChangeRecord{
		Gateway: plan.target.Name, Action: plan.request.Action, Backups: backups, Completed: completed,
	})
}

type gatewayChangeRecord struct {
	Schema         string   `json:"schema"`
	Gateway        string   `json:"gateway"`
	Action         string   `json:"action"`
	Backups        []string `json:"backups"`
	Completed      bool     `json:"completed"`
	IncompleteStep string   `json:"incomplete_step,omitempty"`
}

func changeRecordName(action string) string {
	return time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + action + ".json"
}

func (m *Manager) writeChangeRecord(name string, change gatewayChangeRecord) (string, error) {
	path := filepath.Join(stateDir, "changes", name)
	change.Schema = "dot.ai.gateway.change/v1"
	data, err := json.MarshalIndent(change, "", "  ")
	if err != nil {
		return "", err
	}
	if err := m.replaceGatewayRecord(path, append(data, '\n')); err != nil {
		return "", fmt.Errorf("cannot write gateway change record. Check the changes directory and retry: %w", err)
	}
	return filepath.Join(m.home, path), nil
}

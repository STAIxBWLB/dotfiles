package aigateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

const backupDir = stateDir + "/backups"

// WriteResult describes one route write.
type WriteResult struct {
	Change   string   `json:"change"`
	Snapshot string   `json:"snapshot,omitempty"`
	DryRun   bool     `json:"dry_run"`
	Before   any      `json:"before,omitempty"`
	After    any      `json:"after,omitempty"`
	Test     string   `json:"test,omitempty"`
	Plan     []string `json:"plan,omitempty"`
}

// ReadBackError reports a write whose read-back differs from the intent.
type ReadBackError struct{ Snapshot, What string }

func (e *ReadBackError) Error() string {
	return fmt.Sprintf("read-back of %s does not match the requested change. Restore from snapshot %s and retry", e.What, e.Snapshot)
}

var secretKey = regexp.MustCompile(`(?i)key|token|secret|password|passwd|header|auth|credential|cookie`)

// redact removes every field whose name can hold a credential, recursively.
func redact(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if secretKey.MatchString(k) {
				continue
			}
			out[k] = redact(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = redact(val)
		}
		return out
	case string:
		if strings.Contains(x, "://") {
			return redactURL(x)
		}
	}
	return v
}

var changeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (m *Manager) snapshot(change string, objects any) (string, error) {
	// Bound the file name below the common 255-byte limit; the full IDs stay
	// in the snapshot content.
	label := strings.Trim(changeName.ReplaceAllString(change, "-"), "-")
	if len(label) > 120 {
		sum := sha256.Sum256([]byte(change))
		label = label[:100] + "-" + hex.EncodeToString(sum[:])[:16]
	}
	name := time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + label + ".json"
	path := filepath.Join(m.home, backupDir, name)
	data, err := json.MarshalIndent(map[string]any{"schema": "dot.ai.gateway.backup/v1", "change": change, "objects": redact(objects)}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := m.writeFile(path, append(data, '\n'), nil); err != nil {
		return "", err
	}
	return path, nil
}

func (m *Manager) nodeRaw(ctx context.Context, t Target, id string) (map[string]any, error) {
	rows, err := m.nodeRows(ctx, t)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if str(row, "id") == id {
			return row, nil
		}
	}
	return nil, fmt.Errorf("gateway has no node %s. Check the ID with dot ai gateway routes", id)
}

// TestNode tests each active provider connection of a node with
// POST /api/providers/{id}/test. It returns ok when one passes, failed when
// all fail, and unavailable when the node has no active connection or the
// test route cannot be reached.
func (m *Manager) TestNode(ctx context.Context, t Target, id string) string {
	conns, err := m.connections(ctx, t)
	if err != nil {
		return "unavailable"
	}
	result := "unavailable"
	for _, c := range conns {
		if c.Provider != id || !c.Active || c.ID == "" {
			continue
		}
		raw, err := m.api(ctx, t, http.MethodPost, "/api/providers/"+url.PathEscape(c.ID)+"/test", map[string]any{})
		var he *HTTPError
		switch {
		case errors.As(err, &he) && he.Status >= 400 && he.Status < 500 && he.Status != 404:
			result = "failed"
			continue
		case err != nil:
			continue
		}
		v, _ := raw.(map[string]any)
		if testPassed(v) {
			return "ok"
		}
		result = "failed"
	}
	return result
}

func testPassed(v map[string]any) bool {
	if v == nil || str(v, "error") != "" {
		return false
	}
	for _, key := range []string{"valid", "ok", "success", "healthy"} {
		if b, isBool := v[key].(bool); isBool {
			return b
		}
	}
	return false
}

// nodeUpdateFields are the fields 3.8.53's PUT /api/provider-nodes/{id}
// replaces. Each is copied from the stored node so the update keeps them.
var nodeUpdateFields = []string{"name", "prefix", "apiType", "baseUrl", "chatPath", "modelsPath", "customHeaders", "iconUrl", "dailyQuotaResetTimezone", "dailyQuotaResetHour"}

// NodeSetURL points a node at a new base URL.
func (m *Manager) NodeSetURL(ctx context.Context, t Target, id, raw string, dryRun bool) (WriteResult, error) {
	if err := validID("node", id); err != nil {
		return WriteResult{}, err
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return WriteResult{}, errors.New("invalid node url. Pass an absolute HTTP(S) URL without credentials, query or fragment")
	}
	return m.nodeWrite(ctx, t, id, "node-set-url-"+id, dryRun, raw, func(n Node) bool { return strings.TrimRight(n.BaseURL, "/") == strings.TrimRight(raw, "/") })
}

func (m *Manager) nodeWrite(ctx context.Context, t Target, id, change string, dryRun bool, baseURL string, applied func(Node) bool) (WriteResult, error) {
	res := WriteResult{Change: change, DryRun: dryRun}
	before, err := m.nodeRaw(ctx, t, id)
	if err != nil {
		return res, err
	}
	res.Before = nodeFrom(before, nil)
	body := map[string]any{}
	for _, field := range nodeUpdateFields {
		if v, ok := before[field]; ok && v != nil {
			body[field] = v
		}
	}
	body["baseUrl"] = baseURL
	if str(body, "name") == "" || str(body, "prefix") == "" {
		return res, fmt.Errorf("node %s has no name or prefix to keep. Check it in the OmniRoute dashboard", id)
	}
	res.Plan = []string{fmt.Sprintf("PUT /api/provider-nodes/%s baseUrl=%s", id, redactURL(baseURL))}
	if dryRun {
		return res, nil
	}
	if res.Snapshot, err = m.snapshot(change, map[string]any{"node": before}); err != nil {
		return res, err
	}
	if _, err := m.api(ctx, t, http.MethodPut, "/api/provider-nodes/"+url.PathEscape(id), body); err != nil {
		return res, fmt.Errorf("%w. Snapshot %s holds the prior state", err, res.Snapshot)
	}
	after, err := m.nodeRaw(ctx, t, id)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "node " + id}
	}
	node := nodeFrom(after, nil)
	res.After = node
	if !applied(node) || !sameExcept(before, after, "baseUrl", "updatedAt", "updated_at") {
		return res, &ReadBackError{res.Snapshot, "node " + id}
	}
	res.Test = m.TestNode(ctx, t, id)
	return res, nil
}

// ComboSet replaces a combo's ordered targets and keeps its other fields.
func (m *Manager) ComboSet(ctx context.Context, t Target, key string, targets []string, dryRun bool) (WriteResult, error) {
	res := WriteResult{Change: "combo-set-" + key, DryRun: dryRun}
	if err := validID("combo", key); err != nil {
		return res, err
	}
	if len(targets) == 0 {
		return res, errors.New("combo set needs at least one target. Pass the ordered targets")
	}
	for _, target := range targets {
		if !safeTarget.MatchString(target) {
			return res, errors.New("invalid combo target. Use a target shown by dot ai gateway routes")
		}
	}
	combos, err := m.combos(ctx, t)
	if err != nil {
		return res, err
	}
	combo, ok := findCombo(combos, key)
	if !ok {
		return res, fmt.Errorf("gateway has no combo %s. Check the name with dot ai gateway routes", key)
	}
	models := comboModels(combo.raw["models"], targets)
	for _, step := range models {
		if row, ok := step.(map[string]any); ok && str(row, "kind") == "provider-wildcard" {
			return res, errors.New("combo has a provider wildcard step, which the 3.8.53 PATCH route cannot accept back. Edit this combo in the OmniRoute dashboard")
		}
		if strings.Contains(targetOf(step), "*") {
			return res, errors.New("wildcard targets cannot be written through the 3.8.53 PATCH route. Edit this combo in the OmniRoute dashboard")
		}
	}
	res.Before, res.Plan = combo.Targets, []string{fmt.Sprintf("PATCH /api/combos/%s models=%s", combo.ID, strings.Join(targets, ","))}
	if dryRun {
		res.After = targets
		return res, nil
	}
	if res.Snapshot, err = m.snapshot(res.Change, map[string]any{"combo": combo.raw}); err != nil {
		return res, err
	}
	if _, err := m.api(ctx, t, http.MethodPatch, "/api/combos/"+url.PathEscape(combo.ID), map[string]any{"models": models}); err != nil {
		return res, fmt.Errorf("%w. Snapshot %s holds the prior state", err, res.Snapshot)
	}
	after, err := m.combos(ctx, t)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "combo " + key}
	}
	got, ok := findCombo(after, combo.ID)
	if !ok {
		return res, &ReadBackError{res.Snapshot, "combo " + key}
	}
	res.After = got.Targets
	if !slices.Equal(got.Targets, targets) || !sameExcept(combo.raw, got.raw, "models", "updatedAt", "updated_at", "computed_context_length", "computedContextLength") {
		return res, &ReadBackError{res.Snapshot, "combo " + key}
	}
	return res, nil
}

// safeTarget also admits combo:<name> references and provider wildcards.
var safeTarget = regexp.MustCompile(`^[A-Za-z0-9*][A-Za-z0-9._:/@*-]{0,199}$`)

// comboModels builds the complete ordered models array. Existing entries keep
// their object form and fields; new entries follow the combo's form.
func comboModels(current any, targets []string) []any {
	// Each existing step is reused once, in order, so steps that share a
	// target (one model on several connections) keep their own identity.
	existing := map[string][]any{}
	objects := false
	for _, item := range anyList(current) {
		if target := targetOf(item); target != "" {
			existing[target] = append(existing[target], item)
		}
		if _, ok := item.(map[string]any); ok {
			objects = true
		}
	}
	out := make([]any, 0, len(targets))
	for _, target := range targets {
		switch {
		case len(existing[target]) > 0:
			out = append(out, existing[target][0])
			existing[target] = existing[target][1:]
		case strings.HasPrefix(target, "combo:"):
			out = append(out, map[string]any{"kind": "combo-ref", "comboName": strings.TrimPrefix(target, "combo:")})
		case objects:
			out = append(out, map[string]any{"model": target})
		default:
			out = append(out, target)
		}
	}
	return out
}

func sameExcept(a, b map[string]any, skip ...string) bool {
	x, y := maps.Clone(a), maps.Clone(b)
	for _, key := range skip {
		delete(x, key)
		delete(y, key)
	}
	return reflect.DeepEqual(x, y)
}

// ModelAdd adds a manual model entry to a node's provider.
func (m *Manager) ModelAdd(ctx context.Context, t Target, node, model string, contextWindow int, dryRun bool) (WriteResult, error) {
	res := WriteResult{Change: "model-add-" + node + "-" + model, DryRun: dryRun}
	if err := validID("node", node); err != nil {
		return res, err
	}
	if err := validID("model", model); err != nil {
		return res, err
	}
	if contextWindow < 0 || contextWindow > 1<<53-1 {
		return res, errors.New("invalid --context. Pass a positive token count")
	}
	before, err := m.manualModels(ctx, t, node)
	if err != nil {
		return res, err
	}
	for _, row := range before {
		if str(row, "id") == model {
			return res, fmt.Errorf("model %s already exists on %s. Pick another ID or edit it in OmniRoute", model, node)
		}
	}
	// The body follows OmniRoute 3.8.53's own models add payload.
	body := map[string]any{"provider": node, "modelId": model, "source": "manual"}
	if contextWindow > 0 {
		body["max_input_tokens"] = contextWindow
	}
	res.Plan = []string{fmt.Sprintf("POST /api/provider-models provider=%s model=%s context=%d", node, model, contextWindow)}
	if dryRun {
		return res, nil
	}
	if res.Snapshot, err = m.snapshot(res.Change, map[string]any{"node": node, "manual_models": before}); err != nil {
		return res, err
	}
	if _, err := m.api(ctx, t, http.MethodPost, "/api/provider-models", body); err != nil {
		return res, fmt.Errorf("%w. Snapshot %s holds the prior state", err, res.Snapshot)
	}
	after, err := m.manualModels(ctx, t, node)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "model " + model}
	}
	found := false
	for _, row := range after {
		if str(row, "id") == model {
			found = true
			if contextWindow > 0 {
				if n, _ := row["inputTokenLimit"].(float64); int(n) != contextWindow {
					found = false
				}
			}
		}
	}
	if !found {
		return res, &ReadBackError{res.Snapshot, "model " + model}
	}
	res.After = model
	return res, nil
}

func (m *Manager) manualModels(ctx context.Context, t Target, node string) ([]map[string]any, error) {
	v, err := m.api(ctx, t, http.MethodGet, "/api/provider-models?"+url.Values{"provider": {node}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	return collection(v, "manual models", "models")
}

package aigateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// RoutesSchema names the routes report.
const RoutesSchema = "dot.ai.gateway.routes/v1"

// Node is one OmniRoute provider node. It never carries headers or keys.
type Node struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	Active   bool   `json:"active"`
	LastTest string `json:"last_test"`
}

// Combo is one routing combo with its ordered targets.
type Combo struct {
	ID      string   `json:"id"`
	Name    string   `json:"name,omitempty"`
	Targets []string `json:"targets"`
	raw     map[string]any
}

// Routes is the dot.ai.gateway.routes/v1 report.
type Routes struct {
	Schema  string   `json:"schema"`
	Gateway string   `json:"gateway"`
	Nodes   []Node   `json:"nodes"`
	Combos  []Combo  `json:"combos"`
	Models  []string `json:"models"`
}

// Target selects the gateway a route command manages.
type Target struct {
	Name  string
	Entry config.GatewayConfig
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,199}$`)

func validID(kind, id string) error {
	if !safeID.MatchString(id) {
		return fmt.Errorf("invalid %s ID. Use the ID shown by dot ai gateway routes", kind)
	}
	return nil
}

// omni runs the OmniRoute CLI against the selected gateway. Credentials reach
// it only through the inherited environment variables named below or the
// OmniRoute context, never through argv.
func (m *Manager) omni(ctx context.Context, t Target, args ...string) ([]byte, error) {
	bin := m.tooling.FindExecutable("omniroute")
	if bin == "" {
		return nil, errors.New("OmniRoute is not installed. Run dot ai gateway install and retry")
	}
	global := []string{"--output", "json", "--no-color"}
	if t.Entry.Context != "" {
		global = append(global, "--context", t.Entry.Context)
	} else {
		state, err := m.readState()
		if err != nil {
			return nil, err
		}
		if !state.RunsHere || state.Gateway != t.Name {
			return nil, errors.New("gateway runs on another host and has no OmniRoute context. Create one with omniroute connect --scope write and set ai.gateways.<name>.context")
		}
		origin, err := gatewayOrigin(t.Entry.URL)
		if err != nil {
			return nil, err
		}
		global = append(global, "--base-url", origin)
	}
	out, err := m.run(ctx, m.omniEnv(t), bin, append(global, args...)...)
	if err != nil && !errors.Is(err, context.Canceled) {
		err = errOmniFailed
	}
	return []byte(out), err
}

// errOmniFailed marks a nonzero OmniRoute exit; its output is never shown.
var errOmniFailed = errors.New("omniroute command failed")

func gatewayOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", errors.New("invalid gateway url. Check ai.gateways and retry")
	}
	return u.Scheme + "://" + u.Host, nil
}

func (m *Manager) omniEnv(t Target) []string {
	env := []string{"HOME=" + m.home, "PATH=" + os.Getenv("PATH"), "OMNIROUTE_NO_UPDATE_NOTIFIER=1"}
	for _, key := range []string{"OMNIROUTE_CLI_TOKEN", "OMNIROUTE_API_KEY", "XDG_CONFIG_HOME"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	if t.Entry.DataDir != "" {
		env = append(env, "DATA_DIR="+t.Entry.DataDir)
	}
	return env
}

func (m *Manager) omniJSON(ctx context.Context, t Target, what string, args ...string) (any, error) {
	out, err := m.omni(ctx, t, args...)
	if err != nil {
		if !errors.Is(err, errOmniFailed) {
			return nil, err
		}
		return nil, fmt.Errorf("omniroute could not read %s. Check the gateway context and its access scope, then retry", what)
	}
	var v any
	if json.Unmarshal(out, &v) != nil {
		return nil, fmt.Errorf("omniroute returned unreadable %s. Check the OmniRoute version and retry", what)
	}
	return v, nil
}

// list accepts a bare array or an object wrapping one.
func list(v any, keys ...string) []map[string]any {
	if obj, ok := v.(map[string]any); ok {
		for _, key := range append(keys, "items", "data") {
			if inner, ok := obj[key]; ok {
				return list(inner)
			}
		}
		return nil
	}
	arr, _ := v.([]any)
	rows := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if row, ok := item.(map[string]any); ok {
			rows = append(rows, row)
		}
	}
	return rows
}

func str(row map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := row[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func boolField(row map[string]any, fallback bool, keys ...string) bool {
	for _, key := range keys {
		switch v := row[key].(type) {
		case bool:
			return v
		case float64:
			return v != 0
		}
	}
	return fallback
}

func nodeFrom(row map[string]any) Node {
	n := Node{
		ID: str(row, "id"), Name: str(row, "name"), Prefix: str(row, "prefix"),
		BaseURL: redactURL(str(row, "baseUrl", "base_url")),
		Active:  boolField(row, true, "enabled", "isActive", "is_active", "active"),
	}
	n.LastTest = "unknown"
	if s := str(row, "lastTestStatus", "testStatus", "lastTest", "last_test"); s != "" {
		n.LastTest = s
	} else if _, ok := row["lastLatencyMs"].(float64); ok {
		n.LastTest = "ok"
	}
	return n
}

// redactURL drops userinfo and the query, which can carry credentials.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}

func comboFrom(row map[string]any) Combo {
	c := Combo{ID: str(row, "id"), Name: str(row, "name"), raw: row, Targets: []string{}}
	for _, item := range anyList(row["models"]) {
		if target := targetOf(item); target != "" {
			c.Targets = append(c.Targets, target)
		}
	}
	return c
}

func anyList(v any) []any { arr, _ := v.([]any); return arr }

func targetOf(item any) string {
	switch v := item.(type) {
	case string:
		return v
	case map[string]any:
		if name := str(v, "comboName", "combo"); name != "" {
			return "combo:" + name
		}
		if provider, pattern := str(v, "providerId"), str(v, "modelPattern"); provider != "" && pattern != "" {
			return provider + "/" + pattern
		}
		return str(v, "model", "id", "target")
	}
	return ""
}

func (m *Manager) nodes(ctx context.Context, t Target) ([]Node, error) {
	v, err := m.omniJSON(ctx, t, "provider nodes", "nodes", "list")
	if err != nil {
		return nil, err
	}
	var nodes []Node
	for _, row := range list(v, "nodes") {
		if n := nodeFrom(row); n.ID != "" {
			nodes = append(nodes, n)
		}
	}
	return nodes, nil
}

func (m *Manager) combos(ctx context.Context, t Target) ([]Combo, error) {
	v, err := m.omniJSON(ctx, t, "combos", "api", "combos", "get-api-combos")
	if err != nil {
		return nil, err
	}
	var combos []Combo
	for _, row := range list(v, "combos") {
		if c := comboFrom(row); c.ID != "" {
			combos = append(combos, c)
		}
	}
	return combos, nil
}

func (m *Manager) servedModels(ctx context.Context, t Target) ([]string, error) {
	v, err := m.omniJSON(ctx, t, "served models", "api", "models", "get-api-v1-models")
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, row := range list(v, "models") {
		if id := str(row, "id"); id != "" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// Routes reads nodes, combos and served model IDs.
func (m *Manager) Routes(ctx context.Context, t Target) (Routes, error) {
	r := Routes{Schema: RoutesSchema, Gateway: t.Name, Nodes: []Node{}, Combos: []Combo{}, Models: []string{}}
	nodes, err := m.nodes(ctx, t)
	if err != nil {
		return r, err
	}
	combos, err := m.combos(ctx, t)
	if err != nil {
		return r, err
	}
	models, err := m.servedModels(ctx, t)
	if err != nil {
		return r, err
	}
	r.Nodes = append(r.Nodes, nodes...)
	r.Combos = append(r.Combos, combos...)
	r.Models = append(r.Models, models...)
	return r, nil
}

func findCombo(combos []Combo, key string) (Combo, bool) {
	for _, c := range combos {
		if c.ID == key || c.Name == key {
			return c, true
		}
	}
	return Combo{}, false
}

// nodeForTarget maps a combo target such as "prefix/model" to its node.
func nodeForTarget(nodes []Node, target string) (Node, bool) {
	prefix, _, ok := strings.Cut(target, "/")
	if !ok {
		return Node{}, false
	}
	for _, n := range nodes {
		if n.Prefix == prefix || n.ID == prefix {
			return n, true
		}
	}
	return Node{}, false
}

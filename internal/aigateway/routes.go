package aigateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// RoutesSchema names the routes report.
const RoutesSchema = "dot.ai.gateway.routes/v1"

// Node is one OmniRoute provider node. It never carries headers or keys.
type Node struct {
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	Prefix       string `json:"prefix,omitempty"`
	BaseURL      string `json:"base_url,omitempty"`
	Active       bool   `json:"active"`
	LastTest     string `json:"last_test"`
	LastTestedAt string `json:"last_tested_at,omitempty"`
	// HealthCheckedAt qualifies LastTest only when this connection's
	// scheduled health check ran after its most recent test.
	HealthCheckedAt string `json:"health_checked_at,omitempty"`
	// unknown marks a node with no well-formed active connection but one
	// whose isActive is not a boolean: its routing state cannot be told.
	unknown bool
	// kind is the stored node type, "" when the gateway names none.
	kind       string
	lastTestID string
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
	// Providers lists the connections of built-in providers. A node's own
	// connections are reported through the node.
	Providers []ProviderConnection `json:"providers"`
	// aliases maps a configured catalog alias to its provider/model ID.
	aliases map[string]string
	// conns is the connection inventory read with the nodes. It is kept even
	// when a later route read fails, so doctor can still name connections.
	conns      []connection
	combosRead bool // Distinguish an empty inventory from an earlier read failure.
	// providers maps a listed provider/model ID to the catalog's provider
	// ID, which can differ from the target prefix (friendli vs friendliai).
	providers map[string]string
	// owners keeps every provider the catalog names for a listed ID, in
	// row order; doctor's combo check treats any disagreement as a veto.
	owners map[string][]string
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

// mgmtHTTP sends management requests. It uses no proxy or cookie jar and
// refuses redirects, so the bearer token never leaves the gateway origin.
var mgmtHTTP = &http.Client{
	Transport: &http.Transport{},
	Timeout:   30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

const maxResponse = 8 << 20

// api sends one management request to the gateway origin with the token from
// token_env and decodes the JSON response. It never runs the OmniRoute CLI.
func (m *Manager) api(ctx context.Context, t Target, method, path string, body any) (any, error) {
	return m.request(ctx, t, method, path, body, false)
}

// request sends one management request. With discard it checks only the
// status and closes the body unread, for probes whose content dot must not
// see or print.
func (m *Manager) request(ctx context.Context, t Target, method, path string, body any, discard bool) (any, error) {
	if t.Entry.TokenEnv == "" {
		return nil, fmt.Errorf("gateway %s has no token_env. Set ai.gateways.%s.token_env to the variable holding a scoped OmniRoute token", t.Name, t.Name)
	}
	token := os.Getenv(t.Entry.TokenEnv)
	if err := scopedToken(t.Entry.TokenEnv, token); err != nil {
		return nil, err
	}
	origin, err := gatewayOrigin(t.Entry.URL)
	if err != nil {
		return nil, err
	}
	if err := tokenTransportAllowed(t); err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, reader)
	if err != nil {
		return nil, fmt.Errorf("invalid gateway request %s %s. Check the ID and retry", method, pathOnly(path))
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := m.mgmtClient
	if client == nil {
		client = mgmtHTTP
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("gateway request %s %s failed to connect. Check that the gateway at %s is reachable", method, pathOnly(path), origin)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		hint := "Check the gateway and retry"
		switch {
		case res.StatusCode >= 300 && res.StatusCode < 400:
			hint = "Redirects are refused. Point ai.gateways.<name>.url at the gateway origin itself"
		case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
			hint = "Check that " + t.Entry.TokenEnv + " holds a token with the needed scope"
		case res.StatusCode == http.StatusNotFound:
			hint = "Check the ID with dot ai gateway routes"
		}
		return nil, &HTTPError{Method: method, Path: pathOnly(path), Status: res.StatusCode, hint: hint}
	}
	if discard {
		return nil, nil
	}
	var v any
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return nil, fmt.Errorf("gateway response to %s %s is unreadable or larger than 8 MiB. Check the gateway and retry", method, pathOnly(path))
	}
	if len(bytes.TrimSpace(data)) == 0 {
		// A read with no document must not pass for an empty object.
		if method == http.MethodGet {
			return nil, fmt.Errorf("gateway response to %s %s is empty. Check the gateway version and retry", method, pathOnly(path))
		}
		return map[string]any{}, nil
	}
	if json.Unmarshal(data, &v) != nil {
		return nil, fmt.Errorf("gateway response to %s %s is not JSON. Check the gateway version and retry", method, pathOnly(path))
	}
	return v, nil
}

// Preflight validates the transport and, when token_env is set, that the
// token is present, before status or doctor send any request.
// Cleartext HTTP to a non-loopback gateway needs allow_http whether or not
// a token is attached (#665), so the anonymous health probe is covered too.
func Preflight(t Target) error {
	if err := tokenTransportAllowed(t); err != nil {
		return err
	}
	if t.Entry.TokenEnv != "" {
		return scopedToken(t.Entry.TokenEnv, os.Getenv(t.Entry.TokenEnv))
	}
	return nil
}

// scopedToken accepts only a scoped OmniRoute access token (oma_ prefix,
// #665 Secrets), so an inference API key or another service's credential
// is never sent. Errors name the variable, never the value.
func scopedToken(env, token string) error {
	if token == "" {
		return fmt.Errorf("%s is empty. Export a scoped OmniRoute management token in %s and retry", env, env)
	}
	if !strings.HasPrefix(token, "oma_") {
		return fmt.Errorf("%s does not hold a scoped OmniRoute access token (oma_...). Mint one in the dashboard or with omniroute connect --scope write, export it in %s and retry", env, env)
	}
	return nil
}

// tokenTransportAllowed refuses, before any request, to send the bearer
// token in cleartext: it goes only to a loopback origin, an https origin, or
// a non-loopback http origin whose gateway sets allow_http: true.
func tokenTransportAllowed(t Target) error {
	u, err := url.Parse(t.Entry.URL)
	if err != nil {
		return errors.New("invalid gateway url. Check ai.gateways and retry")
	}
	if u.Scheme == "https" || t.Entry.AllowHTTP || isLoopbackHost(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("gateway %s uses plain HTTP to a non-loopback host, which would send the management token in cleartext. Use an https URL, or set ai.gateways.%s.allow_http: true to accept that risk", t.Name, t.Name)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// HTTPError is a non-2xx management response. It names no header or body.
type HTTPError struct {
	Method, Path string
	Status       int
	hint         string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("gateway request %s %s returned HTTP %d. %s", e.Method, e.Path, e.Status, e.hint)
}

func pathOnly(p string) string {
	path, _, _ := strings.Cut(p, "?")
	return path
}

func gatewayOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", errors.New("invalid gateway url. Check ai.gateways and retry")
	}
	return u.Scheme + "://" + u.Host, nil
}

// object requires a JSON object response.
func object(v any, what string) (map[string]any, error) {
	row, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("gateway returned an unexpected %s response. Check the gateway version and retry", what)
	}
	return row, nil
}

// collection requires an array, or an object wrapping one under a known key.
// A row that is not an object is refused, so a malformed inventory is never
// read as a smaller one; an empty array stays valid.
func collection(v any, what string, keys ...string) ([]map[string]any, error) {
	arr, ok := v.([]any)
	if obj, isObj := v.(map[string]any); isObj {
		for _, key := range append(keys, "items", "data") {
			if arr, ok = obj[key].([]any); ok {
				break
			}
		}
	}
	if ok {
		rows := list(arr)
		if len(rows) != len(arr) {
			return nil, fmt.Errorf("gateway returned a %s response with rows that are not objects. Check the gateway version and retry", what)
		}
		return rows, nil
	}
	return nil, fmt.Errorf("gateway returned an unexpected %s response. Check the gateway version and retry", what)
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

// nodeFrom derives a node's state from its provider connections: 3.8.53
// nodes carry no enabled flag, so a node is active when one of its
// connections is. The report shows the stored status of the most recently
// tested active connection, or considers all connections if none are active.
func nodeFrom(row map[string]any, conns []connection) Node {
	n := Node{
		ID: str(row, "id"), Name: str(row, "name"), Prefix: str(row, "prefix"),
		BaseURL: redactURL(str(row, "baseUrl", "base_url")), LastTest: "unknown", kind: str(row, "type"),
	}
	for _, c := range conns {
		if c.Provider != n.ID {
			continue
		}
		n.unknown = n.unknown || c.Malformed
		n.Active = n.Active || c.Active
	}
	if n.Active {
		n.unknown = false
	}
	var latest time.Time

	for _, c := range conns {
		if c.Provider != n.ID || (n.Active && !c.Active) {
			continue
		}
		tested, err := time.Parse(time.RFC3339Nano, c.Tested)
		if err != nil || c.Test == "" {
			continue
		}
		if n.LastTestedAt == "" || tested.After(latest) || (tested.Equal(latest) && c.ID < n.lastTestID) {
			latest, n.lastTestID = tested, c.ID
			n.LastTest, n.LastTestedAt = c.Test, c.Tested
			checked, err := time.Parse(time.RFC3339Nano, c.Checked)
			n.HealthCheckedAt = ""
			if err == nil && checked.After(tested) {
				n.HealthCheckedAt = c.Checked
			}
		}
	}
	return n
}

// UnknownActivation returns the nodes whose routing state cannot be told:
// no well-formed active connection, and one with a non-boolean isActive.
func (r Routes) UnknownActivation() []string {
	var ids []string
	for _, n := range r.Nodes {
		if n.unknown {
			ids = append(ids, n.ID)
		}
	}
	return ids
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
		if provider, pattern := str(v, "providerId", "provider"), str(v, "modelPattern"); provider != "" && pattern != "" {
			return provider + "/" + pattern
		}
		return str(v, "model", "id", "target")
	}
	return ""
}

// nodeRows pages through GET /api/provider-nodes and returns raw node rows.
func (m *Manager) nodeRows(ctx context.Context, t Target) ([]map[string]any, error) {
	var all []map[string]any
	for page := 0; page < 100; page++ {
		v, err := m.api(ctx, t, http.MethodGet, fmt.Sprintf("/api/provider-nodes?offset=%d&limit=%d", len(all), pageSize), nil)
		if err != nil {
			return nil, err
		}
		rows, err := collection(v, "provider nodes", "nodes")
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if str(row, "id") == "" {
				return nil, errors.New("gateway returned a provider node without an id. Check the gateway version and retry")
			}
		}
		all = append(all, rows...)
		// A bare array has no total; a two-value assertion keeps it from
		// panicking (OmniRoute may answer either shape).
		obj, _ := v.(map[string]any)
		total, hasTotal := obj["total"].(float64)
		// Without a total, only a short page ends the list.
		if len(rows) < pageSize || hasTotal && float64(len(all)) >= total {
			return all, nil
		}
	}
	return nil, errors.New("gateway lists more than 100 pages of provider nodes. Check the gateway")
}

const pageSize = 100

// connections reads provider connections. Only the provider, ID, active flag
// and test status are kept; credentials are never retained.
// connectionRows returns raw connection rows. Callers keep only redacted
// fields; a row can hold credentials.
func (m *Manager) connectionRows(ctx context.Context, t Target) ([]map[string]any, error) {
	v, err := m.api(ctx, t, http.MethodGet, "/api/providers", nil)
	if err != nil {
		return nil, err
	}
	rows, err := collection(v, "provider connections", "connections")
	if err != nil {
		return nil, err
	}
	// A row without id or provider cannot be matched to a node, so it would
	// drop out of snapshots, scope checks and doctor unnoticed.
	// A repeated id would make doctor --test POST one connection twice
	// and snapshots ambiguous, so the inventory is refused before any write.
	seen := map[string]bool{}
	for _, row := range rows {
		id := str(row, "id")
		if id == "" || str(row, "provider") == "" {
			return nil, errors.New("gateway returned a provider connection without an id or provider. Check the gateway version and retry")
		}
		if seen[id] {
			return nil, errors.New("gateway returned two provider connections with one id. Check the gateway version and its provider list in OmniRoute, then retry")
		}
		seen[id] = true
	}
	return rows, nil
}

func (m *Manager) connections(ctx context.Context, t Target) ([]connection, error) {
	rows, err := m.connectionRows(ctx, t)
	if err != nil {
		return nil, err
	}
	return connectionsFrom(rows), nil
}

// connectionsFrom keeps the order of rows.
func connectionsFrom(rows []map[string]any) []connection {
	out := make([]connection, 0, len(rows))
	for _, row := range rows {
		// Only a JSON boolean is an activation state; a string, null or
		// missing value leaves the row malformed and never active.
		active, wellFormed := activation(row)
		out = append(out, connection{ID: str(row, "id"), Provider: str(row, "provider"),
			// The list reply masks apiKey; only its presence is kept.
			Name: str(row, "name"), AuthType: str(row, "authType", "auth_type"), KeyPresent: str(row, "apiKey", "api_key") != "",
			lastError: str(row, "lastError", "last_error"),
			Active:    active, Malformed: !wellFormed, Test: str(row, "testStatus", "test_status"),
			// lastHealthCheckAt is a health check, not a test (3.8.55
			// chunks/85809.js); manual tests set lastTested (chunks/81901.js).
			Tested: str(row, "lastTested", "lastTestedAt", "last_tested"), Checked: str(row, "lastHealthCheckAt")})
	}
	return out
}

type connection struct {
	ID, Provider, Test string
	// Tested is when the last connection test ran (lastTested).
	Tested string
	// Checked is the last scheduled health check (lastHealthCheckAt), which
	// can rewrite testStatus without a test.
	Checked string
	Active  bool
	// Malformed marks a row whose isActive is not a JSON boolean.
	Malformed bool

	Name, AuthType string
	KeyPresent     bool
	// lastError is upstream text. It is matched for the credit signals and
	// never printed, logged or stored.
	lastError string
	// testNoCredit marks a fresh test that failed with the credit text, and
	// exhausted a credits_exhausted status read before that test, which a pass
	// may clear although it cannot see a balance. judge reads both.
	testNoCredit, exhausted bool
}

// activation reads isActive (or is_active) as a JSON boolean.
func activation(row map[string]any) (active, ok bool) {
	for _, key := range []string{"isActive", "is_active"} {
		if v, present := row[key]; present {
			b, isBool := v.(bool)
			return isBool && b, isBool
		}
	}
	return false, false
}

// nodesWithConns returns the nodes and the connection inventory they were
// derived from.
func (m *Manager) nodesWithConns(ctx context.Context, t Target) ([]Node, []connection, error) {
	rows, err := m.nodeRows(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	conns, err := m.connections(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	var nodes []Node
	for _, row := range rows {
		nodes = append(nodes, nodeFrom(row, conns))
	}
	return nodes, conns, nil
}

func (m *Manager) combos(ctx context.Context, t Target) ([]Combo, error) {
	v, err := m.api(ctx, t, http.MethodGet, "/api/combos", nil)
	if err != nil {
		return nil, err
	}
	rows, err := collection(v, "combos", "combos")
	if err != nil {
		return nil, err
	}
	var combos []Combo
	for _, row := range rows {
		c := comboFrom(row)
		if c.ID == "" {
			// Dropping it would hide its steps from the on-premises guard.
			return nil, errors.New("gateway returned a combo without an id. Check the gateway version and retry")
		}
		combos = append(combos, c)
	}
	return combos, nil
}

func (m *Manager) servedModels(ctx context.Context, t Target, nodes []Node) ([]string, map[string]string, map[string]string, map[string][]string, error) {
	// /api/v1/models can require an inference key; /api/models is the
	// management catalog the scoped token can read.
	v, err := m.api(ctx, t, http.MethodGet, "/api/models", nil)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	rows, err := collection(v, "listed models", "models")
	if err != nil {
		return nil, nil, nil, nil, err
	}
	aliases, providers, owners := map[string]string{}, map[string]string{}, map[string][]string{}
	// 3.8.53 lists {provider, model, fullModel, alias, available}. A model is
	// served under provider/model and, for a node, under its prefix too.
	prefix := map[string]string{}
	for _, n := range nodes {
		prefix[n.ID] = n.Prefix
	}
	var ids []string
	// own records a row's provider under every string that row lists, so a
	// check reads all of them whatever the row order. It resolves nothing.
	own := func(id, p string) {
		if id != "" && p != "" && !slices.Contains(owners[id], p) {
			owners[id] = append(owners[id], p)
		}
	}
	for _, row := range rows {
		// A row with available false is still listed; listing is what
		// routes and doctor report, not availability.
		if id := str(row, "fullModel", "id"); id != "" {
			ids = append(ids, id)
			if p := str(row, "provider"); p != "" {
				providers[id] = p
				own(id, p)
			}
		}
		// A configured alias is listed too; 3.8.55 falls back to the bare
		// model name, which is not an alias.
		if alias := str(row, "alias"); alias != "" && alias != str(row, "model") {
			ids = append(ids, alias)
			own(alias, str(row, "provider"))
			if full := str(row, "fullModel", "id"); full != "" {
				aliases[alias] = full
			}
		}
		provider, model := str(row, "provider"), str(row, "model")
		if p := prefix[provider]; p != "" && model != "" {
			ids = append(ids, p+"/"+model)
			own(p+"/"+model, provider)
		}
	}
	// /api/models omits manual provider models; read each node's list.
	for _, n := range nodes {
		manual, err := m.manualModels(ctx, t, n.ID)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		for _, row := range manual {
			id := str(row, "id")
			if id == "" {
				continue
			}
			ids = append(ids, n.ID+"/"+id)
			own(n.ID+"/"+id, n.ID)
			if n.Prefix != "" {
				ids = append(ids, n.Prefix+"/"+id)
				own(n.Prefix+"/"+id, n.ID)
			}
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), aliases, providers, owners, nil
}

// Routes reads nodes, combos and served model IDs.
func (m *Manager) Routes(ctx context.Context, t Target) (Routes, error) {
	r := Routes{Schema: RoutesSchema, Gateway: t.Name, Nodes: []Node{}, Combos: []Combo{}, Models: []string{}, Providers: []ProviderConnection{}}
	nodes, conns, err := m.nodesWithConns(ctx, t)
	if err != nil {
		return r, err
	}
	r.conns = conns
	r.Providers = append(r.Providers, providerConnections(nodes, conns)...)
	combos, err := m.combos(ctx, t)
	if err != nil {
		return r, err
	}
	// Nodes and combos read before a catalog failure are kept for the caller.
	r.Nodes = append(r.Nodes, nodes...)
	r.Combos = append(r.Combos, combos...)
	r.combosRead = true
	models, aliases, providers, owners, err := m.servedModels(ctx, t, nodes)
	if err != nil {
		return r, err
	}
	r.aliases, r.providers, r.owners = aliases, providers, owners
	r.Models = append(r.Models, models...)
	return r, nil
}

// selectCombo resolves a user selector: an exact ID first, else a name. It
// reports ambiguity when the key is one combo's ID and another's name.
func selectCombo(combos []Combo, key string) (Combo, bool, bool) {
	var byID, byName []Combo
	for _, c := range combos {
		if c.ID == key {
			byID = append(byID, c)
		}
		if c.Name == key {
			byName = append(byName, c)
		}
	}
	for _, n := range byName {
		if len(byID) > 0 && n.ID != byID[0].ID {
			return Combo{}, false, true
		}
	}
	switch {
	case len(byID) > 0:
		return byID[0], true, false
	case len(byName) == 1:
		return byName[0], true, false
	case len(byName) > 1:
		return Combo{}, false, true
	}
	return Combo{}, false, false
}

// comboByID matches an ID only, for drift and read-back checks.
func comboByID(combos []Combo, id string) (Combo, bool) {
	for _, c := range combos {
		if c.ID == id {
			return c, true
		}
	}
	return Combo{}, false
}

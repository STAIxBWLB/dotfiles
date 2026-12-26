package aigateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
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
	// ModelID is the exact upstream ID ModelAdd sends after removing
	// pasted prefixes. Planners need it without parsing the display text.
	ModelID string `json:"-"`
	// Connections lists the connections a node write also changes.
	Connections []string `json:"connections,omitempty"`
	// Notes reports accepted limits and side effects of an applied write.
	Notes []string `json:"notes,omitempty"`
	// LastProvider names the provider whose last connection was removed.
	LastProvider string `json:"-"`
	// ReadModels is the actual models array from a successful read-back.
	ReadModels any `json:"-"`
	// Unsettled marks a provider key whose test was skipped while an older
	// failing or exhausted status is stored.
	Unsettled bool `json:"-"`
}

// lastWriterWins is reported on every applied write: the management API has
// no compare-and-set, so an edit made between dot's re-check and its write
// is overwritten. The snapshot is the recovery path.
const lastWriterWins = "last writer wins: an edit made on the gateway between dot's re-check and this write, if any, was overwritten; the snapshot holds the state dot read"

// ReadBackError reports a write whose read-back differs from the intent.
// Cause, when set, is the read request that failed: a non-2xx read-back
// names its method, path and status rather than a mismatch.
type ReadBackError struct {
	Snapshot, What string
	Cause          error
}

func (e *ReadBackError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("read-back of %s failed: %v. The write may have applied; check it with dot ai gateway routes, and restore from snapshot %s if needed", e.What, e.Cause, e.Snapshot)
	}
	return fmt.Sprintf("read-back of %s does not match the requested change. Restore from snapshot %s and retry", e.What, e.Snapshot)
}

func (e *ReadBackError) Unwrap() error { return e.Cause }

// credentialKeys are the field names OmniRoute stores credentials under,
// matched case-insensitively without _ and -. The whole value is dropped, so
// an array or object under such a key (extraApiKeys, customHeaders) never
// reaches a file.
var credentialKeys = map[string]bool{
	"apikey": true, "apikeys": true, "extraapikeys": true, "key": true, "keys": true,
	"token": true, "tokens": true, "accesstoken": true, "refreshtoken": true, "idtoken": true,
	"sessiontoken": true, "secret": true, "secrets": true, "clientsecret": true,
	"password": true, "passwd": true, "header": true, "headers": true, "customheaders": true,
	"authorization": true, "auth": true, "credential": true, "credentials": true,
	"cookie": true, "cookies": true, "oauth": true, "privatekey": true,
}

// secretKey also catches other names ending in a credential word, singular
// or plural. Numeric limits such as inputTokenLimit are kept.
var secretKey = regexp.MustCompile(`(?i)(^|[_-]|[a-z])(api[_-]?keys?|keys?|tokens?|secrets?|passwords?|passwd|headers?|authorization|auth|credentials?|cookies?)$`)

func endpointKey(k string) bool {
	l := strings.ToLower(k)
	return strings.HasSuffix(l, "path") || strings.HasSuffix(l, "url") || strings.HasSuffix(l, "uri") || strings.HasSuffix(l, "endpoint")
}

func isCredentialKey(k string) bool {
	norm := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(k))
	return credentialKeys[norm] || secretKey.MatchString(k)
}

// opaqueKeys hold request templates whose field names are arbitrary, so a
// credential can sit under any key. Snapshots keep only that they exist.
var opaqueKeys = map[string]bool{"customjsonconfig": true, "customjson": true, "customjsonconfigjson": true}

// redact removes every field whose name can hold a credential, recursively.
func redact(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isCredentialKey(k) {
				continue
			}
			if opaqueKeys[strings.ToLower(k)] {
				if val != nil {
					out[k] = "(omitted: request template)"
				}
				continue
			}
			// Endpoint fields such as chatPath and modelsPath may be relative
			// and carry a credential in their query.
			if s, ok := val.(string); ok && endpointKey(k) {
				s, _, _ = strings.Cut(s, "#")
				s, _, _ = strings.Cut(s, "?")
				val = s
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
	case []map[string]any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = redact(val)
		}
		return out
	case map[string]map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = redact(val)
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

func (m *Manager) snapshot(t Target, change string, objects any) (string, error) {
	// Bound the file name below the common 255-byte limit; the full IDs stay
	// in the snapshot content.
	label := strings.Trim(changeName.ReplaceAllString(change, "-"), "-")
	if len(label) > 120 {
		sum := sha256.Sum256([]byte(change))
		label = label[:100] + "-" + hex.EncodeToString(sum[:])[:16]
	}
	name := time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + label + ".json"
	path := filepath.Join(m.home, backupDir, name)
	data, err := json.MarshalIndent(map[string]any{"schema": "dot.ai.gateway.backup/v1", "gateway": t.Name, "origin": snapshotOrigin(t), "change": change, "objects": redact(objects)}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := m.writeFile(path, append(data, '\n'), nil); err != nil {
		return "", err
	}
	return path, nil
}

// snapshotOrigin names the management origin a snapshot came from, without
// credentials, query or fragment.
func snapshotOrigin(t Target) string {
	origin, err := gatewayOrigin(t.Entry.URL)
	if err != nil {
		return ""
	}
	return redactURL(origin)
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

// TestNode tests active connections, restricted to allowed when non-nil.
func (m *Manager) TestNode(ctx context.Context, t Target, id string, allowed []string) (string, error) {
	result, _, _, err := m.testNode(ctx, t, id, allowed)
	return result, err
}

func (m *Manager) testNode(ctx context.Context, t Target, id string, allowed []string) (string, []string, []string, error) {
	conns, err := m.connections(ctx, t)
	if err != nil {
		return "unavailable", nil, nil, err
	}
	var tested []string
	failed := false
	reasons := make(map[string]string)
	covered := make(map[string]bool, len(allowed))
	for _, cid := range allowed {
		covered[cid] = false
	}
	var reqErr error
	for _, c := range conns {
		if c.Provider != id || c.ID == "" {
			continue
		}
		if allowed != nil {
			seen, ok := covered[c.ID]
			if !ok {
				if c.Malformed {
					reasons[c.ID] = "activation unknown after preflight"
				} else if c.Active {
					reasons[c.ID] = "became active after preflight"
				}
				continue
			}
			if seen {
				continue
			}
			covered[c.ID] = true
		}
		if c.Malformed {
			reqErr = errors.Join(reqErr, fmt.Errorf("connection %s has no boolean isActive after the change, so it could not be verified. Check it in OmniRoute and the gateway version", c.ID))
			continue
		}
		if !c.Active {
			if allowed != nil {
				reasons[c.ID] = "no longer active"
			}
			continue
		}
		raw, err := m.api(ctx, t, http.MethodPost, "/api/providers/"+url.PathEscape(c.ID)+"/test", map[string]any{})
		if err != nil {
			// Keep a definitive failure even if another test is refused.
			reqErr = errors.Join(reqErr, err)
			continue
		}
		v, _ := raw.(map[string]any)
		outcome, _ := testOutcome(v)
		switch outcome {
		case "ok", "failed":
			tested = append(tested, c.ID)
			failed = failed || outcome == "failed"
		default:
			if skippedByGateway, _ := v["skipped"].(bool); skippedByGateway {
				reasons[c.ID] = "gateway skipped the test"
			} else {
				reqErr = errors.Join(reqErr, fmt.Errorf("the test of connection %s returned no result OmniRoute 3.8.55 defines, so it could not be verified. Check the gateway version", c.ID))
			}
		}
	}
	for cid, seen := range covered {
		if !seen {
			reasons[cid] = "no longer listed on this node"
		}
	}
	var skipped []string
	for _, cid := range slices.Sorted(maps.Keys(reasons)) {
		skipped = append(skipped, cid+" ("+reasons[cid]+")")
	}
	switch {
	case failed:
		return "failed", skipped, tested, reqErr
	case reqErr != nil || len(tested) == 0:
		return "unavailable", skipped, tested, reqErr
	case len(skipped) > 0:
		return "partial", skipped, tested, nil
	default:
		return "ok", nil, tested, nil
	}
}

// testOutcome reads a connection test response. A skipped test, or one with
// no explicit result, did not run. credit reports a failed test whose error
// holds the exhausted-credit text; the text itself is never returned.
func testOutcome(v map[string]any) (outcome string, credit bool) {
	if v == nil {
		return "unavailable", false
	}
	if b, _ := v["skipped"].(bool); b {
		return "unavailable", false
	}
	// OmniRoute 3.8.55 answers a connection test with a boolean valid
	// (chunks/81901.js). ok, success or healthy alone is not a test result,
	// so such a reply is an unknown outcome, never a pass.
	if b, isBool := v["valid"].(bool); isBool {
		if b {
			return "ok", false
		}
		return "failed", creditText(str(v, "error"))
	}
	return "unavailable", false
}

// adminScopeProbe is a read-only GET the pinned release reserves for the
// admin scope. In omniroute 3.8.55, dist/.build/next/server/middleware.js
// (the scope classifier) returns "admin" for every method under
// /api/cli/tokens, and app/api/cli/tokens/route.js GET only lists tokens.
// The same classifier requires admin for any non-GET under /api/providers,
// so POST /api/providers/{id}/test needs admin while a node PUT needs write.
const adminScopeProbe = "/api/cli/tokens"

// ErrScopeRefused reports a token without the admin scope a connection test
// needs.
var ErrScopeRefused = errors.New("admin scope refused")

// checkTestScope confirms the token may run connection tests. Only the
// status is used: the response lists tokens, so its body is closed unread
// and nothing from it is printed.
func (m *Manager) checkTestScope(ctx context.Context, t Target) error {
	_, err := m.request(ctx, t, http.MethodGet, adminScopeProbe, nil, true)
	var he *HTTPError
	if errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
		return fmt.Errorf("%w: the token in %s cannot run connection tests (GET %s returned HTTP %d). Use a token with the admin scope", ErrScopeRefused, t.Entry.TokenEnv, adminScopeProbe, he.Status)
	}
	return err
}

// isRefused reports a 401 or 403 response.
func isRefused(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden)
}

// nodeUpdateFields are the fields 3.8.53's PUT /api/provider-nodes/{id}
// replaces. Each is copied from the stored node so the update keeps them.
//
// customHeaders is left out on purpose. In 3.8.55, when the body carries
// customHeaders the handler (app/api/provider-nodes/[id]/route.js, function
// u, headerUpdate) rewrites every attached connection's own headers with the
// node's set; when it is absent the node update keeps the stored headers
// (chunks/33400.js keeps custom_headers_json) and connections are untouched.
var nodeUpdateFields = []string{"name", "prefix", "apiType", "baseUrl", "chatPath", "modelsPath", "iconUrl", "dailyQuotaResetTimezone", "dailyQuotaResetHour"}

// NodeSetURL points a node at a new base URL.
func (m *Manager) NodeSetURL(ctx context.Context, t Target, id, raw string, dryRun bool) (WriteResult, error) {
	if err := validID("node", id); err != nil {
		return WriteResult{}, err
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || (u.Port() != "" && !validPort(u.Port())) || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return WriteResult{}, errors.New("invalid node url. Pass an absolute HTTP(S) URL without credentials, query or fragment")
	}
	return m.nodeWrite(ctx, t, id, "node-set-url-"+id, dryRun, raw, func(Node) bool { return true })
}

func (m *Manager) nodeWrite(ctx context.Context, t Target, id, change string, dryRun bool, baseURL string, applied func(Node) bool) (WriteResult, error) {
	res := WriteResult{Change: change, DryRun: dryRun}
	before, err := m.nodeRaw(ctx, t, id)
	if err != nil {
		return res, err
	}
	connRows, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, err
	}
	conns, err := m.connections(ctx, t)
	if err != nil {
		return res, err
	}
	res.Before = nodeFrom(before, conns)
	// OmniRoute 3.8.55 (app/api/provider-nodes/[id]/route.js, PUT) sends a
	// systemone-compatible node to a node-only update, so attached
	// connections would keep the old base URL.
	if str(before, "type") == "systemone-compatible" {
		return res, fmt.Errorf("node %s is a System One node, whose URL update leaves its connections on the old URL. Change the URL in the OmniRoute dashboard", id)
	}
	// The server stores an Anthropic-compatible URL without a trailing
	// /messages; compare and report the URL it will store.
	stored := normalizeNodeURL(str(before, "type"), id, baseURL)
	body := map[string]any{}
	for _, field := range nodeUpdateFields {
		if v, ok := before[field]; ok && v != nil {
			body[field] = v
		}
	}
	body["baseUrl"] = baseURL
	// Omitting customHeaders preserves headers only from 3.8.55 on. Earlier
	// releases (3.8.53 checked) store an omitted header set as null and copy
	// it over every attached connection's headers, so refuse before the PUT
	// when there is anything to lose and the running server (not the pin,
	// which may be ahead of it) is not shown to be 3.8.55 or later.
	// When the node has headers and every attached connection holds exactly
	// that set, resending it keeps all of them on any release: 3.8.53 copies
	// a supplied set to the node and its connections, 3.8.55 stores it.
	if headersInherited(before, connRows, id) {
		body["customHeaders"] = before["customHeaders"]
	} else if hasHeaders(before, connRows, id) {
		running, err := m.runningVersion(ctx, t)
		var he *HTTPError
		if errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
			return res, fmt.Errorf("node %s or one of its connections has custom headers, and this token cannot read the running OmniRoute version (GET /api/monitoring/health and /api/system/version both refused it), so dot cannot confirm the headers survive. Change the URL in the OmniRoute dashboard", id)
		}
		if running == "" || compareVersion(running, "3.8.55") < 0 {
			shown := running
			if shown == "" {
				shown = "of unknown version"
			}
			return res, fmt.Errorf("node %s or one of its connections has custom headers, which the running OmniRoute (%s) may erase on this update. Upgrade the gateway to 3.8.55 or later and restart it, or change the URL in the OmniRoute dashboard", id, shown)
		}
	}
	if str(body, "name") == "" || str(body, "prefix") == "" {
		return res, fmt.Errorf("node %s has no name or prefix to keep. Check it in the OmniRoute dashboard", id)
	}
	// The PUT also copies the base URL into providerSpecificData of every
	// attached connection (accepted limit 2).
	attached := map[string]map[string]any{}
	snapConns := []any{}
	for _, row := range connRows {
		if str(row, "provider") != id || str(row, "id") == "" {
			continue
		}
		psd, _ := row["providerSpecificData"].(map[string]any)
		attached[str(row, "id")] = psd
		res.Connections = append(res.Connections, str(row, "id"))
		snapConns = append(snapConns, map[string]any{"id": str(row, "id"), "providerSpecificData": psd})
	}
	slices.Sort(res.Connections)
	res.Plan = []string{fmt.Sprintf("PUT /api/provider-nodes/%s baseUrl=%s (stored as %s)", id, redactURL(baseURL), redactURL(stored))}
	if len(res.Connections) > 0 {
		res.Plan = append(res.Plan, "also sets providerSpecificData.baseUrl on connections "+strings.Join(res.Connections, ", "))
	}
	// The connection test after the PUT needs admin scope; check it before
	// anything is written so a write-scoped token cannot leave a half-done
	// change behind.
	// The decision uses the same rows as the snapshot and the drift check.
	covered := make([]string, 0) // A non-nil empty set authorizes no tests.
	for cid, row := range attachedRows(connRows, id) {
		// The same decoder as the post-PUT test: a malformed activation is
		// refused before any write, so no change is left half verified.
		active, ok := activation(row)
		if !ok {
			return res, fmt.Errorf("node %s was not changed: connection %s has no boolean isActive. Check it in OmniRoute and the gateway version", id, str(row, "id"))
		}
		if active {
			covered = append(covered, cid)
		}
	}
	if !dryRun && len(covered) > 0 {
		if err := m.checkTestScope(ctx, t); err != nil {
			return res, fmt.Errorf("node %s was not changed: %w", id, err)
		}
	}
	if dryRun {
		// The dry run shows the URL the server will store.
		preview := res.Before.(Node)
		preview.BaseURL = redactURL(stored)
		res.After = preview
		return res, nil
	}
	if res.Snapshot, err = m.snapshot(t, change, map[string]any{"node": before, "connections": snapConns}); err != nil {
		return res, err
	}
	// PUT replaces every editable field, so refuse when the node changed
	// since it was read: the body would undo that edit.
	current, err := m.nodeRaw(ctx, t, id)
	if err != nil {
		return res, err
	}
	if !reflect.DeepEqual(current, before) {
		return res, fmt.Errorf("node %s changed while dot was preparing the update. Rerun the command to use its current settings", id)
	}
	// The PUT rewrites providerSpecificData on every attached connection, so
	// refuse when one was added, removed or edited since it was read.
	nowRows, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, err
	}
	// Whole rows are compared, so an activation change (which decides
	// whether the admin scope check applies) also counts as drift.
	if !reflect.DeepEqual(attachedRows(nowRows, id), attachedRows(connRows, id)) {
		return res, fmt.Errorf("connections of node %s changed while dot was preparing the update. Rerun the command to use their current settings", id)
	}
	if _, err := m.api(ctx, t, http.MethodPut, "/api/provider-nodes/"+url.PathEscape(id), body); err != nil {
		return res, mutationError(err, res.Snapshot)
	}
	res.Notes = append(res.Notes, lastWriterWins)
	after, err := m.nodeRaw(ctx, t, id)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "node " + id, err}
	}
	afterConns, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "connections of node " + id, err}
	}
	if conns, err = m.connections(ctx, t); err != nil {
		return res, &ReadBackError{res.Snapshot, "connections of node " + id, err}
	}
	node := nodeFrom(after, conns)
	res.After = node
	if !applied(node) || str(after, "baseUrl") != stored ||
		!sameExcept(before, after, "baseUrl", "updatedAt", "updated_at") {
		return res, &ReadBackError{res.Snapshot, "node " + id, nil}
	}
	seen := map[string]bool{}
	for _, row := range afterConns {
		cid := str(row, "id")
		old, ok := attached[cid]
		if !ok || str(row, "provider") != id {
			continue
		}
		seen[cid] = true
		psd, _ := row["providerSpecificData"].(map[string]any)
		if str(psd, "baseUrl") != stored {
			return res, &ReadBackError{res.Snapshot, "connection " + cid + " providerSpecificData.baseUrl", nil}
		}
		if changed := changedKeys(old, psd, "baseUrl"); len(changed) > 0 {
			res.Notes = append(res.Notes, fmt.Sprintf("connection %s: providerSpecificData keys also changed: %s", cid, strings.Join(changed, ", ")))
		}
	}
	// Every snapshotted connection must still be attached after the PUT.
	for _, cid := range res.Connections {
		if !seen[cid] {
			return res, &ReadBackError{res.Snapshot, "connection " + cid + " (missing from the gateway after the write)", nil}
		}
	}
	// A failed test stays in res.Test; a refused test request still fails
	// the command so automation sees a nonzero exit.
	var skipped []string
	var tested []string
	res.Test, skipped, tested, err = m.testNode(ctx, t, id, covered)
	if slices.Contains(tested, node.lastTestID) {
		// The read-back preceded the fresh test. Preserve the original snapshot.
		node.HealthCheckedAt = ""
		res.After = node
	}
	if len(skipped) > 0 {
		res.Notes = append(res.Notes, "connection test coverage is incomplete. Skipped: "+strings.Join(skipped, ", ")+". Run dot ai gateway doctor --test --gateway "+t.Name+" with the same --gateway, --config and --home as this command")
	}
	if err != nil {
		return res, fmt.Errorf("node %s was updated (test result: %s), but a connection test could not run: %w. Snapshot %s holds the prior state", id, res.Test, err, res.Snapshot)
	}
	return res, nil
}

// Server rules for a stored node base URL, copied from the PUT handler of
// the pinned omniroute 3.8.55 package,
// dist/.build/next/server/app/api/provider-nodes/[id]/route.js (function t,
// "let A=..."): every URL is trimmed; an anthropic-compatible URL also loses
// one trailing "/" and then a trailing /messages with its query, and a
// Claude Code node (ID prefix "anthropic-compatible-cc-") also loses a /v<n>
// segment before it.
var (
	ccMessagesSuffix   = regexp.MustCompile(`(?i)/(?:v\d+/)?messages(?:\?[^#]*)?$`)
	anthMessagesSuffix = regexp.MustCompile(`(?i)/messages(?:\?[^#]*)?$`)
)

// mutationError reports a failed write request. A 4xx is a refusal the
// server answered before changing anything. Any other failure (5xx, lost
// connection, unreadable answer) is ambiguous: OmniRoute 3.8.55 can persist a
// node before a later step fails, so the operator compares before retrying.
func mutationError(err error, snapshot string) error {
	what := "the request failed"
	var he *HTTPError
	if errors.As(err, &he) {
		switch {
		case he.Status >= 400 && he.Status < 500:
			return fmt.Errorf("%w. Nothing was changed; snapshot %s holds the state dot read", err, snapshot)
		case he.Status >= 300 && he.Status < 400:
			return fmt.Errorf("%w. Verify the current state against snapshot %s before retrying", err, snapshot)
		default:
			what = fmt.Sprintf("%s %s returned HTTP %d", he.Method, he.Path, he.Status)
		}
	}
	return fmt.Errorf("gateway write result is uncertain: %s, and the change may be partly applied. Compare dot ai gateway routes with snapshot %s before running the command again", what, snapshot)
}

// hasHeaders reports custom headers on the node or an attached connection.
func hasHeaders(node map[string]any, rows []map[string]any, id string) bool {
	nonEmpty := func(v any) bool {
		m, ok := v.(map[string]any)
		return ok && len(m) > 0
	}
	if nonEmpty(node["customHeaders"]) {
		return true
	}
	for _, row := range attachedRows(rows, id) {
		if psd, _ := row["providerSpecificData"].(map[string]any); nonEmpty(psd["customHeaders"]) {
			return true
		}
	}
	return false
}

// headersInherited reports a nonempty node header set that every attached
// connection repeats exactly.
func headersInherited(node map[string]any, rows []map[string]any, id string) bool {
	h, ok := node["customHeaders"].(map[string]any)
	if !ok || len(h) == 0 {
		return false
	}
	for _, row := range attachedRows(rows, id) {
		psd, _ := row["providerSpecificData"].(map[string]any)
		if !reflect.DeepEqual(psd["customHeaders"], node["customHeaders"]) {
			return false
		}
	}
	return true
}

// attachedRows keys the connection rows of a node by ID.
func attachedRows(rows []map[string]any, node string) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, row := range rows {
		if str(row, "provider") == node && str(row, "id") != "" {
			out[str(row, "id")] = row
		}
	}
	return out
}

// normalizeNodeURL returns the base URL the server stores for raw.
func normalizeNodeURL(nodeType, id, raw string) string {
	s := strings.TrimSpace(raw)
	if nodeType != "anthropic-compatible" {
		return s
	}
	s = strings.TrimSuffix(s, "/")
	if strings.HasPrefix(id, "anthropic-compatible-cc-") {
		return ccMessagesSuffix.ReplaceAllString(s, "")
	}
	return anthMessagesSuffix.ReplaceAllString(s, "")
}

// changedKeys names keys whose values differ, skipping the given ones.
// Only names are returned: values can hold credentials.
func changedKeys(a, b map[string]any, skip ...string) []string {
	var keys []string
	seen := map[string]bool{}
	for _, m := range []map[string]any{a, b} {
		for k := range m {
			if seen[k] || slices.Contains(skip, k) {
				continue
			}
			seen[k] = true
			if !reflect.DeepEqual(a[k], b[k]) {
				keys = append(keys, k)
			}
		}
	}
	slices.Sort(keys)
	return keys
}

// ComboSet replaces a combo's ordered targets and keeps its other fields.
func (m *Manager) ComboSet(ctx context.Context, t Target, key string, targets []string, dryRun bool) (WriteResult, error) {
	return m.comboSet(ctx, t, key, targets, dryRun, nil, nil)
}

// ComboSetExpected applies the planned replacement only to the stored combo it saw.
func (m *Manager) ComboSetExpected(ctx context.Context, t Target, key string, targets []string, expected map[string]any) (WriteResult, error) {
	if expected == nil {
		return WriteResult{}, errors.New("missing expected combo. Plan the replacement again")
	}
	return m.comboSet(ctx, t, key, targets, false, expected, nil)
}

// ComboSetSteps sends stored steps instead of target names, with the same
// checks and read-back as ComboSet. Rollback uses it to restore a snapshot.
func (m *Manager) ComboSetSteps(ctx context.Context, t Target, key string, models []any, expected map[string]any) (WriteResult, error) {
	if len(models) == 0 {
		return WriteResult{}, errors.New("combo set needs at least one step. Pass the stored steps")
	}
	if expected == nil {
		return WriteResult{}, errors.New("missing expected combo. Read the combo again")
	}
	return m.comboSet(ctx, t, key, nil, false, expected, models)
}

func (m *Manager) comboSet(ctx context.Context, t Target, key string, targets []string, dryRun bool, expected map[string]any, given []any) (WriteResult, error) {
	res := WriteResult{Change: "combo-set-" + key, DryRun: dryRun}
	if !validName(key) {
		return res, errors.New("invalid combo name. Use a combo shown by dot ai gateway routes")
	}
	if given == nil {
		if len(targets) == 0 {
			return res, errors.New("combo set needs at least one target. Pass the ordered targets")
		}
		for _, target := range targets {
			if !validTarget(target) {
				return res, errors.New("invalid combo target. Use a target shown by dot ai gateway routes")
			}
		}
	}
	combos, err := m.combos(ctx, t)
	if err != nil {
		return res, err
	}
	combo, ok, ambiguous := selectCombo(combos, key)
	if ambiguous {
		return res, fmt.Errorf("combo %s matches more than one combo by ID or name. Pass the combo ID shown by dot ai gateway routes --json", key)
	}
	if !ok {
		return res, fmt.Errorf("gateway has no combo %s. Check the name with dot ai gateway routes", key)
	}
	if expected != nil && !reflect.DeepEqual(combo.raw, expected) {
		return res, fmt.Errorf("combo %s changed after planning. Rerun the replacement to review its current steps", key)
	}
	// A models-only PATCH keeps allowedProviders: 3.8.53 and 3.8.55
	// (app/api/combos/[id]/route.js) union step providers into it only when
	// the body sets overrideAllowedProviders true, which dot never sends.
	// Read-back still checks the field is unchanged.
	if given == nil {
		// OmniRoute 3.8.55 stores a bare target equal to a combo name as a
		// combo reference (chunks/6724.js), so normalize it the same way
		// before planning and verifying. An existing step with the same
		// target keeps its type and fields, so it is matched before any
		// inference. A bare name that is both a listed model and a combo,
		// with no existing step to settle it, is refused.
		targets = slices.Clone(targets)
		existing := map[string]bool{}
		for _, item := range anyList(combo.raw["models"]) {
			existing[targetOf(item)] = true
		}
		var listed []string
		for i, target := range targets {
			if existing[target] || strings.HasPrefix(target, "combo:") || strings.Contains(target, "/") {
				continue
			}
			if !slices.ContainsFunc(combos, func(c Combo) bool { return c.Name == target }) {
				continue
			}
			if listed == nil {
				r, err := m.Routes(ctx, t)
				if err != nil {
					return res, err
				}
				listed = append([]string{}, r.Models...)
			}
			if slices.Contains(listed, target) {
				return res, fmt.Errorf("combo target %s names both a listed model and a combo. Pass combo:%s for the combo, or the model as <prefix>/<model>", target, target)
			}
			targets[i] = "combo:" + target
		}
		if via := comboCycle(combos, combo.Name, targets); via != "" {
			return res, fmt.Errorf("combo %s would reference itself through combo:%s, which OmniRoute refuses. Remove that target and retry", key, via)
		}
	}
	var models []any
	if given != nil {
		models = given
		for _, step := range models {
			if _, ok := step.(map[string]any); !ok && !validTarget(targetOf(step)) {
				return res, errors.New("invalid stored combo step. Read the combo again")
			}
		}
		targets = make([]string, len(models))
		for i, step := range models {
			targets[i] = targetOf(step)
		}
	} else {
		models = comboModels(combo.raw["models"], targets)
	}
	for _, step := range models {
		if row, ok := step.(map[string]any); ok && str(row, "kind") == "provider-wildcard" {
			return res, errors.New("combo has a provider wildcard step, which the 3.8.53 PATCH route cannot accept back. Edit this combo in the OmniRoute dashboard")
		}
		if strings.Contains(targetOf(step), "*") {
			return res, errors.New("wildcard targets cannot be written through the 3.8.53 PATCH route. Edit this combo in the OmniRoute dashboard")
		}
	}
	if err := m.onpremGuard(ctx, t, combos, combo, models); err != nil {
		return res, err
	}
	res.Before, res.Plan = combo.Targets, []string{fmt.Sprintf("PATCH /api/combos/%s models=%s", combo.ID, strings.Join(targets, ","))}
	if dryRun {
		res.After = targets
		return res, nil
	}
	if res.Snapshot, err = m.snapshot(t, res.Change, map[string]any{"combo": combo.raw}); err != nil {
		return res, err
	}
	// The models array replaces the stored one, so refuse when the combo
	// changed since it was read: stale steps would undo that edit.
	fresh, err := m.combos(ctx, t)
	if err != nil {
		return res, err
	}
	if now, ok := comboByID(fresh, combo.ID); !ok || !reflect.DeepEqual(now.raw, combo.raw) {
		return res, fmt.Errorf("combo %s changed while dot was preparing the update. Rerun the command to use its current steps", key)
	}
	// Another combo may have changed since the first check: one a target
	// refers to, or an on-premises combo that now reaches this one.
	if err := m.onpremGuard(ctx, t, fresh, combo, models); err != nil {
		return res, err
	}
	if _, err := m.api(ctx, t, http.MethodPatch, "/api/combos/"+url.PathEscape(combo.ID), map[string]any{"models": models}); err != nil {
		return res, mutationError(err, res.Snapshot)
	}
	res.Notes = append(res.Notes, lastWriterWins)
	after, err := m.combos(ctx, t)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "combo " + key, err}
	}
	got, ok := comboByID(after, combo.ID)
	if !ok {
		return res, &ReadBackError{res.Snapshot, "combo " + key, nil}
	}
	res.ReadModels = got.raw["models"]
	res.After = got.Targets
	if !slices.Equal(got.Targets, targets) || !stepsKept(models, anyList(got.raw["models"])) ||
		!sameExcept(combo.raw, got.raw, "models", "routes", "updatedAt", "updated_at", "computed_context_length", "computedContextLength", "hiddenMembers") ||
		!routesKept(combo.raw["routes"], got.raw["routes"], models) {
		return res, &ReadBackError{res.Snapshot, "combo " + key, nil}
	}
	return res, nil
}

// routesKept checks the routes object after a models PATCH. OmniRoute 3.8.55
// (dist/.build/next/server/app/api/combos/[id]/route.js) mirrors the models
// into an existing routes.chat object; every other route field must stay.
func routesKept(before, after any, models []any) bool {
	b, bok := before.(map[string]any)
	a, aok := after.(map[string]any)
	if !bok || !aok {
		return reflect.DeepEqual(normalJSON(before), normalJSON(after))
	}
	bchat, bChatOK := b["chat"].(map[string]any)
	achat, aChatOK := a["chat"].(map[string]any)
	if !bChatOK {
		return reflect.DeepEqual(normalJSON(b), normalJSON(a))
	}
	if !aChatOK || !stepsKept(models, anyList(achat["models"])) || !sameExcept(bchat, achat, "models") {
		return false
	}
	// stepsKept skips string steps, so compare every mirrored target too.
	mirror := anyList(achat["models"])
	for i := range models {
		if targetOf(models[i]) != targetOf(mirror[i]) {
			return false
		}
	}
	return sameExcept(b, a, "chat")
}

// validName admits the combo names and targets OmniRoute accepts, including
// spaces and brackets. They travel only in a JSON body or an escaped path.
// validTarget allows the 300 characters OmniRoute 3.8.55 accepts for a
// combo step (chunks/1642.js), more than a combo name.
func validTarget(target string) bool {
	return target != "" && utf8.RuneCountInString(target) <= 300 && strings.TrimSpace(target) == target &&
		!strings.ContainsFunc(target, unicode.IsControl)
}

// comboCycle returns the referenced combo through which targets lead back to
// self, or "". 3.8.55 refuses a cycle with COMBO_005 on the PATCH
// (app/api/combos/[id]/route.js), so dot refuses it in the preview.
func comboCycle(combos []Combo, self string, targets []string) string {
	for _, target := range targets {
		name, ok := strings.CutPrefix(target, "combo:")
		if !ok {
			continue
		}
		seen := map[string]bool{}
		queue := []string{name}
		for len(queue) > 0 {
			n := queue[0]
			queue = queue[1:]
			if n == self {
				return name
			}
			if seen[n] {
				continue
			}
			seen[n] = true
			if c, ok := comboByName(combos, n); ok {
				for _, item := range anyList(c.raw["models"]) {
					if next, ok := strings.CutPrefix(targetOf(item), "combo:"); ok {
						queue = append(queue, next)
					}
				}
			}
		}
	}
	return ""
}

func validName(name string) bool {
	return name != "" && len(name) <= 200 && strings.TrimSpace(name) == name &&
		!strings.ContainsFunc(name, unicode.IsControl)
}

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
	// An absent field and a null one are the same stored state.
	for _, m := range []map[string]any{x, y} {
		for k, v := range m {
			if v == nil {
				delete(m, k)
			}
		}
	}
	return reflect.DeepEqual(x, y)
}

// ModelAdd adds a manual model entry to a node's provider.
func (m *Manager) ModelAdd(ctx context.Context, t Target, node, model string, contextWindow int, dryRun bool) (WriteResult, error) {
	res := WriteResult{DryRun: dryRun}
	if err := validID("node", node); err != nil {
		return res, err
	}
	if contextWindow < 0 || contextWindow > 1<<53-1 {
		return res, errors.New("invalid --context. Pass a positive token count")
	}
	// Strip a pasted node prefix before validating the bare model ID.
	nodeBefore, err := m.nodeRaw(ctx, t, node)
	if err != nil {
		return res, err
	}
	model = strings.TrimSpace(model)
	if prefix := str(nodeBefore, "prefix"); prefix != "" {
		for strings.HasPrefix(model, prefix+"/") {
			model = strings.TrimPrefix(model, prefix+"/")
		}
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return res, errors.New("model ID is empty after removing the node prefix. Pass the upstream model ID")
	}
	// OmniRoute 3.8.55 src/shared/validation/schemas/provider.ts
	// (providerModelMutationSchema) caps modelId at 240 UTF-16 code units.
	// Model IDs travel in JSON, so the node's URL-path rule does not apply.
	if !utf8.ValidString(model) || len(utf16.Encode([]rune(model))) > 240 || strings.ContainsFunc(model, unicode.IsControl) {
		return res, errors.New("invalid model ID. Pass an upstream model ID of at most 240 UTF-16 code units without control characters")
	}
	res.ModelID = model
	res.Change = "model-add-" + node + "-" + model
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
	if res.Snapshot, err = m.snapshot(t, res.Change, map[string]any{"node": node, "manual_models": before}); err != nil {
		return res, err
	}
	// Refuse when the model list changed since it was read: a model added
	// meanwhile could conflict with this one.
	fresh, err := m.manualModels(ctx, t, node)
	if err != nil {
		return res, err
	}
	if !reflect.DeepEqual(fresh, before) {
		return res, fmt.Errorf("models of node %s changed while dot was preparing the update. Rerun the command to check the current list", node)
	}
	// The model ID was derived from the node prefix, so the node must be
	// unchanged too.
	if nowNode, err := m.nodeRaw(ctx, t, node); err != nil {
		return res, err
	} else if !reflect.DeepEqual(nowNode, nodeBefore) {
		return res, fmt.Errorf("node %s changed while dot was preparing the update. Rerun the command to use its current prefix", node)
	}
	if _, err := m.api(ctx, t, http.MethodPost, "/api/provider-models", body); err != nil {
		return res, mutationError(err, res.Snapshot)
	}
	res.Notes = append(res.Notes, lastWriterWins)
	after, err := m.manualModels(ctx, t, node)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "model " + model, err}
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
		return res, &ReadBackError{res.Snapshot, "model " + model, nil}
	}
	res.ReadModels = after
	res.After = model
	return res, nil
}

// SnapshotCombo returns the stored combo steps of the first snapshot
// whose models digest equals want. Snapshots are redacted at write
// time, so a snapshot that dropped a credential field never matches
// the digest of the unredacted stored form.
func (m *Manager) SnapshotCombo(want string) ([]any, error) {
	if !strings.HasPrefix(want, "sha256:") || len(want) != 71 {
		return nil, errors.New("invalid snapshot digest. Read the journal again")
	}
	entries, err := os.ReadDir(filepath.Join(m.home, backupDir))
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.home, backupDir, entry.Name()))
		if err != nil {
			continue
		}
		var snap struct {
			Schema  string         `json:"schema"`
			Objects map[string]any `json:"objects"`
		}
		if json.Unmarshal(data, &snap) != nil || snap.Schema != "dot.ai.gateway.backup/v1" {
			continue
		}
		combo, ok := snap.Objects["combo"].(map[string]any)
		if !ok {
			continue
		}
		models, ok := combo["models"].([]any)
		if !ok {
			continue
		}
		if fmt.Sprintf("sha256:%x", sha256.Sum256(canonicalBytes(models))) == want {
			return models, nil
		}
	}
	return nil, errors.New("no snapshot with the stored steps")
}

// canonicalBytes encodes v the way aideploy.digest does: sorted keys,
// numbers preserved, trailing newline, so a snapshot's models digest
// can be compared with the journal's.
func canonicalBytes(v any) []byte {
	wire, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(wire))
	d.UseNumber()
	var normalized any
	if err := d.Decode(&normalized); err != nil {
		return nil
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if err := e.Encode(normalized); err != nil {
		return nil
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// ComboRaw returns the stored form of one combo, read with GET only.
func (m *Manager) ComboRaw(ctx context.Context, t Target, key string) (map[string]any, error) {
	combos, err := m.combos(ctx, t)
	if err != nil {
		return nil, err
	}
	combo, ok, ambiguous := selectCombo(combos, key)
	if ambiguous || !ok {
		return nil, fmt.Errorf("gateway has no unambiguous combo %s. Check the name with dot ai gateway routes", key)
	}
	return combo.raw, nil
}

// NodeState returns the stored node row and its manual models, read with
// GET only.
func (m *Manager) NodeState(ctx context.Context, t Target, node string) (map[string]any, []map[string]any, error) {
	row, err := m.nodeRaw(ctx, t, node)
	if err != nil {
		return nil, nil, err
	}
	models, err := m.manualModels(ctx, t, node)
	if err != nil {
		return nil, nil, err
	}
	return row, models, nil
}

func (m *Manager) manualModels(ctx context.Context, t Target, node string) ([]map[string]any, error) {
	v, err := m.api(ctx, t, http.MethodGet, "/api/provider-models?"+url.Values{"provider": {node}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	return collection(v, "manual models", "models")
}

// stepsKept reports whether every field dot sent for each step came back
// unchanged. The server may add fields of its own.
func stepsKept(sent, got []any) bool {
	if len(sent) != len(got) {
		return false
	}
	for i := range sent {
		want, isObj := sent[i].(map[string]any)
		if !isObj {
			continue
		}
		have, ok := got[i].(map[string]any)
		if !ok {
			return false
		}
		for k, v := range want {
			if !reflect.DeepEqual(normalJSON(v), normalJSON(have[k])) {
				return false
			}
		}
	}
	return true
}

func normalJSON(v any) any {
	data, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(data, &out)
	return out
}

// runningVersion asks the server which release it runs. OmniRoute 3.8.55
// returns it as "current" from GET /api/system/version
// (app/api/system/version/route.js). Any failure yields "", which callers
// treat as unknown.
// That handler uses the older isRequestAuthorized guard, so a scoped CLI
// token gets 401 there. The authenticated GET /api/monitoring/health
// (app/api/monitoring/health/route.js, requireManagementAuth) accepts the
// scoped token and returns "version", so it is asked first. The last error
// is returned so callers can say so.
// A value that is not exactly MAJOR.MINOR.PATCH counts as unknown.
func (m *Manager) runningVersion(ctx context.Context, t Target) (string, error) {
	var lastErr error
	for _, probe := range []struct{ path, key string }{{"/api/monitoring/health", "version"}, {"/api/system/version", "current"}} {
		v, err := m.api(ctx, t, http.MethodGet, probe.path, nil)
		if err != nil {
			lastErr = err
			continue
		}
		row, _ := v.(map[string]any)
		if s := strings.TrimPrefix(str(row, probe.key), "v"); semverCore.MatchString(s) {
			return s, nil
		}
	}
	return "", lastErr
}

var semverCore = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// ComboProof retains only field hashes for an interrupted combo write.
// OmniRoute can add fields, so a digest of the outgoing array alone
// cannot establish whether the planned steps survived.
type ComboProof []map[string]string

func fieldHash(v any) string {
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func PlannedSteps(raw map[string]any, targets []string) ComboProof {
	models := comboModels(raw["models"], targets)
	proof := make(ComboProof, len(models))
	for i, step := range models {
		if fields, ok := step.(map[string]any); ok {
			proof[i] = map[string]string{}
			for k, v := range fields {
				proof[i][fieldHash(k)] = fieldHash(v)
			}
		}
	}
	return proof
}

// Matches uses the same target and step checks as comboSet. Hash each
// field separately so that stepsKept can still test a subset of fields.
func (p ComboProof) Matches(raw map[string]any, targets []string) bool {
	got := anyList(raw["models"])
	if len(p) != len(got) || !slices.Equal(comboFrom(raw).Targets, targets) {
		return false
	}
	sent, read := make([]any, len(p)), make([]any, len(p))
	for i, fields := range p {
		if fields == nil {
			continue
		}
		row, ok := got[i].(map[string]any)
		if !ok {
			return false
		}
		want, have := map[string]any{}, map[string]any{}
		for k, h := range fields {
			want[k] = h
			have[k] = fieldHash(nil)
		}
		for k, v := range row {
			have[fieldHash(k)] = fieldHash(v)
		}
		sent[i], read[i] = want, have
	}
	return stepsKept(sent, read)
}

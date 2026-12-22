package aigateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// providerLabelKeys maps each provider dot registers to its location map key:
// the X-Omniroute-Provider value, which is the provider's catalog alias
// (omniroute 3.8.55, src/domain/omnirouteResponseMeta.ts and
// src/shared/constants/providers/apikey/frontier-labs.ts).
var providerLabelKeys = map[string]string{"anthropic": "anthropic", "openai": "openai"}

// ProviderLabelKey is the location map key of a provider's label.
func ProviderLabelKey(provider string) string { return providerLabelKeys[provider] }

func isCloudProvider(id string) bool { return slices.Contains(config.CloudProviders, id) }

// ProviderConnection is one built-in provider connection. It never carries a
// key, a masked key or the gateway's error text.
type ProviderConnection struct {
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	AuthType     string `json:"auth_type"`
	Active       bool   `json:"active"`
	LastTest     string `json:"last_test"`
	LastTestedAt string `json:"last_tested_at,omitempty"`
	KeyPresent   bool   `json:"key_present"`
	// unknown marks a row whose isActive is not a boolean.
	unknown bool
}

func (c connection) public() ProviderConnection {
	p := ProviderConnection{Name: c.Name, Provider: c.Provider, AuthType: c.AuthType, Active: c.Active,
		LastTest: c.Test, LastTestedAt: c.Tested, KeyPresent: c.KeyPresent, unknown: c.Malformed}
	if p.LastTest == "" {
		p.LastTest = "unknown"
	}
	return p
}

func providerConnections(nodes []Node, conns []connection) []ProviderConnection {
	var out []ProviderConnection
	for _, c := range conns {
		if !slices.ContainsFunc(nodes, func(n Node) bool { return n.ID == c.Provider }) {
			out = append(out, c.public())
		}
	}
	slices.SortStableFunc(out, func(a, b ProviderConnection) int {
		return strings.Compare(a.Provider+"\x00"+a.Name, b.Provider+"\x00"+b.Name)
	})
	return out
}

// UnknownProviders names provider connections whose activation is unreadable.
func (r Routes) UnknownProviders() []string {
	var names []string
	for _, p := range r.Providers {
		if p.unknown {
			names = append(names, p.Name+" ("+p.Provider+")")
		}
	}
	return names
}

// creditText matches the exhausted-credit error of a failed key test
// (omniroute 3.8.55, src/lib/providers/validation/anthropicFormat.ts).
func creditText(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "credit balance is too low") || strings.Contains(s, "credit_balance_too_low")
}

// creditsExhausted matches the status live traffic stores. It leaves the
// connection active (3.8.55, src/shared/utils/terminalStatus.ts).
func creditsExhausted(status string) bool { return strings.EqualFold(status, "credits_exhausted") }

// creditSignal reports a stored sign that the connection is out of credits.
func (c connection) creditSignal() bool {
	return isCloudProvider(c.Provider) && (creditsExhausted(c.Test) || failingStatus(c.Test) && creditText(c.lastError))
}

func creditDetail(id, provider string) string {
	return "connection " + id + " (" + provider + ") is out of credits. This is not a key failure. Add credits at the provider or wait for the next billing cycle"
}

// sharedNext names the ways past a bind refusal.
const sharedNext = "Set shared: true on the entry if every client of that gateway may spend the key's credits, or run the command on the machine where the gateway is enrolled and bound to loopback"

// providerBindProblem says why dot cannot show that only this machine reaches
// the gateway, or returns "". The cases are checked in the order issue #665
// gives.
func providerBindProblem(entry config.GatewayConfig, r Report) string {
	switch remote := remoteURL(entry); {
	case remote != "":
		return remote
	case r.BindLoopback == nil:
		return "dot could not read the bind address, because the gateway is not enrolled as a service on this machine"
	case *r.BindLoopback && atListener(entry.URL, r):
		if r.Service == "running" {
			return ""
		}
		// Another process may hold the port of a service that is not running.
		return "dot could not confirm that the service enrolled on this machine is running (status " + r.Service + "), so another process may answer at its address. Start it with dot ai gateway start"
	case *r.BindLoopback:
		return "the gateway URL points to a different listener than the service enrolled on this machine, which listens on " + net.JoinHostPort(r.Listen, r.port) + ", so its bind address is unproven. Correct url, or enroll the new address with dot ai gateway setup"
	}
	if _, err := netip.ParseAddr(r.Listen); err != nil {
		return "the gateway's bind address is empty or cannot be parsed, which counts as outside loopback"
	}
	return "the gateway is bound to " + r.Listen + ", which is outside loopback"
}

// atListener reports whether a URL names the enrolled port and address. Another
// port or address may reach a tunnel instead. The name localhost counts as the
// address of a loopback bind.
func atListener(raw string, r Report) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	if port == "" || port != r.port {
		return false
	}
	listen, listenErr := netip.ParseAddr(r.Listen)
	if strings.EqualFold(u.Hostname(), "localhost") {
		return listenErr == nil && listen.IsLoopback()
	}
	host, hostErr := netip.ParseAddr(u.Hostname())
	return hostErr == nil && listenErr == nil && host == listen
}

// remoteURL is the first bind case, which needs no status report.
func remoteURL(entry config.GatewayConfig) string {
	if u, err := url.Parse(entry.URL); err != nil || !isLoopbackHost(u.Hostname()) {
		return "the gateway URL is not loopback, so other machines may use the gateway"
	}
	return ""
}

func providerEntry(t Target, name string) (config.GatewayProvider, error) {
	p, ok := t.Entry.Providers[name]
	if !ok {
		return p, fmt.Errorf("gateway %s has no configured provider with that name. Add it under ai.gateways.%s.providers or select another gateway with --gateway", t.Name, t.Name)
	}
	// Config validation refuses these too; the write path does not rely on it.
	if !isCloudProvider(p.Provider) {
		return p, fmt.Errorf("the provider of this entry is not one dot registers. Set it to %s", strings.Join(config.CloudProviders, " or "))
	}
	return p, nil
}

// checkProviderScope runs before the key is read. Provider writes need the
// same admin scope as connection tests (see adminScopeProbe).
func (m *Manager) checkProviderScope(ctx context.Context, t Target) error {
	err := m.checkTestScope(ctx, t)
	if errors.Is(err, ErrScopeRefused) {
		return fmt.Errorf("%w: provider changes need a token with the admin scope, and the gateway refused the one in %s. Mint one with omniroute connect --scope admin, export it in %s and retry", ErrScopeRefused, t.Entry.TokenEnv, t.Entry.TokenEnv)
	}
	return err
}

// providerSnapshotFields is an allowlist: a connection row also holds a
// masked key and upstream error text, which must not reach a file.
var providerSnapshotFields = []string{"id", "provider", "name", "authType", "isActive", "priority", "globalPriority", "defaultModel", "testStatus", "lastTested", "createdAt", "updatedAt"}

func providerMetadata(rows []map[string]any) []any {
	out := []any{}
	for _, row := range rows {
		meta := map[string]any{}
		for _, field := range providerSnapshotFields {
			if v, ok := row[field]; ok && v != nil {
				meta[field] = v
			}
		}
		out = append(out, meta)
	}
	return out
}

func providerRows(rows []map[string]any, provider string) []map[string]any {
	return slices.DeleteFunc(slices.Clone(rows), func(row map[string]any) bool { return str(row, "provider") != provider })
}

// connectionNames maps each connection ID to its name.
func connectionNames(rows []map[string]any) map[string]string {
	names := map[string]string{}
	for _, row := range rows {
		names[str(row, "id")] = str(row, "name")
	}
	return names
}

// checkProviderBind refuses to send a key to a gateway that dot cannot show to
// be bound to loopback, unless the entry is shared. status reads the report the
// bind is judged from; a remote URL settles the question without it.
func checkProviderBind(t Target, p config.GatewayProvider, name string, status func() (Report, error)) error {
	if p.Shared {
		return nil
	}
	var report Report
	if remoteURL(t.Entry) == "" {
		var err error
		if report, err = status(); err != nil {
			return err
		}
	}
	if problem := providerBindProblem(t.Entry, report); problem != "" {
		return fmt.Errorf("the key of provider %s was not sent: %s. %s", name, problem, sharedNext)
	}
	return nil
}

// ProviderAdd registers a configured provider. The key goes only into the
// body of the create request. See checkProviderBind for status.
func (m *Manager) ProviderAdd(ctx context.Context, t Target, name string, status func() (Report, error), dryRun bool) (WriteResult, error) {
	res := WriteResult{Change: "provider-add-" + name, DryRun: dryRun}
	p, err := providerEntry(t, name)
	if err != nil {
		return res, err
	}
	if err := checkProviderBind(t, p, name, status); err != nil {
		return res, err
	}
	before, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, err
	}
	named := func(row map[string]any) bool { return str(row, "name") == name }
	exists := fmt.Errorf("the gateway already has a connection named %s. Use dot ai gateway provider rotate to replace its key, or pick another entry name", name)
	if slices.ContainsFunc(before, named) {
		return res, exists
	}
	res.Plan = []string{
		"POST /api/providers provider=" + p.Provider + " name=" + name + " (the key is read from its source and sent only in the body)",
		"POST /api/providers/{id}/test, then read the connection back",
	}
	if dryRun {
		return res, nil
	}
	if err := m.checkProviderScope(ctx, t); err != nil {
		return res, err
	}
	key, err := m.providerKey(ctx, p)
	if err != nil {
		return res, err
	}
	same := providerRows(before, p.Provider)
	if res.Snapshot, err = m.snapshot(t, res.Change, map[string]any{"connections": providerMetadata(same)}); err != nil {
		return res, err
	}
	// The gateway updates a same-named connection in place, so look again.
	now, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, err
	}
	if slices.ContainsFunc(now, named) {
		return res, exists
	}
	// The gateway may rename a connection that holds the same key, so the
	// snapshot must still name every connection of this provider.
	if !maps.Equal(connectionNames(same), connectionNames(providerRows(now, p.Provider))) {
		return res, fmt.Errorf("the %s connections changed while dot was preparing the request, so nothing was sent. Rerun the command to use their current state", p.Provider)
	}
	raw, err := m.api(ctx, t, http.MethodPost, "/api/providers", map[string]any{"provider": p.Provider, "name": name, "apiKey": key})
	if err != nil {
		return res, mutationError(err, res.Snapshot)
	}
	reply, _ := raw.(map[string]any)
	created, _ := reply["connection"].(map[string]any)
	id := str(created, "id")
	if validID("connection", id) != nil {
		return res, &ReadBackError{res.Snapshot, "provider " + name + " (the gateway returned no connection ID)", nil}
	}
	for _, row := range now {
		if str(row, "id") == id {
			res.Notes = append(res.Notes, fmt.Sprintf("the gateway reused an existing connection that holds this key. Its earlier name was %s and it is now %s", str(row, "name"), name))
		}
	}
	err = m.verifyProvider(ctx, t, id, name, p.Provider, &res)
	return res, err
}

// ProviderRotate replaces the key of a registered provider. The bind may have
// changed since add, so it is checked again before the new key is read.
func (m *Manager) ProviderRotate(ctx context.Context, t Target, name string, status func() (Report, error), dryRun bool) (WriteResult, error) {
	res := WriteResult{Change: "provider-rotate-" + name, DryRun: dryRun}
	p, err := providerEntry(t, name)
	if err != nil {
		return res, err
	}
	if err := checkProviderBind(t, p, name, status); err != nil {
		return res, err
	}
	row, err := m.providerRow(ctx, t, name, []string{p.Provider})
	if err != nil {
		return res, err
	}
	id := str(row, "id")
	res.Plan = []string{
		"PATCH /api/providers/" + id + " (the key is read from its source and sent only in the body)",
		"POST /api/providers/" + id + "/test, then read the connection back",
	}
	if dryRun {
		return res, nil
	}
	if err := m.checkProviderScope(ctx, t); err != nil {
		return res, err
	}
	key, err := m.providerKey(ctx, p)
	if err != nil {
		return res, err
	}
	if res.Snapshot, err = m.snapshotProvider(ctx, t, res.Change, row); err != nil {
		return res, err
	}
	if _, err := m.api(ctx, t, http.MethodPatch, "/api/providers/"+url.PathEscape(id), map[string]any{"apiKey": key}); err != nil {
		return res, mutationError(err, res.Snapshot)
	}
	err = m.verifyProvider(ctx, t, id, name, p.Provider, &res)
	return res, err
}

// ProviderRemove deletes a cloud API-key connection by name. The config entry
// may already be gone, so only the gateway has to know the name.
func (m *Manager) ProviderRemove(ctx context.Context, t Target, name string, dryRun bool) (WriteResult, error) {
	res := WriteResult{Change: "provider-remove-" + name, DryRun: dryRun}
	if !validName(name) {
		return res, errors.New("invalid provider name. Use a name shown by dot ai gateway routes")
	}
	providers := config.CloudProviders
	if p, ok := t.Entry.Providers[name]; ok {
		providers = []string{p.Provider}
	}
	row, err := m.providerRow(ctx, t, name, providers)
	if err != nil {
		return res, err
	}
	id := str(row, "id")
	res.Plan = []string{"DELETE /api/providers/" + id}
	if dryRun {
		return res, nil
	}
	if err := m.checkProviderScope(ctx, t); err != nil {
		return res, err
	}
	if res.Snapshot, err = m.snapshotProvider(ctx, t, res.Change, row); err != nil {
		return res, err
	}
	if _, err := m.api(ctx, t, http.MethodDelete, "/api/providers/"+url.PathEscape(id), nil); err != nil {
		return res, mutationError(err, res.Snapshot)
	}
	after, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, &ReadBackError{res.Snapshot, "provider " + name, err}
	}
	if slices.ContainsFunc(after, func(r map[string]any) bool { return str(r, "id") == id }) {
		return res, fmt.Errorf("provider %s is still on the gateway after the delete request. Check it with dot ai gateway routes and retry. Snapshot %s holds its metadata", name, res.Snapshot)
	}
	return res, nil
}

// providerRow finds the one API-key connection with this name.
func (m *Manager) providerRow(ctx context.Context, t Target, name string, providers []string) (map[string]any, error) {
	rows, err := m.connectionRows(ctx, t)
	if err != nil {
		return nil, err
	}
	var found []map[string]any
	for _, row := range rows {
		if str(row, "name") == name && slices.Contains(providers, str(row, "provider")) {
			found = append(found, row)
		}
	}
	switch {
	case len(found) == 0:
		return nil, fmt.Errorf("gateway %s has no %s connection named %s. Check the names with dot ai gateway routes, or register it with dot ai gateway provider add", t.Name, strings.Join(providers, " or "), name)
	case len(found) > 1:
		return nil, fmt.Errorf("gateway %s has more than one connection named %s. Rename or remove one in OmniRoute, then retry", t.Name, name)
	case str(found[0], "authType", "auth_type") != "apikey":
		return nil, fmt.Errorf("connection %s is not an API-key connection, so dot does not change it. Manage it in OmniRoute", name)
	}
	return found[0], validID("connection", str(found[0], "id"))
}

// snapshotProvider stores the connection's metadata, then refuses when the
// name no longer belongs to the same connection.
func (m *Manager) snapshotProvider(ctx context.Context, t Target, change string, row map[string]any) (string, error) {
	path, err := m.snapshot(t, change, map[string]any{"connections": providerMetadata([]map[string]any{row})})
	if err != nil {
		return "", err
	}
	now, err := m.providerRow(ctx, t, str(row, "name"), []string{str(row, "provider")})
	if err != nil {
		return path, err
	}
	if str(now, "id") != str(row, "id") {
		return path, errors.New("the provider connection changed while dot was preparing the update. Rerun the command to use its current state")
	}
	return path, nil
}

// verifyProvider tests a written connection and reads it back afterwards: a
// new connection is stored inactive, and a passing test activates it.
func (m *Manager) verifyProvider(ctx context.Context, t Target, id, name, provider string, res *WriteResult) error {
	raw, testErr := m.api(ctx, t, http.MethodPost, "/api/providers/"+url.PathEscape(id)+"/test", map[string]any{})
	reply, _ := raw.(map[string]any)
	outcome, noCredit := testOutcome(reply)
	res.Test = outcome
	conns, err := m.connections(ctx, t)
	if err != nil {
		return &ReadBackError{res.Snapshot, "provider " + name, err}
	}
	i := slices.IndexFunc(conns, func(c connection) bool { return c.ID == id })
	if i < 0 || conns[i].Name != name || conns[i].Provider != provider || conns[i].AuthType != "apikey" || !conns[i].KeyPresent {
		return &ReadBackError{res.Snapshot, "provider " + name, nil}
	}
	c := conns[i].public()
	res.After = c
	state := "inactive"
	if c.Active {
		state = "active"
	}
	stored := fmt.Sprintf("The connection is stored and %s (status %s)", state, c.LastTest)
	skipped, _ := reply["skipped"].(bool)
	switch {
	case testErr != nil:
		return fmt.Errorf("the key of provider %s was written, but its test has no result (%s). %s. Check it with dot ai gateway routes, then rerun the test with dot ai gateway provider rotate", name, testFailure(testErr), stored)
	case noCredit:
		return fmt.Errorf("the key of provider %s is out of credits, not a wrong key. %s. Add credits at the provider, then rerun the test with dot ai gateway provider rotate", name, stored)
	case outcome == "failed":
		return fmt.Errorf("the key of provider %s failed the gateway's test. %s. Check the key in its source, then run dot ai gateway provider rotate", name, stored)
	case !c.Active:
		return fmt.Errorf("provider %s is not active after its test. %s. Check it in OmniRoute, then run dot ai gateway provider rotate", name, stored)
	case skipped:
		res.Notes = append(res.Notes, "OmniRoute skipped the connection test, so the key is not verified. Run dot ai gateway doctor --test later")
	case outcome != "ok":
		return fmt.Errorf("the test of provider %s returned no result OmniRoute 3.8.55 defines. %s. Check the gateway version, then run dot ai gateway doctor --test", name, stored)
	}
	return nil
}

// providerFindings judges the connection inventory. conns is nil when no
// read succeeded, which the routes finding already reports.
func providerFindings(entry config.GatewayConfig, conns []connection) []Finding {
	if conns == nil {
		return nil
	}
	var out []Finding
	for _, c := range conns {
		if slices.Contains(config.SubscriptionProviders, c.Provider) {
			out = append(out, Finding{"provider", c.ID, "connection " + c.ID + " (" + c.Provider + ") is a subscription login, which must not run through a gateway. Remove it in OmniRoute and use an API-key provider", true})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(entry.Providers)) {
		provider := entry.Providers[name].Provider
		if !slices.ContainsFunc(conns, func(c connection) bool { return c.Name == name && c.Provider == provider }) {
			out = append(out, Finding{"provider", name, "configured " + provider + " provider is missing from the gateway. Register it with dot ai gateway provider add, or remove the entry from ai.gateways", true})
		}
	}
	return out
}

// onpremFindings reports cloud targets reachable from an on-premises combo.
func onpremFindings(entry config.GatewayConfig, r Routes, settings map[string]any, aliases func() (map[string]any, error)) []Finding {
	var out []Finding
	j := targetJudge{r: r, combos: r.Combos, aliases: aliases, settings: func() (map[string]any, error) {
		if settings == nil {
			return nil, errors.New("the gateway settings, which hold model aliases, could not be read")
		}
		return settings, nil
	}}
	for _, c := range r.Combos {
		if !guarded(entry.OnpremCombos, c) {
			continue
		}
		target, provider, err := j.steps(anyList(c.raw["models"]), map[string]bool{c.Name: true})
		if err != nil {
			out = append(out, Finding{"onprem", c.label(), "the targets of this on-premises combo could not be checked: " + err.Error() + ". Check the gateway and rerun doctor", true})
		} else if provider != "" {
			out = append(out, Finding{"onprem", c.label(), "this combo is in onprem_combos but its target " + target + " is served by the cloud provider " + provider + ". Remove the target with dot ai gateway combo set, or take the combo out of onprem_combos", true})
		}
	}
	return out
}

func guarded(onprem []string, c Combo) bool {
	return slices.Contains(onprem, c.Name) || slices.Contains(onprem, c.ID)
}

// comboReaches reports whether from leads to the combo named to, by a combo:
// reference or by its bare name, as targetJudge.steps follows them.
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

// onpremGuard refuses steps served by a cloud provider when the combo is in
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
	r, err := m.Routes(ctx, t)
	if err != nil {
		return err
	}
	j := targetJudge{r: r, combos: combos, aliases: m.dbAliases(ctx, t), settings: func() (map[string]any, error) {
		v, err := m.api(ctx, t, http.MethodGet, "/api/settings", nil)
		if err != nil {
			return nil, err
		}
		return object(v, "settings")
	}}
	target, provider, err := j.steps(models, map[string]bool{combo.Name: true})
	if err != nil {
		return fmt.Errorf("combo %s was not changed: its targets could not be checked against onprem_combos: %w", combo.label(), err)
	}
	if provider != "" {
		return fmt.Errorf("combo %s was not changed: target %s is served by the cloud provider %s, and combo %s is in onprem_combos. Put cloud targets in a combo of their own", combo.label(), target, provider, guard)
	}
	return nil
}

// targetJudge finds the cloud provider that serves a combo target, from the
// management reads and the routing rules of omniroute 3.8.55
// (open-sse/services/model.ts and src/sse/services/model.ts).
type targetJudge struct {
	r        Routes
	combos   []Combo
	settings func() (map[string]any, error)
	aliases  func() (map[string]any, error)
}

// dbAliases reads the aliases kept in OmniRoute's database, once and only when
// a bare ID needs them. /api/models does not list them.
func (m *Manager) dbAliases(ctx context.Context, t Target) func() (map[string]any, error) {
	return sync.OnceValues(func() (map[string]any, error) {
		v, err := m.api(ctx, t, http.MethodGet, "/api/models/alias", nil)
		if err != nil {
			return nil, err
		}
		row, err := object(v, "model alias")
		if err != nil {
			return nil, err
		}
		return object(row["aliases"], "model alias")
	})
}

func (j targetJudge) steps(steps []any, seen map[string]bool) (target, provider string, err error) {
	for _, step := range steps {
		id := targetOf(step)
		name, isRef := strings.CutPrefix(id, "combo:")
		// A step can keep its provider apart from a bare model ID.
		if row, ok := step.(map[string]any); ok && !isRef && !strings.Contains(id, "/") {
			if p := str(row, "providerId", "provider"); p != "" {
				id = p + "/" + id
			}
		}
		var nested []any
		if !seen[name] && (isRef || !strings.Contains(id, "/")) {
			for _, c := range j.combos {
				if c.Name == name {
					nested = append(nested, anyList(c.raw["models"])...)
				}
			}
		}
		if len(nested) > 0 {
			seen[name] = true
			if _, provider, err = j.steps(nested, seen); provider != "" || err != nil {
				return id, provider, err
			}
		}
		if isRef {
			continue
		}
		if provider, err = j.provider(id); provider != "" || err != nil {
			return id, provider, err
		}
	}
	return "", "", nil
}

// provider follows getModelInfo: nodes come first, then stripModelPrefix drops
// a prefix no node matched and resolves the rest again.
func (j targetJudge) provider(id string) (string, error) {
	prefix, rest, ok := strings.Cut(id, "/")
	if !ok {
		return j.core(id)
	}
	// A cloud prefix stays refused even where stripping could lead elsewhere.
	if p := j.qualified(id); p != "" || j.onNode(strings.TrimSpace(prefix)) {
		return p, nil
	}
	settings, err := j.settings()
	if err != nil {
		return "", err
	}
	if strip, _ := settings["stripModelPrefix"].(bool); strip {
		return j.core(rest)
	}
	return "", nil
}

// onNode reports whether a prefix selects a node. A node ID always does. A
// node prefix does not while a built-in provider of that name is active.
func (j targetJudge) onNode(prefix string) bool {
	return slices.ContainsFunc(j.r.Nodes, func(n Node) bool {
		return n.ID == prefix || n.Prefix == prefix && !j.active(prefix)
	})
}

// core follows getModelInfoCore, which knows neither nodes nor stripping.
func (j targetJudge) core(id string) (string, error) {
	if strings.Contains(id, "/") {
		return j.qualified(id), nil
	}
	// A client context tag such as [1m] is not part of the model ID.
	id, _, _ = strings.Cut(id, "[")
	settings, err := j.settings()
	if err != nil {
		return "", err
	}
	db, err := j.aliases()
	if err != nil {
		return "", err
	}
	targets := aliasTargets(db, settings, id)
	if len(targets) == 0 {
		return j.resolved(id), nil
	}
	for _, target := range targets {
		if p := j.resolved(target); p != "" {
			return p, nil
		}
	}
	return "", nil
}

// resolved judges an ID after the alias step, which runs only once.
func (j targetJudge) resolved(id string) string {
	if strings.Contains(id, "/") {
		return j.qualified(id)
	}
	// OmniRoute may route a bare ID to any provider that lists it.
	for _, p := range config.CloudProviders {
		if j.r.providers[p+"/"+id] == p {
			return p
		}
	}
	if slices.ContainsFunc(j.r.Models, func(m string) bool { return strings.HasSuffix(m, "/"+id) }) {
		return ""
	}
	// An ID no provider lists falls back on its name.
	switch lower := strings.ToLower(id); {
	case strings.HasPrefix(lower, "gpt-"), strings.HasPrefix(lower, "o1"), strings.HasPrefix(lower, "o3"):
		return "openai"
	case strings.HasPrefix(lower, "claude-") && j.active("anthropic"):
		return "anthropic"
	}
	return ""
}

func (j targetJudge) active(provider string) bool {
	return slices.ContainsFunc(j.r.conns, func(c connection) bool { return c.Provider == provider && (c.Active || c.Malformed) })
}

func (j targetJudge) qualified(id string) string {
	if p := j.r.providers[id]; isCloudProvider(p) {
		return p
	}
	prefix, _, _ := strings.Cut(id, "/")
	prefix = strings.TrimSpace(prefix)
	if !isCloudProvider(prefix) {
		return ""
	}
	// A legacy node keeps a built-in provider's prefix while that provider
	// has no active connection.
	if !j.active(prefix) && slices.ContainsFunc(j.r.Nodes, func(n Node) bool { return n.Prefix == prefix }) {
		return ""
	}
	return prefix
}

// aliasTargets resolves a bare ID through the alias map OmniRoute merges from
// its database, modelAliases and wildcardAliases, where the last value of a
// key wins (3.8.55, src/sse/services/model.ts getCombinedModelAliases). It
// leaves out the aliases OmniRoute derives itself, which only name Antigravity.
// An exact key comes first, then every key is ranked as a pattern. A tie goes
// to the earlier key, but a decoded JSON object keeps no order, so keys of one
// object that tie are all returned.
func aliasTargets(db, settings map[string]any, id string) []string {
	type alias struct {
		rank   int
		target string
	}
	merged := map[string]alias{}
	add := func(rank int, key, target string) {
		if old, ok := merged[key]; ok {
			rank = old.rank // an overwritten JavaScript key keeps its place
		}
		merged[key] = alias{rank, target}
	}
	exact := ""
	stored, _ := settings["modelAliases"].(map[string]any)
	for rank, aliases := range []map[string]any{db, stored} {
		for key, v := range aliases {
			target, _ := v.(string)
			add(rank, key, target)
			if key != id {
				continue
			}
			exact = target
			// Only an exact lookup reads the object form.
			if row, ok := v.(map[string]any); ok {
				if p, model := str(row, "provider"), str(row, "model"); p != "" && model != "" {
					exact = p + "/" + model
				}
			}
		}
	}
	for i, item := range anyList(settings["wildcardAliases"]) {
		row, _ := item.(map[string]any)
		pattern, isPattern := row["pattern"].(string)
		target, isTarget := row["target"].(string)
		if !isPattern || !isTarget {
			continue
		}
		add(2+i, pattern, target)
		if pattern == id {
			exact = target
		}
	}
	if exact != "" {
		return []string{exact}
	}
	var targets []string
	best, rank := 0, 0
	for key, a := range merged {
		if key == "" || a.target == "" {
			continue
		}
		pattern := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(key))
		if re, err := regexp.Compile("(?i)^" + pattern + "$"); err != nil || !re.MatchString(id) {
			continue
		}
		score := wildcardScore(key)
		switch {
		case targets == nil || score > best || score == best && a.rank < rank:
			targets, best, rank = []string{a.target}, score, a.rank
		case score == best && a.rank == rank:
			targets = append(targets, a.target)
		}
	}
	// OmniRoute ignores a pattern's target that names no provider.
	for i, target := range targets {
		if !strings.Contains(target, "/") {
			targets[i] = id
		}
	}
	return targets
}

// wildcardScore follows getSpecificity in wildcardRouter.ts.
func wildcardScore(pattern string) int {
	length := len([]rune(pattern))
	stars, marks := strings.Count(pattern, "*"), strings.Count(pattern, "?")
	literal := length - stars - marks - strings.Count(pattern, "/")
	return literal*10 - stars*50 - marks*5 + length
}

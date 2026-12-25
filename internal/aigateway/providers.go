package aigateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"unicode"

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

// terminalStatus matches the stored statuses that keep a connection out of
// routing until someone acts (3.8.55, src/shared/utils/terminalStatus.ts).
// credits_exhausted is in that set too and has its own rule.
func terminalStatus(status string) bool {
	switch strings.ToLower(status) {
	case "banned", "expired", "deactivated":
		return true
	}
	return false
}

type health int

const (
	healthUnknown      health = iota // no failure is known, and nothing was tested
	healthUnsettled                  // a test was asked for and gave no result
	healthPassing                    // the fresh test passed
	healthOutOfCredits               // reported, not failed (issue #665)
	healthFailing
)

type healthReason int

const (
	reasonNone healthReason = iota
	reasonMalformed
	reasonInactive
	reasonTerminal // a banned, expired or deactivated connection
	reasonTest     // the fresh test failed
	reasonStored   // another failing stored status
)

// verdict is the one judgement of a connection. noCredit names the credit
// cause, also on a connection that fails for another reason.
type verdict struct {
	health   health
	reason   healthReason
	noCredit bool
}

// judge combines the stored state of a connection, read after any test, with
// the outcome of its fresh test: ok, failed, unavailable (skipped), refused,
// error (no usable reply) or "" for none. The first matching rule wins. doctor,
// the combo check and the provider commands all use it and only word the result.
//
// verifyProvider has the one exception: add and rotate also fail when their
// test passed but error, failed or invalid is stored, because the test the
// gateway runs itself on creation may be stored last.
func (c connection) judge(fresh string) verdict {
	var noCredit bool
	if isCloudProvider(c.Provider) {
		exhausted := c.exhausted || creditsExhausted(c.Test)
		switch fresh {
		case "failed":
			noCredit = c.testNoCredit
		case "ok":
			// A pass cannot see a balance, so an exhausted status stays.
			noCredit = exhausted
		default:
			// A failed key test stores the status error with its text
			// (3.8.55, the /api/providers/[id]/test route). The text next to
			// any other status is a leftover.
			noCredit = exhausted || strings.EqualFold(c.Test, "error") && creditText(c.lastError)
		}
	}
	switch {
	case c.Malformed:
		return verdict{healthFailing, reasonMalformed, noCredit}
	case !c.Active:
		return verdict{healthFailing, reasonInactive, noCredit}
	case terminalStatus(c.Test):
		return verdict{healthFailing, reasonTerminal, noCredit}
	case noCredit:
		return verdict{healthOutOfCredits, reasonNone, true}
	case fresh == "failed":
		return verdict{healthFailing, reasonTest, false}
	case fresh == "ok":
		return verdict{healthPassing, reasonNone, false}
	case fresh == "unavailable":
		// A skipped test leaves an older result in place (issue #699).
		return verdict{healthUnsettled, reasonNone, false}
	case failingStatus(c.Test):
		return verdict{healthFailing, reasonStored, false}
	case fresh != "":
		return verdict{healthUnsettled, reasonNone, false}
	}
	return verdict{}
}

func creditDetail(id, provider string) string {
	return "connection " + id + " (" + provider + ") is out of credits. This is not a key failure. Add credits at the provider or wait for the next billing cycle"
}

// sharedNext is the way past every bind refusal. Each refusal names the step
// that settles its own case.
const sharedNext = "Or set shared: true on the entry if every client of that gateway may spend the key's credits"

// enrolledNext is the step when the gateway may run on another machine.
const enrolledNext = "Run the command on the machine where the gateway is enrolled and bound to loopback, with that address in url"

// providerBindProblem says why dot cannot show that only this machine reaches
// the gateway, or returns "". The cases are checked in the order issue #665
// gives.
func providerBindProblem(entry config.GatewayConfig, r Report) string {
	switch remote := remoteURL(entry); {
	case remote != "":
		return remote
	case r.BindLoopback == nil:
		return "dot could not read the bind address, because the gateway is not enrolled as a service on this machine. " + enrolledNext
	case r.pending:
		// The saved address is already the new one, but the process may not be.
		return "the last gateway setup or install did not finish, so the running service may still use an earlier bind address. Rerun dot ai gateway setup"
	case r.Service != "running":
		// Another process may hold the port of a service that is not running.
		return "the service enrolled on this machine is not shown as running (state " + r.Service + "), so another process may answer at its address. Start it with dot ai gateway start"
	case *r.BindLoopback && atListener(entry.URL, r):
		return listenerProblem(r)
	case *r.BindLoopback:
		// Setup would not help here: it never changes url.
		enrolled := net.JoinHostPort(r.Listen, r.port)
		if u, err := url.Parse(entry.URL); err == nil && strings.EqualFold(u.Hostname(), "localhost") {
			return "the gateway URL uses the name localhost, which can lead to another process than the service enrolled on this machine. Set the address and port in url to " + enrolled
		}
		return "the gateway URL points to a different listener than the service enrolled on this machine. Set the address and port in url to " + enrolled
	}
	const next = ". Enroll it on loopback with dot ai gateway setup --listen 127.0.0.1"
	if _, err := netip.ParseAddr(r.Listen); err != nil {
		return "the gateway's bind address is empty or cannot be parsed, which counts as outside loopback" + next
	}
	return "the gateway is bound to " + r.Listen + ", which is outside loopback" + next
}

// listenerProblem says how the sockets on the enrolled port differ from the
// saved loopback address, or returns "".
func listenerProblem(r Report) string {
	const next = ". Remove what overrides the bind address, such as a systemd drop-in or an edited service file, and rerun dot ai gateway setup"
	if !r.listenersRead {
		return "dot could not read which addresses listen on the enrolled port " + r.port + " (from /proc/net/tcp on Linux, /usr/sbin/lsof on macOS), so the running service may use another bind address than the saved one. Make that list readable and retry"
	}
	if len(r.listeners) == 0 {
		return "dot found no listener on the enrolled port " + r.port + ", so the running service may use another port. Retry if the gateway is still starting" + next
	}
	for _, addr := range r.listeners {
		if !addr.IsLoopback() {
			return "a listener on the enrolled port " + r.port + " uses the address " + addr.String() + ", which is outside loopback, although the saved bind address is " + r.Listen + next
		}
	}
	saved, err := netip.ParseAddr(r.Listen)
	if err != nil || !slices.Contains(r.listeners, saved.Unmap()) {
		return "the listener on the enrolled port " + r.port + " uses the address " + r.listeners[0].String() + ", not the saved bind address " + r.Listen + next
	}
	return ""
}

// atListener reports whether a URL names the enrolled address and port. Another
// port or address may reach a tunnel instead. The name localhost never counts:
// it can resolve to another loopback address, where a different process may
// hold the same port and would receive the key.
func atListener(raw string, r Report) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	listen, listenErr := netip.ParseAddr(r.Listen)
	host, hostErr := netip.ParseAddr(u.Hostname())
	return port != "" && plainPort(port) == plainPort(r.port) && hostErr == nil && listenErr == nil && host == listen
}

// remoteURL is the first bind case, which needs no status report.
func remoteURL(entry config.GatewayConfig) string {
	if u, err := url.Parse(entry.URL); err != nil || !isLoopbackHost(u.Hostname()) {
		return "the gateway URL is not loopback, so other machines may use the gateway. " + enrolledNext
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
// masked key, upstream error text and providerSpecificData, which can carry
// credentials. None of them may reach a file.
var providerSnapshotFields = []string{"id", "provider", "name", "authType", "isActive", "priority", "globalPriority", "defaultModel", "testStatus", "lastTested", "lastTestedAt", "createdAt", "updatedAt",
	"group", "maxConcurrent", "proxyEnabled", "perKeyProxyEnabled",
	// The other spelling of the same fields, which the readers here accept too.
	"auth_type", "is_active", "global_priority", "default_model", "test_status", "last_tested", "created_at", "updated_at",
	"max_concurrent", "proxy_enabled", "per_key_proxy_enabled"}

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

// sameProviderRows reports whether two reads hold the same connections with
// the same metadata, in any order. updatedAt is part of it, and so is the
// masked key, which is compared but never stored.
func sameProviderRows(a, b []map[string]any) bool {
	byID := func(rows []map[string]any) map[string]any {
		out := map[string]any{}
		for i, meta := range providerMetadata(rows) {
			out[str(rows[i], "id")] = []any{meta, rows[i]["apiKey"], rows[i]["api_key"]}
		}
		return out
	}
	return reflect.DeepEqual(byID(a), byID(b))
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

// holdProviderBind keeps gateway service changes out until release is called,
// and checks the bind again: reading the key can wait for a person, and the
// listener can change in that time. A shared entry accepts any bind, but a
// restart between its write and its test would still leave the result unknown.
// One request needs no maintenance admission, which a busy machine defers.
func (m *Manager) holdProviderBind(t Target, p config.GatewayProvider, name string, status func() (Report, error)) (func(), error) {
	release, err := m.lockChange()
	if err != nil {
		return nil, err
	}
	if err := checkProviderBind(t, p, name, status); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// holdsKey reports whether a listed connection shows this key. 3.8.55 lists the
// first eight characters, four asterisks and the last four
// (src/shared/utils/apiKeyMask.ts, maskStoredApiKey), or the whole key when
// ALLOW_API_KEY_REVEAL is on. Two keys can share a mask, which only means a
// refusal. The gateway trims both keys before it compares them
// (src/lib/db/providers.ts, createProviderConnection) but lists the stored one
// as it is, so a listed key with white space at an edge is compared by the
// characters that are left on each side of the mask. White space around a short
// key can show on both sides of either part.
func holdsKey(row map[string]any, key string) bool {
	if auth := str(row, "authType", "auth_type"); auth != "" && auth != "apikey" {
		return false
	}
	// providerKey accepts ASCII only, so bytes and JavaScript characters agree.
	mask := key[:min(8, len(key))] + "****" + key[max(0, len(key)-4):]
	edge := func(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' }
	return slices.ContainsFunc([]string{"apiKey", "api_key"}, func(field string) bool {
		shown := str(row, field)
		trimmed := strings.TrimFunc(shown, edge)
		if trimmed == shown {
			return shown != "" && (shown == key || shown == mask)
		}
		head, tail, masked := strings.Cut(shown, "****")
		return trimmed == key || masked && strings.HasPrefix(key, strings.TrimFunc(head, edge)) && strings.HasSuffix(key, strings.TrimFunc(tail, edge))
	})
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
	if err := nameTaken(before, name, p.Provider); err != nil {
		return res, err
	}
	res.Plan = []string{
		"POST /api/providers provider=" + p.Provider + " name=" + name + " (the key is read from its source and sent only in the body)",
		"POST /api/providers/{id}/test, then read the connection back (OmniRoute also tests a new connection by itself, so an Anthropic key may be billed for two one-token messages)",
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
	release, err := m.holdProviderBind(t, p, name, status)
	if err != nil {
		return res, err
	}
	defer release()
	same := providerRows(before, p.Provider)
	if res.Snapshot, err = m.snapshot(t, res.Change, map[string]any{"connections": providerMetadata(same)}); err != nil {
		return res, err
	}
	// The gateway updates a same-named connection in place, so look again.
	now, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, err
	}
	if err := nameTaken(now, name, p.Provider); err != nil {
		return res, err
	}
	// The gateway updates a connection that holds the same key in place, so
	// the snapshot must still describe every connection of this provider.
	if !sameProviderRows(same, providerRows(now, p.Provider)) {
		return res, fmt.Errorf("the %s connections changed while dot was preparing the request, so nothing was sent. Rerun the command to use their current state", p.Provider)
	}
	for _, row := range now {
		if str(row, "provider") == p.Provider && holdsKey(row, key) {
			return res, fmt.Errorf("the connection %s seems to hold this key already, so nothing was sent. OmniRoute would rename it and reset its settings, custom headers and extra keys included. To keep it, name the entry %s and run dot ai gateway provider rotate. If the keys are in fact different, add this one in OmniRoute", str(row, "name"), str(row, "name"))
		}
	}
	raw, err := m.api(ctx, t, http.MethodPost, "/api/providers", map[string]any{"provider": p.Provider, "name": name, "apiKey": key})
	if err != nil {
		return res, providerMutationError(err, name, res.Snapshot)
	}
	reply, _ := raw.(map[string]any)
	created, _ := reply["connection"].(map[string]any)
	id := str(created, "id")
	if validID("connection", id) != nil {
		return res, &providerReadBackError{res.Snapshot, name, errors.New("the gateway returned no connection ID")}
	}
	err = m.verifyProvider(ctx, t, id, name, p.Provider, key, &res)
	for _, row := range now {
		if str(row, "id") == id {
			reused := fmt.Sprintf("the gateway reused the connection that was named %s instead of creating one, and may have reset its settings, custom headers and extra keys included. Check them in OmniRoute. Snapshot %s holds only its earlier metadata", str(row, "name"), res.Snapshot)
			if err != nil {
				return res, fmt.Errorf("%s. Also, %w", reused, err)
			}
			return res, errors.New(reused)
		}
	}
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
	row, err := m.providerRow(ctx, t, name, p.Provider)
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
	release, err := m.holdProviderBind(t, p, name, status)
	if err != nil {
		return res, err
	}
	defer release()
	if res.Snapshot, err = m.snapshotProvider(ctx, t, res.Change, row); err != nil {
		return res, err
	}
	if _, err := m.api(ctx, t, http.MethodPatch, "/api/providers/"+url.PathEscape(id), map[string]any{"apiKey": key}); err != nil {
		return res, providerMutationError(err, name, res.Snapshot)
	}
	err = m.verifyProvider(ctx, t, id, name, p.Provider, key, &res)
	return res, err
}

// removalStep records only routing metadata. Keep the complete step in
// memory for the second read, never in a snapshot or a diagnostic.
type removalStep struct {
	ComboID      string   `json:"combo_id"`
	Combo        string   `json:"combo"`
	Endpoint     string   `json:"endpoint"`
	Index        int      `json:"step"`
	Kind         string   `json:"kind,omitempty"`
	ModelPattern string   `json:"modelPattern,omitempty"`
	Model        string   `json:"model,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Pin          string   `json:"connectionId,omitempty"`
	Allowed      []string `json:"allowedConnectionIds,omitempty"`
	raw          map[string]any
}

// display returns a copy for snapshots and diagnostics only. A provider
// prefix can hide a URL from url.Parse, and wildcard normalization can
// split the scheme from the rest of the URL at the first slash.
func (s removalStep) display() removalStep {
	const omitted = "(omitted: URL)"
	if strings.Contains(s.Model, "://") {
		s.Model = omitted
	}
	if strings.Contains(s.Provider+"/"+s.ModelPattern, "://") {
		s.Provider = ""
		s.ModelPattern = omitted
	}
	return s
}

func (s removalStep) label() string {
	s = s.display()
	label := fmt.Sprintf("combo %s %s step %d", redact(s.Combo), redact(s.Endpoint), s.Index)
	if s.ModelPattern != "" {
		pattern := s.ModelPattern
		if s.Provider != "" {
			pattern = s.Provider + "/" + pattern
		}
		label += fmt.Sprintf(" (%s %s)", redact(s.Kind), pattern)
	}
	return label
}

func (s removalStep) mixed(id string) bool {
	return slices.Contains(s.Allowed, id) && slices.ContainsFunc(s.Allowed, func(v string) bool { return v != id })
}

func removalText(value string) string {
	if strings.Contains(value, "://") {
		return redactURL(value)
	}
	return value
}

// The inventory describes stored facts only. Routing eligibility depends on
// the request and is decided by the gateway.
func removalInventory(rows []map[string]any) map[string]string {
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		id := str(row, "id")
		state := "unknown"
		if on, ok := row["isActive"].(bool); ok {
			state = "off"
			if on {
				state = "on"
			}
		}
		fields := []string{firstNonEmpty(removalText(str(row, "name")), "-"), firstNonEmpty(removalText(str(row, "provider")), "-"), state}
		if test := str(row, "testStatus"); test != "" {
			fields = append(fields, "testStatus "+removalText(test))
		}
		out[id] = removalText(id) + " (" + strings.Join(fields, ", ") + ")"
	}
	return out
}

func (s removalStep) facts(deleted string, inventory map[string]string) string {
	describe := func(id string) string {
		if text, ok := inventory[id]; ok {
			return text
		}
		return removalText(id) + " (not on the gateway)"
	}
	var facts, others []string
	for _, id := range s.Allowed {
		if id != deleted {
			others = append(others, describe(id))
		}
	}
	if s.Pin == deleted {
		return "The step pins the deleted ID and is without a connection."
	}
	if len(s.Allowed) == 0 && s.Pin == "" {
		return "The step is unrestricted."
	}
	if len(others) == 0 && slices.Contains(s.Allowed, deleted) {
		facts = append(facts, "The step is without a connection")
	} else if len(others) > 0 {
		facts = append(facts, "Other IDs: "+strings.Join(others, ", "))
	}
	if s.Pin != "" {
		facts = append(facts, "The step pins "+describe(s.Pin))
	}
	if len(others) > 0 || s.Pin != "" {
		facts = append(facts, "dot does not check whether these connections can serve the step")
	}
	return strings.Join(facts, ". ") + "."
}

func (s removalStep) retained(deleted string, inventory map[string]string) string {
	return s.label() + ": the gateway keeps the deleted ID here. " + s.facts(deleted, inventory) + " Edit it in the OmniRoute dashboard"
}

// Use a shape the snapshot redactor walks. The original steps, including
// their raw fields, stay intact for the comparison before DELETE.
func removalMetadata(steps []removalStep) []map[string]any {
	out := make([]map[string]any, 0, len(steps))
	for _, step := range steps {
		step = step.display()
		row := map[string]any{"combo_id": step.ComboID, "combo": step.Combo, "endpoint": step.Endpoint, "step": step.Index}
		for key, value := range map[string]string{"kind": step.Kind, "modelPattern": step.ModelPattern, "model": step.Model, "provider": step.Provider, "connectionId": step.Pin} {
			if value != "" {
				row[key] = value
			}
		}
		if len(step.Allowed) > 0 {
			ids := make([]any, len(step.Allowed))
			for i, id := range step.Allowed {
				ids[i] = id
			}
			row["allowedConnectionIds"] = ids
		}
		out = append(out, row)
	}
	return out
}

// removalSteps includes every route except the chat mirror. Keep the order
// of steps within a route, independent of the gateway's combo list order.
func (m *Manager) removalSteps(ctx context.Context, t Target, id string, planned []removalStep) ([]removalStep, error) {
	combos, err := m.combos(ctx, t)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(combos, func(a, b Combo) int { return strings.Compare(a.ID, b.ID) })
	// A step ID can encode a previous URL. Use it only to find the
	// read-back position of a cleaned step, never as a display name.
	cleaned := map[[2]string]bool{}
	for _, step := range planned {
		if key := str(step.raw, "id"); key != "" && step.Endpoint == "chat" && step.mixed(id) {
			cleaned[[2]string{step.ComboID, key}] = true
		}
	}
	out := []removalStep{}
	for _, c := range combos {
		models, ok := c.raw["models"].([]any)
		routes, valid := c.raw["routes"].(map[string]any)
		if !ok || (!valid && c.raw["routes"] != nil) {
			return nil, fmt.Errorf("cannot read steps of combo %s. Check the OmniRoute dashboard and retry", redact(c.label()))
		}
		lists := map[string][]any{"chat": models}
		for endpoint, route := range routes {
			if endpoint == "chat" {
				continue
			}
			row, _ := route.(map[string]any)
			steps, ok := row["models"].([]any)
			if !ok || endpoint == "" {
				return nil, fmt.Errorf("cannot read a route of combo %s. Check the OmniRoute dashboard and retry", redact(c.label()))
			}
			lists[endpoint] = steps
		}
		for _, endpoint := range slices.Sorted(maps.Keys(lists)) {
			for index, raw := range lists[endpoint] {
				row, _ := raw.(map[string]any)
				pin := str(row, "connectionId")
				var allowed []string
				for _, v := range anyList(row["allowedConnectionIds"]) {
					if key, ok := v.(string); ok {
						allowed = append(allowed, key)
					}
				}
				if pin == id || slices.Contains(allowed, id) || (endpoint == "chat" && cleaned[[2]string{c.ID, str(row, "id")}]) {
					step := removalStep{
						ComboID: c.ID, Combo: c.label(), Endpoint: endpoint, Index: index + 1,
						Kind: str(row, "kind"), Model: str(row, "model"),
						Provider: str(row, "providerId", "provider"), ModelPattern: str(row, "modelPattern"),
						Pin: pin, Allowed: allowed, raw: row,
					}
					out = append(out, step)
				}
			}
		}
	}
	return out, nil
}

// The gateway assigns consecutive priorities without touching updatedAt.
// Preserve its input order for ties on both SQL sort keys.
func removalPriorities(rows []map[string]any, id string) (map[string]float64, []string) {
	peers := slices.DeleteFunc(slices.Clone(rows), func(r map[string]any) bool { return str(r, "id") == id })
	slices.SortStableFunc(peers, func(a, b map[string]any) int {
		x, xok := a["priority"].(float64)
		y, yok := b["priority"].(float64)
		if xok != yok {
			if xok {
				return 1
			}
			return -1
		}
		if x != y {
			return cmp.Compare(x, y)
		}
		return strings.Compare(str(b, "updatedAt", "updated_at"), str(a, "updatedAt", "updated_at"))
	})
	expected := map[string]float64{}
	var plan []string
	for i, row := range peers {
		key := str(row, "id")
		expected[key] = float64(i + 1)
		if row["priority"] != expected[key] {
			plan = append(plan, fmt.Sprintf("%s priority %v to %d", redact(firstNonEmpty(str(row, "name"), key)), redact(row["priority"]), i+1))
		}
	}
	return expected, plan
}

// ProviderRemove prints the reviewed plan before sending a DELETE. Removal
// sends no provider key and does not require a local listener.
func (m *Manager) ProviderRemove(ctx context.Context, t Target, name string, dryRun bool, show func(string)) (WriteResult, error) {
	res := WriteResult{Change: "provider-remove-" + name, DryRun: dryRun}
	if !validName(name) {
		return res, errors.New("invalid provider name. Use a name shown by dot ai gateway routes")
	}
	entry, configured := t.Entry.Providers[name]
	if configured {
		if !isCloudProvider(entry.Provider) {
			return res, errors.New("unsupported provider. Manage this connection in the OmniRoute dashboard")
		}
	}
	rows, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, err
	}
	row, err := removalTarget(rows, name, entry.Provider)
	if err != nil {
		return res, err
	}
	id, provider := str(row, "id"), str(row, "provider")
	before := providerRows(rows, provider)
	steps, err := m.removalSteps(ctx, t, id, nil)
	if err != nil {
		return res, err
	}
	priorities, changes := removalPriorities(before, id)
	path := "/api/providers/" + url.PathEscape(id)
	res.Plan = append([]string{"DELETE " + path}, changes...)
	inventory := removalInventory(rows)
	for _, step := range steps {
		if step.Endpoint == "chat" && step.mixed(id) {
			res.Plan = append(res.Plan, step.label()+": remove "+id+" from allowedConnectionIds and keep the other IDs. "+step.facts(id, inventory))
			continue
		}
		res.Plan = append(res.Plan, step.retained(id, inventory))
	}
	res.Plan = append(res.Plan, "The gateway deletes proxy assignments and quota history and attempts to delete stored model data. The key stays valid at the provider.")
	if dryRun {
		return res, nil
	}
	if err = m.checkProviderScope(ctx, t); err != nil {
		return res, err
	}
	if show != nil {
		for _, line := range res.Plan {
			show(line)
		}
	}
	res.Snapshot, err = m.snapshot(t, res.Change, map[string]any{"connections": providerMetadata(before), "steps": removalMetadata(steps)})
	if err != nil {
		return res, err
	}
	current, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, err
	}
	latest, err := m.removalSteps(ctx, t, id, nil)
	if err != nil {
		return res, err
	}
	if !sameProviderRows(before, providerRows(current, provider)) || !reflect.DeepEqual(steps, latest) {
		return res, errors.New("provider connections or affected combo steps changed. Nothing was deleted. Rerun the command to review the current state")
	}
	if _, err = m.api(ctx, t, http.MethodDelete, path, nil); err != nil {
		return res, fmt.Errorf("could not confirm deletion of %s: %w. Check dot ai gateway routes before retrying. Snapshot %s holds metadata only", name, err, res.Snapshot)
	}
	after, err := m.connectionRows(ctx, t)
	if err != nil {
		return res, fmt.Errorf("could not read connections after DELETE: %w. Check dot ai gateway routes. Snapshot %s", err, res.Snapshot)
	}
	if slices.ContainsFunc(after, func(r map[string]any) bool { return str(r, "id") == id }) {
		return res, fmt.Errorf("provider %s is still on the gateway after the delete request. Check it with dot ai gateway routes and retry. Snapshot %s holds its metadata", name, res.Snapshot)
	}
	res.Notes = append(res.Notes, "The connection is gone. The key was not revoked at the provider.")
	if configured {
		res.Notes = append(res.Notes, "Remove ai.gateways."+t.Name+".providers."+name+" from the config before running doctor.")
	}
	peers := providerRows(after, provider)
	if len(peers) == 0 {
		res.LastProvider = provider
	}
	for _, peer := range peers {
		key := str(peer, "id")
		if expected, ok := priorities[key]; !ok || peer["priority"] != expected {
			res.Notes = append(res.Notes, fmt.Sprintf("%s has unexpected priority %v. Check the order in the OmniRoute dashboard", redact(firstNonEmpty(str(peer, "name"), key)), redact(peer["priority"])))
		}
	}
	remaining, err := m.removalSteps(ctx, t, id, steps)
	if err != nil {
		return res, fmt.Errorf("the connection is gone but dot could not read combos: %w. Check the OmniRoute dashboard. Snapshot %s", err, res.Snapshot)
	}
	inventory = removalInventory(after)
	var failed []string
	for _, step := range remaining {
		if step.Pin != id && !slices.Contains(step.Allowed, id) {
			res.Notes = append(res.Notes, step.label()+": the gateway removed the ID from allowedConnectionIds. "+step.facts(id, inventory))
			continue
		}
		if step.Endpoint == "chat" && step.mixed(id) {
			failed = append(failed, step.label())
			res.Notes = append(res.Notes, step.label()+": "+step.facts(id, inventory))
			continue
		}
		res.Notes = append(res.Notes, step.retained(id, inventory))
	}
	if len(failed) > 0 {
		return res, fmt.Errorf("the connection is gone but the gateway did not finish cleanup of %s. Edit the affected steps in the OmniRoute dashboard. Snapshot %s", strings.Join(failed, ", "), res.Snapshot)
	}
	return res, nil
}

// removalTarget finds the one API-key connection to delete. A config entry
// limits the search to its provider; without an entry, provider is empty.
func removalTarget(rows []map[string]any, name, provider string) (map[string]any, error) {
	providers := config.CloudProviders
	if provider != "" {
		providers = []string{provider}
	}
	var found map[string]any
	for _, row := range rows {
		if str(row, "name") != name || !slices.Contains(providers, str(row, "provider")) || str(row, "authType", "auth_type") != "apikey" {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("more than one API-key connection named %s. Rename one in the OmniRoute dashboard and retry", name)
		}
		found = row
	}
	if found == nil && provider != "" {
		if other := otherProvider(rows, name, provider); other != "" {
			return nil, fmt.Errorf("the config entry providers.%s limits the search to the provider %s, and the gateway's connection of that name belongs to the provider %s. If you mean that connection, correct the provider of the entry and retry", name, provider, other)
		}
		return nil, fmt.Errorf("no API-key connection of the provider %s matches %s, and the config entry providers.%s limits the search to that provider. Check the provider and name with dot ai gateway routes", provider, name, name)
	}
	if found == nil {
		return nil, fmt.Errorf("no Anthropic or OpenAI API-key connection matches %s. Check the provider and name with dot ai gateway routes", name)
	}
	return found, validID("connection", str(found, "id"))
}

// otherProvider returns the provider that holds a connection name, when no
// connection of the wanted provider has it.
func otherProvider(rows []map[string]any, name, provider string) string {
	other := ""
	for _, row := range rows {
		if str(row, "name") != name {
			continue
		}
		if str(row, "provider") == provider {
			return ""
		}
		other = str(row, "provider")
	}
	return other
}

func nameConflict(name, provider, other string) error {
	return fmt.Errorf("the gateway's connection named %s belongs to the provider %s, and this entry is for %s. Rename the entry, or rename that connection in OmniRoute", name, other, provider)
}

// nameTaken refuses a name that a connection already has.
func nameTaken(rows []map[string]any, name, provider string) error {
	if other := otherProvider(rows, name, provider); other != "" {
		return nameConflict(name, provider, other)
	}
	if slices.ContainsFunc(rows, func(row map[string]any) bool { return str(row, "name") == name }) {
		return fmt.Errorf("the gateway already has a connection named %s. Use dot ai gateway provider rotate to replace its key, or pick another entry name", name)
	}
	return nil
}

// providerRow finds the one API-key connection with this name.
func (m *Manager) providerRow(ctx context.Context, t Target, name, provider string) (map[string]any, error) {
	rows, err := m.connectionRows(ctx, t)
	if err != nil {
		return nil, err
	}
	var found []map[string]any
	for _, row := range rows {
		if str(row, "name") == name && str(row, "provider") == provider {
			found = append(found, row)
		}
	}
	switch {
	case len(found) == 0 && otherProvider(rows, name, provider) != "":
		return nil, nameConflict(name, provider, otherProvider(rows, name, provider))
	case len(found) == 0:
		return nil, fmt.Errorf("gateway %s has no %s connection named %s. Check the names with dot ai gateway routes, or register it with dot ai gateway provider add", t.Name, provider, name)
	case len(found) > 1:
		return nil, fmt.Errorf("gateway %s has more than one connection named %s. Rename or remove one in OmniRoute, then retry", t.Name, name)
	case str(found[0], "authType", "auth_type") != "apikey":
		return nil, fmt.Errorf("connection %s is not an API-key connection, so dot does not change it. Manage it in OmniRoute", name)
	}
	return found[0], validID("connection", str(found[0], "id"))
}

// snapshotProvider stores the connection's metadata, then reads it again by ID
// and refuses on any difference, a new name or a deletion included. updatedAt
// is part of it, so a key that someone else rotated in between counts too.
func (m *Manager) snapshotProvider(ctx context.Context, t Target, change string, row map[string]any) (string, error) {
	before := []map[string]any{row}
	path, err := m.snapshot(t, change, map[string]any{"connections": providerMetadata(before)})
	if err != nil {
		return "", err
	}
	rows, err := m.connectionRows(ctx, t)
	if err != nil {
		return path, err
	}
	// A second connection that took the name since makes it ambiguous, so it
	// counts as a change too.
	now := slices.DeleteFunc(rows, func(r map[string]any) bool {
		return str(r, "id") != str(row, "id") && (str(r, "name") != str(row, "name") || str(r, "provider") != str(row, "provider"))
	})
	if !sameProviderRows(before, now) {
		return path, errors.New("the provider connection changed while dot was preparing the update, so nothing was sent. Rerun the command to use its current state")
	}
	return path, nil
}

// providerReadBackError reports a key write that dot could not confirm. Unlike
// ReadBackError it never says restore: the snapshot holds metadata, not a key.
type providerReadBackError struct {
	snapshot, name string
	cause          error
}

func (e *providerReadBackError) Error() string {
	what := "does not match the requested change"
	if e.cause != nil {
		what = "failed: " + e.cause.Error()
	}
	return fmt.Sprintf("read-back of provider %s %s. %s", e.name, what, providerRecovery(e.snapshot))
}

func (e *providerReadBackError) Unwrap() error { return e.cause }

func providerRecovery(snapshot string) string {
	return "The key may have been written. Check the connection with dot ai gateway routes first. If its key is wrong, run dot ai gateway provider rotate with a key you know. If the connection should not exist, delete it in OmniRoute. Snapshot " + snapshot + " holds only the earlier metadata, no key"
}

// providerMutationError is mutationError for a key write. Only a 4xx answer
// proves that nothing was changed.
func providerMutationError(err error, name, snapshot string) error {
	var he *HTTPError
	if errors.As(err, &he) && he.Status >= 400 && he.Status < 500 {
		return mutationError(err, snapshot)
	}
	what := "the request failed"
	if he != nil {
		what = fmt.Sprintf("%s %s returned HTTP %d", he.Method, he.Path, he.Status)
	}
	return fmt.Errorf("the result of writing the key of provider %s is uncertain: %s. %s", name, what, providerRecovery(snapshot))
}

// verifyProvider tests a written connection and reads it back afterwards: a
// new connection is stored inactive, and a passing test activates it. OmniRoute
// 3.8.55 starts a test of its own on creation (app/api/providers/route.js), and
// either result may be stored last.
func (m *Manager) verifyProvider(ctx context.Context, t Target, id, name, provider, key string, res *WriteResult) error {
	raw, testErr := m.api(ctx, t, http.MethodPost, "/api/providers/"+url.PathEscape(id)+"/test", map[string]any{})
	reply, _ := raw.(map[string]any)
	outcome, noCredit := testOutcome(reply)
	res.Test = outcome
	rows, err := m.connectionRows(ctx, t)
	if err != nil {
		return &providerReadBackError{res.Snapshot, name, err}
	}
	conns := connectionsFrom(rows)
	i := slices.IndexFunc(conns, func(c connection) bool { return c.ID == id })
	if i < 0 || conns[i].Name != name || conns[i].Provider != provider || conns[i].AuthType != "apikey" || !conns[i].KeyPresent {
		return &providerReadBackError{res.Snapshot, name, nil}
	}
	// Someone else may have replaced the key since, so the test says nothing
	// about the one that was sent.
	if !holdsKey(rows[i], key) {
		return &providerReadBackError{res.Snapshot, name, errors.New("the gateway lists another key than the one that was sent")}
	}
	c := conns[i].public()
	res.After = c
	skipped, _ := reply["skipped"].(bool)
	fresh := outcome
	if outcome == "unavailable" && !skipped {
		fresh = "error"
	}
	conns[i].testNoCredit = noCredit
	v := conns[i].judge(fresh)
	state := "inactive"
	if c.Active {
		state = "active"
	}
	if v.reason == reasonMalformed {
		state = "in an unknown activation state"
	}
	stored := fmt.Sprintf("The connection is stored and %s (status %s)", state, c.LastTest)
	switch {
	case testErr != nil:
		return fmt.Errorf("the key of provider %s was written, but its test has no result (%s). %s. Check it with dot ai gateway routes, then rerun the test with dot ai gateway provider rotate", name, testFailure(testErr), stored)
	case v.reason == reasonTerminal:
		return fmt.Errorf("the key of provider %s was written, but the gateway keeps its connection out of routing. %s. Fix the cause at the provider, reactivate the connection in OmniRoute, then run dot ai gateway provider rotate", name, stored)
	case fresh == "failed" && v.noCredit:
		return fmt.Errorf("the key of provider %s is out of credits, not a wrong key. %s. Add credits at the provider, then rerun the test with dot ai gateway provider rotate", name, stored)
	case fresh == "failed":
		return fmt.Errorf("the key of provider %s failed the gateway's test. %s. Check the key in its source, then run dot ai gateway provider rotate", name, stored)
	case v.reason == reasonMalformed:
		return fmt.Errorf("the key of provider %s was written, but the gateway returned no boolean isActive for its connection, so dot cannot tell whether it routes. %s. Check it with dot ai gateway routes, and check the gateway version, before you run dot ai gateway provider rotate again, which may bill the key for another test", name, stored)
	case v.reason == reasonInactive:
		return fmt.Errorf("provider %s is not active after its test. %s. Check it in OmniRoute, then run dot ai gateway provider rotate", name, stored)
	case fresh == "ok" && failingStatus(c.LastTest):
		// The exception judge names.
		return fmt.Errorf("the key of provider %s passed dot's test, but the gateway stores a failed result, which may come from the test it runs itself on creation. %s. Run dot ai gateway doctor --test to settle it", name, stored)
	case skipped:
		note := "OmniRoute skipped the connection test, so the key is not verified"
		if failingStatus(c.LastTest) || creditsExhausted(c.LastTest) {
			res.Unsettled = true
			note += ". The stored status " + c.LastTest + " may come from the earlier key"
		}
		res.Notes = append(res.Notes, note+". Run dot ai gateway doctor --test later")
	case fresh != "ok":
		return fmt.Errorf("the test of provider %s returned no result OmniRoute 3.8.55 defines. %s. Check the gateway version, then run dot ai gateway doctor --test", name, stored)
	case v.health == healthOutOfCredits:
		res.Notes = append(res.Notes, creditDetail(id, provider))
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
		own := 0
		for _, c := range conns {
			if c.Name == name && c.Provider == provider {
				own++
			}
		}
		if own > 1 {
			out = append(out, Finding{"provider", name, "gateway has more than one connection named " + name + ". Rename or remove one in OmniRoute, then retry", true})
			continue
		}
		if own == 0 {
			if named := slices.IndexFunc(conns, func(c connection) bool { return c.Name == name }); named >= 0 {
				out = append(out, Finding{"provider", name, nameConflict(name, provider, conns[named].Provider).Error(), true})
				continue
			}
			out = append(out, Finding{"provider", name, "configured " + provider + " provider is missing from the gateway. Register it with dot ai gateway provider add, or remove the entry from ai.gateways", true})
		}
	}
	return out
}

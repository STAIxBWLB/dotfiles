package aigateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"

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
	UnusedLabels []string // location map keys #663 marks unused, listed only
	// AgentsIncomplete is set when an agent config could not be read, so
	// the unused marking may be wrong for keys that agent uses.
	AgentsIncomplete bool
	// InputErrors name agent configs or the location map that could not be read.
	InputErrors []string
	// RunTests (doctor --test) first runs POST /api/providers/{id}/test on
	// every active connection; OmniRoute stores each result on the gateway.
	// Without it doctor and status send no POST and read the stored results
	// from GET /api/providers (#665 Reads).
	RunTests bool
	// Status is the report the command prints. The provider bind findings
	// are judged from it, never from a second read.
	Status *Report
}

// Checks reports the route-level doctor findings for one gateway.
// agentOnDefinedGateway reports whether an agent's base URL names a gateway in
// ai.gateways or the selected one.
func agentOnDefinedGateway(in DoctorInput, t Target, a AgentRoute) bool {
	if onGateway(t.Entry, a.BaseURL) {
		return true
	}
	for _, g := range in.Gateways.Entries {
		if onGateway(g, a.BaseURL) {
			return true
		}
	}
	return false
}

// onGateway reports whether url is the gateway's primary URL or one of its
// alt_urls, which gateway use keeps as valid agent endpoints.
func onGateway(g config.GatewayConfig, url string) bool {
	return slices.ContainsFunc(memberURLs(g), func(u string) bool { return u != "" && normalURL(u) == normalURL(url) })
}

func (m *Manager) Checks(ctx context.Context, t Target, in DoctorInput) []Finding {
	var out []Finding
	add := func(check, subject, detail string, fails bool) {
		out = append(out, Finding{check, subject, detail, fails})
	}
	for _, msg := range in.InputErrors {
		add("inputs", "", msg+". Fix the file so doctor can check it", true)
	}
	// Spec #665: location map keys #663 marks unused are listed for
	// information only. doctor adds no judgement, sends no request for them
	// and never fails on them. They come first, so a failed gateway read
	// below cannot drop them.
	for _, key := range in.UnusedLabels {
		shown := labelShown(key)
		detail := "location map key is marked unused by dot ai models labels: no agent config read on this host uses it for location lookup"
		if in.AgentsIncomplete {
			detail += ". Some agent configs could not be read, so the marking may be wrong for keys those agents use"
		}
		if note := alteredNote(key, shown); note != "" {
			detail += ". " + note
		}
		add("labels", shown, detail, false)
	}
	// The bind of a configured provider needs only the status report.
	if in.Status != nil {
		problem := providerBindProblem(t.Entry, *in.Status)
		for _, name := range slices.Sorted(maps.Keys(t.Entry.Providers)) {
			if problem != "" && !t.Entry.Providers[name].Shared {
				add("provider", name, "configured without shared: true, but "+problem+". "+sharedNext, true)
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
		// The 3.8.55 vision runtime reads only modalityBridgeVisionMode and
		// otherwise runs auto; a legacy visionBridgeMode is not consulted.
		mode := str(settings, "modalityBridgeVisionMode")
		if vision {
			detail := "vision modality bridge is enabled and can send user images to outside services"
			// 3.8.55 runs auto for any value but describe and reroute
			// (chunks/33170.js).
			if mode != "describe" && mode != "reroute" {
				mode = "auto, the default"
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
	// credit maps the connections --test found out of credits to their
	// provider: a failed test with the credit text, or a credits_exhausted
	// status stored before the tests, which a passing test may clear although
	// it cannot see a balance.
	credit := map[string]string{}
	// scopeRefused keeps the admin-probe outcome apart from the inventory
	// reads: a refusal still names each connection a later read recovers.
	scopeRefused, refusalNamed, testsRan := false, false, false
	nameRefused := func(all []connection) {
		refusalNamed = true
		for _, c := range all {
			if c.Active && c.ID != "" {
				fresh[c.ID] = "refused"
				add("tests", c.ID, "the test of connection "+c.ID+" ("+c.Provider+") was refused: the token lacks admin scope. Use a token minted with omniroute connect --scope admin", true)
			}
		}
	}
	if in.RunTests {
		fresh = map[string]string{}
		if err := m.checkTestScope(ctx, t); err != nil {
			// Any failed probe fails doctor --test: the requested tests did not run.
			add("tests", "", "connection tests did not run: "+err.Error(), true)
			// A refused probe sends no POST; name each active connection whose
			// test was refused, from the read-only inventory.
			scopeRefused = errors.Is(err, ErrScopeRefused) || isRefused(err)
			if scopeRefused {
				// Name refused connections now; if this read fails, the
				// inventory reads below name them instead.
				if all, lerr := m.connections(ctx, t); lerr == nil {
					nameRefused(all)
				}
			}
		} else if all, err := m.connections(ctx, t); err != nil {
			// The requested tests did not run, so the check fails.
			add("tests", "", "connection tests did not run: "+err.Error(), true)
		} else {
			testsRan = true
			for _, c := range all {
				// A malformed activation state is never tested: the test
				// writes results and can change routing.
				if c.Malformed || !c.Active || c.ID == "" {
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
					// The gateway may have stored a result before the response
					// was lost, so the outcome is unknown, not a failed run.
					// Name the method and status only: the generic HTTP hint
					// says retry, which must wait for the status check.
					add("tests", c.ID, "the test of connection "+c.ID+" has an unknown outcome ("+testFailure(err)+"). "+unknownTestNext, true)
					continue
				}
				v, _ := raw.(map[string]any)
				outcome, noCredit := testOutcome(v)
				noCredit = noCredit && isCloudProvider(c.Provider)
				fresh[c.ID] = outcome
				if noCredit || outcome != "failed" && isCloudProvider(c.Provider) && creditsExhausted(c.Test) {
					credit[c.ID] = c.Provider
				}
				// Only an explicit skip is a test that could not run; any
				// other answer without a result is an error.
				if skipped, _ := v["skipped"].(bool); skipped {
					// 3.8.55 skips both unsupported providers and leased
					// connections (chunks/81901.js); only a lease is worth a retry.
					if msg, _ := v["error"].(string); strings.Contains(strings.ToLower(msg), "not supported") {
						add("tests", c.ID, "OmniRoute has no connection test for "+c.Provider+", so connection "+c.ID+" was not tested. Check it with a request through the gateway", false)
					} else {
						add("tests", c.ID, "OmniRoute skipped the test of connection "+c.ID+" (an exclusive session may hold it). Rerun this command with --test later", false)
					}
				}
				if skipped, _ := v["skipped"].(bool); fresh[c.ID] == "unavailable" && !skipped {
					fresh[c.ID] = "error"
					add("tests", c.ID, "the test of connection "+c.ID+" has an unknown outcome (a reply with no result OmniRoute 3.8.55 defines). "+unknownTestNext, true)
					continue
				}
				if fresh[c.ID] == "ok" {
					add("tests", c.ID, "connection "+c.ID+" ("+c.Provider+") passed its fresh test", false)
				}
				if fresh[c.ID] == "failed" && !noCredit {
					add("tests", c.ID, "connection "+c.ID+" ("+c.Provider+") failed its fresh test. Fix the upstream, then run dot ai gateway doctor --test with the same --gateway, --config and --home as this command. If the connection is obsolete, remove it in OmniRoute; deactivating it only contains the failure, and doctor keeps reporting it inactive", true)
				}
			}
		}
	}
	// One inventory snapshot, the one Routes derived node state from,
	// serves every combo decision.
	routes, err := m.Routes(ctx, t)
	// Any inventory a read recovered is used even if a later route read
	// failed; with none, the connection read is retried alone.
	conns := routes.conns
	if conns == nil && err != nil {
		conns, _ = m.connections(ctx, t)
	}
	if scopeRefused && !refusalNamed {
		nameRefused(conns)
	}
	// Stored connection state is current status, never a passed test. A
	// connection --test just tested is reported by its fresh result above.
	for _, c := range conns {
		if c.ID == "" {
			continue
		}
		_, tested := fresh[c.ID]
		// A fresh result outranks the stored error text. A stored
		// credits_exhausted comes from live traffic, so a pass keeps it.
		_, outOfCredit := credit[c.ID]
		delete(credit, c.ID)
		if isCloudProvider(c.Provider) && fresh[c.ID] != "failed" {
			outOfCredit = outOfCredit || creditsExhausted(c.Test) || fresh[c.ID] != "ok" && c.creditSignal()
		}
		if c.Malformed {
			// Only a row the test inventory skipped was left untested; a row
			// that turned malformed after its test keeps its fresh result.
			detail := "so dot cannot tell whether it routes"
			if outOfCredit {
				detail += "; it is also out of credits"
			} else if r := fresh[c.ID]; r == "ok" || r == "failed" {
				detail += "; its fresh test result above was taken while it was active"
			} else if tested {
				detail += "; its test did not complete"
			} else if fresh != nil {
				detail += " and did not test it"
			}
			add("connection", c.ID, "connection "+c.ID+" ("+c.Provider+") has no boolean isActive in the gateway inventory, "+detail+". Check the connection in OmniRoute and the gateway version", true)
			continue
		}
		if outOfCredit && c.Active {
			add("connection", c.ID, creditDetail(c.ID, c.Provider), false)
		}
		// A fresh result replaces the stored status, but never hides a
		// connection that is inactive now.
		if tested && c.Active {
			continue
		}
		// A connection that turned active after the test inventory was read
		// has no fresh result: name it as refused, or ask for a rerun.
		if !tested && c.Active && fresh != nil {
			if scopeRefused {
				fresh[c.ID] = "refused"
				add("tests", c.ID, "the test of connection "+c.ID+" ("+c.Provider+") was refused: the token lacks admin scope. Use a token minted with omniroute connect --scope admin", true)
				continue
			}
			if testsRan {
				add("tests", c.ID, "connection "+c.ID+" ("+c.Provider+") became active after the tests started, so it has no fresh result. Rerun this command with --test", true)
				continue
			}
		}
		if outOfCredit && c.Active {
			continue
		}
		when := "never tested"
		if c.Tested != "" {
			when = "last tested " + c.Tested
		}
		status := c.Test
		if status == "" {
			status = "unknown"
		}
		switch {
		case !c.Active && outOfCredit:
			add("connection", c.ID, "connection "+c.ID+" ("+c.Provider+") is inactive with stored status "+status+" ("+when+") and its key is out of credits. Add credits at the provider, then test it again in OmniRoute, or remove it", true)
		case !c.Active:
			add("connection", c.ID, "connection "+c.ID+" ("+c.Provider+") is inactive with stored status "+status+" ("+when+"). Reactivate it in OmniRoute or remove it", true)
		case failingStatus(c.Test):
			add("connection", c.ID, "connection "+c.ID+" ("+c.Provider+") has current status "+status+" ("+when+"). Fix the upstream, then run dot ai gateway doctor --test with the same --gateway, --config and --home as this command", true)
		default:
			add("connection", c.ID, "connection "+c.ID+" ("+c.Provider+") has current status "+status+" ("+when+")", false)
		}
	}
	// A tested connection missing from the later inventory keeps its finding.
	for _, id := range slices.Sorted(maps.Keys(credit)) {
		add("connection", id, creditDetail(id, credit[id]), false)
	}
	out = append(out, providerFindings(t.Entry, conns)...)
	// Combos are listed, never judged: which target runs first depends on
	// runtime state (spec #665 item 2b; judging is follow-up #699).
	for _, c := range routes.Combos {
		targets := "no targets"
		if len(c.Targets) > 0 {
			targets = "targets " + strings.Join(c.Targets, ", ")
		}
		add("combo", c.label(), targets+" (listed only; combo routing is not judged)", false)
	}
	if err != nil {
		add("routes", "", err.Error(), true)
		// The base URL check needs only local config, so it still runs.
		for _, a := range in.Agents {
			if !agentOnDefinedGateway(in, t, a) {
				add("agent", a.Agent, "base URL matches no gateway in ai.gateways. Point the agent at a defined gateway or add its gateway", true)
			}
		}
		return out
	}
	out = append(out, onpremFindings(t.Entry, routes, settings, m.dbAliases(ctx, t))...)
	served := map[string]bool{}
	for _, id := range routes.Models {
		served[id] = true
	}
	for _, c := range routes.Combos {
		served[c.Name] = true
	}
	urls := map[string]string{}
	for name, g := range in.Gateways.Entries {
		for _, u := range memberURLs(g) {
			if u != "" {
				urls[normalURL(u)] = name
			}
		}
	}
	for _, a := range in.Agents {
		_, ok := urls[normalURL(a.BaseURL)]
		// Compare with the selected gateway's URLs directly: two entries can
		// share a URL, and the map keeps only one of their names.
		onThis := onGateway(t.Entry, a.BaseURL)
		switch {
		case !ok && !onThis:
			add("agent", a.Agent, "base URL matches no gateway in ai.gateways. Point the agent at a defined gateway or add its gateway", true)
		case onThis && a.Model != "" && !served[a.Model]:
			add("agent", a.Agent, fmt.Sprintf("model %s is not listed by the gateway %s (its configured catalog). Change the agent model or add it to the gateway", a.Model, t.Name), true)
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

func labelShown(key string) string {
	// A network-path reference (//user:pass@host?q) carries credentials too.
	// Detect and parse the trimmed key; matching keeps the original.
	trimmed := strings.TrimSpace(key)
	if !strings.Contains(trimmed, "://") && !strings.HasPrefix(trimmed, "//") {
		return key
	}
	// A URL with no host (http:///user:pass@h) keeps any credentials in
	// its path, so only a URL with a host is shown.
	if u, err := url.Parse(trimmed); err == nil && u.Host != "" {
		if shown := redactURL(trimmed); shown != "" {
			return shown
		}
	}
	return "(unparseable URL key)"
}

func normalURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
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

// failingStatus reports a stored testStatus that marks a connection as
// failing now (3.8.55 writes error, failed, expired, invalid or banned).
func failingStatus(status string) bool {
	switch strings.ToLower(status) {
	case "error", "failed", "expired", "invalid", "banned":
		return true
	}
	return false
}

// alteredNote says when the key as displayed differs from the stored key:
// credentials are redacted, and tabs or line breaks are shown as spaces.
// rendersAsSpace matches the runes the table cell renders as a space:
// control characters and the Unicode line and paragraph separators.
func rendersAsSpace(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

func alteredNote(key, shown string) string {
	switch {
	case shown != key:
		return "The key is shown with its credentials removed; find the entry in the location map by its host"
	case strings.ContainsFunc(key, rendersAsSpace):
		return "The key is shown altered: it contains tabs, line breaks or line separators, shown as spaces"
	}
	return ""
}

// unknownTestNext is the one recovery for a test whose outcome is unknown:
// the gateway may have stored a result, and a repeated test can change
// routing again, so the stored status is checked first.
const unknownTestNext = "Run dot ai gateway status with the same --gateway, --config and --home as this command (without --test) and check this connection's stored status before testing again: a repeated test can change routing again"

// testFailure names a failed test request without the generic HTTP hint.
func testFailure(err error) string {
	var he *HTTPError
	if errors.As(err, &he) {
		return fmt.Sprintf("%s %s returned HTTP %d", he.Method, he.Path, he.Status)
	}
	// Transport and decode errors carry the request helper's retry advice,
	// which must wait for the status check; name the cause without it.
	return "the reply was lost or could not be read"
}

// BindFinding judges the macOS bind from the status report doctor prints,
// never from a second read of the service state, so the exit code and the
// printed bind state agree (spec #665 Status and doctor).
func (m *Manager) BindFinding(r Report) (Finding, bool) {
	if m.platform != "darwin" || !r.RunsHere || r.BindLoopback == nil || *r.BindLoopback {
		return Finding{}, false
	}
	return Finding{Check: "bind", Subject: r.Listen, Detail: "macOS gateway is bound outside loopback. As the account that owns this home, run dot ai gateway setup --listen 127.0.0.1 with the same --gateway, --config and --home as this command", Fails: true}, true
}

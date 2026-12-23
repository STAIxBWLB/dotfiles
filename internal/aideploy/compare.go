package aideploy

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

type Store struct {
	Home     string
	Now      func() time.Time
	Gateways config.GatewaysConfig
	Manager  *aigateway.Manager
	Getenv   func(string) string
}

type Check struct {
	Type     string   `json:"type"`
	Task     string   `json:"task,omitempty"`
	Gateway  string   `json:"gateway"`
	Name     string   `json:"name,omitempty"`
	Status   string   `json:"status"`
	Code     string   `json:"code,omitempty"`
	Expected []string `json:"expected,omitempty"`
	Actual   []string `json:"actual,omitempty"`
}

type Report struct {
	Schema    string   `json:"schema"`
	DryRun    bool     `json:"dry_run"`
	Outcome   string   `json:"outcome"`
	Reason    string   `json:"reason,omitempty"`
	Receipt   *Receipt `json:"receipt,omitempty"`
	Unbound   []string `json:"unbound"`
	Unmanaged []string `json:"unmanaged"`
	// Doctor explanations belong only to the current report.
	Details []string `json:"details,omitempty"`
}

type gatewayRead struct {
	aigateway.Observation
	code string
}

func (s Store) read(ctx context.Context, name string) gatewayRead {
	t, err := s.Manager.ResolveGateway(s.Gateways, name)
	if err != nil {
		return gatewayRead{code: "failed"}
	}
	o, err := s.Manager.Observe(ctx, t)
	if errors.Is(err, aigateway.ErrNoToken) {
		return gatewayRead{code: "no-token"}
	}
	if err != nil {
		return gatewayRead{code: "failed"}
	}
	return gatewayRead{Observation: o}
}

type client struct {
	model, url string
	unreadable bool
}

func (s Store) clients() map[string]client {
	out := map[string]client{}
	targets, errs := aimodels.Discover(s.Home, s.Getenv)
	for _, t := range targets {
		out[t.Agent] = client{model: t.Model, url: t.BaseURL}
	}
	for _, err := range errs {
		var e *aimodels.DiscoveryError
		if errors.As(err, &e) {
			out[e.Agent] = client{unreadable: true}
		}
	}
	return out
}

func status(code string) string {
	switch code {
	case "":
		return "match"
	case "no-token", "failed", "not-read", "ambiguous-target", "undetermined", "not-configured", "config-unreadable", "no-route":
		return "unknown"
	default:
		return "differs"
	}
}

func result(checks []Check) string {
	outcome := "match"
	for _, c := range checks {
		if c.Status == "differs" {
			return "differs"
		}
		if c.Status != "match" {
			outcome = "unknown"
		}
	}
	return outcome
}

func targetCode(want []string, got aigateway.ObservedCombo) string {
	if got.Ambiguous {
		return "ambiguous-target"
	}
	if slices.Equal(want, got.Targets) {
		return ""
	}
	counts := map[string]int{}
	for _, model := range got.Targets {
		counts[model]++
	}
	for _, model := range want {
		counts[model]--
		if counts[model] < 0 {
			return "missing-target"
		}
	}
	if len(got.Targets) > len(want) {
		return "extra-target"
	}
	return "other-order"
}

func (b binding) clientCode(c client, g config.GatewayConfig) string {
	switch {
	case b.requiresFallbackOrder():
		return "no-fallback-order"
	case c.unreadable:
		return "config-unreadable"
	case c.model == "":
		return "not-configured"
	case !aigateway.OnGateway(g, c.url):
		return "other-gateway"
	case c.model != b.model():
		return "other-model"
	}
	return ""
}

// Doctor explanations can interpolate arbitrary gateway values. Report
// the reason category without copying any part of the gateway's text.
func firstReason(reason string) string {
	switch {
	case strings.HasPrefix(reason, "its strategy "):
		return "The combo strategy is not priority"
	case strings.HasPrefix(reason, "its config"), strings.HasPrefix(reason, "comboDefaults"), strings.HasPrefix(reason, "connectionAwareExpansion"):
		return "Combo settings can change the first target"
	case strings.HasPrefix(reason, "the gateway does not list "):
		return "The first model is not listed for chat"
	case strings.HasPrefix(reason, "provider "), strings.HasPrefix(reason, "its first step names provider"), strings.HasPrefix(reason, "the gateway's model list"):
		return "Doctor cannot establish the first target's provider"
	case strings.HasPrefix(reason, "the hidden-model list"), strings.HasPrefix(reason, "the gateway runs release"), strings.HasPrefix(reason, "a hidden "):
		return "Doctor cannot establish which chat steps are hidden"
	case strings.HasPrefix(reason, "stripModelPrefix"):
		return "The gateway may route by bare model name"
	case strings.HasPrefix(reason, "rejected by OmniRoute"), strings.HasPrefix(reason, "it has no "):
		return "Doctor found no visible first chat step"
	default:
		return "Doctor cannot resolve the combo steps. Check gateway doctor"
	}
}

func (b binding) check(r *Report, g gatewayRead, clients map[string]client, entry config.GatewayConfig) {
	add := func(kind, name, code string) *Check {
		c := Check{Type: kind, Task: b.Task, Gateway: b.Gateway, Name: name, Status: status(code), Code: code}
		r.Receipt.Checks = append(r.Receipt.Checks, c)
		return &r.Receipt.Checks[len(r.Receipt.Checks)-1]
	}
	if len(b.routes) == 0 {
		add("route", "", "no-route")
		return
	}
	for _, model := range b.routes {
		code := ""
		if g.code != "" {
			code = "not-read"
		} else if !g.Listed[model] {
			code = "not-listed"
		}
		add("route", model, code)
	}
	if b.Combo != "" {
		combo, exists := g.Combos[b.Combo]
		targets, first := "", ""
		switch {
		case g.code != "":
			targets, first = "not-read", "not-read"
		case !exists:
			targets, first = "missing-combo", "not-read"
		default:
			targets = targetCode(b.routes, combo)
			if combo.First == "" {
				first = "undetermined"
				r.Details = append(r.Details, b.Gateway+" "+b.Combo+": "+firstReason(combo.Reason))
			} else if combo.First != b.routes[0] {
				first = "other-first"
			}
		}
		c := add("combo-targets", b.Combo, targets)
		c.Expected = b.routes
		for _, target := range combo.Targets {
			if !safeName(target) {
				target = "(omitted)"
			}
			c.Actual = append(c.Actual, target)
		}
		add("combo-first", b.Combo, first)
	}
	for _, name := range b.Clients {
		add("client", name, b.clientCode(clients[name], entry))
	}
}

func (d deployment) unmanaged(choices []aidecisions.Choice, gateways map[string]gatewayRead, clients map[string]client, entries map[string]config.GatewayConfig) []string {
	bound := map[string]bool{}
	combos := map[[2]string]bool{}
	selected := map[[2]string]bool{}
	for _, b := range d.Bindings {
		for _, name := range b.Clients {
			bound[name] = true
		}
		if b.Combo != "" {
			combos[[2]string{b.Gateway, b.Combo}] = true
		}
	}
	for _, choice := range choices {
		for _, sel := range append([]aidecisions.Selection{choice.Primary}, choice.Fallbacks...) {
			for _, route := range sel.Routes {
				selected[[2]string{route.Gateway, route.Model}] = true
			}
		}
	}
	names := map[string]bool{}
	for name, g := range gateways {
		for key, c := range g.Combos {
			if combos[[2]string{name, key}] || !safeName(key) {
				continue
			}
			for _, m := range c.Targets {
				if selected[[2]string{name, m}] {
					names["combo "+name+" "+key] = true
				}
			}
		}
		for agent, c := range clients {
			pair := [2]string{name, c.model}
			if !bound[agent] && (selected[pair] || combos[pair]) && aigateway.OnGateway(entries[name], c.url) {
				names["client "+agent] = true
			}
		}
	}
	return append([]string{}, slices.Sorted(maps.Keys(names))...)
}

// Only selected profiles affect eligibility. Evidence and rejected
// alternatives may be unavailable without invalidating the decision.
func (s Store) decision(id string, observe bool) (aidecisions.Entry, error) {
	report, err := (aidecisions.Store{Home: s.Home}).Show(id)
	if err != nil {
		return aidecisions.Entry{}, errors.New("cannot read decision. Check decisions list and the store permissions")
	}
	e := report.Decisions[0]
	if observe {
		return e, nil
	}
	if e.Historical || !e.Current {
		return aidecisions.Entry{}, errors.New("decision is not current. Choose the current decision or use --observe")
	}
	selected := map[string]bool{}
	for _, c := range e.Decision.Choices {
		selected[c.Primary.Profile] = true
		for _, f := range c.Fallbacks {
			selected[f.Profile] = true
		}
	}
	for _, ref := range e.References {
		if ref.Type == "profile" && selected[ref.ID] && ref.Status != "current" {
			return aidecisions.Entry{}, errors.New("selected profile is not current. Review decisions show or use --observe")
		}
	}
	return e, nil
}

func (s Store) Adopt(ctx context.Context, id, file string, observe, dryRun bool) (out Report, err error) {
	out = Report{Schema: "dot.ai.adoption/v1", DryRun: dryRun, Outcome: "refused", Unbound: []string{}, Unmanaged: []string{}}
	defer func() {
		if err != nil {
			out.Reason = err.Error()
			out.Outcome = "refused"
		}
	}()
	now := s.Now
	if now == nil {
		now = time.Now
	}
	start := now().UTC().Format(time.RFC3339Nano)
	decision, err := s.decision(id, observe)
	if err != nil {
		return out, err
	}
	d, err := readDeployment(file)
	if err != nil {
		return out, err
	}
	sum := digest(d)
	unbound, err := d.prepare(*decision.Decision, s.Gateways, observe)
	if err != nil {
		return out, err
	}
	out.Unbound = unbound
	// Refuse a damaged store before contacting any gateway. A writer reads
	// again under lock, after the comparison.
	if _, err = s.Adoptions(""); err != nil {
		return out, err
	}
	receipt := &Receipt{Kind: "adoption", Decision: id, DecisionChecksum: decision.Checksum, DeploymentChecksum: sum, Scope: d.Scope, Started: start, Requests: "not-sent"}
	out.Receipt = receipt
	clients := s.clients()
	reads := map[string]gatewayRead{}
	for _, b := range d.Bindings {
		g, ok := reads[b.Gateway]
		if !ok {
			g = s.read(ctx, b.Gateway)
			reads[b.Gateway] = g
			receipt.Checks = append(receipt.Checks, Check{Type: "gateway", Gateway: b.Gateway, Status: status(g.code), Code: g.code})
		}
		b.check(&out, g, clients, s.Gateways.Entries[b.Gateway])
	}
	receipt.Finished = now().UTC().Format(time.RFC3339Nano)
	out.Unmanaged = d.unmanaged(decision.Decision.Choices, reads, clients, s.Gateways.Entries)
	receipt.Result = result(receipt.Checks)
	if observe {
		receipt.Kind = "observation"
	}
	receipt.ID = digest(receipt)
	if !dryRun && (observe || receipt.Result == "match") {
		if err = s.record(*receipt); err != nil {
			return out, err
		}
	}
	switch {
	case observe:
		out.Outcome = "observed"
	case receipt.Result == "match":
		out.Outcome = "adopted"
	default:
		out.Outcome = "not-adopted"
	}
	return out, nil
}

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
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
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
		if unknownServed(code) {
			return "unknown"
		}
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

// Doctor explanations can include paths or tokens anywhere in a value.
func firstReason(reason string) string {
	if reason == "" || strings.ContainsAny(reason, `/\`) || strings.Contains(reason, "oma_") || aiprofiles.CheckText("reason", reason) != nil {
		return "Check the combo in gateway doctor"
	}
	return reason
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

// Promotion reports the entire unbound inventory. Adoption reports only
// consumers of selected routes and bound combos.
func (d deployment) promotionUnmanaged(gateways map[string]gatewayRead, clients map[string]client) []string {
	bound := map[string]bool{}
	for _, b := range d.Bindings {
		for _, model := range b.routes {
			bound["model "+b.Gateway+" "+model] = true
		}
		bound["combo "+b.Gateway+" "+b.Combo] = true
		for _, agent := range b.Clients {
			bound["client "+agent] = true
		}
	}
	items := []string{}
	add := func(name string) {
		if !bound[name] {
			items = append(items, name)
		}
	}
	for gateway, g := range gateways {
		for model, listed := range g.Listed {
			// Listed includes combo names and node-prefixed aliases.
			// A URL used as a model can yield an alias like prefix//host.
			if _, combo := g.Combos[model]; listed && !combo && publicName(model) == model {
				add("model " + gateway + " " + model)
			}
		}
		for name := range g.Combos {
			if publicName(name) == name {
				add("combo " + gateway + " " + name)
			}
		}
	}
	for agent := range clients {
		if safeName(agent) {
			add("client " + agent)
		}
	}
	slices.Sort(items)
	return items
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

// Adoption can observe an ineligible binding. Promotion needs a repair.
type eligibilityError struct {
	cause, adopt, promote string
}

func (e *eligibilityError) Error() string { return e.cause + ". " + e.adopt }

// Only selected profiles affect eligibility. Evidence and rejected
// alternatives may be unavailable without invalidating the decision.
func (s Store) decision(id string, observe bool) (aidecisions.Entry, error) {
	report, err := (aidecisions.Store{Home: s.Home}).Show(id)
	if err != nil {
		return aidecisions.Entry{}, &eligibilityError{"cannot read decision", "Check decisions list and the store permissions", "Check store permissions and choose an ID from dot ai eval decisions list for --decision, then rerun promote"}
	}
	e := report.Decisions[0]
	if observe {
		return e, nil
	}
	if e.Historical || !e.Current {
		return aidecisions.Entry{}, &eligibilityError{"decision is not current", "Choose the current decision or use --observe", "Choose the current decision from dot ai eval decisions list and rerun promote with its ID"}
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
			return aidecisions.Entry{}, &eligibilityError{"selected profile is not current", "Review decisions show or use --observe", "Check the references with dot ai eval decisions show, restore the selected profile and rerun promote"}
		}
	}
	return e, nil
}

// Options selects what Adopt does beside the comparison.
type Options struct {
	Observe bool
	DryRun  bool
	// Send asks each combo and route once when every other check matches.
	Send bool
	// Announce gets the gateway and name of each request before the first one.
	Announce func(names []string)
}

func (s Store) Adopt(ctx context.Context, id, file string, opts Options) (out Report, err error) {
	return s.adopt(ctx, id, file, opts, false)
}

// A promotion must still compare the applied state if the receipt store is damaged.
func (s Store) adopt(ctx context.Context, id, file string, opts Options, comparisonOnly bool) (out Report, err error) {
	observe, dryRun := opts.Observe, opts.DryRun
	out = Report{Schema: "dot.ai.adoption/v1", DryRun: dryRun, Outcome: "refused", Unbound: []string{}, Unmanaged: []string{}}
	defer func() {
		if err != nil {
			out.Reason = err.Error()
			out.Outcome = "refused"
		}
	}()
	if opts.Send && dryRun {
		return out, errors.New("--send cannot be combined with --dry-run. Drop one of them")
	}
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
	var questions []question
	if opts.Send {
		if questions, err = d.questions(s); err != nil {
			return out, err
		}
	}
	// Refuse a damaged store before contacting any gateway. A writer reads
	// again under lock, after the comparison.
	if !comparisonOnly {
		if _, err = s.Adoptions(""); err != nil {
			return out, err
		}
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
	if len(questions) > 0 && result(receipt.Checks) == "match" {
		if opts.Announce != nil {
			names := make([]string, len(questions))
			for i, q := range questions {
				names[i] = q.gateway + " " + q.Model
			}
			opts.Announce(names)
		}
		if err = receipt.ask(ctx, questions); err != nil {
			out.Receipt = nil
			return out, err
		}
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

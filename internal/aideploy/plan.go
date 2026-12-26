package aideploy

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

// PlanOptions carries the inputs a promotion plan is built from. The same inputs are used for confirmation.
type PlanOptions struct {
	Decision   string
	Deployment string
	// Models supplies aimodels.Options for the client planners.
	Models aimodels.Options
	// Getenv reads environment variables, for agent home overrides.
	Getenv func(string) string
	// Send and Announce are used only when confirming a plan.
	Send     bool
	Announce func([]string)
}

type PromotionOperation struct {
	Kind    string   `json:"kind"`
	Gateway string   `json:"gateway"`
	Object  string   `json:"object"`
	Before  []string `json:"before,omitempty"`
	After   []string `json:"after,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Context int      `json:"context_tokens,omitempty"`
	Files   []string `json:"files,omitempty"`
	Fields  []string `json:"fields,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	Detail  string   `json:"detail,omitempty"`
	digests []string
	// Private writer inputs from the replan. Never serialize these.
	node, model string
	combo       map[string]any
	edits       aimodels.GatewayEditPlan
}

type PromotionBlocker struct {
	Code    string `json:"code"`
	Gateway string `json:"gateway,omitempty"`
	Object  string `json:"object,omitempty"`
	Message string `json:"message"`
}

type PromotionPlan struct {
	Schema               string               `json:"schema"`
	DryRun               bool                 `json:"dry_run"`
	Decision             string               `json:"decision"`
	DecisionChecksum     string               `json:"decision_checksum"`
	DeploymentChecksum   string               `json:"deployment_checksum"`
	Result               string               `json:"result"`
	Fingerprint          string               `json:"fingerprint,omitempty"`
	Operations           []PromotionOperation `json:"operations"`
	Blockers             []PromotionBlocker   `json:"blockers"`
	Serving              string               `json:"serving"`
	ServingChecksNotDone []string             `json:"serving_checks_not_done,omitempty"`
	ServingReport        *ServingReport       `json:"serving_report,omitempty"`
	Pending              []string             `json:"running_or_interrupted,omitempty"`
	FingerprintNote      string               `json:"fingerprint_note,omitempty"`
	Unbound              []string             `json:"unbound"`
	Unmanaged            []string             `json:"unmanaged"`
	Reason               string               `json:"reason,omitempty"`
	// Bind request preflight to the same file and routes as the fingerprint.
	dep deployment
}

type planState struct {
	ctx      context.Context
	s        Store
	opts     PlanOptions
	decision aidecisions.Entry
	dep      deployment
	clients  map[string]client
	reads    map[string]gatewayRead
	// boundCombos holds the stored-form digest of each distinct bound
	// combo, read only for the fingerprint, so a stored-field change
	// that leaves targets and first route intact still changes it.
	boundCombos  []string
	boundDigests []string
	plan         *PromotionPlan
	// seen remembers the first check of each kind per object, so a
	// later check for the same object does not plan a second operation.
	seen map[[2]string]bool
}

// NewPromotionPlan initializes the public report even if configuration loading fails.
func NewPromotionPlan(decision string) PromotionPlan {
	return PromotionPlan{
		Schema: "dot.ai.gateway.promote/v1", DryRun: true, Decision: publicName(decision),
		Operations: []PromotionOperation{}, Blockers: []PromotionBlocker{},
		Serving: "unread", ServingChecksNotDone: []string{"device", "memory", "port", "route", "variant", "occupant", "interruption"},
		Unbound: []string{}, Unmanaged: []string{},
	}
}

// PlanPromotion builds the read-only promotion plan for a decision and a
// deployment file. It makes GET-only gateway reads and plans local edits
// without writing anything.
func (s Store) PlanPromotion(ctx context.Context, opts PlanOptions) (out PromotionPlan, err error) {
	out = NewPromotionPlan(opts.Decision)
	defer func() {
		if err != nil {
			if e, ok := err.(*eligibilityError); ok {
				err = errors.New(e.cause + ". " + e.promote)
			}
			out.Result = "refused"
			out.Reason = err.Error()
		}
	}()
	doc, err := s.readJournal()
	if err != nil {
		return out, err
	}
	for _, p := range doc.Promotions {
		if p.State == "pending" {
			out.Pending = append(out.Pending, p.ID)
		}
	}
	decision, err := s.decision(opts.Decision, false)
	if err != nil {
		return out, err
	}
	out.DecisionChecksum = decision.Checksum
	d, err := readDeployment(opts.Deployment)
	if err != nil {
		return out, err
	}
	out.Serving = "not-declared"
	out.DeploymentChecksum = digest(d)
	if d.Serving != nil {
		out.Serving = "declared"
	}
	unbound, err := d.prepare(*decision.Decision, s.Gateways, false)
	if err != nil {
		return out, err
	}
	out.Unbound = unbound
	st := &planState{ctx: ctx, s: s, opts: opts, decision: decision, dep: d, plan: &out,
		clients: s.clients(), reads: map[string]gatewayRead{}, seen: map[[2]string]bool{}}
	for _, b := range d.Bindings {
		st.binding(b)
	}
	out.Unmanaged = d.promotionUnmanaged(st.reads, st.clients)
	if d.Serving != nil {
		var profiles []aiprofiles.Profile
		if list, err := aiprofiles.NewCatalog(s.Home).List(); err == nil {
			profiles = list
		}
		report := CheckServing(*d.Serving, d.Bindings, *decision.Decision, profiles)
		out.ServingReport = &report
		out.ServingChecksNotDone = nil
		for _, check := range report.Checks {
			switch check.Status {
			case "blocked":
				st.blocker("serving-"+check.Name, "", "", "Serving check "+check.Name+" is blocked (declared, not verified): "+check.Reason)
			case "unknown":
				st.blocker("serving-"+check.Name+"-unknown", "", "", "Serving check "+check.Name+" is unknown (declared, not verified): "+check.Reason)
			}
		}
	}
	// Part 4 applies model additions, then combo changes, then client
	// edits, regardless of binding order.
	rank := map[string]int{"model-add": 0, "combo-set": 1, "client-model": 2}
	slices.SortStableFunc(out.Operations, func(a, b PromotionOperation) int { return rank[a.Kind] - rank[b.Kind] })
	switch {
	case len(out.Blockers) > 0:
		out.Result = "blocked"
	case out.ServingReport != nil && len(out.ServingReport.Changes) > 0:
		out.Result = "serving-change"
	case len(out.Operations) > 0:
		out.Result = "ready"
	default:
		out.Result = "nothing-to-do"
	}
	if out.Result == "ready" {
		out.Fingerprint = st.fingerprint()
		// A name discovered through a gateway or a client can be unsuitable
		// for the journal even when the public deployment file is valid.
		if !pending(out, s.timestamp()).valid() {
			st.blocker("refused", "", "", "Cannot record the planned operations safely. Check gateway and client names and rerun promote")
			out.Result, out.Fingerprint = "blocked", ""
			return out, nil
		}
		out.FingerprintNote = "An equal fingerprint means an equal plan on equal state and grants nothing."
		if opts.Send {
			out.dep = d
		}
	}
	return out, nil
}

func (st *planState) gatewayRead(name string) gatewayRead {
	if g, ok := st.reads[name]; ok {
		return g
	}
	g := st.s.read(st.ctx, name)
	if g.code == "no-token" {
		st.blocker(g.code, name, name, "Missing or invalid scoped management token for gateway "+name+". Set a scoped management token in the configured environment variable and rerun promote")
	} else if g.code != "" {
		st.blocker(g.code, name, name, "Cannot read gateway "+name+". Check gateway access and the management token, then rerun promote")
	}
	st.reads[name] = g
	return g
}

func (st *planState) target(name string) aigateway.Target {
	t, err := st.s.Manager.ResolveGateway(st.s.Gateways, name)
	if err != nil {
		// Reachable only when a gateway read already failed; the read
		// produced a blocker, so a zero target is safe here.
		return aigateway.Target{}
	}
	return t
}

func (st *planState) blocker(code, gateway, object, message string) {
	// Gateway transport errors can include the management URL.
	if code == "refused" && (!safeName(message) || strings.Contains(message, "oma_") || strings.Contains(message, " /")) {
		message = "Cannot plan the change. Check gateway access and the object with dot ai gateway doctor, then rerun promote"
	}
	st.plan.Blockers = append(st.plan.Blockers, PromotionBlocker{Code: code, Gateway: gateway, Object: object, Message: message})
}

func (st *planState) binding(b binding) {
	g := st.gatewayRead(b.Gateway)
	entry := st.s.Gateways.Entries[b.Gateway]
	var report Report
	report.Receipt = &Receipt{}
	b.check(&report, g, st.clients, entry)
	for _, c := range report.Receipt.Checks {
		switch c.Type {
		case "route":
			if c.Code == "not-listed" {
				st.modelAdd(b, c.Name)
			} else if c.Code != "" {
				st.blocker(c.Code, b.Gateway, c.Name, fmt.Sprintf("route %s on gateway %s is %s. Check the gateway, then rerun promote", c.Name, b.Gateway, c.Code))
			}
		case "combo-targets":
			switch c.Code {
			case "missing-combo":
				st.blocker("missing-combo", b.Gateway, b.Combo, "combo "+b.Combo+" does not exist on gateway "+b.Gateway+". Create it in OmniRoute, then rerun promote")
			case "ambiguous-target":
				st.blocker("ambiguous-target", b.Gateway, b.Combo, "combo "+b.Combo+" on gateway "+b.Gateway+" has a step dot cannot read. Inspect the combo with dot ai gateway doctor, repair the step in OmniRoute and rerun promote")
			case "missing-target", "extra-target", "other-order":
				st.comboSet(b)
			case "":
				st.boundComboDigest(b)
			case "not-read":
				st.blocker(c.Code, b.Gateway, b.Combo, "combo-targets for "+b.Combo+" could not be read on "+b.Gateway+". Check gateway access and rerun promote")
			}
		case "combo-first":
			switch c.Code {
			case "other-first":
				// A replacement also changes the first step. Only an unchanged
				// list needs a separate diagnosis.
				combo := g.Combos[b.Combo]
				if slices.Equal(combo.Targets, b.routes) {
					st.blocker("other-first", b.Gateway, b.Combo, "combo "+b.Combo+" on gateway "+b.Gateway+" already has the expected targets, but its first step is not the expected first route. "+promotionReason(combo.Reason))
				}
			case "undetermined":
				st.blocker("undetermined", b.Gateway, b.Combo, "combo "+b.Combo+" on gateway "+b.Gateway+" has no determined first route. "+promotionReason(g.Combos[b.Combo].Reason))
			case "not-read":
				cause := "gateway access failed"
				if g.code == "" {
					cause = "the combo is missing"
				}
				st.blocker(c.Code, b.Gateway, b.Combo, "combo-first for "+b.Combo+" could not be read on "+b.Gateway+" because "+cause+". Check the combo with dot ai gateway doctor and rerun promote")
			}
		case "client":
			switch c.Code {
			case "other-model":
				st.clientModel(b, c)
			case "other-gateway":
				st.blocker("other-gateway", b.Gateway, c.Name, "client "+c.Name+" is not on gateway "+b.Gateway+". Review the agent switch with dot ai gateway use "+b.Gateway+" --dry-run, then run dot ai gateway use "+b.Gateway+" and rerun promote")
			case "no-fallback-order":
				st.blocker("no-fallback-order", b.Gateway, c.Name, "client "+c.Name+" uses a fallback route with no combo, so its order cannot be checked. Bind a combo for task "+b.Task+" in --deployment and rerun promote")
			case "not-configured":
				st.blocker(c.Code, b.Gateway, c.Name, "client "+c.Name+" has no active model. Configure its model on the bound gateway and rerun promote")
			case "config-unreadable":
				st.blocker(c.Code, b.Gateway, c.Name, "client "+c.Name+" has unreadable settings. Check its config and file permissions with dot ai models, then rerun promote")
			}
		}
	}
}

func promotionReason(reason string) string {
	const next = "Inspect the combo with dot ai gateway doctor, correct the routing settings and rerun promote"
	if reason == "" || strings.Contains(reason, "--") || firstReason(reason) != reason {
		return next
	}
	return strings.TrimSuffix(reason, ".") + ". " + next
}

// Writer flags and instructions apply to standalone edits, not to promote.
func (st *planState) plannerRefusal(gateway, object string, err error) {
	message := strings.TrimSuffix(err.Error(), ".")
	if strings.HasPrefix(message, "invalid --context") {
		message = "Invalid profile context window. Correct the token count in the selected profile"
	} else if strings.Contains(message, "--") {
		message, _, _ = strings.Cut(message, ". ")
		if strings.Contains(message, "--") {
			message = "Gateway planner rejected the route or its settings"
		}
	}
	st.blocker("refused", gateway, object, message+". Check the binding with dot ai gateway routes and rerun promote")
}

func (st *planState) modelAdd(b binding, model string) {
	key := [2]string{"model-add", b.Gateway + "\x00" + model}
	if st.seen[key] {
		return
	}
	st.seen[key] = true
	t := st.target(b.Gateway)
	routes, err := st.s.Manager.Routes(st.ctx, t)
	if err != nil {
		st.blocker("refused", b.Gateway, model, "gateway "+b.Gateway+" could not be read for planning. Check the gateway, then rerun promote")
		return
	}
	node, bare, ok := nodeFor(routes, model)
	if !ok {
		st.blocker("unknown-node", b.Gateway, model, "model "+model+" is not listed on gateway "+b.Gateway+" and no known node can add it. Check the gateway nodes, then rerun promote")
		return
	}
	// The first addition changes the node's manual-model digest. Even
	// distinct routes using its ID and prefix share that same state.
	nodeKey := [2]string{"model-add-node", b.Gateway + "\x00" + node}
	if st.seen[nodeKey] {
		st.blocker("refused", b.Gateway, model, "Only one model can be added to node "+publicName(node)+" on gateway "+b.Gateway+" per plan. Run dot ai gateway model add for the required models first, then rerun promote with --dry-run")
		return
	}
	contextTokens, consistent := st.profileContext(b, model)
	if !consistent {
		st.blocker("refused", b.Gateway, model, "Selected profiles declare conflicting context_tokens for "+model+" on "+b.Gateway+". Choose a decision with consistent context sizes and rerun promote")
		return
	}
	preview, err := st.s.Manager.ModelAdd(st.ctx, t, node, bare, contextTokens, true)
	if err != nil {
		st.plannerRefusal(b.Gateway, model, err)
		return
	}
	if preview.ModelID != bare {
		st.blocker("refused", b.Gateway, model, "model add would change the upstream model ID. Check the node prefix with dot ai gateway routes and select the exact route before retrying")
		return
	}
	op := PromotionOperation{Kind: "model-add", Gateway: b.Gateway, Object: model, After: []string{model}, Context: contextTokens}
	row, models, err := st.s.Manager.NodeState(st.ctx, t, node)
	if err != nil {
		st.plannerRefusal(b.Gateway, model, err)
		return
	}
	op.node, op.model = node, bare
	op.digests = []string{nodeDigest(row, models)}
	st.seen[nodeKey] = true
	st.plan.Operations = append(st.plan.Operations, op)
}

func (st *planState) boundComboDigest(b binding) {
	key := b.Gateway + "\x00" + b.Combo
	if slices.Contains(st.boundCombos, key) {
		return
	}
	raw, err := st.s.Manager.ComboRaw(st.ctx, st.target(b.Gateway), b.Combo)
	if err != nil {
		st.blocker("refused", b.Gateway, b.Combo, "gateway "+b.Gateway+" could not be read for planning. Check the gateway, then rerun promote")
		return
	}
	st.boundCombos = append(st.boundCombos, key)
	st.boundDigests = append(st.boundDigests, digest(raw))
}

func (st *planState) comboSet(b binding) {
	key := [2]string{"combo-set", b.Gateway + "\x00" + b.Combo}
	if st.seen[key] {
		return
	}
	st.seen[key] = true
	t := st.target(b.Gateway)
	res, err := st.s.Manager.ComboSet(st.ctx, t, b.Combo, b.routes, true)
	if err != nil {
		st.plannerRefusal(b.Gateway, b.Combo, err)
		return
	}
	// Adoption compares plain model steps. A bare combo name can become
	// a reference in the writer even when it is listed as a route.
	after, ok := res.After.([]string)
	if !ok || !slices.Equal(after, b.routes) || slices.ContainsFunc(after, func(target string) bool { return strings.HasPrefix(target, "combo:") }) {
		st.blocker("refused", b.Gateway, b.Combo, "combo set would store a reference instead of the expected model. Select a provider-prefixed model route and rerun promote")
		return
	}
	before, _ := res.Before.([]string)
	op := PromotionOperation{Kind: "combo-set", Gateway: b.Gateway, Object: b.Combo, After: after}
	for _, target := range before {
		op.Before = append(op.Before, publicName(target))
		if !slices.Contains(b.routes, target) {
			op.Removed = append(op.Removed, publicName(target))
		}
	}
	raw, err := st.s.Manager.ComboRaw(st.ctx, t, b.Combo)
	if err != nil {
		st.plannerRefusal(b.Gateway, b.Combo, err)
		return
	}
	op.combo = raw
	op.digests = []string{digest(raw)}
	st.plan.Operations = append(st.plan.Operations, op)
}

func (st *planState) clientModel(b binding, c Check) {
	key := [2]string{"client-model", c.Name}
	if st.seen[key] {
		return
	}
	st.seen[key] = true
	cl := st.clients[c.Name]
	want := b.model()
	plan, err := aimodels.PlanGatewayEdits(st.ctx, st.opts.Models, st.getenv(), aimodels.GatewayEditRequest{
		Action: "replace-model", Old: cl.model, New: want, Gateway: b.Gateway,
		GatewayURL: cl.url, Agent: c.Name,
	})
	if err != nil {
		message := "client " + c.Name + " cannot be edited for the requested model. Check its config with dot ai models, then rerun promote"
		if errors.Is(err, aimodels.ErrOpenCodeModel) {
			message = "client " + c.Name + " " + aimodels.ErrOpenCodeModel.Error() + " (" + publicName(want) + "). Configure that entry under the selected provider, then rerun promote"
		}
		st.blocker("refused", b.Gateway, c.Name, message)
		return
	}
	files := plan.EditedFiles()
	if len(files) == 0 || c.Name == "pi" && !slices.ContainsFunc(plan.Fields, func(f aimodels.GatewayField) bool { return f.Field == "/defaultModel" }) {
		st.blocker("refused", b.Gateway, c.Name, "client "+c.Name+" requests "+publicName(cl.model)+" but its active model cannot be changed. Check its config with dot ai models, then rerun promote")
		return
	}
	op := PromotionOperation{Kind: "client-model", Gateway: b.Gateway, Object: c.Name, Before: []string{publicName(cl.model)}, After: []string{want}}
	op.edits = plan
	for _, f := range files {
		op.Files = append(op.Files, fileLabel(st.opts.Models.Home, f.File))
		op.digests = append(op.digests, aieval.FileDigest(f.Before))
	}
	for _, field := range plan.Fields {
		op.Fields = append(op.Fields, fieldLabel(st.opts.Models.Home, field.File, field.Field))
	}
	for _, skipped := range plan.Skipped {
		op.Skipped = append(op.Skipped, fieldLabel(st.opts.Models.Home, skipped.File, skipped.Field))
	}
	st.plan.Operations = append(st.plan.Operations, op)
}

// publicName shows a discovered model only when it is a public name;
// a local path or URL stays out of the report.
func publicName(s string) string {
	if safeName(s) {
		return s
	}
	return "(omitted)"
}

// Config pointers can include provider names supplied by the client.
func fieldLabel(home, file, pointer string) string {
	for _, part := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		if !safeName(strings.ReplaceAll(part, "~1", "/")) {
			pointer = "(omitted)"
			break
		}
	}
	return fileLabel(home, file) + " " + pointer
}

// fileLabel names a config file the way a reader sees it: relative to
// the agent home when it lives there, else its base name. Absolute
// paths never reach the report.
func fileLabel(home, file string) string {
	if home != "" && strings.HasPrefix(file, home+"/") {
		return strings.TrimPrefix(file, home+"/")
	}
	return filepath.Base(file)
}

func (st *planState) getenv() func(string) string {
	if st.opts.Getenv != nil {
		return st.opts.Getenv
	}
	if st.s.Getenv != nil {
		return st.s.Getenv
	}
	return nil
}

// An addition serves every task bound to this gateway and route. An
// omitted context is not a declaration, while an explicit zero is.
func (st *planState) profileContext(b binding, model string) (int, bool) {
	tasks := map[string]bool{b.Task: true}
	for _, other := range st.dep.Bindings {
		if other.Gateway == b.Gateway {
			tasks[other.Task] = true
		}
	}
	var value *int64
	for _, choice := range st.decision.Decision.Choices {
		if !tasks[choice.Task] {
			continue
		}
		for _, sel := range append([]aidecisions.Selection{choice.Primary}, choice.Fallbacks...) {
			if sel.Variant == nil || sel.Variant.ContextTokens == nil {
				continue
			}
			for _, route := range sel.Routes {
				if route.Gateway != b.Gateway || route.Model != model {
					continue
				}
				if value != nil && *value != *sel.Variant.ContextTokens {
					return 0, false
				}
				value = sel.Variant.ContextTokens
			}
		}
	}
	if value == nil {
		return 0, true
	}
	return int(*value), true
}

func (st *planState) fingerprint() string {
	ops := make([]any, 0, len(st.plan.Operations))
	for _, op := range st.plan.Operations {
		ops = append(ops, map[string]any{
			"kind": op.Kind, "gateway": op.Gateway, "object": op.Object,
			"before": op.Before, "after": op.After, "removed": op.Removed,
			"context_tokens": op.Context, "files": op.Files, "fields": op.Fields, "skipped": op.Skipped,
			"digests": op.digests,
		})
	}
	return digest(map[string]any{
		"decision_checksum":   st.plan.DecisionChecksum,
		"deployment_checksum": st.plan.DeploymentChecksum,
		"bound_combos":        st.boundDigests,
		"operations":          ops,
	})
}

// nodeFor picks the node a not-listed model can be added to: exactly one
// known node whose prefix matches the model's prefix. The bare model ID
// drops that prefix.
func nodeFor(routes aigateway.Routes, model string) (string, string, bool) {
	prefix, bare, ok := strings.Cut(model, "/")
	if !ok || prefix == "" || bare == "" {
		return "", "", false
	}
	var found []aigateway.Node
	for _, n := range routes.Nodes {
		if n.Prefix == prefix || n.ID == prefix {
			found = append(found, n)
		}
	}
	if len(found) != 1 {
		return "", "", false
	}
	return found[0].ID, bare, true
}

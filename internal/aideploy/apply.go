package aideploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
)

type PromotionReport struct {
	Schema    string     `json:"schema"`
	DryRun    bool       `json:"dry_run"`
	Outcome   string     `json:"outcome"`
	Reason    string     `json:"reason"`
	Promotion *Promotion `json:"promotion"`
}

func nodeDigest(row map[string]any, models []map[string]any) string {
	return digest(map[string]any{"node": row, "manual_models": models})
}

// ApplyPromotion never takes operations from the caller. The fingerprint
// authorizes only the fresh plan made under the gateway change lock.
func (s Store) ApplyPromotion(ctx context.Context, opts PlanOptions, fingerprint string) (PromotionReport, error) {
	out := PromotionReport{Schema: "dot.ai.gateway.promotion/v1", Outcome: "refused"}
	refuse := func(why string) (PromotionReport, error) {
		out.Reason = why + ". Run promote with --dry-run again before confirming"
		return out, errors.New(out.Reason)
	}
	unlock, err := s.Manager.LockChange()
	if err != nil {
		return refuse("Cannot lock gateway changes. Check permissions and wait for other changes to finish")
	}
	defer unlock()
	doc, err := s.readJournal()
	if err != nil || doc.settle(ctx, s, opts) != nil {
		return refuse(errJournal.Error())
	}
	plan, err := s.PlanPromotion(ctx, opts)
	switch {
	case err != nil:
		return refuse("Cannot plan the change. " + plan.Reason)
	case plan.Result == "blocked":
		return refuse("The plan is blocked. Review the listed blockers")
	case plan.Result == "nothing-to-do":
		return refuse("Nothing to do. The deployment already matches the decision")
	case plan.Result == "serving-change":
		return refuse("Complete the serving change and update the deployment declarations")
	case plan.Result != "ready" || fingerprint == "" || plan.Fingerprint != fingerprint:
		return refuse("The fingerprint does not match the fresh plan")
	}
	var questions []question
	if opts.Send {
		questions, err = plan.dep.questions(s)
		if err != nil {
			return refuse(err.Error())
		}
	}
	p := pending(plan, s.timestamp())
	if !p.valid() || slices.ContainsFunc(doc.Promotions, func(old Promotion) bool { return p.ID == old.ID }) {
		return refuse("Invalid or repeated promotion. Check the clock and identifiers")
	}
	doc.Promotions = append(doc.Promotions, p)
	if err = doc.save(s); err != nil {
		return refuse(errJournal.Error())
	}
	out.Promotion = &doc.Promotions[len(doc.Promotions)-1]
	reason, err := doc.run(ctx, s, opts, plan, questions)
	out.Outcome = out.Promotion.State
	if err != nil {
		out.Outcome = "degraded"
		out.Promotion.State = out.Outcome
		reason = err.Error()
	}
	if out.Outcome == "degraded" {
		reason += ". Run promote with --dry-run again to complete the change, or use rollback"
	}
	out.Reason = reason
	if out.Outcome == "verified" || out.Outcome == "applied" && !opts.Send {
		return out, nil
	}
	return out, errors.New(reason)
}

func (doc *journal) run(ctx context.Context, s Store, opts PlanOptions, plan PromotionPlan, questions []question) (string, error) {
	p := &doc.Promotions[len(doc.Promotions)-1]
	reason := "The final comparison did not match or could not be completed"
	for i, op := range plan.Operations {
		j := &p.Operations[i]
		j.Status = "started"
		if err := doc.save(s); err != nil {
			return "", err
		}
		if cause := j.write(ctx, s, op); cause != "" {
			j.observe(ctx, s, opts)
			reason = j.Kind + " failed on " + j.Gateway + " (" + j.Object + "). " + cause
			if j.Note != "" {
				reason += ". " + j.Note
			}
			p.State = "degraded"
		} else {
			j.Status, j.Seen = "done", "after"
		}
		if p.State == "degraded" {
			break
		}
		if err := doc.save(s); err != nil {
			return "", err
		}
	}
	if p.State == "pending" {
		comparison, err := s.adopt(ctx, opts.Decision, opts.Deployment, Options{DryRun: true}, true)
		r := comparison.Receipt
		if err == nil && r.Result == "match" && r.DecisionChecksum == p.DecisionChecksum && r.DeploymentChecksum == p.DeploymentChecksum {
			reason = "Configuration matched. A running agent session keeps its model until restarted"
			if s.record(*r) != nil {
				reason += ". Could not store the receipt. Check the adoption store and run adopt again"
			} else {
				p.Receipt = r.ID
			}
			if opts.Send {
				// Persist the configuration receipt before any paid request.
				// A stopped process leaves a pending entry for recovery.
				if err := doc.save(s); err != nil {
					return "", err
				}
				message, err := doc.verify(ctx, s, questions, opts.Announce)
				if err != nil {
					return "", err
				}
				reason += ". " + message
			} else {
				p.State = "applied"
			}
		} else {
			p.State = "degraded"
		}
	}
	p.Finished = s.timestamp()
	return reason, doc.save(s)
}

func (doc *journal) verify(ctx context.Context, s Store, questions []question, announce func([]string)) (string, error) {
	p := &doc.Promotions[len(doc.Promotions)-1]
	announceQuestions(questions, announce)
	interrupted := false
	for i, q := range questions {
		// Save the preceding reply and the next in-flight check atomically.
		// The final reply is saved with the outcome in run. A matching
		// prefix alone can never look like a completed verification.
		p.Requests = "sent"
		p.Checks = append(p.Checks, q.check("served-unknown"))
		if err := doc.save(s); err != nil {
			p.Checks = p.Checks[:i]
			if i == 0 {
				p.Requests = "not-sent"
			}
			return "", err
		}
		check, stopped := q.ask(ctx)
		if stopped {
			interrupted = true
			break
		}
		p.Checks[i] = check
	}
	p.State = p.servedState()
	switch p.State {
	case "verified":
		return "All served models matched", nil
	case "degraded":
		return "A served model differed from the expected model", nil
	default:
		if interrupted {
			return "Request verification was interrupted. Review the checks before retrying with dot ai eval adopt --send", nil
		}
		return "Could not verify every served model. Check the request results and retry with dot ai eval adopt --send", nil
	}
}

// Return only fixed guidance. Writer errors can contain paths, gateway
// responses and token variable names that must never reach the report.
func (j *JournalOperation) write(ctx context.Context, s Store, op PromotionOperation) string {
	if ctx.Err() != nil {
		return "Promotion canceled. Check the recorded state before retrying"
	}
	if j.Kind == "client-model" {
		changes, err := aimodels.ApplyGatewayEdits(ctx, op.edits)
		for i, c := range changes {
			j.Files[i].Backup = publicName(filepath.Base(c.Backup))
		}
		if err != nil {
			if strings.Contains(err.Error(), "changed since discovery") {
				return "Config changed since planning or is unreadable. Review the agent settings with dot ai models"
			}
			return "Cannot back up or write the config. Check file permissions, locks and disk space"
		}
		if j.configState(filepath.Dir(op.edits.EditedFiles()[0].File)) != "after" {
			return "Config read-back failed or differs. Check the agent settings with dot ai models"
		}
		return ""
	}
	t, err := s.Manager.ResolveGateway(s.Gateways, j.Gateway)
	if err != nil {
		return "Cannot resolve the gateway. Check the gateway name in ai.gateways"
	}
	var res aigateway.WriteResult
	switch j.Kind {
	case "model-add":
		row, models, e := s.Manager.NodeState(ctx, t, j.Node)
		if e != nil {
			return gatewayFailure(e)
		}
		if nodeDigest(row, models) != j.Before {
			return "Node or manual models changed since planning. Check dot ai gateway routes"
		}
		res, err = s.Manager.ModelAdd(ctx, t, j.Node, j.Model, j.Context, false)
	case "combo-set":
		res, err = s.Manager.ComboSetExpected(ctx, t, j.Object, j.Targets, op.combo)
	}
	if res.Snapshot != "" {
		j.Snapshot = publicName(filepath.Base(res.Snapshot))
	}
	if len(res.Notes) > 0 {
		j.Note = res.Notes[0]
	}
	if err != nil {
		return gatewayFailure(err)
	}
	j.After = digest(res.ReadModels)
	return ""
}

func gatewayFailure(err error) string {
	var read *aigateway.ReadBackError
	var httpErr *aigateway.HTTPError
	switch {
	case errors.As(err, &read):
		return "Gateway read-back failed or differs. Compare dot ai gateway routes with the snapshot"
	case errors.As(err, &httpErr) && httpErr.Status >= 400 && httpErr.Status < 500:
		if httpErr.Status == http.StatusUnauthorized || httpErr.Status == http.StatusForbidden {
			return fmt.Sprintf("Gateway refused the request (HTTP %d). Check the management token and its write scope", httpErr.Status)
		}
		return fmt.Sprintf("Gateway refused the request (HTTP %d). Check the target with dot ai gateway routes", httpErr.Status)
	case strings.HasPrefix(err.Error(), "gateway write result is uncertain"), errors.As(err, &httpErr) && httpErr.Method != http.MethodGet:
		return "Gateway write result is uncertain. Compare dot ai gateway routes with the snapshot before retrying"
	case strings.Contains(err.Error(), "changed after planning"), strings.Contains(err.Error(), "changed while dot was preparing"):
		return "Gateway state changed since planning. Check dot ai gateway routes"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "Gateway request canceled or timed out. Check dot ai gateway routes"
	default:
		return "Gateway preflight or snapshot failed. Check dot ai gateway routes, management access and local backup permissions"
	}
}

// A single agent may need several files. Partial replacement is drift.
func (j JournalOperation) configState(dir string) string {
	var state string
	for _, f := range j.Files {
		file, seen := f.inspect(dir)
		if file.current == nil {
			return "not-read"
		}
		if seen == "drift" {
			return "other"
		}
		if state != "" && state != seen {
			state = "other"
		} else {
			state = seen
		}
	}
	return state
}

func (j *JournalOperation) observe(ctx context.Context, s Store, opts PlanOptions) {
	// A canceled mutation can already have taken effect. Bound only the
	// follow-up read independently, never another write.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	j.Seen = j.read(readCtx, s, opts)
	if j.Seen == "after" {
		j.Status, j.Note = "done", "confirmed-by-read"
	}
}

func (j *JournalOperation) read(ctx context.Context, s Store, opts PlanOptions) string {
	if j.Kind == "client-model" {
		env := opts.Getenv
		if env == nil {
			env = s.Getenv
		}
		agents, _ := aimodels.Discover(s.Home, env)
		for _, a := range agents {
			if a.Agent == j.Object {
				return j.configState(filepath.Dir(a.Source))
			}
		}
		return "not-read"
	}
	t, err := s.Manager.ResolveGateway(s.Gateways, j.Gateway)
	if err != nil {
		return "not-read"
	}
	if j.Kind == "combo-set" {
		raw, err := s.Manager.ComboRaw(ctx, t, j.Object)
		if err != nil {
			return "not-read"
		}
		current := digest(raw["models"])
		if current == j.Before {
			return "before"
		}
		if j.After != "" {
			if current == j.After {
				return "after"
			}
			return "other"
		}
		if j.Steps.Matches(raw, j.Targets) {
			j.After = current
			return "after"
		}
	} else {
		row, models, err := s.Manager.NodeState(ctx, t, j.Node)
		if err != nil {
			return "not-read"
		}
		if nodeDigest(row, models) == j.Before {
			return "before"
		}
		for _, m := range models {
			n, _ := m["inputTokenLimit"].(float64)
			if m["id"] == j.Model && (j.Context == 0 || int(n) == j.Context) {
				j.After = digest(models)
				return "after"
			}
		}
	}
	return "other"
}

// settle runs only for the lock holder. Never replay a started write.
func (doc *journal) settle(ctx context.Context, s Store, opts PlanOptions) error {
	for i := range doc.Promotions {
		p := &doc.Promotions[i]
		if p.State != "pending" {
			continue
		}
		for k := range p.Operations {
			j := &p.Operations[k]
			if j.Rollback == "started" {
				j.observeUndo(ctx, s)
			} else if j.Rollback == "" && j.Status == "started" {
				j.observe(ctx, s, opts)
			}
		}
		p.State = "degraded"
		if p.Finished == "" {
			p.Finished = s.timestamp()
		}
		if err := doc.save(s); err != nil {
			return err
		}
	}
	return nil
}

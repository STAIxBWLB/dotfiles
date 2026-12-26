package aideploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

// The preflight retains the exact inputs it checked. The existing writers
// compare them again under their own locks or immediately before PATCH.
type rollbackCheck struct {
	op     *JournalOperation
	raw    map[string]any
	steps  []any
	files  []restoreFile
	advice []string
}

type restoreFile struct {
	path, target    string
	current, backup []byte
}

const rollbackAdvice = "The decision stays current. Adopt now differs. A lasting return needs a new decision."

// RollbackPromotion uses the journal alone, even for a superseded decision.
// A dry run observes interrupted writes in memory without touching the lock.
func (s Store) RollbackPromotion(ctx context.Context, id string, dryRun bool) (PromotionReport, error) {
	out := PromotionReport{Schema: "dot.ai.gateway.promotion/v1", DryRun: dryRun, Outcome: "refused"}
	fail := func(reason string) (PromotionReport, error) {
		out.Reason = reason
		return out, errors.New(reason)
	}
	if !dryRun {
		unlock, err := s.Manager.LockChange()
		if err != nil {
			return fail("Cannot lock gateway changes. Check permissions and wait for other changes to finish")
		}
		defer unlock()
	}
	doc, err := s.readJournal()
	if err != nil || !dryRun && doc.settle(ctx, s, PlanOptions{Getenv: s.Getenv}) != nil {
		return fail(errJournal.Error())
	}
	idx := slices.IndexFunc(doc.Promotions, func(p Promotion) bool { return p.ID == id })
	if idx < 0 {
		return fail("Unknown promotion. List the journal with promotions")
	}
	p := &doc.Promotions[idx]
	out.Promotion = p
	if p.State == "rolled-back" {
		return fail("Already rolled back. " + rollbackAdvice)
	}
	if p.State == "pending" {
		p.Note = "running or interrupted"
		for i := range p.Operations {
			j := &p.Operations[i]
			if j.Status == "started" && j.Rollback == "" {
				j.observe(ctx, s, PlanOptions{Getenv: s.Getenv})
			}
		}
	}
	var checks []rollbackCheck
	var problems []string
	for i := range p.Operations {
		j := &p.Operations[i]
		c := rollbackCheck{op: j}
		switch problem := c.check(ctx, s); {
		case problem != "":
			j.Rollback = problem
			problems = append(problems, j.label()+": "+problem+". "+strings.Join(c.advice, ". "))
		case c.steps != nil || len(c.files) != 0:
			j.Rollback = "outstanding"
			checks = append(checks, c)
		case j.Status == "waiting" || j.Kind == "model-add" && j.Status == "started":
			j.Rollback = "skipped"
		case j.Kind == "model-add":
			j.Rollback = "kept"
		case j.Rollback != "undone":
			j.Rollback = "already-undone"
		}
	}
	if len(problems) != 0 {
		return fail(strings.Join(problems, ". "))
	}
	if dryRun {
		out.Outcome, out.Reason = "dry-run", "Rollback checks passed. Use --confirm to undo outstanding operations"
		return out, nil
	}
	if cause := doc.undo(ctx, s, p, checks); cause != "" {
		out.Outcome, p.State, p.RolledBack = "degraded", "degraded", ""
		var remaining []string
		for _, c := range checks {
			if c.op.Rollback != "undone" {
				remaining = append(remaining, c.op.label())
			}
		}
		if len(remaining) == 0 {
			remaining = append(remaining, "none")
		}
		return fail(cause + ". Outstanding: " + strings.Join(remaining, ", ") + ". Check promotions and run rollback again")
	}
	out.Outcome, out.Reason = "rolled-back", rollbackAdvice
	return out, nil
}

func (j JournalOperation) label() string {
	return j.Kind + " " + j.Gateway + " " + j.Object
}

// Collect advice when the cause is known, before appending file names.
func (c *rollbackCheck) refuse(cause string) string {
	var next string
	switch cause {
	case "drift":
		next = "Compare the current settings with the promotion journal and reconcile later edits before retrying"
	case "unreadable":
		next = "Check gateway access and config file permissions, then retry"
	case "no-snapshot":
		next = "Restore the original gateway snapshot for this combo and retry"
	case "no-backup":
		next = "Restore the matching config backup beside the file and retry"
	}
	if !slices.Contains(c.advice, next) {
		c.advice = append(c.advice, next)
	}
	return cause
}

func (c *rollbackCheck) check(ctx context.Context, s Store) string {
	j := c.op
	if j.Status == "waiting" {
		return ""
	}
	// A failed forward write never authorizes a reversal of a later edit.
	// Once undone, the same after digest could belong to another promotion.
	canUndo := j.Status == "done" && j.Rollback != "undone" && j.Rollback != "already-undone"
	switch j.Kind {
	case "model-add":
		if j.Status == "started" && j.Seen != "before" && j.read(ctx, s, PlanOptions{}) != "before" {
			return c.refuse("drift")
		}
		return ""
	case "client-model":
		agents, _ := aimodels.Discover(s.Home, s.Getenv)
		for _, a := range agents {
			if a.Agent == j.Object {
				return c.checkFiles(filepath.Dir(a.Source), canUndo)
			}
		}
		return c.refuse("unreadable")
	}
	t, err := s.Manager.ResolveGateway(s.Gateways, j.Gateway)
	if err != nil {
		return c.refuse("unreadable")
	}
	raw, err := s.Manager.ComboRaw(ctx, t, j.Object)
	if err != nil {
		return c.refuse("unreadable")
	}
	current := digest(raw["models"])
	if current == cmp.Or(j.RestoredDigest, j.Before) {
		return ""
	}
	if !canUndo || current != j.After {
		return c.refuse("drift")
	}
	c.raw = raw
	origin, err := url.Parse(t.Entry.URL)
	if err != nil {
		return c.refuse("unreadable")
	}
	c.steps = j.snapshot(s.Home, origin.Scheme+"://"+origin.Host, raw["id"])
	if len(c.steps) == 0 {
		return c.refuse("no-snapshot")
	}
	if _, err := s.Manager.ComboSetSteps(ctx, t, j.Object, c.steps, c.raw, true); err != nil {
		c.advice = append(c.advice, rollbackComboFailure(err))
		return "refused"
	}
	return ""
}

// A gateway error can contain private URLs, names or tokens.
func rollbackComboFailure(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "onprem_combos"):
		return "Cannot verify that the saved routes meet onprem_combos. Check the routes with dot ai gateway doctor before retrying"
	case strings.Contains(msg, "would reference itself through combo:"):
		return "Restoring these steps would create a cycle. Check combo references with dot ai gateway routes"
	case strings.HasPrefix(msg, "combo has a provider wildcard"), strings.HasPrefix(msg, "wildcard targets"):
		return "The gateway cannot restore wildcard steps. Review the combo in the OmniRoute dashboard"
	case strings.HasPrefix(msg, "invalid combo "):
		return "Invalid combo name or target in the snapshot. Compare it with dot ai gateway routes"
	default:
		return gatewayFailure(err)
	}
}

// The writer strips credentials. Only an exact digest of the stored steps
// proves the snapshot still contains everything necessary for restoration.
func (j JournalOperation) snapshot(home, origin string, id any) []any {
	state, err := aiprofiles.NewCatalog(home).StateDir(false)
	if err != nil {
		return nil
	}
	dir := filepath.Join(state, "gateway", "backups")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		var snap struct {
			Schema, Gateway, Change, Origin string
			Objects                         struct {
				Combo struct {
					ID     string
					Models []any
				}
			}
		}
		if err != nil || json.Unmarshal(data, &snap) != nil || snap.Schema != "dot.ai.gateway.backup/v1" ||
			snap.Gateway != j.Gateway || snap.Origin != origin || snap.Change != "combo-set-"+j.Object || snap.Objects.Combo.ID != id {
			continue
		}
		if steps := snap.Objects.Combo.Models; digest(steps) == j.Before {
			return steps
		}
	}
	return nil
}

// An agent override or a retargeted symlink must not redirect recovery.
// Older apply journals have only the logical path digest.
func (f JournalFile) inspect(dir string) (restoreFile, string) {
	r := restoreFile{path: filepath.Join(dir, f.Name)}
	if digest(r.path) != f.PathDigest {
		return r, "drift"
	}
	target, err := filepath.EvalSymlinks(r.path)
	if err != nil {
		return r, "unreadable"
	}
	if f.TargetDigest != "" && digest(target) != f.TargetDigest {
		return r, "drift"
	}
	r.target = target
	data, ok := (aimodels.EditedFile{File: target}).ReadBack()
	if !ok {
		return r, "unreadable"
	}
	r.current = data
	switch aieval.FileDigest(data) {
	case f.Before:
		return r, "before"
	case f.After:
		return r, "after"
	default:
		return r, "drift"
	}
}

func (c *rollbackCheck) checkFiles(dir string, canUndo bool) string {
	var problems []string
	for _, f := range c.op.Files {
		r, state := f.inspect(dir)
		switch state {
		case "before":
			continue
		case "after":
			if !canUndo {
				state = "drift"
				break
			}
			var ok bool
			r.backup, ok = findBackup(r.target, f.Before)
			if ok {
				c.files = append(c.files, r)
				continue
			}
			state = "no-backup"
		}
		problems = append(problems, c.refuse(state)+" "+f.Name)
	}
	return strings.Join(problems, ", ")
}

func findBackup(target, want string) ([]byte, bool) {
	dir := filepath.Dir(target)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), filepath.Base(target)+".bak-") {
			continue
		}
		data, ok := (aimodels.EditedFile{File: filepath.Join(dir, e.Name())}).ReadBack()
		if ok && aieval.FileDigest(data) == want {
			return data, true
		}
	}
	return nil, false
}

func (doc *journal) undo(ctx context.Context, s Store, p *Promotion, checks []rollbackCheck) string {
	p.State = "pending"
	for _, c := range slices.Backward(checks) {
		j := c.op
		j.Rollback, j.RollbackSeen = "started", ""
		if err := doc.save(s); err != nil {
			return err.Error()
		}
		cause := c.write(ctx, s)
		if cause == "" {
			j.Rollback, j.RollbackSeen = "undone", "before"
		} else {
			j.observeUndo(ctx, s)
			p.State = "degraded"
		}
		if err := doc.save(s); err != nil {
			return err.Error()
		}
		if cause != "" {
			return j.label() + " failed. " + cause
		}
	}
	p.State, p.RolledBack = "rolled-back", s.timestamp()
	if err := doc.save(s); err != nil {
		return err.Error()
	}
	return ""
}

func (j *JournalOperation) observeUndo(ctx context.Context, s Store) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	j.RollbackSeen = j.read(readCtx, s, PlanOptions{Getenv: s.Getenv})
	j.Rollback = "outstanding"
	if j.RollbackSeen == "before" {
		j.Rollback = "undone"
	}
}

func (c rollbackCheck) write(ctx context.Context, s Store) string {
	if ctx.Err() != nil {
		return "Rollback canceled"
	}
	if c.op.Kind == "combo-set" {
		t, err := s.Manager.ResolveGateway(s.Gateways, c.op.Gateway)
		if err != nil {
			return "Cannot resolve the gateway. Check ai.gateways"
		}
		res, err := s.Manager.ComboSetSteps(ctx, t, c.op.Object, c.steps, c.raw, false)
		if len(res.Notes) > 0 {
			c.op.Note = res.Notes[0]
		}
		if err != nil {
			return rollbackComboFailure(err)
		}
		// Keep the original digest for snapshot integrity. On retry, require
		// the exact state the writer verified, including server-added fields.
		if got := digest(res.ReadModels); got != c.op.Before {
			c.op.RestoredDigest = got
		}
		return ""
	}
	for _, f := range slices.Backward(c.files) {
		if ctx.Err() != nil {
			return "Rollback canceled"
		}
		if _, err := aimodels.WriteConfigRestore(ctx, f.path, f.target, f.current, f.backup); err != nil {
			return "Cannot restore config. Check for changes, permissions, locks and disk space"
		}
		got, ok := (aimodels.EditedFile{File: f.path}).ReadBack()
		if !ok || aieval.FileDigest(got) != aieval.FileDigest(f.backup) {
			return "Config read-back differs. Check dot ai models"
		}
	}
	return ""
}

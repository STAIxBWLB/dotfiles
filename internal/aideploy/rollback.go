package aideploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
)

type rollbackCheck struct {
	op     *JournalOperation
	undo   bool
	kept   bool
	steps  []any
	raw    map[string]any
	backup []byte
	dir    string
}

// RollbackPromotion undoes one promotion in reverse order. A dry run
// takes no lock and writes nothing. A confirm run settles interrupted
// promotions, checks every operation first, then writes.
func (s Store) RollbackPromotion(ctx context.Context, id string, dryRun bool) (PromotionReport, error) {
	out := PromotionReport{Schema: "dot.ai.gateway.promotion/v1", DryRun: dryRun, Outcome: "refused"}
	doc, err := s.readJournal()
	if err != nil {
		out.Reason = errJournal.Error()
		return out, errors.New(out.Reason)
	}
	idx := indexPromotion(doc, id)
	if idx < 0 {
		out.Reason = "Unknown promotion. List the journal with promotions"
		return out, errors.New(out.Reason)
	}
	p := &doc.Promotions[idx]
	if p.State == "rolled-back" {
		out.Outcome, out.Promotion = "rolled-back", p
		out.Reason = "Already rolled back. The decision stays current; adopt now differs and a lasting return needs a new decision"
		return out, nil
	}
	if dryRun {
		if p.State == "pending" {
			out.Promotion = p
			out.Reason = "Promotion is running or interrupted. Dry run reports it without settling or writing"
			return out, errors.New(out.Reason)
		}
		_, problems := s.checkRollback(ctx, p.Operations)
		out.Promotion = p
		if len(problems) > 0 {
			out.Reason = strings.Join(problems, "; ")
			return out, errors.New(out.Reason)
		}
		out.Outcome = "dry-run"
		out.Reason = "Rollback checks passed. Confirm to write the undo steps"
		return out, nil
	}
	unlock, err := s.Manager.LockChange()
	if err != nil {
		out.Reason = "Cannot lock gateway changes. Check permissions and wait for other changes to finish"
		return out, errors.New(out.Reason)
	}
	defer unlock()
	if err := doc.settle(ctx, s, PlanOptions{Getenv: s.Getenv}); err != nil {
		out.Reason = errJournal.Error()
		return out, errors.New(out.Reason)
	}
	if doc.Promotions[idx].State == "rolled-back" {
		out.Outcome, out.Promotion = "rolled-back", &doc.Promotions[idx]
		out.Reason = "Already rolled back. The decision stays current; adopt now differs and a lasting return needs a new decision"
		return out, nil
	}
	p = &doc.Promotions[idx]
	checks, problems := s.checkRollback(ctx, p.Operations)
	out.Promotion = p
	if len(problems) > 0 {
		out.Reason = strings.Join(problems, "; ")
		return out, errors.New(out.Reason)
	}
	out.Reason = s.runRollback(ctx, &doc, p, checks)
	out.Outcome = p.State
	if out.Outcome == "rolled-back" {
		return out, nil
	}
	return out, errors.New(out.Reason)
}

func indexPromotion(doc journal, id string) int {
	for i := range doc.Promotions {
		if doc.Promotions[i].ID == id {
			return i
		}
	}
	return -1
}

// checkRollback reads every operation without writing. A problem
// refuses the whole rollback before the first write.
func (s Store) checkRollback(ctx context.Context, ops []JournalOperation) ([]rollbackCheck, []string) {
	var checks []rollbackCheck
	var problems []string
	for i := range ops {
		c := rollbackCheck{op: &ops[i]}
		switch ops[i].Kind {
		case "model-add":
			c.kept = true
		case "combo-set":
			if ops[i].Status == "waiting" || ops[i].RolledBack {
				break
			}
			t, err := s.Manager.ResolveGateway(s.Gateways, ops[i].Gateway)
			if err != nil {
				problems = append(problems, "combo-set "+ops[i].Object+": unreadable gateway")
				break
			}
			raw, err := s.Manager.ComboRaw(ctx, t, ops[i].Object)
			if err != nil {
				problems = append(problems, "combo-set "+ops[i].Object+": unreadable combo")
				break
			}
			c.raw = raw
			if digest(raw["models"]) == ops[i].Before {
				break
			}
			if ops[i].Seen == "other" || ops[i].Seen == "not-read" || (ops[i].Status == "done" && !ops[i].Steps.Matches(raw, ops[i].Targets)) {
				problems = append(problems, "combo-set "+ops[i].Object+": drift, the steps match neither the state before nor after")
				break
			}
			steps, err := s.Manager.SnapshotCombo(ops[i].Before)
			if err != nil {
				problems = append(problems, "combo-set "+ops[i].Object+": no-snapshot, no snapshot holds the steps from before")
				break
			}
			c.undo, c.steps = true, steps
		case "client-model":
			if ops[i].Status == "waiting" || ops[i].RolledBack {
				break
			}
			agents, err := aimodels.Discover(s.Home, s.Getenv)
			if err != nil {
				problems = append(problems, "client-model "+ops[i].Object+": unreadable agent config")
				break
			}
			var dir string
			for _, a := range agents {
				if a.Agent == ops[i].Object {
					dir = filepath.Dir(a.Source)
				}
			}
			if dir == "" {
				problems = append(problems, "client-model "+ops[i].Object+": unreadable agent config")
				break
			}
			c.dir = dir
		files:
			for _, f := range ops[i].Files {
				data, err := os.ReadFile(filepath.Join(dir, f.Name))
				if err != nil {
					problems = append(problems, "client-model "+ops[i].Object+": unreadable config "+f.Name)
					break
				}
				switch aieval.FileDigest(data) {
				case f.Before:
					// Already undone for this file.
				case f.After:
					backup, err := findBackup(dir, f.Name, f.Before)
					if err != nil {
						problems = append(problems, "client-model "+ops[i].Object+": no-backup, no backup of "+f.Name+" holds the bytes from before")
						break
					}
					c.undo, c.backup = true, backup
				default:
					problems = append(problems, "client-model "+ops[i].Object+": drift, "+f.Name+" matches neither the bytes before nor after")
					break files
				}
			}
		}
		checks = append(checks, c)
	}
	return checks, problems
}

func findBackup(dir, name, want string) ([]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), name+".bak-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err == nil && aieval.FileDigest(data) == want {
			return data, nil
		}
	}
	return nil, errors.New("no backup with the bytes from before")
}

// runRollback writes in reverse order, journaling each step. The
// first failure ends the run degraded with the rest outstanding.
func (s Store) runRollback(ctx context.Context, doc *journal, p *Promotion, checks []rollbackCheck) string {
	for k := len(checks) - 1; k >= 0; k-- {
		c := checks[k]
		if !c.undo {
			continue
		}
		c.op.Status, c.op.Seen = "started", ""
		p.State, p.Finished, p.Receipt = "degraded", s.timestamp(), ""
		if err := doc.save(s); err != nil {
			return errJournal.Error()
		}
		if cause := c.write(ctx, s); cause != "" {
			p.State, p.Finished = "degraded", s.timestamp()
			if err := doc.save(s); err != nil {
				return errJournal.Error()
			}
			outstanding := []string{}
			for _, cc := range checks {
				if cc.undo && cc.op.Status != "done" {
					outstanding = append(outstanding, cc.op.Kind+" "+cc.op.Object)
				}
			}
			return fmt.Sprintf("%s failed on %s (%s). %s Outstanding: %s. Run rollback again", c.op.Kind, c.op.Gateway, c.op.Object, cause, strings.Join(outstanding, ", "))
		}
		c.op.Status, c.op.Seen, c.op.RolledBack = "done", "before", true
		if err := doc.save(s); err != nil {
			p.State, p.Finished = "degraded", s.timestamp()
			return errJournal.Error()
		}
	}
	p.State, p.RolledBack, p.Finished = "rolled-back", s.timestamp(), s.timestamp()
	if err := doc.save(s); err != nil {
		p.State, p.Finished = "degraded", s.timestamp()
		return errJournal.Error()
	}
	return "Rolled back. The decision stays current; adopt now differs and a lasting return needs a new decision"
}

func (c rollbackCheck) write(ctx context.Context, s Store) string {
	switch c.op.Kind {
	case "combo-set":
		t, err := s.Manager.ResolveGateway(s.Gateways, c.op.Gateway)
		if err != nil {
			return "Cannot resolve the gateway. Check the gateway name in ai.gateways"
		}
		res, err := s.Manager.ComboSetSteps(ctx, t, c.op.Object, c.steps, c.raw)
		if res.Snapshot != "" {
			c.op.Snapshot = publicName(filepath.Base(res.Snapshot))
		}
		if err != nil {
			return gatewayFailure(err)
		}
		if digest(res.ReadModels) != c.op.Before {
			return "Gateway read-back failed or differs. Compare dot ai gateway routes with the snapshot"
		}
		return ""
	case "client-model":
		var cause string
		for _, f := range c.op.Files {
			path := filepath.Join(c.dir, f.Name)
			data, err := os.ReadFile(path)
			if err != nil {
				return "Config changed since the check or is unreadable. Review the agent settings with dot ai models"
			}
			switch aieval.FileDigest(data) {
			case f.Before:
				continue // Already undone for this file.
			case f.After:
			default:
				return "Config changed since the check or is unreadable. Review the agent settings with dot ai models"
			}
			backup, err := findBackup(c.dir, f.Name, f.Before)
			if err != nil {
				return "No backup of the bytes from before. Review the agent settings with dot ai models"
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return "Config changed since the check or is unreadable. Review the agent settings with dot ai models"
			}
			if _, err := aimodels.WriteConfigRestore(ctx, path, target, data, backup); err != nil {
				if strings.Contains(err.Error(), "changed since discovery") {
					return "Config changed since the check. Review the agent settings with dot ai models"
				}
				return "Cannot back up or write the config. Check file permissions, locks and disk space"
			}
			if got, ok := (aimodels.EditedFile{File: path}).ReadBack(); !ok || aieval.FileDigest(got) != f.Before {
				cause = "Config read-back failed or differs. Check the agent settings with dot ai models"
			}
		}
		return cause
	}
	return ""
}

var _ = aigateway.ComboProof{}

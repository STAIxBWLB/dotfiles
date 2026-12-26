package aideploy

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
)

func appliedPromotion(t *testing.T, s Store, o PlanOptions, g map[string]*promoteFake) string {
	t.Helper()
	for _, f := range g {
		f.applying.Store(true)
	}
	out, err := s.ApplyPromotion(t.Context(), o, ready(t, s, o).Fingerprint)
	if err != nil || out.Promotion == nil {
		t.Fatalf("%+v %v", out, err)
	}
	return out.Promotion.ID
}

func TestRollbackRestoresState(t *testing.T) {
	s, o, g := applyFixture(t)
	before := treeOfRollback(t, s.Home)
	id := appliedPromotion(t, s, o, g)
	out, err := s.RollbackPromotion(t.Context(), id, false)
	if err != nil || out.Outcome != "rolled-back" || out.Promotion == nil || out.Promotion.State != "rolled-back" {
		t.Fatalf("%+v %v", out, err)
	}
	rows, err := s.Promotions(id)
	if err != nil || len(rows) != 1 || rows[0].State != "rolled-back" || rows[0].RolledBack == "" {
		t.Fatalf("journal %v %+v", err, rows)
	}
	for _, op := range rows[0].Operations {
		if op.Kind == "model-add" {
			if op.Status != "done" || op.Rollback != "kept" {
				t.Errorf("model-add should stay done: %+v", op)
			}
			continue
		}
		if op.Status != "done" || op.Rollback != "undone" || op.RollbackSeen != "before" {
			t.Errorf("operation not undone: %+v", op)
		}
	}
	if len(g["west"].comboSteps) != 2 || g["west"].comboSteps[0] != "west/old" || g["west"].comboSteps[1] != "west/model" {
		t.Fatalf("combo not restored: %v", g["west"].comboSteps)
	}
	if next, err := s.PlanPromotion(t.Context(), o); err != nil || next.Result != "ready" {
		t.Fatalf("plan after rollback: %s %v", next.Result, err)
	}
	after := treeOfRollback(t, s.Home)
	if after[".qwen/settings.json"] != before[".qwen/settings.json"] || after[".pi/agent/models.json"] != before[".pi/agent/models.json"] || after[".pi/agent/settings.json"] != before[".pi/agent/settings.json"] {
		t.Fatal("agent configs not restored")
	}
	// A completed rollback cannot authorize another write.
	out, err = s.RollbackPromotion(t.Context(), id, false)
	if err == nil || out.Outcome != "refused" {
		t.Fatalf("second rollback: %+v %v", out, err)
	}
}

func TestRollbackDryRunWritesNothing(t *testing.T) {
	s, o, g := applyFixture(t)
	id := appliedPromotion(t, s, o, g)
	home := treeOfRollback(t, s.Home)
	steps := append([]any{}, g["west"].comboSteps...)
	out, err := s.RollbackPromotion(t.Context(), id, true)
	if err != nil || out.Outcome != "dry-run" {
		t.Fatalf("%+v %v", out, err)
	}
	if !maps.Equal(treeOfRollback(t, s.Home), home) {
		t.Fatal("dry run wrote")
	}
	if !slices.Equal(g["west"].comboSteps, steps) {
		t.Fatalf("dry run changed combo: %v", g["west"].comboSteps)
	}
}

func TestRollbackPreflightsGuardedCombo(t *testing.T) {
	s, o, g := applyFixture(t)
	id := appliedPromotion(t, s, o, g)
	// The original steps are no longer allowed by the gateway policy.
	west := s.Gateways.Entries["west"]
	west.OnpremCombos = []string{"fast"}
	s.Gateways.Entries["west"] = west
	before := treeOfRollback(t, s.Home)
	for _, dry := range []bool{true, false} {
		out, err := s.RollbackPromotion(t.Context(), id, dry)
		if err == nil || out.Outcome != "refused" || !strings.Contains(out.Reason, "onprem_combos") {
			t.Errorf("dry=%v: expected onprem_combos refusal, got %s, %v", dry, out.Outcome, err)
		}
		if !maps.Equal(before, treeOfRollback(t, s.Home)) || g["west"].writes.Load() != 1 || g["east"].writes.Load() != 1 {
			t.Errorf("dry=%v: preflight changed agent files, journal, backups or gateway", dry)
		}
	}
}

func TestRollbackVerifiedComboRetry(t *testing.T) {
	for _, mode := range []string{"added-field", "string-to-object"} {
		t.Run(mode, func(t *testing.T) {
			s, o, g := applyFixture(t)
			d, err := readDeployment(o.Deployment)
			if err != nil {
				t.Fatal(err)
			}
			d.Bindings[0].Combo = "fast"
			data, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(o.Deployment, data, 0600); err != nil {
				t.Fatal(err)
			}
			east, west := g["east"], g["west"]
			east.models = []string{"east/old", "east/model"}
			east.comboSteps = []any{"east/old"}
			if mode == "added-field" {
				west.comboSteps[0] = map[string]any{"model": "west/old", "weight": 2}
			}
			before := digest(west.comboSteps)
			id := appliedPromotion(t, s, o, g)
			west.onCommit = func() {
				if mode == "added-field" {
					west.comboSteps[0].(map[string]any)["id"] = "assigned"
				} else {
					west.comboSteps[0] = map[string]any{"model": west.comboSteps[0]}
				}
			}
			// West is restored first. East then fails, forcing a real journal retry.
			east.failure.Store("refused")
			out, err := s.RollbackPromotion(t.Context(), id, false)
			if err == nil || out.Outcome != "degraded" || east.writes.Load() != 2 || west.writes.Load() != 2 {
				t.Fatalf("expected only east to fail: %+v %v", out, err)
			}
			op := out.Promotion.Operations[1]
			if op.Gateway != "west" || op.Rollback != "undone" || op.Before != before || op.RestoredDigest == before || op.RestoredDigest != digest(west.comboSteps) {
				t.Fatalf("missing verified restoration: %+v", op)
			}
			op.Rollback = "outstanding"
			if op.valid() {
				t.Fatal("accepted a restored digest for an outstanding operation")
			}
			east.failure.Store("")
			// A later edit to the normalized step must still block every write.
			step := west.comboSteps[0].(map[string]any)
			step["later"] = true
			if out, err = s.RollbackPromotion(t.Context(), id, false); err == nil || !strings.Contains(out.Reason, "drift") || east.writes.Load() != 2 {
				t.Fatal("accepted a later edit", out, err)
			}
			delete(step, "later")
			if out, err = s.RollbackPromotion(t.Context(), id, false); err != nil || out.Outcome != "rolled-back" || east.writes.Load() != 3 || west.writes.Load() != 2 {
				t.Fatal("retry did not restore only east", out, err)
			}
		})
	}
}

func TestRollbackRefusals(t *testing.T) {
	for mode, advice := range map[string]string{
		"unknown": "", "held-lock": "",
		"drift-combo": "compare", "drift-config": "compare",
		"unreadable": "permissions", "no-backup": "config backup", "no-snapshot": "gateway snapshot",
	} {
		t.Run(mode, func(t *testing.T) {
			s, o, g := applyFixture(t)
			id := appliedPromotion(t, s, o, g)
			switch mode {
			case "unknown":
				id = "sha256:" + strings.Repeat("0", 64)
			case "drift-combo":
				g["west"].comboSteps = []any{"west/other"}
			case "unreadable":
				g["west"].noCombos = true
			case "drift-config":
				// Keep the gateway discoverable so the digest check reports drift.
				const file = ".qwen/settings.json"
				writeAgentConfig(t, s.Home, file, treeOfRollback(t, s.Home)[file]+" ")
			case "no-backup":
				dir := filepath.Join(s.Home, ".qwen")
				entries, _ := os.ReadDir(dir)
				for _, e := range entries {
					if strings.HasPrefix(e.Name(), "settings.json.bak-") {
						if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
							t.Fatal(err)
						}
					}
				}
			case "no-snapshot":
				entries, _ := os.ReadDir(filepath.Join(s.Home, ".local/share/dotfiles/ai/gateway/backups"))
				for _, e := range entries {
					if err := os.Remove(filepath.Join(s.Home, ".local/share/dotfiles/ai/gateway/backups", e.Name())); err != nil {
						t.Fatal(err)
					}
				}
			case "held-lock":
				unlock, e := s.Manager.LockChange()
				if e != nil {
					t.Fatal(e)
				}
				defer unlock()
			}
			before := treeOfRollback(t, s.Home)
			comboBefore := append([]any{}, g["west"].comboSteps...)
			out, err := s.RollbackPromotion(t.Context(), id, false)
			if err == nil || out.Outcome != "refused" {
				t.Fatalf("%s: %+v %v", mode, out, err)
			}
			if !strings.Contains(strings.ToLower(out.Reason), advice) {
				t.Errorf("expected advice about %q in %q", advice, out.Reason)
			}
			if mode != "unknown" && mode != "held-lock" {
				if !maps.Equal(before, treeOfRollback(t, s.Home)) || !slices.Equal(g["west"].comboSteps, comboBefore) || g["west"].writes.Load() != 1 || g["east"].writes.Load() != 1 {
					t.Fatalf("%s: refusal wrote: %v", mode, g["west"].comboSteps)
				}
			}
		})
	}
}

func treeOfRollback(t *testing.T, home string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(home, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRollbackPreflightAllObjects(t *testing.T) {
	for _, mode := range []string{"redacted", "extra-field", "unreadable", "started-other", "started-not-read", "changed-target", "drift-after-undo"} {
		t.Run(mode, func(t *testing.T) {
			s, o, g := applyFixture(t)
			west := g["west"]
			if mode == "redacted" {
				west.comboSteps[0] = map[string]any{"model": "west/old", "apiKey": "oma_redacted"}
			}
			id := appliedPromotion(t, s, o, g)
			want := "drift"
			switch mode {
			case "redacted":
				want = "no-snapshot"
			case "extra-field":
				west.comboSteps = []any{map[string]any{"model": "west/model", "weight": 9}}
			case "unreadable":
				west.noCombos = true
				want = "unreadable"
				if err := os.Remove(filepath.Join(s.Home, ".qwen/settings.json")); err != nil {
					t.Fatal(err)
				}
			case "started-other", "started-not-read":
				doc, err := s.readJournal()
				if err != nil {
					t.Fatal(err)
				}
				p := &doc.Promotions[0]
				p.State, p.Receipt = "degraded", ""
				p.Operations = p.Operations[:2]
				j := &p.Operations[1]
				j.Seen, j.Status, j.After = strings.TrimPrefix(mode, "started-"), "started", ""
				if err := doc.save(s); err != nil {
					t.Fatal(err)
				}
			case "changed-target":
				file := filepath.Join(s.Home, ".qwen/settings.json")
				if err := os.Rename(file, file+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(file+".other", file); err != nil {
					t.Fatal(err)
				}
			case "drift-after-undo":
				after := treeOfRollback(t, s.Home)[".qwen/settings.json"]
				west.failure.Store("refused")
				if _, err := s.RollbackPromotion(t.Context(), id, false); err == nil {
					t.Fatal("expected failed PATCH")
				}
				west.failure.Store("")
				writeAgentConfig(t, s.Home, ".qwen/settings.json", after)
			}
			before, writes := treeOfRollback(t, s.Home), west.writes.Load()
			for _, dry := range []bool{true, false} {
				out, err := s.RollbackPromotion(t.Context(), id, dry)
				if err == nil || out.Outcome != "refused" || !strings.Contains(out.Reason, want) ||
					west.writes.Load() != writes || !maps.Equal(before, treeOfRollback(t, s.Home)) {
					t.Fatalf("unsafe refusal %+v %v", out, err)
				}
				if mode == "unreadable" && strings.Count(out.Reason, "unreadable") != 2 {
					t.Fatal(out.Reason)
				}
				data, _ := json.Marshal(out)
				if strings.Contains(string(data), "oma_redacted") || strings.Contains(string(data), s.Home) {
					t.Fatal("private rollback data")
				}
			}
		})
	}
}

func TestRollbackSecondStepStopsAndRetries(t *testing.T) {
	s, o, g := applyFixture(t)
	original := treeOfRollback(t, s.Home)
	id := appliedPromotion(t, s, o, g)
	// The two pi files are restored first. The qwen writer then refuses.
	file := filepath.Join(s.Home, ".qwen/settings.json")
	if err := os.Chmod(file, 0400); err != nil {
		t.Fatal(err)
	}
	out, err := s.RollbackPromotion(t.Context(), id, false)
	if err == nil || out.Outcome != "degraded" || !strings.Contains(out.Reason, "combo-set west fast") ||
		!strings.Contains(out.Reason, "client-model east qwen") || g["west"].writes.Load() != 1 {
		t.Fatal(out, err)
	}
	rows, err := s.Promotions(id)
	if err != nil || len(rows) != 1 || rows[0].Receipt == "" || rows[0].Operations[3].Rollback != "undone" ||
		rows[0].Operations[2].RollbackSeen != "after" || rows[0].Operations[1].Rollback != "outstanding" {
		t.Fatal(rows, err)
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	before := treeOfRollback(t, s.Home)
	out, err = s.RollbackPromotion(t.Context(), id, false)
	if err != nil || out.Outcome != "rolled-back" || g["west"].writes.Load() != 2 {
		t.Fatal(out, err)
	}
	after := treeOfRollback(t, s.Home)
	for name, data := range after {
		if strings.HasPrefix(name, ".pi/") && before[name] != data {
			t.Fatal("repeated successful config write")
		}
	}
	if after[".qwen/settings.json"] != original[".qwen/settings.json"] {
		t.Fatal("missing client restoration")
	}
}

func TestRollbackUncertainPATCH(t *testing.T) {
	for _, mode := range []string{"applied", "uncertain", "differs", "forbidden"} {
		t.Run(mode, func(t *testing.T) {
			s, o, g := applyFixture(t)
			id := appliedPromotion(t, s, o, g)
			west := g["west"]
			west.failure.Store(mode)
			out, err := s.RollbackPromotion(t.Context(), id, false)
			if err == nil || out.Outcome != "degraded" || west.writes.Load() != 2 || strings.Contains(out.Reason, "oma_") {
				t.Fatal(out, err)
			}
			op := out.Promotion.Operations[1]
			if (op.Rollback == "undone") != (mode == "applied") || (op.RollbackSeen == "before") != (mode == "applied") {
				t.Fatal(op)
			}
			west.failure.Store("")
			out, err = s.RollbackPromotion(t.Context(), id, false)
			if err != nil || out.Outcome != "rolled-back" || west.writes.Load() != map[bool]int32{true: 2, false: 3}[mode == "applied"] {
				t.Fatal(out, err)
			}
		})
	}
}

func TestRollbackTwoPromotions(t *testing.T) {
	s, id, file, g := promoteFixtureRoute(t, true, false, "east/model", "east/next")
	o := planOpts(s.Home, id, file)
	d, err := readDeployment(file)
	if err != nil {
		t.Fatal(err)
	}
	for i := range d.Bindings {
		d.Bindings[i].Clients = nil
	}
	data, _ := json.Marshal(d)
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	before := map[string]string{}
	for name, f := range g {
		f.models = []string{name + "/old", name + "/model", name + "/next"}
		f.comboSteps = []any{map[string]any{"id": "prior", "kind": "model", "model": name + "/old", "weight": 2, "extra": "preserve"}}
		before[name] = digest(f.comboSteps)
	}
	first := appliedPromotion(t, s, o, g)
	afterFirst := digest(g["east"].comboSteps)
	ds := aidecisions.Store{Home: s.Home}
	row, err := ds.Show(id)
	if err != nil {
		t.Fatal(err)
	}
	next := row.Decisions[0].Decision
	next.ID, next.Supersedes = "coding-v2", id
	next.Choices[0].Primary.Routes = next.Choices[0].Primary.Routes[1:]
	data, _ = json.Marshal(next)
	writeAgentConfig(t, s.Home, "decision2", string(data))
	if _, err := ds.Select(filepath.Join(s.Home, "decision2"), false, false); err != nil {
		t.Fatal(err)
	}
	o.Decision = next.ID
	second := appliedPromotion(t, s, o, g)
	rows, err := s.Promotions("")
	if err != nil || len(rows) != 2 || rows[0].ID != second || rows[1].ID != first {
		t.Fatal(rows, err)
	}
	if out, err := s.RollbackPromotion(t.Context(), first, false); err == nil || !strings.Contains(out.Reason, "drift") ||
		g["east"].writes.Load() != 2 || g["west"].writes.Load() != 1 {
		t.Fatal("older rollback overwrote newer state", out, err)
	}
	if _, err := s.RollbackPromotion(t.Context(), second, false); err != nil || digest(g["east"].comboSteps) != afterFirst {
		t.Fatal(err)
	}
	if _, err := s.RollbackPromotion(t.Context(), first, false); err != nil {
		t.Fatal(err)
	}
	for name, f := range g {
		if digest(f.comboSteps) != before[name] {
			t.Fatal("lost original steps", name, f.comboSteps)
		}
	}
}

func TestInterruptedRollback(t *testing.T) {
	for _, point := range []string{"before", "after", "recorded"} {
		t.Run(point, func(t *testing.T) {
			s, o, g := applyFixture(t)
			id := appliedPromotion(t, s, o, g)
			doc, err := s.readJournal()
			if err != nil {
				t.Fatal(err)
			}
			p := &doc.Promotions[0]
			p.State = "pending"
			p.Operations[0].Rollback = "kept"
			for i := 1; i < len(p.Operations); i++ {
				p.Operations[i].Rollback = "outstanding"
			}
			for i := len(p.Operations) - 1; i > 0; i-- {
				j := &p.Operations[i]
				c := rollbackCheck{op: j}
				if problem := c.check(t.Context(), s); problem != "" {
					t.Fatal(problem)
				}
				j.Rollback = "started"
				if err := doc.save(s); err != nil {
					t.Fatal(err)
				}
				if i == 1 && point == "before" {
					break
				}
				if cause := c.write(t.Context(), s); cause != "" {
					t.Fatal(cause)
				}
				if i == 1 && point == "after" {
					break
				}
				j.Rollback, j.RollbackSeen = "undone", "before"
				if err := doc.save(s); err != nil {
					t.Fatal(err)
				}
			}
			before := treeOfRollback(t, s.Home)
			preview, err := s.RollbackPromotion(t.Context(), id, true)
			if err != nil || preview.Promotion.Note != "running or interrupted" || !maps.Equal(before, treeOfRollback(t, s.Home)) {
				t.Fatal(preview, err)
			}
			out, err := s.RollbackPromotion(t.Context(), id, false)
			if err != nil || out.Outcome != "rolled-back" || g["west"].writes.Load() != 2 || g["east"].writes.Load() != 1 {
				t.Fatal(out, err)
			}
		})
	}
}

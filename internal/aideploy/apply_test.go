package aideploy

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func applyFixture(t *testing.T) (Store, PlanOptions, map[string]*promoteFake) {
	t.Helper()
	s, id, file, fakes := promoteFixture(t, false)
	opts := planOpts(s.Home, id, file)
	east, west := s.Gateways.Entries["east"].URL, s.Gateways.Entries["west"].URL
	fakes["east"].models = []string{"east/other"}
	fakes["west"].models = []string{"west/old", "west/model"}
	fakes["west"].comboSteps = []any{"west/old", "west/model"}
	writeAgentConfig(t, s.Home, ".qwen/settings.json", fmt.Sprintf(`{"model":{"name":"old"},"modelProviders":{"openai":[{"id":"old","baseUrl":%q}]}}`, east))
	// A matching secondary provider must not hide a skipped active default.
	writeAgentConfig(t, s.Home, ".pi/agent/models.json", fmt.Sprintf(`{"providers":{"active":{"baseUrl":%q,"models":[{"id":"old"}]},"second":{"baseUrl":%q,"models":[{"id":"old"}]}}}`, west+"/", west))
	writeAgentConfig(t, s.Home, ".pi/agent/settings.json", `{"defaultProvider":"active","defaultModel":"old"}`)
	return s, opts, fakes
}

func ready(t *testing.T, s Store, o PlanOptions) PromotionPlan {
	t.Helper()
	p, err := s.PlanPromotion(t.Context(), o)
	if err != nil || p.Result != "ready" {
		t.Fatalf("%s %v %v", p.Result, p.Blockers, err)
	}
	return p
}

func TestApplyPromotion(t *testing.T) {
	s, o, g := applyFixture(t)
	g["east"].extraCombo = "unmanaged"
	writeAgentConfig(t, s.Home, ".jcode/config.toml", "model = 'private-value'")
	p := ready(t, s, o)
	for _, f := range g {
		f.applying.Store(true)
	}
	out, err := s.ApplyPromotion(t.Context(), o, p.Fingerprint)
	if err != nil || out.Outcome != "applied" || !strings.Contains(out.Reason, "restart") {
		t.Fatalf("%+v %v", out, err)
	}
	rows, err := s.Promotions(out.Promotion.ID)
	receipts, e := s.Adoptions(o.Decision)
	if err != nil || e != nil || len(rows) != 1 || len(receipts) != 1 || rows[0].Receipt != receipts[0].ID || rows[0].Requests != "not-sent" || len(rows[0].Operations) != 4 {
		t.Fatalf("journal %v %v %d %d", err, e, len(rows), len(receipts))
	}
	for _, j := range rows[0].Operations {
		if j.Status != "done" || j.Seen != "after" || j.Before == j.After || j.Kind == "client-model" && j.Files[0].Backup == "" || j.Kind != "client-model" && (j.Snapshot == "" || !strings.Contains(j.Note, "last writer wins")) {
			t.Errorf("bad operation %+v", j)
		}
	}
	next, err := s.PlanPromotion(t.Context(), o)
	if err != nil || next.Result != "nothing-to-do" {
		t.Fatal(next.Result, err)
	}
	if out, err = s.ApplyPromotion(t.Context(), o, p.Fingerprint); err == nil || !strings.Contains(out.Reason, "Nothing to do") {
		t.Fatal("replayed")
	}
	untouched, _ := os.ReadFile(filepath.Join(s.Home, ".jcode/config.toml"))
	if string(untouched) != "model = 'private-value'" || g["east"].extraCombo != "unmanaged" || g["east"].models[0] != "east/other" || g["east"].writes.Load() != 1 || g["west"].writes.Load() != 1 {
		t.Fatal("unexpected writes")
	}
}

func TestPromotionRefused(t *testing.T) {
	for _, mode := range []string{"fingerprint", "lock", "decision", "deployment", "combo", "node", "config", "journal"} {
		t.Run(mode, func(t *testing.T) {
			s, o, g := applyFixture(t)
			fp := ready(t, s, o).Fingerprint
			switch mode {
			case "fingerprint":
				fp = ""
			case "lock":
				unlock, e := s.Manager.LockChange()
				if e != nil {
					t.Fatal(e)
				}
				defer unlock()
			case "decision":
				o.Decision = "another"
			case "deployment":
				if err := os.WriteFile(o.Deployment, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "combo":
				g["west"].comboSteps = []any{"west/model"}
			case "node":
				g["east"].nodeLabel = "changed"
			case "config":
				writeAgentConfig(t, s.Home, ".qwen/settings.json", "{}")
			case "journal":
				writeAgentConfig(t, s.Home, ".local/share/dotfiles/ai/promotions.json", "{")
			}
			before := treeOfRollback(t, s.Home)
			out, err := s.ApplyPromotion(t.Context(), o, fp)
			if hint := map[string]string{"fingerprint": "fingerprint", "deployment": "invalid deployment", "decision": "cannot read decision", "config": "blocked"}[mode]; hint != "" && !strings.Contains(out.Reason, hint) {
				t.Fatal(out.Reason)
			}
			after := treeOfRollback(t, s.Home)
			for _, name := range []string{".qwen/settings.json", ".pi/agent/models.json", ".pi/agent/settings.json", journalRel} {
				if before[name] != after[name] {
					t.Fatal("refusal wrote", name)
				}
			}
			if g["east"].writes.Load() != 0 || g["west"].writes.Load() != 0 {
				t.Fatal("refusal mutated gateway")
			}
			if err == nil || out.Outcome != "refused" || !strings.Contains(out.Reason, "--dry-run") || out.Promotion != nil {
				t.Fatal(out, err)
			}
		})
	}
}

func TestPromotionWriterFailure(t *testing.T) {
	for i, name := range []string{"east", "west"} {
		for _, mode := range []string{"forbidden", "refused", "uncertain", "differs", "applied"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				s, o, g := applyFixture(t)
				g[name].failure.Store(mode)
				for _, f := range g {
					f.applying.Store(true)
				}
				out, err := s.ApplyPromotion(t.Context(), o, ready(t, s, o).Fingerprint)
				if err == nil || out.Outcome != "degraded" || !strings.Contains(out.Reason, "rollback") || !strings.Contains(out.Reason, "--dry-run") {
					t.Fatal(out, err)
				}
				want := map[string]string{"forbidden": "HTTP 403", "refused": "HTTP 400", "uncertain": "uncertain", "applied": "uncertain", "differs": "read-back"}[mode]
				if !strings.Contains(out.Reason, want) || strings.Contains(out.Reason, s.Home) || strings.Contains(out.Reason, "oma_") || strings.Contains(out.Reason, "LAB_TOKEN") || mode == "forbidden" && !strings.Contains(out.Reason, "scope") {
					t.Error(out.Reason)
				}
				rows, e := s.Promotions("")
				if e != nil || len(rows) != 1 || rows[0].State != "degraded" || rows[0].Operations[i+1].Status != "waiting" {
					t.Fatal(e, rows)
				}
				j := rows[0].Operations[i]
				if mode == "applied" {
					if j.Status != "done" || j.Seen != "after" || j.Note != "confirmed-by-read" {
						t.Fatal(j)
					}
				} else if j.Status != "started" || j.Seen != "before" {
					t.Fatal(j)
				}
				g[name].failure.Store("")
				out, err = s.ApplyPromotion(t.Context(), o, ready(t, s, o).Fingerprint)
				if err != nil || out.Outcome != "applied" {
					t.Fatal(out, err)
				}
				rows, e = s.Promotions("")
				if e != nil || len(rows) != 2 || rows[0].State != "applied" || g[name].writes.Load() != map[bool]int32{true: 1, false: 2}[mode == "applied"] {
					t.Fatal("repeat", e)
				}
			})
		}
	}
}

func TestApplyInterveningChanges(t *testing.T) {
	for _, mode := range []string{"combo", "config", "lost config", "comparison"} {
		t.Run(mode, func(t *testing.T) {
			s, o, g := applyFixture(t)
			plan := ready(t, s, o)
			for _, f := range g {
				f.applying.Store(true)
			}
			west := g["west"]
			// Introduce drift only after confirmation, while the earlier writer runs.
			g["east"].afterWrite = func() {
				var err error
				switch mode {
				case "combo":
					west.comboSteps = []any{"west/other"}
					west.applying.Store(true)
				case "config":
					file := filepath.Join(s.Home, ".qwen/settings.json")
					var b []byte
					b, err = os.ReadFile(file)
					if err == nil {
						err = os.WriteFile(file, append(b, ' '), 0600)
					}
				case "lost config":
					err = os.Remove(filepath.Join(s.Home, ".qwen/settings.json"))
				case "comparison":
					err = os.WriteFile(o.Deployment, []byte("{}"), 0600)
				}
				if err != nil {
					t.Error(err)
				}
			}
			out, err := s.ApplyPromotion(t.Context(), o, plan.Fingerprint)
			if err == nil || out.Outcome != "degraded" || out.Promotion.Receipt != "" {
				t.Fatal(out, err)
			}
			if (mode == "combo" || mode == "config") && !strings.Contains(out.Reason, "changed since planning") {
				t.Error(out.Reason)
			}
			ops := out.Promotion.Operations
			switch mode {
			case "combo":
				if ops[1].Seen != "other" || west.writes.Load() != 0 || ops[2].Status != "waiting" {
					t.Fatal(ops)
				}
			case "config", "lost config":
				want := "other"
				if mode == "lost config" {
					want = "not-read"
				}
				if ops[2].Seen != want || ops[3].Status != "waiting" {
					t.Fatal(ops)
				}
			case "comparison":
				if ops[3].Status != "done" || !strings.Contains(out.Reason, "comparison") {
					t.Fatal(out.Reason)
				}
			}
		})
	}
}

func TestJournalObserveDrift(t *testing.T) {
	s, o, g := applyFixture(t)
	plan := ready(t, s, o)
	p := pending(plan, s.timestamp())
	j := &p.Operations[0]
	g["east"].nodeLabel = "changed"
	if !strings.Contains(j.write(t.Context(), s, plan.Operations[0]), "changed since planning") || j.read(t.Context(), s, o) != "other" {
		t.Fatal("ignored node drift")
	}
	g["west"].noCombos = true
	if p.Operations[1].read(t.Context(), s, o) != "not-read" {
		t.Fatal("missing combo")
	}
	delete(s.Gateways.Entries, "east")
	if j.read(t.Context(), s, o) != "not-read" {
		t.Fatal("missing gateway")
	}
	pi := p.Operations[3]
	dir := filepath.Join(s.Home, ".pi/agent")
	if pi.configState(s.Home) != "not-read" {
		t.Fatal("changed home")
	}
	f := plan.Operations[3].edits.EditedFiles()[0]
	if err := os.WriteFile(f.File, f.After, 0600); err != nil {
		t.Fatal(err)
	}
	if pi.configState(dir) != "other" {
		t.Fatal("mixed file state")
	}
}

func TestPromotionCancelledDuringWrite(t *testing.T) {
	s, o, g := applyFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g["west"].onCommit = cancel
	for _, f := range g {
		f.applying.Store(true)
	}
	out, err := s.ApplyPromotion(ctx, o, ready(t, s, o).Fingerprint)
	if err == nil || out.Outcome != "degraded" {
		t.Fatal(out, err)
	}
	rows, e := s.Promotions("")
	if e != nil || len(rows) != 1 {
		t.Fatal(e)
	}
	op := rows[0].Operations[1]
	if op.Status != "done" || op.Seen != "after" || op.Note != "confirmed-by-read" || rows[0].Operations[2].Status != "waiting" || g["west"].writes.Load() != 1 {
		t.Fatal(op)
	}
}

func TestPromotionBlocksUnsafeJournalName(t *testing.T) {
	s, o, g := applyFixture(t)
	g["east"].nodeID = "gpu//private"
	before := treeOfRollback(t, s.Home)
	p, err := s.PlanPromotion(t.Context(), o)
	if !maps.Equal(before, treeOfRollback(t, s.Home)) || g["east"].writes.Load() != 0 || g["west"].writes.Load() != 0 {
		t.Fatal("unsafe plan wrote to a client or gateway")
	}
	if err != nil || p.Result != "blocked" || p.Fingerprint != "" || len(p.Blockers) == 0 || !strings.Contains(p.Blockers[0].Message, "record") {
		t.Fatal(p.Result, p.Blockers, err)
	}
	out, err := s.ApplyPromotion(t.Context(), o, "wrong")
	if err == nil || !strings.Contains(out.Reason, "blocked") || g["east"].writes.Load() != 0 || g["west"].writes.Load() != 0 {
		t.Fatal(out, err)
	}
	if _, err := os.Stat(filepath.Join(s.Home, journalRel)); !os.IsNotExist(err) {
		t.Fatal("wrote journal")
	}
}

package aideploy

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func TestRollbackRegressionGuardedCombo(t *testing.T) {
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

func TestRollbackRegressionVerifiedComboRetry(t *testing.T) {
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
			if op.Gateway != "west" || op.Rollback != "undone" || op.Before != before || digest(west.comboSteps) == before {
				t.Fatalf("missing verified restoration: %+v", op)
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

func TestRollbackRegressionStoredReceipts(t *testing.T) {
	s, id, file, _ := promoteFixture(t, false)
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(true)
	if err != nil {
		t.Fatal(err)
	}
	r := sampleReceipt(1)
	r.Checks = []Check{{Type: "route", Gateway: "lab", Status: "match", Name: "model-oma_v1", Expected: []string{"lab//model"}, Actual: []string{"lab//model"}}}
	r.ID = ""
	r.ID = digest(r)
	if err := os.WriteFile(filepath.Join(dir, "adoptions.json"), receiptBytes(t, r), 0600); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.Adoptions(""); err != nil || len(rows) != 1 || rows[0].ID != r.ID {
		t.Errorf("cannot list legacy receipt: %v %v", rows, err)
	}
	if _, err := s.Adopt(t.Context(), id, file, Options{Observe: true}); err != nil {
		t.Fatalf("cannot append alongside legacy receipt: %v", err)
	}
	if rows, err := s.Adoptions(""); err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, name := range []string{"model-oma_v1", "lab//model"} {
		if publicName(name) == name {
			t.Error("accepted legacy name in new journal", name)
		}
	}
	for _, name := range []string{"oma_private", "https://example.invalid", "../file"} {
		r.Checks[0].Name = name
		r.ID = ""
		r.ID = digest(r)
		if r.valid() {
			t.Error("accepted a name forbidden by v2.104.0")
		}
	}
}

func TestRollbackRegressionAdvice(t *testing.T) {
	for cause, advice := range map[string]string{
		"drift": "compare", "unreadable": "permissions", "no-backup": "config backup", "no-snapshot": "gateway snapshot",
	} {
		t.Run(cause, func(t *testing.T) {
			s, o, g := applyFixture(t)
			id := appliedPromotion(t, s, o, g)
			switch cause {
			case "drift":
				g["west"].comboSteps = []any{"west/other"}
			case "unreadable":
				g["west"].noCombos = true
			case "no-backup", "no-snapshot":
				pattern := ".qwen/settings.json.bak-*"
				if cause == "no-snapshot" {
					pattern = ".local/share/dotfiles/ai/gateway/backups/*.json"
				}
				files, err := filepath.Glob(filepath.Join(s.Home, pattern))
				if err != nil || len(files) == 0 {
					t.Fatal("missing test backups", err)
				}
				for _, file := range files {
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
				}
			}
			out, err := s.RollbackPromotion(t.Context(), id, true)
			if err == nil || out.Outcome != "refused" || !strings.Contains(out.Reason, cause) || !strings.Contains(strings.ToLower(out.Reason), advice) {
				t.Fatalf("expected %s and advice about %s, got %s", cause, advice, out.Reason)
			}
		})
	}
}

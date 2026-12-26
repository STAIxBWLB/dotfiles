package aideploy

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
			if op.Status != "done" || op.RolledBack {
				t.Errorf("model-add should stay done: %+v", op)
			}
			continue
		}
		if op.Status != "done" || !op.RolledBack || op.Seen != "before" {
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
	if after[".qwen/settings.json"] != before[".qwen/settings.json"] || after[".pi/agent/models.json"] != before[".pi/agent/models.json"] {
		t.Fatal("agent configs not restored")
	}
	// A second run is a no-op report.
	out, err = s.RollbackPromotion(t.Context(), id, false)
	if err != nil || out.Outcome != "rolled-back" {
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

func TestRollbackRefusals(t *testing.T) {
	for _, mode := range []string{"unknown", "drift-combo", "drift-config", "no-backup", "no-snapshot", "held-lock"} {
		t.Run(mode, func(t *testing.T) {
			s, o, g := applyFixture(t)
			id := appliedPromotion(t, s, o, g)
			switch mode {
			case "unknown":
				id = "sha256:" + strings.Repeat("0", 64)
			case "drift-combo":
				g["west"].comboSteps = []any{"west/other"}
			case "drift-config":
				writeAgentConfig(t, s.Home, ".qwen/settings.json", `{"model":{"name":"someone-else"}}`)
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
			comboBefore := append([]any{}, g["west"].comboSteps...)
			out, err := s.RollbackPromotion(t.Context(), id, false)
			if err == nil || out.Outcome != "refused" {
				t.Fatalf("%s: %+v %v", mode, out, err)
			}
			if mode != "unknown" && mode != "held-lock" {
				if len(g["west"].comboSteps) != len(comboBefore) || g["west"].comboSteps[0] != comboBefore[0] {
					t.Fatalf("%s: refusal wrote: %v", mode, g["west"].comboSteps)
				}
			}
		})
	}
}

func TestRollbackDegradedThenSecondRun(t *testing.T) {
	s, o, g := applyFixture(t)
	id := appliedPromotion(t, s, o, g)
	g["west"].failure.Store("refused")
	out, err := s.RollbackPromotion(t.Context(), id, false)
	if err == nil || out.Outcome != "degraded" || !strings.Contains(out.Reason, "Outstanding") {
		t.Fatalf("%+v %v", out, err)
	}
	g["west"].failure.Store("")
	out, err = s.RollbackPromotion(t.Context(), id, false)
	if err != nil || out.Outcome != "rolled-back" {
		t.Fatalf("second run: %+v %v", out, err)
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

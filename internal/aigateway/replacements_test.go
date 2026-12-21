package aigateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReplacementDropRefusesEveryEmptyComboBeforeWrites(t *testing.T) {
	f := newRouteFixture(t, "linux")
	combos := filepath.Join(f.dir, "combos.json")
	const initial = `[
 {"id":"c1","name":"coding","models":["g1/qwen","g2/qwen"]},
 {"id":"c2","name":"fast","models":["g1/small"]},
 {"id":"c3","name":"single-gpu","models":["gpu1/qwen"]}]`
	put(t, combos, initial, 0600)
	_, err := f.m.PlanReplacement(context.Background(), f.t, ReplacementRequest{
		Action: "replace-server", Old: "gpu1", DropFromCombos: true,
	})
	if err == nil || !strings.Contains(err.Error(), "fast, single-gpu") || !strings.Contains(err.Error(), "combo set") {
		t.Fatalf("expected all emptied combos and recovery step, got %v", err)
	}
	if got := load(t, combos); got != initial {
		t.Fatalf("refusal changed combo file: %s", got)
	}
	for _, line := range strings.Split(strings.TrimSpace(f.requests(t)), "\n") {
		if !strings.HasPrefix(line, "GET ") {
			t.Fatalf("unexpected write: %s", line)
		}
	}
	if _, err := os.Stat(filepath.Join(f.home, backupDir)); !os.IsNotExist(err) {
		t.Fatalf("refusal created a backup: %v", err)
	}
}

func TestReplacementDropKeepsComboFields(t *testing.T) {
	f := newRouteFixture(t, "linux")
	fixture := filepath.Join(f.dir, "combos.json")
	const initial = `[{"id":"c1","name":"coding","models":[{"model":"g1/qwen","weight":4},{"model":"g2/qwen","weight":2}],"strategy":"priority"}]`
	put(t, fixture, initial, 0600)
	ctx := context.Background()
	plan, err := f.m.PlanReplacement(ctx, f.t, ReplacementRequest{
		Action: "replace-server", Old: "gpu1", DropFromCombos: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Operations) != 1 || !slices.Equal(plan.Operations[0].After.([]string), []string{"g2/qwen"}) || load(t, fixture) != initial {
		t.Fatalf("bad dry-run plan: %+v", plan.Operations)
	}
	result, err := f.m.ApplyReplacement(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	var combos []map[string]any
	if err := json.Unmarshal([]byte(load(t, fixture)), &combos); err != nil {
		t.Fatal(err)
	}
	steps := anyList(combos[0]["models"])
	if len(steps) != 1 || steps[0].(map[string]any)["weight"] != float64(2) || combos[0]["strategy"] != "priority" {
		t.Fatalf("combo changed beyond removal: %v", combos)
	}
	if len(result.Writes) != 1 || result.Writes[0].Snapshot == "" {
		t.Fatalf("missing snapshot: %+v", result)
	}
}

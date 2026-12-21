package aimodels

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeGatewayFixture(t *testing.T, home, name, content string) string {
	t.Helper()
	file := filepath.Join(home, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func readGatewayFixture(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestGatewayReplaceModelThroughAllAgentWriters(t *testing.T) {
	home := t.TempDir()
	files := map[string]string{
		".qwen/settings.json":                "{\n // keep me\n \"model\":{\"name\":\"g/old\"},\"modelProviders\":{\"openai\":[{\"id\":\"g/old\",\"apiKey\":\"fixture-secret\"}]}}",
		".pi/agent/settings.json":            `{"defaultProvider":"gateway","defaultModel":"g/old"}`,
		".pi/agent/models.json":              `{"providers":{"gateway":{"baseUrl":"https://old.example/v1","models":[{"id":"g/old"}]}}}`,
		".jcode/config.toml":                 "[provider]\ndefault_model = 'g/old' # keep me\n[providers.g]\ndefault_model = 'g/old'\n[[providers.g.models]]\nid = 'g/old'\n",
		".config/opencode/opencode.jsonc":    "{ // keep me\n \"model\":\"gateway/g/old\",\"small_model\":\"gateway/g/old\",\"agent\":{\"build\":{\"model\":\"gateway/g/old\"}}}",
		".config/dotfiles/ai-locations.yaml": "locations:\n  g/old:\n    location: Lab\n    name: Old\n",
	}
	for file, original := range files {
		writeGatewayFixture(t, home, file, original)
	}
	opts := Options{Home: home, LocationFile: filepath.Join(home, ".config/dotfiles/ai-locations.yaml")}
	ctx := context.Background()
	plan, err := PlanGatewayEdits(ctx, opts, func(string) string { return "" }, GatewayEditRequest{
		Action: "replace-model", Old: "g/old", New: "g/new", Name: "New name",
	})
	if err != nil {
		t.Fatal(err)
	}
	for file, original := range files {
		if got := readGatewayFixture(t, filepath.Join(home, file)); got != original {
			t.Fatalf("planning changed %s", file)
		}
	}
	results, err := ApplyGatewayEdits(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(files) {
		t.Fatalf("got %d edits, want %d: %v", len(results), len(files), plan.Fields)
	}
	for _, result := range results {
		rel, _ := filepath.Rel(home, result.File)
		initial := files[rel]
		if got := readGatewayFixture(t, result.Backup); got != initial {
			t.Fatalf("backup for %s changed", rel)
		}
		got := readGatewayFixture(t, result.File)
		if strings.Contains(got, "g/old") || !strings.Contains(got, "g/new") ||
			strings.Contains(initial, "keep me") && !strings.Contains(got, "keep me") {
			t.Fatalf("unexpected edit to %s: %s", rel, got)
		}
	}
	loc := readGatewayFixture(t, opts.LocationFile)
	if !strings.Contains(loc, "Lab") || !strings.Contains(loc, "New name") {
		t.Fatalf("location/display-name move did not apply: %s", loc)
	}
}

func TestGatewayMoveOnlyChangesExactURL(t *testing.T) {
	home := t.TempDir()
	const old, next = "https://old.example/v1", "https://new.example/v1"
	file := writeGatewayFixture(t, home, ".pi/agent/models.json",
		`{"providers":{"gateway":{"baseUrl":"`+old+`","apiKey":"fixture-secret","models":[{"id":"other","baseUrl":"`+old+`/other"}]}}}`)
	cfg := writeGatewayFixture(t, home, ".config/dotfiles/config.yaml",
		"ai:\n  gateways:\n    lab:\n      url: "+old+" # keep me\n      token_env: TOKEN\n")
	loc := writeGatewayFixture(t, home, ".config/dotfiles/ai-locations.yaml", "locations:\n  "+old+": Gateway\n  https://old.example: Lab\n")
	plan, err := PlanGatewayEdits(context.Background(), Options{Home: home, LocationFile: loc}, func(string) string { return "" }, GatewayEditRequest{
		Action: "move", Old: old, New: next, GatewayFile: cfg, Gateway: "lab",
	})
	if err != nil {
		t.Fatal(err)
	}
	foundKey := false
	for _, field := range plan.Fields {
		if field.File == file && field.KeyReference && field.Field == "/providers/gateway/apiKey" {
			foundKey = true
		}
		if strings.Contains(field.Field, "fixture-secret") {
			t.Fatalf("plan leaked key value: %+v", field)
		}
	}
	if !foundKey {
		t.Fatal("missing key-reference location")
	}
	if _, err := ApplyGatewayEdits(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	got := readGatewayFixture(t, file)
	if !strings.Contains(got, next) || !strings.Contains(got, old+"/other") || !strings.Contains(got, "fixture-secret") {
		t.Fatalf("unexpected endpoint/key edit: %s", got)
	}
	if got := readGatewayFixture(t, cfg); !strings.Contains(got, next+" # keep me") || !strings.Contains(got, "token_env: TOKEN") {
		t.Fatalf("unexpected gateway config edit: %s", got)
	}
	if got := readGatewayFixture(t, loc); got != "locations:\n  "+next+": Gateway\n  https://new.example: Lab\n" {
		t.Fatalf("unexpected location map edit: %s", got)
	}
}

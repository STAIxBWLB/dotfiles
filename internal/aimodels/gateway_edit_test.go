package aimodels

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const gatewayModelFixtureURL = "https://old.example/v1"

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

func TestEditedFileReadBack(t *testing.T) {
	home := t.TempDir()
	file := EditedFile{File: filepath.Join(home, "settings.json")}
	if _, ok := file.ReadBack(); ok {
		t.Fatal("missing file reported as readable")
	}
	if _, ok := (EditedFile{File: home}).ReadBack(); ok {
		t.Fatal("directory reported as readable")
	}
	writeGatewayFixture(t, home, "settings.json", strings.Repeat("a", (4<<20)+1))
	if _, ok := file.ReadBack(); ok {
		t.Fatal("oversized file reported as readable")
	}
	writeGatewayFixture(t, home, "settings.json", "")
	if data, ok := file.ReadBack(); !ok || len(data) != 0 {
		t.Fatal("empty file must be distinguishable from a failed read")
	}
}

func TestGatewayReplaceModelThroughAllAgentWriters(t *testing.T) {
	home := t.TempDir()
	files := map[string]string{
		".qwen/settings.json":                "{\n // keep me\n \"model\":{\"name\":\"g/old\"},\"modelProviders\":{\"openai\":[{\"id\":\"g/old\",\"baseUrl\":\"https://old.example/v1\",\"apiKey\":\"fixture-secret\"}]}}",
		".pi/agent/settings.json":            `{"defaultProvider":"gateway","defaultModel":"g/old"}`,
		".pi/agent/models.json":              `{"providers":{"gateway":{"baseUrl":"https://old.example/v1","models":[{"id":"g/old"}]}}}`,
		".jcode/config.toml":                 "[provider]\ndefault_provider = 'g'\ndefault_model = 'g/old' # keep me\n[providers.g]\nbase_url = 'https://old.example/v1'\ndefault_model = 'g/old'\n[[providers.g.models]]\nid = 'g/old'\n",
		".config/opencode/opencode.jsonc":    "{ // keep me\n \"model\":\"gateway/g/old\",\"small_model\":\"gateway/g/old\",\"agent\":{\"build\":{\"model\":\"gateway/g/old\"}},\"provider\":{\"gateway\":{\"options\":{\"baseURL\":\"https://old.example/v1\"},\"models\":{\"g/new\":{}}}}}",
		".config/dotfiles/ai-locations.yaml": "locations:\n  g/old:\n    location: Lab\n    name: Old\n",
	}
	for file, original := range files {
		writeGatewayFixture(t, home, file, original)
	}
	opts := Options{Home: home, LocationFile: filepath.Join(home, ".config/dotfiles/ai-locations.yaml")}
	ctx := context.Background()
	plan, err := PlanGatewayEdits(ctx, opts, func(string) string { return "" }, GatewayEditRequest{
		Action: "replace-model", Old: "g/old", New: "g/new", Name: "New name", GatewayURL: gatewayModelFixtureURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	for file, original := range files {
		if got := readGatewayFixture(t, filepath.Join(home, file)); got != original {
			t.Fatalf("planning changed %s", file)
		}
	}
	edits := plan.EditedFiles()
	for _, edit := range edits {
		if data, ok := edit.ReadBack(); !ok || !bytes.Equal(data, edit.Before) {
			t.Fatalf("unexpected input for %s", edit.File)
		}
	}
	results, err := ApplyGatewayEdits(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(files) {
		t.Fatalf("got %d edits, want %d: %v", len(results), len(files), plan.Fields)
	}
	for _, edit := range edits {
		if data, ok := edit.ReadBack(); !ok || !bytes.Equal(data, edit.After) {
			t.Fatalf("writer diverged from plan for %s", edit.File)
		}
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

// With the agent filter, only that agent's config is planned; other agents
// and the location map are untouched.
func TestGatewayReplaceModelAgentFilter(t *testing.T) {
	home := t.TempDir()
	loc := filepath.Join(home, ".config/dotfiles/ai-locations.yaml")
	for file, original := range map[string]string{
		".pi/agent/settings.json":            `{"defaultProvider":"g","defaultModel":"g/old"}`,
		".pi/agent/models.json":              `{"providers":{"g":{"baseUrl":"https://old.example/v1","models":[{"id":"g/old"}]}}}`,
		".qwen/settings.json":                `{"model":{"name":"g/old"},"modelProviders":{"openai":[{"id":"g/old","baseUrl":"https://old.example/v1","apiKey":"fixture-secret"}]}}`,
		".jcode/config.toml":                 "[provider]\ndefault_provider = 'g'\ndefault_model = 'g/old'\n[providers.g]\nbase_url = 'https://old.example/v1'\ndefault_model = 'g/old'\n[[providers.g.models]]\nid = 'g/old'\n",
		".config/dotfiles/ai-locations.yaml": "locations:\n  g/old:\n    location: Lab\n",
	} {
		writeGatewayFixture(t, home, file, original)
	}
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home, LocationFile: loc},
		func(string) string { return "" }, GatewayEditRequest{
			Action: "replace-model", Old: "g/old", New: "g/new", GatewayURL: gatewayModelFixtureURL, Agent: "jcode",
		})
	if err != nil {
		t.Fatal(err)
	}
	files := plan.EditedFiles()
	if len(files) != 1 || files[0].File != filepath.Join(home, ".jcode/config.toml") {
		t.Fatalf("edited files = %+v, want only the jcode config", files)
	}
	if !slices.ContainsFunc(plan.Fields, func(f GatewayField) bool { return f.File == files[0].File }) {
		t.Fatalf("no fields for the planned file: %+v", plan.Fields)
	}
	if len(plan.Skipped) != 0 {
		t.Fatalf("filtered-out agents produced skips: %+v", plan.Skipped)
	}
	if loc := readGatewayFixture(t, loc); !strings.Contains(loc, "g/old") {
		t.Fatalf("location map changed during planning: %s", loc)
	}
}

func TestGatewayReplaceModelSkipsRoutesOnOtherEndpoints(t *testing.T) {
	home := t.TempDir()
	fixtures := map[string]string{
		".qwen/settings.json":     `{"model":{"name":"g/old"},"modelProviders":{"openai":[{"id":"g/old","baseUrl":"https://old.example/v1/other"}]}}`,
		".pi/agent/settings.json": `{"defaultProvider":"override","defaultModel":"g/old"}`,
		".pi/agent/models.json": `{"providers":{
 "override":{"baseUrl":"https://old.example/v1","models":[{"id":"g/old","baseUrl":"https://other.example/v1"}]},
 "external":{"baseUrl":"https://other.example/v1","models":[{"id":"g/old"}]}
}}`,
		".jcode/config.toml": "[provider]\ndefault_provider = 'other'\ndefault_model = 'g/old'\n[providers.other]\nbase_url = 'https://other.example/v1'\ndefault_model = 'g/old'\n[[providers.other.models]]\nid = 'g/old'\n",
		".config/opencode/config.json": `{
 "model":"gateway/alias","agent":{"review":{"model":"gateway/g/old"}},
 "provider":{"gateway":{"options":{"baseURL":"https://old.example/v1"},"models":{"alias":{"id":"g/old"}}}}
}`,
		".config/opencode/opencode.jsonc": `{"provider":{"gateway":{"options":{"baseURL":"https://other.example/v1"}}}}`,
	}
	for file, data := range fixtures {
		writeGatewayFixture(t, home, file, data)
	}
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home, LocationFile: filepath.Join(home, "locations.yaml")},
		func(string) string { return "" }, GatewayEditRequest{Action: "replace-model", Old: "g/old", New: "g/new", GatewayURL: gatewayModelFixtureURL})
	if err != nil {
		t.Fatal(err)
	}
	want := []GatewaySkippedField{
		{"qwen", ".qwen/settings.json", "/model/name"},
		{"qwen", ".qwen/settings.json", "/modelProviders/openai/0/id"},
		{"pi", ".pi/agent/models.json", "/providers/external/models/0/id"},
		{"pi", ".pi/agent/models.json", "/providers/override/models/0/id"},
		{"pi", ".pi/agent/settings.json", "/defaultModel"},
		{"jcode", ".jcode/config.toml", "/provider/default_model"},
		{"jcode", ".jcode/config.toml", "/providers/other/default_model"},
		{"jcode", ".jcode/config.toml", "/providers/other/models/0/id"},
		{"opencode", ".config/opencode/config.json", "/provider/gateway/models/alias/id"},
		{"opencode", ".config/opencode/config.json", "/model"},
		{"opencode", ".config/opencode/config.json", "/agent/review/model"},
	}
	for i := range want {
		want[i].File = filepath.Join(home, want[i].File)
	}
	if len(plan.Fields) != 0 || !slices.Equal(plan.Skipped, want) {
		t.Fatalf("edits = %+v, skips = %+v, want %+v", plan.Fields, plan.Skipped, want)
	}
	if files, err := ApplyGatewayEdits(t.Context(), plan); err != nil || len(files) != 0 {
		t.Fatalf("skipped entries produced file changes: %v, %v", files, err)
	}
	for file, original := range fixtures {
		if got := readGatewayFixture(t, filepath.Join(home, file)); got != original {
			t.Errorf("changed bytes for skipped %s: %s", file, got)
		}
	}
}

func TestGatewayReplaceModelFollowsOpenCodeModelIDs(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, "locations.yaml")}
	env := func(string) string { return "" }
	const main = `{"model":"gateway/coding","small_model":"unqualified","agent":{"build":{"model":"gateway/coding"}}}`
	mainPath := writeGatewayFixture(t, home, ".config/opencode/config.json", main)
	const models = `{"provider":{"gateway":{"options":{"baseURL":"https://old.example/v1"},"models":{"coding":{"id":"g/old"}}}}}`
	modelPath := writeGatewayFixture(t, home, ".config/opencode/opencode.jsonc", models)
	request := GatewayEditRequest{Action: "replace-model", Old: "g/old", New: "g/new", GatewayURL: gatewayModelFixtureURL}

	plan, err := PlanGatewayEdits(t.Context(), opts, env, request)
	want := GatewayField{File: modelPath, Field: "/provider/gateway/models/coding/id"}
	if err != nil || !slices.Equal(plan.Fields, []GatewayField{want}) {
		t.Fatalf("mapped edit: got %+v, %v", plan.Fields, err)
	}
	if _, err := ApplyGatewayEdits(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	targets, err := discoverOpencode(home, env)
	if err != nil || len(targets) != 1 || targets[0].Model != request.New {
		t.Fatalf("discovered OpenCode route: %+v, %v", targets, err)
	}
	if got := readGatewayFixture(t, mainPath); got != main {
		t.Fatal("stable OpenCode references changed")
	}

	const dangling = `{"model":"gateway/g/old","provider":{"gateway":{"options":{"baseURL":"https://old.example/v1"},"models":{"g/old":{}}}}}`
	for _, destination := range []string{"", `,"g/new":{"id":"different"}`} {
		source := strings.Replace(dangling, `"g/old":{}`, `"g/old":{}`+destination, 1)
		writeGatewayFixture(t, home, ".config/opencode/opencode.jsonc", source)
		_, err := PlanGatewayEdits(t.Context(), opts, env, request)
		if err == nil || !strings.Contains(err.Error(), modelPath+" /model") ||
			!strings.Contains(err.Error(), "/provider/gateway/models/g~1new") {
			t.Fatalf("expected named OpenCode entry refusal, got %v", err)
		}
		if got := readGatewayFixture(t, modelPath); got != source {
			t.Fatal("refusal changed the OpenCode config")
		}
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

func TestGatewayUseSharesMoveURLFields(t *testing.T) {
	home := t.TempDir()
	const primary = "https://old.example/v1"
	const alternate = "https://old-alt.example/v1"
	const target = "https://target.example/v1"
	const targetAlias = "https://target-alt.example/v1"
	files := map[string]string{
		".qwen/settings.json": `{"model":{"baseUrl":"https://old.example/v1"},"security":{"auth":{"apiKey":"fixture-key"}},
 "modelProviders":{"openai":[{"baseUrl":"https://old-alt.example/v1","envKey":"FIXTURE_QWEN"},{"baseUrl":"https://old.example/v1/other"},{"baseUrl":"https://target-alt.example/v1"}]}}`,
		".pi/agent/models.json": `{"providers":{"lab":{"baseUrl":"https://old.example/v1","apiKey":"fixture-key",
 "models":[{"id":"coding","baseUrl":"https://old-alt.example/v1"}]}}}`,
		".jcode/config.toml": "[providers.lab]\nbase_url = 'https://old-alt.example/v1'\napi_key_env = 'FIXTURE_JCODE'\n",
		".config/opencode/opencode.jsonc": `{"provider":{"lab":{"options":{"baseURL":"https://old.example/v1","headers":{"X-Test":"fixture-header"}}},
 "other":{"options":{"baseURL":"https://sample:fixture-unknown@example.invalid/v1"}}}}`,
	}
	for path, content := range files {
		writeGatewayFixture(t, home, path, content)
	}
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home}, func(string) string { return "" }, GatewayEditRequest{
		Action: "use", New: target, SwitchURLs: map[string]bool{primary: true, alternate: true, targetAlias: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.URLs) != 6 || len(plan.Skipped) != 2 {
		t.Fatalf("exact URL plan: %+v; unknown fields: %+v", plan.URLs, plan.Skipped)
	}
	for _, row := range plan.URLs {
		if (row.Old != primary && row.Old != alternate) || row.New != target {
			t.Fatalf("bad URL edit: %+v", row)
		}
	}
	for path, content := range files {
		if got := readGatewayFixture(t, filepath.Join(home, path)); got != content {
			t.Fatalf("planning changed %s", path)
		}
	}
	if _, err := ApplyGatewayEdits(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	for path, content := range files {
		want := strings.ReplaceAll(content, primary+`"`, target+`"`)
		want = strings.ReplaceAll(want, alternate+`"`, target+`"`)
		want = strings.ReplaceAll(want, "'"+alternate+"'", `"`+target+`"`)
		if got := readGatewayFixture(t, filepath.Join(home, path)); got != want {
			t.Fatalf("incorrect switch in %s: %s", path, got)
		}
	}
}

func TestGatewayMoveEditsAgentURLsAndListsCredentialFields(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"QWEN_HOME", "PI_CODING_AGENT_DIR", "JCODE_HOME", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(key, "")
	}
	const old, next = "https://old.example", "https://new.example/v1"
	qwen := writeGatewayFixture(t, home, ".qwen/settings.json", `{
 "model":{"baseUrl":"https://old.example"},
 "security":{"auth":{"apiKey":"fixture-qwen-auth"}},
 "modelProviders":{"openai":[{"baseUrl":"https://old.example","envKey":"FIXTURE_QWEN"}]}
}`)
	pi := writeGatewayFixture(t, home, ".pi/agent/models.json", `{
 "providers":{"gateway":{"models":[{"id":"a","baseUrl":"https://old.example"}]}}
}`)
	jcode := writeGatewayFixture(t, home, ".jcode/config.toml", "[providers.g]\nbase_url = 'https://old.example'\nenv_file = '.env'\n")
	openCode := writeGatewayFixture(t, home, ".config/opencode/opencode.jsonc", `{
 "provider":{
  "gateway":{"options":{"baseURL":"https://old.example","apiKey":"fixture-opencode","headers":{"X-Test":"fixture-header"}}},
  "external":{"options":{"baseURL":"https://old.example/other"}}
 }
}`)
	writeGatewayFixture(t, home, ".config/opencode/config.json", `{"model":"external/example"}`)
	cfg := writeGatewayFixture(t, home, ".config/dotfiles/config.yaml", "ai:\n  gateways:\n    lab:\n      url: "+old+"\n")
	loc := writeGatewayFixture(t, home, ".config/dotfiles/ai-locations.yaml", "locations:\n  "+old+": Lab\n")
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home, LocationFile: loc}, nil, GatewayEditRequest{
		Action: "move", Old: old, New: next, Gateway: "lab", GatewayFile: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, field := range plan.Fields {
		if field.KeyReference {
			keys[field.Field] = true
		}
	}
	for _, key := range []string{"/security/auth/apiKey", "/modelProviders/openai/0/envKey", "/providers/g/env_file", "/provider/gateway/options/apiKey", "/provider/gateway/options/headers"} {
		if !keys[key] {
			t.Errorf("missing key reference %s", key)
		}
	}
	if _, err := ApplyGatewayEdits(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{qwen, pi, jcode, openCode} {
		if got := readGatewayFixture(t, file); !strings.Contains(got, next) {
			t.Errorf("%s has no moved URL: %s", file, got)
		}
	}
	if got := readGatewayFixture(t, openCode); !strings.Contains(got, "fixture-opencode") ||
		!strings.Contains(got, "fixture-header") || !strings.Contains(got, old+"/other") {
		t.Fatal("Move changed a credential or a URL with a shared prefix")
	}
	if got := readGatewayFixture(t, loc); got != "locations:\n  https://new.example: Lab\n" {
		t.Fatalf("moved server key should use the report origin: %s", got)
	}
}

func TestGatewayEditPlanRefusesUnsafeInputs(t *testing.T) {
	for _, tc := range []struct {
		name, file, content, want  string
		action, location, nameFlag string
		override                   bool
		directory                  bool
		readOnly                   bool
	}{
		{name: "relative agent home", override: true, want: "QWEN_HOME is relative"},
		{name: "agent config directory", file: ".qwen/settings.json", directory: true, want: "regular file"},
		{name: "unreadable JSON", file: ".qwen/settings.json", content: "{", want: "config did not parse"},
		{name: "unreadable TOML", file: ".jcode/config.toml", content: "[missing", want: "config did not parse"},
		{name: "invalid Qwen route", file: ".qwen/settings.json", content: `{"model":{"name":"old","baseUrl":42}}`, want: "config did not parse"},
		{name: "inline TOML change unsupported", file: ".jcode/config.toml", content: "provider = { default_provider = 'g', default_model = 'old' }\n[providers.g]\nbase_url = 'https://old.example/v1'", want: "missing or ambiguous"},
		{name: "read-only agent", file: ".qwen/settings.json", content: `{"model":{"name":"old","baseUrl":"https://old.example/v1"}}`, readOnly: true, want: "writable regular file"},
		{name: "OpenCode outside V1", file: ".config/opencode/opencode.json", content: `{"agents":{}}`, want: "agents"},
		{name: "read-only OpenCode", file: ".config/opencode/opencode.json", content: `{"model":"agent/old","provider":{"agent":{"options":{"baseURL":"https://old.example/v1"},"models":{"new":{}}}}}`, readOnly: true, want: "writable regular file"},
		{name: "invalid location map", file: ".config/dotfiles/ai-locations.yaml", content: "locations: x", want: "invalid location map"},
		{name: "duplicate location key", file: ".config/dotfiles/ai-locations.yaml", content: "locations: {old: Lab, new: Rack}", want: "already contains"},
		{name: "aliased location key", file: ".config/dotfiles/ai-locations.yaml", content: "locations:\n  &old old: Lab\n  fallback: *old\n", want: "shared through"},
		{name: "shared location entries", file: ".config/dotfiles/ai-locations.yaml", content: "locations: {<<: {old: Lab}}", want: "old"},
		{name: "shared new name", file: ".config/dotfiles/ai-locations.yaml", content: "locations: {source: &shared Lab, new: *shared}", nameFlag: "new name", want: "new"},
		{name: "shared server label", file: ".config/dotfiles/ai-locations.yaml", content: "locations: {source: &shared Lab, old: *shared}", action: "replace-server", location: "Rack", want: "old"},
		{name: "missing gateway file", action: "move", want: "config did not parse"},
		{name: "gateway file directory", action: "move", file: ".config/dotfiles/config.yaml", directory: true, want: "regular file"},
		{name: "bad gateway YAML", action: "move", file: ".config/dotfiles/config.yaml", content: "ai: [", want: "config did not parse"},
		{name: "inherited gateway", action: "move", file: ".config/dotfiles/config.yaml", content: "ai: {gateways: {<<: {lab: {url: old}}}}", want: "missing or ambiguous"},
		{name: "absent gateway", action: "move", file: ".config/dotfiles/config.yaml", content: "ai: {gateways: {test: {url: old}}}", want: "missing or ambiguous"},
		{name: "different gateway URL", action: "move", file: ".config/dotfiles/config.yaml", content: "ai: {gateways: {lab: {url: different}}}", want: "missing or ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			opts := Options{Home: home, LocationFile: filepath.Join(home, ".config/dotfiles/ai-locations.yaml")}
			if tc.directory {
				if err := os.MkdirAll(filepath.Join(home, tc.file), 0700); err != nil {
					t.Fatal(err)
				}
			} else if tc.file != "" {
				file := writeGatewayFixture(t, home, tc.file, tc.content)
				if tc.readOnly {
					if err := os.Chmod(file, 0400); err != nil {
						t.Fatal(err)
					}
				}
			}
			env := func(key string) string {
				if tc.override && key == "QWEN_HOME" {
					return "relative"
				}
				return ""
			}
			action := tc.action
			if action == "" {
				action = "replace-model"
			}
			_, err := PlanGatewayEdits(t.Context(), opts, env, GatewayEditRequest{
				Action: action, Old: "old", New: "new", Name: tc.nameFlag, Location: tc.location, LocationKeys: []string{"old"},
				Gateway: "lab", GatewayURL: gatewayModelFixtureURL, GatewayFile: filepath.Join(home, ".config/dotfiles/config.yaml"),
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if tc.file != "" && !tc.directory && readGatewayFixture(t, filepath.Join(home, tc.file)) != tc.content {
				t.Fatal("plan changed the fixture")
			}
		})
	}
}

func TestGatewayLocationPlansCreateAndRelabel(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, ".config/dotfiles/ai-locations.yaml")}
	env := func(string) string { return "" }
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PlanGatewayEdits(canceled, opts, env, GatewayEditRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled plan: %v", err)
	}
	plan, err := PlanGatewayEdits(t.Context(), opts, env, GatewayEditRequest{Action: "replace-server"})
	if err != nil || len(plan.Fields) != 0 {
		t.Fatalf("server replacement without labels: %v, %v", plan.Fields, err)
	}
	plan, err = PlanGatewayEdits(t.Context(), opts, env, GatewayEditRequest{
		Action: "replace-model", Old: "old", New: "new", Name: "New",
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes, err := ApplyGatewayEdits(t.Context(), plan); err != nil || len(changes) != 1 || changes[0].Backup != "" {
		t.Fatalf("new label map has no original to back up: %v, %v", changes, err)
	}
	if _, err := ApplyGatewayEdits(t.Context(), plan); err == nil || !strings.Contains(err.Error(), "changed since discovery") {
		t.Fatalf("replaying a creation should refuse the existing map: %v", err)
	}
	plan, err = PlanGatewayEdits(t.Context(), opts, env, GatewayEditRequest{
		Action: "replace-server", Location: "Rack", LocationKeys: []string{"new", "missing"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyGatewayEdits(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	if got := readGatewayFixture(t, opts.LocationFile); !strings.Contains(got, "location: Rack") || strings.Contains(got, "missing:") {
		t.Fatalf("unexpected relabeling: %s", got)
	}
}

func TestGatewayApplyChecksOriginalBytesAndPaths(t *testing.T) {
	for _, change := range []string{"bytes", "symlink"} {
		t.Run(change, func(t *testing.T) {
			home := t.TempDir()
			original := `{"model":{"name":"old","baseUrl":"https://old.example/v1"}}`
			target := writeGatewayFixture(t, home, "config-data/qwen.json", original)
			path := filepath.Join(home, ".qwen/settings.json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			plan, err := PlanGatewayEdits(t.Context(), Options{Home: home, LocationFile: filepath.Join(home, "missing.yaml")}, func(string) string { return "" }, GatewayEditRequest{
				Action: "replace-model", Old: "old", New: "new", GatewayURL: gatewayModelFixtureURL,
			})
			if err != nil {
				t.Fatal(err)
			}
			if change == "bytes" {
				writeGatewayFixture(t, home, "config-data/qwen.json", original+"\n")
			} else {
				other := writeGatewayFixture(t, home, "config-data/other.json", original)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, path); err != nil {
					t.Fatal(err)
				}
			}
			if results, err := ApplyGatewayEdits(t.Context(), plan); err == nil || len(results) != 0 {
				t.Fatalf("apply did not refuse drift: %v, %v", results, err)
			}
			if backups, err := filepath.Glob(target + ".bak-*"); err != nil || len(backups) != 0 {
				t.Fatalf("a drift refusal created backups: %v, %v", backups, err)
			}
		})
	}
}

func TestGatewayApplyRefusesLockedTarget(t *testing.T) {
	home := t.TempDir()
	path := writeGatewayFixture(t, home, ".qwen/settings.json", `{"model":{"name":"old","baseUrl":"https://old.example/v1"}}`)
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home, LocationFile: filepath.Join(home, "missing.yaml")}, func(string) string { return "" }, GatewayEditRequest{
		Action: "replace-model", Old: "old", New: "new", GatewayURL: gatewayModelFixtureURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	release, err := lockModelDirectory(t.Context(), path, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if changes, err := ApplyGatewayEdits(ctx, plan); !errors.Is(err, context.Canceled) || len(changes) != 0 {
		t.Fatalf("a canceled lock wait should refuse without writes: %v, %v", changes, err)
	}
}

func TestGatewayLabelCreationChecksItsTargetAgain(t *testing.T) {
	home := t.TempDir()
	loc := filepath.Join(home, "labels.yaml")
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home, LocationFile: loc}, func(string) string { return "" }, GatewayEditRequest{
		Action: "replace-model", Old: "old", New: "new", Name: "New",
	})
	if err != nil {
		t.Fatal(err)
	}
	target := writeGatewayFixture(t, home, "new-target.yaml", "locations: {new: Lab}")
	if err := os.Symlink(target, loc); err != nil {
		t.Fatal(err)
	}
	if changes, err := ApplyGatewayEdits(t.Context(), plan); err == nil || !strings.Contains(err.Error(), "changed since discovery") || len(changes) != 0 {
		t.Fatalf("new symlink target should refuse without writes: %v, %v", changes, err)
	}
	if err := os.Chmod(target, 0400); err != nil {
		t.Fatal(err)
	}
	if changes, err := ApplyGatewayEdits(t.Context(), plan); err == nil || !strings.Contains(err.Error(), "writable regular file") || len(changes) != 0 {
		t.Fatalf("read-only symlink target should refuse without writes: %v, %v", changes, err)
	}
}

func TestGatewayReplacementLeavesUnrelatedLabelsAndReferencesAlone(t *testing.T) {
	home := t.TempDir()
	locations := writeGatewayFixture(t, home, "locations.yaml", "locations: {unrelated: Lab}")
	opencode := writeGatewayFixture(t, home, ".config/opencode/config.json", `{
 "model":"gateway/unrelated",
 "enabled_providers":["gateway"],
 "command":{"check":{"model":"gateway/old"}}
}`)
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home, LocationFile: locations}, func(string) string { return "" }, GatewayEditRequest{
		Action: "replace-model", Old: "old", New: "new",
	})
	if err != nil || len(plan.Fields) != 0 {
		t.Fatalf("unrelated fields entered the plan: %v, %v", plan.Fields, err)
	}
	if got := readGatewayFixture(t, opencode); !strings.Contains(got, "gateway/old") {
		t.Fatal("command references are outside replacement scope")
	}
}

func TestGatewayLabelCreationRefusesBadParentOrLock(t *testing.T) {
	home := t.TempDir()
	loc := filepath.Join(home, "locations.yaml")
	env := func(string) string { return "" }
	opts := Options{Home: home, LocationFile: loc}
	request := GatewayEditRequest{Action: "replace-model", Old: "old", New: "new", Name: "New"}
	if err := os.Symlink(filepath.Join(home, "missing-directory", "locations.yaml"), loc); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanGatewayEdits(t.Context(), opts, env, request); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("the location map symlink cannot create an absent target directory: %v", err)
	}
	if err := os.Remove(loc); err != nil {
		t.Fatal(err)
	}
	plan, err := PlanGatewayEdits(t.Context(), opts, env, request)
	if err != nil {
		t.Fatal(err)
	}
	release, err := lockModelDirectory(t.Context(), loc, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ApplyGatewayEdits(ctx, plan); !errors.Is(err, context.Canceled) {
		t.Fatalf("the location map cannot be created while its directory is locked: %v", err)
	}
}

func TestGatewayReplacementLeavesOpenCodeMarkdownDiagnosticsIntact(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, "locations.yaml")}
	env := func(string) string { return "" }
	writeGatewayFixture(t, home, ".config/opencode/opencode.json", `{
 "model":"gateway/old",
 "provider":{"gateway":{"options":{"baseURL":"https://gateway.example"},"models":{"old":{},"new":{}}}}
}`)
	const markdown = "---yaml\nmodel: [gateway/old\n"
	agent := writeGatewayFixture(t, home, ".config/opencode/agents/broken.md", markdown)
	loop := filepath.Join(filepath.Dir(agent), "directory-link")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	plan, err := PlanGatewayEdits(t.Context(), opts, env, GatewayEditRequest{
		Action: "replace-model", Old: "old", New: "new", GatewayURL: "https://gateway.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyGatewayEdits(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	if got := readGatewayFixture(t, agent); got != markdown {
		t.Fatal("replacement changed the Markdown file")
	}
	report, err := ShowOpenCodeProviders(opts, env, "gateway")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{agent, loop} {
		if !slices.ContainsFunc(report.Warnings, func(warning error) bool { return strings.Contains(warning.Error(), file) }) {
			t.Errorf("OpenCode should still report the invalid Markdown scan at %s", file)
		}
	}
}

func TestGatewayUnfilteredEndpointIsExact(t *testing.T) {
	home := t.TempDir()
	writeGatewayFixture(t, home, ".qwen/settings.json", `{"model":{"name":"g/old","baseUrl":"https://old.example/v1/"}}`)
	plan, err := PlanGatewayEdits(t.Context(), Options{Home: home}, func(string) string { return "" }, GatewayEditRequest{Action: "replace-model", Old: "g/old", New: "g/new", GatewayURL: "https://old.example/v1"})
	if err != nil || len(plan.EditedFiles()) != 0 || len(plan.Skipped) == 0 {
		t.Fatalf("plan %+v, %v", plan, err)
	}
}

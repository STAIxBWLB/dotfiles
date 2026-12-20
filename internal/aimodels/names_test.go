package aimodels

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func fixtureNameOptions(t *testing.T, locations string) Options {
	t.Helper()
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, "ai-locations.yaml")}
	writeFixture(t, opts.LocationFile, locations)
	return opts
}

func fixtureNameEnv(string) string { return "" }

func requireConfigBytes(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("unexpected bytes in %s: %q (%v), want %q", path, data, err, want)
	}
}

func TestModelNamesReportAndApply(t *testing.T) {
	opts := fixtureNameOptions(t, `locations:
  pi-provider: {provider_name: Wanted provider}
  open-provider: {provider_name: Wanted OpenCode}
  pi-model: {name: Wanted Pi}
  open-model: {name: Wanted Open}
  qwen-model: {name: Wanted Qwen}
  jcode-model: {name: Wanted Jcode}
  observed: {name: Resolved fallback}
  other-alias: {name: Fallback}
  upstream-provider: {name: Wrong provider match}
  https://lab.invalid: {name: Wrong server match}
`)
	qwen := filepath.Join(opts.Home, ".qwen", "settings.json")
	pi := filepath.Join(opts.Home, ".pi", "agent", "models.json")
	jcode := filepath.Join(opts.Home, ".jcode", "config.toml")
	openDir := filepath.Join(opts.Home, ".config", "opencode")
	lower := filepath.Join(openDir, "config.json")
	mid := filepath.Join(openDir, "opencode.json")
	upper := filepath.Join(openDir, "opencode.jsonc")
	const qwenBefore = "\xEF\xBB\xBF" + `{"modelProviders":{"openai":[{"id":"qwen-model","baseUrl":"https://lab.invalid","apiKey":"fixture-qwen-key"}, {"id":"fallback","baseUrl":"https://lab.invalid"}, {"id":"wrong-route","baseUrl":"https://elsewhere.invalid"}, {"id":"unmanaged","name":"Self managed"}],"unknown":{"id":"ignored"},"other":[{}]}}
`
	const piBefore = "\xEF\xBB\xBF" + `{
 "providers": {"pi-provider": {
    // owner comment
    "apiKey": "!fixture-pi-command", "models": [
      {"id":"pi-model",  "name": "old pi", "unknown": [1, {"k":true}]},
    ],
 }, "unused-provider": {}},
}
`
	const jcodeBefore = "[providers.lab]\r\nbase_url = 'https://lab.invalid'\r\napi_key = 'fixture-jcode-key'\r\n" +
		"[[ providers . lab . models ]] # first\r\n id = 'jcode-model'\r\n  name   =  '''old\r\nname''' # keep\r\n more = [1, 2, 3]\r\n" +
		"[[providers.lab.models]] # second\r\nid = 'qwen-model'\r\n"
	const lowerBefore = `{"provider":{"open-provider":{"name":"old provider","models":{"key":{"id":"open-model","name":"old lower"}}}}}`
	const midBefore = `{"provider":{"open-provider":{"options":{"baseURL":"https://lab.invalid/v1","headers":{"X-Test":"fixture-header-value"}}}}}`
	const upperBefore = `{
	"provider": {"open-provider": {"models": {"key": {
	   /* around value */ "name"  :  "", // keep this
	   "misc": "/* string, not comment */",
	 }, "side": {"id":"unmanaged"},},},},
}
`
	old := map[string]string{qwen: qwenBefore, pi: piBefore, jcode: jcodeBefore, lower: lowerBefore, mid: midBefore, upper: upperBefore}
	for file, data := range old {
		writeFixture(t, file, data)
	}
	cache := `{"version":1,"last":{},"records":{"qwen":{
		"qwen-model":{"resolved_model":"observed","endpoint":"https://lab.invalid"},
		"fallback":{"resolved_model":"other-alias","endpoint":"https://lab.invalid"},
		"wrong-route":{"resolved_model":"other-alias","endpoint":"https://lab.invalid"},
		"unmanaged":{"provider":"upstream-provider","endpoint":"https://lab.invalid"}
	}}}`
	writeFixture(t, modelStateFile(opts.Home), cache)
	report, err := ModelNames(opts, fixtureNameEnv)
	if err != nil || report.Schema != "dot.ai.models.names/v1" || len(report.Warnings) != 0 {
		t.Fatalf("report: %+v %v", report, err)
	}
	rows := map[string]NameRow{}
	for _, row := range report.Rows {
		rows[row.Agent+"/"+row.Configured] = row
	}
	if len(rows) != 11 || rows["qwen/qwen-model"].MatchedKey != "qwen-model" ||
		rows["qwen/fallback"].MatchedKey != "other-alias" || rows["qwen/wrong-route"].Status != nameUnmanaged ||
		rows["qwen/unmanaged"].Status != nameUnmanaged || rows["pi/pi-model"].Status != nameMismatch ||
		rows["pi/pi-provider"].Status != nameMissing || rows["opencode/open-model"].Status != nameMissing ||
		rows["opencode/open-model"].SourceFile != upper || rows["opencode/open-provider"].SourceFile != lower ||
		rows["opencode/open-model"].SourceField != "/provider/open-provider/models/key/name" {
		t.Fatalf("wrong rows: %+v", rows)
	}

	// The CLI sees the symlink path while the replacement and backup use the
	// target directory. Use a relative symlink to prove write-through.
	target := filepath.Join(opts.Home, "catalog.json")
	if err := os.Rename(pi, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../catalog.json", pi); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0640); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dryRun, err := ApplyNames(ctx, opts, fixtureNameEnv, true)
	if err != nil || len(dryRun.Refusals) != 0 || len(dryRun.Files) != 5 {
		t.Fatalf("dry run: %+v %v", dryRun, err)
	}
	for file, data := range old {
		requireConfigBytes(t, file, data)
		if backups, _ := filepath.Glob(file + ".bak-*"); len(backups) != 0 {
			t.Fatal("dry run made a backup")
		}
	}
	result, err := ApplyNames(ctx, opts, fixtureNameEnv, false)
	if err != nil || len(result.Refusals) != 0 || len(result.Files) != len(dryRun.Files) {
		t.Fatalf("apply: %+v %v", result, err)
	}
	for i, file := range result.Files {
		if file.File != dryRun.Files[i].File || !reflect.DeepEqual(file.Rows, dryRun.Files[i].Rows) {
			t.Fatalf("dry run and write disagree for %s", file.File)
		}
		requireConfigBytes(t, file.Backup, old[file.File])
		info, err := os.Stat(file.Backup)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("backup mode: %v %v", info, err)
		}
	}
	if _, err := os.Readlink(pi); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("target mode: %v %v", info, err)
	}
	requireConfigBytes(t, qwen, strings.NewReplacer(`{"id":"qwen-model"`, `{"name": "Wanted Qwen","id":"qwen-model"`, `{"id":"fallback"`, `{"name": "Fallback","id":"fallback"`).Replace(qwenBefore))
	requireConfigBytes(t, pi, strings.NewReplacer(`"pi-provider": {`, `"pi-provider": {"name": "Wanted provider",`, `"old pi"`, `"Wanted Pi"`).Replace(piBefore))
	requireConfigBytes(t, upper, strings.Replace(upperBefore, `""`, `"Wanted Open"`, 1))
	requireConfigBytes(t, mid, midBefore)
	requireConfigBytes(t, lower, strings.Replace(lowerBefore, "old provider", "Wanted OpenCode", 1))
	requireConfigBytes(t, jcode, strings.NewReplacer("'''old\r\nname'''", `"Wanted Jcode"`,
		"# second\r\n", "# second\r\nname = \"Wanted Qwen\"\r\n").Replace(jcodeBefore))
	again, err := ApplyNames(ctx, opts, fixtureNameEnv, false)
	if err != nil || len(again.Files) != 0 || len(again.Refusals) != 0 {
		t.Fatalf("idempotent apply: %+v %v", again, err)
	}
}

func TestApplyNamesRefusesFilesIndependently(t *testing.T) {
	for _, empty := range []struct{ data, field string }{
		{`{"providers":{"p":{"name":"","models":[{"id":"model","name":"old"}]}}}`, "/providers/p/name"},
		{`{"providers":{"p":{"name":"old","models":[{"id":"model","name":""}]}}}`, "/providers/p/models/0/name"},
	} {
		t.Run(empty.field, func(t *testing.T) {
			opts := fixtureNameOptions(t, "locations: {model: {name: Wanted}, p: {provider_name: Provider}}")
			pi := filepath.Join(opts.Home, ".pi", "agent", "models.json")
			qwen := filepath.Join(opts.Home, ".qwen", "settings.json")
			jcode := filepath.Join(opts.Home, ".jcode", "config.toml")
			opencode := filepath.Join(opts.Home, ".config", "opencode", "opencode.json")
			const qwenBefore = `{"modelProviders":{"openai":[{"id":"model","name":""}]}}`
			const jcodeBefore = "[[providers.lab.models]]\nid = 'model'\nname = 'old'\n"
			const opencodeBefore = `{"fixture-private-key":`
			writeFixture(t, pi, empty.data)
			writeFixture(t, qwen, qwenBefore)
			writeFixture(t, jcode, jcodeBefore)
			writeFixture(t, opencode, opencodeBefore)
			if err := os.Chmod(jcode, 0400); err != nil {
				t.Fatal(err)
			}
			report, err := ModelNames(opts, fixtureNameEnv)
			if err != nil {
				t.Fatal(err)
			}
			var missing bool
			for _, row := range report.Rows {
				if row.SourceField == empty.field && row.Status == nameMissing {
					missing = true
				}
			}
			if !missing {
				t.Fatalf("empty pi field not reported: %+v", report.Rows)
			}
			for _, dryRun := range []bool{true, false} {
				res, err := ApplyNames(t.Context(), opts, fixtureNameEnv, dryRun)
				if err != nil || len(res.Files) != 1 || res.Files[0].File != qwen || len(res.Refusals) != 3 {
					t.Fatalf("apply (dry=%v): %+v %v", dryRun, res, err)
				}
				msg := errors.Join(res.Refusals...).Error()
				for _, want := range []string{pi, empty.field, "delete the field by hand", jcode, "writable", opencode, "did not parse"} {
					if !strings.Contains(msg, want) {
						t.Fatalf("missing diagnostic %q in %s", want, msg)
					}
				}
				if strings.Contains(msg, "fixture-private-key") {
					t.Fatal("diagnostic leaked config bytes")
				}
				requireConfigBytes(t, pi, empty.data)
				requireConfigBytes(t, opencode, opencodeBefore)
				requireConfigBytes(t, jcode, jcodeBefore)
			}
			requireConfigBytes(t, qwen, strings.Replace(qwenBefore, `""`, `"Wanted"`, 1))
		})
	}
}

func TestApplyNamesDoesNotCreateMissingEntries(t *testing.T) {
	file := filepath.Join(t.TempDir(), "models.json")
	const original = `{"providers":{"p":{"models":[{"id":"new"}]}}}`
	writeFixture(t, file, original)
	conf := &nameConfigFile{path: file, dialect: piConfigJSON, data: []byte(original)}
	_, err := applyNameFile(t.Context(), conf, nil, []configValueEdit{
		{[]string{"providers", "p", "models", "2"}, "name", "Wanted"},
	}, false)
	if !errors.Is(err, errConfigEntry) {
		t.Fatalf("expected missing entry refusal: %v", err)
	}
	requireConfigBytes(t, file, original)
	// Checking the source snapshot again also prevents a stale edit to an
	// array index when an agent rewrites the file after the plan was read.
	conf.data = []byte(`{"providers":{"p":{"models":[{"id":"old"}]}}}`)
	_, err = applyNameFile(context.Background(), conf, nil, []configValueEdit{
		{[]string{"providers", "p", "models", "0"}, "name", "Wanted"},
	}, false)
	if err == nil || !strings.Contains(err.Error(), "changed since discovery") {
		t.Fatalf("expected stale plan refusal: %v", err)
	}
	requireConfigBytes(t, file, original)
	if backups, _ := filepath.Glob(file + ".bak-*"); len(backups) != 0 {
		t.Fatal("refused write left a backup")
	}
}

func TestNameConfigPatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		dialect    configDialect
		edits      []configValueEdit
		wantErr    error
		want       string
	}{
		{"bad JSONC comment", `{"model":{} /* incomplete`, openCodeJSONC, nil, errConfigSyntax, ""},
		{"Qwen requires strict trailing commas", `{"a":{},}`, qwenJSON, nil, errConfigSyntax, ""},
		{"pi refuses block comments", `{"a":{/* no */}}`, piConfigJSON, nil, errConfigSyntax, ""},
		{"non-object entry", `{"a":[42]}`, qwenJSON, []configValueEdit{{[]string{"a", "0"}, "name", "x"}}, errConfigEntry, ""},
		{"conflicting patches", `{"a":{}}`, qwenJSON, []configValueEdit{
			{[]string{"a"}, "name", "first"},
			{[]string{"a"}, "name", "second"},
		}, errConfigEntry, ""},
		{"quoted path and escaped string", `{"a\/b":{}}`, qwenJSON, []configValueEdit{
			{[]string{"a/b"}, "name", "name \"quoted\" & café"},
		}, nil, `{"a\/b":{"name": "name \"quoted\" & café"}}`},
		{"JSONC block offset with multibyte comment", "{\n  /* café\r\n */ \"a\":{\"name\": \"x\",},\n}", openCodeJSONC,
			[]configValueEdit{{[]string{"a"}, "name", "y"}}, nil, "{\n  /* café\r\n */ \"a\":{\"name\": \"y\",},\n}"},
		{"duplicate TOML key", "[a]\nname = 'old'\nname = 'duplicate'\n", jcodeTOML, nil, errConfigSyntax, ""},
		{"missing TOML table", "[a]\nname = 'old'\n", jcodeTOML, []configValueEdit{{[]string{"missing"}, "name", "x"}}, errConfigEntry, ""},
		{"non-string TOML name", "[a]\nname = 1\n", jcodeTOML, []configValueEdit{{[]string{"a"}, "name", "x"}}, errConfigEntry, ""},
		{"TOML header at EOF", "[a]", jcodeTOML, []configValueEdit{{[]string{"a"}, "name", "x"}}, nil, "[a]\nname = \"x\"\n"},
		{"TOML dotted sibling", "[a]\nother.value = 1\n", jcodeTOML, []configValueEdit{{[]string{"a"}, "name", "x"}}, nil, "[a]\nname = \"x\"\nother.value = 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := patchConfigValues([]byte(tc.data), tc.dialect, tc.edits)
			if !errors.Is(err, tc.wantErr) || string(got) != tc.want {
				t.Fatalf("patch: %q %v, want %q %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestModelNamesInvalidInputs(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"QWEN_HOME", "PI_CODING_AGENT_DIR", "JCODE_HOME", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(key, "")
	}
	opts := Options{Home: home}
	for _, key := range []string{"QWEN_HOME", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(key, "relative")
	}
	writeFixture(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"providers":[]}`)
	writeFixture(t, filepath.Join(home, ".jcode", "config.toml"), `broken`)
	report, err := ModelNames(opts, nil)
	if err != nil || len(report.Warnings) != 4 || len(report.Rows) != 0 {
		t.Fatalf("expected four warnings: %+v %v", report, err)
	}

	t.Setenv("QWEN_HOME", "")
	t.Setenv("OPENCODE_CONFIG_DIR", t.TempDir())
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{"modelProviders":false}`)
	writeFixture(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"providers":{"p":{"models":[{"name":"no id"}]}}}`)
	writeFixture(t, filepath.Join(home, ".jcode", "config.toml"), "[[providers.p.models]]\nname = 'no id'\n")
	if err := os.Mkdir(filepath.Join(os.Getenv("OPENCODE_CONFIG_DIR"), "config.json"), 0700); err != nil {
		t.Fatal(err)
	}
	res, err := ApplyNames(t.Context(), opts, nil, false)
	if err != nil || len(res.Refusals) != 3 || len(res.Files) != 0 {
		t.Fatalf("expected directory, missing ID and parse errors: %+v %v", res, err)
	}

	writeFixture(t, filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml"), "[broken")
	if _, err := ApplyNames(t.Context(), opts, nil, false); err == nil || !strings.Contains(err.Error(), "ai-locations.yaml") {
		t.Fatalf("malformed map was accepted: %v", err)
	}
	writeFixture(t, modelStateFile(home), "invalid")
	if _, err := ModelNames(opts, nil); err == nil || !strings.Contains(err.Error(), "model state") {
		t.Fatalf("malformed state was accepted: %v", err)
	}
}

func TestNameConfigWriteChecks(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "config.json")
	got, err := configWriteTarget(path)
	if err == nil || got != "" {
		t.Fatal("missing config accepted")
	}
	writeFixture(t, path, "{}")
	if err := os.Chmod(parent, 0500); err != nil {
		t.Fatal(err)
	}
	if _, err := configWriteTarget(path); err == nil || !strings.Contains(err.Error(), "unwritable parent") {
		t.Fatalf("expected unwritable parent: %v", err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	// Hold the same file's directory lock and cancel a waiting writer.
	ctx := t.Context()
	release, err := lockModelDirectory(ctx, path, "agent config")
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = writeConfigPatch(canceled, path, path, []byte("{}"), []byte("{\"name\":\"x\"}"))
	release()
	if err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("expected lock refusal: %v", err)
	}

	// An external writer removing the config before lock acquisition must
	// never make dot create it again from the earlier snapshot.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := writeConfigPatch(ctx, path, path, []byte("{}"), nil); err == nil {
		t.Fatal("removed file was recreated")
	}
	long := filepath.Join(parent, strings.Repeat("f", 250))
	writeFixture(t, long, "{}")
	target, err := configWriteTarget(long)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeConfigPatch(ctx, long, target, []byte("{}"), []byte("{\"name\":\"x\"}")); err == nil || !strings.Contains(err.Error(), "back up") {
		t.Fatalf("expected backup refusal: %v", err)
	}
	requireConfigBytes(t, long, "{}")
}

func TestApplyNamesContinuesAcrossInvalidOpenCodeLayers(t *testing.T) {
	opts := fixtureNameOptions(t, "locations: {early: {name: Early}, late: {name: Late}}")
	dir := filepath.Join(opts.Home, ".config", "opencode")
	lower := filepath.Join(dir, "config.json")
	broken := filepath.Join(dir, "opencode.json")
	upper := filepath.Join(dir, "opencode.jsonc")
	const lowerData = `{"provider":{"p":{"models":{"early":{"name":"old early"}}}}}`
	const brokenData = `{"fixture-secret":`
	const upperData = `{"provider":{"p":{"models":{"late":{"name":"old late"}}}}}`
	writeFixture(t, lower, lowerData)
	writeFixture(t, broken, brokenData)
	writeFixture(t, upper, upperData)

	result, err := ApplyNames(t.Context(), opts, fixtureNameEnv, false)
	if err != nil || len(result.Refusals) != 1 || len(result.Files) != 2 {
		t.Fatalf("expected two updated layers and one refused layer: %+v %v", result, err)
	}
	msg := result.Refusals[0].Error()
	if !strings.Contains(msg, broken) || !strings.Contains(msg, "did not parse") || strings.Contains(msg, "fixture-secret") {
		t.Fatalf("invalid diagnostic: %s", msg)
	}
	requireConfigBytes(t, lower, strings.Replace(lowerData, "old early", "Early", 1))
	requireConfigBytes(t, broken, brokenData)
	requireConfigBytes(t, upper, strings.Replace(upperData, "old late", "Late", 1))
	if backups, _ := filepath.Glob(broken + ".bak-*"); len(backups) != 0 {
		t.Fatal("refused layer got a backup")
	}
}

func TestQwenNamesUsesLastFamilyValueAtFirstPosition(t *testing.T) {
	opts := fixtureNameOptions(t, "locations: {effective: {name: Wanted}}")
	path := filepath.Join(opts.Home, ".qwen", "settings.json")
	const data = `{"modelProviders":{
		"openai":[{"id":"ignored","name":"Old"}],
		"other":[{"id":"other","name":"Other"}],
		"openai":[{"id":"effective","name":"Current"}]
	}}`
	writeFixture(t, path, data)
	report, err := ModelNames(opts, fixtureNameEnv)
	if err != nil || len(report.Rows) != 2 || report.Rows[0].Configured != "effective" || report.Rows[1].Configured != "other" {
		t.Fatalf("expected each family once in first-appearance order: %+v %v", report, err)
	}
	result, err := ApplyNames(t.Context(), opts, fixtureNameEnv, false)
	if err != nil || len(result.Refusals) != 0 || len(result.Files) != 1 || len(result.Files[0].Rows) != 1 {
		t.Fatalf("expected exactly one edit: %+v %v", result, err)
	}
	requireConfigBytes(t, path, strings.Replace(data, "Current", "Wanted", 1))
}

func TestQwenNamesMatchesResolvedIDWithEndpointFallback(t *testing.T) {
	for _, tc := range []struct {
		name, modelURL, entryURL, cachedEndpoint string
	}{
		{"security auth only", "", "", "https://auth.invalid"},
		{"persisted model endpoint", `,"baseUrl":"https://model.invalid/v1"`, "", "https://model.invalid"},
		{"entry endpoint takes precedence", "", `,"baseUrl":"https://entry.invalid/v1"`, "https://entry.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := fixtureNameOptions(t, "locations: {resolved: {name: Wanted}}")
			path := filepath.Join(opts.Home, ".qwen", "settings.json")
			data := `{"model":{"name":"alias"` + tc.modelURL + `},"security":{"auth":{"baseUrl":"https://auth.invalid/v1"}},` +
				`"modelProviders":{"openai":[{"id":"alias","name":"Old"` + tc.entryURL + `}]}}`
			writeFixture(t, path, data)
			writeFixture(t, modelStateFile(opts.Home), `{"version":1,"last":{},"records":{"qwen":{`+
				`"alias":{"resolved_model":"resolved","endpoint":"`+tc.cachedEndpoint+`"}}}}`)

			report, err := ModelNames(opts, fixtureNameEnv)
			if err != nil || len(report.Rows) != 1 {
				t.Fatalf("expected a Qwen model row: %+v %v", report, err)
			}
			row := report.Rows[0]
			if row.MatchedKey != "resolved" || row.Wanted != "Wanted" || row.Status != nameMismatch {
				t.Fatalf("resolved name did not match: %+v", row)
			}
			result, err := ApplyNames(t.Context(), opts, fixtureNameEnv, false)
			if err != nil || len(result.Files) != 1 || len(result.Refusals) != 0 {
				t.Fatalf("expected the name to be written: %+v %v", result, err)
			}
			requireConfigBytes(t, path, strings.Replace(data, `"Old"`, `"Wanted"`, 1))
		})
	}
}

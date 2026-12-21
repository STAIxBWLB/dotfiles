package aimodels

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func providerTestPaths(opts Options) (string, []string) {
	dir := filepath.Join(opts.Home, ".config", "opencode")
	paths := make([]string, 0, len(opencodeConfigFiles))
	for _, name := range opencodeConfigFiles {
		paths = append(paths, filepath.Join(dir, name))
	}
	return dir, paths
}

func TestRenameOpenCodeProvider(t *testing.T) {
	const mapBefore = "# keep this comment\nlocations:\n  'old': {location: Shared lab, provider_name: Map name}\n  'new': A different label\n"
	opts := fixtureNameOptions(t, mapBefore)
	dir, paths := providerTestPaths(opts)
	const first = `{"model":"old/custom","small_model" : "old/small","command":{"review":{"model":"old/custom", "template":"old/custom"}}}`
	const second = `{"agent":{"build":{"model":"old/custom"}}, "mode":{"plan":{"model":"old/small"}}, "enabled_providers":["old","other"],"disabled_providers":["old"]}`
	const last = `{
	"provider": {
	   // keep the key comment
	   "old" : {"options":{"baseURL":"https://lab.invalid/v1","apiKey":"fixture-private-key","headers":{"X-Token":"fixture-header"}},
		 "models":{"custom":{"id":"vendor/custom","name":"Custom"}, "small":{}}, "unknown":"old/custom"},
	   "other": {"name":"Other"}
	}, "mcp":{"server":{"command":["old/custom"]}},
	"model":"old/custom",
}`
	writeFixture(t, paths[0], first)
	writeFixture(t, paths[1], second)
	target := filepath.Join(dir, "catalog.jsonc")
	writeFixture(t, target, last)
	if err := os.Symlink("catalog.jsonc", paths[2]); err != nil {
		t.Fatal(err)
	}
	plugins := map[string]string{
		filepath.Join(dir, "plugin", "v1.ts"):               "alone\nold // private-content\n",
		filepath.Join(dir, "plugins", "nested", "index.js"): "old\nelse\nold\n",
		filepath.Join(dir, "plugins", "binary"):             "old" + string(rune(0)),
	}
	for path, data := range plugins {
		writeFixture(t, path, data)
	}
	linkedPlugin := filepath.Join(dir, "plugins", "linked.js")
	if err := os.Symlink(target, linkedPlugin); err != nil {
		t.Fatal(err)
	}

	writeFixture(t, modelStateFile(opts.Home), `{"version":1,"last":{"opencode":"vendor/custom"},"records":{"opencode":{
		"vendor/custom":{"provider":"old","resolved_model":"vendor/custom","endpoint":"https://lab.invalid"}
	}}}`)
	targets, err := discoverOpencode(opts.Home, fixtureNameEnv)
	if err != nil {
		t.Fatal(err)
	}
	oldReport, err := Inspect(t.Context(), targets, opts)
	if err != nil || len(oldReport.Agents) != 1 || oldReport.Agents[0].Location != "Shared lab" {
		t.Fatalf("initial model report: %+v %v", oldReport, err)
	}

	report, err := ShowOpenCodeProviders(opts, fixtureNameEnv, "")
	if err != nil || report.Schema != "dot.ai.models.providers/v1" || len(report.Providers) != 2 || len(report.Warnings) != 0 {
		t.Fatalf("provider report: %+v %v", report, err)
	}
	row := report.Providers[0]
	if row.ID != "old" || row.Server != "https://lab.invalid" || row.Location != "Shared lab" ||
		row.LocationKey != "old" || !slices.Equal(row.Files, []string{paths[2]}) ||
		len(row.Models) != 2 || row.Models[0].ID != "vendor/custom" || row.Models[0].Name != "Custom" ||
		len(row.References) != 6 || len(row.Plugins) != 3 || !slices.Equal(row.Plugins[0].Lines, []int{2}) ||
		row.Plugins[1].File != linkedPlugin || !row.Plugins[1].UnscannedSymlink || len(row.Plugins[1].Lines) != 0 ||
		!slices.Equal(row.Plugins[2].Lines, []int{1, 3}) {
		t.Fatalf("unexpected provider details: %+v", row)
	}

	name := "New name"
	edit := ProviderRename{Old: "old", New: "new", Name: &name, DryRun: true}
	before := map[string]string{paths[0]: first, paths[1]: second, paths[2]: last, opts.LocationFile: mapBefore}
	dry, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, edit)
	if err != nil || len(dry.Changes) != 10 || len(dry.Files) != 0 || !reflect.DeepEqual(dry.Plugins, row.Plugins) {
		t.Fatalf("dry plan: %+v %v", dry, err)
	}
	for path, data := range before {
		requireConfigBytes(t, path, data)
	}
	if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak-*")); len(backups) != 0 {
		t.Fatal("dry run created a backup")
	}
	edit.DryRun = false
	result, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, edit)
	if err != nil || len(result.Files) != 3 || !reflect.DeepEqual(dry.Changes, result.Changes) ||
		!reflect.DeepEqual(dry.Plugins, result.Plugins) {
		t.Fatalf("applied plan: %+v %v", result, err)
	}
	for _, file := range result.Files {
		requireConfigBytes(t, file.Backup, before[file.File])
		info, err := os.Stat(file.Backup)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("backup mode: %v %v", info, err)
		}
	}
	if got, err := os.Readlink(paths[2]); got != "catalog.jsonc" || err != nil {
		t.Fatalf("symlink lost: %q %v", got, err)
	}
	requireConfigBytes(t, paths[0], strings.Replace(strings.Replace(first, `"model":"old/custom"`, `"model":"new/custom"`, 2), "old/small", "new/small", 1))
	requireConfigBytes(t, paths[1], strings.ReplaceAll(second, "old", "new"))
	wantLast := strings.Replace(last, `"old" : {`, `"new" : {"name": "New name",`, 1)
	wantLast = strings.Replace(wantLast, `"model":"old/custom"`, `"model":"new/custom"`, 1)
	requireConfigBytes(t, target, wantLast)
	requireConfigBytes(t, opts.LocationFile, mapBefore)
	for path, data := range plugins {
		requireConfigBytes(t, path, data)
	}

	after, err := ShowOpenCodeProviders(opts, fixtureNameEnv, "new")
	if err != nil || len(after.Providers) != 1 || after.Providers[0].Name != name ||
		after.Providers[0].Server != row.Server || after.Providers[0].Location != row.Location ||
		after.Providers[0].LocationKey != "old" {
		t.Fatalf("renamed provider: %+v %v", after, err)
	}
	targets, err = discoverOpencode(opts.Home, fixtureNameEnv)
	if err != nil || len(targets) != 1 || targets[0].Model != "vendor/custom" || targets[0].BaseURL != "https://lab.invalid/v1" {
		t.Fatalf("renamed discovery failed: %+v %v", targets, err)
	}
	newReport, err := Inspect(t.Context(), targets, opts)
	if err != nil || len(newReport.Agents) != 1 || !reflect.DeepEqual(newReport.Agents[0], oldReport.Agents[0]) {
		t.Fatalf("model report changed after rename: %+v %v", newReport, err)
	}
	rerun, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, edit)
	if err != nil || !rerun.AlreadyRenamed || len(rerun.Files) != 0 || len(rerun.Changes) != 0 {
		t.Fatalf("rerun: %+v %v", rerun, err)
	}
}

func TestOpenCodeProviderMarkdownReferences(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	dir, paths := providerTestPaths(opts)
	writeFixture(t, paths[0], `{"provider":{"old":{},"old-extra":{}}}`)
	files := map[string]string{
		"agent/a.md":             "---\nmodel: old/coding\n---\nAgent body.\n",
		"agents/sub/b.md":        string(utf8BOM) + "---\r\nmodel: 'old/vendor/model'\r\n---\r\n",
		"command/c.md":           "---\nmodel: \"old/tool\" # comment\n---\n",
		"commands/d.md":          "---\ninfo: |\n  ---\n  text\nmodel: old/z\n---\n",
		"agents/body-only.md":    "Body mentions old/coding.\n---\nmodel: old/coding\n---\n",
		"agents/other.md":        "---\nmodel: old-extra/item\n---\n",
		"agents/nested-field.md": "---\nagent:\n  model: old/x\n---\n",
		"agents/object-model.md": "---\nmodel: {provider: old, model: x}\n---\n",
		"commands/ignored.txt":   "---\nmodel: old/x\n---\n",
	}
	for rel, content := range files {
		writeFixture(t, filepath.Join(dir, rel), content)
	}
	external := filepath.Join(t.TempDir(), "unscanned.md")
	writeFixture(t, external, "---\nmodel: old/private\n---\n")
	link := filepath.Join(dir, "commands", "linked.md")
	if err := os.Symlink(external, link); err != nil {
		t.Fatal(err)
	}
	report, err := ShowOpenCodeProviders(opts, fixtureNameEnv, "")
	if err != nil || len(report.Providers) != 2 || len(report.Warnings) != 0 {
		t.Fatalf("show: %+v, %v", report, err)
	}
	want := []ProviderMarkdownMatch{
		{File: filepath.Join(dir, "agent/a.md"), Field: "model"},
		{File: filepath.Join(dir, "agents/sub/b.md"), Field: "model"},
		{File: filepath.Join(dir, "command/c.md"), Field: "model"},
		{File: filepath.Join(dir, "commands/d.md"), Field: "model"},
		{File: link, UnscannedSymlink: true},
	}
	if got := report.Providers[0].Markdown; report.Providers[0].ID != "old" || !slices.Equal(got, want) {
		t.Fatalf("old Markdown matches = %+v, want %+v", got, want)
	}
	other := []ProviderMarkdownMatch{{File: filepath.Join(dir, "agents/other.md"), Field: "model"}, {File: link, UnscannedSymlink: true}}
	if got := report.Providers[1].Markdown; report.Providers[1].ID != "old-extra" || !slices.Equal(got, other) {
		t.Fatalf("old-extra Markdown matches = %+v, want %+v", got, other)
	}
	for _, dry := range []bool{true, false, false} {
		result, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, ProviderRename{Old: "old", New: "new", DryRun: dry})
		if err != nil || len(result.Warnings) != 0 || !slices.Equal(result.Markdown, want) {
			t.Fatalf("rename dry=%t: %+v, %v", dry, result, err)
		}
		for rel, content := range files {
			requireConfigBytes(t, filepath.Join(dir, rel), content)
		}
		requireConfigBytes(t, external, "---\nmodel: old/private\n---\n")
		if target, err := os.Readlink(link); err != nil || target != external {
			t.Fatalf("Markdown symlink = %q, %v", target, err)
		}
	}
}

func TestOpenCodeMarkdownLoadingRules(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	dir, paths := providerTestPaths(opts)
	writeFixture(t, paths[0], `{"provider":{"old":{}}}`)
	files := map[string]string{
		"agent/tagged.md":         "---yaml\nmodel: old/agent\n---\nAgent body.\n",
		"agent/uppercase.MD":      "---\nmodel: old/uppercase\n---\nAgent body.\n",
		"agent/yaml-uppercase.md": "---YAML\nmodel: old/yaml-uppercase\n---\n",
		"command/not-yaml.md":     "----yaml\nmodel: old/no-match\n---\n",
		"command/tagged.md":       "--- yaml\r\nmodel: old/command\r\n---\r\nCommand body.\n",
		"command/yml.md":          "---yml\nmodel: old/yml\n---\n",
		"command/yml-mixed.md":    "--- Yml\nmodel: old/yml-mixed\n---\n",
	}
	for rel, data := range files {
		writeFixture(t, filepath.Join(dir, rel), data)
	}
	external := t.TempDir()
	externalFile := filepath.Join(external, "target.md")
	const externalData = "---\nmodel: old/symlink-target\n---\n"
	writeFixture(t, externalFile, externalData)
	if err := os.Mkdir(filepath.Join(dir, "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"agents/ignored.txt":  externalFile,
		"agents/linked.md":    externalFile,
		"agents/nested":       external,
		"agents/upper-dir.MD": external,
		"agents/upper.MD":     externalFile,
		"commands":            external,
	}
	for rel, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, rel)); err != nil {
			t.Fatal(err)
		}
	}
	wantLowercase := []ProviderMarkdownMatch{
		{File: filepath.Join(dir, "agent/tagged.md"), Field: "model"},
		{File: filepath.Join(dir, "agent/yaml-uppercase.md"), Field: "model"},
		{File: filepath.Join(dir, "agents/linked.md"), UnscannedSymlink: true},
		{File: filepath.Join(dir, "agents/nested"), UnscannedSymlink: true},
		{File: filepath.Join(dir, "agents/upper-dir.MD"), UnscannedSymlink: true},
		{File: filepath.Join(dir, "command/tagged.md"), Field: "model"},
		{File: filepath.Join(dir, "command/yml-mixed.md"), Field: "model"},
		{File: filepath.Join(dir, "command/yml.md"), Field: "model"},
		{File: filepath.Join(dir, "commands"), UnscannedSymlink: true},
	}
	wantFolded := slices.Insert(slices.Clone(wantLowercase), 5, ProviderMarkdownMatch{File: filepath.Join(dir, "agents/upper.MD"), UnscannedSymlink: true})
	wantFolded = slices.Insert(wantFolded, 1, ProviderMarkdownMatch{File: filepath.Join(dir, "agent/uppercase.MD"), Field: "model"})
	for _, tc := range []struct {
		platform string
		want     []ProviderMarkdownMatch
	}{
		{"darwin", wantFolded},
		{"windows", wantFolded},
		{"linux", wantLowercase},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			matches, warnings := scanOpenCodeMarkdownForPlatform(dir, []string{"old"}, tc.platform)
			if len(warnings) != 0 || !slices.Equal(matches["old"], tc.want) {
				t.Fatalf("Markdown matches = %+v, want %+v; warnings = %v", matches["old"], tc.want, warnings)
			}
		})
	}
	want := wantLowercase
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		want = wantFolded
	}
	show, err := ShowOpenCodeProviders(opts, fixtureNameEnv, "old")
	if err != nil || len(show.Providers) != 1 || len(show.Warnings) != 0 {
		t.Fatalf("show: %+v, %v", show, err)
	}
	if got := show.Providers[0].Markdown; !slices.Equal(got, want) {
		t.Errorf("show Markdown matches = %+v, want %+v", got, want)
	}
	rename, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, ProviderRename{Old: "old", New: "new"})
	if err != nil || len(rename.Files) != 1 || len(rename.Warnings) != 0 {
		t.Fatalf("rename: %+v, %v", rename, err)
	}
	if !slices.Equal(rename.Markdown, want) {
		t.Errorf("rename Markdown matches = %+v, want %+v", rename.Markdown, want)
	}
	for rel, data := range files {
		requireConfigBytes(t, filepath.Join(dir, rel), data)
	}
	requireConfigBytes(t, externalFile, externalData)
	for rel, wantTarget := range links {
		if got, err := os.Readlink(filepath.Join(dir, rel)); err != nil || got != wantTarget {
			t.Errorf("symlink %s = %q, %v; want %q", rel, got, err, wantTarget)
		}
	}
}

func TestOpenCodeJSONFrontmatter(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	dir, paths := providerTestPaths(opts)
	writeFixture(t, paths[0], `{"provider":{"old":{}}}`)
	files := map[string]string{
		"agent/json.md":          "---json\n{\"model\":\"old/agent\"}\n---\nAgent body.\n",
		"agent/wrong-tag.md":     "---JSON\n{\"model\":\"old/wrong-tag\"}\n---\n",
		"agent/wrong-key.md":     "---json\n{\"Model\":\"old/wrong-key\"}\n---\n",
		"commands/wrong-type.md": "---json\n{\"model\":{\"id\":\"old/wrong-type\"}}\n---\n",
		"commands/invalid.md":    "---json\n{\"model\":\"old/fixture-secret\",}",
		"commands/mixed.md":      "---json\n# a comment with JSON data\n{\"model\":\"old/fixture-secret\"}\n---\n",
		"commands/trailing.md":   "---json\n{\"model\":\"old/fixture-secret\"} {}\n---\n",
	}
	for rel, data := range files {
		writeFixture(t, filepath.Join(dir, rel), data)
	}
	check := func(matches []ProviderMarkdownMatch, warnings []error) {
		t.Helper()
		want := []ProviderMarkdownMatch{{File: filepath.Join(dir, "agent/json.md"), Field: "model"}}
		if !slices.Equal(matches, want) {
			t.Errorf("Markdown matches = %+v, want %+v", matches, want)
		}
		if len(warnings) != 3 {
			t.Fatalf("Markdown warnings = %v, want three sanitized warnings", warnings)
		}
		for i, rel := range []string{"commands/invalid.md", "commands/mixed.md", "commands/trailing.md"} {
			message := warnings[i].Error()
			if !strings.Contains(message, filepath.Join(dir, rel)) || !strings.Contains(message, "Check its frontmatter") ||
				strings.Contains(message, "fixture-secret") || strings.Contains(message, "invalid character") {
				t.Errorf("unsanitized or incomplete warning for %s: %s", rel, message)
			}
		}
	}
	show, err := ShowOpenCodeProviders(opts, fixtureNameEnv, "old")
	if err != nil || len(show.Providers) != 1 {
		t.Fatalf("show: %+v, %v", show, err)
	}
	check(show.Providers[0].Markdown, show.Warnings)
	result, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, ProviderRename{Old: "old", New: "new"})
	if err != nil || len(result.Files) != 1 {
		t.Fatalf("rename: %+v, %v", result, err)
	}
	check(result.Markdown, result.Warnings)
	for rel, data := range files {
		requireConfigBytes(t, filepath.Join(dir, rel), data)
	}
}

func TestOpenCodeMarkdownClosingDelimiters(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	dir, paths := providerTestPaths(opts)
	writeFixture(t, paths[0], `{"provider":{"old":{}}}`)
	fixtures := []struct {
		file, data string
		match      bool
	}{
		{"agent/comment-json.md", "---json\r\n  # model: old/ignored\r\n\r\n\t# another comment\r\n---\r\n", false},
		{"agent/comment-yaml.md", "---\n  # model: old/ignored\n \n\t# another comment", false},
		{"agent/empty.md", "---json\n----\nBody without a model.\n", false},
		{"agent/eof.md", "---\nmodel: old/yaml-eof", true},
		{"agents/eof-newline.md", "---\nmodel: old/yaml-line\n", true},
		{"agents/indented.md", "---\nnotes: |\n  ---json\n  ----\nmodel: old/indented\n----\n[invalid YAML body\n", true},
		{"agents/prefix.md", "---\nmodel: old/yaml-prefix\n---json\n[invalid YAML body\n", true},
		{"command/dashes.md", "---json\n{\"model\":\"old/json-dashes\"}\n----\nInvalid JSON body.\n", true},
		{"command/eof.md", "---json\n{\"model\":\"old/json-eof\"}", true},
		{"commands/eof-newline.md", "---json\n{\"model\":\"old/json-line\"}\n", true},
		{"commands/prefix.md", "---json\r\n{\"model\":\"old/json-prefix\"}\r\n---json\r\nInvalid JSON body.\r\n", true},
	}
	var want []ProviderMarkdownMatch
	for _, fixture := range fixtures {
		path := filepath.Join(dir, fixture.file)
		writeFixture(t, path, fixture.data)
		if fixture.match {
			want = append(want, ProviderMarkdownMatch{File: path, Field: "model"})
		}
	}
	show, err := ShowOpenCodeProviders(opts, fixtureNameEnv, "old")
	if err != nil || len(show.Providers) != 1 {
		t.Fatalf("show: %+v, %v", show, err)
	}
	if len(show.Warnings) != 0 || !slices.Equal(show.Providers[0].Markdown, want) {
		t.Errorf("show Markdown matches = %+v, warnings = %v; want %+v", show.Providers[0].Markdown, show.Warnings, want)
	}
	rename, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, ProviderRename{Old: "old", New: "new"})
	if err != nil || len(rename.Files) != 1 || len(rename.Warnings) != 0 || !slices.Equal(rename.Markdown, want) {
		t.Errorf("rename: %+v, %v; want Markdown matches %+v", rename, err, want)
	}
	for _, fixture := range fixtures {
		requireConfigBytes(t, filepath.Join(dir, fixture.file), fixture.data)
	}
}

func TestOpenCodeMarkdownWarningsDoNotExposeFrontmatter(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "agent", "invalid.md")
	writeFixture(t, bad, "---\nprivate: fixture-secret\nmodel: [\n---\n")
	matches, warnings := scanOpenCodeMarkdown(dir, []string{"old"})
	if len(matches) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0].Error(), bad) ||
		strings.Contains(warnings[0].Error(), "fixture-secret") {
		t.Fatalf("Markdown diagnostics: %+v, %v", matches, warnings)
	}
}

func TestRenameOpenCodeProviderRefusalsLeaveFilesUntouched(t *testing.T) {
	const original = `{"provider":{"old":{}}, "model":"old/model"}`
	for _, tc := range []struct {
		name, base, upper, labels, want string
		edit                            ProviderRename
		readonly                        bool
	}{
		{name: "unknown old", base: `{}`, want: "is absent"},
		{name: "existing new", base: `{"provider":{"old":{},"new":{}}}`, want: "already exists"},
		{name: "slash", base: original, want: "invalid provider ID", edit: ProviderRename{Old: "old", New: "new/other"}},
		{name: "empty ID", base: original, want: "invalid provider ID", edit: ProviderRename{Old: "old", New: " "}},
		{name: "two files define old", base: original, upper: `{"provider":{"old":{}}}`, want: "Consolidate"},
		{name: "repeated key in one file", base: `{"provider":{"old":{},"old":{}}}`, want: "/provider/old"},
		{name: "V2 providers", base: original, upper: `{"providers":{"untouched":{}}}`, want: "opencode.jsonc uses OpenCode V2 configuration at providers"},
		{name: "V2 agents", base: original, upper: `{"agents":{}}`, want: "only V1"},
		{name: "V2 commands", base: original, upper: `{"commands":{}}`, want: "only V1"},
		{name: "V2 object ref", base: original, upper: `{"agent":{"plan":{"model":{"providerID":"old","model":"m"}}}}`, want: "agent.plan.model"},
		{name: "V2 image model ref", base: original, upper: `{"experimental":{"image_generate":{"model":{"providerID":"old","model":"m"}}}}`, want: "experimental.image_generate.model"},
		{name: "malformed sibling", base: original, upper: `{fixture-secret:`, want: "did not parse"},
		{name: "read-only sibling", base: original, upper: `{"model":"old/model"}`, readonly: true, want: "writable"},
		{name: "bad provider block", base: `{"provider":42}`, want: "/provider"},
		{name: "bad mode", base: original, upper: `{"mode":{"bad":true}}`, want: "/mode/bad"},
		{name: "bad reference", base: original, upper: `{"model":2}`, want: "/model"},
		{name: "bad command reference", base: original, upper: `{"command":{"bad":{"model":false}}}`, want: "/command/bad/model"},
		{name: "bad filter", base: original, upper: `{"disabled_providers":{}}`, want: "/disabled_providers"},
		{name: "bad filter item", base: original, upper: `{"enabled_providers":[true]}`, want: "/enabled_providers/0"},
		{name: "bad options", base: `{"provider":{"old":{"options":{"baseURL":[]}}}}`, want: "/provider"},
		{name: "bad root", base: `[]`, want: "did not parse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := fixtureNameOptions(t, tc.labels)
			dir, paths := providerTestPaths(opts)
			writeFixture(t, paths[0], tc.base)
			if tc.upper != "" {
				writeFixture(t, paths[2], tc.upper)
			}
			if tc.readonly {
				if err := os.Chmod(paths[2], 0400); err != nil {
					t.Fatal(err)
				}
			}
			edit := tc.edit
			if edit.Old == "" {
				edit = ProviderRename{Old: "old", New: "new"}
			}
			result, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, edit)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "fixture-secret") || len(result.Files) > 0 {
				t.Fatalf("expected refusal %q: %+v %v", tc.want, result, err)
			}
			requireConfigBytes(t, paths[0], tc.base)
			if tc.upper != "" {
				requireConfigBytes(t, paths[2], tc.upper)
			}
			requireConfigBytes(t, opts.LocationFile, tc.labels)
			if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak-*")); len(backups) != 0 {
				t.Fatal("refusal left backup files")
			}
		})
	}
}

func TestProviderConfigBatchPreflight(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.json")
	// The target fits NAME_MAX, but the backup filename does not.
	second := filepath.Join(dir, strings.Repeat("p", 250))
	files := make([]providerConfigEdit, 0, 2)
	for _, path := range []string{first, second} {
		writeFixture(t, path, "{}")
		target, err := configWriteTarget(path)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, providerConfigEdit{path: path, target: target, before: []byte("{}"), after: []byte(`{"a":1}`)})
	}
	_, err := writeProviderConfigs(t.Context(), files, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "back up") {
		t.Fatalf("expected backup failure: %v", err)
	}
	for _, file := range files {
		requireConfigBytes(t, file.path, "{}")
	}
	if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak-*")); len(backups) != 0 {
		t.Fatal("backup staging left artifacts after refusal")
	}
	stale := errors.New("stale snapshot")
	if _, err := writeProviderConfigs(t.Context(), files, func() error { return stale }); !errors.Is(err, stale) {
		t.Fatalf("expected snapshot refusal: %v", err)
	}
	release, err := lockModelDirectory(t.Context(), first, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := writeProviderConfigs(ctx, files, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("expected lock refusal: %v", err)
	}
}

func TestOpenCodeProviderWritesExistingName(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	_, files := providerTestPaths(opts)
	const before = `{"provider":{"old":{"name":"Old Name", "extra":true}}}`
	path := files[0]
	writeFixture(t, path, before)
	const unrelated = `{"model":"other/model"}`
	writeFixture(t, files[1], unrelated)
	name := "New Name"
	res, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, ProviderRename{Old: "old", New: "new", Name: &name})
	if err != nil || len(res.Files) != 1 {
		t.Fatalf("rename: %+v %v", res, err)
	}
	requireConfigBytes(t, path, strings.NewReplacer(`"old"`, `"new"`, "Old Name", "New Name").Replace(before))
	requireConfigBytes(t, files[1], unrelated)
}

func TestOpenCodeProviderPatchSpans(t *testing.T) {
	data := []byte(`{ "provider": { "old\u002Fx": { "name": "a" } } }`)
	layer, err := readOpenCodeLayer("fixture", data)
	if err != nil {
		t.Fatal(err)
	}
	id := "old/x"
	node := layer.tree.children["provider"].children[id]
	if node == nil || !bytes.Equal(data[node.keySpan.start:node.keySpan.end], []byte(`"old\u002Fx"`)) {
		t.Fatal("the key span should include the original escape")
	}
}

func TestOpenCodeProviderShowWarnings(t *testing.T) {
	for _, key := range []string{"OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(key, "")
	}
	opts := fixtureNameOptions(t, "[broken")
	dir, paths := providerTestPaths(opts)
	report, err := ShowOpenCodeProviders(opts, nil, "")
	if err != nil || len(report.Providers) != 0 || len(report.Warnings) != 1 {
		t.Fatalf("empty provider report: %+v %v", report, err)
	}
	if _, err := ShowOpenCodeProviders(opts, nil, "missing"); err == nil || !strings.Contains(err.Error(), "is absent") {
		t.Fatalf("unknown show filter: %v", err)
	}
	relative := func(string) string { return "relative" }
	if _, err := ShowOpenCodeProviders(opts, relative, ""); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("bad config directory: %v", err)
	}
	if err := os.MkdirAll(paths[0], 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ShowOpenCodeProviders(opts, nil, ""); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("bad layer path: %v", err)
	}
	if err := os.Remove(paths[0]); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, paths[0], `{"provider":{"old":{}}}`)
	path := filepath.Join(dir, "plugins", "too-large.ts")
	writeFixture(t, path, "")
	if err := os.Truncate(path, (4<<20)+1); err != nil {
		t.Fatal(err)
	}
	report, err = ShowOpenCodeProviders(opts, nil, "")
	if err != nil || len(report.Providers) != 1 || len(report.Warnings) != 2 ||
		!strings.Contains(report.Warnings[1].Error(), path) {
		t.Fatalf("expected only map and plugin warnings: %+v %v", report, err)
	}
}

func TestProviderSnapshotAndTargetChanges(t *testing.T) {
	opts := fixtureNameOptions(t, "locations: {old: Lab}")
	dir, paths := providerTestPaths(opts)
	const data = `{"provider":{"old":{}}}`
	writeFixture(t, paths[0], data)
	_, layers, err := openCodeProviderInventory(opts, fixtureNameEnv)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyProviderSnapshot(dir, layers); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, paths[1], `{"model":"old/model"}`)
	if err := verifyProviderSnapshot(dir, layers); err == nil || !strings.Contains(err.Error(), paths[1]) {
		t.Fatalf("new layer did not invalidate snapshot: %v", err)
	}
	if err := os.Remove(paths[1]); err != nil {
		t.Fatal(err)
	}
	target, err := configWriteTarget(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	files := []providerConfigEdit{{path: paths[0], target: target}, {path: paths[0], target: target}}
	if err := validateProviderTargets(files); err == nil || !strings.Contains(err.Error(), "separate target") {
		t.Fatalf("target collision: %v", err)
	}
	files[0].target = paths[1]
	if err := validateProviderTargets(files); err == nil || !strings.Contains(err.Error(), "changed since discovery") {
		t.Fatalf("target change: %v", err)
	}
	if err := os.Chmod(paths[0], 0400); err != nil {
		t.Fatal(err)
	}
	if err := validateProviderTargets(files); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("target mode change: %v", err)
	}
}

func TestProviderConfigBatchRollback(t *testing.T) {
	for _, rollbackFails := range []bool{false, true} {
		dir := t.TempDir()
		first, second := filepath.Join(dir, "first.json"), filepath.Join(dir, "second.json")
		files := []providerConfigEdit{
			{path: first, target: first, before: []byte("{}"), after: []byte(`{"a":1}`)},
			{path: second, target: second, before: []byte("{}"), after: []byte(`{"b":1}`)},
		}
		for _, file := range files {
			writeFixture(t, file.path, string(file.before))
		}
		fail := errors.New("simulated filesystem error")
		replace := func(path string, data []byte, mode os.FileMode) error {
			if path == second || (rollbackFails && bytes.Equal(data, files[0].before)) {
				return fail
			}
			return os.WriteFile(path, data, mode)
		}
		receipt, err := replaceProviderConfigs(files, replace)
		if !errors.Is(err, fail) || len(receipt) != 0 {
			t.Fatalf("expected batch failure: %+v %v", receipt, err)
		}
		backups, errGlob := filepath.Glob(filepath.Join(dir, "*.bak-*"))
		if errGlob != nil {
			t.Fatal(errGlob)
		}
		wantBackups, wantFirst := 0, "{}"
		if rollbackFails {
			wantBackups, wantFirst = 2, string(files[0].after)
			if !strings.Contains(err.Error(), "Review backup") {
				t.Fatalf("rollback failure needs a recovery path: %v", err)
			}
		}
		requireConfigBytes(t, first, wantFirst)
		requireConfigBytes(t, second, "{}")
		if len(backups) != wantBackups {
			t.Fatalf("backups: %v, want %d", backups, wantBackups)
		}
		for _, backup := range backups {
			requireConfigBytes(t, backup, "{}")
		}
	}
}

func TestRenameLeavesReadOnlyLocationMapUntouched(t *testing.T) {
	opts := fixtureNameOptions(t, "locations: {old: Lab}")
	_, paths := providerTestPaths(opts)
	const first = `{"provider":{"old":{}}}`
	writeFixture(t, paths[0], first)
	if err := os.Chmod(opts.LocationFile, 0400); err != nil {
		t.Fatal(err)
	}
	edit := ProviderRename{Old: "old", New: "new"}
	result, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, edit)
	if err != nil || len(result.Files) != 1 {
		t.Fatalf("read-only map should not affect rename: %+v %v", result, err)
	}
	requireConfigBytes(t, paths[0], strings.Replace(first, "old", "new", 1))
	requireConfigBytes(t, opts.LocationFile, "locations: {old: Lab}")
}

func TestRenameRefusesLayersWithSharedTarget(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	dir, paths := providerTestPaths(opts)
	const first = `{"provider":{"old":{}}}`
	const shared = `{"model":"old/item"}`
	writeFixture(t, paths[0], first)
	target := filepath.Join(dir, "references.jsonc")
	writeFixture(t, target, shared)
	for _, path := range paths[1:] {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	edit := ProviderRename{Old: "old", New: "new", DryRun: true}
	_, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, edit)
	if err == nil || !strings.Contains(err.Error(), "separate target") {
		t.Fatalf("shared target refusal: %v", err)
	}
	requireConfigBytes(t, paths[0], first)
	requireConfigBytes(t, target, shared)
}

func TestProviderBatchRechecksTargetAfterLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeFixture(t, path, "{}")
	target, err := configWriteTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	files := []providerConfigEdit{{path: path, target: target, before: []byte("{}"), after: []byte(`{"name":"new"}`)}}
	_, err = writeProviderConfigs(t.Context(), files, func() error { return os.Chmod(path, 0400) })
	if err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("expected a target permission refusal after acquiring the lock: %v", err)
	}
	requireConfigBytes(t, path, "{}")
}

func TestOpenCodePluginScanReportsInvalidAncestor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-directory")
	writeFixture(t, path, "private fixture")
	matches, warnings := scanOpenCodePlugins(path, []string{"old"})
	if len(matches) != 0 || len(warnings) != 2 {
		t.Fatalf("expected warnings for both plugin roots: %+v %v", matches, warnings)
	}
}

func TestOpenCodeProviderShowFallsBackToServerLabel(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	_, paths := providerTestPaths(opts)
	writeFixture(t, paths[0], `{"model":"local/item","provider":{"local":{"options":{"baseURL":"https://server.invalid/v1"}}}}`)
	writeFixture(t, filepath.Join(opts.Home, ".config", "dotfiles", "ai-locations.yaml"),
		"locations: {local: Local key, https://server.invalid: Server label}")
	writeFixture(t, modelStateFile(opts.Home), "not a state file")
	report, err := ShowOpenCodeProviders(opts, fixtureNameEnv, "local")
	if err != nil || len(report.Warnings) != 1 || len(report.Providers) != 1 ||
		report.Providers[0].Location != "Server label" || report.Providers[0].LocationKey != "https://server.invalid" {
		t.Fatalf("expected a server label with a state warning: %+v %v", report, err)
	}
}

func TestOpenCodeProviderRenameRefusesSymlinkLoop(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	_, paths := providerTestPaths(opts)
	const data = `{"model":"old/item","provider":{"old":{}}}`
	writeFixture(t, paths[0], data)
	if err := os.Symlink(filepath.Base(paths[1]), paths[1]); err != nil {
		t.Fatal(err)
	}
	_, err := RenameOpenCodeProvider(t.Context(), opts, fixtureNameEnv, ProviderRename{Old: "old", New: "new"})
	if err == nil || !strings.Contains(err.Error(), paths[1]) || !strings.Contains(err.Error(), "readable") {
		t.Fatalf("expected read refusal for the symlink loop: %v", err)
	}
	requireConfigBytes(t, paths[0], data)
}

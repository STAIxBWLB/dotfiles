package aimodels

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLabelMapFieldOrder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "map.yaml")
	modelFile(t, file, `locations:
  route:
    provider_name: Gateway
  served:
    location: Lab
    name: Resolved
  configured:
    name: Configured
  "https://server":
    location: Server
    name: Wrong
`)
	m, warning := readLocations(file)
	if warning != "" || m == nil {
		t.Fatal(warning)
	}
	a := Agent{ConfiguredModel: "configured", Endpoint: "https://server", Observation: Observation{Provider: "route", ResolvedModel: "served"}}
	for _, tc := range []struct{ field, value, key string }{
		{fieldLocation, "Lab", "served"}, {fieldName, "Configured", "configured"}, {fieldProviderName, "Gateway", "route"},
	} {
		if value, key := m.match(a, tc.field); value != tc.value || key != tc.key {
			t.Errorf("%s matched (%q, %q), want (%q, %q)", tc.field, value, key, tc.value, tc.key)
		}
	}
	a.ConfiguredModel, a.ResolvedModel = "absent", "absent"
	if value, key := m.match(a, fieldName); value != "" || key != "" {
		t.Fatalf("model name matched %q at %q", value, key)
	}
}

func TestLabelMapEditRoundTrip(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "map.yaml")
	const original = `# Inventory
locations:
  first: "Quoted" # keep this
  # About the second entry
  second:
    name: 'Keep name'
    location: Edit me # keep this too
  last: Last
`
	modelFile(t, file, original)
	opts := Options{Home: home, LocationFile: file}
	apply := func(edit LabelEdit) LabelChange {
		t.Helper()
		result, err := ManageLabels(t.Context(), opts, []Agent{{Agent: "pi", Endpoint: "new"}}, edit)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Changes) == 1 {
			return result.Changes[0]
		}
		return LabelChange{}
	}
	apply(LabelEdit{Action: "set", Key: "second", Fields: map[string]string{fieldLocation: "Edited"}})
	if got, want := labelFile(t, file), strings.Replace(original, "Edit me", "Edited", 1); got != want {
		t.Fatalf("map outside the edited value changed:\n%s\nwant:\n%s", got, want)
	}
	change := apply(LabelEdit{Action: "set", Key: "new", Fields: map[string]string{fieldLocation: "New"}})
	if change != (LabelChange{"pi", "new", "started"}) || !strings.HasSuffix(labelFile(t, file), "  new: New\n") {
		t.Fatalf("new label = %+v", change)
	}
	change = apply(LabelEdit{Action: "unset", Key: "new", Fields: map[string]string{fieldLocation: ""}})
	if change != (LabelChange{"pi", "new", "stopped"}) || strings.Contains(labelFile(t, file), "new:") {
		t.Fatalf("removed label = %+v", change)
	}
	apply(LabelEdit{Action: "unset", Key: "second", Fields: map[string]string{fieldLocation: ""}})
	m, warning := readLocations(file)
	if warning != "" || m.values["second"][fieldLocation] != "" || m.values["second"][fieldName] != "Keep name" {
		t.Fatalf("remaining field mismatch: %s", labelFile(t, file))
	}
}

func TestLabelMapRefusalsAndSymlink(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "config", "map.yaml")
	opts := Options{Home: home, LocationFile: file}
	edit := LabelEdit{Action: "set", Key: "new", Fields: map[string]string{fieldLocation: "Lab"}}
	if _, err := ManageLabels(t.Context(), opts, nil, edit); err != nil || labelFile(t, file) != "locations:\n  new: Lab\n" {
		t.Fatalf("create map: %v", err)
	}
	for _, malformed := range []string{
		"locations: {x: ''}\n", "locations: {x: {}}\n", "locations: {x: {unknown: private-marker}}\n",
		"locations: {x: A, x: B}\n", "locations: {}\nother: private-marker\n",
	} {
		modelFile(t, file, malformed)
		_, warning := readLocations(file)
		_, err := ManageLabels(t.Context(), opts, nil, edit)
		if warning == "" || strings.Contains(warning, "private-marker") || err == nil || err.Error() != warning || labelFile(t, file) != malformed {
			t.Fatalf("malformed map was not refused with the report warning: %v", err)
		}
	}
	modelFile(t, file, "locations: {}\n")
	link := filepath.Join(home, "linked.yaml")
	if err := os.Symlink("config/map.yaml", link); err != nil {
		t.Fatal(err)
	}
	opts.LocationFile = link
	if err := os.Chmod(file, 0400); err != nil {
		t.Fatal(err)
	}
	if _, err := ManageLabels(t.Context(), opts, nil, edit); err == nil || !strings.Contains(err.Error(), file) || labelFile(t, file) != "locations: {}\n" {
		t.Fatalf("read-only target: %v", err)
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ManageLabels(t.Context(), opts, nil, edit); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 || !strings.Contains(labelFile(t, file), "new: Lab") {
		t.Fatalf("target replacement: %v, %v", info, err)
	}
	if target, err := os.Readlink(link); err != nil || target != "config/map.yaml" {
		t.Fatalf("link changed: %s, %v", target, err)
	}
}

func TestLabelAdoptUsesLastObservation(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, "map.yaml")}
	const original = `locations:
  "https://old.example": Old lab
  "https://new.example": New lab
  provider:
    provider_name: Keep
  taken: Existing
`
	modelFile(t, opts.LocationFile, original)
	last := func(provider, endpoint string) record {
		return record{Observation: Observation{Provider: provider, ObservedAt: time.Now()}, Endpoint: endpoint}
	}
	if err := saveState(modelStateFile(home), state{
		Version: 1, Last: map[string]string{"pi": "old", "qwen": "model", "jcode": "model"},
		Records: map[string]map[string]record{
			"pi":    {"old": last("provider", "https://old.example")},
			"qwen":  {"model": last("taken", "https://old.example")},
			"jcode": {"model": last("another", "https://unknown.example")},
		},
	}); err != nil {
		t.Fatal(err)
	}
	agents := []Agent{{Agent: "pi", ConfiguredModel: "new", Endpoint: "https://new.example"}, {Agent: "opencode"}}
	dry, err := ManageLabels(t.Context(), opts, agents, LabelEdit{Action: "adopt", DryRun: true})
	if err != nil || labelFile(t, opts.LocationFile) != original {
		t.Fatalf("adopt dry-run: %v", err)
	}
	got, err := ManageLabels(t.Context(), opts, agents, LabelEdit{Action: "adopt"})
	want := []LabelChange{{"jcode", "", "no server label"}, {"opencode", "", "no observation"}, {"pi", "provider", "adopted"}, {"qwen", "", "provider already labeled"}}
	if err != nil || !slices.Equal(got.Changes, want) || !slices.Equal(dry.Changes, want) {
		t.Fatalf("adopt changes: %+v, %v", got.Changes, err)
	}
	m, warning := readLocations(opts.LocationFile)
	if warning != "" || m.values["provider"][fieldLocation] != "Old lab" || m.values["provider"][fieldProviderName] != "Keep" {
		t.Fatal(labelFile(t, opts.LocationFile))
	}
}

func labelFile(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestLabelsSetCreatesDanglingSymlinkTarget(t *testing.T) {
	for _, chain := range []bool{false, true} {
		name := "relative link"
		if chain {
			name = "relative chain"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, "map.yaml")
			target := filepath.Join(home, "maps", "labels.yaml")
			linkValue := "maps/labels.yaml"
			if chain {
				linkValue = "next.yaml"
				if err := os.Symlink("maps/labels.yaml", filepath.Join(home, linkValue)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(linkValue, file); err != nil {
				t.Fatal(err)
			}
			opts := Options{Home: home, LocationFile: file}
			agents := []Agent{{Agent: "pi", Endpoint: "https://example.invalid"}}
			edit := LabelEdit{Action: "set", Key: agents[0].Endpoint, Fields: map[string]string{fieldLocation: "Lab"}, DryRun: true}
			preview, err := ManageLabels(t.Context(), opts, agents, edit)
			if err != nil || !slices.Equal(preview.Changes, []LabelChange{{"pi", edit.Key, "started"}}) {
				t.Fatalf("dry-run changes: %+v, %v", preview.Changes, err)
			}
			if _, err := os.Stat(filepath.Dir(target)); !os.IsNotExist(err) {
				t.Fatalf("dry run created target directory or failed to inspect it: %v", err)
			}

			edit.DryRun = false
			result, err := ManageLabels(t.Context(), opts, agents, edit)
			if err != nil || !slices.Equal(result.Changes, preview.Changes) {
				t.Fatalf("write did not match dry run: %+v, %v", result.Changes, err)
			}
			if got := labelFile(t, target); got != "locations:\n  https://example.invalid: Lab\n" {
				t.Fatalf("target contents: %s", got)
			}
			if got, err := os.Readlink(file); err != nil || got != linkValue {
				t.Fatalf("link changed: %q, %v", got, err)
			}
			if chain {
				if got, err := os.Readlink(filepath.Join(home, linkValue)); err != nil || got != "maps/labels.yaml" {
					t.Fatalf("second link changed: %q, %v", got, err)
				}
			}
			if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("target permissions: %v, %v", info, err)
			}
		})
	}
}

func TestLabelMapRefusesUnwritableDanglingTarget(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "map.yaml")
	parent := filepath.Join(home, "readonly")
	if err := os.Mkdir(parent, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	if err := os.Symlink("readonly/labels.yaml", file); err != nil {
		t.Fatal(err)
	}
	_, err := ManageLabels(t.Context(), Options{Home: home, LocationFile: file}, nil, LabelEdit{
		Action: "set", Key: "route", Fields: map[string]string{fieldLocation: "Lab"},
	})
	if err == nil || !strings.Contains(err.Error(), "unwritable parent") || !strings.Contains(err.Error(), "readonly/labels.yaml") {
		t.Fatalf("expected a refusal naming the target: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("refused write created a target: %v", err)
	}
}

func TestLabelMapSaveRefusesRetargetedLink(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "map.yaml")
	modelFile(t, filepath.Join(home, "before.yaml"), "locations: {}\n")
	if err := os.Symlink("before.yaml", file); err != nil {
		t.Fatal(err)
	}
	target, err := labelTarget(file)
	if err != nil {
		t.Fatal(err)
	}
	m, warning := readLocations(file)
	if warning != "" || m == nil {
		t.Fatal(warning)
	}
	m.edit("route", map[string]string{fieldLocation: "Lab"}, false)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("after.yaml", file); err != nil {
		t.Fatal(err)
	}
	if err := m.save(file, target); err == nil || !strings.Contains(err.Error(), "target changed") {
		t.Fatalf("retargeted link was not refused: %v", err)
	}
	if got := labelFile(t, target); got != "locations: {}\n" {
		t.Fatalf("original target changed: %s", got)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("refused write created the new target: %v", err)
	}
}

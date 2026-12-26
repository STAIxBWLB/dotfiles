package aimodels

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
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
		"locations: {x: A, x: B}\n", "locations: {}\nother: private-marker\n", "- locations\n",
		"locations: {x: {location: null}}\n",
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
			if err := os.Mkdir(filepath.Dir(target), 0700); err != nil {
				t.Fatal(err)
			}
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
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("dry run created the target or failed to inspect it: %v", err)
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
	if !m.prepareEdit() {
		t.Fatal("missing editable locations")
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

func TestLabelsListAndChangeWinningKey(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, "labels.yaml")}
	const original = "locations:\n  route: 'Rack' # keep this\n  https://server.invalid: Server\n  unused: Spare\n"
	modelFile(t, opts.LocationFile, original)
	agents := []Agent{
		{Agent: "pi", Endpoint: "https://server.invalid", Observation: Observation{Provider: "route"}},
		{Agent: "jcode", Endpoint: "https://other.invalid"},
	}
	run := func(action, key string, fields map[string]string) Labels {
		t.Helper()
		got, err := ManageLabels(t.Context(), opts, agents, LabelEdit{Action: action, Key: key, Fields: fields})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	result := run("list", "", nil)
	if result.Schema != "dot.ai.models.labels/v1" || result.Unlabelled != 1 || len(result.Rows) != 3 ||
		!slices.Equal(result.Rows[1].Agents, []string{"pi"}) || !result.Rows[0].Unused || !result.Rows[2].Unused {
		t.Fatalf("list: %+v", result)
	}
	run("unset", "absent", nil)
	run("unset", "route", map[string]string{fieldName: ""})
	run("set", "route", map[string]string{fieldLocation: "Rack"})
	if got := labelFile(t, opts.LocationFile); got != original {
		t.Fatalf("no-op edit changed the map: %s", got)
	}
	run("set", "route", map[string]string{fieldName: "Display name"})
	if got := labelFile(t, opts.LocationFile); !strings.Contains(got, "location: 'Rack' # keep this") ||
		!strings.Contains(got, "name: Display name") {
		t.Fatalf("scalar conversion lost fields, quotes or comments: %s", got)
	}
	result = run("unset", "route", nil)
	want := []LabelChange{{"pi", "route", "stopped"}, {"pi", "https://server.invalid", "started"}}
	if !slices.Equal(result.Changes, want) {
		t.Fatalf("fallback receipt: %+v", result.Changes)
	}
}

func TestLabelsRejectInvalidOperations(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	opts := Options{Home: home, LocationFile: file}
	modelFile(t, modelStateFile(home), "invalid")
	for _, tc := range []struct {
		edit LabelEdit
		want string
	}{
		{LabelEdit{Action: "set", Key: " "}, "nonempty"},
		{LabelEdit{Action: "set", Key: "route", Fields: map[string]string{"unknown": "Lab"}}, "invalid label fields"},
		{LabelEdit{Action: "set", Key: "route", Fields: map[string]string{fieldLocation: ""}}, "nonempty value"},
		{LabelEdit{Action: "set", Key: "route"}, "at least one"},
		{LabelEdit{Action: "adopt"}, "unsupported model state"},
		{LabelEdit{Action: "unknown"}, "unknown label operation"},
	} {
		_, err := ManageLabels(t.Context(), opts, nil, tc.edit)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.edit, err, tc.want)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("invalid operation created a map: %v", err)
	}
}

// Another writer sets the label while this edit waits for the lock, so only a
// check after the locked reread can see it.
func TestLabelsKeepLocationWrittenWhileWaiting(t *testing.T) {
	for name, tc := range map[string]struct {
		keep    bool
		written string
		want    string
	}{
		"different location is kept":     {true, "Elsewhere", "Elsewhere"},
		"same location passes":           {true, "Mine", "Mine"},
		"callers without the field edit": {false, "Elsewhere", "Mine"},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "ai-locations.yaml")
			release, err := lockModelDirectory(t.Context(), file, "label map")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := ManageLabels(t.Context(), Options{LocationFile: file}, nil, LabelEdit{Action: "set", Key: "openai", Fields: map[string]string{fieldLocation: "Mine"}, KeepLocation: tc.keep})
				done <- err
			}()
			time.Sleep(100 * time.Millisecond) // let the first read finish
			if err := os.WriteFile(file, []byte("locations:\n  openai: "+tc.written+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			release()
			err = <-done
			if refused := tc.keep && tc.written != "Mine"; refused != (err != nil) {
				t.Fatalf("unexpected result: %v", err)
			}
			if err != nil {
				for _, want := range []string{"openai", "Elsewhere", "Mine", "dot ai models labels set"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the refusal must hold %q: %v", want, err)
					}
				}
			}
			m, warning := readLocations(file)
			if warning != "" || m.values["openai"][fieldLocation] != tc.want {
				t.Fatalf("map holds %v, want %s (%s)", m.values, tc.want, warning)
			}
		})
	}
}

func TestLabelsRefuseBusyMap(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, "labels.yaml")}
	modelFile(t, opts.LocationFile, "locations: {}\n")
	release, err := lockModelDirectory(t.Context(), opts.LocationFile, "label map")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ManageLabels(ctx, opts, nil, LabelEdit{Action: "unset", Key: "route"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("busy map returned %v, want cancellation", err)
	}
}

func TestLabelPathResolutionErrors(t *testing.T) {
	home := t.TempDir()
	loop := filepath.Join(home, "loop.yaml")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if _, err := labelTarget(loop); err == nil || !strings.Contains(err.Error(), "cannot resolve") {
		t.Fatalf("loop resolved: %v", err)
	}
	if _, warning := readLocations(loop); !strings.Contains(warning, "cannot read") {
		t.Fatalf("loop was not refused: %q", warning)
	}
	dangling := filepath.Join(home, "dangling.yaml")
	if err := os.Symlink(filepath.Join(home, "missing.yaml"), dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveLabelPath(dangling, 0); !errors.Is(err, unix.ELOOP) {
		t.Fatalf("hop limit was not enforced: %v", err)
	}
	blocked := filepath.Join(home, "regular")
	modelFile(t, blocked, "")
	if _, err := labelTarget(filepath.Join(blocked, "labels.yaml")); !errors.Is(err, unix.ENOTDIR) {
		t.Fatalf("regular parent accepted: %v", err)
	}
}

func TestLabelSaveRefusesInvalidDestination(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	modelFile(t, file, "locations: {}\n")
	m, warning := readLocations(file)
	if warning != "" || m == nil {
		t.Fatal(warning)
	}
	if !m.prepareEdit() {
		t.Fatal("missing editable locations")
	}
	m.edit("route", map[string]string{fieldLocation: "Lab"}, false)
	if err := m.save(file, filepath.Join(home, "missing", "labels.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing staging directory: %v", err)
	}
	if got := labelFile(t, file); got != "locations: {}\n" {
		t.Fatalf("invalid write changed map: %s", got)
	}
}

func TestLabelSaveRechecksTargetPermissions(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "map.yaml")
	modelFile(t, file, "locations: {}\n")
	target, err := labelTarget(file)
	if err != nil {
		t.Fatal(err)
	}
	m, warning := readLocations(file)
	if warning != "" || m == nil {
		t.Fatal(warning)
	}
	if err := os.Chmod(file, 0400); err != nil {
		t.Fatal(err)
	}
	if !m.prepareEdit() {
		t.Fatal("missing editable locations")
	}
	m.edit("route", map[string]string{fieldLocation: "Lab"}, false)
	if err := m.save(file, target); err == nil || !strings.Contains(err.Error(), "not a writable regular file") {
		t.Fatalf("save missed the permission change: %v", err)
	}
	if got := labelFile(t, file); got != "locations: {}\n" {
		t.Fatalf("read-only map changed: %s", got)
	}
}

func TestLabelsReportDirectoryAndStateReadErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission fixtures require an unprivileged test user")
	}
	home := t.TempDir()
	opts := Options{Home: home, LocationFile: filepath.Join(home, "labels", "map.yaml")}
	modelFile(t, opts.LocationFile, "locations: {}\n")
	parent := filepath.Dir(opts.LocationFile)
	if err := os.Chmod(parent, 0300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	if _, err := ManageLabels(t.Context(), opts, nil, LabelEdit{Action: "unset", Key: "route"}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unreadable lock directory: %v", err)
	}
	statePath := modelStateFile(home)
	modelFile(t, statePath, `{"version":1,"last":{},"records":{}}`)
	if err := os.Chmod(statePath, 0000); err != nil {
		t.Fatal(err)
	}
	if _, err := ManageLabels(t.Context(), opts, nil, LabelEdit{Action: "adopt", DryRun: true}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unreadable state: %v", err)
	}
}

func TestLabelsSetResolvesSymlinkParentsBeforeDotDot(t *testing.T) {
	for _, tc := range []struct {
		name, dest string
	}{
		{"missing parent", "missing/../actual.yaml"},
		{"linked parent", "linkdir/../actual.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, "map.yaml")
			if err := os.Symlink(tc.dest, file); err != nil {
				t.Fatal(err)
			}
			opts := Options{Home: home, LocationFile: file}
			edit := LabelEdit{Action: "set", Key: "route", Fields: map[string]string{fieldLocation: "Lab"}}
			wrong := filepath.Join(home, "actual.yaml")
			if tc.name == "missing parent" {
				for _, dry := range []bool{false, true} {
					edit.DryRun = dry
					if _, err := ManageLabels(t.Context(), opts, nil, edit); err == nil ||
						!strings.Contains(err.Error(), "label map target directory") ||
						!strings.Contains(err.Error(), "does not exist; create it first") {
						t.Errorf("missing component was not refused with dry-run=%t: %v", dry, err)
					}
				}
				if _, err := os.Lstat(filepath.Join(home, "missing")); !os.IsNotExist(err) {
					t.Errorf("created the missing path component: %v", err)
				}
			} else {
				other := t.TempDir()
				nested := filepath.Join(other, "inner")
				if err := os.Mkdir(nested, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(nested, filepath.Join(home, "linkdir")); err != nil {
					t.Fatal(err)
				}
				if _, err := ManageLabels(t.Context(), opts, nil, edit); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(file)
				if err != nil {
					t.Errorf("link still dangles: %v", err)
				} else if want, err := os.Stat(filepath.Join(other, "actual.yaml")); err != nil || !os.SameFile(info, want) {
					t.Errorf("link did not resolve to the target in the other directory: %v", err)
				} else if got := labelFile(t, file); got != "locations:\n  route: Lab\n" {
					t.Errorf("target contents: %q", got)
				}
			}
			if _, err := os.Lstat(wrong); !os.IsNotExist(err) {
				t.Errorf("created the lexically cleaned path: %v", err)
			}
		})
	}
}

func TestLabelsSetRejectsDanglingLinksWithoutFilename(t *testing.T) {
	home := t.TempDir()
	for _, dest := range []string{"missing/", "missing/.", "missing/.."} {
		t.Run(dest, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "map.yaml")
			if err := os.Symlink(home+"/"+dest, file); err != nil {
				t.Fatal(err)
			}
			_, err := ManageLabels(t.Context(), Options{Home: home, LocationFile: file}, nil, LabelEdit{
				Action: "set", Key: "route", Fields: map[string]string{fieldLocation: "Lab"},
			})
			if err == nil || !strings.Contains(err.Error(), "target must name a file") {
				t.Fatalf("invalid destination accepted: %v", err)
			}
			if _, err := os.Stat(filepath.Join(home, "missing")); !os.IsNotExist(err) {
				t.Fatalf("invalid destination created a file: %v", err)
			}
		})
	}
}

func TestStringLocationMapKeepsLegacyScalarAndAliasValues(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	const fixture = `locations:
  primary: &room "Lab"
  reused: *room
  number: 0x10
  enabled: true
  ratio: 1.50
`
	modelFile(t, file, fixture)
	var legacy struct{ Locations map[string]string }
	if err := yaml.Unmarshal([]byte(fixture), &legacy); err != nil {
		t.Fatal(err)
	}
	m, warning := readLocations(file)
	if warning != "" || m == nil {
		t.Fatalf("legacy map was refused: %s", warning)
	}
	for key, want := range legacy.Locations {
		a := Agent{Observation: Observation{Provider: key}}
		if got, matched := a.location(m); got != want || matched != key {
			t.Errorf("%q: got (%q, %q), legacy label %q", key, got, matched, want)
		}
	}
}

func TestLabelsRefuseSharedAndMergedEdits(t *testing.T) {
	const fixture = `locations:
  anchor: &lab "Lab"
  reused: *lab
  mapping: &fields {name: Model}
  merged-fields: {<<: *fields, location: Rack}
  overridden: {<<: *fields, name: Local, location: Rack}
  <<: {merged-key: "Inherited"}
  ordinary: Local
`
	for _, tc := range []struct {
		name, action, key, field, value string
	}{
		{"anchor", "set", "anchor", fieldLocation, "Changed"},
		{"alias", "set", "reused", fieldLocation, "Changed"},
		{"remove alias", "unset", "reused", "", ""},
		{"anchored mapping", "set", "mapping", fieldLocation, "Changed"},
		{"merged key", "set", "merged-key", fieldLocation, "Changed"},
		{"remove merged key", "unset", "merged-key", "", ""},
		{"merged field", "set", "merged-fields", fieldName, "Changed"},
		{"remove merged field", "unset", "merged-fields", fieldName, ""},
		{"remove mapping with merged field", "unset", "merged-fields", "", ""},
		{"expose merged field", "unset", "overridden", fieldName, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, "labels.yaml")
			modelFile(t, file, fixture)
			fields := map[string]string{}
			if tc.field != "" {
				fields[tc.field] = tc.value
			}
			for _, dry := range []bool{false, true} {
				opts := Options{Home: home, LocationFile: file}
				_, err := ManageLabels(t.Context(), opts, nil, LabelEdit{Action: tc.action, Key: tc.key, Fields: fields, DryRun: dry})
				if err == nil || !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), "expand that entry by hand and retry") {
					t.Errorf("expected actionable refusal for %s, dry-run=%t: %v", tc.key, dry, err)
				}
				if got := labelFile(t, file); got != fixture {
					t.Fatalf("refused edit changed file: %s", got)
				}
			}
		})
	}
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	modelFile(t, file, fixture)
	opts := Options{Home: home, LocationFile: file}
	for _, edit := range []LabelEdit{
		{Action: "set", Key: "reused", Fields: map[string]string{fieldLocation: "Lab"}},
		{Action: "set", Key: "ordinary", Fields: map[string]string{fieldLocation: "Changed"}},
		{Action: "set", Key: "merged-fields", Fields: map[string]string{fieldLocation: "Studio"}},
		{Action: "set", Key: "appended", Fields: map[string]string{fieldLocation: "Lab"}},
	} {
		if _, err := ManageLabels(t.Context(), opts, nil, edit); err != nil {
			t.Fatal(err)
		}
	}
	got := labelFile(t, file)
	for _, line := range []string{`anchor: &lab "Lab"`, "reused: *lab", "mapping: &fields {name: Model}", "ordinary: Changed", "appended: Lab"} {
		if !strings.Contains(got, line) {
			t.Errorf("independent edits lost %q: %s", line, got)
		}
	}
	m, warning := readLocations(file)
	if warning != "" || m.values["merged-fields"][fieldLocation] != "Studio" || m.values["merged-fields"][fieldName] != "Model" {
		t.Fatalf("an explicit field edit changed the inherited field: %s", got)
	}
}

func TestLabelsKeepAliasedKeysAndNestedAnchors(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	const fixture = `locations:
  source: &key alternate
  *key : Lab
  model:
    location: &room Rack
    name: Old
  other: *room
`
	modelFile(t, file, fixture)
	opts := Options{Home: home, LocationFile: file}
	for _, edit := range []LabelEdit{
		{Action: "unset", Key: "model"},
		{Action: "set", Key: "model", Fields: map[string]string{fieldLocation: "Studio"}},
	} {
		if _, err := ManageLabels(t.Context(), opts, nil, edit); err == nil || !strings.Contains(err.Error(), "expand that entry") {
			t.Fatalf("edit of referenced field was not refused: %v", err)
		}
	}
	if got := labelFile(t, file); got != fixture {
		t.Fatalf("refused edits changed the file: %s", got)
	}
	for _, edit := range []LabelEdit{
		{Action: "set", Key: "alternate", Fields: map[string]string{fieldLocation: "Studio"}},
		{Action: "set", Key: "model", Fields: map[string]string{fieldName: "New"}},
	} {
		if _, err := ManageLabels(t.Context(), opts, nil, edit); err != nil {
			t.Fatal(err)
		}
	}
	m, warning := readLocations(file)
	if warning != "" || m.values["alternate"][fieldLocation] != "Studio" ||
		m.values["model"][fieldName] != "New" || m.values["other"][fieldLocation] != "Rack" {
		t.Fatalf("unshared edits changed the alias or anchor: %s", labelFile(t, file))
	}
}

func TestLabelAdoptRefusesEntireBatchOnSharedTarget(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	const fixture = `locations:
  "https://server.invalid": Lab
  protected: &data {name: Existing name}
  other: *data
`
	modelFile(t, file, fixture)
	opts := Options{Home: home, LocationFile: file}
	last := func(provider string) map[string]record {
		return map[string]record{"model": {Observation: Observation{Provider: provider, ObservedAt: time.Now()}, Endpoint: "https://server.invalid"}}
	}
	if err := saveState(modelStateFile(home), state{
		Version: 1, Last: map[string]string{"jcode": "model", "pi": "model"},
		Records: map[string]map[string]record{"jcode": last("new"), "pi": last("protected")},
	}); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{false, true} {
		result, err := ManageLabels(t.Context(), opts, nil, LabelEdit{Action: "adopt", DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "protected") || !strings.Contains(err.Error(), "expand that entry") ||
			len(result.Changes) != 0 || labelFile(t, file) != fixture {
			t.Fatalf("adopt did not refuse the whole batch, dry-run=%t: %+v, %v", dry, result, err)
		}
	}
}

func TestLabelSaveRejectsInvalidReplacement(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	const fixture = "locations: {route: Lab}\n"
	modelFile(t, file, fixture)
	m, warning := readLocations(file)
	if warning != "" || m == nil || !m.prepareEdit() {
		t.Fatal(warning)
	}
	// Simulate a broken transformation to exercise the final validation
	// independently of the edit guard.
	m.entries.Content[1] = stringNode("")
	if err := m.save(file, file); err == nil || !strings.Contains(err.Error(), "invalid location map") {
		t.Fatalf("invalid replacement was not refused: %v", err)
	}
	if got := labelFile(t, file); got != fixture {
		t.Fatalf("invalid replacement changed the file: %s", got)
	}
}

func TestWriteConfigRestoreChecksCurrentBytes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(file, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteConfigRestore(t.Context(), file, target, []byte("after"), []byte("before")); err == nil {
		t.Fatal("restored over a later edit")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "other" {
		t.Fatal("config changed", err)
	}
}

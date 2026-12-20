package aimodels

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

// legacyReadLocations is the readLocations implementation at 4320c5a0.
func legacyReadLocations(file string) (map[string]string, string) {
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil, ""
	}
	if err != nil {
		return nil, fmt.Sprintf("cannot read %s. Check read permissions to show locations", file)
	}
	var doc struct {
		Locations map[string]string `yaml:"locations"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if decoder.Decode(&doc) != nil || doc.Locations == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Sprintf("invalid location map %s. Set locations to a mapping of provider IDs, model IDs or servers to labels", file)
	}
	return doc.Locations, ""
}

func TestLocationReaderParityWithMain(t *testing.T) {
	for _, tc := range []struct {
		name, body  string
		rejectEmpty bool
	}{
		{name: "alias value", body: "locations: {p: &lab Lab, q: *lab}"},
		{name: "alias key", body: "locations:\n  p: &key q\n  *key : Lab\n"},
		{name: "inline merge", body: "locations: {<<: {p: Lab}, q: Rack}"},
		{name: "aliased merge", body: "locations: {<<: [&defaults {p: Lab, q: Old}, *defaults], q: New}"},
		{name: "top level merge", body: "<<: {locations: {p: Lab}}"},
		{name: "scalars", body: "locations: {i: 0x10, f: 1.50, b: true, n: null, z: ~, n2: }"},
		{name: "flow style", body: "locations: {'provider': \"Lab\", \"vendor/model\": Rack}"},
		{name: "duplicate keys", body: "locations: {p: Lab, p: Rack}"},
		{name: "multiple documents", body: "locations: {p: Lab}\n---\nlocations: {}"},
		{name: "extra top level key", body: "locations: {p: Lab}\nother: true"},
		{name: "empty locations", body: "locations: {}"},
		{name: "null locations", body: "locations: null"},
		{name: "empty key", body: "locations: {'': Lab, p: Rack}"},
		{name: "empty string value", body: "locations: {p: ''}", rejectEmpty: true},
		{name: "empty mapping value", body: "locations: {p: {}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "locations.yaml")
			modelFile(t, file, tc.body)
			want, legacyWarning := legacyReadLocations(file)
			m, warning := readLocations(file)
			if tc.rejectEmpty {
				if legacyWarning != "" || m != nil || warning == "" {
					t.Fatalf("expected the deliberate rejection of an empty string, legacy=%v %q, current=%v %q", want, legacyWarning, m, warning)
				}
				return
			}
			if (warning != "") != (legacyWarning != "") {
				t.Fatalf("warning differs from main: current %q, main %q", warning, legacyWarning)
			}
			var got map[string]string
			if m != nil {
				got = make(map[string]string, len(m.values))
				for key, fields := range m.values {
					got[key] = fields[fieldLocation]
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("decoded labels differ: current %v, main %v", got, want)
			}
		})
	}
}

func TestLabelsListUsesDecodedAliasAndMergeKeys(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	modelFile(t, file, "locations:\n  source: &key alternate\n  *key : Lab\n  <<: {merged: Rack}\n")
	opts := Options{Home: home, LocationFile: file}
	agents := []Agent{
		{Agent: "pi", Observation: Observation{Provider: "alternate"}},
		{Agent: "opencode", Observation: Observation{Provider: "merged"}},
	}
	result, err := ManageLabels(t.Context(), opts, agents, LabelEdit{Action: "list"})
	if err != nil || len(result.Rows) != 3 || result.Unlabelled != 0 {
		t.Fatalf("list: %+v, %v", result, err)
	}
	rows := map[string]LabelRow{}
	for _, row := range result.Rows {
		rows[row.Key] = row
	}
	for key, agent := range map[string]string{"alternate": "pi", "merged": "opencode"} {
		row := rows[key]
		if row.Unused || row.Location == "" || !reflect.DeepEqual(row.Agents, []string{agent}) {
			t.Errorf("row for %q: %+v", key, row)
		}
	}
	if !rows["source"].Unused {
		t.Fatalf("unmatched source: %+v", rows["source"])
	}
}

func TestLabelsReadMergedTopLevelWithoutRewritingIt(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "labels.yaml")
	const fixture = "<<: {locations: {p: Lab}}\n"
	modelFile(t, file, fixture)
	opts := Options{Home: home, LocationFile: file}
	list, err := ManageLabels(t.Context(), opts, nil, LabelEdit{Action: "list"})
	if err != nil || len(list.Rows) != 1 || list.Rows[0].Location != "Lab" {
		t.Fatalf("merged locations were not listed: %+v, %v", list, err)
	}
	if _, err := ManageLabels(t.Context(), opts, nil, LabelEdit{Action: "set", Key: "p", Fields: map[string]string{fieldLocation: "Other"}}); err == nil {
		t.Fatal("a merged locations mapping was edited without an explicit node")
	}
	if got := labelFile(t, file); got != fixture {
		t.Fatalf("edit changed the merged YAML: %s", got)
	}
}

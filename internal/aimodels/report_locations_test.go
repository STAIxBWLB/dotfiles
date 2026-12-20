package aimodels

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestModels645Locations(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home}
	target := Target{Agent: "qwen", BaseURL: "https://llm.example:8443/v1", Model: "coding"}
	cached := record{
		Observation: Observation{Provider: "route", ResolvedModel: "served", ObservedAt: time.Now()},
		Endpoint:    "https://old.example",
	}
	if err := saveState(filepath.Join(home, ".local/share/dotfiles/ai/models.json"), state{
		Version: 1, Last: map[string]string{"qwen": "coding"},
		Records: map[string]map[string]record{"qwen": {"coding": cached}},
	}); err != nil {
		t.Fatal(err)
	}
	offline := Target{Agent: "jcode", Model: "other", BaseURL: target.BaseURL}
	for _, tc := range []struct{ name, body, observed, unprobed string }{
		{"no map", "", "", ""},
		{"empty map", "locations: {}", "unmapped", "unmapped"},
		{"server", "locations:\n  https://llm.example:8443: Lab", "Lab", "Lab"},
		{"mapping", "locations:\n  https://llm.example:8443:\n    location: Lab", "Lab", "Lab"},
		{"model", "locations:\n  https://llm.example:8443: Lab\n  served: Studio", "Studio", "Lab"},
		{"provider", "locations:\n  https://llm.example:8443: Lab\n  served: Studio\n  route: Rack", "Rack", "Lab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := opts
			opts.LocationFile = filepath.Join(t.TempDir(), "locations.yaml")
			if tc.body != "" {
				modelFile(t, opts.LocationFile, tc.body)
			}
			report := inspectFixture(t, opts, target, offline)
			if report.Warning != "" || report.Agents[0].Location != tc.observed || report.Agents[1].Location != tc.unprobed {
				t.Errorf("locations = %q and %q, want %q and %q", report.Agents[0].Location, report.Agents[1].Location, tc.observed, tc.unprobed)
			}
			raw, err := json.Marshal(report)
			var wire struct {
				Agents []struct {
					Location    *string
					LocationKey *string `json:"location_key"`
				}
			}
			if err != nil || json.Unmarshal(raw, &wire) != nil || len(wire.Agents) != 2 || wire.Agents[0].Location == nil || *wire.Agents[0].Location != tc.observed {
				t.Fatal("location missing or wrong on the wire")
			}
			wantKey := map[string]string{"server": "https://llm.example:8443", "mapping": "https://llm.example:8443", "model": "served", "provider": "route"}[tc.name]
			if wire.Agents[0].LocationKey == nil || *wire.Agents[0].LocationKey != wantKey {
				t.Errorf("location_key missing or wrong: %s", raw)
			}
		})
	}
}

package aigateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The fixtures in testdata/combo-fixtures.json were produced by running the
// pinned release's own handleComboChat through tools/combofixtures; this
// test only checks doctor's resolveComboFirst against them. It never runs
// the release and never touches the network. Regenerate the fixtures by
// hand with the note in tools/combofixtures/README.md.

type comboScenario struct {
	Connections            []map[string]any
	Name                   string              `json:"name"`
	Shape                  string              `json:"shape"`
	Combo                  map[string]any      `json:"combo"`
	AllCombos              []any               `json:"allCombos"`
	Settings               map[string]any      `json:"settings"`
	HiddenModelsByProvider map[string][]string `json:"hiddenModelsByProvider"`
	ListedModels           []string            `json:"listedModels"`
	CatalogOwners          map[string][]string `json:"catalogOwners"`
	Nodes                  []Node              `json:"nodes"`
	ScheduleTime           int64               `json:"scheduleTime"`
}

type comboFixtureDispatch struct {
	Model                string   `json:"model"`
	StepID               string   `json:"stepId"`
	Provider             string   `json:"provider"`
	ConnectionID         *string  `json:"connectionId"`
	AllowedConnectionIDs []string `json:"allowedConnectionIds"`
}

type comboFixtureResult struct {
	Connections []struct {
		ID, Provider, TestStatus string
		IsActive                 bool
	}
	Credential *struct{ ConnectionID *string }
	Listed     []map[string]any      `json:"listed"`
	Name       string                `json:"name"`
	Dispatch   *comboFixtureDispatch `json:"dispatch,omitempty"`
	Rejection  *struct {
		Status    int     `json:"status"`
		ErrorCode *string `json:"errorCode"`
	} `json:"rejection,omitempty"`
}

func TestComboFixturesMatchDoctor(t *testing.T) {
	scenarioBytes, err := os.ReadFile("testdata/combo-scenarios.json")
	if err != nil {
		t.Fatal(err)
	}
	var scenarios []comboScenario
	if err := json.Unmarshal(scenarioBytes, &scenarios); err != nil {
		t.Fatal(err)
	}
	fixtureBytes, err := os.ReadFile("testdata/combo-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Version          string               `json:"version"`
		ScenarioChecksum string               `json:"scenarioChecksum"`
		Scenarios        []comboFixtureResult `json:"scenarios"`
	}
	if err := json.Unmarshal(fixtureBytes, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Version != providerAliasRelease {
		t.Fatalf("fixture version %q, pinned release is %q: regenerate with the pinned package", fixture.Version, providerAliasRelease)
	}
	sum := sha256.Sum256(scenarioBytes)
	if want := hex.EncodeToString(sum[:]); fixture.ScenarioChecksum != want {
		t.Fatalf("fixture scenarioChecksum %q, scenario file hashes to %q: regenerate, do not hand-edit the checksum", fixture.ScenarioChecksum, want)
	}
	if len(fixture.Scenarios) != len(scenarios) {
		t.Fatalf("fixture has %d scenarios, scenario file has %d", len(fixture.Scenarios), len(scenarios))
	}
	for i, s := range scenarios {
		f := fixture.Scenarios[i]
		if f.Name != s.Name {
			t.Fatalf("fixture scenario %d is %q, scenario file has %q", i, f.Name, s.Name)
		}
		if f.Dispatch == nil && f.Rejection == nil {
			t.Fatalf("scenario %q: fixture has no result", s.Name)
		}
		var all []Combo
		var combo Combo
		for _, row := range f.Listed {
			c := comboFrom(row)
			all = append(all, c)
			if c.Name == s.Combo["name"] {
				combo = c
			}
		}
		if combo.raw == nil || len(all) != 1+len(s.AllCombos) {
			t.Fatalf("%s: incomplete listed combos", s.Name)
		}
		hidden := map[string]int{}
		for k, v := range s.HiddenModelsByProvider {
			hidden[k] = len(v)
		}
		listed := map[string]bool{}
		for _, m := range s.ListedModels {
			listed[m] = true
		}
		env := comboEnv{
			hidden:     hidden,
			listed:     func(model string) bool { return listed[model] },
			release:    providerAliasRelease,
			nodes:      s.Nodes,
			stripKnown: true,
			catalogProviders: func(model string) []string {
				return s.CatalogOwners[model]
			},
		}
		var inventory []connection
		for _, c := range f.Connections {
			inventory = append(inventory, connection{ID: c.ID, Provider: c.Provider, Active: c.IsActive, Test: c.TestStatus})
		}
		env.conns = inventory
		got := resolveComboFirst(combo, all, env)
		if s.Connections != nil && ((f.Credential == nil) == (f.Rejection == nil) || len(inventory) == 0 || (f.Dispatch == nil) != (f.Credential == nil)) {
			t.Fatalf("%s: missing credential probe", s.Name)
		}
		switch s.Shape {
		case "judged":
			if got.outcome != comboResolved {
				t.Errorf("%s: doctor undetermined (%s), fixture dispatches %s", s.Name, got.reason, describeFixture(f))
				continue
			}
			if s.Name == "credential-banned" {
				detail, fail := judgeFirst(got, inventory, nil, "retry")
				if s.Connections == nil || f.Rejection == nil || f.Rejection.Status != 503 || f.Rejection.ErrorCode == nil || *f.Rejection.ErrorCode != "ALL_TARGETS_SKIPPED" || !fail || !strings.Contains(detail, "connection a has stored status banned") {
					t.Errorf("%s: expected pre-dispatch rejection and failing pin, got %s", s.Name, detail)
				}
				continue
			}
			if f.Dispatch == nil {
				t.Errorf("%s: doctor resolves %s, fixture records a rejection", s.Name, got.step.model)
				continue
			}
			// The release dispatches with the provider as written; doctor's
			// resolved provider (alias or node id) is a separate judgment
			// used for the connection inventory, not the dispatch.
			if got.step.model != f.Dispatch.Model || got.step.id != f.Dispatch.StepID || got.step.provider != f.Dispatch.Provider {
				t.Errorf("%s: doctor %s (step %s, provider %s), fixture %s (step %s, provider %s)",
					s.Name, got.step.model, got.step.id, got.step.provider, f.Dispatch.Model, f.Dispatch.StepID, f.Dispatch.Provider)
			}
			if s.Name == "nested-pin" && (!slices.Equal(got.step.pins, f.Dispatch.AllowedConnectionIDs) || !slices.Equal(got.step.pins, []string{"a"})) {
				t.Errorf("nested pin: doctor %v, release %v", got.step.pins, f.Dispatch.AllowedConnectionIDs)
			}
			if f.Credential != nil {
				detail, fail := judgeFirst(got, inventory, nil, "retry")
				selected := f.Credential.ConnectionID
				exception := s.Name == "credential-inactive" || s.Name == "credential-error"
				missing := s.Name == "credential-missing" || s.Name == "credential-missing-list"
				if (selected == nil) != missing {
					t.Errorf("%s: unexpected credential presence", s.Name)
				}
				if selected == nil {
					if !fail || exception {
						t.Errorf("%s: no credential, got %s", s.Name, detail)
					}
				} else if fail != exception || len(f.Dispatch.AllowedConnectionIDs) > 0 && !slices.Contains(f.Dispatch.AllowedConnectionIDs, *selected) {
					t.Errorf("%s: selected %s, got %s", s.Name, *selected, detail)
				}
			}
		case "rejected":
			if got.outcome != comboRejected || f.Rejection == nil || f.Rejection.Status < 400 {
				t.Errorf("%s: want rejection, got %+v and %s", s.Name, got, describeFixture(f))
			}
		case "undetermined":
			if got.outcome != comboUndetermined {
				t.Errorf("%s: doctor resolves %s, fixture records %s; shape is undetermined in doctor", s.Name, got.step.model, describeFixture(f))
			}
		default:
			t.Errorf("%s: unknown shape %q", s.Name, s.Shape)
		}
	}
}

func describeFixture(f comboFixtureResult) string {
	if f.Dispatch != nil {
		return "dispatch " + f.Dispatch.Model
	}
	if f.Rejection != nil {
		return "rejection status " + strconv.Itoa(f.Rejection.Status)
	}
	return "no result"
}

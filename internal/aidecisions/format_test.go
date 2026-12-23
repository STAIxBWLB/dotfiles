package aidecisions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func example(id, prev string) Decision {
	return Decision{Schema: schema, ID: id, Scope: "team", Supersedes: prev, DecidedAt: "2026-01-01T00:00:00Z", Reason: "local trial", Choices: []Choice{{Task: "coding", Primary: Selection{Profile: "a", Routes: []Route{{"lab", "a-1"}}}, Exceptions: []Exception{{"a", "no-evidence", "no run"}}}}}
}

func TestStrictInput(t *testing.T) {
	data, _ := json.Marshal(example("one", ""))
	for _, raw := range []string{"{", string([]byte{255}), strings.Replace(string(data), "{", `{"id":"one",`, 1), strings.Replace(string(data), "{", `{"checksum":null,`, 1), strings.Replace(string(data), `"task"`, `"task":"coding","task"`, 1), strings.Replace(string(data), `"team"`, "1", 1)} {
		var d Decision
		if decode([]byte(raw), &d) == nil {
			t.Error("accepted invalid input")
		}
	}
}

func TestFields(t *testing.T) {
	bad := "sk-" + strings.Repeat("a", 18)
	for name, change := range map[string]func(*Decision){
		"schema":              func(d *Decision) { d.Schema = "v2" },
		"id":                  func(d *Decision) { d.ID = "A" },
		"scope":               func(d *Decision) { d.Scope = "" },
		"time":                func(d *Decision) { d.DecidedAt = "2026-01-01T01:00:00+01:00" },
		"secret":              func(d *Decision) { d.Scope = bad },
		"reason":              func(d *Decision) { d.Reason = "" },
		"query":               func(d *Decision) { d.Reason = "https://example.invalid/path?q=1" },
		"empty":               func(d *Decision) { d.Choices = nil },
		"task":                func(d *Decision) { d.Choices[0].Task = "none" },
		"duplicate":           func(d *Decision) { d.Choices = append(d.Choices, d.Choices[0]) },
		"profile":             func(d *Decision) { d.Choices[0].Primary.Profile = "" },
		"fallback":            func(d *Decision) { d.Choices[0].Fallbacks = []Selection{{Profile: "a"}} },
		"rejected":            func(d *Decision) { d.Choices[0].Rejected = []Rejection{{"a", "duplicate"}} },
		"exception":           func(d *Decision) { d.Choices[0].Exceptions[0].Profile = "b" },
		"code":                func(d *Decision) { d.Choices[0].Exceptions[0].Code = "unknown" },
		"duplicate exception": func(d *Decision) { c := &d.Choices[0]; c.Exceptions = append(c.Exceptions, c.Exceptions[0]) },
		"variant":             func(d *Decision) { d.Choices[0].Primary.Variant = &aiprofiles.Variant{Devices: []string{bad}} },
		"model":               func(d *Decision) { d.Choices[0].Primary.Model = bad },
		"checksum":            func(d *Decision) { d.Choices[0].Primary.ProfileChecksum = "wrong" },
		"route":               func(d *Decision) { d.Choices[0].Primary.Routes = []Route{{"x", "y"}, {"x", "y"}} },
		"missing model":       func(d *Decision) { d.Choices[0].Primary.Routes = []Route{{Gateway: "x"}} },
		"run":                 func(d *Decision) { d.Choices[0].Primary.Evidence = []Evidence{{Run: "r"}, {Run: "r"}} },
		"run checksum":        func(d *Decision) { d.Choices[0].Primary.Evidence = []Evidence{{"r", "bad"}} },
	} {
		d := example("one", "")
		change(&d)
		if err := d.validate(); err == nil || strings.Contains(err.Error(), bad) {
			t.Errorf("%s not safely refused", name)
		}
	}
}

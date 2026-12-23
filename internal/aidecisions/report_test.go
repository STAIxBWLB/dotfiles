package aidecisions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func TestHistorical(t *testing.T) {
	s := Store{t.TempDir()}
	d := example("old", "earlier")
	d.Choices[0].Primary.Routes = nil
	d.Choices[0].Primary.Evidence = []Evidence{{Run: "lost"}}
	d.Choices[0].Rejected = []Rejection{{"b", "reason"}}
	d.Choices[0].Exceptions = nil
	if r, err := s.List(); err != nil || len(r.Decisions) != 0 {
		t.Fatal(r, err)
	}
	for _, id := range []string{"", "unknown"} {
		if _, err := s.Show(id); err == nil {
			t.Fatal("expected refusal")
		}
	}
	if _, err := s.Select(input(t, d), true, true); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(s.Home); err != nil || len(files) > 0 {
		t.Fatal("unexpected writes", files, err)
	}
	r := selectOK(t, s, d, true)
	if len(r.References) != 4 {
		t.Fatal(r)
	}
	for _, ref := range r.References {
		if ref.Status != "missing" {
			t.Fatal(ref)
		}
	}
	if replay, err := s.Select(input(t, d), true, false); err != nil || replay.Outcome != "already recorded" {
		t.Fatal(replay, err)
	}
	d.Choices[0].Primary.Model = "changed"
	refused(t, s, d, true, "new ID")
	selectOK(t, s, example("earlier", ""), true)
	list, err := s.List()
	if err != nil || list.AvailabilitySource != "not-checked" || list.Decisions[1].Current || list.Decisions[1].References[0].Status != "available" {
		t.Fatal(list, err)
	}
}

func TestReferenceStatuses(t *testing.T) {
	s := seeded(t)
	d := example("old", "")
	c := &d.Choices[0]
	sum := aieval.FileDigest(nil)
	c.Primary.Evidence = []Evidence{{Run: "one"}, {Run: "two", Checksum: sum}, {Run: "three", Checksum: sum}, {Run: "four"}}
	c.Fallbacks = []Selection{{Profile: "b", ProfileChecksum: sum}}
	c.Rejected = []Rejection{{"c", "reason"}}
	l := s.lookup()
	l.runs = map[string]string{"one": sum, "two": sum, "three": "other"}
	refs := l.references(d, chain{}, false)
	for i, want := range []string{"unverified", "unverified", "available", "changed", "missing", "changed", "current"} {
		if refs[i].Status != want {
			t.Fatal(refs)
		}
	}
	selectOK(t, s, d, true)
	dir := filepath.Dir(storePath(s))
	if err := os.Chmod(filepath.Join(dir, "model-profiles.json"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "eval"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "old"} {
		report, err := s.report(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range report.Decisions[0].References {
			if ref.Status != "unreadable" {
				t.Fatal(ref)
			}
		}
	}
	refused(t, s, example("next", ""), false, "catalog")
}

func TestReferenceRefusals(t *testing.T) {
	s := seeded(t)
	for why, change := range map[string]func(*Choice){
		"current":          func(c *Choice) { c.Primary.Profile = "absent"; c.Exceptions[0].Profile = "absent" },
		"rejected":         func(c *Choice) { c.Rejected = []Rejection{{"missing", "why"}} },
		"route listed":     func(c *Choice) { c.Primary.Routes[0].Gateway = "none" },
		"at least one":     func(c *Choice) { c.Primary.Routes = nil },
		"no-evidence":      func(c *Choice) { c.Exceptions = nil },
		"unnecessary":      func(c *Choice) { c.Exceptions = append(c.Exceptions, Exception{"a", "restricted-route", "why"}) },
		"model":            func(c *Choice) { c.Primary.Model = "different" },
		"variant":          func(c *Choice) { c.Primary.Variant = &aiprofiles.Variant{Revision: "other"} },
		"profile_checksum": func(c *Choice) { c.Primary.ProfileChecksum = aieval.FileDigest(nil) },
	} {
		d := example("new", "")
		change(&d.Choices[0])
		refused(t, s, d, false, why)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(storePath(s)), "eval"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	d := example("new", "")
	d.Choices[0].Primary.Evidence = []Evidence{{Run: "run"}}
	refused(t, s, d, false, "accepted evaluations")
	selectOK(t, s, example("offline", ""), false)
}

func TestFileRefusals(t *testing.T) {
	s := Store{t.TempDir()}
	if _, err := s.Select("", false, true); err == nil {
		t.Fatal("missing input")
	}
	if _, err := s.Select(input(t, strings.Repeat("a", 1<<20)), false, true); err == nil || !strings.Contains(err.Error(), "1 MiB") {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(s.Home, ".local")); err != nil {
		t.Fatal(err)
	}
	refused(t, s, example("old", ""), true, "symlink")
}

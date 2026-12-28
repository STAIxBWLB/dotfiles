package aidecisions

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func input(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "input.json")
	if err = os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func seeded(t *testing.T) Store {
	t.Helper()
	s := Store{t.TempDir()}
	ps := []aiprofiles.Profile{
		{ID: "a", Model: "same", Variant: &aiprofiles.Variant{Devices: []string{"gpu0"}}, Routes: []aiprofiles.Route{{Gateway: "lab", Model: "a-1"}}},
		{ID: "b", Model: "same", Variant: &aiprofiles.Variant{Devices: []string{"gpu1"}}, Routes: []aiprofiles.Route{{Gateway: "other", Model: "b-1", Restricted: true}}},
		{ID: "c", Model: "other"},
	}
	if _, err := aiprofiles.NewCatalog(s.Home).Import(input(t, aiprofiles.Document{Schema: aiprofiles.Schema, Profiles: ps}), false); err != nil {
		t.Fatal(err)
	}
	return s
}

func storePath(s Store) string {
	return filepath.Join(s.Home, ".local/share/dotfiles/ai/decisions.json")
}

func selectOK(t *testing.T, s Store, d Decision, hist bool) SelectReport {
	t.Helper()
	r, err := s.Select(input(t, d), hist, false)
	if err != nil || r.Outcome != "stored" {
		t.Fatalf("select: %+v %v", r, err)
	}
	return r
}

func refused(t *testing.T, s Store, d Decision, hist bool, why string) {
	t.Helper()
	for _, dry := range []bool{true, false} {
		r, err := s.Select(input(t, d), hist, dry)
		if err == nil || r.Outcome != "refused" || !strings.Contains(r.Reason, why) {
			t.Fatalf("want %q, got %+v", why, r)
		}
	}
}

func TestChain(t *testing.T) {
	s := seeded(t)
	d := example("one", "")
	selectOK(t, s, d, false)
	refused(t, s, example("two", ""), false, "one")
	refused(t, s, example("two", "bad"), false, "one")
	refused(t, s, example("h", "one"), true, "historical")
	cross := example("cross", "one")
	cross.Scope = "other"
	refused(t, s, cross, false, "scope")
	selectOK(t, s, example("two", "one"), false)
	refused(t, s, example("three", "one"), false, "two")
	selectOK(t, s, example("past", "absent"), true)
	refused(t, s, example("other", "absent"), true, "successor")
	refused(t, s, example("absent", "past"), true, "cycle")
	refused(t, s, example("absent", "two"), false, "historical")
	selectOK(t, s, example("absent", ""), true)
	r, err := s.List()
	if err != nil || len(r.Decisions) != 4 {
		t.Fatal(r, err)
	}
	for _, v := range r.Decisions {
		if v.Current != (v.ID == "two") {
			t.Fatal(v)
		}
	}
}

func TestConcurrentSuccessors(t *testing.T) {
	s := seeded(t)
	selectOK(t, s, example("first", ""), false)
	result := make(chan error, 2)
	for _, id := range []string{"two", "three"} {
		file := input(t, example(id, "first"))
		go func() { _, err := s.Select(file, false, false); result <- err }()
	}
	a, b := <-result, <-result
	if (a == nil) == (b == nil) {
		t.Fatal(a, b)
	}
	if r, err := s.List(); err != nil || len(r.Decisions) != 2 {
		t.Fatal(r, err)
	}
}

func TestDryReplay(t *testing.T) {
	s := seeded(t)
	d := example("one", "")
	f := input(t, d)
	r, err := s.Select(f, false, true)
	if err != nil || r.Outcome != "stored" {
		t.Fatal(r, err)
	}
	if _, err := os.Stat(storePath(s)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	selectOK(t, s, d, false)
	refused(t, s, d, true, "new ID")
	changed := example("one", "")
	changed.Reason = "new"
	refused(t, s, changed, false, "new ID")
	selectOK(t, s, example("two", "one"), false)
	if _, err := aiprofiles.NewCatalog(s.Home).Set("a", aiprofiles.SetOptions{NewID: "aa", ClearRoutes: true}); err != nil {
		t.Fatal(err)
	}
	path := storePath(s)
	before, _ := os.ReadFile(path)
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	for _, dry := range []bool{false, true} {
		r, err = s.Select(f, false, dry)
		if err != nil || r.Outcome != "already recorded" || r.References[0].Status != "superseded" {
			t.Fatal(r, err)
		}
	}
	after, _ := os.ReadFile(path)
	now, _ := os.Stat(path)
	if !bytes.Equal(before, after) || !info.ModTime().Equal(now.ModTime()) {
		t.Fatal("replay changed file")
	}
}

func TestInvalidStore(t *testing.T) {
	for _, kind := range []string{"truncated", "mode", "link", "checksum", "metadata", "directory"} {
		t.Run(kind, func(t *testing.T) {
			s := seeded(t)
			d := example("one", "")
			selectOK(t, s, d, false)
			path := storePath(s)
			data, _ := os.ReadFile(path)
			var err error
			switch kind {
			case "mode":
				err = os.Chmod(path, 0644)
			case "link":
				if err = os.Rename(path, path+".orig"); err == nil {
					err = os.Symlink(path+".orig", path)
				}
			case "checksum":
				err = os.WriteFile(path, bytes.ReplaceAll(data, []byte("local trial"), []byte("changed")), 0600)
			case "metadata":
				err = os.WriteFile(path, bytes.ReplaceAll(data, []byte("false"), []byte("null")), 0600)
			case "truncated":
				err = os.WriteFile(path, data[:10], 0600)
			case "directory":
				if err = os.Rename(path, path+".orig"); err == nil {
					err = os.Mkdir(path, 0700)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			if _, err = s.List(); err == nil {
				t.Fatal("list")
			}
			if _, err = s.Show("one"); err == nil {
				t.Fatal("show")
			}
			refused(t, s, d, false, "")
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("rewritten")
			}
		})
	}
}

func TestEvidence(t *testing.T) {
	s := seeded(t)
	d := example("one", "")
	c := &d.Choices[0]
	c.Primary.Evidence = []Evidence{{Run: "run"}}
	c.Exceptions = nil
	refused(t, s, d, false, "missing")
	file := input(t, json.RawMessage(`{"schema":"dot.ai.eval/v1","runs":[{"id":"run","cache_state":"cold","config":{"requested_model":"same"},"cases":[{"id":"a","kind":"service","status":"missing"}]}]}`))
	if _, err := aieval.NewStore(s.Home).Import([]string{file}, false); err != nil {
		t.Fatal(err)
	}
	c.Primary.Evidence[0].Checksum = aieval.FileDigest(nil)
	refused(t, s, d, false, "changed")
	c.Primary.Evidence[0].Checksum = ""
	c.Fallbacks = []Selection{{Profile: "b", Routes: []Route{{"other", "b-1"}}}}
	c.Rejected = []Rejection{{"c", "cost"}}
	c.Exceptions = []Exception{{"b", "no-evidence", "gap"}}
	refused(t, s, d, false, "restricted-route")
	c.Exceptions = append(c.Exceptions, Exception{"b", "restricted-route", "approved"})
	r := selectOK(t, s, d, false)
	report, err := s.Show("one")
	if err != nil {
		t.Fatal(err)
	}
	got := report.Decisions[0].Decision
	pick := got.Choices[0]
	if pick.Primary.Evidence[0].Checksum == "" || pick.Primary.Model != "same" || pick.Primary.Variant.Devices[0] != "gpu0" || pick.Fallbacks[0].Variant.Devices[0] != "gpu1" || pick.Rejected[0].Profile != "c" || len(pick.Exceptions) != 2 {
		t.Fatal(got)
	}
	second := seeded(t)
	if _, err := aieval.NewStore(second.Home).Import([]string{file}, false); err != nil {
		t.Fatal(err)
	}
	if other := selectOK(t, second, *got, false); other.Checksum != r.Checksum {
		t.Fatal("checksum changed")
	}
}

// The size check of a dry run holds for the real call only when the time takes
// the same space at every moment.
func TestSelectRecordsATimeOfFixedWidth(t *testing.T) {
	t.Cleanup(func() { now = time.Now })
	whole := time.Date(2026, 1, 1, 9, 0, 0, 0, time.FixedZone("", 9*60*60))
	for want, at := range map[string]time.Time{
		"2026-01-01T00:00:00.000000000Z": whole,
		"2026-01-01T00:00:00.123456789Z": whole.Add(123456789),
	} {
		now = func() time.Time { return at }
		s := seeded(t)
		selectOK(t, s, example("one", ""), false)
		doc, _, err := load(filepath.Dir(storePath(s)))
		if err != nil {
			t.Fatal(err)
		}
		if got := doc.Records[0].RecordedAt; got != want {
			t.Errorf("recorded %s, want %s", got, want)
		}
	}
}

func TestFailedWriteKeepsPreviousRecord(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to read-only directories")
	}
	s := seeded(t)
	selectOK(t, s, example("a", ""), false)
	path := storePath(s)
	dir := filepath.Dir(path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if err = (document{Records: []record{}}).save(dir); err == nil {
		t.Fatal("write succeeded")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("failed write changed decisions")
	}
}

func TestReplayWithoutSources(t *testing.T) {
	s := seeded(t)
	d := example("one", "")
	c := &d.Choices[0]
	c.Exceptions = nil
	c.Primary.Evidence = []Evidence{{Run: "run"}}
	file := input(t, json.RawMessage(`{"schema":"dot.ai.eval/v1","runs":[{"id":"run","cache_state":"cold","config":{"requested_model":"same"},"cases":[{"id":"a","kind":"service","status":"missing"}]}]}`))
	if _, err := aieval.NewStore(s.Home).Import([]string{file}, false); err != nil {
		t.Fatal(err)
	}
	first := selectOK(t, s, d, false)
	dir := filepath.Dir(storePath(s))
	for _, name := range []string{"eval", "model-profiles.json"} {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, name+".old")); err != nil {
			t.Fatal(err)
		}
	}
	r, err := s.Select(input(t, d), false, false)
	if err != nil || r.Outcome != "already recorded" || first.Checksum != r.Checksum || len(r.References) != 2 {
		t.Fatal(r, err)
	}
	c.Primary.Evidence[0].Checksum = aieval.FileDigest(nil)
	refused(t, s, d, false, "new ID")
}

func TestDecisionRecoveryGuidance(t *testing.T) {
	for name, decisions := range map[string][]Decision{
		"duplicate decision ID":        {example("a", ""), example("a", "")},
		"old is named by both a and b": {example("a", "old"), example("b", "old")},
		"cycle":                        {example("a", "b"), example("b", "a")},
		"no records array":             nil,
		"incomplete selection":         {example("new", "")},
		"missing evidence checksum":    {example("trial", "")},
	} {
		t.Run(name, func(t *testing.T) {
			s := seeded(t)
			var doc document
			for _, d := range decisions {
				historical := d.ID != "new" && d.ID != "trial"
				if d.ID == "trial" {
					d.Choices[0].Exceptions = nil
					v := &d.Choices[0].Primary
					v.Model = "same"
					v.ProfileChecksum = aieval.FileDigest(nil)
					v.Evidence = []Evidence{{Run: "run"}}
				}
				doc.Records = append(doc.Records, record{d, &historical, d.DecidedAt, d.digest()})
			}
			if err := doc.save(filepath.Dir(storePath(s))); err != nil {
				t.Fatal(err)
			}
			_, listErr := s.List()
			_, showErr := s.Show("a")
			_, selectErr := s.Select(input(t, example("other", "")), false, false)
			for _, err := range []error{listErr, showErr, selectErr} {
				if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "Restore decisions.json from a backup") {
					t.Errorf("missing recovery advice: %v", err)
				}
			}
		})
	}
}

func TestDecisionInputGuidance(t *testing.T) {
	s := seeded(t)
	d := example("one", "")
	d.Choices[0].Primary.Profile = "BAD"
	refused(t, s, d, false, "dot ai models profiles list")
	d = example("one", "")
	d.Choices[0].Primary.ProfileChecksum = "bad"
	refused(t, s, d, false, "omit profile_checksum")
	selectOK(t, s, example("past", "future"), true)
	refused(t, s, example("future", "past"), true, "Correct supersedes")
}

package aieval

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

func fixtureFile(t *testing.T, dir, name, data string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func importFixture(t *testing.T, s Store, raw string) RunOutcome {
	t.Helper()
	path := fixtureFile(t, t.TempDir(), "runs.json", evalJSON(raw))
	report, err := s.Import([]string{path}, false)
	if err != nil || len(report.Files) != 1 || len(report.Files[0].Runs) != 1 {
		t.Fatalf("import = %+v, %v", report, err)
	}
	return report.Files[0].Runs[0]
}

func requireOutcome(t *testing.T, s Store, raw, want string) {
	t.Helper()
	if got := importFixture(t, s, raw); got.Outcome != want {
		t.Fatalf("outcome = %+v, want %s", got, want)
	}
}

func TestImportOutcomes(t *testing.T) {
	const original = `{"id":"r","cases":[{"id":"c","kind":"service","status":"pass"}]}`
	const private = `{"id":"r","cases":[{"id":"c","kind":"service","status":"pass","private":{"output":"fixture-output"}}]}`
	const changedPrivate = `{"id":"r","cases":[{"id":"c","kind":"service","status":"pass","private":{"output":"different"}}]}`
	s := NewStore(t.TempDir())
	requireOutcome(t, s, original, "stored")
	requireOutcome(t, s, original, "already imported")
	before, _, _ := s.Export([]string{"r"}, false, false)
	requireOutcome(t, s, private, "private content added")
	requireOutcome(t, s, private, "already imported")
	requireOutcome(t, s, original, "already imported")
	after, omitted, err := s.Export([]string{"r"}, false, false)
	if err != nil || omitted != 1 || !bytes.Equal(before, after) {
		t.Fatalf("public record changed on private addition: omitted=%d, %v", omitted, err)
	}
	for _, fixture := range []string{
		changedPrivate,
		`{"id":"r","cases":[{"id":"c","kind":"service","status":"fail"}]}`,
	} {
		path := fixtureFile(t, t.TempDir(), "conflict.json", evalJSON(`{"id":"not-applied"},`+fixture))
		summary, err := s.Import([]string{path}, false)
		if !errors.Is(err, ErrFilesRefused) || summary.Files[0].Runs[0].Outcome != "not applied" {
			t.Fatalf("file must refuse atomically: %+v, %v", summary, err)
		}
	}
	unchanged, _, _ := s.Export([]string{"r"}, false, false)
	if !bytes.Equal(before, unchanged) {
		t.Fatal("conflicting import changed an accepted record")
	}

	requireOutcome(t, s, `{"id":"rerun","rerun_of":"r"}`, "stored")
	unknown := importFixture(t, s, `{"id":"unknown","rerun_of":"absent"}`)
	if unknown.Outcome != "stored" || !strings.Contains(unknown.Reason, "unresolved") {
		t.Fatalf("unresolved rerun = %+v", unknown)
	}
	records, err := s.Show("", false)
	if err != nil || len(records) != 3 || !records[1].Incomplete() {
		t.Fatalf("accepted records = %+v, %v", records, err)
	}

	bad := `{"id":"r","checksum":"sha256:` + strings.Repeat("a", 64) + `"}`
	requireOutcome(t, s, bad, "quarantined")
	requireOutcome(t, s, bad, "already quarantined")
	conflict := fixtureFile(t, t.TempDir(), "quarantine-conflict.json",
		evalJSON(strings.Replace(bad, strings.Repeat("a", 64), strings.Repeat("b", 64), 1)))
	_, err = s.Import([]string{conflict}, false)
	if !errors.Is(err, ErrFilesRefused) {
		t.Fatalf("quarantine conflict = %v", err)
	}
	accepted, _, _ := s.Export([]string{"r"}, false, false)
	quarantined, err := s.Show("r", true)
	if err != nil || len(quarantined) != 1 || len(quarantined[0].Reasons) != 1 || !bytes.Equal(before, accepted) {
		t.Fatalf("quarantine changed accepted run: %+v, %v", quarantined, err)
	}
	badTotals := `{"id":"q","totals":[{"kind":"load","cases":2}],"cases":[{"id":"c","kind":"load","status":"fail"}]}`
	requireOutcome(t, s, badTotals, "quarantined")
	requireOutcome(t, s, `{"id":"q","totals":[{"kind":"load","cases":2}]}`, "stored")
	historical, err := s.Show("q", false)
	if err != nil || len(historical) != 1 || !historical[0].Aggregate(historical[0].Totals[0]) {
		t.Fatalf("aggregate = %+v, %v", historical, err)
	}
}

func TestMultipleFilesAndDryRun(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		fixtureFile(t, dir, "one.json", evalJSON(`{"id":"r"}`)),
		fixtureFile(t, dir, "two.json", evalJSON(`{"id":"partial"},{"id":"r","cache_state":"warm"}`)),
		fixtureFile(t, dir, "three.json", evalJSON(`{"id":"r"},{"id":"s","rerun_of":"r"}`)),
	}
	home := t.TempDir()
	s := NewStore(home)
	dry, err := s.Import(paths, true)
	if !errors.Is(err, ErrFilesRefused) {
		t.Fatal(err)
	}
	emptyHome(t, home)
	if _, err := s.Show("", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Export(nil, false, false); err != nil {
		t.Fatal(err)
	}
	emptyHome(t, home)
	written, err := s.Import(paths, false)
	if !errors.Is(err, ErrFilesRefused) || !reflect.DeepEqual(dry.Files, written.Files) {
		t.Fatalf("dry = %+v, apply = %+v, %v", dry, written, err)
	}
	runs, err := s.Show("", false)
	if err != nil || len(runs) != 2 || runs[0].ID != "r" || runs[1].ID != "s" {
		t.Fatalf("stored runs = %+v, %v", runs, err)
	}
	for _, check := range []struct {
		name string
		perm os.FileMode
	}{{s.dir, 0700}, {s.setPath(false), 0700}, {filepath.Join(s.setPath(false), "r.json"), 0600}} {
		info, err := os.Stat(check.name)
		if err != nil || info.Mode().Perm() != check.perm {
			t.Fatalf("%s: mode or error = %v, %v", check.name, info, err)
		}
	}
}

func emptyHome(t *testing.T, home string) {
	t.Helper()
	created, err := os.ReadDir(home)
	if err != nil || len(created) != 0 {
		t.Fatalf("fixture home was modified: %v, %v", created, err)
	}
}

func TestStoreRefusesSymlinkedAncestors(t *testing.T) {
	input := fixtureFile(t, t.TempDir(), "input.json", evalJSON(`{"id":"new"}`))
	for _, relative := range []string{".local", ".local/share", ".local/share/dotfiles", ".local/share/dotfiles/ai"} {
		t.Run(relative, func(t *testing.T) {
			home, outside := t.TempDir(), t.TempDir()
			source := NewStore(outside)
			requireOutcome(t, source, `{"id":"outside"}`, "stored")
			before, _, err := source.Export(nil, false, false)
			if err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(home, relative)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, relative), link); err != nil {
				t.Fatal(err)
			}
			store := NewStore(home)
			check := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "symlink") {
					t.Errorf("expected symlink refusal, got %v", err)
				}
			}
			_, err = store.Show("", false)
			check(err)
			data, _, err := store.Export(nil, false, true)
			check(err)
			if data != nil {
				t.Error("export returned data from outside the selected home")
			}
			for _, dryRun := range []bool{true, false} {
				_, err := store.Import([]string{input}, dryRun)
				check(err)
			}
			after, _, err := source.Export(nil, false, false)
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("outside store changed: %v", err)
			}
		})
	}
	t.Run("before store creation", func(t *testing.T) {
		home, outside := t.TempDir(), t.TempDir()
		if err := os.Symlink(outside, filepath.Join(home, ".local")); err != nil {
			t.Fatal(err)
		}
		if _, err := NewStore(home).Import([]string{input}, false); err == nil {
			t.Error("import followed a symlink to create the store")
		}
		emptyHome(t, outside)
	})
}

func TestExportsRoundTripQuarantineAndPrivacy(t *testing.T) {
	s := NewStore(t.TempDir())
	requireOutcome(t, s, `{"id":"r","cases":[{"id":"c","kind":"service","status":"pass","private":{"patch":"fixture-private"}}]}`, "stored")
	for _, private := range []bool{false, true} {
		data, omitted, err := s.Export(nil, false, private)
		if err != nil || bytes.Contains(data, []byte("fixture-private")) != private || (omitted == 0) != private {
			t.Fatalf("export private=%v: omitted=%d, %v", private, omitted, err)
		}
		other := NewStore(t.TempDir())
		path := fixtureFile(t, t.TempDir(), "export.json", string(data))
		if _, err := other.Import([]string{path}, false); err != nil {
			t.Fatal(err)
		}
		again, _, err := other.Export(nil, false, private)
		if err != nil || !bytes.Equal(data, again) {
			t.Fatalf("round trip private=%v: %s != %s (%v)", private, data, again, err)
		}
	}
	privateMismatch := `{"id":"q","private_checksum":"sha256:` + strings.Repeat("a", 64) +
		`","cases":[{"id":"c","kind":"service","status":"pass","private":{"patch":"fixture-private"}}]}`
	requireOutcome(t, s, privateMismatch, "quarantined")
	if data, _, err := s.Export(nil, true, false); data != nil || err == nil ||
		!strings.Contains(err.Error(), "for q") || !strings.Contains(err.Error(), "--include-private") {
		t.Fatalf("redacted quarantine = %q, %v", data, err)
	}
	raw, _, err := s.Export(nil, true, true)
	if err != nil {
		t.Fatal(err)
	}
	other := NewStore(t.TempDir())
	if _, err := other.Import([]string{fixtureFile(t, t.TempDir(), "quarantined.json", string(raw))}, false); err != nil {
		t.Fatal(err)
	}
	records, err := other.Show("q", true)
	if err != nil || len(records) != 1 || !reflect.DeepEqual(records[0].Reasons, []string{privateChecksumMismatch}) {
		t.Fatalf("quarantine round trip = %+v, %v", records, err)
	}
}

func TestStoreLockAndExclusiveOutput(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		t.Fatal(err)
	}
	release, err := fileutil.AcquirePIDLock(filepath.Join(s.dir, ".import.lock"), fileutil.LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	dir := t.TempDir()
	paths := []string{fixtureFile(t, dir, "one.json", evalJSON(`{"id":"r"}`)), fixtureFile(t, dir, "two.json", evalJSON(`{"id":"s"}`))}
	result, err := s.Import(paths, false)
	if err == nil || !strings.Contains(err.Error(), "Retry") || len(result.Files) != 2 ||
		result.Files[0].Outcome != "not applied" || result.Files[1].Outcome != "not applied" {
		t.Fatalf("lock refused: %+v, %v", result, err)
	}
	output := filepath.Join(dir, "export.json")
	if err := WriteExport(output, []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := WriteExport(output, []byte("replacement")); err == nil {
		t.Fatal("overwrote an existing output")
	}
	data, err := os.ReadFile(output)
	info, statErr := os.Stat(output)
	if err != nil || statErr != nil || string(data) != "original" || info.Mode().Perm() != 0600 {
		t.Fatalf("exclusive output = %s, %v, %v", data, err, statErr)
	}
}

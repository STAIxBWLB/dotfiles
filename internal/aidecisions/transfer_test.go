package aidecisions

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

// moved holds a superseded, a current and a historical decision whose
// predecessor was never recorded.
func moved(t *testing.T) Store {
	t.Helper()
	s := seeded(t)
	selectOK(t, s, example("one", ""), false)
	selectOK(t, s, example("old", "lost"), true)
	selectOK(t, s, example("two", "one"), false)
	return s
}

func exported(t *testing.T, s Store) []byte {
	t.Helper()
	data, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func exportFile(t *testing.T, data []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "decisions-export.json")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func outcomes(r ImportReport) string {
	var out []string
	for _, d := range r.Decisions {
		out = append(out, d.ID+"="+d.Outcome)
	}
	return strings.Join(out, " ")
}

func stored(t *testing.T, s Store) string {
	t.Helper()
	data, err := os.ReadFile(storePath(s))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestTransferRoundTrip(t *testing.T) {
	src, dst := moved(t), Store{t.TempDir()}
	data := exported(t, src)
	if !bytes.Equal(data, exported(t, src)) {
		t.Fatal("two exports differ")
	}
	r, err := dst.Import(exportFile(t, data), false)
	if err != nil || r.Schema != "dot.ai.decisions.import/v1" || r.DryRun || r.Outcome != "applied" || outcomes(r) != "old=stored one=stored two=stored" {
		t.Fatal(r, err)
	}
	// The new home has no profiles: that is reported, not refused.
	if refs := r.Decisions[2].References; len(refs) != 1 || refs[0] != (Reference{"profile", "a", "missing"}) {
		t.Fatal(refs)
	}
	if refs := r.Decisions[0].References; len(refs) != 2 || refs[0] != (Reference{"decision", "lost", "missing"}) {
		t.Fatal(refs)
	}
	if got := exported(t, dst); !bytes.Equal(got, data) {
		t.Fatalf("export changed on the way:\n%s\n%s", data, got)
	}
	list, err := dst.List()
	if err != nil || len(list.Decisions) != 3 || !list.Decisions[2].Current || !list.Decisions[0].Historical {
		t.Fatal(list, err)
	}
	before, err := os.Stat(storePath(dst))
	if err != nil || before.Mode().Perm() != 0600 {
		t.Fatal(before, err)
	}
	r, err = dst.Import(exportFile(t, data), false)
	if err != nil || r.Outcome != "applied" || outcomes(r) != "old=already recorded one=already recorded two=already recorded" {
		t.Fatal(r, err)
	}
	if after, err := os.Stat(storePath(dst)); err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("the store file was written again", err)
	}
}

func TestTransferNewerPart(t *testing.T) {
	src := seeded(t)
	selectOK(t, src, example("one", ""), false)
	older := exported(t, src)
	dst := Store{t.TempDir()}
	// The same decision recorded here at another time keeps its local time.
	local := strings.Replace(string(older), `"recorded_at": "2`, `"recorded_at": "1`, 1)
	if local == string(older) {
		t.Fatal("no recorded_at in the export")
	}
	if _, err := dst.Import(exportFile(t, []byte(local)), false); err != nil {
		t.Fatal(err)
	}
	selectOK(t, src, example("two", "one"), false)
	newer := exported(t, src)
	for _, dry := range []bool{true, false} {
		was := stored(t, dst)
		r, err := dst.Import(exportFile(t, newer), dry)
		if err != nil || r.DryRun != dry || outcomes(r) != "one=already recorded two=stored" {
			t.Fatal(r, err)
		}
		if dry && stored(t, dst) != was {
			t.Fatal("a dry run wrote the store")
		}
	}
	list, err := dst.List()
	if err != nil || !list.Decisions[1].Current || !strings.HasPrefix(list.Decisions[0].RecordedAt, "1") {
		t.Fatal(list, err)
	}
	// An older export has nothing new for a home that is ahead of it.
	was := stored(t, dst)
	if r, err := dst.Import(exportFile(t, older), false); err != nil || outcomes(r) != "one=already recorded" || stored(t, dst) != was {
		t.Fatal(r, err)
	}
}

func TestTransferEmpty(t *testing.T) {
	src, dst := Store{t.TempDir()}, Store{t.TempDir()}
	data := exported(t, src)
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil || doc["schema"] != "dot.ai.decisions.export/v1" {
		t.Fatal(string(data), err)
	}
	if list, ok := doc["records"].([]any); !ok || len(list) != 0 {
		t.Fatal("want an empty list, got", string(data))
	}
	for _, file := range [][]byte{data, exported(t, moved(t))} {
		if r, err := dst.Import(exportFile(t, file), true); err != nil || r.Outcome != "applied" {
			t.Fatal(r, err)
		}
	}
	if r, err := dst.Import(exportFile(t, data), false); err != nil || r.Outcome != "applied" || r.Decisions == nil {
		t.Fatal(r, err)
	}
	for _, s := range []Store{src, dst} {
		if files, err := os.ReadDir(s.Home); err != nil || len(files) > 0 {
			t.Fatal("unexpected writes", files, err)
		}
	}
}

// edited changes the exported records, or the whole document when edit
// returns a replacement.
func edited(t *testing.T, data []byte, edit func(doc map[string]any, recs []map[string]any)) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var recs []map[string]any
	for _, r := range doc["records"].([]any) {
		recs = append(recs, r.(map[string]any))
	}
	edit(doc, recs)
	return input(t, doc)
}

func TestTransferRefusals(t *testing.T) {
	src := moved(t) // Records in ID order: old, one, two.
	data := exported(t, src)
	other := func(id, prev, reason string) []byte {
		s := seeded(t)
		if prev != "" {
			selectOK(t, s, example(prev, ""), false)
		}
		d := example(id, prev)
		d.Reason = reason
		selectOK(t, s, d, false)
		return exported(t, s)
	}
	historical := func(d Decision) []byte {
		s := seeded(t)
		selectOK(t, s, d, true)
		return exported(t, s)
	}
	type refusal struct {
		file string
		why  []string
		here bool // Only a home that already has decisions refuses it.
	}
	drop := func(i int) func(map[string]any, []map[string]any) {
		return func(doc map[string]any, recs []map[string]any) {
			var kept []any
			for k, r := range recs {
				if k != i {
					kept = append(kept, r)
				}
			}
			doc["records"] = kept
		}
	}
	for name, c := range map[string]refusal{
		"checksum": {file: edited(t, data, func(_ map[string]any, r []map[string]any) {
			r[2]["checksum"] = "sha256:" + strings.Repeat("0", 64)
		}), why: []string{"two", "checksum", "xport"}},
		"edited reason": {file: edited(t, data, func(_ map[string]any, r []map[string]any) {
			r[2]["decision"].(map[string]any)["reason"] = "edited"
		}), why: []string{"two", "checksum", "xport"}},
		"recorded_at":         {file: edited(t, data, func(_ map[string]any, r []map[string]any) { r[0]["recorded_at"] = "today" }), why: []string{"old", "recorded_at", "xport"}},
		"no historical flag":  {file: edited(t, data, func(_ map[string]any, r []map[string]any) { delete(r[0], "historical") }), why: []string{"old", "historical", "xport"}},
		"missing predecessor": {file: edited(t, data, drop(1)), why: []string{"missing decision", "whole store", "xport"}},
		"duplicate":           {file: edited(t, data, func(doc map[string]any, r []map[string]any) { doc["records"] = []any{r[1], r[1]} }), why: []string{"duplicate", "xport"}},
		"schema":              {file: edited(t, data, func(doc map[string]any, _ []map[string]any) { doc["schema"] = "dot.ai.decision/v1" }), why: []string{"dot.ai.decisions.export/v1"}},
		"unknown field":       {file: edited(t, data, func(doc map[string]any, _ []map[string]any) { doc["extra"] = 1 }), why: []string{"dot.ai.decisions.export/v1"}},
		"no records":          {file: edited(t, data, func(doc map[string]any, _ []map[string]any) { doc["records"] = nil }), why: []string{"records", "decisions export"}},
		"not JSON":            {file: exportFile(t, []byte("{")), why: []string{"JSON"}},
		"directory":           {file: t.TempDir(), why: []string{"file"}},
		"missing file":        {file: filepath.Join(t.TempDir(), "absent"), why: []string{"file"}},

		"same ID, other content": {here: true, file: exportFile(t, other("two", "one", "another reason")), why: []string{"two", "different content", "decisions show"}},
		"same ID, other flag":    {here: true, file: exportFile(t, historical(example("one", ""))), why: []string{"one", "different content", "decisions show"}},
		"two current decisions":  {here: true, file: exportFile(t, other("three", "one", "fork")), why: []string{"team", "two", "three", "decisions list"}},
		"unrelated chains":       {here: true, file: exportFile(t, other("alone", "", "no history")), why: []string{"team", "two", "alone", "decisions list"}},
		"historical fork":        {here: true, file: exportFile(t, historical(example("older", "lost"))), why: []string{"only one successor", "lost is named by both", "older", "decisions list"}},
	} {
		t.Run(name, func(t *testing.T) {
			homes := map[string]Store{"home with decisions": src}
			if !c.here {
				homes["empty home"] = Store{t.TempDir()}
			}
			for home, s := range homes {
				was := stored(t, s)
				for _, dry := range []bool{true, false} {
					r, err := s.Import(c.file, dry)
					if err == nil || r.Outcome != "refused" || r.Reason != err.Error() || r.Decisions == nil {
						t.Fatalf("%s: want a refusal, got %+v %v", home, r, err)
					}
					for _, want := range c.why {
						if !strings.Contains(r.Reason, want) {
							t.Errorf("%s: want %q in %q", home, want, r.Reason)
						}
					}
					if strings.Contains(r.Reason, "decisions.json") {
						t.Errorf("%s: the refusal of a file names the store: %q", home, r.Reason)
					}
					for _, d := range r.Decisions {
						if d.Outcome == "stored" {
							t.Errorf("%s: a refused file reports %s as stored", home, d.ID)
						}
					}
				}
				if stored(t, s) != was {
					t.Errorf("%s: a refused import changed the store", home)
				}
				if home == "empty home" {
					if files, err := os.ReadDir(s.Home); err != nil || len(files) > 0 {
						t.Error("a refused import left files behind", files, err)
					}
				}
			}
		})
	}
}

func TestTransferDamagedStore(t *testing.T) {
	s := moved(t)
	file := exportFile(t, exported(t, s))
	if err := os.WriteFile(storePath(s), []byte(`{"records":[{}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, want := s.List()
	if _, err := s.Export(); err == nil || err.Error() != want.Error() {
		t.Fatalf("export: want %v, got %v", want, err)
	}
	if r, err := s.Import(file, false); err == nil || err.Error() != want.Error() || r.Outcome != "refused" {
		t.Fatalf("import: want %v, got %v", want, err)
	}
}

func TestTransferTakesTheSelectLock(t *testing.T) {
	s := moved(t)
	file := exportFile(t, exported(t, s))
	release, err := fileutil.AcquirePIDLock(filepath.Join(filepath.Dir(storePath(s)), ".decisions.lock"), fileutil.LockOptions{Label: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(file, false); err == nil || !strings.Contains(err.Error(), "retry after") {
		t.Fatal("want the lock refusal, got", err)
	}
	release()
	if _, err := s.Import(file, false); err != nil {
		t.Fatal(err)
	}
}

// The limit of one decision file does not apply to an export of many.
func TestTransferLargeFile(t *testing.T) {
	data := append(exported(t, moved(t)), bytes.Repeat([]byte(" "), 2<<20)...)
	if r, err := (Store{t.TempDir()}).Import(exportFile(t, data), true); err != nil || len(r.Decisions) != 3 {
		t.Fatal(r, err)
	}
}

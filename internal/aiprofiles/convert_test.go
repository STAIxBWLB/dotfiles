package aiprofiles

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

func convertCatalog(t *testing.T, profiles ...Profile) Catalog {
	t.Helper()
	home := t.TempDir()
	c := NewCatalog(home)
	dir := filepath.Join(home, ".local/share/dotfiles/ai")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range profiles {
		if profiles[i].Provenance == nil {
			profiles[i].Provenance = &Provenance{SourceName: "fixture", ImportedAt: "2026-01-01T00:00:00Z"}
		}
	}
	data, err := json.Marshal(Document{Schema: Schema, Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model-profiles.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

func convertCSV(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "judgments.csv")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func convertVariant(device string) *Variant {
	return &Variant{Revision: "rev-1", Quantization: "q4_k_m", Devices: []string{device}, ContextTokens: ptr(32768)}
}

func ptr(v int64) *int64 { return &v }

func TestConvertAllRows(t *testing.T) {
	c := convertCatalog(t,
		Profile{ID: "lab-a", Model: "lab/model", Aliases: []string{"lab-a-alias"}, Variant: convertVariant("gpu0"),
			Judgments: []Judgment{{Task: "coding", Fit: "suitable", Reason: "works on lab tasks", Date: "2026-01-02"}}},
		Profile{ID: "lab-b", Model: "lab/model", Variant: convertVariant("gpu1")},
	)
	csv := convertCSV(t, "name,task,fit,reason,date,reference,run,checksum\n"+
		"lab-a,review,suitable,reviewed well,2026-01-03,lab notes,,\n"+
		"lab-a,coding,suitable,works on lab tasks,2026-01-02,,,\n"+
		"lab-b,review,limited,thin review,2026-01-03,,,\n")
	report, err := c.Convert(csv, "-converted", "", false)
	if err != nil || report.Outcome != "converted" || report.Rows != 3 || report.Converted != 2 || report.AlreadyRecorded != 1 || report.Unresolved != 0 {
		t.Fatalf("report %+v %v", report, err)
	}
	if len(report.Profiles) != 2 || report.Profiles[0].ID != "lab-a-converted" || report.Profiles[0].Judgments != 1 || report.Profiles[1].ID != "lab-b-converted" {
		t.Fatalf("profiles %+v", report.Profiles)
	}
}

func TestConvertUnresolvedCodes(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	csv := convertCSV(t, "name,task,fit,reason,date,reference,run,checksum\n"+
		"missing,review,suitable,ok,2026-01-03,,,\n"+
		"lab-a,typing,suitable,ok,2026-01-03,,,\n"+
		"lab-a,review,good,ok,2026-01-03,,,\n"+
		"lab-a,review,suitable,ok,2026-02-30,,,\n"+
		"lab-a,review,,ok,2026-01-03,,,\n")
	report, err := c.Convert(csv, "-converted", "", false)
	if err == nil || report.Outcome != "unresolved" || report.Unresolved != 5 {
		t.Fatalf("report %+v %v", report, err)
	}
	codes := []string{"no-profile", "unknown-task", "unknown-fit", "invalid-date", "missing-value"}
	for i, code := range codes {
		if report.Details[i].Code != code || report.Details[i].Row != i+1 {
			t.Fatalf("detail %d %+v want %s", i, report.Details[i], code)
		}
	}
}

func TestConvertRefusals(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	for _, tc := range []struct{ name, body, want string }{
		{"unknown column", "name,task,fit,reason,date,extra\nlab-a,review,suitable,ok,2026-01-03,x\n", "header column 6"},
		{"repeated column", "name,task,fit,reason,date,name\nlab-a,review,suitable,ok,2026-01-03,lab-a\n", "repeated column name"},
		{"missing column", "name,task,fit,reason\nlab-a,review,suitable,ok\n", "missing the required column date"},
		{"credential", "name,task,fit,reason,date,reference\nlab-a,review,suitable,ok,2026-01-03,sk-1234567890abcdef123456\n", "row 1 column reference"},
		{"bad url", "name,task,fit,reason,date,reference\nlab-a,review,suitable,ok,2026-01-03,https://user:pw@example.com/x?y=1\n", "row 1 column reference"},
		{"ragged", "name,task,fit,reason,date\nlab-a,review,suitable,ok\n", "row 1 has 4 fields"},
		{"credential header", "name,task,fit,reason,date,sk-1234567890abcdef123456\nlab-a,review,suitable,ok,2026-01-03,x\n", "header column 6"},
		{"url header", "name,task,fit,reason,date,https://user:123456@example.com/\nlab-a,review,suitable,ok,2026-01-03,x\n", "header column 6"},
		{"not UTF-8", "name,task,fit,reason,date\nlab-a,review,suitable,\xff,2026-01-03\n", "not UTF-8"},
		{"malformed", "name,task,fit,reason,date\nlab-a,review,suitable,\"ok,2026-01-03\n", "malformed"},
		{"no header", "", "no header"},
		{"too large", strings.Repeat("x", maxConvertBytes+1), "larger than 1 MiB"},
		{"checksum refuses before rows", "name,task,fit,reason,date,checksum\nmissing,typing,suitable,ok,2026-01-03,x\n", "row 1 has a checksum without a run"},
		{"checksum without run", "name,task,fit,reason,date,checksum\nlab-a,review,suitable,ok,2026-01-03,sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n", "checksum without a run"},
	} {
		report, err := c.Convert(convertCSV(t, tc.body), "-converted", "", false)
		assertConvertRefused(t, report)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "123456") {
			t.Fatalf("%s: %v want %q", tc.name, err, tc.want)
		}
	}
	if _, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n"), "", "", false); err == nil || !strings.Contains(err.Error(), "--id-suffix") {
		t.Fatalf("empty suffix: %v", err)
	}
}

func TestConvertResolutionOrder(t *testing.T) {
	c := convertCatalog(t,
		Profile{ID: "old", Model: "lab/model", Variant: convertVariant("gpu0"), Supersedes: ""},
		Profile{ID: "new", Model: "lab/model", Variant: convertVariant("gpu0"), Supersedes: "old"},
		Profile{ID: "other", Model: "lab/other", Aliases: []string{"other-alias"}, Variant: convertVariant("gpu1")},
		Profile{ID: "lab-a", Model: "lab/model", Aliases: []string{"shared"}, Variant: convertVariant("gpu2")},
	)
	csv := convertCSV(t, "name,task,fit,reason,date\nold,review,suitable,old id,2026-01-03\nshared,review,suitable,alias,2026-01-03\nlab/other,review,suitable,model,2026-01-03\n")
	report, err := c.Convert(csv, "-x", "", false)
	if err != nil || report.Converted != 3 || len(report.Profiles) != 3 {
		t.Fatalf("report %+v %v", report, err)
	}
	// ID resolves to chain end "new"; alias prefers current profile by alias.
	if report.Profiles[0].Supersedes != "new" || report.Profiles[1].Supersedes != "lab-a" || report.Profiles[2].Supersedes != "other" {
		t.Fatalf("resolution %+v", report.Profiles)
	}

	// One name with several matches: ID before alias before model.
	c = convertCatalog(t,
		Profile{ID: "id-alias", Model: "lab/one", Variant: convertVariant("gpu0")},
		Profile{ID: "id-model", Model: "lab/two", Variant: convertVariant("gpu0")},
		Profile{ID: "by-alias", Model: "lab/three", Aliases: []string{"id-alias", "alias-model"}, Variant: convertVariant("gpu0")},
		Profile{ID: "by-id-model", Model: "id-model", Variant: convertVariant("gpu0")},
		Profile{ID: "by-alias-model", Model: "alias-model", Variant: convertVariant("gpu0")},
	)
	for name, want := range map[string]string{"id-alias": "id-alias", "id-model": "id-model", "alias-model": "by-alias"} {
		report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\n"+name+",review,suitable,ok,2026-01-03\n"), "-x", "", false)
		if err != nil || len(report.Profiles) != 1 || report.Profiles[0].Supersedes != want {
			t.Errorf("%s: %+v %v, want %s", name, report.Profiles, err, want)
		}
	}
}

func TestConvertRowsWithNULStayDistinct(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	report, err := c.Convert(convertCSV(t, "name,task,fit,date,reason,reference\n"+
		"lab-a,review,suitable,2026-01-03,a\x00b,c\n"+
		"lab-a,review,suitable,2026-01-03,a,b\x00c\n"), "-x", "", false)
	if err != nil || report.Converted != 2 || report.Unresolved != 0 {
		t.Fatalf("report %+v %v", report, err)
	}
}

func TestConvertSupersededVariant(t *testing.T) {
	c := convertCatalog(t,
		Profile{ID: "old", Model: "lab/model", Variant: convertVariant("gpu0")},
		Profile{ID: "new", Model: "lab/model", Variant: convertVariant("gpu1"), Supersedes: "old"},
	)
	report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\nold,review,suitable,ok,2026-01-03\n"), "-x", "", false)
	if err == nil || report.Unresolved != 1 || report.Details[0].Code != "superseded-variant" {
		t.Fatalf("report %+v %v", report, err)
	}
}

func TestConvertAmbiguousModel(t *testing.T) {
	c := convertCatalog(t,
		Profile{ID: "a", Model: "lab/model", Variant: convertVariant("gpu0")},
		Profile{ID: "b", Model: "lab/model", Variant: convertVariant("gpu1")},
	)
	report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\nlab/model,review,suitable,ok,2026-01-03\n"), "-x", "", false)
	if err == nil || report.Details[0].Code != "ambiguous-name" {
		t.Fatalf("report %+v %v", report, err)
	}
}

func TestConvertOutputAndIdempotence(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	csv := convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n")
	out := filepath.Join(t.TempDir(), "converted.json")
	report, err := c.Convert(csv, "-converted", out, false)
	if err != nil || report.Outcome != "converted" {
		t.Fatalf("report %+v %v", report, err)
	}
	info, err := os.Stat(out)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("output mode %v %v", info.Mode(), err)
	}
	data, _ := os.ReadFile(out)
	var doc Document
	if json.Unmarshal(data, &doc) != nil || len(doc.Profiles) != 1 || doc.Profiles[0].ID != "lab-a-converted" || doc.Profiles[0].Supersedes != "lab-a" || doc.Profiles[0].Provenance != nil {
		t.Fatalf("document %+v", doc)
	}
	if _, err := c.Import(out, false); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(t.TempDir(), "second.json")
	report, err = c.Convert(csv, "-converted", second, false)
	if err != nil || report.Outcome != "already-recorded" || report.Converted != 0 {
		t.Fatalf("second convert %+v %v", report, err)
	}
	if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second convert wrote output: %v", err)
	}
}

func TestConvertRunEvidence(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	// No accepted runs: a run row is unresolved no-run.
	report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date,run\nlab-a,review,suitable,ok,2026-01-03,fixture-run\n"), "-x", "", false)
	if err == nil || report.Details[0].Code != "no-run" {
		t.Fatalf("report %+v %v", report, err)
	}
	// Repeated identical rows: second is repeated-row.
	report, err = c.Convert(convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\nlab-a,review,suitable,ok,2026-01-03\n"), "-x", "", false)
	if err == nil || report.Details[0].Code != "repeated-row" || report.Converted != 1 {
		t.Fatalf("report %+v %v", report, err)
	}
}

func assertConvertRefused(t *testing.T, r ConvertReport) {
	t.Helper()
	if r.Outcome != "refused" || r.Reason == "" || r.Rows+r.Converted+r.AlreadyRecorded+r.Unresolved+len(r.Profiles)+len(r.Details) != 0 {
		t.Fatalf("refused report claims a result: %+v", r)
	}
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), "123456") {
		t.Fatalf("refused report repeats the value: %s %v", data, err)
	}
}

func TestConvertLateRefusalsReportNoConversion(t *testing.T) {
	c := convertCatalog(t,
		Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")},
		Profile{ID: "lab-a-taken", Model: "lab/other", Variant: convertVariant("gpu1")},
	)
	csv := convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n")
	existing := filepath.Join(t.TempDir(), "existing.json")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, suffix, output, want string
		dryRun                     bool
	}{
		{"existing output", "-x", existing, "already exists", false},
		{"existing output in a dry run", "-x", existing, "already exists", true},
		{"invalid ID", "-X", "", "is invalid", false},
		{"long ID", strings.Repeat("x", 64), "", "is invalid", false},
		{"ID in use", "-taken", "", "already in use", false},
	} {
		report, err := c.Convert(csv, tc.suffix, tc.output, tc.dryRun)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		assertConvertRefused(t, report)
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "keep" {
		t.Fatalf("existing output changed: %q %v", data, err)
	}
	secret := filepath.Join(t.TempDir(), "sk-1234567890abcdef123456.csv")
	report, err := c.Convert(secret, "-x", "", false)
	if err == nil {
		t.Fatal("credential file name accepted")
	}
	assertConvertRefused(t, report)
}

// The output may be there, so the report says neither that it was written nor
// that the call was refused.
func TestConvertReportsAnOutputItCannotCheck(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	csv := convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n")
	old := writeExport
	writeExport = func(string, []byte, string) error { return aieval.UncertainError("converted profiles") }
	t.Cleanup(func() { writeExport = old })
	report, err := c.Convert(csv, "-converted", filepath.Join(t.TempDir(), "converted.json"), false)
	if err == nil || !strings.Contains(err.Error(), "may have been written") || report.Reason != err.Error() {
		t.Errorf("the report does not say what to check: %v, reason %q", err, report.Reason)
	}
	if report.Outcome != "uncertain" || report.Rows != 1 || report.Converted != 1 || len(report.Profiles) != 1 || report.Profiles[0].ID != "lab-a-converted" {
		t.Errorf("report %+v", report)
	}
	data, err := json.Marshal(report)
	if err != nil || !bytes.Contains(data, []byte(`"outcome":"uncertain"`)) {
		t.Errorf("JSON report: %s %v", data, err)
	}
}

func TestConvertDryRunWritesNoOutput(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	out := filepath.Join(t.TempDir(), "converted.json")
	report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n"), "-x", out, true)
	if err != nil || report.Outcome != "converted" || report.Converted != 1 {
		t.Fatalf("report %+v %v", report, err)
	}
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run wrote output: %v", err)
	}
}

func TestConvertAcceptedRunEvidence(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Aliases: []string{"alias-a"}, Variant: convertVariant("gpu0")})
	store := aieval.NewStore(c.home)
	if _, err := store.Import([]string{filepath.Join("..", "..", "docs", "examples", "ai-eval", "history.json")}, false); err != nil {
		t.Fatal(err)
	}
	checksums, err := store.AcceptedChecksums()
	if err != nil || checksums["lab-cold"] == "" {
		t.Fatalf("accepted runs %v %v", checksums, err)
	}
	header := "name,task,fit,reason,date,reference,run,checksum\n"
	out := filepath.Join(t.TempDir(), "converted.json")
	if _, err := c.Convert(convertCSV(t, header+"lab-a,review,suitable,ok,2026-01-03,note,lab-cold,\n"), "-x", out, false); err != nil {
		t.Fatal(err)
	}
	var doc Document
	data, _ := os.ReadFile(out)
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	evidence := doc.Profiles[0].Judgments[0].Evidence
	if len(evidence) != 2 || evidence[0].Reference != "note" || evidence[1].Run != "lab-cold" || evidence[1].Checksum != checksums["lab-cold"] {
		t.Fatalf("evidence %+v", evidence)
	}
	report, err := c.Convert(convertCSV(t, header+"lab-a,review,suitable,ok,2026-01-03,,lab-cold,sha256:"+strings.Repeat("b", 64)+"\n"), "-x", "", false)
	if err == nil || report.Details[0].Code != "run-changed" {
		t.Fatalf("changed run %+v %v", report, err)
	}
	// The same judgment under another name and with the checksum written out.
	report, err = c.Convert(convertCSV(t, header+"lab-a,review,suitable,ok,2026-01-03,,lab-cold,\nalias-a,review,suitable,ok,2026-01-03,,lab-cold,"+checksums["lab-cold"]+"\n"), "-x", "", false)
	if err == nil || report.Converted != 1 || report.Unresolved != 1 || report.Details[0].Code != "repeated-row" {
		t.Fatalf("equal judgments %+v %v", report, err)
	}
}

func TestConvertPublishedExampleRoundTrip(t *testing.T) {
	examples := filepath.Join("..", "..", "docs", "examples", "model-profiles")
	csv := filepath.Join(examples, "judgments.csv")
	first := NewCatalog(t.TempDir())
	if _, err := first.Import(filepath.Join(examples, "profiles.json"), false); err != nil {
		t.Fatal(err)
	}
	replaced := []string{"example-model-a-gpu0", "example-model-a-gpu1"}
	before, err := first.Export(replaced)
	if err != nil {
		t.Fatal(err)
	}
	count := func(c Catalog) (n int) {
		t.Helper()
		profiles, err := c.load()
		if err != nil {
			t.Fatal(err)
		}
		current := currentProfileIDs(profiles)
		for _, p := range profiles {
			if current[p.ID] {
				n += len(p.Judgments)
			}
		}
		return n
	}
	judgments := count(first)
	out := filepath.Join(t.TempDir(), "converted.json")
	report, err := first.Convert(csv, "-converted", out, false)
	if err != nil || report.Rows != 3 || report.Converted != 3 {
		t.Fatalf("published table: %+v %v", report, err)
	}
	if _, err := first.Import(out, false); err != nil {
		t.Fatal(err)
	}
	if added := count(first) - judgments; added != report.Converted {
		t.Fatalf("added %d judgments, reported %d", added, report.Converted)
	}
	after, err := first.Export(replaced)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("replaced profiles changed: %v", err)
	}
	exported, err := first.Export(nil)
	if err != nil {
		t.Fatal(err)
	}
	second := NewCatalog(t.TempDir())
	if _, err := second.Import(writeInput(t, "archive.json", exported), false); err != nil {
		t.Fatal(err)
	}
	again, err := second.Export(nil)
	if err != nil || !bytes.Equal(exported, again) {
		t.Fatalf("round trip differs: %v", err)
	}
	unwritten := filepath.Join(t.TempDir(), "again.json")
	report, err = first.Convert(csv, "-again", unwritten, false)
	if err != nil || report.Outcome != "already-recorded" || report.AlreadyRecorded != 3 {
		t.Fatalf("second convert: %+v %v", report, err)
	}
	if _, err := os.Lstat(unwritten); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second convert wrote output: %v", err)
	}
}

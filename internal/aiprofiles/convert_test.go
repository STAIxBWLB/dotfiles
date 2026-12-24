package aiprofiles

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const convertChecksum = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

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
	report, err := c.Convert(csv, "-converted", "")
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
	report, err := c.Convert(csv, "-converted", "")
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
		{"unknown column", "name,task,fit,reason,date,extra\nlab-a,review,suitable,ok,2026-01-03,x\n", "unknown column extra"},
		{"repeated column", "name,task,fit,reason,date,name\nlab-a,review,suitable,ok,2026-01-03,lab-a\n", "repeated column name"},
		{"missing column", "name,task,fit,reason\nlab-a,review,suitable,ok\n", "missing the required column date"},
		{"credential", "name,task,fit,reason,date,reference\nlab-a,review,suitable,ok,2026-01-03,sk-1234567890abcdef123456\n", "row 1 column reference"},
		{"bad url", "name,task,fit,reason,date,reference\nlab-a,review,suitable,ok,2026-01-03,https://user:pw@example.com/x?y=1\n", "row 1 column reference"},
		{"ragged", "name,task,fit,reason,date\nlab-a,review,suitable,ok\n", "row 1 has 4 fields"},
		{"checksum without run", "name,task,fit,reason,date,checksum\nlab-a,review,suitable,ok,2026-01-03,sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n", "checksum without a run"},
	} {
		_, err := c.Convert(convertCSV(t, tc.body), "-converted", "")
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "123456") {
			t.Fatalf("%s: %v want %q", tc.name, err, tc.want)
		}
	}
	if _, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n"), "", ""); err == nil || !strings.Contains(err.Error(), "--id-suffix") {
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
	report, err := c.Convert(csv, "-x", "")
	if err != nil || report.Converted != 3 || len(report.Profiles) != 3 {
		t.Fatalf("report %+v %v", report, err)
	}
	// ID resolves to chain end "new"; alias prefers current profile by alias.
	if report.Profiles[0].Supersedes != "new" || report.Profiles[1].Supersedes != "lab-a" || report.Profiles[2].Supersedes != "other" {
		t.Fatalf("resolution %+v", report.Profiles)
	}
}

func TestConvertSupersededVariant(t *testing.T) {
	c := convertCatalog(t,
		Profile{ID: "old", Model: "lab/model", Variant: convertVariant("gpu0")},
		Profile{ID: "new", Model: "lab/model", Variant: convertVariant("gpu1"), Supersedes: "old"},
	)
	report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\nold,review,suitable,ok,2026-01-03\n"), "-x", "")
	if err == nil || report.Unresolved != 1 || report.Details[0].Code != "superseded-variant" {
		t.Fatalf("report %+v %v", report, err)
	}
}

func TestConvertAmbiguousModel(t *testing.T) {
	c := convertCatalog(t,
		Profile{ID: "a", Model: "lab/model", Variant: convertVariant("gpu0")},
		Profile{ID: "b", Model: "lab/model", Variant: convertVariant("gpu1")},
	)
	report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date\nlab/model,review,suitable,ok,2026-01-03\n"), "-x", "")
	if err == nil || report.Details[0].Code != "ambiguous-name" {
		t.Fatalf("report %+v %v", report, err)
	}
}

func TestConvertOutputAndIdempotence(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	csv := convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n")
	out := filepath.Join(t.TempDir(), "converted.json")
	report, err := c.Convert(csv, "-converted", out)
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
	report, err = c.Convert(csv, "-converted", filepath.Join(t.TempDir(), "second.json"))
	if err != nil || report.Outcome != "already-recorded" || report.Converted != 0 {
		t.Fatalf("second convert %+v %v", report, err)
	}
	if _, err := os.Stat(filepath.Join(t.TempDir(), "second.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second convert wrote output: %v", err)
	}
}

func TestConvertRunEvidence(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	// No accepted runs: a run row is unresolved no-run.
	report, err := c.Convert(convertCSV(t, "name,task,fit,reason,date,run\nlab-a,review,suitable,ok,2026-01-03,fixture-run\n"), "-x", "")
	if err == nil || report.Details[0].Code != "no-run" {
		t.Fatalf("report %+v %v", report, err)
	}
	// Repeated identical rows: second is repeated-row.
	report, err = c.Convert(convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\nlab-a,review,suitable,ok,2026-01-03\n"), "-x", "")
	if err == nil || report.Details[0].Code != "repeated-row" || report.Converted != 1 {
		t.Fatalf("report %+v %v", report, err)
	}
}

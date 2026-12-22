package aiprofiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const checksum = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func profileJSON(t *testing.T, id, model string) []byte {
	t.Helper()
	return []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"` + id + `","model":"` + model + `"}]}`)
}

func writeInput(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportStoresAndSecondImportIsNoop(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	data := profileJSON(t, "lab-a", "vendor/model")
	path := writeInput(t, "profiles.json", data)
	res, err := c.Import(path, false)
	if err != nil || res.Outcome != "applied" || res.Profiles[0].Outcome != "stored" {
		t.Fatalf("first import: %+v err=%v", res, err)
	}
	before, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(c.path)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("catalog mode %v", info.Mode())
	}
	res, err = c.Import(path, false)
	if err != nil || res.Profiles[0].Outcome != "already imported" {
		t.Fatalf("second import: %+v err=%v", res, err)
	}
	after, _ := os.ReadFile(c.path)
	info2, _ := os.Stat(c.path)
	if string(before) != string(after) || info.ModTime() != info2.ModTime() {
		t.Fatal("second import rewrote the catalog")
	}
}

func TestImportDryRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	res, err := c.Import(writeInput(t, "p.json", profileJSON(t, "lab-a", "m")), true)
	if err != nil || res.Profiles[0].Outcome != "stored" {
		t.Fatalf("dry run: %+v err=%v", res, err)
	}
	if _, err := os.Stat(c.path); !os.IsNotExist(err) {
		t.Fatal("dry run created the catalog")
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Fatal("dry run created directories")
	}
}

func TestImportChangedContentUnderKnownIDRefused(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	if _, err := c.Import(writeInput(t, "p.json", profileJSON(t, "lab-a", "m1")), false); err != nil {
		t.Fatal(err)
	}
	res, err := c.Import(writeInput(t, "p2.json", profileJSON(t, "lab-a", "m2")), false)
	if err == nil || res.Profiles[0].Outcome != "refused" || !strings.Contains(res.Profiles[0].Reason, "new ID") {
		t.Fatalf("changed import: %+v err=%v", res, err)
	}
}

func TestImportRefusals(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	cases := map[string]string{
		"unknown field":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","bogus":1}]}`,
		"duplicate key":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","id":"b","model":"m"}]}`,
		"missing model":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a"}]}`,
		"bad id":                `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"Bad","model":"m"}]}`,
		"bad schema":            `{"schema":"nope","profiles":[]}`,
		"credential sk":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"key sk-1234567890abcdef123456"}]}]}`,
		"credential ghp":        `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"token ghp_1234567890abcdef123456"}]}]}`,
		"credential pat":        `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"github_pat_1234567890abcdef123456"}]}]}`,
		"credential xoxb":       `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"xoxb-1234567890abcdef123456"}]}]}`,
		"credential akia":       `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"AKIA1234567890ABCDEF"}]}]}`,
		"credential bearer":     `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"Bearer abcdefghijklmnop"}]}]}`,
		"credential pk":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"-----BEGIN PRIVATE KEY----- abc"}]}]}`,
		"url userinfo":          `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"https://user:pass@example.test/x"}]}`,
		"url query":             `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"https://example.test/x?token=abc"}]}`,
		"dup alias":             `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","aliases":["x","x"]}]}`,
		"cases value":           `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","observations":[{"metric":"cases","value":1,"cases":2,"passed":1,"state":"unverified"}]}]}`,
		"cases missing":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","observations":[{"metric":"cases","state":"unverified"}]}]}`,
		"passed gt":             `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","observations":[{"metric":"cases","cases":1,"passed":2,"state":"unverified"}]}]}`,
		"measured no ts":        `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","observations":[{"metric":"wall_seconds","value":1,"state":"measured"}]}]}`,
		"judgment fit":          `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","judgments":[{"task":"coding","fit":"great","reason":"r","date":"2026-01-02"}]}]}`,
		"judgment date":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","judgments":[{"task":"coding","fit":"suitable","reason":"r","date":"01/02/2026"}]}]}`,
		"evidence both":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"t","evidence":[{"run":"r1","checksum":"` + checksum + `","reference":"x"}]}]}]}`,
		"evidence bad checksum": `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"t","evidence":[{"run":"r1","checksum":"nope"}]}]}]}`,
		"alias conflict":        `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m1","aliases":["shared"]},{"id":"b","model":"m2","aliases":["shared"]}]}`,
		"same variant":          `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m"},{"id":"b","model":"m"}]}`,
		"two superseders":       `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m1"},{"id":"b","model":"m2","supersedes":["a"]},{"id":"c","model":"m3","supersedes":["a"]}]}`,
		"cycle":                 `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m1","supersedes":["b"]},{"id":"b","model":"m2","supersedes":["a"]}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := c.Import(writeInput(t, name+".json", []byte(body)), false)
			if err == nil || res.Outcome != "refused" {
				t.Fatalf("expected refusal: %+v err=%v", res, err)
			}
			if strings.Contains(res.Reason, "sk-1234567890abcdef") || strings.Contains(res.Reason, "ghp_1234567890abcdef") {
				t.Fatalf("refusal leaked credential value: %s", res.Reason)
			}
		})
	}
}

func TestSupersededVariantAndAliasReuseAllowed(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	body := `{"schema":"dot.ai.profiles/v1","profiles":[
		{"id":"a","model":"m","aliases":["shared"]},
		{"id":"b","model":"m","aliases":["shared"],"supersedes":["a"]}]}`
	if _, err := c.Import(writeInput(t, "p.json", []byte(body)), false); err != nil {
		t.Fatalf("superseding import: %v", err)
	}
	reported, err := c.ReportFor(nil)
	if err != nil {
		t.Fatal(err)
	}
	if reported[0].Current || reported[0].SupersededBy != "b" || !reported[1].Current {
		t.Fatalf("derived status: %+v", reported)
	}
}

func TestExportRoundTripByteIdentical(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	body := `{"schema":"dot.ai.profiles/v1","profiles":[
		{"id":"a","model":"m1","judgments":[{"task":"coding","fit":"suitable","reason":"ok","date":"2026-01-02"}]},
		{"id":"b","model":"m2","variant":{"quantization":"q4","devices":["gpu0"]}}]}`
	if _, err := c.Import(writeInput(t, "p.json", []byte(body)), false); err != nil {
		t.Fatal(err)
	}
	first, err := c.Export(nil)
	if err != nil {
		t.Fatal(err)
	}
	home2 := t.TempDir()
	c2 := NewCatalog(home2)
	if _, err := c2.Import(writeInput(t, "export.json", first), false); err != nil {
		t.Fatal(err)
	}
	second, err := c2.Export(nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("round trip differs:\n%s\n---\n%s", first, second)
	}
}

func TestEvidenceStatuses(t *testing.T) {
	list := []Evidence{{Run: "r1", Checksum: checksum}, {Run: "r2", Checksum: checksum}, {Run: "r3", Checksum: checksum}, {Reference: "note"}}
	got := EvidenceStatuses(map[string]string{"r1": checksum, "r2": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}, true, list)
	want := []EvidenceStatus{StatusAvailable, StatusChanged, StatusMissing, ""}
	if len(got) != len(want) {
		t.Fatalf("statuses %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("status %d: got %s want %s", i, got[i], want[i])
		}
	}
	got = EvidenceStatuses(nil, false, list)
	for _, s := range got[:3] {
		if s != StatusUnreadable {
			t.Fatalf("unreadable: %v", got)
		}
	}
}

func TestBadCatalogRefusedAndNotRewritten(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	if _, err := c.Import(writeInput(t, "p.json", profileJSON(t, "a", "m")), false); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(); err == nil {
		t.Fatal("non-0600 catalog was accepted")
	}
	if _, err := c.Import(writeInput(t, "p.json", profileJSON(t, "b", "m")), false); err == nil {
		t.Fatal("import over non-0600 catalog was accepted")
	}
}

func TestExportUnknownIDRefused(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	if _, err := c.Export([]string{"nope"}); err == nil {
		t.Fatal("unknown export ID accepted")
	}
	if _, err := c.Show("nope"); err == nil {
		t.Fatal("unknown show ID accepted")
	}
}

func TestExampleImport(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	path := filepath.Join("..", "..", "docs", "examples", "model-profiles", "profiles.json")
	if _, err := c.Import(path, false); err != nil {
		t.Fatalf("published example refused: %v", err)
	}
	profiles, err := c.List()
	if err != nil || len(profiles) != 2 {
		t.Fatalf("example list: %d profiles err=%v", len(profiles), err)
	}
}

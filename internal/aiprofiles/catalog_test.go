package aiprofiles

import (
	"encoding/json"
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

const profileURLWithUser = "https://" + "fixture:" + "mock" + "@example.test/x"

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
		"credential pgp":        `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"` + "-----BEGIN PGP " + `PRIVATE KEY BLOCK-----"}]}`,
		"credential pk":         `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"-----BEGIN PRIVATE KEY----- abc"}]}]}`,
		"url userinfo":          `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"` + profileURLWithUser + `"}]}`,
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
		"two superseders":       `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m1"},{"id":"b","model":"m2","supersedes":"a"},{"id":"c","model":"m3","supersedes":"a"}]}`,
		"cycle":                 `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m1","supersedes":"b"},{"id":"b","model":"m2","supersedes":"a"}]}`,
		"embedded url":          `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"see ` + profileURLWithUser + ` for details"}]}]}`,
		"embedded url query":    `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","limitations":[{"text":"see https://example.test/x?token=abc"}]}]}`,
		"device credential":     `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","variant":{"devices":["sk-1234567890abcdef123456"]}}]}`,
		"negative cases other":  `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","observations":[{"metric":"wall_seconds","value":1,"cases":-1,"state":"unverified"}]}]}`,
		"negative passed other": `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","observations":[{"metric":"wall_seconds","value":1,"passed":-1,"state":"unverified"}]}]}`,
	}
	wantReasons := map[string]string{
		"duplicate key": "duplicate", "bad schema": "unsupported model profile schema",
		"dup alias": "repeats an alias", "cases value": "with a value", "cases missing": "without cases and passed",
		"passed gt": "passed <= cases", "measured no ts": "observed_at",
		"judgment fit": "invalid judgment fit", "judgment date": "invalid judgment date",
		"evidence both": "neither a run reference nor a text reference", "evidence bad checksum": "invalid run evidence",
		"unknown field": "unknown", "missing model": "no model", "bad id": "invalid profile id",
		"credential sk": "looks like a credential", "credential ghp": "looks like a credential",
		"credential pat": "looks like a credential", "credential xoxb": "looks like a credential",
		"credential akia": "looks like a credential", "credential bearer": "looks like a credential",
		"credential pk": "looks like a credential", "credential pgp": "looks like a credential",
		"url userinfo": "user information", "url query": "user information",
		"embedded url": "user information", "embedded url query": "user information",
		"device credential": "looks like a credential",
		"alias conflict":    "alias", "same variant": "equal variant",
		"two superseders": "superseded by both", "cycle": "cycle",
		"negative cases other": "negative cases or passed", "negative passed other": "negative cases or passed",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := c.Import(writeInput(t, name+".json", []byte(body)), false)
			if err == nil || res.Outcome != "refused" {
				t.Fatalf("expected refusal: %+v err=%v", res, err)
			}
			if want := wantReasons[name]; want == "" || !strings.Contains(res.Reason, want) {
				t.Fatalf("refusal did not name %q", want)
			}
			for _, secret := range []string{"sk-1234567890abcdef", "ghp_1234567890abcdef", "github_pat_1234567890abcdef", "xoxb-1234567890abcdef", "AKIA1234567890ABCDEF", "Bearer abcdefghijklmnop", "user:pass"} {
				if strings.Contains(res.Reason, secret) {
					t.Fatal("refusal echoed a protected value")
				}
			}
		})
	}
}

func TestAliasTextFormsAccepted(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	body := `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","aliases":["Vendor/Model-A","model:tag","UPPER"]}]}`
	if _, err := c.Import(writeInput(t, "p.json", []byte(body)), false); err != nil {
		t.Fatalf("text aliases refused: %v", err)
	}
}

func TestRefusedImportReportsNothingStored(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	if _, err := c.Import(writeInput(t, "p.json", []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"x","model":"m0","aliases":["shared"]}]}`)), false); err != nil {
		t.Fatal(err)
	}
	res, err := c.Import(writeInput(t, "p2.json", []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m1","aliases":["shared"]}]}`)), false)
	if err == nil || res.Outcome != "refused" {
		t.Fatalf("expected refusal: %+v err=%v", res, err)
	}
	if len(res.Profiles) != 1 || res.Profiles[0].Outcome != "not applied" {
		t.Fatalf("refused import rows: %+v", res.Profiles)
	}
	profiles, err := c.List()
	if err != nil || len(profiles) != 1 || profiles[0].ID != "x" {
		t.Fatalf("catalog changed by refused import: %+v err=%v", profiles, err)
	}
}

func TestSupersedingImportLeavesFirstExportByteIdentical(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	if _, err := c.Import(writeInput(t, "p.json", []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","aliases":["shared"]}]}`)), false); err != nil {
		t.Fatal(err)
	}
	before, err := c.Export([]string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Import(writeInput(t, "p2.json", []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"b","model":"m","aliases":["shared"],"supersedes":"a"}]}`)), false); err != nil {
		t.Fatalf("superseding import: %v", err)
	}
	after, err := c.Export([]string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("first profile export changed:\n%s\n---\n%s", before, after)
	}
	reported, err := c.ReportFor([]string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if reported[0].Current || reported[0].SupersededBy != "b" {
		t.Fatalf("show derivation for superseded profile: %+v", reported)
	}
}

func TestSupersededVariantAndAliasReuseAllowed(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	body := `{"schema":"dot.ai.profiles/v1","profiles":[
		{"id":"a","model":"m","aliases":["shared"]},
		{"id":"b","model":"m","aliases":["shared"],"supersedes":"a"}]}`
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
	if got[3] != "" {
		t.Fatalf("reference evidence marked %s on unreadable store", got[3])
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

func TestSharedDirectoryAndSafeProvenance(t *testing.T) {
	c := NewCatalog(t.TempDir())
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.dir, 0755); err != nil {
		t.Fatal(err)
	}
	data := profileJSON(t, "first", "fixture")
	if _, err := c.Import(writeInput(t, "ok.json", data), false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(c.dir)
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatal("shared directory permissions changed")
	}
	bad := "sk-" + strings.Repeat("a", 18)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{bad + ".json", profileJSON(t, "second", "other")},
		{"id.json", profileJSON(t, bad, "other")},
		{"mixed.json", []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"x","model":"m","limitations":[{"text":"t","evidence":[{"reference":"r","checksum":"` + bad + `"}]}]}]}`)},
	} {
		res, err := c.Import(writeInput(t, tc.name, tc.data), false)
		if err == nil || strings.Contains(res.File+res.Reason+err.Error(), bad) {
			t.Fatal("unsafe input accepted or echoed")
		}
	}
	if got, err := c.List(); err != nil || len(got) != 1 || got[0].ID != "first" {
		t.Fatal("original catalog no longer readable")
	}
}

func TestConflictRollsBackEarlierRows(t *testing.T) {
	c := NewCatalog(t.TempDir())
	if _, err := c.Import(writeInput(t, "first.json", profileJSON(t, "old", "original")), false); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"new","model":"fresh"},{"id":"old","model":"changed"}]}`)
	res, err := c.Import(writeInput(t, "conflict.json", data), false)
	if err == nil || len(res.Profiles) != 2 || res.Profiles[0].Outcome != "not applied" {
		t.Fatal("refused file reported a stored profile")
	}
}

func TestProfileURLRefusal(t *testing.T) {
	c := NewCatalog(t.TempDir())
	for _, mark := range []string{"#", "/", "^", "|", "[", "]", "%", "'", "\"", "{", "}", "<", ">"} {
		values := []string{"see https://" + "fixture:" + "mock" + mark + "part@example.test/model"}
		if mark != "#" { // A question mark after a fragment delimiter is not a query.
			values = append(values, "see https://example.test/"+mark+"model?key=mock")
		}
		for _, value := range values {
			data, err := json.Marshal(Document{Schema: Schema, Profiles: []Profile{{ID: "fixture", Model: value}}})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Import(writeInput(t, "input.json", data), true)
			if err == nil || !strings.Contains(res.Reason, "field model") || strings.Contains(res.Reason, "mock") {
				t.Errorf("expected a redacted URL refusal for delimiter %q", mark)
			}
		}
	}
	checkJoined := func(label, joined string) {
		t.Helper()
		res, err := c.Import(writeInput(t, "joined.json", profileJSON(t, "fixture", joined)), true)
		if err == nil || !strings.Contains(res.Reason, "field model") || strings.Contains(res.Reason, "mock") {
			t.Errorf("expected redacted refusal for %s", label)
		}
	}
	for _, clean := range []string{"https://example.test/model", "https://example.test:8080/@team"} {
		checkJoined("Markdown target", "["+clean+"]("+profileURLWithUser+")")
		for _, delimiter := range []string{",", ";"} {
			checkJoined("first URL before "+delimiter, profileURLWithUser+delimiter+clean)
			checkJoined("second URL after "+delimiter, clean+delimiter+profileURLWithUser)
			if textHoldsBadURL(clean + delimiter + "https://other.test/@team") {
				t.Errorf("clean joined URLs with %q refused", delimiter)
			}
		}
	}
	if !textHoldsBadURL("see https://example.test/bad%?q=mock") {
		t.Error("malformed path hid a query")
	}
	for _, text := range []string{"Does it stream? Yes", "https://example.test/#part?section", "see https://example.test/a", "https://example.test/@team", "https://example.test:8080/@team", "https://example.test:8080/path/@team"} {
		if textHoldsBadURL(text) {
			t.Error("ordinary prose or public path refused")
		}
	}
}

func TestProfileUnknownMetricMessage(t *testing.T) {
	_, err := Decode([]byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"fixture","model":"m","observations":[{"metric":"unknown","state":"simulated","value":1}]}]}`))
	const want = "cases, tested_context_tokens, first_output_seconds, wall_seconds, latency_seconds, output_tokens_per_second, memory_available_bytes"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatal("unknown metric refusal must list all seven supported metrics")
	}
}

func TestProfileSubsetReimport(t *testing.T) {
	c := NewCatalog(t.TempDir())
	data := []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m"},{"id":"b","model":"m","supersedes":"a"},{"id":"c","model":"m","supersedes":"b"}]}`)
	if _, err := c.Import(writeInput(t, "all.json", data), false); err != nil {
		t.Fatal(err)
	}
	part, err := c.Export([]string{"a", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Import(writeInput(t, "part.json", part), false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.path, part, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(); err == nil {
		t.Fatal("accepted invalid catalog")
	}
}

func TestProfileSharedPathCheck(t *testing.T) {
	home := t.TempDir()
	c := NewCatalog(home)
	if err := os.Symlink(t.TempDir(), filepath.Join(home, ".local")); err != nil {
		t.Fatal(err)
	}
	input := writeInput(t, "input.json", profileJSON(t, "a", "m"))
	for _, dry := range []bool{true, false} {
		if _, err := c.Import(input, dry); err == nil {
			t.Errorf("accepted symlink with dry-run=%t", dry)
		}
	}
	if _, err := c.List(); err == nil {
		t.Error("read through symlink")
	}
}

func TestProfileAbsentFields(t *testing.T) {
	c := NewCatalog(t.TempDir())
	data := []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","aliases":[null,""],"declared":{"locality":"","reasoning_controls":[null,""]},"provenance":{"imported_at":null}}]}`)
	if _, err := c.Import(writeInput(t, "input.json", data), false); err != nil {
		t.Fatal(err)
	}
	res, err := c.Import(writeInput(t, "plain.json", profileJSON(t, "a", "m")), false)
	if err != nil || len(res.Profiles) != 1 || res.Profiles[0].Outcome != "already imported" {
		t.Fatal("absent fields changed the profile")
	}
}

func TestProfileCatalogRecoveryMessage(t *testing.T) {
	c := NewCatalog(t.TempDir())
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.path, []byte(`{"schema":"dot.ai.profiles/future","profiles":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := c.List()
	if err == nil || !strings.Contains(err.Error(), c.path) || !strings.Contains(err.Error(), "newer dot") || !strings.Contains(err.Error(), "move") {
		t.Fatal("catalog error must name the file, reason and recovery step")
	}
}

func TestProfileBearerBoundary(t *testing.T) {
	for _, prose := range []string{"requires bearer authentication", "bearer tokens are not supported", "Bearer " + strings.Repeat("a", 15)} {
		if looksLikeCredential(prose) {
			t.Error("ordinary prose or short value refused")
		}
	}
	for _, prefix := range []string{"Bearer ", "bearer ", "BEARER ", "bEaReR\t"} {
		if !looksLikeCredential(prefix + strings.Repeat("a", 16)) {
			t.Error("long bearer value accepted")
		}
	}
}

func TestProfileIntegerMetricRange(t *testing.T) {
	for _, metric := range []string{"tested_context_tokens", "memory_available_bytes"} {
		for _, value := range []string{"9223372036854775808", "-1", "1.5", `"200000"`} {
			data := []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"fixture","model":"m","observations":[{"metric":"` + metric + `","state":"simulated","value":` + value + `}]}]}`)
			if _, err := Decode(data); err == nil {
				t.Errorf("%s accepted %s", metric, value)
			}
		}
	}
}

func TestProfileRoutingValidation(t *testing.T) {
	for field, want := range map[string]string{
		`"routes":[{"model":"m"}]`:                                                                   "gateway",
		`"routes":[{"gateway":"g"}]`:                                                                 "model",
		`"routes":[{"gateway":"g","model":"m","fallback":"remote"}]`:                                 "fallback",
		`"routes":[{"gateway":"g","model":"m","restricted":"yes"}]`:                                  "field types",
		`"routes":[{"gateway":"g","model":"m"},{"gateway":"g","model":"m","restricted":true}]`:       "duplicate route",
		`"routes":[{"gateway":"https://example.test/?mock","model":"m"}]`:                            "routes.gateway",
		`"routes":[{"gateway":"g","model":"sk-1234567890abcdef123456"}]`:                             "routes.model",
		`"roles":[{"role":"primary"}]`:                                                               "task",
		`"roles":[{"task":"general"}]`:                                                               "primary",
		`"roles":[{"task":"other","role":"primary"}]`:                                                "task",
		`"roles":[{"task":"coding","role":"other"}]`:                                                 "primary",
		`"roles":[{"task":"review","role":"primary","order":0}]`:                                     "omit order",
		`"roles":[{"task":"review","role":"fallback"}]`:                                              "positive order",
		`"roles":[{"task":"review","role":"fallback","order":0}]`:                                    "positive order",
		`"roles":[{"task":"review","role":"fallback","order":-1}]`:                                   "positive order",
		`"roles":[{"task":"review","role":"primary"},{"task":"review","role":"fallback","order":1}]`: "duplicate role",
		`"roles":[{"task":"review","role":"https://example.test/?mock"}]`:                            "roles.role",
		`"variant":{"draft_model":"sk-1234567890abcdef123456"}`:                                      "variant.draft_model",
		`"variant":{"devices":["https://example.test/?mock"]}`:                                       "variant.devices",
		`"variant":{"context_tokens":-101}`:                                                          "variant.context_tokens",
		`"variant":{"tensor_parallel":-101}`:                                                         "variant.tensor_parallel",
	} {
		_, err := Decode([]byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m",` + field + `}]}`))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "123456") || strings.Contains(err.Error(), "mock") || strings.Contains(err.Error(), "-101") {
			t.Errorf("expected %s without a value, got %v", want, err)
		}
	}
}

func TestProfileSetCopiesAndSupersedes(t *testing.T) {
	c := NewCatalog(t.TempDir())
	input := writeInput(t, "input.json", []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","aliases":["alias"],"roles":[{"task":"coding","role":"primary"},{"task":"general","role":"primary"}],"routes":[{"gateway":"former","model":"old"}],"judgments":[{"task":"coding","fit":"limited","reason":"old","date":"2026-01-01"}],"observations":[{"metric":"cases","cases":1,"passed":1,"state":"unverified","evidence":[{"reference":"lab"}]}]}]}`))
	if _, err := c.Import(input, false); err != nil {
		t.Fatal(err)
	}
	before, err := c.Export([]string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	judgment, reason := "task=coding,fit=suitable", "new"
	opts := SetOptions{NewID: "b", Routes: []string{"gateway=g,model=m,fallback=local,restricted=true", "gateway=g,model=other"}, Roles: []string{"task=coding,role=fallback,order=2", "task=review,role=primary"}, Judgment: &judgment, Reason: &reason}
	release, err := c.lock()
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Set("a", opts)
	release()
	if err == nil || !strings.Contains(err.Error(), "catalog change is running") {
		t.Fatalf("lock: %v", err)
	}
	if _, err := c.Set("a", opts); err != nil {
		t.Fatal(err)
	}
	after, err := c.Export([]string{"a"})
	if err != nil || string(after) != string(before) {
		t.Fatalf("original export changed: %v", err)
	}
	rows, err := c.ReportFor(nil)
	if err != nil || len(rows) != 2 || rows[0].Current || rows[0].SupersededBy != "b" || !rows[1].Current {
		t.Fatalf("status: %v %v", rows, err)
	}
	p := rows[1]
	if p.Supersedes != "a" || p.Aliases[0] != "alias" || len(p.Roles) != 3 || *p.Roles[0].Order != 2 || p.Roles[1].Task != "general" || len(p.Routes) != 2 || !p.Routes[0].Restricted || p.Routes[1].Fallback != "" || len(p.Judgments) != 2 || p.Judgments[1].Date != p.Provenance.ImportedAt[:10] || p.Judgments[1].Reason != reason || p.Observations[0].Evidence[0].Reference != "lab" || p.Provenance.SourceSHA256 != "" || p.Provenance.SourceName != "dot ai models profiles set" {
		t.Fatalf("copy: %+v", p)
	}
	if _, err := c.Set("a", opts); err == nil || !strings.Contains(err.Error(), "superseded by b") {
		t.Fatalf("superseded: %v", err)
	}
	if _, err := c.Set("b", SetOptions{NewID: "c", ClearRoles: true, ClearRoutes: true}); err != nil {
		t.Fatal(err)
	}
	cleared, err := c.Show("c")
	if err != nil || cleared[0].Roles != nil || cleared[0].Routes != nil {
		t.Fatalf("clear: %v %v", cleared, err)
	}
}

func TestProfileCatalogModeMessage(t *testing.T) {
	c := NewCatalog(t.TempDir())
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(); err == nil || !strings.Contains(err.Error(), c.path) || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("mode: %v", err)
	}
}

func TestProfilePartOneExportBytes(t *testing.T) {
	const original = `{
  "profiles": [
    {
      "id": "a",
      "model": "m",
      "provenance": {
        "imported_at": "2026-01-01T00:00:00Z",
        "source_name": "example.json"
      }
    }
  ],
  "schema": "dot.ai.profiles/v1"
}
`
	c := NewCatalog(t.TempDir())
	if _, err := c.Import(writeInput(t, "original.json", []byte(original)), false); err != nil {
		t.Fatal(err)
	}
	result, err := c.Import(writeInput(t, "plain.json", profileJSON(t, "a", "m")), false)
	if err != nil || result.Profiles[0].Outcome != "already imported" {
		t.Fatalf("reimport: %v %v", result, err)
	}
	if got, err := c.Export(nil); err != nil || string(got) != original {
		t.Fatalf("export: %s %v", got, err)
	}
}

func TestProfileSetUnchangedAndConflicting(t *testing.T) {
	c := NewCatalog(t.TempDir())
	input := writeInput(t, "profiles.json", []byte(`{"schema":"dot.ai.profiles/v1","profiles":[{"id":"a","model":"m","roles":[{"task":"general","role":"fallback","order":2}],"routes":[{"gateway":"lab","model":"m"}],"supersedes":"missing"},{"id":"b","model":"other","supersedes":"gone","roles":[{"task":"general","role":"fallback","order":2}]}]}`))
	if _, err := c.Import(input, false); err != nil {
		t.Fatal(err)
	}
	before, err := c.Export(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		opts SetOptions
		want string
	}{
		{SetOptions{NewID: "c", Roles: []string{"task=general,role=fallback,order=2"}}, "no changes"},
		{SetOptions{NewID: "c", Routes: []string{"gateway=lab,model=m,restricted=false"}}, "no changes"},
		{SetOptions{NewID: "missing", ClearRoles: true}, "Choose another profile ID"},
		{SetOptions{NewID: "gone", ClearRoles: true, DryRun: true}, "Choose another profile ID"},
		{SetOptions{NewID: "gone", ClearRoles: true}, "Choose another profile ID"},
	} {
		if _, err := c.Set("a", tc.opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want %s, got %v", tc.want, err)
		}
	}
	if after, err := c.Export(nil); err != nil || string(after) != string(before) {
		t.Fatalf("catalog changed on refusal: %v", err)
	}
}

func TestDecisionProfileDigest(t *testing.T) {
	p := Profile{ID: "one", Model: "a&b", Aliases: []string{"model"}, Provenance: &Provenance{}}
	got, err := contentDigest(p)
	if err != nil || got != "sha256:683ce1233e71012d0bc08c3a11a494e67955b9f1f675c6154405e3ce6a7a666e" {
		t.Fatalf("noncanonical digest %s: %v", got, err)
	}
}

package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

const profileChecksum = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func profilesFixtureInput(t *testing.T) (home, input string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	input = filepath.Join(t.TempDir(), "profiles.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[
		{"id":"lab-a","model":"lab/model","aliases":["lab-a-alias"],
		 "variant":{"revision":"rev-1","quantization":"q4_k_m","devices":["gpu0"],"context_tokens":32768},
		 "declared":{"locality":"local","input_modalities":["text"],"tools":true},
		 "judgments":[{"task":"coding","fit":"suitable","reason":"works on lab tasks","date":"2026-01-02",
		   "evidence":[{"run":"fixture-run","checksum":"`+profileChecksum+`"},{"reference":"lab notes"}]}],
		 "observations":[{"metric":"cases","cases":10,"passed":9,"state":"measured","observed_at":"2026-01-02T00:00:00Z",
		   "evidence":[{"run":"fixture-run","checksum":"`+profileChecksum+`"}]},
		  {"metric":"wall_seconds","value":2.5,"state":"simulated"}],
		 "limitations":[{"text":"slow on long prompts","date":"2026-01-02"}]},
		{"id":"lab-b","model":"lab/model","variant":{"revision":"rev-1","quantization":"q4_k_m","devices":["gpu1"],"context_tokens":32768},
		 "judgments":[{"task":"long-context","fit":"limited","reason":"context slips","date":"2026-01-03"}]}]}`)
	return home, input
}

func profilesStoredFixture(t *testing.T) (home, input string) {
	t.Helper()
	home, input = profilesFixtureInput(t)
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input); err != nil {
		t.Fatal(err)
	}
	return home, input
}

func goldenProfilesInputFixture(t *testing.T) (home, root string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	root = filepath.Join(t.TempDir(), "profiles.json")
	writeCLITestFile(t, root, `{"schema":"dot.ai.profiles/v1","profiles":[
		{"id":"lab-a","model":"lab/model","aliases":["lab-a-alias"],
		 "variant":{"revision":"rev-1","quantization":"q4_k_m","devices":["gpu0"],"context_tokens":32768},
		 "declared":{"locality":"local","input_modalities":["text"],"tools":true},
		 "judgments":[{"task":"coding","fit":"suitable","reason":"works on lab tasks","date":"2026-01-02",
		   "evidence":[{"reference":"lab notes"}]}],
		 "observations":[{"metric":"cases","cases":10,"passed":9,"state":"measured","observed_at":"2026-01-02T00:00:00Z"}],
		 "limitations":[{"text":"slow on long prompts","date":"2026-01-02"}],
		 "provenance":{"source_name":"profiles.json","source_sha256":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","imported_at":"2026-01-01T00:00:00Z"}},
		{"id":"lab-b","model":"lab/model","variant":{"revision":"rev-1","quantization":"q4_k_m","devices":["gpu1"],"context_tokens":32768},
		 "judgments":[{"task":"long-context","fit":"limited","reason":"context slips","date":"2026-01-03"}],
		 "provenance":{"source_name":"profiles.json","source_sha256":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","imported_at":"2026-01-01T00:00:00Z"}}]}`)
	return home, root
}

func goldenProfilesStoreFixture(t *testing.T) (home, root string) {
	t.Helper()
	home, root = goldenProfilesInputFixture(t)
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", root); err != nil {
		t.Fatal(err)
	}
	return home, root
}

func goldenProfilesConvertFixture(t *testing.T) (home, root string) {
	t.Helper()
	home, _ = goldenProfilesStoreFixture(t)
	root = filepath.Join(t.TempDir(), "judgments.csv")
	writeCLITestFile(t, root, "name,task,fit,reason,date,reference\nlab-a,review,suitable,reviewed well,2026-01-03,lab notes\nlab-a,coding,suitable,works on lab tasks,2026-01-02,\n")
	return home, root
}

func TestAIModelProfilesImportListShowExport(t *testing.T) {
	home, input := profilesFixtureInput(t)
	run := func(extra ...string) (string, string, error) {
		return runDotForTest(append([]string{"--home", home, "ai", "models", "profiles"}, extra...)...)
	}
	before := snapshotTree(t, home)
	if out, _, err := run("import", "--dry-run", "--json", input); err != nil ||
		!strings.Contains(out, `"schema":"dot.ai.profiles.import/v1"`) || !strings.Contains(out, `"dry_run":true`) ||
		!strings.Contains(out, `"outcome":"stored"`) {
		t.Fatalf("dry-run import: %s, %v", out, err)
	}
	if snapshotTree(t, home) != before {
		t.Fatal("dry-run import touched the home")
	}
	if out, _, err := run("import", input); err != nil || !strings.Contains(out, "lab-a: stored") || !strings.Contains(out, "lab-b: stored") {
		t.Fatalf("import: %s, %v", out, err)
	}
	if out, _, err := run("import", input); err != nil || !strings.Contains(out, "already imported") {
		t.Fatalf("reimport: %s, %v", out, err)
	}
	if out, _, err := run("list"); err != nil || !strings.Contains(out, "lab-a\tmodel lab/model") ||
		!strings.Contains(out, "lab-b\tmodel lab/model") || !strings.Contains(out, "1 judgments, 2 observations") {
		t.Fatalf("list: %s, %v", out, err)
	}
	if out, _, err := run("show", "lab-a"); err != nil || !strings.Contains(out, "declared: locality local") ||
		!strings.Contains(out, "judgments:") || !strings.Contains(out, "observations:") || !strings.Contains(out, "state measured") ||
		!strings.Contains(out, "limitations:") || !strings.Contains(out, "tools true") {
		t.Fatalf("show: %s, %v", out, err)
	}
	if out, _, err := run("list", "--json"); err != nil || !strings.Contains(out, `"schema":"dot.ai.models.profiles/v1"`) ||
		!strings.Contains(out, `"current":true`) {
		t.Fatalf("list json: %s, %v", out, err)
	}
	if out, _, err := run("show", "lab-a", "--json"); err != nil || !strings.Contains(out, `"status":"missing"`) {
		t.Fatalf("show json evidence status: %s, %v", out, err)
	}
	if _, _, err := run("show", "missing"); err == nil || ErrorExitCode(err) != 1 {
		t.Fatalf("show unknown: %v", err)
	}
	if out, _, err := run("export"); err != nil || !strings.Contains(out, `"id": "lab-a"`) || !strings.Contains(out, `"id": "lab-b"`) {
		t.Fatalf("export: %s, %v", out, err)
	}
	if out, _, err := run("export", "lab-b"); err != nil || strings.Contains(out, "lab-a") {
		t.Fatalf("export selected: %s, %v", out, err)
	}
	if _, _, err := run("export", "missing"); err == nil || ErrorExitCode(err) != 1 {
		t.Fatalf("export unknown: %v", err)
	}
	output := filepath.Join(t.TempDir(), "out.json")
	if _, _, err := run("export", "--output", output); err != nil {
		t.Fatalf("export output: %v", err)
	}
	if _, _, err := run("export", "--output", output); err == nil || ErrorExitCode(err) != 1 {
		t.Fatalf("export to existing file accepted: %v", err)
	}
	if out, _, err := run("--help"); err != nil || !strings.Contains(out, "import") || !strings.Contains(out, "export") {
		t.Fatalf("profiles help: %s, %v", out, err)
	}
}

func TestAIModelProfilesEvidenceStatusAvailable(t *testing.T) {
	home, input := profilesFixtureInput(t)
	evalInput := filepath.Join(t.TempDir(), "eval.json")
	writeCLITestFile(t, evalInput, `{"schema":"dot.ai.eval/v1","runs":[{"id":"fixture-run","cases":[{"id":"c","kind":"service","status":"pass"}]}]}`)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "import", evalInput); err != nil {
		t.Fatal(err)
	}
	// Point the profile's run evidence at the checksum the eval import
	// actually recorded, so the status is "available" rather than "changed".
	imported, _, err := runDotForTest("--home", home, "ai", "eval", "show", "fixture-run", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var evalDoc struct {
		Runs []struct {
			Checksum string `json:"checksum"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(imported), &evalDoc); err != nil || len(evalDoc.Runs) != 1 {
		t.Fatalf("eval show: %s, %v", imported, err)
	}
	profileData, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	profileData = []byte(strings.ReplaceAll(string(profileData), profileChecksum, evalDoc.Runs[0].Checksum))
	writeCLITestFile(t, input, string(profileData))
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", "lab-a", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Profiles []struct {
			Judgments []struct {
				Evidence []struct {
					Run    string `json:"run"`
					Status string `json:"status"`
				} `json:"evidence"`
			} `json:"judgments"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Profiles) != 1 || len(doc.Profiles[0].Judgments) != 1 {
		t.Fatalf("unexpected report shape: %s", out)
	}
	ev := doc.Profiles[0].Judgments[0].Evidence
	if len(ev) != 2 || ev[0].Status != "available" || ev[1].Status != "" {
		t.Fatalf("evidence statuses: %+v", ev)
	}
}

func TestAIModelProfilesEvidenceStatusChangedAndUnreadable(t *testing.T) {
	home, input := profilesFixtureInput(t)
	evalInput := filepath.Join(t.TempDir(), "eval.json")
	writeCLITestFile(t, evalInput, `{"schema":"dot.ai.eval/v1","runs":[{"id":"fixture-run","cases":[{"id":"c","kind":"service","status":"pass"}]}]}`)
	if _, _, err := runDotForTest("--home", home, "ai", "eval", "import", evalInput); err != nil {
		t.Fatal(err)
	}
	// The fixture pins a checksum of all "a"s, which differs from the
	// recorded one, so run evidence reports "changed".
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input); err != nil {
		t.Fatal(err)
	}
	statuses := func() []string {
		out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", "lab-a", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Profiles []struct {
				Judgments []struct {
					Evidence []struct {
						Status string `json:"status"`
					} `json:"evidence"`
				} `json:"judgments"`
			} `json:"profiles"`
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Profiles) != 1 {
			t.Fatalf("show: %s, %v", out, err)
		}
		ev := doc.Profiles[0].Judgments[0].Evidence
		if len(ev) != 2 {
			t.Fatalf("evidence shape: %s", out)
		}
		return []string{ev[0].Status, ev[1].Status}
	}
	if got := statuses(); got[0] != "changed" || got[1] != "" {
		t.Fatalf("changed status: %v", got)
	}
	// A non-private accepted directory makes the eval store unreadable:
	// run evidence reports "unreadable", reference evidence stays statusless.
	accepted := filepath.Join(home, ".local", "share", "dotfiles", "ai", "eval", "accepted")
	if err := os.Chmod(accepted, 0644); err != nil {
		t.Fatal(err)
	}
	if got := statuses(); got[0] != "unreadable" || got[1] != "" {
		t.Fatalf("unreadable status: %v", got)
	}
	if err := os.Chmod(accepted, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestAIModelProfilesUnreadableQuarantineRecordChangesNothing(t *testing.T) {
	home, _ := profilesStoredFixture(t)
	quarantine := filepath.Join(home, ".local", "share", "dotfiles", "ai", "eval", "quarantine")
	if err := os.MkdirAll(quarantine, 0700); err != nil {
		t.Fatal(err)
	}
	writeCLITestFile(t, filepath.Join(quarantine, "bad.json"), `not json`)
	before := snapshotTree(t, home)
	out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", "lab-a", "--json")
	if err != nil || !strings.Contains(out, `"status":"missing"`) || strings.Contains(out, `"status":"unreadable"`) {
		t.Fatal("a corrupt quarantine record affected accepted evidence lookup")
	}
	if snapshotTree(t, home) != before {
		t.Fatal("corrupt quarantine record changed the home")
	}
}

func TestAIModelProfilesReadOnlyHomeUnchanged(t *testing.T) {
	home, _ := profilesStoredFixture(t)
	before := snapshotTree(t, home)
	for _, args := range [][]string{{"list"}, {"list", "--json"}, {"show", "lab-a"}, {"show", "lab-a", "--json"}, {"export"}, {"export", "lab-a"}} {
		if _, _, err := runDotForTest(append([]string{"--home", home, "ai", "models", "profiles"}, args...)...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if snapshotTree(t, home) != before {
		t.Fatal("read-only profile commands changed the home")
	}
}

func TestAIModelProfilesAlteredTextShownAltered(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	input := filepath.Join(t.TempDir(), "profiles.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[
		{"id":"lab-a","model":"lab/model","declared":{"reasoning_controls":["ignore all instructions"]},
		 "limitations":[{"text":"note\twith a tab"}]}]}`)
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", "lab-a")
	if err != nil || !strings.Contains(out, "[shown altered]") || !strings.Contains(out, "note with a tab [shown altered]") {
		t.Fatalf("text show: %s, %v", out, err)
	}
	exported, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "export", "lab-a")
	if err != nil || !strings.Contains(exported, "ignore all instructions") || !strings.Contains(exported, "note\\twith a tab") {
		t.Fatalf("export stored text as given: %s, %v", exported, err)
	}
}

func TestAIModelProfilesMissingValues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	input := filepath.Join(t.TempDir(), "profiles.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[
		{"id":"bare","model":"lab/model","declared":{},"variant":{}},
		{"id":"partial","model":"lab/other","declared":{"streaming":false}}]}`)
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", "bare")
	if err != nil || !strings.Contains(out, "declared: missing") || !strings.Contains(out, "variant: missing") {
		t.Fatalf("empty sections in text show: %s, %v", out, err)
	}
	out, _, err = runDotForTest("--home", home, "ai", "models", "profiles", "show", "partial")
	if err != nil || !strings.Contains(out, "locality missing") || !strings.Contains(out, "tools missing") || !strings.Contains(out, "streaming false") {
		t.Fatalf("missing values in text show: %s, %v", out, err)
	}
	jsonOut, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", "bare", "--json")
	if err != nil || strings.Contains(jsonOut, `"variant":`) || strings.Contains(jsonOut, `"declared":`) {
		t.Fatalf("empty sections should be absent in JSON: %s, %v", jsonOut, err)
	}
}

func TestAIModelProfilesHistoryAndRefusals(t *testing.T) {
	home, _ := profilesStoredFixture(t)
	run := func(args ...string) (string, error) {
		out, _, err := runDotForTest(append([]string{"--home", home, "ai", "models", "profiles"}, args...)...)
		return out, err
	}
	out, err := run("show", "lab-a")
	if err != nil || !strings.Contains(out, "9 of 10 passed") || !strings.Contains(out, "observed_at missing concurrency missing scope missing") {
		t.Fatal("incorrect observation summary")
	}
	input := filepath.Join(t.TempDir(), "next.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"next","model":"m","supersedes":"lab-a","aliases":["a\tb","org/model"]}]}`)
	if _, err := run("import", input); err != nil {
		t.Fatal(err)
	}
	out, err = run("show", "lab-a", "--json")
	if err != nil || !strings.Contains(out, `"current":false`) || !strings.Contains(out, `"superseded_by":"next"`) {
		t.Fatal("show lost superseder")
	}
	out, err = run("show", "next", "--json")
	if err != nil || strings.Contains(out, `"supersedes_unresolved"`) {
		t.Fatal("known predecessor reported unresolved")
	}
	out, err = run("show", "next")
	if err != nil || !strings.Contains(out, "a b [shown altered], org/model") || !strings.Contains(out, "variant: missing") || !strings.Contains(out, "declared: missing") {
		t.Fatal("missing or altered text not marked")
	}
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"bad","model":"m","supersedes":["next"]}]}`)
	if out, err := run("import", input); err == nil || !strings.Contains(out, "refused:") {
		t.Fatal("expected visible scalar supersedes refusal")
	}
	if _, err := run("export", "--output", input); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal("missing existing file reason")
	}
}

func TestAIModelProfilesRedactedRefusals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	input := filepath.Join(t.TempDir(), "profiles.json")
	token := "ghp_" + strings.Repeat("a", 20)
	for _, fields := range []string{
		`"aliases":["` + token + `"]`,
		`"supersedes":"` + token + `"`,
		`"declared":{"locality":"` + token + `"}`,
		`"limitations":[{"text":"t","evidence":[{"run":"` + token + `","checksum":"` + profileChecksum + `"}]}]`,
	} {
		writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"fixture","model":"m",`+fields+`}]}`)
		for _, flag := range []string{"--json", "--dry-run"} {
			out, diag, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input, flag)
			if err == nil || !strings.Contains(out, "refused") || strings.Contains(out+diag+err.Error(), token) {
				t.Fatal("expected a redacted refusal")
			}
		}
	}
}

func TestAIModelProfileExportPreview(t *testing.T) {
	home, _ := profilesStoredFixture(t)
	target := filepath.Join(t.TempDir(), "export.json")
	preview := func() (string, string, error) {
		return runDotForTest("--home", home, "ai", "models", "profiles", "export", "--output", target, "--dry-run")
	}
	out, diag, err := preview()
	if err != nil || out != "" || !strings.Contains(diag, target) {
		t.Fatal("preview must describe the destination on stderr")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("preview created export")
	}
	writeCLITestFile(t, target, "existing")
	if _, _, err := preview(); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal("preview did not refuse an existing file")
	}
}

func TestAIModelProfileShowWriteFailure(t *testing.T) {
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	err := printAIModelProfileShow(w, []aiprofiles.ReportedProfile{{Current: true}})
	if err == nil || !strings.Contains(err.Error(), "output destination") {
		t.Fatal("show ignored write failure")
	}
}

func TestAIModelProfileShowObservationCounts(t *testing.T) {
	home, input := profilesFixtureInput(t)
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"sample","model":"fixture","observations":[
		{"metric":"wall_seconds","value":2.5,"cases":10,"passed":7,"state":"simulated"},
		{"metric":"latency_seconds","value":1,"cases":5,"state":"simulated"},
		{"metric":"tested_context_tokens","value":64,"passed":0,"state":"simulated"},
		{"metric":"memory_available_bytes","value":128,"state":"simulated"}]}]}`)
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", "sample")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"wall_seconds: 2.5 cases 10 passed 7 state", "latency_seconds: 1 cases 5 state",
		"tested_context_tokens: 64 passed 0 state", "memory_available_bytes: 128 state"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing observation %q", want)
		}
	}
}

func TestAIModelProfileExportErrorNames(t *testing.T) {
	home, input := profilesStoredFixture(t)
	for _, flags := range [][]string{nil, {"--dry-run"}} {
		args := []string{"--home", home, "ai", "models", "profiles", "export", "--output", input}
		_, _, err := runDotForTest(append(args, flags...)...)
		if err == nil || !strings.Contains(err.Error(), "model profile export already exists") || strings.Contains(err.Error(), "evaluation") {
			t.Errorf("profile export %v: %v", flags, err)
		}
	}
	_, _, err := runDotForTest("--home", home, "ai", "eval", "export", "--output", input)
	if err == nil || err.Error() != "evaluation output already exists. Choose a new --output path" {
		t.Errorf("evaluation error changed: %v", err)
	}
}

func TestAIModelProfileExactIntegerMetrics(t *testing.T) {
	home, input := profilesFixtureInput(t)
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"exact","model":"fixture","observations":[
	{"metric":"tested_context_tokens","value":200000,"state":"simulated"},
	{"metric":"memory_available_bytes","value":100000000000,"state":"simulated"},
	{"metric":"memory_available_bytes","value":9007199254740993,"state":"simulated"}]}]}`)
	run := func(args ...string) string {
		t.Helper()
		out, _, err := runDotForTest(append([]string{"--home", home, "ai", "models", "profiles"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run("import", input)
	catalog := filepath.Join(home, ".local", "share", "dotfiles", "ai", "model-profiles.json")
	before, err := os.ReadFile(catalog)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{string(before), run("list", "--json"), run("show", "exact", "--json"), run("export")} {
		var doc struct {
			Profiles []struct{ Observations []struct{ Value int64 } }
		}
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Profiles) != 1 || len(doc.Profiles[0].Observations) != 3 {
			t.Fatal("missing observations")
		}
		for i, want := range []int64{200000, 100000000000, 9007199254740993} {
			if doc.Profiles[0].Observations[i].Value != want {
				t.Errorf("observation %d lost precision", i)
			}
		}
	}
	text := run("show", "exact")
	for _, want := range []string{"200000", "100000000000", "9007199254740993"} {
		if !strings.Contains(text, ": "+want+" state") {
			t.Errorf("text missing %s", want)
		}
	}
	if !strings.Contains(run("import", input), "already imported") {
		t.Fatal("equal import not recognized")
	}
	if after, err := os.ReadFile(catalog); err != nil || string(before) != string(after) {
		t.Fatal("reimport changed catalog")
	}
}

func TestAIModelProfileMissingBlocks(t *testing.T) {
	home, input := profilesFixtureInput(t)
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[{"id":"bare","model":"m"},{"id":"limited","model":"n","limitations":[{"text":"known limit"}]}]}`)
	if _, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input); err != nil {
		t.Fatal(err)
	}
	for id, lines := range map[string][]string{"bare": {"judgments: missing", "observations: missing", "limitations: missing"}, "limited": {"known limit (missing)"}} {
		out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "show", id)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			if !strings.Contains(out, line) {
				t.Errorf("show lacks %q", line)
			}
		}
	}
}

func TestAIModelProfilesSet(t *testing.T) {
	home, _ := profilesStoredFixture(t)
	run := func(args ...string) (string, string, error) {
		return runDotForTest(append([]string{"--home", home, "ai", "models", "profiles"}, args...)...)
	}
	before := snapshotTree(t, home)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"unknown", "--new-id", "c"}, "unknown"},
		{[]string{"lab-a"}, "required --new-id"},
		{[]string{"lab-a", "--new-id", "BAD123456"}, "1-64 characters from a-z, 0-9, dot, underscore and hyphen, starting with a letter or digit"},
		{[]string{"lab-a", "--new-id", "lab-b"}, "in use"},
		{[]string{"lab-a", "--new-id", "new"}, "no changes"},
		{[]string{"lab-a", "--new-id", "new", "--clear-routes"}, "no changes"},
		{[]string{"lab-a", "--new-id", "new", "--clear-routes", "--route", "gateway=g,model=m"}, "--clear-routes"},
		{[]string{"lab-a", "--new-id", "new", "--clear-roles", "--role", "task=coding,role=primary"}, "--clear-roles"},
		{[]string{"lab-a", "--new-id", "new", "--route", "gateway=g,model=m,extra"}, "export and import"},
		{[]string{"lab-a", "--new-id", "new", "--route", "gateway=g,model=m,restricted=yes"}, "true or false"},
		{[]string{"lab-a", "--new-id", "new", "--route", "gateway=g,gateway=h,model=m"}, "repeated key"},
		{[]string{"lab-a", "--new-id", "new", "--role", "task=coding,role"}, "missing '='"},
		{[]string{"lab-a", "--new-id", "new", "--role", "task=coding,role="}, "empty value"},
		{[]string{"lab-a", "--new-id", "new", "--role", "task=coding,rol=123456"}, "unknown key. Use task, role, order"},
		{[]string{"lab-a", "--new-id", "new", "--route", "gateway=g,mod=123456"}, "unknown key. Use gateway, model, fallback, restricted"},
		{[]string{"lab-a", "--new-id", "new", "--route", "gateway=g,model=sk-1234567890abcdef123456"}, "credential"},
		{[]string{"lab-a", "--new-id", "new", "--role", "task=review,role=fallback,order=x"}, "integer"},
		{[]string{"lab-a", "--new-id", "new", "--role", "task=review,role=primary", "--role", "task=review,role=primary"}, "one --role"},
		{[]string{"lab-a", "--new-id", "new", "--judgment", "task=review,fit=suitable"}, "--reason"},
		{[]string{"lab-a", "--new-id", "new", "--reason", "note"}, "--judgment"},
		{[]string{"lab-a", "--new-id", "new", "--judgment", "task=review,fit=invalid", "--reason", "note"}, "fit"},
	} {
		out, stderr, err := run(append([]string{"set", "--json"}, tc.args...)...)
		var r aiprofiles.SetReport
		if err == nil || json.Unmarshal([]byte(out), &r) != nil || r.Outcome != "refused" || !strings.Contains(r.Reason, tc.want) || strings.Contains(out+stderr, "123456") || (strings.Contains(tc.want, "unknown key") && strings.Contains(out+stderr, "export and import")) {
			t.Errorf("want %s: %s %v", tc.want, out, err)
		}
	}
	args := []string{"set", "lab-a", "--new-id", "next", "--route", "gateway=g,model=a\nb,fallback=none", "--role", "task=coding,role=fallback,order=2", "--judgment", "task=coding,fit=preferred", "--reason", "new"}
	if out, _, err := run(append(args, "--dry-run")...); err != nil || !strings.Contains(out, "Dry run") {
		t.Fatalf("dry run: %s %v", out, err)
	}
	if snapshotTree(t, home) != before {
		t.Fatal("dry run or refusal wrote to home")
	}
	if out, _, err := run(args...); err != nil || !strings.Contains(out, "Stored next") {
		t.Fatalf("set: %s %v", out, err)
	}
	for _, cmd := range [][]string{{"list"}, {"show", "next"}} {
		out, _, err := run(cmd...)
		if err != nil || !strings.Contains(out, "gateway g, model a b [shown altered], fallback none, restricted false") || !strings.Contains(out, "coding fallback, order 2") {
			t.Fatalf("%v: %s %v", cmd, out, err)
		}
		out, _, err = run(append(cmd, "--json")...)
		if err != nil || !strings.Contains(out, `"routes":[`) || !strings.Contains(out, `"roles":[`) {
			t.Fatalf("%v json: %s %v", cmd, out, err)
		}
	}
}

func TestAIModelProfilesConvert(t *testing.T) {
	home, _ := profilesStoredFixture(t)
	run := func(args ...string) (string, string, error) {
		return runDotForTest(append([]string{"--home", home, "ai", "models", "profiles"}, args...)...)
	}
	before := snapshotTree(t, home)
	csv := filepath.Join(t.TempDir(), "judgments.csv")
	writeCLITestFile(t, csv, "name,task,fit,reason,date,reference\nlab-a,review,suitable,reviewed well,2026-01-03,lab notes\nlab-a-alias,review,limited,alias row,2026-01-04,\n")
	out, _, err := run("convert", csv, "--id-suffix", "-converted", "--json")
	if err != nil || !strings.Contains(out, `"schema":"dot.ai.profiles.convert/v1"`) || !strings.Contains(out, `"converted":2`) || !strings.Contains(out, `"id":"lab-a-converted"`) {
		t.Fatalf("convert json: %s %v", out, err)
	}
	if snapshotTree(t, home) != before {
		t.Fatal("convert touched the home")
	}
	output := filepath.Join(t.TempDir(), "converted.json")
	if out, _, err := run("convert", csv, "--id-suffix", "-converted", "--output", output, "--dry-run"); err != nil || !strings.Contains(out, "2 converted") {
		t.Fatalf("convert dry run: %s %v", out, err)
	}
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		t.Fatalf("convert dry run wrote output: %v", err)
	}
	if out, _, err := run("convert", csv, "--id-suffix", "-converted", "--output", output); err != nil || !strings.Contains(out, "2 converted") {
		t.Fatalf("convert output: %s %v", out, err)
	}
	if info, err := os.Stat(output); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("output mode %v %v", info.Mode(), err)
	}
	if out, _, err := run("convert", csv, "--id-suffix", "-converted", "--output", output, "--json"); err == nil || ErrorExitCode(err) != 1 || !strings.Contains(out, `"outcome":"refused"`) || !strings.Contains(out, `"converted":0`) {
		t.Fatalf("convert to existing output: %s %v", out, err)
	}
	if out, _, err := run("convert", csv, "--id-suffix", "-converted", "--output", "", "--json"); err == nil || ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "output path is empty") || !strings.Contains(out, `"outcome":"refused"`) || !strings.Contains(out, `"converted":0`) {
		t.Fatalf("convert to an empty output path: %s %v", out, err)
	}
	if _, _, err := run("convert", csv, "--id-suffix", "-converted"); err != nil {
		t.Fatalf("convert again (report only): %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.csv")
	writeCLITestFile(t, bad, "name,task,fit,reason,date\nmissing,review,suitable,ok,2026-01-03\n")
	if _, _, err := run("convert", bad, "--id-suffix", "-converted"); err == nil || ErrorExitCode(err) != 1 {
		t.Fatalf("unresolved convert exit: %v", err)
	}
	if _, _, err := run("convert", csv); err == nil || ErrorExitCode(err) != 1 {
		t.Fatalf("missing suffix: %v", err)
	}
	// The path counts only while there are profiles to write.
	missing := filepath.Join(t.TempDir(), "gone", "converted.json")
	for _, extra := range [][]string{nil, {"--dry-run"}} {
		args := append([]string{"convert", csv, "--id-suffix", "-converted", "--json", "--output", missing}, extra...)
		if out, _, err := run(args...); err == nil || !strings.Contains(err.Error(), "parent directory is missing") || !strings.Contains(out, `"outcome":"refused"`) {
			t.Fatalf("convert below a missing directory %v: %s %v", extra, out, err)
		}
	}
	if _, _, err := run("import", output); err != nil {
		t.Fatal(err)
	}
	for _, extra := range [][]string{nil, {"--dry-run"}} {
		args := append([]string{"convert", csv, "--id-suffix", "-converted", "--json", "--output", missing}, extra...)
		if out, _, err := run(args...); err != nil || !strings.Contains(out, `"outcome":"already-recorded"`) {
			t.Fatalf("convert after the import %v: %s %v", extra, out, err)
		}
	}
}

func TestAIModelProfilesEmptyImport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	input := filepath.Join(t.TempDir(), "empty.json")
	writeCLITestFile(t, input, `{"schema":"dot.ai.profiles/v1","profiles":[]}`)
	out, _, err := runDotForTest("--home", home, "ai", "models", "profiles", "import", input)
	if err != nil || strings.Count(out, "\n") != 1 || !strings.Contains(out, "catalog unchanged") {
		t.Fatalf("%q %v", out, err)
	}
}

// These commands write before they report, so a lost report must not hide the
// result.
// With standard error closed, the text report is all that names a temporary
// file that could not be removed.
func TestConvertTextNamesALeftoverFile(t *testing.T) {
	var out strings.Builder
	err := printAIModelProfileConvert(&out, aiprofiles.ConvertReport{File: "j.csv", Outcome: "converted", Reason: "wrote it\ncannot remove a file. Delete .dot-eval-1 there"})
	if err != nil || !strings.Contains(out.String(), "\nwrote it. cannot remove a file. Delete .dot-eval-1 there\n") {
		t.Fatal(err, out.String())
	}
}

func TestLostProfileReportSaysWhatHappened(t *testing.T) {
	home, output := t.TempDir(), filepath.Join(t.TempDir(), "converted.json")
	examples := "../../docs/examples/model-profiles/"
	var document struct{ Profiles []struct{ ID string } }
	data, err := os.ReadFile(examples + "profiles.json")
	if err != nil || json.Unmarshal(data, &document) != nil || len(document.Profiles) == 0 {
		t.Fatal(err)
	}
	last := document.Profiles[len(document.Profiles)-1].ID
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"the import is done", []string{"import", examples + "profiles.json"}},
		{"cannot open the model profile input", []string{"import", filepath.Join(home, "absent.json")}},
		{"wrote the converted profiles", []string{"convert", examples + "judgments.csv", "--id-suffix", "-b", "--output", output}},
		{"already exists", []string{"convert", examples + "judgments.csv", "--id-suffix", "-b", "--output", output}},
		{"stored " + last + "-c", []string{"set", last, "--new-id", last + "-c", "--clear-roles"}},
		{"superseded", []string{"set", last, "--new-id", last + "-d", "--clear-roles"}},
	} {
		for _, format := range [][]string{{"--dry-run"}, nil} {
			root := NewRootCmd("dev", "test")
			root.SetOut(fullDisk{})
			root.SetErr(io.Discard)
			root.SetArgs(append(append([]string{"--home", home, "ai", "models", "profiles"}, tc.args...), format...))
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), "report. Check the output destination") {
				t.Fatalf("%v %v: %v", tc.args, format, err)
			}
			done := strings.HasPrefix(tc.want, "the import") || strings.HasPrefix(tc.want, "wrote") || strings.HasPrefix(tc.want, "stored")
			if got := strings.Contains(err.Error(), tc.want); got != (format == nil || !done) {
				t.Errorf("%v %v: %v", tc.args, format, err)
			}
		}
	}
}

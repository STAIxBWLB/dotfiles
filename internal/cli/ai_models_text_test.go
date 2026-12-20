package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
)

func models645Text(report aimodels.Report, history bool) string {
	var out bytes.Buffer
	printAIModels(&Printer{Out: &out, Err: io.Discard}, report, history)
	return out.String()
}

func TestModels645LocationHint(t *testing.T) {
	home, xdg := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DOTFILES_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	for _, name := range []string{"OPENCODE_CONFIG_DIR", "JCODE_HOME", "PI_CODING_AGENT_DIR", "QWEN_HOME"} {
		t.Setenv(name, "")
	}
	writeCLITestFile(t, filepath.Join(xdg, "opencode/opencode.json"), `{"model":"lab/coding","provider":{"lab":{"options":{"baseURL":"https://llm.example/v1"}}}}`)
	file := filepath.Join(xdg, "dotfiles/ai-locations.yaml")
	out, diag, err := runDotForTest("ai", "models", "--color=never")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err != nil || diag != "" || strings.Count(out, file) != 1 || !strings.Contains(lines[len(lines)-1], file) {
		t.Error("missing or duplicated final location hint for the XDG path")
	}
	out, diag, err = runDotForTest("ai", "models", "--json")
	if err != nil || diag != "" || !json.Valid([]byte(out)) || strings.Contains(out, file) || !strings.Contains(out, `"location":""`) {
		t.Error("missing-map hint must be text only")
	}
	writeCLITestFile(t, file, "locations:\n  https://llm.example: Lab\n")
	out, diag, err = runDotForTest("ai", "models")
	if err != nil || diag != "" || !strings.Contains(out, "Lab") || strings.Contains(out, file) {
		t.Error("configured server should have a location and no hint")
	}
	out, _, err = runDotForTest("ai", "models", "--help")
	if err != nil || !strings.Contains(out, "ai-locations.yaml") || !strings.Contains(out, "https://llm.example") {
		t.Error("missing server-key example in help")
	}
}

func TestModels645KeyHints(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("MODELS_645_ABSENT", "")
	dir := filepath.Join(home, ".config", "opencode")
	pi := filepath.Join(home, ".pi/agent")
	writeCLITestFile(t, filepath.Join(pi, "settings.json"), `{"defaultProvider":"lab","defaultModel":"coding"}`)
	writeCLITestFile(t, filepath.Join(pi, "models.json"), `{"providers":{"lab":{"baseUrl":"https://llm.example","apiKey":"!never-run-this"}}}`)
	check := func(ref, wanted string) {
		t.Helper()
		writeCLITestFile(t, filepath.Join(dir, "opencode.json"), fmt.Sprintf(`{"model":"lab/chat","provider":{"lab":{"options":{"baseURL":"https://llm.example","apiKey":%q}}}}`, ref))
		out, diag, err := runDotForTest("ai", "models", "--probe", "--color=never")
		if err != nil || diag != "" || strings.Contains(out, "never-run-this") {
			t.Fatal("unexpected diagnostics or command disclosure")
		}
		for _, s := range []string{"auth-missing", wanted, "the key command in", "models.json", "--probe"} {
			if !strings.Contains(out, s) {
				t.Errorf("missing key guidance for %q", s)
			}
		}
	}
	check("{env:MODELS_645_ABSENT}", "MODELS_645_ABSENT")
	check("{file:missing}", filepath.Join(dir, "missing"))
	check("{file:~/directory}", filepath.Join(home, "directory"))
	if err := os.Mkdir(filepath.Join(home, "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	check("{file:~/directory}", filepath.Join(home, "directory"))
	check("{file:first}{file:second}", "auth-missing")
}

func TestModels645CompactTable(t *testing.T) {
	row := aimodels.Agent{Agent: "pi", ConfiguredModel: "coding", Endpoint: "https://llm.example", Status: "not-probed"}
	out := models645Text(aimodels.Report{Agents: []aimodels.Agent{row}}, false)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || strings.Join(strings.Fields(lines[0]), " ") != "AGENT CONFIGURED RESOLVED SERVER LOCATION STATUS" ||
		strings.Join(strings.Fields(lines[1]), " ") != "pi coding - https://llm.example - not-probed" {
		t.Error("expected just the six-column header and a row")
	}
	row.Endpoint = ""
	if got := strings.Fields(models645Text(aimodels.Report{Agents: []aimodels.Agent{row}}, false)); len(got) != 12 || got[9] != "-" {
		t.Error("expected a dash for the absent server")
	}
}

func TestModels645Details(t *testing.T) {
	stamp := time.Date(2026, 1, 4, 9, 8, 7, 0, time.FixedZone("remote", 3600))
	row := aimodels.Agent{Agent: "qwen", ConfiguredModel: "coding", Endpoint: "https://llm.example", ObservedEndpoint: "https://llm.example",
		Observation: aimodels.Observation{ResolvedModel: "served", GatewayModel: "served", Provider: "opaque-id", ObservedAt: stamp},
		Status:      "label-mismatch", Label: "Test chain", LabelMismatch: true}
	for age, want := range map[int64]string{0: "just now", 301: "5m ago", 10380: "3h ago", 170000: "2d ago"} {
		row.AgeSeconds = age
		out := models645Text(aimodels.Report{Agents: []aimodels.Agent{row}}, false)
		if !strings.Contains(out, "observed "+stamp.Local().Format("2006-01-02 15:04 MST")+", "+want) {
			t.Errorf("missing local observation and rounded age for %d", age)
		}
		if strings.Count(out, row.Endpoint) != 1 || strings.Contains(out, row.Provider) || strings.Contains(out, "gateway model") ||
			!strings.Contains(out, `label "Test chain" does not name served`) {
			t.Error("repeated metadata, raw provider or missing mismatch explanation")
		}
	}
	row.ObservedEndpoint, row.GatewayModel = "https://old.example", "proxy"
	row.Label, row.LabelMismatch, row.Status = "", false, "ok"
	out := models645Text(aimodels.Report{Agents: []aimodels.Agent{row}}, false)
	if !strings.Contains(out, row.ObservedEndpoint) || !strings.Contains(out, "gateway model proxy") || strings.Contains(out, "label -") {
		t.Error("expected only different observations and no empty label")
	}
}

func TestModels645SafeChanges(t *testing.T) {
	row := aimodels.Agent{Agent: "pi\nextra", ConfiguredModel: "chat\tmodel", Label: "my\rlabel", Endpoint: "https://llm.example\nextra", Location: "Lab\nroom", Status: "ok"}
	changes := []aimodels.Change{
		{Agent: "pi", Field: "provider", Was: "opaque-old", Now: "opaque-new"},
		{Agent: "pi\nextra", Field: "resolved\tmodel", Was: "old\nmodel", Now: "new\rmodel"},
	}
	out := models645Text(aimodels.Report{Agents: []aimodels.Agent{row}, Changes: changes, History: changes}, true)
	if !strings.Contains(out, "Changes since the last probe") || strings.Count(out, "gateway provider changed") != 2 || strings.Contains(out, "opaque-") {
		t.Error("missing changes heading or provider IDs printed in text")
	}
	if strings.ContainsAny(out, "\t\r") || strings.Contains(out, "\nextra") || !strings.Contains(out, "my label") ||
		!strings.Contains(out, "pi extra") || !strings.Contains(out, "resolved model was old model, now new model") {
		t.Error("unsanitized report field")
	}
}

func TestModels650PiKeyCommandOffline(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOTFILES_HOME", home)
	marker := filepath.Join(home, "command-ran")
	pi := filepath.Join(home, ".pi/agent")
	writeCLITestFile(t, filepath.Join(pi, "settings.json"), `{"defaultProvider":"lab","defaultModel":"coding"}`)
	writeCLITestFile(t, filepath.Join(pi, "models.json"), fmt.Sprintf(`{"providers":{"lab":{"baseUrl":"https://llm.example","apiKey":%q}}}`, "!touch "+marker))
	for _, args := range [][]string{{"ai", "models"}, {"ai", "models", "--probe", "--dry-run"}} {
		out, _, err := runDotForTest(append(args, "--color=never")...)
		if err != nil || !strings.Contains(out, "key-command") || !strings.Contains(out, "only with --probe") || strings.Contains(out, "touch") {
			t.Fatalf("%v: expected key-command row without the command:\n%s", args, out)
		}
		if _, err := os.Lstat(marker); !os.IsNotExist(err) {
			t.Fatalf("%v ran the key command", args)
		}
	}
}

func TestModels650PiCommandSelectedHome(t *testing.T) {
	caller, selected := t.TempDir(), t.TempDir()
	t.Setenv("HOME", caller)
	t.Setenv("DOTFILES_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(caller, ".config"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(caller, ".pi", "agent"))
	for _, home := range []string{caller, selected} {
		key := "fixture-selected"
		if home == caller {
			key = "fixture-caller"
		}
		writeCLITestFile(t, filepath.Join(home, ".config", "fixture"), key)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-selected" {
			t.Error("key command read a different home's credential")
		}
		fmt.Fprint(w, `{"model":"org/answer"}`)
	}))
	defer server.Close()
	pi := filepath.Join(selected, ".pi", "agent")
	writeCLITestFile(t, filepath.Join(pi, "settings.json"), `{"defaultProvider":"lab","defaultModel":"coding"}`)
	command := `!test . -ef "$HOME" && test "$PI_CODING_AGENT_DIR" -ef "$HOME/.pi/agent" && cat "$XDG_CONFIG_HOME/fixture"`
	writeCLITestFile(t, filepath.Join(pi, "models.json"), fmt.Sprintf(`{"providers":{"lab":{"baseUrl":%q,"apiKey":%q}}}`, server.URL, command))
	out, diag, err := runDotForTest("ai", "models", "--probe", "--home", selected)
	if err != nil || diag != "" || !strings.Contains(out, "org/answer") || strings.Contains(out, "fixture-") {
		t.Error("pi command did not use the selected home and profile")
	}
}

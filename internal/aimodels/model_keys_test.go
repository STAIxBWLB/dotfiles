package aimodels

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

func TestModels645OpenCodeFiles(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	getenv := func(name string) string {
		if name == "OPENCODE_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	credential := rand.Text()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+credential {
			t.Error("wrong file or surrounding whitespace retained")
		}
		fmt.Fprint(w, `{"model":"served"}`)
	}))
	defer server.Close()
	modelFile(t, filepath.Join(dir, "config.json"), fmt.Sprintf(`{"model":"lab/coding","provider":{"lab":{"options":{"baseURL":%q}}}}`, server.URL))
	bom := string(utf8BOM)
	for _, tc := range []struct{ name, ref, filename, padding string }{
		{"relative", "keys/demo", filepath.Join(dir, "keys/demo"), " \t"},
		{"home", "~/credentials", filepath.Join(home, "credentials"), " \t"},
		{"absolute", filepath.Join(dir, "absolute"), filepath.Join(dir, "absolute"), " \t"},
		{"BOM", "bom", filepath.Join(dir, "bom"), bom + " " + bom},
		{"opening brace", "key{part", filepath.Join(dir, "key{part"), ""},
		{"filename spaces", " key ", filepath.Join(dir, " key "), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelFile(t, filepath.Join(dir, "opencode.jsonc"), fmt.Sprintf(`{"provider":{"lab":{"options":{"apiKey":"{file:%s}"}}}}`, tc.ref))
			targets, errs := Discover(home, getenv)
			if len(targets) != 1 || len(errs) != 0 {
				t.Fatal("failed to discover the test route")
			}
			before := calls.Load()
			// The key is fetched only on a probe, after discovery.
			modelFile(t, tc.filename, tc.padding+credential+tc.padding+"\r\n")
			report := inspectFixture(t, Options{Home: home, Probe: true}, targets...)
			if calls.Load() != before+1 || report.Agents[0].Status != "ok" {
				t.Fatal("expected one successful request")
			}
			raw, err := json.Marshal(report)
			state, readErr := os.ReadFile(filepath.Join(home, ".local/share/dotfiles/ai/models.json"))
			if err != nil || readErr != nil || strings.Contains(string(raw), credential) || strings.Contains(string(state), credential) {
				t.Fatal("missing state or credential leaked")
			}
		})
	}
}

func TestModels645OpenCodeOversizedFile(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "oversized")
	marker := rand.Text()
	modelFile(t, file, marker+strings.Repeat(" ", 4<<20))
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("sent a request with an oversized key file")
	}))
	defer server.Close()
	target := Target{Agent: "opencode", BaseURL: server.URL, Model: "demo", Key: KeySource{File: file}}
	report := inspectFixture(t, Options{Home: home, Probe: true}, target)
	row := report.Agents[0]
	raw, err := json.Marshal(report)
	if err != nil || row.Status != "auth-missing" || strings.Contains(row.KeyHint, marker) || strings.Contains(string(raw), marker) {
		t.Fatal("expected a missing key report without file contents")
	}
	for _, want := range []string{file, "4 MiB", "trim", "move"} {
		if !strings.Contains(row.KeyHint, want) {
			t.Errorf("missing %q in the size limit hint", want)
		}
	}
	if _, err := os.Lstat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Fatal("wrote state on a failed key read")
	}
}

func TestModels645PiCommand(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".pi", "agent")
	marker := filepath.Join(home, "command-ran")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	modelFile(t, filepath.Join(dir, "settings.json"), `{"defaultProvider":"lab","defaultModel":"coding"}`)
	modelFile(t, filepath.Join(dir, "models.json"), fmt.Sprintf(`{"providers":{"lab":{"baseUrl":%q,"apiKey":%q}}}`, server.URL, "!touch "+marker))
	targets, errs := Discover(home, func(string) string { return "" })
	if len(errs) != 0 || len(targets) != 1 {
		t.Fatal("pi route missing")
	}
	report := inspectFixture(t, Options{Home: home, Probe: true}, targets...)
	if report.Agents[0].Status != "key-command" {
		t.Error("expected a distinct command status")
	}
	raw, err := json.Marshal(report)
	if err != nil || strings.Contains(string(raw), marker) || calls.Load() != 0 {
		t.Error("printed command or sent a request")
	}
	for _, name := range []string{marker, filepath.Join(home, ".local")} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Fatal("executed a command or wrote state")
		}
	}
}

func TestModels645NonRegularKey(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "pipe")
	if err := unix.Mkfifo(file, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readAgentFile(home); err == nil || !strings.Contains(err.Error(), "regular file") {
		// Check a directory first so the original blocking reader never opens the FIFO.
		t.Fatal("expected a regular-file check on the opened descriptor")
	}
	if _, _, err := readAgentFile(file); err == nil {
		t.Fatal("a FIFO cannot supply a key")
	}
}

func TestModels645MissingKeySources(t *testing.T) {
	home := t.TempDir()
	const env = "MODELS_645_UNSET"
	t.Setenv(env, "")
	if err := os.Unsetenv(env); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "absent")
	for _, tc := range []struct {
		name string
		key  KeySource
		want []string
	}{
		{"env", KeySource{Env: env}, []string{env}},
		{"env file", KeySource{Env: env, DotEnv: file}, []string{env, file}},
		{"file", KeySource{File: file}, []string{file}},
		{"directory", KeySource{File: home}, []string{home}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := Target{Agent: "opencode", Model: "demo", Key: tc.key}
			r := inspectFixture(t, Options{Home: home, Probe: true}, target)
			raw, err := json.Marshal(r)
			if err != nil || r.Agents[0].Status != "auth-missing" {
				t.Fatal("expected missing key status")
			}
			for _, source := range tc.want {
				if !strings.Contains(r.Agents[0].KeyHint, source) || strings.Contains(string(raw), source) {
					t.Fatal("key source name should appear only in the text hint")
				}
			}
		})
	}
}

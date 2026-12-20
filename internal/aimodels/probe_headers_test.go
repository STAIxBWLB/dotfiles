package aimodels

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// headerServer answers every chat completion and records each request's headers.
func headerServer(t *testing.T) (*httptest.Server, func() []http.Header) {
	t.Helper()
	var mu sync.Mutex
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		fmt.Fprint(w, `{"model":"org/answer"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []http.Header {
		mu.Lock()
		defer mu.Unlock()
		return append([]http.Header(nil), seen...)
	}
}

func opencodeHome(t *testing.T, files map[string]string) (string, []Target) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "opencode")
	for name, body := range files {
		modelFile(t, filepath.Join(dir, name), body)
	}
	targets, errs := Discover(home, func(string) string { return "" })
	if len(errs) != 0 || len(targets) != 1 {
		t.Fatalf("opencode route missing: %v", errs)
	}
	return home, targets
}

// assertNoSecrets checks the JSON report and the saved state.
func assertNoSecrets(t *testing.T, home string, report Report, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	state, err := os.ReadFile(filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if strings.Contains(string(raw), secret) || strings.Contains(string(state), secret) {
			t.Fatalf("report or state contains %q", secret)
		}
	}
}

func TestOpencodeProviderHeaders650(t *testing.T) {
	srv, seen := headerServer(t)
	t.Setenv("HEADER_650_ID", "env-client-id")
	tokenDir := t.TempDir()
	modelFile(t, filepath.Join(tokenDir, "secret"), "\ufefffile-client-secret\n")
	provider := func(headers string) string {
		return fmt.Sprintf(`{"model":"lab/chat","provider":{"lab":{"options":{"baseURL":%q,"apiKey":%q,"headers":%s}}}}`, srv.URL+"/v1", testKey, headers)
	}
	home, targets := opencodeHome(t, map[string]string{
		"config.json": provider(fmt.Sprintf(`{"X-Layer":"early","X-Client-Secret":"{file:%s}"}`, filepath.Join(tokenDir, "secret"))),
		"opencode.json": provider(`{"X-Client-Id":"{env:HEADER_650_ID}","X-Literal":"literal-value-650",` +
			`"Authorization":"Bearer configured-650","content-type":"text/plain"}`),
		"opencode.jsonc": provider(`{"X-Layer":"late"}`),
	})
	report := inspectFixture(t, Options{Home: home, Probe: true}, targets...)
	if report.Agents[0].ResolvedModel != "org/answer" || len(seen()) != 1 {
		t.Fatalf("probe not observed: %+v", report.Agents[0])
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json")); err != nil {
		t.Fatalf("successful observation not saved: %v", err)
	}
	got := seen()[0]
	for name, want := range map[string]string{
		"X-Client-Id":     "env-client-id",
		"X-Client-Secret": "file-client-secret",
		"X-Literal":       "literal-value-650",
		"X-Layer":         "late",
		"Authorization":   "Bearer " + testKey,
		"Content-Type":    "application/json",
	} {
		if got.Get(name) != want {
			t.Errorf("header %s = %q, want %q", name, got.Get(name), want)
		}
	}
	assertNoSecrets(t, home, report, "env-client-id", "file-client-secret", "literal-value-650", "configured-650")
}

func TestOpencodeUnresolvableHeader650(t *testing.T) {
	t.Setenv("HEADER_650_UNSET", "")
	if err := os.Unsetenv("HEADER_650_UNSET"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, value string }{
		{"unset variable", "{env:HEADER_650_UNSET}"},
		{"missing file", "{file:absent-650}"},
		{"mixed substitution", "prefix-650-{env:HOME}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer srv.Close()
			body := fmt.Sprintf(`{"model":"lab/chat","provider":{"lab":{"options":{"baseURL":%q,"apiKey":%q,"headers":{"X-Proxy-Token":%q}}}}}`, srv.URL, testKey, tc.value)
			home, targets := opencodeHome(t, map[string]string{"opencode.json": body})
			report := inspectFixture(t, Options{Home: home, Probe: true}, targets...)
			row := report.Agents[0]
			if row.Status != "auth-missing" || calls.Load() != 0 {
				t.Fatalf("expected the probe to stop: %+v", row)
			}
			file := filepath.Join(home, ".config", "opencode", "opencode.json")
			if !strings.Contains(row.KeyHint, "X-Proxy-Token") || !strings.Contains(row.KeyHint, file) {
				t.Errorf("hint does not name the header and file: %s", row.KeyHint)
			}
			for _, secret := range []string{tc.value, "absent-650", "prefix-650"} {
				if strings.Contains(row.KeyHint, secret) {
					t.Errorf("hint leaks the value: %s", row.KeyHint)
				}
			}
		})
	}
}

func TestProbeHeaderSetsAreDistinct650(t *testing.T) {
	srv, seen := headerServer(t)
	a := Target{Agent: "opencode", BaseURL: srv.URL, Model: "chat", Key: KeySource{Literal: testKey},
		headers: []providerHeader{{Name: "X-Route", Value: KeySource{Literal: "a"}}}}
	b := a
	b.Agent = "other"
	b.headers = []providerHeader{{Name: "X-Route", Value: KeySource{Literal: "b"}}}
	c := a
	c.Agent = "third"
	probes := newProbeCache()
	for _, target := range []Target{a, b, c} {
		probes.run(t.Context(), target, time.Second)
	}
	if n := len(seen()); n != 2 {
		t.Fatalf("expected one request per header set, got %d", n)
	}
	for id := range probes.results {
		if strings.Contains(id.headers, "X-Route") || id.headers == "a" || id.headers == "b" {
			t.Fatal("cache key keeps header text")
		}
	}
}

func piHome(t *testing.T, baseURL, command string) (string, []Target) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".pi", "agent")
	modelFile(t, filepath.Join(dir, "settings.json"), `{"defaultProvider":"lab","defaultModel":"coding"}`)
	modelFile(t, filepath.Join(dir, "models.json"), fmt.Sprintf(`{"providers":{"lab":{"baseUrl":%q,"apiKey":%q}}}`, baseURL, "!"+command))
	targets, errs := Discover(home, func(string) string { return "" })
	if len(errs) != 0 || len(targets) != 1 {
		t.Fatal("pi route missing")
	}
	return home, targets
}

func TestPiKeyCommand650(t *testing.T) {
	srv, seen := headerServer(t)
	command := "printf ' pi-command-key-650\\n'"
	home, targets := piHome(t, srv.URL, command)
	second := targets[0]
	second.Agent = "pi-copy"
	marker := filepath.Join(home, "ran")
	counted := targets[0]
	counted.keyCommand = "echo x >> " + marker + "; " + command
	counted2 := counted
	counted2.Agent = "pi-copy2"
	report := inspectFixture(t, Options{Home: home, Probe: true}, targets[0], second, counted, counted2)
	for _, row := range report.Agents {
		if row.Status == "auth-missing" || row.ResolvedModel != "org/answer" {
			t.Fatalf("command key not used: %+v", row)
		}
	}
	for _, h := range seen() {
		if h.Get("Authorization") != "Bearer pi-command-key-650" {
			t.Errorf("server saw %q", h.Get("Authorization"))
		}
	}
	if data, _ := os.ReadFile(marker); string(data) != "x\n" {
		t.Errorf("distinct command ran %q times, want once", data)
	}
	assertNoSecrets(t, home, report, "pi-command-key-650", "printf", marker)
}

func TestPiKeyCommandFailures650(t *testing.T) {
	big := maxKeyCommandOutput + 1
	for _, tc := range []struct{ name, command string }{
		{"non-zero exit", "printf secret-output-650; exit 3"},
		{"empty output", "printf '  \\n'"},
		{"over limit", fmt.Sprintf("head -c %d /dev/zero | tr '\\0' a", big)},
		{"timeout", "sleep 5; printf secret-output-650"},
		{"forked child keeps stdout", "(sleep 5; printf late) & printf secret-output-650"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer srv.Close()
			home, targets := piHome(t, srv.URL, tc.command)
			started := time.Now()
			report := inspectFixture(t, Options{Home: home, Probe: true, Timeout: 300 * time.Millisecond}, targets...)
			if time.Since(started) > time.Second {
				t.Error("command outlived --timeout")
			}
			row := report.Agents[0]
			if row.Status != "auth-missing" || calls.Load() != 0 {
				t.Fatalf("expected a missing key: %+v", row)
			}
			if !strings.Contains(row.KeyHint, "the key command in "+targets[0].Source) {
				t.Errorf("hint: %s", row.KeyHint)
			}
			for _, secret := range []string{tc.command, "secret-output-650", "printf", "sleep"} {
				if strings.Contains(row.KeyHint, secret) {
					t.Errorf("hint leaks %q", secret)
				}
			}
			assertNoSecrets(t, home, report, "secret-output-650", tc.command)
		})
	}
}

func TestPiKeyCommandRunsOnlyWhenProbing650(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	home := t.TempDir()
	marker := filepath.Join(home, "command-ran")
	_, targets := piHome(t, srv.URL, "touch "+marker+"; printf key")
	// --dry-run reaches Inspect as Probe false, the same as no --probe.
	report := inspectFixture(t, Options{Home: home}, targets...)
	if _, err := os.Lstat(marker); !os.IsNotExist(err) || calls.Load() != 0 {
		t.Fatal("command ran or a request was sent without --probe")
	}
	if report.Agents[0].Status != "key-command" {
		t.Fatalf("row status %q, want key-command", report.Agents[0].Status)
	}
	assertNoSecrets(t, home, report, marker)
}

func TestOpencodeHeaderCaseOverride650(t *testing.T) {
	srv, seen := headerServer(t)
	provider := func(headers string) string {
		return fmt.Sprintf(`{"model":"lab/chat","provider":{"lab":{"options":{"baseURL":%q,"apiKey":%q,"headers":%s}}}}`, srv.URL, testKey, headers)
	}
	// The earlier spelling sorts after the later one and holds an
	// unresolvable reference; the later layer must still win.
	home, targets := opencodeHome(t, map[string]string{
		"config.json":   provider(`{"x-route":"{env:HEADER_650_NEVER_SET}"}`),
		"opencode.json": provider(`{"X-Route":"late"}`),
	})
	report := inspectFixture(t, Options{Home: home, Probe: true}, targets...)
	if report.Agents[0].Status == "auth-missing" || len(seen()) != 1 || seen()[0].Get("X-Route") != "late" {
		t.Fatalf("later layer did not win: %+v", report.Agents[0])
	}
}

func TestKeyCommandEdges650(t *testing.T) {
	// The shell closes stdout but keeps running past the deadline.
	started := time.Now()
	if _, ok := runKeyCommand(t.Context(), "exec >&-; sleep 5", 200*time.Millisecond); ok || time.Since(started) > time.Second {
		t.Fatal("a shell that outlives the deadline must fail within it")
	}
	saved := keyCommandShell
	keyCommandShell = filepath.Join(t.TempDir(), "missing-shell")
	defer func() { keyCommandShell = saved }()
	if _, ok := runKeyCommand(t.Context(), "printf key", time.Second); ok {
		t.Fatal("a shell that cannot start must fail")
	}
}

func TestOpencodeHostAndMalformedFile650(t *testing.T) {
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		fmt.Fprint(w, `{"model":"org/answer"}`)
	}))
	defer srv.Close()
	target := Target{Agent: "opencode", BaseURL: srv.URL, Model: "chat", Key: KeySource{Literal: testKey},
		headers: []providerHeader{{Name: "Host", Value: KeySource{Literal: " vhost.example "}}}}
	if res := newProbeCache().run(t.Context(), target, time.Second); res.failure != nil || host != "vhost.example" {
		t.Fatalf("Host override not used: %q", host)
	}
	if _, ok := opencodeValue("{file:}", "/cfg/opencode.json", "/home"); ok {
		t.Fatal("an empty file reference must not resolve")
	}
}

func TestHeaderValuesInResponseMetadata650(t *testing.T) {
	const secret = "proxy-secret-value-650"
	t.Setenv("HEADER_650_SECRET", secret)
	for _, tc := range []struct {
		name, model, gateway string
		ok                   bool
	}{
		{"short literal in model", "lab/coder", "lab-route", true},
		{"secret in gateway model", "org/answer", "via-" + secret, true},
		{"secret in resolved model", secret + "/coder", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Omniroute-Model", tc.gateway)
				w.Header().Set("X-Omniroute-Provider", "provider-"+secret)
				fmt.Fprintf(w, `{"model":%q}`, tc.model)
			}))
			defer srv.Close()
			target := Target{Agent: "opencode", BaseURL: srv.URL, Model: "chat", Key: KeySource{Literal: testKey}, headers: []providerHeader{
				{Name: "X-Tenant", Value: KeySource{Literal: "lab"}},
				{Name: "X-Token", Value: KeySource{Env: "HEADER_650_SECRET"}},
				{Name: "Authorization", Value: KeySource{Literal: "org"}},
			}}
			home := t.TempDir()
			report := inspectFixture(t, Options{Home: home, Probe: true}, target)
			row := report.Agents[0]
			if tc.ok != (row.ResolvedModel == tc.model) {
				t.Fatalf("observation kept=%v, want %v: %+v", row.ResolvedModel == tc.model, tc.ok, row)
			}
			if tc.ok && (row.Provider != "" || strings.Contains(row.GatewayModel, secret)) {
				t.Fatalf("metadata leaks the header: %+v", row)
			}
			assertNoSecrets(t, home, report, secret)
		})
	}
}

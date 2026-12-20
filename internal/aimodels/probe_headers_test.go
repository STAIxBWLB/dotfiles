package aimodels

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
			t.Fatal("report or state contains private request data")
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
			t.Errorf("wrong value for header %s", name)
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

func TestOpencodeHeaderFileTooLarge657(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	const marker = "marker-657-header-secret"
	oversized := filepath.Join(t.TempDir(), `quoted"dir`, "oversized-token-657")
	modelFile(t, oversized, marker+strings.Repeat("x", (4<<20)+1-len(marker)))
	ref, err := json.Marshal("{file:" + oversized + "}")
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"model":"lab/chat","provider":{"lab":{"options":{"baseURL":%q,"apiKey":%q,"headers":{"X-Big-Token":%s}}}}}`, srv.URL, testKey, ref)
	home, targets := opencodeHome(t, map[string]string{"opencode.json": body})
	report := inspectFixture(t, Options{Home: home, Probe: true}, targets...)
	row := report.Agents[0]
	if row.Status != "auth-missing" || calls.Load() != 0 {
		t.Fatalf("expected the probe to stop: %+v", row)
	}
	config := filepath.Join(home, ".config", "opencode", "opencode.json")
	for _, want := range []string{"X-Big-Token", config, "4 MiB", "Trim the file", "smaller file"} {
		if !strings.Contains(row.KeyHint, want) {
			t.Errorf("hint lacks %q: %s", want, row.KeyHint)
		}
	}
	for _, leak := range []string{marker, oversized} {
		if strings.Contains(row.KeyHint, leak) {
			t.Errorf("hint leaks %q: %s", leak, row.KeyHint)
		}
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
	c.headers = []providerHeader{
		{Name: "Authorization", Value: KeySource{Literal: "ignored"}},
		{Name: "Content-Type", Value: KeySource{Literal: "text/plain"}},
		{Name: "X-Route", Value: KeySource{Literal: " a "}},
	}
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
	t.Setenv("DOT_TEST_COMMAND_COUNT", marker)
	counted.keyCommand = new(`echo x >> "$DOT_TEST_COMMAND_COUNT"; ` + command)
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
			t.Error("wrong authorization on pi request")
		}
	}
	if data, _ := os.ReadFile(marker); string(data) != "x\n" {
		t.Errorf("distinct command ran %q times, want once", data)
	}
	assertNoSecrets(t, home, report, "pi-command-key-650", "printf", marker, "DOT_TEST_COMMAND_COUNT")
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
					t.Error("hint leaks command data")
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
	if _, ok := runKeyCommand(t.Context(), "exec >&-; sleep 5", 200*time.Millisecond, ""); ok || time.Since(started) > time.Second {
		t.Fatal("a shell that outlives the deadline must fail within it")
	}
	saved := keyCommandShell
	keyCommandShell = filepath.Join(t.TempDir(), "missing-shell")
	defer func() { keyCommandShell = saved }()
	if _, ok := runKeyCommand(t.Context(), "printf key", time.Second, ""); ok {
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
		name, model, gateway, wantModel, wantGateway string
	}{
		{"short literal in model", "lab/coder", "lab-route", "", ""},
		{"secret in gateway model", "org/answer", "via-" + secret, "org/answer", ""},
		{"secret in resolved model", secret + "/coder", "safe-route", "", "safe-route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Omniroute-Model", tc.gateway)
				w.Header().Set("X-Omniroute-Provider", "provider-"+secret)
				fmt.Fprintf(w, `{"model":%q}`, tc.model)
			}))
			defer srv.Close()
			target := Target{Agent: "opencode", BaseURL: srv.URL, Model: "chat", Key: KeySource{Literal: testKey}, headers: []providerHeader{
				{Name: "X-Empty", Value: KeySource{Literal: "  "}},
				{Name: "X-Tenant", Value: KeySource{Literal: "lab"}},
				{Name: "X-Token", Value: KeySource{Env: "HEADER_650_SECRET"}},
				{Name: "Authorization", Value: KeySource{Literal: "org"}},
			}}
			home := t.TempDir()
			report := inspectFixture(t, Options{Home: home, Probe: true}, target)
			row := report.Agents[0]
			if row.Status != "ok" || row.ObservedAt.IsZero() {
				t.Fatal("a header overlap must not turn HTTP 200 into an unsuccessful probe")
			}
			if row.Provider != "" || row.ResolvedModel != tc.wantModel || row.GatewayModel != tc.wantGateway {
				t.Fatal("expected only fields containing a sent header value to be hidden")
			}
			assertNoSecrets(t, home, report, secret)
		})
	}
}

func TestShortLiteralHeaderEcho650(t *testing.T) {
	const token = "fixture-Z9"
	for _, field := range []string{"model", "gateway", "provider"} {
		t.Run(field, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				model, gateway, provider := "org/answer", "gateway", "provider"
				if calls.Add(1) == 2 {
					value := r.Header.Get("X-Proxy")
					if value != token {
						t.Error("missing proxy credential on request")
					}
					switch field {
					case "model":
						model = value + "/answer"
					case "gateway":
						gateway = "via-" + value
					case "provider":
						provider = value
					}
				}
				w.Header().Set("X-Omniroute-Model", gateway)
				w.Header().Set("X-Omniroute-Provider", provider)
				fmt.Fprintf(w, `{"model":%q}`, model)
			}))
			defer srv.Close()
			target := Target{Agent: "opencode", Model: "chat", Label: "Answer", BaseURL: srv.URL, Key: KeySource{Literal: testKey},
				headers: []providerHeader{{Name: "X-Proxy", Value: KeySource{Literal: " " + token + " "}}}}
			opts := Options{Home: t.TempDir(), Probe: true, History: true}
			first := inspectFixture(t, opts, target).Agents[0]
			report := inspectFixture(t, opts, target)
			row := report.Agents[0]
			if !row.ObservedAt.After(first.ObservedAt) || row.Status == "unreachable" || row.LabelMismatch {
				t.Error("successful response lost or hidden model treated as a label mismatch")
			}
			assertNoSecrets(t, opts.Home, report, token)
			opts.Probe = false
			saved := inspectFixture(t, opts, target)
			if !saved.Agents[0].ObservedAt.Equal(row.ObservedAt) || (field != "gateway" && len(saved.History) == 0) {
				t.Fatal("fresh observation or history not persisted")
			}
			assertNoSecrets(t, opts.Home, saved, token)
		})
	}
}

func TestTransportOwnedHeaders650(t *testing.T) {
	srv, seen := headerServer(t)
	for _, name := range []string{"content-length", "TRANSFER-ENCODING", "Trailer"} {
		body := fmt.Sprintf(`{"model":"lab/chat","provider":{"lab":{"options":{"baseURL":%q,"apiKey":%q,"headers":{%q:"fixture-framing"}}}}}`, srv.URL, testKey, name)
		home, targets := opencodeHome(t, map[string]string{"config.json": body})
		row := inspectFixture(t, Options{Home: home, Probe: true}, targets...).Agents[0]
		if row.Status != "auth-missing" || !strings.Contains(row.KeyHint, http.CanonicalHeaderKey(name)) ||
			!strings.Contains(row.KeyHint, "config.json") || !strings.Contains(row.KeyHint, "Remove") || strings.Contains(row.KeyHint, "fixture-framing") {
			t.Errorf("missing safe remedy for %s", name)
		}
	}
	if len(seen()) != 0 {
		t.Error("sent a request with unsupported framing headers")
	}
}

func TestEmptyPiCommand650(t *testing.T) {
	srv, seen := headerServer(t)
	home, targets := piHome(t, srv.URL, "")
	if row := inspectFixture(t, Options{Home: home}, targets...).Agents[0]; row.Status != "key-command" {
		t.Error("empty command lost its offline marker")
	}
	row := inspectFixture(t, Options{Home: home, Probe: true}, targets...).Agents[0]
	if row.Status != "auth-missing" || !strings.Contains(row.KeyHint, "the key command in "+targets[0].Source) || len(seen()) != 0 {
		t.Error("empty command should stop the probe and name the command source")
	}
}

func TestPiCommandRelativeHome650(t *testing.T) {
	srv, seen := headerServer(t)
	home, targets := piHome(t, srv.URL, `cat "$HOME/fixture"`)
	modelFile(t, filepath.Join(home, "fixture"), "selected-fixture")
	caller := t.TempDir()
	modelFile(t, filepath.Join(caller, "fixture"), "caller-fixture")
	t.Setenv("HOME", caller)
	t.Chdir(filepath.Dir(home))
	for _, explicit := range []bool{false, true} {
		report := inspectFixture(t, Options{Home: filepath.Base(home), ExplicitHome: explicit, Probe: true}, targets...)
		if report.Agents[0].ResolvedModel != "org/answer" {
			t.Fatal("helper could not read its home-relative key")
		}
	}
	got := seen()
	if len(got) != 2 || got[0].Get("Authorization") != "Bearer caller-fixture" || got[1].Get("Authorization") != "Bearer selected-fixture" {
		t.Fatal("pi helper did not honor the home selection")
	}
}

func TestCanceledPiCommand650(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("DOT_TEST_PI_MARKER", marker)
	_, targets := piHome(t, "https://example.invalid", `: > "$DOT_TEST_PI_MARKER"; printf fixture`)
	res := newProbeCache().run(ctx, targets[0], time.Second)
	if _, err := os.Stat(marker); !os.IsNotExist(err) || res.failure == nil || res.failure.status != "auth-missing" {
		t.Fatal("already canceled probe started a command or used its key")
	}
}

func TestProbeHTTP2Debug650(t *testing.T) {
	// Go reads http2debug at process startup. Capture all diagnostics in
	// the parent so a regression cannot print even these fixture values.
	const header = "fixture-header-debug"
	if os.Getenv("DOT_TEST_MODELS_HTTP2") == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProbeHTTP2Debug650$")
		cmd.Env = append(os.Environ(), "GODEBUG=http2debug=2", "DOT_TEST_MODELS_HTTP2=1")
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), header) || strings.Contains(string(out), testKey) {
			t.Fatal("probe credentials appeared in transport diagnostics")
		}
		if err != nil {
			t.Fatal("probe under HTTP/2 debug logging failed")
		}
		// Also check the protocol and the shared transport in this process.
		saved := probeHTTP2Debug
		probeHTTP2Debug = true
		defer func() { probeHTTP2Debug = saved }()
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Error("debug probe negotiated HTTP/2")
		}
		if r.Header.Get("X-Proxy") != header || r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Error("probe dropped credentials")
		}
		fmt.Fprint(w, `{"model":"org/answer"}`)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	defer srv.Close()
	saved := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = saved }()
	target := Target{BaseURL: srv.URL, Model: "chat", Key: KeySource{Literal: testKey},
		headers: []providerHeader{{Name: "X-Proxy", Value: KeySource{Literal: header}}}}
	if res := newProbeCache().run(t.Context(), target, 5*time.Second); res.ResolvedModel != "org/answer" {
		t.Fatal("probe lost its response")
	}
	if http.DefaultTransport != srv.Client().Transport || !srv.Client().Transport.(*http.Transport).ForceAttemptHTTP2 {
		t.Error("probe changed the shared transport")
	}
}

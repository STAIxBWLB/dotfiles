package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

const providerKeyFixture = "sk-cli-provider-secret-SHOULD-NOT-LEAK"

// providerGateway is a fake management API with provider connections.
type providerGateway struct {
	mu        sync.Mutex
	url, bin  string
	conns     []map[string]any
	seen      []string
	echo      int    // answer a create or rotate with this status and the body
	testError string // error text of every connection test
	// testErrorID limits testError to one connection.
	testErrorID string
	onTest      func() // runs during a connection test
	// skipped makes a new connection active with this stored status and
	// answers every test as skipped.
	skipped string
	combos  []any
	models  []any
}

// newProviderGateway serves the fake for the fixture home, with one
// configured provider plus extra YAML lines under it.
func newProviderGateway(t *testing.T, home, extra string) *providerGateway {
	t.Helper()
	g := &providerGateway{bin: t.TempDir(), conns: []map[string]any{}}
	for _, name := range []string{"JCODE_HOME", "QWEN_HOME", "PI_CODING_AGENT_DIR", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("PATH", g.bin+":/bin:/usr/bin")
	t.Setenv("OMNIROUTE_LAB_TOKEN", "oma_fixture-route-token")
	for name, script := range map[string]string{
		"omniroute": "[ \"$*\" = --version ] && { echo 3.8.55; exit 0; }\necho \"$*\" > \"$(dirname \"$0\")/cli-called\"\nexit 99\n",
		"security":  "echo \"$*\" >> \"$(dirname \"$0\")/security-called\"\necho " + providerKeyFixture + "\n",
		"launchctl": "exit 1\n", "systemctl": "exit 1\n",
	} {
		path := filepath.Join(g.bin, name)
		writeCLITestFile(t, path, "#!/bin/sh\n"+script)
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(func() {
		server.Close()
		if argv, err := os.ReadFile(filepath.Join(g.bin, "cli-called")); err == nil {
			t.Errorf("a provider command ran omniroute %s", argv)
		}
	})
	g.url = server.URL
	g.configure(t, home, server.URL, extra)
	key := filepath.Join(home, "provider.key")
	writeCLITestFile(t, key, providerKeyFixture+"\n")
	if err := os.Chmod(key, 0o600); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *providerGateway) configure(t *testing.T, home, url, extra string) {
	t.Helper()
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"), fmt.Sprintf(`ai:
  gateways:
    default: lab
    lab:
      url: %s/v1
      token_env: OMNIROUTE_LAB_TOKEN
      version: 3.8.55
      allow_http: true
      providers:
        openai-credits:
          provider: openai
          key_file: ~/provider.key
%s`, url, extra))
}

// enroll records a service on the fake's own port. The fixture home is not the
// account's own, so its service state reads as unavailable.
func (g *providerGateway) enroll(t *testing.T, home, listen string) {
	t.Helper()
	port := g.url[strings.LastIndex(g.url, ":")+1:]
	writeCLITestFile(t, filepath.Join(home, ".local", "share", "dotfiles", "ai", "gateway", "state.json"),
		`{"gateway":"lab","runs_here":true,"listen":"`+listen+`","port":"`+port+`"}`)
}

func (g *providerGateway) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen = append(g.seen, r.Method+" "+r.URL.RequestURI())
	emit := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	id, isConn := strings.CutPrefix(r.URL.Path, "/api/providers/")
	id, isTest := strings.CutSuffix(id, "/test")
	switch {
	case g.echo != 0 && !isTest && (r.Method == "POST" || r.Method == "PATCH"):
		w.WriteHeader(g.echo)
		_, _ = w.Write(raw)
	case r.URL.Path == "/api/monitoring/health":
		emit(map[string]any{"status": "healthy"})
	case r.URL.Path == "/api/provider-nodes":
		emit(map[string]any{"nodes": []any{}, "total": 0})
	case r.URL.Path == "/api/combos":
		emit(map[string]any{"combos": append([]any{}, g.combos...)})
	case r.URL.Path == "/api/models":
		emit(map[string]any{"models": append([]any{}, g.models...)})
	case r.URL.Path == "/api/provider-models":
		emit(map[string]any{"models": []any{}, "hiddenModelsByProvider": map[string]any{}})
	case r.URL.Path == "/api/cli/tokens":
		emit(map[string]any{"tokens": []any{}})
	case r.URL.Path == "/api/settings":
		emit(map[string]any{"modalityBridgeVisionEnabled": false, "modalityBridgeAudioEnabled": false})
	case r.URL.Path == "/api/providers" && r.Method == "GET":
		emit(map[string]any{"connections": g.conns})
	case r.URL.Path == "/api/providers" && r.Method == "POST":
		row := map[string]any{"id": "new1", "provider": body["provider"], "name": body["name"], "authType": "apikey", "isActive": g.skipped != "", "testStatus": g.skipped, "apiKey": providerKeyFixture[:8] + "****" + providerKeyFixture[len(providerKeyFixture)-4:]}
		g.conns = append(g.conns, row)
		w.WriteHeader(http.StatusCreated)
		emit(map[string]any{"connection": row})
	case isConn && isTest:
		if g.onTest != nil {
			g.onTest()
		}
		if g.skipped != "" {
			emit(map[string]any{"skipped": true})
			return
		}
		for _, row := range g.conns {
			if row["id"] != id {
				continue
			}
			if g.testError != "" && (g.testErrorID == "" || g.testErrorID == id) {
				row["testStatus"], row["lastError"] = "error", g.testError
				emit(map[string]any{"valid": false, "error": g.testError})
			} else {
				row["testStatus"], row["isActive"] = "active", true
				emit(map[string]any{"valid": true})
			}
		}
	case isConn && r.Method == "DELETE":
		g.conns = slices.DeleteFunc(g.conns, func(row map[string]any) bool { return row["id"] == id })
		emit(map[string]any{"message": "ok"})
	case isConn && r.Method == "PATCH":
		emit(map[string]any{"connection": map[string]any{"id": id}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// writes returns the non-GET requests so far.
func (g *providerGateway) writes() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(g.seen), func(s string) bool { return strings.HasPrefix(s, "GET ") })
}

func providerRun(args ...string) (string, error) {
	out, diag, err := runDotForTest(append([]string{"ai", "gateway", "provider"}, args...)...)
	if err != nil {
		diag += err.Error()
	}
	return out + diag, err
}

func TestAIGatewayProviderLifecycleKeepsKeyOut(t *testing.T) {
	home := t.TempDir()
	g := newProviderGateway(t, home, "          shared: true\n")
	var printed strings.Builder
	step := func(wantErr bool, args ...string) {
		t.Helper()
		out, err := providerRun(args...)
		printed.WriteString(out)
		if (err != nil) != wantErr {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	before := treeOf(t, home)
	step(false, "add", "openai-credits", "--dry-run")
	if len(g.writes()) != 0 || !maps.Equal(before, treeOf(t, home)) {
		t.Fatal("a dry run must write nothing")
	}
	for _, code := range []int{400, 500} {
		g.echo = code
		step(true, "add", "openai-credits")
	}
	g.echo = 0
	step(false, "add", "openai-credits")
	step(true, "add", "openai-credits")
	for _, code := range []int{400, 500} {
		g.echo = code
		step(true, "rotate", "openai-credits")
	}
	g.echo = 0
	step(false, "rotate", "openai-credits")
	step(false, "remove", "openai-credits")
	if len(g.conns) != 0 {
		t.Fatal("remove must delete the connection")
	}
	all := printed.String() + strings.Join(g.seen, "\n")
	for path, content := range treeOf(t, home) {
		if filepath.Base(path) != "provider.key" {
			all += content
		}
	}
	if strings.Contains(all, providerKeyFixture) || strings.Contains(all, "oma_fixture-route-token") {
		t.Fatal("a key or token reached the output, a URL or a file")
	}
}

func TestAIGatewayProviderBindRefusals(t *testing.T) {
	for _, tc := range []struct{ name, listen, want string }{
		{"remote", "", "URL is not loopback"},
		{"unenrolled", "", "could not read the bind address"},
		{"not running", "127.0.0.1", "not shown as running (state unavailable)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			g := newProviderGateway(t, home, "")
			url := g.url
			if tc.name == "remote" {
				url = "http://gateway.invalid"
			}
			g.configure(t, home, url, "")
			if tc.listen != "" {
				g.enroll(t, home, tc.listen)
			}
			// Any read of the key source would now fail with its own message.
			if err := os.Remove(filepath.Join(home, "provider.key")); err != nil {
				t.Fatal(err)
			}
			out, err := providerRun("add", "openai-credits")
			if err == nil || !strings.Contains(out, tc.want) || !strings.Contains(out, "shared: true") || len(g.writes()) != 0 {
				t.Fatalf("want %q before the key and any write: %v %s", tc.want, err, out)
			}
			if tc.name == "remote" {
				return // TestProviderAddSharedReachesRemoteGateway covers the rest.
			}
			g.configure(t, home, url, "          shared: true\n")
			if out, err := providerRun("add", "openai-credits"); err == nil || !strings.Contains(out, "key_file") {
				t.Fatalf("shared: true must go on to the key source: %v %s", err, out)
			}
		})
	}
}

func TestAIGatewayProviderAddCreditCause(t *testing.T) {
	home := t.TempDir()
	g := newProviderGateway(t, home, "          location: Credits\n          shared: true\n")
	g.testError = "Upstream reports the credit balance is too low for this key"
	out, err := providerRun("add", "openai-credits")
	if ErrorExitCode(err) != 1 || !strings.Contains(out, "out of credits, not a wrong key") || strings.Contains(out, g.testError) {
		t.Fatalf("the credit cause must be named and exit 1: %v %s", err, out)
	}
	if !strings.Contains(out, "location label was not set") {
		t.Fatalf("the missing label must be reported: %s", out)
	}
}

func TestAIGatewayProviderLocation(t *testing.T) {
	home := t.TempDir()
	g := newProviderGateway(t, home, "          location: OpenAI API credits\n          shared: true\n")
	locations := filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml")
	writeCLITestFile(t, locations, "locations:\n  openai: Elsewhere\n")
	key := filepath.Join(home, "provider.key")
	if err := os.Rename(key, key+".away"); err != nil {
		t.Fatal(err)
	}
	out, err := providerRun("add", "openai-credits")
	if err == nil || len(g.writes()) != 0 {
		t.Fatalf("a different label must refuse before any write: %v %s", err, out)
	}
	for _, want := range []string{"key openai", "Elsewhere", "OpenAI API credits", "dot ai models labels set"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the refusal must hold %q: %s", want, out)
		}
	}
	if err := os.Rename(key+".away", key); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(locations); err != nil {
		t.Fatal(err)
	}
	if out, err := providerRun("add", "openai-credits"); err != nil {
		t.Fatalf("add with a location: %v %s", err, out)
	}
	if data, err := os.ReadFile(locations); err != nil || !strings.Contains(string(data), "openai: OpenAI API credits") {
		t.Fatalf("the map must hold the label under the provider key: %v %s", err, data)
	}
	for _, request := range g.seen {
		if strings.Contains(request, "/v1/") {
			t.Fatalf("add sent an inference request: %s", request)
		}
	}
	// An agent whose stored observation names the provider shows the label.
	writeCLITestFile(t, filepath.Join(home, ".config", "opencode", "opencode.json"),
		`{"model":"lab/cloud","provider":{"lab":{"options":{"baseURL":"https://gateway.invalid/v1"},"models":{"cloud":{}}}}}`)
	report := func() (row struct{ Endpoint, Configured, Location, Label string }) {
		t.Helper()
		out, diag, err := runDotForTest("ai", "models", "--json")
		var doc struct {
			Agents []struct {
				Agent, Endpoint, Location, Label string
				Configured                       string `json:"configured_model"`
			}
		}
		if err != nil || json.Unmarshal([]byte(out), &doc) != nil {
			t.Fatalf("ai models: %v %s", err, diag)
		}
		for _, a := range doc.Agents {
			if a.Agent == "opencode" {
				row.Endpoint, row.Configured, row.Location, row.Label = a.Endpoint, a.Configured, a.Location, a.Label
			}
		}
		return row
	}
	row := report()
	state, _ := json.Marshal(map[string]any{"version": 1, "history": []any{}, "last": map[string]string{"opencode": row.Configured},
		"records": map[string]any{"opencode": map[string]any{row.Configured: map[string]any{"resolved_model": "gpt-x", "provider": "openai", "observed_at": "2026-12-20T10:00:00Z", "endpoint": row.Endpoint, "label": row.Label}}}})
	writeCLITestFile(t, filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json"), string(state))
	if got := report(); got.Location != "OpenAI API credits" {
		t.Fatalf("the agent must show the label: %+v", got)
	}
}

func TestAIGatewayProviderAddKeepsConcurrentLabel(t *testing.T) {
	home := t.TempDir()
	g := newProviderGateway(t, home, "          location: Mine\n          shared: true\n")
	locations := filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml")
	g.onTest = func() { _ = os.WriteFile(locations, []byte("locations:\n  openai: Elsewhere\n"), 0o600) }
	out, err := providerRun("add", "openai-credits")
	if err == nil || !strings.Contains(out, "the provider was added, but its location label was not set") || !strings.Contains(out, "Elsewhere") {
		t.Fatalf("a label set during add must be reported: %v %s", err, out)
	}
	if data, _ := os.ReadFile(locations); string(data) != "locations:\n  openai: Elsewhere\n" {
		t.Fatalf("the other label must survive: %s", data)
	}
}

// A stored failure next to a skipped test may predate the key, so add neither
// fails nor treats the key as working.
func TestAIGatewayProviderAddSkippedTestSetsNoLabel(t *testing.T) {
	for status, labeled := range map[string]bool{"error": false, "credits_exhausted": false, "active": true} {
		home := t.TempDir()
		g := newProviderGateway(t, home, "          location: Credits\n          shared: true\n")
		g.skipped = status
		out, err := providerRun("add", "openai-credits")
		if err != nil || !strings.Contains(out, "the key is not verified") || strings.Contains(out, "stored status "+status) == labeled {
			t.Errorf("%s: %v %s", status, err, out)
		}
		if _, err := os.Stat(filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml")); (err == nil) != labeled {
			t.Errorf("%s: label set %v, want %v", status, err == nil, labeled)
		}
	}
}

func TestAIGatewayProviderKeychain(t *testing.T) {
	home := t.TempDir()
	// shared: true skips the bind check, never the home check.
	g := newProviderGateway(t, home, "          shared: true\n")
	config := filepath.Join(home, ".config", "dotfiles", "config.yaml")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	writeCLITestFile(t, config, strings.Replace(string(data), "key_file: ~/provider.key", "key_keychain: fixture-service", 1))
	called := filepath.Join(g.bin, "security-called")
	if out, err := providerRun("add", "openai-credits", "--dry-run"); err != nil {
		t.Fatalf("dry run: %v %s", err, out)
	}
	if _, err := os.Stat(called); err == nil {
		t.Fatal("a dry run read the keychain")
	}
	out, err := providerRun("add", "openai-credits")
	if runtime.GOOS != "darwin" {
		if err == nil || !strings.Contains(out, "only on macOS") {
			t.Fatalf("key_keychain is macOS only: %v %s", err, out)
		}
		return
	}
	// The fixture home is not the account's own, so the login keychain stays
	// unread (TestKeySourceKeychain covers the read).
	if err == nil || !strings.Contains(out, "logged-in user") || len(g.writes()) != 0 {
		t.Fatalf("a separate home must be refused: %v %s", err, out)
	}
	g.conns = []map[string]any{{"id": "c1", "provider": "openai", "name": "openai-credits", "authType": "apikey", "isActive": true, "apiKey": "x"}}
	if out, err := providerRun("rotate", "openai-credits"); err == nil || !strings.Contains(out, "logged-in user") || len(g.writes()) != 0 {
		t.Fatalf("rotate must be refused too: %v %s", err, out)
	}
	if _, err := os.Stat(called); err == nil {
		t.Fatal("security ran for a separate home")
	}
}

func TestAIGatewayDoctorJudgesConfiguredProviderBind(t *testing.T) {
	home := t.TempDir()
	g := newProviderGateway(t, home, "")
	g.conns = []map[string]any{{"id": "c1", "provider": "openai", "name": "openai-credits", "authType": "apikey", "isActive": true, "testStatus": "active"}}
	run := func() (string, error) {
		out, diag, err := runDotForTest("ai", "gateway", "doctor")
		return out + diag, err
	}
	if out, err := run(); ErrorExitCode(err) != 1 || !strings.Contains(out, "could not read the bind address") {
		t.Fatalf("an unenrolled gateway must fail: %v %s", err, out)
	}
	g.enroll(t, home, "127.0.0.1")
	// The fixture home is not the account's own, so its service state stays
	// unread. TestProviderBindNeedsRunningService covers a running service.
	if out, err := run(); ErrorExitCode(err) != 1 || !strings.Contains(out, "not shown as running (state unavailable)") {
		t.Fatalf("a service not shown to run must fail: %v %s", err, out)
	}
	g.configure(t, home, g.url, "          shared: true\n")
	if out, err := run(); err != nil {
		t.Fatalf("shared: true must pass: %v %s", err, out)
	}
}

// Doctor exits 0 when an active connection only lacks credits, also when a
// combo starts on it, and 1 for any other failure of that connection.
func TestAIGatewayDoctorCreditExitCode(t *testing.T) {
	const credit = "Upstream reports the credit balance is too low for this key"
	for _, tc := range []struct {
		name, status, stored, fresh string
		test                        bool
		code                        int
	}{
		{"stored text", "error", credit, "", false, 0},
		{"stored exhausted", "credits_exhausted", "", "", false, 0},
		{"fresh text", "active", "", credit, true, 0},
		{"exhausted, fresh pass", "credits_exhausted", "", "", true, 0},
		{"stored other error", "error", "other-upstream", "", false, 1},
		{"fresh other error", "error", credit, "other-upstream", true, 1},
		{"banned, old credit text", "banned", credit, "", false, 1},
		{"expired, old credit text", "expired", credit, "", false, 1},
		{"invalid, old credit text", "invalid", credit, "", false, 1},
		{"failed, old credit text", "failed", credit, "", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newProviderGateway(t, t.TempDir(), "          shared: true\n")
			g.testError, g.testErrorID = tc.fresh, "a1"
			g.conns = []map[string]any{
				{"id": "o1", "provider": "openai", "name": "openai-credits", "authType": "apikey", "isActive": true, "testStatus": "active"},
				{"id": "a1", "provider": "anthropic", "name": "claude", "authType": "apikey", "isActive": true, "testStatus": tc.status, "lastError": tc.stored},
			}
			g.combos = []any{map[string]any{"id": "c1", "name": "cloud", "strategy": "priority", "models": []any{"anthropic/claude-x"}}}
			g.models = []any{map[string]any{"provider": "anthropic", "model": "claude-x", "fullModel": "anthropic/claude-x", "available": true}}
			args := []string{"ai", "gateway", "doctor"}
			if tc.test {
				args = append(args, "--test")
			}
			out, diag, err := runDotForTest(args...)
			out += diag
			if ErrorExitCode(err) != tc.code || !strings.Contains(out, "first target anthropic/claude-x") || strings.Contains(out, "undetermined") {
				t.Fatalf("want exit %d with a judged combo, got %v: %s", tc.code, err, out)
			}
			if strings.HasSuffix(tc.name, "old credit text") && !strings.Contains(out, "a1 has stored status "+tc.status) {
				t.Fatalf("the combo's first target must fail too: %s", out)
			}
			if strings.Contains(out, credit) || strings.Contains(out, "other-upstream") {
				t.Fatal("the gateway's error text was printed")
			}
		})
	}
}

func TestAIGatewayProviderRemoveCleanup(t *testing.T) {
	g := newProviderGateway(t, t.TempDir(), "")
	g.conns = []map[string]any{{"id": "a", "name": "openai-credits", "provider": "openai", "authType": "apikey"}}
	g.combos = []any{map[string]any{"id": "x", "name": "coding", "models": []any{map[string]any{"id": "first", "allowedConnectionIds": []string{"a", "b"}}}}}
	out, err := providerRun("remove", "openai-credits")
	if ErrorExitCode(err) != 1 {
		t.Fatalf("%v %s", err, out)
	}
	for _, want := range []string{"coding", "chat step 1", "gone", "dashboard", "backups"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s: %s", want, out)
		}
	}
}

func TestAIGatewayProviderRemoveRoute(t *testing.T) {
	home := t.TempDir()
	g := newProviderGateway(t, home, "")
	g.conns = []map[string]any{{"id": "a", "name": "openai-credits", "provider": "openai", "authType": "apikey"}, {"id": "b", "name": "peer\nname", "testStatus": "stored\tstatus", "lastError": "private-error", "provider": "openai", "isActive": true, "authType": "apikey", "priority": 1}}
	if err := json.Unmarshal([]byte(`[{"id":"x","name":"coding","models":[],"routes":{"embeddings":{"models":[{"id":"both","allowedConnectionIds":["a","b"]},{"id":"only","allowedConnectionIds":["a"]}]},"chat":{"models":[{"id":"mirror","connectionId":"a"}]}}}]`), &g.combos); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, home)
	for _, dry := range []bool{true, false} {
		args := []string{"remove", "openai-credits"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := providerRun(args...)
		if err != nil || strings.Contains(out, "mirror") || strings.Contains(out, "private-error") {
			t.Fatalf("%s %v", out, err)
		}
		for _, want := range []string{"embeddings step 1", "embeddings step 2", "b (peer name, openai, on, testStatus stored status)", "without a connection", "dashboard"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %s: %s", want, out)
			}
		}
		if dry && (len(g.writes()) != 0 || !maps.Equal(before, treeOf(t, home))) {
			t.Fatal("dry run wrote state")
		}
	}
}

func TestAIGatewayProviderRemoveLabel(t *testing.T) {
	for _, tc := range []struct {
		name, label string
		peer, want  bool
	}{
		{"absent", "", false, false}, {"unrelated", "anthropic", false, false}, {"shared", "openai", true, false}, {"last", "openai", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			g := newProviderGateway(t, home, "")
			g.conns = []map[string]any{{"id": "a", "name": "openai-credits", "provider": "openai", "authType": "apikey"}}
			if tc.peer {
				g.conns = append(g.conns, map[string]any{"id": "b", "name": "peer", "provider": "openai", "priority": 1})
			}
			file := filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml")
			data := "locations:\n  " + tc.label + ": Lab\n"
			if tc.label != "" {
				writeCLITestFile(t, file, data)
			}
			out, err := providerRun("remove", "openai-credits")
			if err != nil || strings.Contains(out, "dot ai models labels") != tc.want {
				t.Errorf("%v %s", err, out)
			}
			got, err := os.ReadFile(file)
			if tc.label == "" && !os.IsNotExist(err) || tc.label != "" && string(got) != data {
				t.Fatal("removal changed labels")
			}
		})
	}
}

func TestAIGatewayProviderRemoveControlID(t *testing.T) {
	g := newProviderGateway(t, t.TempDir(), "")
	g.conns = []map[string]any{{"id": "a", "name": "openai-credits", "provider": "openai", "authType": "apikey"}}
	id := "first\nline" + string(rune(27)) + "[31m"
	g.combos = []any{map[string]any{"id": "x", "name": "coding\ncombo", "models": []any{map[string]any{"id": id, "allowedConnectionIds": []string{"a", "b"}}}}}
	out, err := providerRun("remove", "openai-credits")
	if ErrorExitCode(err) != 1 || strings.Contains(out, "first") || strings.Contains(out, "coding\ncombo") || !strings.Contains(err.Error(), "coding combo chat step 1") {
		t.Fatal("expected sanitized cleanup error")
	}
}

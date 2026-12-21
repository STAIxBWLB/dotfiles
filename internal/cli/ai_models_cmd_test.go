package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAIModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("OPENCODE_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const secret = "synthetic-key-626"
	t.Setenv("DOT_TEST_MODEL_KEY", secret)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("missing configured key")
		}
		if n > 2 {
			http.Error(w, secret, http.StatusBadGateway)
			return
		}
		w.Header().Set("X-Omniroute-Provider", fmt.Sprintf("backend-%d", n))
		fmt.Fprint(w, `{"model":"deepseek-v4.1-flash"}`)
	}))
	defer server.Close()
	setEndpoint := func(base string) {
		config := fmt.Sprintf(`{"model":"proxy/choice","provider":{"proxy":{"options":{"baseURL":%q,"apiKey":"{env:DOT_TEST_MODEL_KEY}"},"models":{"choice":{"id":"coding","name":"Qwen chain"}}}}}`, base)
		writeCLITestFile(t, filepath.Join(home, ".config", "opencode", "opencode.json"), config)
	}
	setEndpoint(server.URL + "/v1")
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml"), "locations:\n  backend-1: Test lab\n")
	run := func(args ...string) string {
		t.Helper()
		out, diagnostics, err := runDotForTest(append([]string{"ai", "models"}, args...)...)
		if strings.Contains(out+diagnostics+fmt.Sprint(err), secret) {
			t.Fatal("key escaped through output or error")
		}
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := treeOf(t, home)
	for _, args := range [][]string{nil, {"--probe", "--dry-run"}, {"--history"}} {
		if out := run(args...); !strings.Contains(out, "not-probed") || !strings.Contains(out, "coding") {
			t.Fatalf("offline inventory: %s", out)
		}
	}
	if calls.Load() != 0 || !reflect.DeepEqual(before, treeOf(t, home)) {
		t.Fatal("offline run probed or wrote files")
	}
	var report struct {
		Schema string
		Agents []struct {
			Agent, Endpoint, Status, Label, Provider, Location string
			Resolved                                           string `json:"resolved_model"`
		}
		Changes []any
	}
	out := run("--probe", "--json")
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.Schema != "dot.ai.models/v1" || report.Changes == nil || len(report.Agents) != 1 {
		t.Fatalf("invalid models JSON: %s (%v)", out, err)
	}
	row := report.Agents[0]
	if row.Agent != "opencode" || row.Endpoint != server.URL || row.Location != "Test lab" || row.Provider != "backend-1" || row.Label != "Qwen chain" || row.Status != "label-mismatch" || row.Resolved != "deepseek-v4.1-flash" {
		t.Fatalf("unexpected observation: %+v", row)
	}
	for _, args := range [][]string{{"--probe"}, {"--history"}} {
		out := run(args...)
		if !strings.Contains(out, "opencode  gateway provider changed") || strings.Contains(out, "backend-1") ||
			strings.Contains(out, "backend-2") || !strings.Contains(out, "location was Test lab, now unmapped") {
			t.Fatalf("provider or location change missing: %s", out)
		}
	}
	var history struct {
		History []struct{ Field, Was, Now string }
	}
	if err := json.Unmarshal([]byte(run("--history", "--json")), &history); err != nil || len(history.History) != 2 || history.History[0].Field != "provider" ||
		history.History[0].Was != "backend-1" || history.History[0].Now != "backend-2" || history.History[1].Now != "unmapped" {
		t.Fatalf("invalid JSON history: %v %v", history, err)
	}
	if out := run("--probe", "--json"); !strings.Contains(out, "unreachable") {
		t.Fatalf("failed request: %s", out)
	}
	setEndpoint("https://example.invalid/v1")
	if out := run(); !strings.Contains(out, "was "+server.URL+", now https://example.invalid") || !strings.Contains(out, "deepseek-v4.1-flash") {
		t.Fatalf("offline change: %s", out)
	}
	if calls.Load() != 3 {
		t.Fatalf("got %d requests", calls.Load())
	}
	raw, err := os.ReadFile(filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json"))
	if err != nil || strings.Contains(string(raw), secret) {
		t.Fatalf("missing or unsafe state (%v)", err)
	}
}

func TestAIModelsUsageAndDiagnostics(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DOTFILES_HOME", "")
	qwen := t.TempDir()
	t.Setenv("QWEN_HOME", qwen)
	for _, name := range []string{"PI_CODING_AGENT_DIR", "JCODE_HOME", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if _, _, err := runDotForTest("ai", "models", "--timeout", "0s"); err == nil || !strings.Contains(err.Error(), "--timeout") {
		t.Fatalf("invalid timeout accepted: %v", err)
	}
	writeCLITestFile(t, filepath.Join(qwen, "settings.json"), "{bad-input")
	out, diag, err := runDotForTest("ai", "models", "--json")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(diag, filepath.Join(qwen, "settings.json")) || strings.Contains(diag, "bad-input") {
		t.Fatalf("expected safe config warning and usable JSON: %s %s %v", out, diag, err)
	}
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml"), "locations: [broken")
	out, diag, err = runDotForTest("ai", "models", "--json")
	if err != nil || !json.Valid([]byte(out)) || strings.Count(diag, "ai-locations.yaml") != 1 {
		t.Fatalf("expected exactly one map warning: %s %s %v", out, diag, err)
	}
	writeCLITestFile(t, filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json"), "broken")
	if _, _, err := runDotForTest("ai", "models", "--probe"); err == nil || !strings.Contains(err.Error(), "models.json") {
		t.Fatalf("bad state must stop before probes: %v", err)
	}
}

func TestAIModelsMissingJcodeEnvFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	for _, name := range []string{"DOTFILES_HOME", "QWEN_HOME", "PI_CODING_AGENT_DIR", "JCODE_HOME", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	const name = "DOT_TEST_MISSING_JCODE_KEY"
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	writeCLITestFile(t, filepath.Join(home, ".jcode", "config.toml"), fmt.Sprintf(`[provider]
default_provider = "lab"
default_model = "coding"
[providers.lab]
base_url = %q
api_key_env = %q
env_file = "lab.env"
`, srv.URL, name))
	// The path supplied by Discover is missing. Never search a different
	// config directory for a file of the same name.
	writeCLITestFile(t, filepath.Join(home, ".jcode", "config", "jcode", "lab.env"), name+"=unrelated-key\n")
	out, diag, err := runDotForTest("ai", "models", "--probe", "--json")
	if err != nil || calls.Load() != 0 || !strings.Contains(out, `"status":"auth-missing"`) || strings.Contains(out+diag, "unrelated-key") {
		t.Fatalf("missing jcode env_file must report auth-missing without a request (calls %d)", calls.Load())
	}
}

func TestAIModelsDiscoveryToProbe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOTFILES_HOME", t.TempDir())
	for _, name := range []string{"QWEN_HOME", "PI_CODING_AGENT_DIR", "JCODE_HOME", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, t.TempDir())
	}
	const key = "test-only-shared-key"
	for _, name := range []string{"QWEN_TEST_KEY", "JCODE_TEST_KEY"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PI_TEST_KEY", key)
	t.Setenv("OPENCODE_TEST_KEY", key)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("did not resolve fixture key")
		}
		w.Header().Set("X-Omniroute-Provider", "fixture-provider")
		fmt.Fprint(w, `{"model":"deepseek-v4.1-flash"}`)
	}))
	defer srv.Close()
	// Keep the discovery fixtures untouched. Give all four agents the same
	// local route so a single request must produce four observations.
	baseURL := regexp.MustCompile(`https?://[^/"'\s]+`)
	for _, rel := range []string{".qwen/settings.json", ".jcode/config.toml", ".pi/agent/settings.json", ".pi/agent/models.json", ".config/opencode/opencode.json"} {
		data, err := os.ReadFile(filepath.Join("..", "aimodels", "testdata", "home", rel))
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ReplaceAll(string(data), "vendor/coding-x", "coding")
		body = baseURL.ReplaceAllString(body, srv.URL)
		if strings.Contains(body, ".gateway.test") {
			t.Fatal("fixture route was not redirected to the test server")
		}
		writeCLITestFile(t, filepath.Join(home, rel), body)
	}
	writeCLITestFile(t, filepath.Join(home, ".qwen", ".env"), "QWEN_TEST_KEY="+key+"\n")
	jcodeEnv := filepath.Join(home, ".config", "jcode", "lab.env")
	if runtime.GOOS == "darwin" {
		jcodeEnv = filepath.Join(home, "Library", "Application Support", "jcode", "lab.env")
	}
	writeCLITestFile(t, jcodeEnv, "JCODE_TEST_KEY="+key+"\n")
	before := treeOf(t, home)
	out, diag, err := runDotForTest("--home", home, "ai", "models", "--probe")
	if strings.Contains(out+diag+fmt.Sprint(err), key) {
		t.Fatal("credential in output")
	}
	if err != nil || calls.Load() != 1 || strings.Count(out, "does not name deepseek-v4.1-flash") != 4 || strings.Contains(out, "fixture-provider") {
		t.Fatalf("four-agent probe (%d requests): %s %s %v", calls.Load(), out, diag, err)
	}
	for _, agent := range []string{"qwen", "pi", "jcode", "opencode"} {
		row := regexp.MustCompile(`(?m)^` + agent + `[ ]+coding[ ]+deepseek-v4.1-flash[ ]+.*label-mismatch$`)
		if len(row.FindAllString(out, -1)) != 1 {
			t.Errorf("expected one mismatch row for %s", agent)
		}
	}
	offline, diag, err := runDotForTest("--home", home, "ai", "models", "--json")
	if strings.Contains(offline+diag+fmt.Sprint(err), key) {
		t.Fatal("credential in offline output")
	}
	var report struct {
		Agents []struct{ Agent, Provider string }
	}
	if err != nil || json.Unmarshal([]byte(offline), &report) != nil || len(report.Agents) != 4 || calls.Load() != 1 {
		t.Fatal("expected four cached observations without another request")
	}
	for i, agent := range []string{"qwen", "pi", "jcode", "opencode"} {
		if report.Agents[i].Agent != agent || report.Agents[i].Provider != "fixture-provider" {
			t.Errorf("missing cached provider for %s", agent)
		}
	}
	after := treeOf(t, home)
	statePath := filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json")
	if after[statePath] == "" || strings.Contains(after[statePath], key) {
		t.Fatal("missing or unsafe probe state")
	}
	delete(after, statePath)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("probe wrote outside its state file")
	}
}

func TestAIModelLabelsCommands(t *testing.T) {
	selected, caller, xdg := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", caller)
	t.Setenv("DOTFILES_HOME", selected)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
	}))
	defer server.Close()
	writeCLITestFile(t, filepath.Join(selected, ".config", "opencode", "opencode.json"),
		fmt.Sprintf(`{"model":"proxy/choice","provider":{"proxy":{"options":{"baseURL":%q,"apiKey":"synthetic-secret-663"},"models":{"choice":{"id":"coding"}}}}}`, server.URL+"/v1"))
	xdgMap := filepath.Join(xdg, "dotfiles", "ai-locations.yaml")
	writeCLITestFile(t, xdgMap, "locations: {sentinel: From caller}\n")
	run := func(args ...string) string {
		t.Helper()
		out, diag, err := runDotForTest(append([]string{"ai", "models", "labels"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v (%s)", args, err, diag)
		}
		if strings.Contains(out+diag, "synthetic-secret-663") {
			t.Fatal("credential reached CLI output")
		}
		return out
	}
	if out := run("list"); !strings.Contains(out, "Unlabelled agents: 1") || strings.Contains(out, "sentinel") {
		t.Fatalf("initial list: %s", out)
	}
	if out := run("set", server.URL, "--location", "Test lab"); !strings.Contains(out, "opencode: started") {
		t.Fatalf("set receipt: %s", out)
	}
	run("set", "unused-key", "--name", "Later")
	out := run("list", "--json")
	for _, fragment := range []string{`"schema":"dot.ai.models.labels/v1"`, `"agents":["opencode"]`, `"unused":true`, `"unlabelled":0`} {
		if !strings.Contains(out, fragment) {
			t.Errorf("list missing %s: %s", fragment, out)
		}
	}
	before := treeOf(t, selected)
	if out := run("adopt", "--dry-run"); !strings.Contains(out, "no observation") {
		t.Fatalf("adopt receipt: %s", out)
	}
	if !reflect.DeepEqual(before, treeOf(t, selected)) || calls.Load() != 0 {
		t.Fatal("label command contacted server or dry-run changed files")
	}
	if out := run("unset", server.URL); !strings.Contains(out, "opencode: stopped") {
		t.Fatalf("unset receipt: %s", out)
	}
	if data, err := os.ReadFile(xdgMap); err != nil || string(data) != "locations: {sentinel: From caller}\n" {
		t.Fatalf("ambient map changed: %v", err)
	}
}

func TestAIModelNamesCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOTFILES_HOME", home)
	const key, header, private = "fixture-auth-token", "fixture-header", "fixture-unknown-field"
	config := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	data := fmt.Sprintf(`{"provider":{"p":{"options":{"apiKey":%q,"headers":{"X-Test":%q}},
		"models":{"model":{"name":"Old","unknown":%q},"manual":{"name":"Manual"}}}}}`, key, header, private)
	writeCLITestFile(t, config, data)
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml"), "locations: {model: {name: Wanted}}")
	run := func(code int, args ...string) string {
		t.Helper()
		out, diag, err := runDotForTest(append([]string{"ai", "models", "names"}, args...)...)
		if ErrorExitCode(err) != code {
			t.Fatalf("names %v: exit %d, want %d (%v)", args, ErrorExitCode(err), code, err)
		}
		for _, secret := range []string{key, header, private} {
			if strings.Contains(out+diag+fmt.Sprint(err), secret) {
				t.Fatal("name command disclosed private config data")
			}
		}
		return out + diag
	}
	if out := run(1, "--check", "--json"); !strings.Contains(out, `"status":"name-mismatch"`) {
		t.Fatalf("missing JSON mismatch: %s", out)
	}
	before := treeOf(t, home)
	if out := run(0, "--apply", "--dry-run"); !strings.Contains(out, "Old -> Wanted") || !reflect.DeepEqual(before, treeOf(t, home)) {
		t.Fatalf("dry run did not preserve fixture: %s", out)
	}
	if out := run(0, "--apply"); !strings.Contains(out, "next launch") || !strings.Contains(out, ".bak-") {
		t.Fatalf("missing apply receipt: %s", out)
	}
	if out := run(0, "--check"); !strings.Contains(out, "not-managed") || !strings.Contains(out, "ok") {
		t.Fatalf("check report: %s", out)
	}
	run(2, "--apply", "--check")
	run(2, "--json", "--apply")
	writeCLITestFile(t, config, fmt.Sprintf(`{"provider":{"p":{"options":{"apiKey":%q,"headers":{"X-Test":%q}}, "models":{%q:`, key, header, private))
	if out := run(1, "--apply"); !strings.Contains(out, "did not parse") {
		t.Fatalf("missing malformed-config refusal: %s", out)
	}
}

func TestAIModelProvidersCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := filepath.Join(home, ".config", "opencode")
	path := filepath.Join(dir, "opencode.jsonc")
	const secret, header, pluginContents = "fixture-credential", "fixture-header", "fixture-plugin-source"
	writeCLITestFile(t, path, fmt.Sprintf(`{"provider":{"old":{"options":{"baseURL":"https://lab.invalid/v1","apiKey":%q,"headers":{"X-Test":%q}}}},"model":"old/item"}`, secret, header))
	writeCLITestFile(t, filepath.Join(dir, "plugins", "match.ts"), "export const literal = 'old'; // "+pluginContents)
	markdown := map[string]string{
		filepath.Join(dir, "agent", "draft.md"):    "---\nmodel: old/fixture-markdown-model\n---\nAgent text.\n",
		filepath.Join(dir, "command", "review.md"): "---\nmodel: old/review\n---\nCommand text.\n",
		filepath.Join(dir, "command", "body.md"):   "old/body only\n",
	}
	for path, data := range markdown {
		writeCLITestFile(t, path, data)
	}
	linkTarget := filepath.Join(t.TempDir(), "external.ts")
	writeCLITestFile(t, linkTarget, "old // "+pluginContents)
	linkRoot := filepath.Join(dir, "plugin")
	if err := os.Symlink(filepath.Dir(linkTarget), linkRoot); err != nil {
		t.Fatal(err)
	}
	markdownTarget := filepath.Join(t.TempDir(), "external-agent.md")
	writeCLITestFile(t, markdownTarget, "---\nmodel: old/fixture-markdown-model\n---\n")
	if err := os.Symlink(markdownTarget, filepath.Join(dir, "command", "linked.md")); err != nil {
		t.Fatal(err)
	}
	const linkNotice = "plugin: symlink, not scanned. Check it by hand."
	const markdownLinkNotice = "linked.md: symlink, not scanned. Check it by hand."

	run := func(code int, args ...string) string {
		t.Helper()
		out, diag, err := runDotForTest(append([]string{"ai", "models", "providers"}, args...)...)
		if ErrorExitCode(err) != code {
			t.Fatalf("providers %v: exit %d, want %d (%v)", args, ErrorExitCode(err), code, err)
		}
		for _, value := range []string{secret, header, pluginContents, "fixture-markdown-model"} {
			if strings.Contains(out+diag+fmt.Sprint(err), value) {
				t.Fatal("provider command disclosed private config or plugin data")
			}
		}
		if err != nil {
			return out + diag + err.Error()
		}
		return out + diag
	}
	if out := run(0, "show", "opencode", "old", "--json"); !json.Valid([]byte(out)) || !strings.Contains(out, `"lines":[1]`) ||
		!strings.Contains(out, `"unscanned_symlink":true`) || !strings.Contains(out, `"markdown":[`) ||
		!strings.Contains(out, `"field":"model"`) || strings.Contains(out, "external.ts") || strings.Contains(out, "body.md") {
		t.Fatalf("provider JSON: %s", out)
	}
	if out := run(0, "show", "opencode"); !strings.Contains(out, "old/item") || !strings.Contains(out, "match.ts") ||
		!strings.Contains(out, linkNotice) || !strings.Contains(out, "draft.md (model)") ||
		!strings.Contains(out, "review.md (model)") || !strings.Contains(out, markdownLinkNotice) || strings.Contains(out, "body.md") {
		t.Fatalf("provider table: %s", out)
	}
	if out := run(2, "show", "pi"); !strings.Contains(out, "OpenCode only") {
		t.Fatalf("agent validation: %s", out)
	}
	run(2, "rename", "opencode", "old")
	before := treeOf(t, home)
	if out := run(0, "rename", "opencode", "old", "new", "--dry-run"); !strings.Contains(out, "old/item -> new/item") ||
		!reflect.DeepEqual(before, treeOf(t, home)) {
		t.Fatalf("preview: %s", out)
	}
	out := run(0, "rename", "opencode", "old", "new", "--name", "New")
	_, manual, found := strings.Cut(out, "Update by hand")
	if !strings.Contains(out, "next launch") || !strings.Contains(out, ".bak-") || !found ||
		!strings.Contains(manual, "lines 1") || !strings.Contains(manual, linkNotice) ||
		!strings.Contains(manual, "draft.md (model)") || !strings.Contains(manual, "review.md (model)") ||
		!strings.Contains(manual, markdownLinkNotice) || strings.Contains(manual, "body.md") {
		t.Fatalf("rename receipt: %s", out)
	}
	for path, want := range markdown {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("rename changed Markdown %s: %v", path, err)
		}
	}
	if out := run(0, "rename", "opencode", "old", "new"); !strings.Contains(out, "absent") {
		t.Fatalf("rerun: %s", out)
	}
	run(1, "rename", "opencode", "new", "new")
	writeCLITestFile(t, path, `{"providers":{}}`)
	if out := run(1, "rename", "opencode", "new", "next"); !strings.Contains(out, "V1") || !strings.Contains(out, path) {
		t.Fatalf("expected V2 refusal: %s", out)
	}
}

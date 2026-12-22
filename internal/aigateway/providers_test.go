package aigateway

import (
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

const creditError = "Upstream reports the credit balance is too low for this key"

func providerFixture(t *testing.T, conns string) (routeFixture, func() (Report, error)) {
	t.Helper()
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), conns, 0600)
	put(t, filepath.Join(f.dir, "settings.json"), `{"modalityBridgeVisionEnabled":false,"modalityBridgeAudioEnabled":false}`, 0600)
	put(t, filepath.Join(f.home, "key"), providerSecret+"\n", 0600)
	f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key"}}
	loopback := true
	u, err := url.Parse(f.t.Entry.URL)
	if err != nil {
		t.Fatal(err)
	}
	return f, func() (Report, error) {
		return Report{RunsHere: true, Listen: u.Hostname(), BindLoopback: &loopback, port: u.Port(), Service: "running"}, nil
	}
}

// stateFiles joins every file dot wrote under the fixture home.
func stateFiles(t *testing.T, f routeFixture) string {
	t.Helper()
	var all strings.Builder
	root := filepath.Join(f.home, ".local")
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return ""
	}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			all.WriteString(path + load(t, path))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return all.String()
}

func TestProviderLabelKeysCoverAllowlist(t *testing.T) {
	if !slices.Equal(slices.Sorted(maps.Keys(providerLabelKeys)), config.CloudProviders) {
		t.Fatal("every registered provider needs exactly one label key")
	}
}

func TestProviderAddRotateRemove(t *testing.T) {
	f, status := providerFixture(t, `[]`)
	res, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := res.After.(ProviderConnection)
	if !after.Active || !after.KeyPresent || after.AuthType != "apikey" || res.Test != "ok" {
		t.Fatalf("add must test, then read back: %+v", res)
	}
	if !strings.Contains(load(t, filepath.Join(f.dir, "connections.json")), providerSecret) {
		t.Fatal("the gateway must receive the key")
	}
	if _, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false); err == nil || !strings.Contains(err.Error(), "provider rotate") {
		t.Fatalf("an existing name must point at rotate: %v", err)
	}
	put(t, filepath.Join(f.home, "key"), providerSecret+"-2", 0600)
	if _, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(load(t, filepath.Join(f.dir, "connections.json")), providerSecret+"-2") {
		t.Fatal("rotate must send the new key")
	}
	put(t, filepath.Join(f.dir, "frozen"), "", 0600)
	if _, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false); err == nil || !strings.Contains(err.Error(), "still on the gateway") {
		t.Fatalf("a delete that kept the connection must fail: %v", err)
	}
	if err := os.Remove(filepath.Join(f.dir, "frozen")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false); err != nil {
		t.Fatal(err)
	}
	if got := load(t, filepath.Join(f.dir, "connections.json")); got != "[]" {
		t.Fatalf("remove must delete the connection: %s", got)
	}
	if strings.Contains(stateFiles(t, f)+f.requests(t), providerSecret) {
		t.Fatal("the key reached a dot file or a URL")
	}
}

func TestProviderAddReportsReusedKey(t *testing.T) {
	f, status := providerFixture(t, `[{"id":"old1","provider":"anthropic","name":"earlier","authType":"apikey","isActive":true,"apiKey":"`+providerSecret+`","lastError":"upstream text"}]`)
	res, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "reused") || !strings.Contains(res.Notes[0], "earlier") {
		t.Fatalf("the reused connection and its earlier name must be reported: %v", res.Notes)
	}
	snapshot := load(t, res.Snapshot)
	if !strings.Contains(snapshot, "earlier") || strings.Contains(snapshot, providerSecret) || strings.Contains(snapshot, "upstream text") || strings.Contains(snapshot, "apiKey") {
		t.Fatalf("the snapshot holds the earlier name and no credential or error text: %s", snapshot)
	}
}

func TestProviderWritesSurviveBodyEcho(t *testing.T) {
	for _, code := range []string{"400", "500"} {
		f, status := providerFixture(t, `[]`)
		put(t, filepath.Join(f.dir, "echo-status"), code, 0600)
		_, addErr := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
		put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`, 0600)
		_, rotateErr := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
		for _, err := range []error{addErr, rotateErr} {
			if err == nil || strings.Contains(err.Error(), providerSecret) || !strings.Contains(err.Error(), code) {
				t.Fatalf("HTTP %s must fail without the echoed body: %v", code, err)
			}
		}
		if strings.Contains(stateFiles(t, f), providerSecret) {
			t.Fatal("the key reached a dot file")
		}
	}
}

func TestProviderWritesNeedAdminScopeBeforeKey(t *testing.T) {
	f, status := providerFixture(t, `[]`)
	put(t, filepath.Join(f.dir, "scope-refused"), "", 0600)
	if err := os.Remove(filepath.Join(f.home, "key")); err != nil {
		t.Fatal(err)
	}
	_, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
	if err == nil || !strings.Contains(err.Error(), "admin scope") || strings.Contains(f.requests(t), "POST") || stateFiles(t, f) != "" {
		t.Fatalf("a refused scope must name admin and write nothing: %v", err)
	}
}

func TestProviderDryRunWritesNothingAndReadsNoKey(t *testing.T) {
	f, status := providerFixture(t, `[]`)
	if err := os.Remove(filepath.Join(f.home, "key")); err != nil {
		t.Fatal(err)
	}
	if res, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, true); err != nil || len(res.Plan) != 2 {
		t.Fatalf("a dry run must not need the key: %v", err)
	}
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`, 0600)
	if _, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.ProviderRemove(t.Context(), f.t, "credits", true); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"POST", "PATCH", "DELETE"} {
		if strings.Contains(f.requests(t), method) {
			t.Fatalf("a dry run sent a write: %s", f.requests(t))
		}
	}
	if stateFiles(t, f) != "" {
		t.Fatal("a dry run wrote a file")
	}
}

func TestProviderFailedTests(t *testing.T) {
	for text, want := range map[string]string{creditError: "out of credits", "wrong key upstream-detail": "failed the gateway's test"} {
		f, status := providerFixture(t, `[]`)
		put(t, filepath.Join(f.dir, "error-text-new1"), text, 0600)
		_, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "inactive") || strings.Contains(err.Error(), text) {
			t.Fatalf("%s: want %q without the gateway text: %v", text, want, err)
		}
	}
}

func TestProviderRotateRefusesUnprovenBind(t *testing.T) {
	const conns = `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`
	outside := false
	for name, tc := range map[string]struct {
		url    string
		report Report
		want   string
	}{
		"remote":     {"https://gateway.example/v1", Report{}, "URL is not loopback"},
		"unenrolled": {"", Report{}, "could not read the bind address"},
		"wildcard":   {"", Report{Listen: "0.0.0.0", BindLoopback: &outside}, "bound to 0.0.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := providerFixture(t, conns)
			if tc.url != "" {
				f.t.Entry.URL = tc.url
			}
			put(t, filepath.Join(f.dir, "requests.log"), "", 0600)
			// A read of the key source would now fail with its own message.
			if err := os.Remove(filepath.Join(f.home, "key")); err != nil {
				t.Fatal(err)
			}
			status := func() (Report, error) { return tc.report, nil }
			_, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "shared: true") || f.requests(t) != "" {
				t.Fatalf("rotate must refuse before the key and any request: %v", err)
			}
			if tc.url != "" {
				return
			}
			put(t, filepath.Join(f.home, "key"), providerSecret, 0600)
			f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key", Shared: true}}
			if _, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false); err != nil {
				t.Fatalf("shared: true must go on: %v", err)
			}
		})
	}
}

func TestProviderAddSharedReachesRemoteGateway(t *testing.T) {
	f, _ := providerFixture(t, `[]`)
	address := strings.TrimPrefix(strings.TrimSuffix(f.t.Entry.URL, "/v1"), "http://")
	f.m.mgmtClient = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}}
	f.t.Entry.URL, f.t.Entry.AllowHTTP = "http://gateway.example/v1", true
	unread := func() (Report, error) { t.Error("no status report is needed"); return Report{}, nil }
	if _, err := f.m.ProviderAdd(t.Context(), f.t, "credits", unread, false); err == nil || !strings.Contains(err.Error(), "URL is not loopback") || stateFiles(t, f) != "" {
		t.Fatalf("a remote gateway needs shared: true: %v", err)
	}
	f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key", Shared: true}}
	if _, err := f.m.ProviderAdd(t.Context(), f.t, "credits", unread, false); err != nil {
		t.Fatalf("shared: true must go on: %v", err)
	}
}

func TestProviderBindProblem(t *testing.T) {
	yes, no := true, false
	local := config.GatewayConfig{URL: "http://127.0.0.1:20128/v1"}
	for _, tc := range []struct {
		entry config.GatewayConfig
		r     Report
		want  string
	}{
		{config.GatewayConfig{URL: "https://gateway.example/v1"}, Report{}, "URL is not loopback"},
		{local, Report{}, "could not read the bind address"},
		{local, Report{Listen: "0.0.0.0", BindLoopback: &no}, "bound to 0.0.0.0"},
		{local, Report{BindLoopback: &no}, "empty or cannot be parsed"},
		{local, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, ""},
		{local, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "stopped"}, "is running (status stopped)"},
		{local, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "unavailable"}, "is running (status unavailable)"},
		{config.GatewayConfig{URL: "http://[::1]:20128/v1"}, Report{Listen: "::1", BindLoopback: &yes, port: "20128", Service: "running"}, ""},
		{config.GatewayConfig{URL: "http://127.0.0.1:20138/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128"}, "different listener than the service enrolled on this machine, which listens on 127.0.0.1:20128"},
		{config.GatewayConfig{URL: "http://127.0.0.1/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128"}, "different listener"},
		{config.GatewayConfig{URL: "http://127.0.0.1/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "80", Service: "running"}, ""},
		{config.GatewayConfig{URL: "https://127.0.0.1/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "443", Service: "running"}, ""},
		{config.GatewayConfig{URL: "http://127.0.0.2:20128/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128"}, "different listener"},
		{config.GatewayConfig{URL: "http://localhost:20128/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, ""},
		{config.GatewayConfig{URL: "http://localhost:20138/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128"}, "different listener"},
		{config.GatewayConfig{URL: "http://localhost:20128/v1"}, Report{Listen: "0.0.0.0", BindLoopback: &no, port: "20128"}, "bound to 0.0.0.0"},
	} {
		if got := providerBindProblem(tc.entry, tc.r); !strings.Contains(got, tc.want) || tc.want == "" && got != "" {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestComboSetRefusesCloudTargetOnPrem(t *testing.T) {
	const conns = `[{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true},{"id":"conn1","provider":"gpu1","isActive":true}]`
	const settings = `{"modelAliases":{"smart":"anthropic/claude-x"},"wildcardAliases":[{"pattern":"team-*","target":"openai/gpt-x"}]}`
	for _, target := range []string{"anthropic/claude-x", "openai/gpt-x", "gpt-9", "claude-new", "smart", "team-a", "combo:cloud", "cloud"} {
		f, _ := providerFixture(t, conns)
		f.t.Entry.OnpremCombos = []string{"coding"}
		put(t, filepath.Join(f.dir, "settings.json"), settings, 0600)
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen"]},{"id":"c2","name":"cloud","models":["anthropic/claude-x"]}]`, 0600)
		_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"g1/qwen", target}, false)
		if err == nil || !strings.Contains(err.Error(), "onprem_combos") {
			t.Errorf("%s must be refused: %v", target, err)
		}
		if strings.Contains(f.requests(t), "PATCH") || stateFiles(t, f) != "" {
			t.Errorf("%s: the refusal must come before any snapshot or write", target)
		}
	}
	f, _ := providerFixture(t, conns)
	f.t.Entry.OnpremCombos = []string{"coding"}
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen","combo:inner"]},{"id":"c2","name":"inner","models":["g1/qwen"]},{"id":"c3","name":"cloud","models":["g1/qwen"]}]`, 0600)
	if _, err := f.m.ComboSet(t.Context(), f.t, "inner", []string{"anthropic/claude-x"}, false); err == nil || !strings.Contains(err.Error(), "combo coding is in onprem_combos") {
		t.Errorf("a combo an on-premises combo reaches must be guarded: %v", err)
	}
	// A stored bare name counts as a reference too.
	refs := load(t, filepath.Join(f.dir, "combos.json"))
	put(t, filepath.Join(f.dir, "combos.json"), strings.Replace(refs, "combo:inner", "inner", 1), 0600)
	if _, err := f.m.ComboSet(t.Context(), f.t, "inner", []string{"anthropic/claude-x"}, false); err == nil || !strings.Contains(err.Error(), "combo coding is in onprem_combos") {
		t.Errorf("a bare reference must be guarded: %v", err)
	}
	put(t, filepath.Join(f.dir, "combos.json"), refs, 0600)
	if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"g2/qwen"}, false); err != nil {
		t.Errorf("a node target must pass: %v", err)
	}
	if _, err := f.m.ComboSet(t.Context(), f.t, "cloud", []string{"anthropic/claude-x"}, false); err != nil {
		t.Errorf("a combo outside onprem_combos may go to the cloud: %v", err)
	}
}

// The aliases and stripped prefixes here follow the pinned release's routing,
// and doctor and combo set judge the same target.
func TestOnPremGuardFollowsAliasRouting(t *testing.T) {
	const wild = `"wildcardAliases":[{"pattern":"team-a*","target":"g1/qwen"},{"pattern":"team-?","target":"openai/gpt-4o"},{"pattern":"tie-a*","target":"openai/gpt-4o"},{"pattern":"tie-*b","target":"g1/qwen"},{"pattern":"eit-*b","target":"g1/qwen"},{"pattern":"eit-a*","target":"openai/gpt-4o"}]`
	const alias = `"modelAliases":{"smart":"openai/gpt-4o","safe":"g1/qwen","qwen":"openai/gpt-4o"}`
	for _, tc := range []struct {
		name, settings, target string
		cloud                  bool
		db                     string
	}{
		{"one-character pattern beats a longer star", wild, "team-a", true, ""},
		{"star pattern where only it matches", wild, "team-ab", false, ""},
		{"first of two equal patterns, cloud", wild, "tie-ab", true, ""},
		{"first of two equal patterns, node", wild, "eit-ab", false, ""},
		{"stripped prefix, cloud alias", alias + `,"stripModelPrefix":true`, "legacy/smart", true, ""},
		{"stripped prefix, cloud model", alias + `,"stripModelPrefix":true`, "legacy/openai/gpt-4o", true, ""},
		{"stripped prefix, node alias", alias + `,"stripModelPrefix":true`, "legacy/safe", false, ""},
		{"node prefix is matched before stripping", alias + `,"stripModelPrefix":true`, "g2/qwen", false, ""},
		{"node ID is matched before stripping", alias + `,"stripModelPrefix":true`, "gpu2/qwen", false, ""},
		{"stripping off", alias, "legacy/smart", false, ""},
		{"database alias, cloud", `"x":0`, "team-fast", true, `{"team-fast":"openai/gpt-4o"}`},
		{"database alias, node", `"x":0`, "gpt-safe", false, `{"gpt-safe":"g1/qwen"}`},
		{"database alias beats a wildcard", `"wildcardAliases":[{"pattern":"*","target":"g1/qwen"}]`, "team-fast", true, `{"team-fast":"openai/gpt-4o"}`},
		{"settings beat the database", `"modelAliases":{"team-fast":"g1/qwen"}`, "team-fast", false, `{"team-fast":"openai/gpt-4o"}`},
		{"modelAliases key as a pattern", `"modelAliases":{"TeamFast":"openai/gpt-4o"},"wildcardAliases":[{"pattern":"*","target":"g1/qwen"}]`, "teamfast", true, ""},
		{"database key as a pattern", `"wildcardAliases":[{"pattern":"*","target":"g1/qwen"}]`, "teamfast", true, `{"TeamFast":"openai/gpt-4o"}`},
		{"last value of a repeated pattern, cloud", `"wildcardAliases":[{"pattern":"t-*","target":"g1/qwen"},{"pattern":"t-*","target":"openai/gpt-4o"}]`, "t-a", true, ""},
		{"last value of a repeated pattern, node", `"wildcardAliases":[{"pattern":"t-*","target":"openai/gpt-4o"},{"pattern":"t-*","target":"g1/qwen"}]`, "t-a", false, ""},
		{"a repeated pattern keeps its place", `"wildcardAliases":[{"pattern":"tie-a*","target":"g1/qwen"},{"pattern":"tie-*b","target":"g1/qwen"},{"pattern":"tie-a*","target":"openai/gpt-4o"}]`, "tie-ab", true, ""},
		{"a tie inside one object counts as cloud", `"modelAliases":{"tie-a*":"g1/qwen","tie-*b":"openai/gpt-4o"}`, "tie-ab", true, ""},
		{"a pattern target without a provider is ignored", `"wildcardAliases":[{"pattern":"gpt-*","target":"qwen"}]`, "gpt-9", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := providerFixture(t, `[{"id":"conn1","provider":"gpu1","isActive":true},{"id":"conn2","provider":"gpu2","isActive":true}]`)
			f.t.Entry.Providers = nil
			f.t.Entry.OnpremCombos = []string{"coding"}
			put(t, filepath.Join(f.dir, "settings.json"), `{`+tc.settings+`}`, 0600)
			if tc.db != "" {
				put(t, filepath.Join(f.dir, "aliases.json"), tc.db, 0600)
			}
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen"]}]`, 0600)
			_, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"g1/qwen", tc.target}, true)
			if refused := err != nil && strings.Contains(err.Error(), "onprem_combos"); refused != tc.cloud || !tc.cloud && err != nil {
				t.Errorf("combo set: cloud %v, got %v", tc.cloud, err)
			}
			put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen","`+tc.target+`"]}]`, 0600)
			if got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{}), "onprem"); (len(got) == 1) != tc.cloud {
				t.Errorf("doctor: cloud %v, got %+v", tc.cloud, got)
			}
		})
	}
}

// An unreadable alias map must not pass for an empty one.
func TestOnPremGuardNeedsAliases(t *testing.T) {
	f, _ := providerFixture(t, `[{"id":"conn1","provider":"gpu1","isActive":true}]`)
	f.t.Entry.Providers = nil
	f.t.Entry.OnpremCombos = []string{"coding"}
	put(t, filepath.Join(f.dir, "aliases.json"), `["unexpected"]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen","qwen"]}]`, 0600)
	if _, err := f.m.ComboSet(t.Context(), f.t, "coding", []string{"qwen"}, false); err == nil || !strings.Contains(err.Error(), "model alias") || strings.Contains(f.requests(t), "PATCH") {
		t.Errorf("combo set must refuse: %v", err)
	}
	if got := f.m.Checks(t.Context(), f.t, DoctorInput{}); !hasFailing(got, "onprem", "coding", "could not be checked") {
		t.Errorf("doctor must fail: %+v", got)
	}
}

// The saved listener of a stopped service proves nothing about the process
// that now answers on its port.
func TestProviderBindNeedsRunningService(t *testing.T) {
	const conns = `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`
	f, _ := providerFixture(t, conns)
	u, err := url.Parse(f.t.Entry.URL)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.home, stateFile), `{"gateway":"lab","runs_here":true,"listen":"`+u.Hostname()+`","port":"`+u.Port()+`"}`, 0600)
	f.m.serviceHome = func() (string, error) { return f.home, nil }
	put(t, f.m.serviceFile(), "# "+serviceMark+"\n", 0600)
	bin := t.TempDir()
	put(t, filepath.Join(bin, "omniroute"), "#!/bin/sh\necho 3.8.55\n", 0700)
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	service := "inactive"
	f.m.run = func(context.Context, []string, string, ...string) (string, error) { return service, nil }
	status := func() (Report, error) {
		r, err := f.m.Status(t.Context(), f.t.Name, f.t.Entry)
		if err != nil || r.BindLoopback == nil || !*r.BindLoopback {
			t.Fatalf("fixture status: %+v %v", r, err)
		}
		return r, err
	}
	for name, write := range map[string]func() error{
		"add":    func() error { _, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false); return err },
		"rotate": func() error { _, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false); return err },
	} {
		if err := write(); err == nil || !strings.Contains(err.Error(), "status inactive") {
			t.Errorf("%s must refuse a stopped service: %v", name, err)
		}
	}
	r, _ := status()
	if got := f.m.Checks(t.Context(), f.t, DoctorInput{Status: &r}); !hasFailing(got, "provider", "credits", "status inactive") {
		t.Errorf("doctor must fail: %+v", got)
	}
	service = "active"
	if _, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false); err != nil {
		t.Errorf("a running service must pass: %v", err)
	}
	r, _ = status()
	if got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{Status: &r}), "provider"); len(got) != 0 {
		t.Errorf("doctor must pass a running service: %+v", got)
	}
}

// The key source is read between the two inventory reads, so a fake security
// can change the gateway in that window.
func TestProviderAddRefusesChangedInventory(t *testing.T) {
	const old = `{"id":"old1","provider":"anthropic","name":"earlier","authType":"apikey","isActive":true,"apiKey":"x"}`
	for name, tc := range map[string]struct {
		later string
		ok    bool
	}{
		"created":   {`[` + old + `,{"id":"old2","provider":"anthropic","name":"other","authType":"apikey","isActive":true,"apiKey":"y"}]`, false},
		"renamed":   {`[` + strings.Replace(old, "earlier", "renamed", 1) + `]`, false},
		"tested":    {`[` + strings.Replace(old, `"apiKey"`, `"testStatus":"active","lastTested":"2026-12-21T00:00:00Z","apiKey"`, 1) + `]`, true},
		"unrelated": {`[` + old + `,{"id":"o1","provider":"openai","name":"other","authType":"apikey","isActive":true,"apiKey":"y"}]`, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, status := providerFixture(t, `[`+old+`]`)
			bin := t.TempDir()
			t.Setenv("PATH", bin+":/bin:/usr/bin")
			put(t, filepath.Join(bin, "later"), tc.later, 0600)
			put(t, filepath.Join(bin, "security"), "#!/bin/sh\ncat \""+bin+"/later\" > \""+f.dir+"/connections.json\"\necho "+providerSecret+"\n", 0700)
			f.m.platform = "darwin"
			f.m.serviceHome = func() (string, error) { return f.home, nil }
			f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyKeychain: "svc"}}
			_, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
			if tc.ok {
				if err != nil {
					t.Fatalf("a change outside the snapshot's names must pass: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "changed while") || strings.Contains(f.requests(t), "POST") {
				t.Fatalf("a stale snapshot must stop the create request: %v", err)
			}
		})
	}
}

func fails(got []Finding, check string) []Finding {
	return slices.DeleteFunc(slices.Clone(got), func(f Finding) bool { return !f.Fails || f.Check != check })
}

func TestDoctorProviderFindings(t *testing.T) {
	f, status := providerFixture(t, `[{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true},{"id":"o1","provider":"openai","name":"unnamed","authType":"apikey","isActive":true}]`)
	bound, _ := status()
	checks := func(in DoctorInput) []Finding { return f.m.Checks(t.Context(), f.t, in) }
	if got := checks(DoctorInput{Status: &bound}); len(fails(got, "provider")) != 0 {
		t.Fatalf("a registered provider on a loopback bind is no finding: %+v", got)
	}
	unenrolled := &Report{}
	if got := checks(DoctorInput{Status: unenrolled}); !hasFailing(got, "provider", "credits", "could not read the bind address") || len(fails(got, "provider")) != 1 {
		t.Fatalf("only the configured entry is judged by the bind: %+v", got)
	}
	f.t.Entry.Providers = nil
	if got := checks(DoctorInput{Status: unenrolled}); len(fails(got, "provider")) != 0 {
		t.Fatalf("a connection no entry names is not judged: %+v", got)
	}
	f.t.Entry.Providers = map[string]config.GatewayProvider{"absent": {Provider: "openai", KeyFile: "/k", Shared: true}}
	if got := checks(DoctorInput{Status: unenrolled}); !hasFailing(got, "provider", "absent", "missing from the gateway") || len(fails(got, "provider")) != 1 {
		t.Fatalf("a missing provider fails: %+v", got)
	}
	for _, login := range config.SubscriptionProviders {
		put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"s1","provider":"`+login+`","isActive":true}]`, 0600)
		if got := checks(DoctorInput{}); !hasFailing(got, "provider", "s1", "subscription login") {
			t.Fatalf("%s must fail doctor: %+v", login, got)
		}
	}
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen","openai/gpt-x"]}]`, 0600)
	if got := checks(DoctorInput{}); len(fails(got, "onprem")) != 0 {
		t.Fatalf("an unguarded combo is not judged: %+v", got)
	}
	f.t.Entry.OnpremCombos = []string{"coding"}
	if got := checks(DoctorInput{}); !hasFailing(got, "onprem", "coding", "openai/gpt-x") {
		t.Fatalf("a cloud target in an on-premises combo fails: %+v", got)
	}
}

func TestDoctorCreditFindings(t *testing.T) {
	row := func(provider, active, status, lastError string) string {
		return `[{"id":"a1","provider":"` + provider + `","name":"credits","authType":"apikey","isActive":` + active + `,"testStatus":"` + status + `","lastError":"` + lastError + `"}]`
	}
	for _, tc := range []struct {
		name, conns string
		freshText   string
		test        bool
		credit      bool
		failing     int
	}{
		{"stored exhausted", row("anthropic", "true", "credits_exhausted", ""), "", false, true, 0},
		{"stored text", row("anthropic", "true", "error", creditError), "", false, true, 0},
		{"stored other error", row("anthropic", "true", "error", "other-upstream"), "", false, false, 1},
		{"node with the text", row("gpu1", "true", "error", creditError), "", false, false, 1},
		{"inactive with text", row("anthropic", "false", "error", creditError), "", false, true, 1},
		{"fresh text", row("anthropic", "true", "active", ""), creditError, true, true, 0},
		{"fresh other error", row("anthropic", "true", "credits_exhausted", ""), "other-upstream", true, false, 1},
		{"exhausted, fresh pass", row("anthropic", "true", "credits_exhausted", ""), "", true, true, 0},
		{"stored text, fresh pass", row("anthropic", "true", "error", creditError), "", true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := providerFixture(t, tc.conns)
			f.t.Entry.Providers = nil
			if tc.freshText != "" {
				put(t, filepath.Join(f.dir, "error-text-a1"), tc.freshText, 0600)
			}
			got := f.m.Checks(t.Context(), f.t, DoctorInput{RunTests: tc.test})
			credit, failing := 0, 0
			for _, x := range got {
				if x.Subject == "a1" && strings.Contains(x.Detail, "out of credits") {
					credit++
				}
				if x.Subject == "a1" && x.Fails {
					failing++
				}
			}
			if (credit == 1) != tc.credit || credit > 1 || failing != tc.failing {
				t.Fatalf("credit findings %d, failing %d: %+v", credit, failing, got)
			}
			data, _ := json.Marshal(got)
			if strings.Contains(string(data), creditError) || strings.Contains(string(data), "other-upstream") {
				t.Fatalf("the gateway's error text was printed: %s", data)
			}
		})
	}
}

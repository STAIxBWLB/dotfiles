package aigateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
)

const creditError = "Upstream reports the credit balance is too low for this key"

func providerFixture(t *testing.T, conns string) (routeFixture, func() (Report, error)) {
	t.Helper()
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), conns, 0600)
	put(t, filepath.Join(f.dir, "settings.json"), `{"modalityBridgeVisionEnabled":false,"modalityBridgeAudioEnabled":false}`, 0600)
	put(t, filepath.Join(f.home, "key"), providerSecret+"\n", 0600)
	nodes := load(t, filepath.Join(f.dir, "nodes.json"))
	for _, id := range []string{"gpu1", "gpu2"} {
		nodes = strings.Replace(nodes, `"id":"`+id+`"`, `"id":"`+id+`","type":"openai-compatible"`, 1)
	}
	put(t, filepath.Join(f.dir, "nodes.json"), nodes, 0600)
	f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key"}}
	f.m.acquire = func(context.Context, resourceguard.Options) (func(), error) { return func() {}, nil }
	loopback := true
	u, err := url.Parse(f.t.Entry.URL)
	if err != nil {
		t.Fatal(err)
	}
	return f, func() (Report, error) {
		return Report{RunsHere: true, Listen: u.Hostname(), BindLoopback: &loopback, port: u.Port(), Service: "running",
			listeners: []netip.Addr{netip.MustParseAddr(u.Hostname())}, listenersRead: true}, nil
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

func TestProviderAddRotate(t *testing.T) {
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
	if strings.Contains(stateFiles(t, f)+f.requests(t), providerSecret) {
		t.Fatal("the key reached a dot file or a URL")
	}
}

// jsMask is maskStoredApiKey of OmniRoute 3.8.55: JavaScript's slice(0, 8) and
// slice(-4), on UTF-16 units.
func jsMask(key string) string {
	units := utf16.Encode([]rune(key))
	return string(utf16.Decode(units[:min(8, len(units))])) + "****" + string(utf16.Decode(units[max(0, len(units)-4):]))
}

// The gateway trims a stored key before it compares, so white space around a
// key of any length must not hide it.
func TestHoldsKeyFindsEveryPaddedKey(t *testing.T) {
	const full = "abcdefghijklmnop"
	for size := 1; size <= len(full); size++ {
		for lead := range 11 {
			for trail := range 11 {
				key := full[:size]
				stored := strings.Repeat(" ", lead) + key + strings.Repeat("\n", trail)
				for _, shown := range []string{jsMask(stored), stored} {
					if !holdsKey(map[string]any{"authType": "apikey", "apiKey": shown}, key) {
						t.Errorf("%q must show the key %q", shown, key)
					}
				}
			}
		}
	}
	if holdsKey(map[string]any{"authType": "apikey", "apiKey": jsMask("zbcdefg ")}, "abcdefg") {
		t.Error("another short key with white space must not match")
	}
}

// OmniRoute 3.8.55 updates a connection that holds the same key in place and
// replaces its provider-specific settings, so add must not send the request.
func TestProviderAddRefusesKeyInUse(t *testing.T) {
	mask := jsMask(providerSecret)
	row := func(provider, field, stored, shown string) string {
		data, err := json.Marshal(map[string]any{"id": "old1", "name": "earlier", "authType": "apikey", "isActive": true, "provider": provider, "storedKey": stored, field: shown,
			"providerSpecificData": map[string]any{"customHeaders": map[string]any{"x": "y"}, "extraApiKeys": []string{"k2"}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	bom, spaced, broken := "\ufeff"+providerSecret, "  "+providerSecret, providerSecret+"\n"
	for name, tc := range map[string]struct {
		row, file string
		refused   bool
	}{
		"masked":           {row("anthropic", "apiKey", providerSecret, mask), providerSecret, true},
		"other spelling":   {row("anthropic", "api_key", providerSecret, mask), providerSecret, true},
		"revealed":         {row("anthropic", "apiKey", providerSecret, providerSecret), providerSecret, true},
		"BOM, masked":      {row("anthropic", "apiKey", bom, jsMask(bom)), providerSecret, true},
		"BOM, revealed":    {row("anthropic", "apiKey", bom, bom), providerSecret, true},
		"spaces, masked":   {row("anthropic", "apiKey", spaced, jsMask(spaced)), providerSecret, true},
		"spaces, revealed": {row("anthropic", "apiKey", spaced, spaced), providerSecret, true},
		"break, masked":    {row("anthropic", "apiKey", broken, jsMask(broken)), providerSecret, true},
		"break, revealed":  {row("anthropic", "apiKey", broken, broken), providerSecret, true},
		"long break":       {row("anthropic", "apiKey", providerSecret+"\n\n\n\n", jsMask(providerSecret+"\n\n\n\n")), providerSecret, true},
		"file with a BOM":  {row("anthropic", "apiKey", providerSecret, mask), "\ufeff" + providerSecret, true},
		"short, space":     {row("anthropic", "apiKey", "abcdefg ", jsMask("abcdefg ")), "abcdefg", true},
		"short, both ends": {row("anthropic", "apiKey", " abc ", jsMask(" abc ")), "abc", true},
		"other key":        {row("anthropic", "apiKey", "sk-other-zzzz", jsMask("sk-other-zzzz")), providerSecret, false},
		"other padded key": {row("anthropic", "apiKey", "sk-other-zzzz\n", jsMask("sk-other-zzzz\n")), providerSecret, false},
		"other provider":   {row("openai", "apiKey", providerSecret, mask), providerSecret, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, status := providerFixture(t, `[`+tc.row+`]`)
			put(t, filepath.Join(f.home, "key"), tc.file+"\n", 0600)
			_, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
			if !strings.Contains(load(t, filepath.Join(f.dir, "connections.json")), `"extraApiKeys":["k2"]`) {
				t.Error("the settings of the earlier connection were lost")
			}
			if !tc.refused {
				if err != nil {
					t.Fatalf("add must go on: %v", err)
				}
				return
			}
			wants := []string{"earlier", "provider rotate"}
			if strings.HasPrefix(tc.file, "\ufeff") {
				wants = []string{"byte order mark"}
			}
			if err == nil || strings.Contains(f.requests(t), "POST ") {
				t.Fatalf("want a refusal before any write: %v", err)
			}
			for _, want := range wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal lacks %q: %v", want, err)
				}
			}
			if all := err.Error() + stateFiles(t, f) + f.requests(t); strings.Contains(all, providerSecret) || strings.Contains(all, mask) {
				t.Error("the key or its mask reached the output, a file or a URL")
			}
		})
	}
}

// The previous key is not in the snapshot, so a failed read-back must not send
// the reader to it for a restore.
func TestProviderUncertainWriteNamesUsableSteps(t *testing.T) {
	for _, code := range []int{302, 500} {
		err := providerMutationError(&HTTPError{Method: "POST", Path: "/api/providers", Status: code}, "credits", "/snap")
		if !strings.Contains(err.Error(), "uncertain") || !strings.Contains(err.Error(), "provider rotate") || !strings.Contains(err.Error(), "no key") {
			t.Errorf("HTTP %d: %v", code, err)
		}
	}
	if err := providerMutationError(&HTTPError{Method: "POST", Path: "/api/providers", Status: 400}, "credits", "/snap"); !strings.Contains(err.Error(), "Nothing was changed") {
		t.Errorf("HTTP 400: %v", err)
	}
}

// A passing test does not show whether a connection without a boolean isActive
// routes, so the report must not call it inactive.
func TestProviderReportsUnknownActivation(t *testing.T) {
	for _, active := range []string{"", `,"isActive":"yes"`} {
		f, status := providerFixture(t, `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`)
		tested := false
		f.m.mgmtClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if tested && r.Method == http.MethodGet && r.URL.Path == "/api/providers" {
				put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","apiKey":"`+providerSecret+`","testStatus":"active"`+active+`}]`, 0600)
			}
			tested = tested || strings.HasSuffix(r.URL.Path, "/test")
			return http.DefaultTransport.RoundTrip(r)
		})}
		_, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
		if err == nil || !strings.Contains(err.Error(), "no boolean isActive") || !strings.Contains(err.Error(), "dot ai gateway routes") || !strings.Contains(err.Error(), "gateway version") || strings.Contains(err.Error(), "inactive") {
			t.Errorf("isActive %q: %v", active, err)
		}
	}
}

func TestHoldsKeyMasksShortKeysLikeTheGateway(t *testing.T) {
	for shown, want := range map[string]bool{"abc****abc": true, "abc": true, "abc****": false, "": false} {
		if holdsKey(map[string]any{"authType": "apikey", "apiKey": shown}, "abc") != want {
			t.Errorf("%q: want %v", shown, want)
		}
	}
	if holdsKey(map[string]any{"authType": "oauth", "apiKey": "abc"}, "abc") {
		t.Error("the gateway reuses API-key connections only")
	}
}

func TestProviderReadBackFailureNamesUsableSteps(t *testing.T) {
	const conns = `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`
	for name, start := range map[string]string{"add": `[]`, "rotate": conns} {
		for _, failure := range []string{"read fails", "mismatch"} {
			t.Run(name+"/"+failure, func(t *testing.T) {
				f, status := providerFixture(t, start)
				change := f.m.ProviderAdd
				if name == "rotate" {
					change = f.m.ProviderRotate
				}
				written := false
				f.m.mgmtClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if written && r.Method == http.MethodGet && r.URL.Path == "/api/providers" {
						if failure == "read fails" {
							return nil, errors.New("connection lost")
						}
						put(t, filepath.Join(f.dir, "connections.json"), `[]`, 0600)
					}
					written = written || strings.HasSuffix(r.URL.Path, "/test")
					return http.DefaultTransport.RoundTrip(r)
				})}
				_, err := change(t.Context(), f.t, "credits", status, false)
				if err == nil || strings.Contains(strings.ToLower(err.Error()), "restore") {
					t.Fatalf("want a failure without a restore step: %v", err)
				}
				for _, want := range []string{"dot ai gateway routes first", "provider rotate", "delete it in OmniRoute", "only the earlier metadata, no key"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the message lacks %q: %v", want, err)
					}
				}
			})
		}
	}
}

// A connection that takes the key between the last read and the request is
// still reused by the gateway. add fails then and keeps a failed test in view.
func TestProviderAddFailsOnReusedConnection(t *testing.T) {
	for _, testFails := range []bool{false, true} {
		const row = `[{"id":"old1","provider":"anthropic","name":"earlier","authType":"apikey","isActive":true,"lastError":"upstream text","apiKey":"`
		f, status := providerFixture(t, row+`other"}]`)
		if testFails {
			put(t, filepath.Join(f.dir, "fail-old1"), "", 0600)
		}
		f.m.mgmtClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && r.URL.Path == "/api/providers" {
				put(t, filepath.Join(f.dir, "connections.json"), row+providerSecret+`"}]`, 0600)
			}
			return http.DefaultTransport.RoundTrip(r)
		})}
		res, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
		if err == nil || !strings.Contains(err.Error(), "was named earlier") || !strings.Contains(err.Error(), "Check them in OmniRoute") ||
			strings.Contains(err.Error(), "failed the gateway's test") != testFails || !strings.Contains(f.requests(t), "POST /api/providers/old1/test") {
			t.Fatalf("test fails %v: %v", testFails, err)
		}
		snapshot := load(t, res.Snapshot)
		if !strings.Contains(snapshot, "earlier") || strings.Contains(snapshot, providerSecret) || strings.Contains(snapshot, "upstream text") || strings.Contains(snapshot, "apiKey") {
			t.Fatalf("the snapshot holds the earlier name and no credential or error text: %s", snapshot)
		}
	}
}

// OmniRoute tests a new connection by itself, and its result may be stored
// after the one dot asked for.
func TestProviderAddOverlappingTestResults(t *testing.T) {
	for auto, ok := range map[string]bool{"active": true, "error": false} {
		f, status := providerFixture(t, `[]`)
		put(t, filepath.Join(f.dir, "auto-result"), auto, 0600)
		res, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "stores a failed result") {
			t.Errorf("stored %s after a passing test: %v", auto, err)
		}
		if res.Test != "ok" {
			t.Errorf("dot's own result must be kept: %+v", res)
		}
	}
	f, status := providerFixture(t, `[]`)
	res, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, true)
	if err != nil || !strings.Contains(strings.Join(res.Plan, "\n"), "two one-token messages") {
		t.Errorf("the dry run must name the possible second charge: %+v %v", res.Plan, err)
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
	for _, method := range []string{"POST", "PATCH"} {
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
		"wildcard":   {"", Report{Listen: "0.0.0.0", BindLoopback: &outside, Service: "running"}, "bound to 0.0.0.0"},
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
		{local, Report{Listen: "0.0.0.0", BindLoopback: &no, Service: "running"}, "bound to 0.0.0.0"},
		{local, Report{BindLoopback: &no, Service: "running"}, "empty or cannot be parsed"},
		{local, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, ""},
		{local, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running", pending: true}, "did not finish"},
		{local, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "stopped"}, "not shown as running (state stopped)"},
		{local, Report{Listen: "0.0.0.0", BindLoopback: &no, port: "20128", Service: "stopped"}, "not shown as running (state stopped)"},
		{config.GatewayConfig{URL: "http://[::1]:20128/v1"}, Report{Listen: "::1", BindLoopback: &yes, port: "20128", Service: "running"}, ""},
		{config.GatewayConfig{URL: "http://127.0.0.1:20138/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, "different listener than the service enrolled on this machine. Set the address and port in url to 127.0.0.1:20128"},
		{config.GatewayConfig{URL: "http://127.0.0.1/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, "different listener"},
		{config.GatewayConfig{URL: "http://127.0.0.1/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "80", Service: "running"}, ""},
		{config.GatewayConfig{URL: "https://127.0.0.1/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "443", Service: "running"}, ""},
		{config.GatewayConfig{URL: "http://127.0.0.1:020128/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, ""},
		{config.GatewayConfig{URL: "http://127.0.0.2:20128/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, "different listener"},
		{config.GatewayConfig{URL: "http://localhost:20128/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, "name localhost, which can lead to another process than the service enrolled on this machine. Set the address and port in url to 127.0.0.1:20128"},
		{config.GatewayConfig{URL: "http://LOCALHOST:20128/v1"}, Report{Listen: "127.0.0.2", BindLoopback: &yes, port: "20128", Service: "running"}, "in url to 127.0.0.2:20128"},
		{config.GatewayConfig{URL: "http://localhost:20128/v1"}, Report{Listen: "::1", BindLoopback: &yes, port: "20128", Service: "running"}, "in url to [::1]:20128"},
		{config.GatewayConfig{URL: "http://127.0.0.2:20128/v1"}, Report{Listen: "127.0.0.2", BindLoopback: &yes, port: "20128", Service: "running"}, ""},
		{config.GatewayConfig{URL: "http://localhost:20138/v1"}, Report{Listen: "127.0.0.1", BindLoopback: &yes, port: "20128", Service: "running"}, "in url to 127.0.0.1:20128"},
		{config.GatewayConfig{URL: "http://localhost:20128/v1"}, Report{Listen: "0.0.0.0", BindLoopback: &no, port: "20128", Service: "running"}, "bound to 0.0.0.0"},
	} {
		if addr, err := netip.ParseAddr(tc.r.Listen); err == nil {
			tc.r.listeners, tc.r.listenersRead = []netip.Addr{addr}, true
		}
		if got := providerBindProblem(tc.entry, tc.r); !strings.Contains(got, tc.want) || tc.want == "" && got != "" {
			t.Errorf("got %q, want %q", got, tc.want)
		} else if strings.Contains(got, "in url to") && strings.Contains(got, "gateway setup") {
			t.Errorf("setup does not change url, so it must not be a next step: %q", got)
		}
	}
}

// localhost may lead to another process on the same port, so no key source is
// read for it. The address the refusal names settles the refusal.
func TestProviderKeyNeedsEnrolledAddress(t *testing.T) {
	const conns = `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`
	for name, start := range map[string]string{"add": `[]`, "rotate": conns} {
		t.Run(name, func(t *testing.T) {
			f, status := providerFixture(t, start)
			change := f.m.ProviderAdd
			if name == "rotate" {
				change = f.m.ProviderRotate
			}
			literal := f.t.Entry.URL
			f.t.Entry.URL = strings.Replace(literal, "127.0.0.1", "localhost", 1)
			f.m.mgmtClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				r.URL.Host = strings.Replace(r.URL.Host, "localhost", "127.0.0.1", 1)
				return http.DefaultTransport.RoundTrip(r)
			})}
			put(t, filepath.Join(f.dir, "requests.log"), "", 0600)
			key := filepath.Join(f.home, "key")
			if err := os.Rename(key, key+".away"); err != nil {
				t.Fatal(err)
			}
			bound, _ := status()
			want := "in url to 127.0.0.1:" + bound.port
			if _, err := change(t.Context(), f.t, "credits", status, false); err == nil || !strings.Contains(err.Error(), want) || f.requests(t) != "" {
				t.Fatalf("localhost must be refused before the key and any request: %v", err)
			}
			if got := f.m.Checks(t.Context(), f.t, DoctorInput{Status: &bound}); !hasFailing(got, "provider", "credits", want) {
				t.Fatalf("doctor must name the same step: %+v", got)
			}
			if err := os.Rename(key+".away", key); err != nil {
				t.Fatal(err)
			}
			f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key", Shared: true}}
			if _, err := change(t.Context(), f.t, "credits", status, false); err != nil {
				t.Fatalf("a shared entry goes on with localhost: %v", err)
			}
			f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key"}}
			f.t.Entry.URL = literal
			put(t, filepath.Join(f.dir, "connections.json"), start, 0600)
			if _, err := change(t.Context(), f.t, "credits", status, false); err != nil {
				t.Fatalf("the enrolled address must settle the refusal: %v", err)
			}
		})
	}
}

// Another writer can replace the key while it is tested. The listed key then
// differs from the one that was sent.
func TestProviderReportsOtherKeyOnReadBack(t *testing.T) {
	const row = `{"id":"%s","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"testStatus":"active","apiKey":"%s"}`
	for name, id := range map[string]string{"add": "new1", "rotate": "c9"} {
		for shown, fails := range map[string]bool{"sk-other****zzzz": true, "sk-other-in-full": true, providerSecret[:8] + "****" + providerSecret[len(providerSecret)-4:]: false} {
			f, status := providerFixture(t, `[]`)
			change := f.m.ProviderAdd
			if name == "rotate" {
				change = f.m.ProviderRotate
				put(t, filepath.Join(f.dir, "connections.json"), `[`+fmt.Sprintf(row, id, "x")+`]`, 0600)
			}
			tested := false
			f.m.mgmtClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tested && r.Method == http.MethodGet && r.URL.Path == "/api/providers" {
					put(t, filepath.Join(f.dir, "connections.json"), `[`+fmt.Sprintf(row, id, shown)+`]`, 0600)
				}
				tested = tested || strings.HasSuffix(r.URL.Path, "/test")
				return http.DefaultTransport.RoundTrip(r)
			})}
			_, err := change(t.Context(), f.t, "credits", status, false)
			if (err != nil) != fails {
				t.Errorf("%s, listed %q: %v", name, shown, err)
			}
			if fails && err != nil && (!strings.Contains(err.Error(), "another key than the one that was sent") || !strings.Contains(err.Error(), "no key") || strings.Contains(err.Error(), "sk-")) {
				t.Errorf("%s: want the uncertain read-back without a key: %v", name, err)
			}
		}
	}
}

func TestProviderNameOfAnotherProvider(t *testing.T) {
	f, status := providerFixture(t, `[{"id":"o1","provider":"openai","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`)
	_, add := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
	_, rotate := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
	bound, _ := status()
	var doctor error
	for _, x := range fails(f.m.Checks(t.Context(), f.t, DoctorInput{Status: &bound}), "provider") {
		doctor = errors.Join(doctor, errors.New(x.Detail))
	}
	for name, err := range map[string]error{"add": add, "rotate": rotate, "doctor": doctor} {
		if err == nil || !strings.Contains(err.Error(), "belongs to the provider openai") || !strings.Contains(err.Error(), "Rename the entry") || strings.Contains(err.Error(), "dot ai gateway provider") {
			t.Errorf("%s must name the conflict and no other command: %v", name, err)
		}
	}
	if log := f.requests(t); strings.Contains(log, "POST ") || strings.Contains(log, "PATCH ") {
		t.Errorf("a name conflict sent a write: %s", log)
	}
}

// The saved listener of a stopped service proves nothing about the process
// that now answers on its port.
// Reading the key can wait for a person. A setup in that time may move the
// listener, so the bind is checked again under the lock setup takes.
func TestProviderWritesRecheckBindUnderLock(t *testing.T) {
	const conns = `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`
	for name, start := range map[string]string{"add": `[]`, "rotate": conns} {
		t.Run(name, func(t *testing.T) {
			f, loopback := providerFixture(t, start)
			change := f.m.ProviderAdd
			if name == "rotate" {
				change = f.m.ProviderRotate
			}
			f.m.acquire = func(context.Context, resourceguard.Options) (func(), error) {
				return nil, errors.New("a key write must not wait for maintenance admission")
			}
			outside, reads := false, 0
			held := func() bool {
				release, err := f.m.lockChange()
				if err == nil {
					release()
				}
				return err != nil
			}
			moved := func() (Report, error) {
				if reads++; reads == 1 {
					return loopback()
				}
				if !held() {
					t.Error("the second check must hold the lifecycle lock")
				}
				return Report{Listen: "0.0.0.0", BindLoopback: &outside, Service: "running"}, nil
			}
			_, err := change(t.Context(), f.t, "credits", moved, false)
			if log := f.requests(t); err == nil || !strings.Contains(err.Error(), "bound to 0.0.0.0") || strings.Contains(log, "POST") || strings.Contains(log, "PATCH") {
				t.Fatalf("a bind that moved must stop the write: %v", err)
			}
			if held() {
				t.Fatal("the lock must be released")
			}
			f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key", Shared: true}}
			if _, err := change(t.Context(), f.t, "credits", moved, false); err != nil || held() {
				t.Fatalf("a shared entry skips the bind check: %v", err)
			}
		})
	}
}

func TestProviderBindNeedsRunningService(t *testing.T) {
	const conns = `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`
	f, _ := providerFixture(t, conns)
	u, err := url.Parse(f.t.Entry.URL)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.home, stateFile), `{"gateway":"lab","runs_here":true,"listen":"`+u.Hostname()+`","port":"0`+u.Port()+`"}`, 0600)
	f.m.serviceHome = func() (string, error) { return f.home, nil }
	put(t, f.m.serviceFile(), "# "+serviceMark+"\n", 0600)
	bin := t.TempDir()
	put(t, filepath.Join(bin, "omniroute"), "#!/bin/sh\necho 3.8.55\n", 0700)
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	f.m.listeners = func(_ context.Context, port string) ([]netip.Addr, error) {
		if port != u.Port() {
			t.Errorf("listeners read for port %s", port)
		}
		return []netip.Addr{netip.MustParseAddr(u.Hostname())}, nil
	}
	service := "inactive"
	f.m.run = func(context.Context, []string, string, ...string) (string, error) { return service, nil }
	status := func() (Report, error) {
		r, err := f.m.Status(t.Context(), f.t.Name, f.t.Entry)
		if err != nil || r.BindLoopback == nil || !*r.BindLoopback {
			t.Fatalf("fixture status: %+v %v", r, err)
		}
		return r, err
	}
	put(t, filepath.Join(f.dir, "requests.log"), "", 0600)
	// A read of the key source would now fail with its own message.
	if err := os.Remove(filepath.Join(f.home, "key")); err != nil {
		t.Fatal(err)
	}
	for state, shown := range map[string]string{"inactive": "inactive", "failed": "failed", "activating": "activating", "deactivating": "deactivating", "odd": "unavailable"} {
		service = state
		_, addErr := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
		_, rotateErr := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
		for _, err := range []error{addErr, rotateErr} {
			if err == nil || !strings.Contains(err.Error(), "(state "+shown+")") || !strings.Contains(err.Error(), "dot ai gateway start") {
				t.Errorf("%s must be refused: %v", state, err)
			}
		}
		if log := f.requests(t); strings.Contains(log, "POST") || strings.Contains(log, "PATCH") {
			t.Errorf("%s: a write was sent: %s", state, log)
		}
		r, _ := status()
		if got := f.m.Checks(t.Context(), f.t, DoctorInput{Status: &r}); !hasFailing(got, "provider", "credits", "(state "+shown+")") {
			t.Errorf("doctor must fail for %s: %+v", state, got)
		}
	}
	put(t, filepath.Join(f.home, "key"), providerSecret+"\n", 0600)
	service = "active"
	if _, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false); err != nil {
		t.Errorf("a running service must pass: %v", err)
	}
	r, _ := status()
	if got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{Status: &r}), "provider"); len(got) != 0 {
		t.Errorf("doctor must pass a running service: %+v", got)
	}

	// The service runs with the saved loopback address, but its sockets differ,
	// as with a drop-in that sets another OMNIROUTE_SERVER_HOST.
	put(t, filepath.Join(f.dir, "requests.log"), "", 0600)
	if err := os.Remove(filepath.Join(f.home, "key")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		found []string
		err   error
		want  string
	}{
		{[]string{"0.0.0.0"}, nil, "uses the address 0.0.0.0, which is outside loopback"},
		{[]string{"::"}, nil, "uses the address ::, which is outside loopback"},
		{[]string{u.Hostname(), "192.0.2.10"}, nil, "uses the address 192.0.2.10, which is outside loopback"},
		{[]string{"127.0.0.9"}, nil, "uses the address 127.0.0.9, not the saved bind address"},
		{nil, nil, "found no listener"},
		{[]string{u.Hostname()}, errListeners, "could not read which addresses listen"},
	} {
		f.m.listeners = func(context.Context, string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, a := range tc.found {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, tc.err
		}
		_, addErr := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false)
		_, rotateErr := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
		r, _ := status()
		var doctor error
		for _, x := range fails(f.m.Checks(t.Context(), f.t, DoctorInput{Status: &r}), "provider") {
			doctor = errors.Join(doctor, errors.New(x.Detail))
		}
		for name, err := range map[string]error{"add": addErr, "rotate": rotateErr, "doctor": doctor} {
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "shared: true") {
				t.Errorf("%s with listeners %v: %v", name, tc.found, err)
			}
		}
		if log := f.requests(t); strings.Contains(log, "POST") || strings.Contains(log, "PATCH") {
			t.Errorf("listeners %v: a write was sent: %s", tc.found, log)
		}
	}

	// The second check, after the key is read, sees a listener that changed.
	put(t, filepath.Join(f.home, "key"), providerSecret+"\n", 0600)
	for name, change := range map[string]func(context.Context, Target, string, func() (Report, error), bool) (WriteResult, error){"add": f.m.ProviderAdd, "rotate": f.m.ProviderRotate} {
		target, reads := f.t, 0
		if name == "add" {
			target.Entry.Providers = map[string]config.GatewayProvider{"new": {Provider: "openai", KeyFile: "~/key"}}
		}
		entry := slices.Collect(maps.Keys(target.Entry.Providers))[0]
		f.m.listeners = func(context.Context, string) ([]netip.Addr, error) {
			if reads++; reads == 1 {
				return []netip.Addr{netip.MustParseAddr(u.Hostname())}, nil
			}
			return []netip.Addr{netip.IPv4Unspecified()}, nil
		}
		if _, err := change(t.Context(), target, entry, status, false); err == nil || !strings.Contains(err.Error(), "outside loopback") || reads != 2 {
			t.Errorf("%s must check the listeners again: %d reads, %v", name, reads, err)
		}
	}
	if log := f.requests(t); strings.Contains(log, "POST") || strings.Contains(log, "PATCH") {
		t.Errorf("a changed listener: a write was sent: %s", log)
	}

	// Without an unshared provider, or a running service, nothing is read.
	f.m.listeners = func(context.Context, string) ([]netip.Addr, error) {
		t.Error("the listeners were read without need")
		return nil, nil
	}
	service = "inactive"
	_, _ = status()
	service = "active"
	f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key", Shared: true}}
	_, _ = status()
	f.t.Entry.Providers = nil
	_, _ = status()
}

// The gateway keeps names apart per provider. When both providers hold the
// name, it still names one connection of the entry's provider.
func TestProviderNameHeldByBothProviders(t *testing.T) {
	const own = `{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"y"}`
	const other = `{"id":"o1","provider":"openai","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}`
	for _, conns := range []string{own + "," + other, other + "," + own} {
		f, status := providerFixture(t, "["+conns+"]")
		if _, err := f.m.ProviderAdd(t.Context(), f.t, "credits", status, false); err == nil || !strings.Contains(err.Error(), "provider rotate") {
			t.Errorf("add must point to rotate: %v", err)
		}
		bound, _ := status()
		if got := fails(f.m.Checks(t.Context(), f.t, DoctorInput{Status: &bound}), "provider"); len(got) != 0 {
			t.Errorf("doctor must find the entry's own connection: %+v", got)
		}
		if _, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false); err != nil {
			t.Errorf("rotate must work on the entry's own connection: %v", err)
		}
		if log := f.requests(t); !strings.Contains(log, "PATCH /api/providers/a1") || strings.Contains(log, "PATCH /api/providers/o1") {
			t.Errorf("rotate changed the wrong connection: %s", log)
		}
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
		"tested":    {`[` + strings.Replace(old, `"apiKey"`, `"testStatus":"active","lastTested":"2026-12-21T00:00:00Z","apiKey"`, 1) + `]`, false},
		"priority":  {`[` + strings.Replace(old, `"apiKey"`, `"priority":5,"apiKey"`, 1) + `]`, false},
		"model":     {`[` + strings.Replace(old, `"apiKey"`, `"defaultModel":"m","apiKey"`, 1) + `]`, false},
		"edited":    {`[` + strings.Replace(old, `"apiKey"`, `"updatedAt":"2026-12-22T00:00:00Z","apiKey"`, 1) + `]`, false},
		"key held":  {`[` + strings.Replace(old, `"apiKey":"x"`, `"priority":5,"apiKey":"`+providerSecret+`"`, 1) + `]`, false},
		"deleted":   {`[]`, false},
		"auth_type": {`[` + strings.Replace(old, `"apiKey"`, `"auth_type":"oauth","apiKey"`, 1) + `]`, false},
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
					t.Fatalf("a change to another provider must pass: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "changed while") || strings.Contains(f.requests(t), "POST") {
				t.Fatalf("a stale snapshot must stop the create request: %v", err)
			}
		})
	}
}

// rotate refuses a connection that someone edited after dot read
// it, also when its ID stays the same.
func TestProviderWritesRefuseChangedConnection(t *testing.T) {
	const old = `{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"defaultModel":"a","updatedAt":"2026-12-21T00:00:00Z","apiKey":"x"}`
	const snake = `{"id":"c9","provider":"anthropic","name":"credits","auth_type":"apikey","is_active":true,"apiKey":"x"}`
	for name, tc := range map[string]struct {
		next  string
		ok    bool
		first string // the first read, when it is not old
	}{
		"key rotated":   {strings.Replace(old, "12-21", "12-22", 1), false, ""},
		"default model": {strings.Replace(old, `"defaultModel":"a"`, `"defaultModel":"b"`, 1), false, ""},
		"replaced":      {strings.Replace(old, "c9", "c10", 1), false, ""},
		"renamed":       {strings.Replace(old, `"name":"credits"`, `"name":"renamed"`, 1), false, ""},
		"deleted":       {"", false, ""},
		"unchanged":     {old, true, ""},
		"name taken":    {old + `,{"id":"c8","provider":"anthropic","name":"credits","authType":"apikey","isActive":true}`, false, ""},
		"other row":     {old + `,{"id":"o1","provider":"openai","name":"other","authType":"apikey","isActive":true}`, true, ""},
		"auth_type":     {strings.Replace(snake, `"auth_type":"apikey"`, `"auth_type":"oauth"`, 1), false, snake},
		"is_active":     {strings.Replace(snake, `"is_active":true`, `"is_active":false`, 1), false, snake},
		"updated_at":    {strings.Replace(snake, "}", `,"updated_at":"2026-12-22T00:00:00Z"}`, 1), false, snake},
		"masked key":    {strings.Replace(snake, `"apiKey":"x"`, `"apiKey":"y"`, 1), false, snake},
		"api_key":       {strings.Replace(snake, `"apiKey":"x"`, `"apiKey":"x","api_key":"y"`, 1), false, snake},
		"lastTestedAt":  {strings.Replace(old, "}", `,"lastTestedAt":"2026-12-22T00:00:00Z"}`, 1), false, ""},
		"group":         {strings.Replace(old, "}", `,"group":"team"}`, 1), false, ""},
		"same, snake":   {snake, true, snake},
	} {
		if tc.first == "" {
			tc.first = old
		}
		t.Run(name, func(t *testing.T) {
			f, status := providerFixture(t, `[`+tc.first+`]`)
			put(t, filepath.Join(f.dir, "connections-next.json"), `[`+tc.next+`]`, 0600)
			_, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
			if tc.ok {
				if err != nil || !strings.Contains(f.requests(t), "PATCH ") {
					t.Fatalf("an unchanged connection must be written: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "changed while") {
				t.Errorf("want a refusal, got %v", err)
			}
			if err != nil && (!strings.Contains(err.Error(), "Rerun") || strings.Contains(err.Error(), "provider add")) {
				t.Errorf("the refusal must ask for a rerun only: %v", err)
			}
			for _, sent := range []string{"PATCH ", "POST ", "PUT "} {
				if strings.Contains(f.requests(t), sent) {
					t.Errorf("a write request was sent: %s", f.requests(t))
				}
			}
		})
	}
}

func TestProviderSnapshotKeepsRoutingSettings(t *testing.T) {
	const row = `{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"masked-key","lastError":"upstream-text",` +
		`"providerSpecificData":{"baseUrl":"https://specific.invalid"},"group":"team","maxConcurrent":3,"proxyEnabled":false,"perKeyProxyEnabled":true}`
	for _, write := range []string{"add", "rotate"} {
		f, status := providerFixture(t, `[`+row+`]`)
		name, change := "credits", f.m.ProviderRotate
		if write == "add" {
			name, change = "second", f.m.ProviderAdd
			f.t.Entry.Providers["second"] = f.t.Entry.Providers["credits"]
		}
		res, err := change(t.Context(), f.t, name, status, false)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := strings.Join(strings.Fields(load(t, res.Snapshot)), "")
		for _, want := range []string{`"group":"team"`, `"maxConcurrent":3`, `"proxyEnabled":false`, `"perKeyProxyEnabled":true`} {
			if !strings.Contains(snapshot, want) {
				t.Errorf("%s: the snapshot lacks %s: %s", write, want, snapshot)
			}
		}
		for _, secret := range []string{"masked-key", "upstream-text", "providerSpecificData", "specific.invalid", providerSecret} {
			if strings.Contains(snapshot, secret) {
				t.Errorf("%s: the snapshot holds %s", write, secret)
			}
		}
	}
}

func TestProviderKeyPresenceReadsBothSpellings(t *testing.T) {
	f, _ := providerFixture(t, `[{"id":"a","provider":"anthropic","name":"one","auth_type":"apikey","is_active":true,"api_key":"masked-key"},{"id":"b","provider":"anthropic","name":"two","authType":"apikey","isActive":true}]`)
	conns, err := f.m.connections(t.Context(), f.t)
	if err != nil || len(conns) != 2 {
		t.Fatalf("connections: %+v, %v", conns, err)
	}
	for i, want := range []bool{true, false} {
		out, err := json.Marshal(conns[i].public())
		if err != nil || conns[i].public().KeyPresent != want || strings.Contains(string(out), "masked-key") {
			t.Errorf("connection %s: %s, %v", conns[i].ID, out, err)
		}
	}
}

// slots.maintenance=2 admits a setup beside a key write, so admission always
// grants here. The change lock must still keep them apart until the key is sent.
func TestProviderKeyWriteExcludesSetup(t *testing.T) {
	const conns = `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`
	for name, start := range map[string]string{"add": `[]`, "rotate": conns, "add shared": `[]`, "rotate shared": conns} {
		t.Run(name, func(t *testing.T) {
			f, status := providerFixture(t, start)
			change := f.m.ProviderAdd
			if strings.HasPrefix(name, "rotate") {
				change = f.m.ProviderRotate
			}
			f.t.Entry.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key", Shared: strings.HasSuffix(name, "shared")}}
			other := New(f.home, "linux", true)
			other.serviceHome = func() (string, error) { return f.home, nil }
			other.acquire = func(context.Context, resourceguard.Options) (func(), error) { return func() {}, nil }
			other.run = func(_ context.Context, _ []string, command string, _ ...string) (string, error) {
				t.Errorf("a refused change ran %s", command)
				return "", os.ErrPermission
			}
			tried := 0
			f.m.mgmtClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPatch || r.Method == http.MethodPost && r.URL.Path == "/api/providers" {
					tried++
					_, setup := other.Setup(t.Context(), f.t.Name, f.t.Entry, "0.0.0.0", false)
					_, install := other.Install(t.Context(), f.t.Name, f.t.Entry, "3.8.55", false)
					for _, err := range []error{setup, install, other.Control(t.Context(), f.t.Name, "restart")} {
						if err == nil || !strings.Contains(err.Error(), "Retry when it has finished") {
							t.Errorf("a service change must be refused while the key is sent: %v", err)
						}
					}
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			if _, err := change(t.Context(), f.t, "credits", status, false); err != nil || tried != 1 {
				t.Fatalf("the key write must succeed: tried %d, %v", tried, err)
			}
			release, err := other.acquireChange(t.Context())
			if err != nil {
				t.Fatalf("the lock must be free after the command: %v", err)
			}
			defer release()
			put(t, filepath.Join(f.dir, "connections.json"), start, 0600)
			before := f.requests(t)
			if _, err := change(t.Context(), f.t, "credits", status, false); err == nil || !strings.Contains(err.Error(), "Retry when it has finished") ||
				strings.Contains(strings.TrimPrefix(f.requests(t), before), "PATCH ") || strings.Contains(strings.TrimPrefix(f.requests(t), before), "POST /api/providers\n") {
				t.Errorf("a key must not be sent during a service change: %v", err)
			}
		})
	}
}

func TestProviderRotateRefusesInvalidUTF8(t *testing.T) {
	f, status := providerFixture(t, `[{"id":"c9","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x"}]`)
	put(t, filepath.Join(f.home, "key"), providerSecret+"\xff\n", 0600)
	_, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
	if err == nil || !strings.Contains(err.Error(), "printable ASCII") || strings.Contains(err.Error(), providerSecret) || strings.Contains(f.requests(t), "PATCH ") {
		t.Fatalf("a key JSON would alter must not be sent: %v", err)
	}
}

// Live traffic can ban a connection right after its test ran out of credits.
func TestDoctorKeepsBanAfterFreshCreditFailure(t *testing.T) {
	f, _ := providerFixture(t, `[{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"testStatus":"active"}]`)
	f.t.Entry.Providers = nil
	put(t, filepath.Join(f.dir, "error-text-a1"), creditError, 0600)
	put(t, filepath.Join(f.dir, "auto-result"), "banned", 0600)
	if got := f.m.Checks(t.Context(), f.t, DoctorInput{RunTests: true}); !hasFailing(got, "connection", "a1", "current status banned") {
		t.Fatalf("a ban must fail doctor: %+v", got)
	}
}

// Every stored state against every fresh outcome. Each row holds one letter per
// outcome, in the order of outcomes.
func TestConnectionVerdict(t *testing.T) {
	outcomes := []string{"", "ok", "failed", "failed, credit", "unavailable", "refused", "error"}
	letters := map[health]string{healthUnknown: "n", healthUnsettled: "u", healthPassing: "p", healthOutOfCredits: "C", healthFailing: "F"}
	type row struct{ status, plain, credit string } // without and with credit text in lastError
	for provider, rows := range map[string][]row{
		"anthropic": {
			{"", "npFCuuu", "npFCuuu"},
			{"active", "npFCuuu", "npFCuuu"},
			{"unavailable", "npFCuuu", "npFCuuu"},
			{"error", "FpFCuFF", "CpFCCCC"},
			{"failed", "FpFCuFF", "FpFCuFF"},
			{"invalid", "FpFCuFF", "FpFCuFF"},
			{"banned", "FFFFFFF", "FFFFFFF"},
			{"expired", "FFFFFFF", "FFFFFFF"},
			{"Deactivated", "FFFFFFF", "FFFFFFF"},
			{"credits_exhausted", "CCFCCCC", "CCFCCCC"},
		},
		"gpu1": {
			{"", "npFFuuu", "npFFuuu"},
			{"active", "npFFuuu", "npFFuuu"},
			{"unavailable", "npFFuuu", "npFFuuu"},
			{"error", "FpFFuFF", "FpFFuFF"},
			{"failed", "FpFFuFF", "FpFFuFF"},
			{"invalid", "FpFFuFF", "FpFFuFF"},
			{"banned", "FFFFFFF", "FFFFFFF"},
			{"expired", "FFFFFFF", "FFFFFFF"},
			{"deactivated", "FFFFFFF", "FFFFFFF"},
			{"credits_exhausted", "npFFuuu", "npFFuuu"},
		},
	} {
		for _, r := range rows {
			for text, want := range map[string]string{"other-upstream": r.plain, creditError: r.credit} {
				for i, outcome := range outcomes {
					fresh, noCredit := strings.CutSuffix(outcome, ", credit")
					c := connection{ID: "a1", Provider: provider, Active: true, Test: r.status, lastError: text, testNoCredit: noCredit}
					v := c.judge(fresh)
					if got := letters[v.health]; got != want[i:i+1] {
						t.Errorf("%s, %q, %q, test %q: got %s, want %s", provider, r.status, text, outcome, got, want[i:i+1])
					}
					// An inactive or malformed connection always fails and
					// keeps the credit cause.
					c.Active = false
					if off := c.judge(fresh); off != (verdict{healthFailing, reasonInactive, v.noCredit}) {
						t.Errorf("inactive %s, %q, test %q: %+v", provider, r.status, outcome, off)
					}
					c.Malformed = true
					if off := c.judge(fresh); off != (verdict{healthFailing, reasonMalformed, v.noCredit}) {
						t.Errorf("malformed %s, %q, test %q: %+v", provider, r.status, outcome, off)
					}
				}
			}
		}
	}
	c := connection{Provider: "openai", Active: true, Test: "active", exhausted: true}
	if v := c.judge("ok"); v.health != healthOutOfCredits {
		t.Errorf("a status that the passing test cleared must stay reported: %+v", v)
	}
}

// doctor --test, the combo check and rotate judge one connection alike. rotate
// differs only where judge's comment or issue #665 says so.
func TestVerdictCallersAgree(t *testing.T) {
	for _, tc := range []struct {
		name, before, fresh, after string // stored before, test outcome, stored after
		fails, rotateFails         bool
		combo, note                string
	}{
		{"pass", "active", "ok", "", false, false, "no failing or inactive", ""},
		{"pass, then banned", "active", "ok", "banned", true, true, "stored status banned", ""},
		{"pass, then deactivated", "active", "ok", "deactivated", true, true, "stored status deactivated", ""},
		{"exhausted, pass, then banned", "credits_exhausted", "ok", "banned", true, true, "stored status banned", ""},
		{"pass, then exhausted", "active", "ok", "credits_exhausted", false, false, "out of credits", "out of credits"},
		{"pass, then error", "active", "ok", "error", false, true, "no failing or inactive", ""},
		{"skip on banned", "banned", "skip", "", true, true, "stored status banned", ""},
		{"skip on expired", "expired", "skip", "", true, true, "stored status expired", ""},
		{"skip on error", "error", "skip", "", false, false, "did not establish", "stored status error may"},
		{"skip on exhausted", "credits_exhausted", "skip", "", false, false, "did not establish", "stored status credits_exhausted may"},
		{"other failure", "active", "other-upstream", "", true, true, "failed its fresh test", ""},
		// A new key without credits is not usable yet (issue #665).
		{"credit failure", "active", creditError, "", false, true, "out of credits", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := func() (routeFixture, func() (Report, error)) {
				f, status := providerFixture(t, `[{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true,"apiKey":"x","testStatus":"`+tc.before+`"}]`)
				put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["anthropic/m"]}]`, 0600)
				put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"anthropic","model":"m","fullModel":"anthropic/m"}]`, 0600)
				switch tc.fresh {
				case "ok":
				case "skip":
					put(t, filepath.Join(f.dir, "skip-a1"), "", 0600)
				default:
					put(t, filepath.Join(f.dir, "error-text-a1"), tc.fresh, 0600)
				}
				if tc.after != "" {
					put(t, filepath.Join(f.dir, "auto-result"), tc.after, 0600)
				}
				return f, status
			}
			f, _ := start()
			got := f.m.Checks(t.Context(), f.t, DoctorInput{RunTests: true})
			failing := slices.ContainsFunc(got, func(x Finding) bool { return x.Subject == "a1" && x.Fails })
			x, ok := comboFinding(got, "x")
			if failing != tc.fails || !ok || x.Fails != tc.fails || !strings.Contains(x.Detail, tc.combo) {
				t.Errorf("want failing %v and a combo with %q: %+v", tc.fails, tc.combo, got)
			}
			f, status := start()
			res, err := f.m.ProviderRotate(t.Context(), f.t, "credits", status, false)
			if notes := strings.Join(res.Notes, " "); (err != nil) != tc.rotateFails || !strings.Contains(notes, tc.note) || res.Unsettled != strings.Contains(tc.note, "may") {
				t.Errorf("rotate: want failure %v and note %q: %v, %q", tc.rotateFails, tc.note, err, notes)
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
	put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"openai-compatible-chat-a","prefix":"g1","type":"openai-compatible"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai-compatible-chat-a/qwen","openai/gpt-x"]}]`, 0600)
	if got := checks(DoctorInput{}); len(fails(got, "onprem")) != 0 {
		t.Fatalf("an unguarded combo is not judged: %+v", got)
	}
	f.t.Entry.OnpremCombos = []string{"coding"}
	if got := checks(DoctorInput{}); !hasFailing(got, "onprem", "coding", "openai/gpt-x") {
		t.Fatalf("a cloud target in an on-premises combo fails: %+v", got)
	}
}

// An entry whose name has two API-key connections of its own provider is
// ambiguous, like providerRow refuses it; a same-named connection of another
// provider keeps the name-conflict message.
func TestDoctorProviderFindingsAmbiguousName(t *testing.T) {
	f, _ := providerFixture(t, `[{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true},{"id":"a2","provider":"anthropic","name":"credits","authType":"apikey","isActive":true}]`)
	got := f.m.Checks(t.Context(), f.t, DoctorInput{})
	if !hasFailing(got, "provider", "credits", "more than one connection named") {
		t.Fatalf("two connections of the entry's provider with its name must fail doctor: %+v", got)
	}
	mixed, _ := providerFixture(t, `[{"id":"a1","provider":"anthropic","name":"credits","authType":"apikey","isActive":true},{"id":"o1","provider":"openai","name":"credits","authType":"apikey","isActive":true}]`)
	if got := mixed.m.Checks(t.Context(), mixed.t, DoctorInput{}); len(fails(got, "provider")) != 0 {
		t.Fatalf("one connection of the entry's provider is no conflict, whatever else has its name: %+v", got)
	}
	f2, _ := providerFixture(t, `[{"id":"o1","provider":"openai","name":"credits","authType":"apikey","isActive":true}]`)
	got = f2.m.Checks(t.Context(), f2.t, DoctorInput{})
	if !hasFailing(got, "provider", "credits", "belongs to the provider openai") || len(fails(got, "provider")) != 1 {
		t.Fatalf("a same-named connection of another provider keeps the conflict message: %+v", got)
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
		{"banned, old credit text", row("anthropic", "true", "banned", creditError), "", false, false, 1},
		{"expired, old credit text", row("anthropic", "true", "expired", creditError), "", false, false, 1},
		{"invalid, old credit text", row("anthropic", "true", "invalid", creditError), "", false, false, 1},
		{"failed, old credit text", row("anthropic", "true", "failed", creditError), "", false, false, 1},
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

// Model the release's DELETE independently of the planner. Only the
// top-level models list is pruned, and an empty scope would widen access.
func fakeDeleteProvider(rows, combos []any, id string) []any {
	var provider string
	rows = slices.DeleteFunc(rows, func(v any) bool {
		r := v.(map[string]any)
		if r["id"] != id {
			return false
		}
		provider = str(r, "provider")
		return true
	})
	var peers []map[string]any
	for _, v := range rows {
		if r := v.(map[string]any); r["provider"] == provider {
			peers = append(peers, r)
		}
	}
	slices.SortStableFunc(peers, func(a, b map[string]any) int {
		x, _ := a["priority"].(float64)
		y, _ := b["priority"].(float64)
		if x != y {
			return int(x - y)
		}
		return strings.Compare(str(b, "updatedAt"), str(a, "updatedAt"))
	})
	for i, r := range peers {
		r["priority"] = i + 1
	}
	for _, v := range combos {
		for _, raw := range anyList(v.(map[string]any)["models"]) {
			step, _ := raw.(map[string]any)
			var kept []any
			for _, key := range anyList(step["allowedConnectionIds"]) {
				if key != id {
					kept = append(kept, key)
				}
			}
			if len(kept) > 0 {
				step["allowedConnectionIds"] = kept
			}
		}
	}
	return rows
}

const removeTarget = `{"id":"a","name":"credits","provider":"anthropic","authType":"apikey","priority":1,"apiKey":"fake-private","lastError":"private gateway failure"}`
const removeRows = `[` + removeTarget + `,{"id":"b","name":"older","provider":"anthropic","isActive":true,"priority":5,"updatedAt":"2026-01-01","apiKey":"fake-masked","group":"lab","maxConcurrent":4,"proxyEnabled":false,"perKeyProxyEnabled":true,"providerSpecificData":{"x":"private-value"}},{"id":"c","name":"newer","provider":"anthropic","priority":5,"updatedAt":"2026-01-02"},{"id":"d","name":"other","provider":"openai","priority":8}]`
const removeCombos = `[{"id":"x","name":"coding","models":[{"id":"mixed","model":"anthropic/m","allowedConnectionIds":["a","b"]},{"id":"sole","allowedConnectionIds":["a"]},{"id":"pinned","connectionId":"a"}],"routes":{"chat":{"models":[{"id":"mirror","connectionId":"a"}]},"embeddings":{"models":[{"id":"both","allowedConnectionIds":["a","b"]},{"id":"only","allowedConnectionIds":["a"]}]}}}]`

func TestProviderRemovePlan(t *testing.T) {
	f, _ := providerFixture(t, removeRows)
	put(t, filepath.Join(f.dir, "combos.json"), removeCombos, 0600)
	dry, err := f.m.ProviderRemove(t.Context(), f.t, "credits", true, nil)
	if err != nil || stateFiles(t, f) != "" || strings.Contains(f.requests(t), "DELETE") {
		t.Fatalf("dry run wrote or failed: %v", err)
	}
	plan := strings.Join(dry.Plan, " ")
	for _, want := range []string{"DELETE /api/providers/a", "older priority 5 to 2", "newer priority 5 to 1", "coding", "chat step 1", "chat step 2", "chat step 3", "embeddings step 1", "embeddings step 2", "proxy", "quota", "model data"} {
		if !strings.Contains(plan, want) {
			t.Errorf("missing %s in %s", want, plan)
		}
	}
	res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := load(t, res.Snapshot)
	var backup struct {
		Objects struct{ Steps []map[string]any }
	}
	if err := json.Unmarshal([]byte(snap), &backup); err != nil || len(backup.Objects.Steps) != 5 {
		t.Fatal("missing affected steps", err)
	}
	for _, step := range backup.Objects.Steps {
		if _, ok := step["id"]; ok || step["step"] == nil || step["endpoint"] == nil {
			t.Error("snapshot must identify steps only by position within a combo and endpoint")
		}
	}
	for _, want := range []string{"older", "newer", "group", "maxConcurrent", "proxyEnabled", "perKeyProxyEnabled", "anthropic/m", "connectionId", "embeddings", "allowedConnectionIds"} {
		if !strings.Contains(snap, want) {
			t.Errorf("missing %s in snapshot", want)
		}
	}
	notes := strings.Join(res.Notes, " ")
	for _, want := range []string{"embeddings step 1", "embeddings step 2", "without a connection", "b (older, anthropic, on)", "dashboard", "not revoked", "providers.credits"} {
		if !strings.Contains(notes, want) {
			t.Errorf("missing %s in %s", want, notes)
		}
	}
	for _, bad := range []string{"fake-private", "fake-masked", "private-value", "private gateway failure", "mirror", "mixed", "pinned", "\"other\""} {
		if strings.Contains(snap+plan+notes, bad) {
			t.Fatal("unrelated or sensitive data exposed")
		}
	}
	if strings.Contains(notes, "unexpected priority") {
		t.Error(notes)
	}
}

func TestProviderRemoveDrift(t *testing.T) {
	for name, next := range map[string]string{
		"edit":      strings.Replace(removeRows, "lab", "changed", 1),
		"rename":    strings.Replace(removeRows, "older", "edited", 1),
		"priority":  strings.Replace(removeRows, `"priority":5`, `"priority":2`, 1),
		"delete":    "[" + removeTarget + "]",
		"add":       strings.TrimSuffix(removeRows, "]") + `,{"id":"extra","provider":"anthropic"}]`,
		"combo":     strings.Replace(removeCombos, "anthropic/m", "anthropic/n", 1),
		"route":     strings.Replace(removeCombos, "both", "different", 1),
		"new-ref":   strings.Replace(removeCombos, `"models":[`, `"models":[{"connectionId":"a"},`, 1),
		"unrelated": strings.Replace(removeRows, "other", "changed", 1),
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := providerFixture(t, removeRows)
			put(t, filepath.Join(f.dir, "combos.json"), removeCombos, 0600)
			file := "connections-next.json"
			if strings.Contains(next, "coding") {
				file = "combos-next.json"
			}
			put(t, filepath.Join(f.dir, file), next, 0600)
			_, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
			if name == "unrelated" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), "rerun") || strings.Contains(f.requests(t), "DELETE") {
				t.Fatalf("expected refusal before DELETE: %v", err)
			}
		})
	}
}

func TestProviderRemoveFailures(t *testing.T) {
	for flag, want := range map[string]string{"scope-refused": "admin", "delete-fail": "500", "read-fail": "read", "frozen": "still on the gateway", "cleanup-fail": "did not finish", "priority-drift": "older"} {
		t.Run(flag, func(t *testing.T) {
			f, _ := providerFixture(t, removeRows)
			put(t, filepath.Join(f.dir, "combos.json"), removeCombos, 0600)
			put(t, filepath.Join(f.dir, flag), "true", 0600)
			res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
			if flag == "priority-drift" {
				if err != nil || !strings.Contains(strings.Join(res.Notes, " "), want) {
					t.Fatalf("unexpected priority: %v %v", err, res.Notes)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "private gateway failure") {
				t.Fatalf("wrong error: %v", err)
			}
			if flag == "scope-refused" {
				if stateFiles(t, f) != "" || strings.Contains(f.requests(t), "DELETE") {
					t.Fatal("scope refusal too late")
				}
				return
			}
			if res.Snapshot == "" || !strings.Contains(err.Error(), res.Snapshot) {
				t.Fatalf("missing snapshot: %v", err)
			}
		})
	}
}

func TestProviderRemoveSelection(t *testing.T) {
	const alternate = `{"id":"z","provider":"openai","authType":"apikey","name":"credits"}`
	for _, tc := range []struct {
		name, rows, want string
		configured       bool
	}{
		{"removed entry", "[" + alternate + "]", "", false},
		{"provider narrows", "[" + alternate + "," + removeTarget + "]", "", true},
		{"ambiguous", "[" + alternate + "," + removeTarget + "]", "Rename", false},
		{"unknown", "[]", "no Anthropic or OpenAI API-key connection matches credits. Check the provider and name with dot ai gateway routes", false},
		{"entry of another provider", "[" + alternate + "]", "providers.credits limits the search to the provider anthropic, and the gateway's API-key connection of that name belongs to the provider openai", true},
		{"entry without a connection", "[]", "no API-key connection of the provider anthropic matches credits, and the config entry providers.credits limits", true},
		{"login", "[" + strings.Replace(removeTarget, "apikey", "oauth", 1) + "]", "no API-key connection of the provider anthropic matches credits", true},
		{"other provider", "[" + strings.Replace(alternate, "openai", "other", 1) + "]", "routes", false},
		{"entry and an unsupported provider", "[" + strings.Replace(alternate, "openai", "other", 1) + "]", "no API-key connection of the provider anthropic matches credits", true},
		{"entry and a login of another provider", "[" + strings.Replace(alternate, "apikey", "oauth", 1) + "]", "no API-key connection of the provider anthropic matches credits", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := providerFixture(t, tc.rows)
			if !tc.configured {
				f.t.Entry.Providers = nil
			}
			res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || stateFiles(t, f) != "" || strings.Contains(f.requests(t), "DELETE") {
					t.Fatalf("unexpected result %v", err)
				}
				return
			}
			id := "z"
			if tc.configured {
				id = "a"
			}
			notes := strings.Join(res.Notes, " ")
			if err != nil || !strings.Contains(f.requests(t), "DELETE /api/providers/"+id) || strings.Contains(notes, "providers.credits") != tc.configured {
				t.Fatalf("unexpected removal: %+v %v", res, err)
			}
		})
	}
}

func TestProviderRemoveDeadIDs(t *testing.T) {
	f, _ := providerFixture(t, removeRows)
	// A previous deletion left an ID in a route and a scoped chat step.
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"x","name":"coding","models":[{"id":"pruned","allowedConnectionIds":["a","gone"]}],"routes":{"embeddings":{"models":[{"id":"retained","allowedConnectionIds":["gone","a"]},{"id":"live","allowedConnectionIds":["a","b"]},{"id":"locked","connectionId":"a","allowedConnectionIds":["a","b"]}]}}}]`, 0600)
	for _, dry := range []bool{true, false} {
		res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", dry, nil)
		if err != nil {
			t.Fatal(err)
		}
		check := func(lines []string) {
			t.Helper()
			for step, want := range map[string]string{"chat step 1": "gone (not on the gateway)", "embeddings step 1": "gone (not on the gateway)", "embeddings step 3": "without a connection", "embeddings step 2": "b (older, anthropic, on)"} {
				if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, " "+step+":") && strings.Contains(line, want) }) {
					t.Errorf("missing status for %s: %v", step, lines)
				}
			}
		}
		check(res.Plan)
		if !dry {
			check(res.Notes)
			var rows []map[string]any
			if err := json.Unmarshal([]byte(load(t, filepath.Join(f.dir, "combos.json"))), &rows); err != nil {
				t.Fatal(err)
			}
			ids := anyList(anyList(rows[0]["models"])[0].(map[string]any)["allowedConnectionIds"])
			if len(ids) != 1 || ids[0] != "gone" {
				t.Fatalf("expected pruning despite dead sibling, got %v", ids)
			}
		}
	}
}

func TestProviderRemoveSiblingStatus(t *testing.T) {
	const rows = `[
` + removeTarget + `,
	{"id":"b","name":"active","provider":"anthropic","isActive":true,"priority":1},
	{"id":"c","name":"disabled","provider":"anthropic","isActive":false,"priority":2},
	{"id":"d","name":"empty","provider":"anthropic","isActive":true,"testStatus":"credits_exhausted","lastError":"private-error","priority":3},
	{"id":"e","name":"other","provider":"openai","isActive":true,"priority":1},
	{"id":"f","name":"unclear","provider":"anthropic","isActive":"true","priority":4}]`
	f, _ := providerFixture(t, rows)
	combos := strings.ReplaceAll(removeCombos, `["a","b"]`, `["a","b","c","d","e","gone","f"]`)
	combos = strings.Replace(combos, `"id":"both"`, `"id":"both","connectionId":"e"`, 1)
	put(t, filepath.Join(f.dir, "combos.json"), combos, 0600)
	for _, dry := range []bool{true, false} {
		res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", dry, nil)
		if err != nil {
			t.Fatal(err)
		}
		check := func(lines []string) {
			t.Helper()
			for _, step := range []string{"chat step 1:", "embeddings step 1:"} {
				i := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, step) })
				if i < 0 {
					t.Fatalf("missing %s", step)
				}
				for _, want := range []string{"b (active, anthropic, on)", "c (disabled, anthropic, off)", "d (empty, anthropic, on, testStatus credits_exhausted)", "e (other, openai, on)", "gone (not on the gateway)", "f (unclear, anthropic, unknown)", "does not check whether these connections can serve the step"} {
					if !strings.Contains(lines[i], want) {
						t.Errorf("missing %s for %s", want, step)
					}
				}
				if strings.Contains(step, "embeddings") && !strings.Contains(lines[i], "pins e (other, openai, on)") {
					t.Error("missing pin details")
				}
			}
			for _, bad := range []string{"usable", "working connection", "private-error"} {
				if strings.Contains(strings.Join(lines, " "), bad) {
					t.Errorf("unexpected %s", bad)
				}
			}
		}
		check(res.Plan)
		if !dry {
			check(res.Notes)
		}
	}
}

func TestProviderRemovePrivateStep(t *testing.T) {
	target := "https://" + "fake-user" + "@" + "example.invalid/private-path?fake-query"
	for _, tc := range []struct{ name, fields string }{
		{"bare", `"model":"` + target + `"`},
		{"prefixed", `"model":"openai/` + target + `"`},
		{"pattern", `"kind":"provider-wildcard","providerId":"openai","modelPattern":"openai/` + target + `"`},
		{"split", `"kind":"provider-wildcard","providerId":"https:","modelPattern":"` + strings.TrimPrefix(target, "https:/") + `"`},
	} {
		for _, endpoint := range []string{"chat", "embeddings"} {
			t.Run(tc.name+"/"+endpoint, func(t *testing.T) {
				step := `{"id":"mixed",` + tc.fields + `,"allowedConnectionIds":["a","b"]}`
				body := `"models":[` + step + `]`
				if endpoint != "chat" {
					body = `"models":[],"routes":{"embeddings":{` + body + `}}`
				}
				steps := `[{"id":"x","name":"coding",` + body + `}]`
				for _, drift := range []bool{true, false} {
					f, _ := providerFixture(t, removeRows)
					put(t, filepath.Join(f.dir, "combos.json"), steps, 0600)
					if drift {
						put(t, filepath.Join(f.dir, "combos-next.json"), strings.Replace(steps, "fake-query", "changed", 1), 0600)
					} else {
						put(t, filepath.Join(f.dir, "combos-after.json"), steps, 0600)
					}
					res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
					if drift {
						if err == nil || !strings.Contains(err.Error(), "Rerun") || strings.Contains(f.requests(t), "DELETE") {
							t.Fatal("query change must stop DELETE")
						}
					} else if (endpoint == "chat") != (err != nil) || err != nil && !strings.Contains(err.Error(), "did not finish cleanup") {
						t.Fatal("unexpected read-back verdict")
					}
					snap := load(t, res.Snapshot)
					output := strings.Join(res.Plan, " ") + strings.Join(res.Notes, " ") + fmt.Sprint(err)
					for _, bad := range []string{"fake-user", "example.invalid", "private-path", "fake-query", "https:"} {
						if strings.Contains(snap+output, bad) {
							t.Error("exposed part of URL")
						}
					}
					if !strings.Contains(snap, "(omitted: URL)") || strings.Contains(tc.fields, "modelPattern") && !strings.Contains(output, "(omitted: URL)") {
						t.Error("missing omission marker")
					}
				}
			})
		}
	}
}

func TestProviderRemoveEmptiedList(t *testing.T) {
	f, _ := providerFixture(t, removeRows)
	put(t, filepath.Join(f.dir, "combos.json"), removeCombos, 0600)
	put(t, filepath.Join(f.dir, "combos-after.json"), strings.Replace(removeCombos, `["a","b"]`, `[]`, 1), 0600)
	res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
	if err != nil || !slices.ContainsFunc(res.Notes, func(note string) bool {
		return strings.Contains(note, "chat step 1:") && strings.Contains(note, "unrestricted") && !strings.Contains(note, "without a connection")
	}) {
		t.Fatal("empty read-back list must be unrestricted")
	}
}

func TestProviderRemoveShiftedStep(t *testing.T) {
	f, _ := providerFixture(t, removeRows)
	put(t, filepath.Join(f.dir, "combos.json"), removeCombos, 0600)
	edited := strings.Replace(removeCombos, `"models":[`, `"models":[{"id":"inserted","allowedConnectionIds":["b"]},`, 1)
	put(t, filepath.Join(f.dir, "combos-after.json"), edited, 0600)
	_, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
	if err == nil || !strings.Contains(err.Error(), "did not finish cleanup of combo coding chat step 2.") || !strings.Contains(f.requests(t), "DELETE") {
		t.Fatalf("expected failed cleanup of the shifted step, got %v", err)
	}
}

func TestProviderRemoveGeneratedID(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f, _ := providerFixture(t, removeRows)
			model := "https://" + "fake-user" + "@" + "example.invalid/model?fake-query"
			// Listed form from 3.8.55 buildStepId when the input has no ID.
			generated := strings.Join([]string{"coding-model-1-https", "fake-user", "example-invalid-model", "fake-query"}, "-")
			if fail {
				model = "anthropic/new-model"
			} // The stored ID predates the model edit.
			steps := strings.NewReplacer("mixed", generated, "anthropic/m", model).Replace(removeCombos)
			put(t, filepath.Join(f.dir, "combos.json"), steps, 0600)
			if fail {
				put(t, filepath.Join(f.dir, "cleanup-fail"), "true", 0600)
			}
			for _, dry := range []bool{true, false} {
				var shown []string
				res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", dry, func(line string) { shown = append(shown, line) })
				if (err != nil) != (fail && !dry) {
					t.Fatal("unexpected removal result")
				}
				output := strings.Join(shown, " ") + strings.Join(res.Plan, " ") + strings.Join(res.Notes, " ")
				if !dry {
					output += load(t, res.Snapshot)
				}
				if err != nil {
					if !strings.Contains(err.Error(), "combo coding chat step 1") {
						t.Fatal("missing step location")
					}
					output += err.Error()
				}
				if strings.Contains(output, "fake-user") || strings.Contains(output, "fake-query") {
					t.Error("generated ID exposed URL components")
				}
			}
		})
	}
}

func TestProviderRemoveWildcardSnapshot(t *testing.T) {
	f, _ := providerFixture(t, removeRows)
	const wildcard = `[{"id":"x","name":"coding","models":[{"kind":"provider-wildcard","providerId":"openai","modelPattern":"*","connectionId":"a"},{"id":"coding-wildcard-2-https-fake-user-example-invalid-fake-query","kind":"provider-wildcard","providerId":"https:","modelPattern":"/fake-user@example.invalid/*?fake-query","allowedConnectionIds":["a"]}]}]`
	put(t, filepath.Join(f.dir, "combos.json"), wildcard, 0600)
	t.Run("drift", func(t *testing.T) {
		other, _ := providerFixture(t, removeRows)
		put(t, filepath.Join(other.dir, "combos.json"), wildcard, 0600)
		put(t, filepath.Join(other.dir, "combos-next.json"), strings.Replace(wildcard, `"modelPattern":"*"`, `"modelPattern":"variant-*"`, 1), 0600)
		if _, err := other.m.ProviderRemove(t.Context(), other.t, "credits", false, nil); err == nil || !strings.Contains(err.Error(), "Rerun") || strings.Contains(other.requests(t), "DELETE") {
			t.Fatal("pattern change must stop DELETE")
		}
	})
	res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, lines := range [][]string{res.Plan, res.Notes} {
		if !strings.Contains(strings.Join(lines, " "), "provider-wildcard openai/*") {
			t.Error("missing wildcard target")
		}
	}
	data := load(t, res.Snapshot)
	if strings.Contains(data+strings.Join(res.Plan, " ")+strings.Join(res.Notes, " "), "fake-user") || strings.Contains(data, "fake-query") {
		t.Error("exposed URL components from a split wildcard")
	}
	for _, value := range []string{"provider-wildcard", "modelPattern", "openai", `"*"`} {
		if !strings.Contains(data, value) {
			t.Errorf("missing %s", value)
		}
	}
}

func TestProviderRemoveShiftedCleanStep(t *testing.T) {
	f, _ := providerFixture(t, removeRows)
	put(t, filepath.Join(f.dir, "combos.json"), removeCombos, 0600)
	edited := strings.Replace(removeCombos, `["a","b"]`, `["b"]`, 1)
	edited = strings.Replace(edited, `"models":[`, `"models":[{"id":"inserted","allowedConnectionIds":["b"]},`, 1)
	put(t, filepath.Join(f.dir, "combos-after.json"), edited, 0600)
	res, err := f.m.ProviderRemove(t.Context(), f.t, "credits", false, nil)
	if err != nil || !strings.Contains(strings.Join(res.Notes, " "), "combo coding chat step 2: the gateway removed") {
		t.Fatal("cleaned step must use the read-back position")
	}
}

package aimodels

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "fake-model-credential-626"

func TestResolveKey(t *testing.T) {
	dir := t.TempDir()
	src := KeySource{Env: "DOT_MODELS_FIXTURE_UNSET_626", DotEnv: filepath.Join(dir, "keys.env")}
	t.Setenv("OTHER_TOKEN", "unchanged")
	if got := resolveKey("qwen", src); got != "" {
		t.Fatal("absent env file supplied a key")
	}
	if resolveKey("qwen", KeySource{Env: src.Env, DotEnv: dir}) != "" {
		t.Fatal("accepted non-file key source")
	}
	if err := os.WriteFile(src.DotEnv, []byte("OTHER_TOKEN=other\nexport "+src.Env+" = 'file#key=value'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if resolveKey("qwen", src) != "file#key=value" {
		t.Fatal("named assignment missing")
	}
	if os.Getenv("OTHER_TOKEN") != "unchanged" {
		t.Fatal("dotenv changed process environment")
	}
	for _, line := range []string{"OTHER_TOKEN=other", src.Env + "='unclosed", src.Env + "= # empty"} {
		modelFile(t, src.DotEnv, line)
		if resolveKey("qwen", src) != "" {
			t.Fatal("missing or malformed key was accepted")
		}
	}
	t.Setenv(src.Env, "environment")
	if resolveKey("qwen", src) != "environment" {
		t.Fatal("env must win over file")
	}
	t.Setenv(src.Env, "")
	if resolveKey("qwen", src) != "" {
		t.Fatal("an empty but set variable must not fall back to the file")
	}
	if resolveKey("qwen", KeySource{Literal: testKey}) != testKey {
		t.Fatal("missing literal")
	}
}

func TestProbeRequest(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong request target or headers")
		}
		var body struct {
			Model    string
			Tokens   int `json:"max_tokens"`
			Messages []map[string]string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Tokens != 1 || body.Model != "coding" || len(body.Messages) != 1 || body.Messages[0]["role"] != "user" {
			t.Error("invalid chat completion request")
		}
		w.Header().Set("X-Omniroute-Provider", "backend-1")
		w.Header().Set("X-Omniroute-Model", "gateway-route")
		fmt.Fprint(w, `{"model":"org/deepseek-v4.1-flash"}`)
	}))
	defer srv.Close()
	target := Target{BaseURL: srv.URL + "/v1/", Model: "coding"}
	got, err := probe(t.Context(), target, testKey)
	if err != nil || got.ResolvedModel != "org/deepseek-v4.1-flash" || got.Provider != "backend-1" || got.GatewayModel != "gateway-route" || calls.Load() != 1 {
		t.Fatalf("missing response data: %+v, %v", got, err)
	}
}

func TestProbeAgentKeyFile(t *testing.T) {
	const name = "DOT_MODELS_KEY_633"
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		agent, scenario, file, want string
	}{
		{"qwen", "duplicate", name + "=old\n" + name + "=current", "current"},
		{"qwen", "comment", name + "=current#comment", "current"},
		{"qwen", "backticks", name + "=`current#inside` #outside", "current#inside"},
		{"qwen", "quoted", name + "=old\nexport " + name + " = \"current#inside\" #outside", "current#inside"},
		{"qwen", "cleared", name + "=old\n" + name + "=#cleared", ""},
		{"qwen", "unrelated multiline", "OTHER='long\n" + name + "=wrong\nvalue'", ""},
		{"jcode", "duplicate", name + "=first\n" + name + "=second", "first"},
		{"jcode", "empty", name + "=''", ""},
		{"jcode", "literal hash", name + "=first #suffix", "first #suffix"},
		{"jcode", "boundary", name + "=" + string(utf8BOM) + "'current' ", "current"},
		{"jcode", "exact assignment", "export " + name + "=old\n " + name + "=other\n" + name + " =wrong\n" + name + "=current", "current"},
		{"jcode", "first usable", name + "=''\n" + name + "=\" first \"\n" + name + "=second", "first"},
	} {
		t.Run(tc.agent+"/"+tc.scenario, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "agent.env")
			modelFile(t, file, tc.file+"\n")
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+tc.want {
					t.Error("request used the wrong assignment")
				}
				fmt.Fprint(w, `{"model":"observed"}`)
			}))
			defer srv.Close()
			target := Target{Agent: tc.agent, BaseURL: srv.URL, Model: "coding", Key: KeySource{Env: name, DotEnv: file}}
			got := newProbeCache().run(t.Context(), target, time.Second)
			if tc.want == "" {
				if calls.Load() != 0 || got.failure == nil || got.failure.status != "auth-missing" {
					t.Fatal("missing or cleared key must prevent a request")
				}
			} else if calls.Load() != 1 || got.failure != nil {
				t.Fatal("expected one successful probe")
			}
		})
	}
}

func TestResolveKeyInvalidFile(t *testing.T) {
	const name = "DOT_MODELS_INVALID_633"
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	modelFile(t, "relative.env", name+"=relative\n")
	if resolveKey("qwen", KeySource{Env: name, DotEnv: "relative.env"}) != "" {
		t.Fatal("accepted a relative key file")
	}
	src := KeySource{Env: name, DotEnv: filepath.Join(t.TempDir(), "large.env")}
	modelFile(t, src.DotEnv, name+"=stale\n"+strings.Repeat(" ", 4<<20))
	if resolveKey("qwen", src) != "" {
		t.Fatal("partial file supplied a stale key")
	}
	if jcodeFileKey("export KEY=other", "export KEY") != "" {
		t.Fatal("invalid jcode variable name was accepted")
	}
}

func TestProbeCacheQuery(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.RawQuery {
		case "route=/":
			fmt.Fprint(w, `{"model":"slash"}`)
		case "route=":
			fmt.Fprint(w, `{"model":"empty"}`)
		default:
			t.Error("probe changed the query")
		}
	}))
	defer srv.Close()
	opts := Options{Home: t.TempDir(), Probe: true, History: true}
	target := Target{Agent: "qwen", BaseURL: srv.URL + "/private-route?route=/", Model: "coding", Key: KeySource{Literal: testKey}}
	other, same := target, target
	other.Agent, other.BaseURL = "pi", srv.URL+"/private-route?route="
	same.Agent, same.BaseURL = "jcode", srv.URL+"/private-route/?route="
	report := inspectFixture(t, opts, target, other, same)
	if calls.Load() != 2 || report.Agents[0].ResolvedModel != "slash" || report.Agents[1].ResolvedModel != "empty" || report.Agents[2].ResolvedModel != "empty" {
		t.Fatal("query slashes must distinguish routes and path slashes must not")
	}
	target.BaseURL = other.BaseURL
	invalid := target
	invalid.Agent, invalid.BaseURL = "opencode", "https://private-user:private-pass@example.invalid/private-route?route=/"
	report = inspectFixture(t, opts, target, invalid)
	if len(report.History) != 1 || report.History[0].Field != "resolved_model" {
		t.Fatal("expected a recorded model change")
	}
	raw, err := os.ReadFile(filepath.Join(opts.Home, ".local", "share", "dotfiles", "ai", "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{testKey, "private-user", "private-pass", "private-route", "route="} {
		if strings.Contains(string(out)+string(raw), private) {
			t.Fatal("request data escaped into the report or state")
		}
	}
}

func TestProbeFailures(t *testing.T) {
	var escaped atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { escaped.Store(true) }))
	defer elsewhere.Close()
	for _, tc := range []struct {
		code       int
		body, want string
	}{
		{401, testKey, "auth-rejected"},
		{403, "forbidden", "auth-rejected"},
		{404, `{"error":{"code":"model_not_found"}}`, "model-unknown"},
		{400, `{"error":{"message":"The model 'coding' does not exist"}}`, "model-unknown"},
		{400, `{"detail":"The model 'coding' does not exist"}`, "model-unknown"},
		{404, `{"detail":"model not found"}`, "model-unknown"},
		{404, `{"detail":{"example":"unknown model"}}`, "unreachable"},
		{404, `{"detail":"route not found"}`, "unreachable"},
		{404, "route not found", "unreachable"},
		{404, `{"model":"coding","error":"route not found"}`, "unreachable"},
		{404, "model coding not found", "model-unknown"},
		{400, `{"error":{"message":"invalid token limit for this model"}}`, "unreachable"},
		{429, testKey, "unreachable"},
		{307, "", "unreachable"},
		{200, `{"model":"` + testKey + `"}`, "unreachable"},
		{200, `{"model":""}`, "unreachable"},
		{200, "not json", "unreachable"},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", elsewhere.URL)
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			target := Target{Agent: "pi", Model: "coding", BaseURL: srv.URL + "/v1?secret=" + testKey, Key: KeySource{Literal: testKey}}
			report, err := Inspect(t.Context(), []Target{target}, Options{Home: t.TempDir(), Probe: true})
			data, _ := json.Marshal(report)
			if strings.Contains(string(data)+fmt.Sprint(err), testKey) {
				t.Fatal("secret leaked on failure")
			}
			if err != nil || len(report.Agents) != 1 || report.Agents[0].Status != tc.want {
				t.Fatalf("got %s %v", data, err)
			}
			if tc.code >= 300 && report.Agents[0].HTTPStatus != tc.code {
				t.Fatalf("missing HTTP status %d", tc.code)
			}
		})
	}
	if escaped.Load() {
		t.Fatal("request followed a redirect")
	}
}

func TestProbeTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer srv.Close()
	start := time.Now()
	report, err := Inspect(t.Context(), []Target{{Agent: "pi", BaseURL: srv.URL, Model: "coding", Key: KeySource{Literal: testKey}}}, Options{Home: t.TempDir(), Probe: true, Timeout: 40 * time.Millisecond})
	if err != nil || report.Agents[0].Status != "unreachable" || time.Since(start) > 900*time.Millisecond {
		t.Fatalf("timeout not enforced: %v %v", report, err)
	}
}

func TestProbeInvalidTargetsAndResponseLimit(t *testing.T) {
	for _, base := range []string{"file:///tmp/example", "://invalid", "https://user:" + testKey + "@example.invalid/v1"} {
		target := Target{Agent: "pi", BaseURL: base, Model: "coding", Key: KeySource{Literal: testKey}}
		row := inspectFixture(t, Options{Home: t.TempDir(), Probe: true}, target).Agents[0]
		if row.Endpoint != "" || row.Status != "unreachable" {
			t.Fatal("accepted an unsafe endpoint")
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"model":"example"}`, strings.Repeat(" ", 1<<20))
	}))
	defer srv.Close()
	_, err := probe(t.Context(), Target{BaseURL: srv.URL, Model: "coding"}, testKey)
	if err == nil || err.Error() != "unreachable" {
		t.Fatal("oversize response was trusted")
	}
}

package aideploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

const (
	sendKey   = "synthetic-inference-key"
	replyText = "private-reply-text"
)

// sendFixture has two gateways in front of one backend. Each has the combo
// "fast" with a primary and a fallback, under names of its own.
type sendFixture struct {
	Store
	t        *testing.T
	file     deployment
	mu       sync.Mutex
	requests []string // gateway and requested model of each POST, under mu
	// answer gives the reply to one POST. The default is the asked model, and
	// the primary for the combo.
	answer func(w http.ResponseWriter, gateway, model string)
	// targets of the combo, to make a configuration check differ.
	targets []string
}

func reply(served, usage string) string {
	return fmt.Sprintf(`{"model":%q,"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]%s}`, served, replyText+" "+sendKey, usage)
}

func newSendFixture(t *testing.T) *sendFixture {
	t.Helper()
	t.Setenv("LAB_TOKEN", "oma_fixture_send")
	t.Setenv("LAB_KEY", sendKey)
	f := &sendFixture{t: t, targets: []string{"a", "b"}}
	f.answer = func(w http.ResponseWriter, _, model string) {
		if model == "fast" {
			model = "x/a"
		}
		_, _ = io.WriteString(w, reply("served-"+model[strings.Index(model, "/")+1:], ""))
	}
	home := t.TempDir()
	entries := map[string]config.GatewayConfig{}
	for _, gateway := range []string{"east", "west"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
				f.post(w, r, gateway)
				return
			}
			if r.Method != http.MethodGet {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
			switch r.URL.Path {
			case "/api/settings":
				fmt.Fprint(w, `{}`)
			case "/api/monitoring/health":
				fmt.Fprint(w, `{"version":"3.8.55"}`)
			case "/api/providers":
				fmt.Fprint(w, `{"connections":[]}`)
			case "/api/provider-nodes":
				fmt.Fprintf(w, `{"nodes":[{"id":"gpu","prefix":%q,"baseUrl":"http://127.0.0.1:9/v1"}],"total":1}`, gateway)
			case "/api/combos":
				var steps []string
				for i, target := range f.targets {
					steps = append(steps, fmt.Sprintf(`{"kind":"model","id":"s%d","model":"%s/%s"}`, i, gateway, target))
				}
				fmt.Fprintf(w, `{"combos":[{"id":"c","name":"fast","models":[%s],"hiddenMembers":[]}]}`, strings.Join(steps, ","))
			case "/api/models":
				fmt.Fprint(w, `{"models":[{"provider":"gpu","fullModel":"gpu/a","model":"a"},{"provider":"gpu","fullModel":"gpu/b","model":"b"}]}`)
			case "/api/provider-models":
				fmt.Fprint(w, `{"models":[],"hiddenModelsByProvider":{}}`)
			default:
				t.Errorf("unexpected GET %s", r.URL.Path)
				w.WriteHeader(404)
			}
		}))
		t.Cleanup(server.Close)
		entries[gateway] = config.GatewayConfig{URL: server.URL + "/v1", Version: "3.8.55", TokenEnv: "LAB_TOKEN"}
	}
	f.Store = Store{Home: home, Gateways: config.GatewaysConfig{Entries: entries}, Getenv: func(string) string { return "" }, Manager: aigateway.New(home, "linux", true)}

	var profiles aiprofiles.Document
	f.example("model-profiles/profiles.json", &profiles)
	var d aidecisions.Decision
	f.example("ai-decisions/decision.json", &d)
	d.Choices[0].Fallbacks = []aidecisions.Selection{{Profile: profiles.Profiles[1].ID}}
	d.Choices[0].Exceptions = append(d.Choices[0].Exceptions, aidecisions.Exception{Profile: profiles.Profiles[1].ID, Code: "no-evidence", Reason: "Synthetic."})
	f.file = deployment{Schema: "dot.ai.deployment/v1", Scope: d.Scope}
	for i, selection := range []*aidecisions.Selection{&d.Choices[0].Primary, &d.Choices[0].Fallbacks[0]} {
		selection.Routes, profiles.Profiles[i].Routes = nil, nil
		for _, gateway := range []string{"east", "west"} {
			name := []string{"a", "b"}[i]
			model := gateway + "/" + name
			selection.Routes = append(selection.Routes, aidecisions.Route{Gateway: gateway, Model: model})
			profiles.Profiles[i].Routes = append(profiles.Profiles[i].Routes, aiprofiles.Route{Gateway: gateway, Model: model, Fallback: "none"})
			f.file.Served = append(f.file.Served, servedEntry{Gateway: gateway, Model: model, Accept: []string{"served-" + name}})
		}
	}
	for _, gateway := range []string{"east", "west"} {
		f.file.Bindings = append(f.file.Bindings, binding{Task: "coding", Gateway: gateway, Combo: "fast"})
		f.file.Requests = append(f.file.Requests, requestEntry{Gateway: gateway, KeyEnv: "LAB_KEY"})
	}
	if _, err := aiprofiles.NewCatalog(home).Import(f.write("profiles", profiles), false); err != nil {
		t.Fatal(err)
	}
	if _, err := (aidecisions.Store{Home: home}).Select(f.write("decision", d), false, false); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *sendFixture) example(name string, into any) {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join("../../docs/examples", name))
	if err == nil {
		err = json.Unmarshal(data, into)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *sendFixture) write(name string, v any) string {
	f.t.Helper()
	data, err := json.Marshal(v)
	path := filepath.Join(f.Home, name+".json")
	if err == nil {
		err = os.WriteFile(path, data, 0600)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *sendFixture) post(w http.ResponseWriter, r *http.Request, gateway string) {
	var body struct {
		Model     string                     `json:"model"`
		Stream    bool                       `json:"stream"`
		MaxTokens int                        `json:"max_tokens"`
		Tools     []any                      `json:"tools"`
		Messages  []struct{ Content string } `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Stream || body.MaxTokens != 16 || len(body.Tools) != 0 || len(body.Messages) != 1 {
		f.t.Errorf("request = %+v, %v", body, err)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer "+sendKey {
		f.t.Errorf("authorization = %q", got)
	}
	f.mu.Lock()
	f.requests = append(f.requests, gateway+" "+body.Model)
	f.mu.Unlock()
	f.answer(w, gateway, body.Model)
}

// sent returns the requests so far. A handler that drops its connection gives
// the client no order to rely on.
func (f *sendFixture) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *sendFixture) adopt(opts Options) (Report, error) {
	f.t.Helper()
	return f.Adopt(f.t.Context(), "coding-v1", f.write("deployment", f.file), opts)
}

// private checks that no key, reply text or URL is shown or stored.
func (f *sendFixture) private(r Report) {
	f.t.Helper()
	text, err := json.Marshal(r)
	if err != nil {
		f.t.Fatal(err)
	}
	stored, _ := os.ReadFile(filepath.Join(f.Home, ".local/share/dotfiles/ai/adoptions.json"))
	for _, bad := range []string{sendKey, replyText, "LAB_KEY", "http:", "oma_", f.Home} {
		if strings.Contains(string(text)+string(stored), bad) {
			f.t.Errorf("%q is in %s %s", bad, text, stored)
		}
	}
}

func served(r Report) map[string]string {
	out := map[string]string{}
	for _, c := range r.Receipt.Checks {
		if c.Type == "served" {
			out[c.Gateway+" "+c.Name] = c.Status + " " + c.Code
		}
	}
	return out
}

func TestSendAdoptsWhenThePrimaryAnswers(t *testing.T) {
	f := newSendFixture(t)
	var announced []string
	r, err := f.adopt(Options{Send: true, Announce: func(names []string) {
		if len(f.sent()) != 0 {
			t.Error("a request was sent before the announcement")
		}
		announced = names
	}})
	want := []string{"east fast", "west fast", "east east/a", "east east/b", "west west/a", "west west/b"}
	if err != nil || r.Outcome != "adopted" || r.Receipt.Requests != "sent" || !slices.Equal(f.sent(), want) || !slices.Equal(announced, want) {
		t.Fatalf("report = %+v, %v, sent %q, announced %q", r, err, f.sent(), announced)
	}
	for name, got := range served(r) {
		if got != "match " {
			t.Errorf("%s = %s", name, got)
		}
	}
	rows, err := f.Adoptions("")
	if err != nil || len(rows) != 1 || rows[0].ID != r.Receipt.ID || rows[0].Requests != "sent" {
		t.Errorf("receipts = %+v, %v", rows, err)
	}
	f.private(r)
}

// ai.gateways takes a URL without /v1 or with a slash at its end.
func TestSendUsesTheInferenceBase(t *testing.T) {
	f := newSendFixture(t)
	for gateway, form := range map[string]func(string) string{
		"east": func(url string) string { return strings.TrimSuffix(url, "/v1") },
		"west": func(url string) string { return url + "/" },
	} {
		entry := f.Gateways.Entries[gateway]
		entry.URL = form(entry.URL)
		f.Gateways.Entries[gateway] = entry
	}
	r, err := f.adopt(Options{Send: true})
	if err != nil || r.Outcome != "adopted" || len(f.sent()) != 6 {
		t.Errorf("report = %+v, %v, sent %q", r, err, f.sent())
	}
}

func TestServedCodes(t *testing.T) {
	text := func(body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { _, _ = io.WriteString(w, body) }
	}
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter)
		shared bool // the fallback also accepts the name of the primary
		want   string
		result string
	}{
		"fallback":           {text(reply("served-b", "")), false, "differs served-fallback", "differs"},
		"fallback, shared":   {text(reply("served-b", "")), true, "differs served-fallback", "differs"},
		"shared name":        {text(reply("served-a", "")), true, "unknown ambiguous-served", "unknown"},
		"unlisted":           {text(reply("other", "")), false, "differs served-not-accepted", "differs"},
		"no name":            {text(strings.Replace(reply("", ""), `"model":"",`, "", 1)), false, "unknown served-unknown", "unknown"},
		"cached":             {text(reply("served-a", `,"usage":{"prompt_tokens_details":{"cached_tokens":3}}`)), false, "unknown cached", "unknown"},
		"cached, zero":       {text(reply("served-a", `,"usage":{"prompt_tokens_details":{"cached_tokens":0}}`)), false, "match ", "match"},
		"cached, from other": {text(reply("other", `,"usage":{"prompt_tokens_details":{"cached_tokens":3}}`)), false, "differs served-not-accepted", "differs"},
		"invalid":            {text(`{"model":"served-a"}`), false, "unknown invalid-reply", "unknown"},
		"status":             {func(w http.ResponseWriter) { http.Error(w, sendKey, http.StatusServiceUnavailable) }, false, "unknown http-503", "unknown"},
		"redirect": {func(w http.ResponseWriter) {
			w.Header().Set("Location", "/v1/other")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}, false, "unknown http-307", "unknown"},
		"connection": {func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, false, "unknown connection", "unknown"},
		"header of fallback": {func(w http.ResponseWriter) {
			w.Header().Set("X-Omniroute-Model", "served-b")
			text(reply("served-a", ""))(w)
		}, false, "differs served-fallback", "differs"},
		"fallback and others": {func(w http.ResponseWriter) {
			w.Header().Set("X-Omniroute-Model", "other")
			text(reply("served-b", ""))(w)
		}, false, "differs served-not-accepted", "differs"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSendFixture(t)
			if tc.shared {
				f.file.Served[2].Accept = append(f.file.Served[2].Accept, "served-a") // east/b
			}
			usual := f.answer
			f.answer = func(w http.ResponseWriter, gateway, model string) {
				if gateway == "east" && model == "fast" {
					tc.answer(w)
					return
				}
				usual(w, gateway, model)
			}
			r, err := f.adopt(Options{Send: true})
			got := served(r)
			if err != nil || got["east fast"] != tc.want || r.Receipt.Result != tc.result || (r.Outcome == "adopted") != (tc.result == "match") {
				t.Fatalf("report = %+v, %v", r, err)
			}
			for name, code := range got {
				if name != "east fast" && code != "match " {
					t.Errorf("%s = %s", name, code)
				}
			}
			if len(f.sent()) != 6 {
				t.Errorf("sent %q", f.sent())
			}
			f.private(r)
			// An observation stores every code, and the store accepts it again.
			if r, err = f.adopt(Options{Send: true, Observe: true}); err != nil || r.Outcome != "observed" {
				t.Fatalf("observation = %+v, %v", r, err)
			}
			if rows, err := f.Adoptions(""); err != nil || rows[0].Requests != "sent" {
				t.Errorf("receipts = %+v, %v", rows, err)
			}
			f.private(r)
		})
	}
}

func TestNothingIsSentWhenConfigurationDiffers(t *testing.T) {
	f := newSendFixture(t)
	f.targets = []string{"b", "a"}
	announced := false
	r, err := f.adopt(Options{Send: true, Announce: func([]string) { announced = true }})
	if err != nil || r.Outcome != "not-adopted" || r.Receipt.Requests != "not-sent" || len(served(r)) != 0 || len(f.sent()) != 0 || announced {
		t.Fatalf("report = %+v, %v, sent %q", r, err, f.sent())
	}
}

func TestSendRefusesBeforeTheFirstRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*deployment)
		env  string
		want string
	}{
		"no requests entry": {func(d *deployment) { d.Requests = d.Requests[:1] }, sendKey, "west has no requests entry"},
		"repeated gateway":  {func(d *deployment) { d.Requests[1].Gateway = "east" }, sendKey, "repeated gateway"},
		"no served entry":   {func(d *deployment) { d.Served = d.Served[1:] }, sendKey, "no served entry"},
		"repeated route":    {func(d *deployment) { d.Served[1] = d.Served[0] }, sendKey, "repeated route"},
		"unexpected route":  {func(d *deployment) { d.Served[0].Model = "east/c" }, sendKey, "not expected"},
		"other gateway":     {func(d *deployment) { d.Served[0].Gateway = "north" }, sendKey, "not expected"},
		"no accepted name":  {func(d *deployment) { d.Served[0].Accept = nil }, sendKey, "accept_served"},
		"empty name":        {func(d *deployment) { d.Served[0].Accept = []string{""} }, sendKey, "accept_served"},
		"unset variable":    {func(*deployment) {}, "", "not set"},
		"key with a space":  {func(*deployment) {}, "bad key", "visible ASCII"},
		"key as a name":     {func(d *deployment) { d.Requests[0].KeyEnv = "pasted-key" }, sendKey, "key_env"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSendFixture(t)
			t.Setenv("LAB_KEY", tc.env)
			tc.edit(&f.file)
			r, err := f.adopt(Options{Send: true, Announce: func([]string) { t.Error("announced") }})
			if err == nil || r.Outcome != "refused" || !strings.Contains(r.Reason, tc.want) || len(f.sent()) != 0 {
				t.Errorf("report = %+v, %v, sent %q", r, err, f.sent())
			}
			if strings.Contains(r.Reason, "pasted-key") || tc.env != "" && strings.Contains(r.Reason, tc.env) {
				t.Errorf("reason = %q", r.Reason)
			}
			// The same file is fine for a call that does not send.
			if r, err := f.adopt(Options{}); err != nil || r.Outcome != "adopted" || len(f.sent()) != 0 {
				t.Errorf("without --send: %+v, %v", r, err)
			}
		})
	}
	t.Run("with a dry run", func(t *testing.T) {
		f := newSendFixture(t)
		if r, err := f.adopt(Options{Send: true, DryRun: true}); err == nil || r.Outcome != "refused" || len(f.sent()) != 0 {
			t.Errorf("report = %+v, %v", r, err)
		}
	})
	t.Run("plain HTTP", func(t *testing.T) {
		f := newSendFixture(t)
		entry := f.Gateways.Entries["east"]
		entry.URL = "http://gateway.invalid/v1"
		f.Gateways.Entries["east"] = entry
		if r, err := f.adopt(Options{Send: true}); err == nil || !strings.Contains(r.Reason, "allow_http") || len(f.sent()) != 0 {
			t.Errorf("report = %+v, %v", r, err)
		}
	})
}

func TestInterruptedSendStoresNothing(t *testing.T) {
	f := newSendFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	usual := f.answer
	f.answer = func(w http.ResponseWriter, gateway, model string) {
		if len(f.sent()) == 2 {
			cancel()
			panic(http.ErrAbortHandler)
		}
		usual(w, gateway, model)
	}
	r, err := f.Adopt(ctx, "coding-v1", f.write("deployment", f.file), Options{Send: true, Observe: true})
	if err == nil || r.Outcome != "refused" || r.Receipt != nil || len(f.sent()) != 2 {
		t.Errorf("report = %+v, %v, sent %q", r, err, f.sent())
	}
	if rows, err := f.Adoptions(""); err != nil || len(rows) != 0 {
		t.Errorf("receipts = %+v, %v", rows, err)
	}
}

// A receipt says that requests were sent only together with what they showed.
func TestReceiptAgreesWithItsRequests(t *testing.T) {
	check := Check{Type: "served", Gateway: "lab", Name: "fast", Status: "match"}
	for name, tc := range map[string]struct {
		requests string
		add      []Check
		want     bool
	}{
		"sent":              {"sent", []Check{check}, true},
		"sent, no check":    {"sent", nil, false},
		"check, not sent":   {"not-sent", []Check{check}, false},
		"code of a request": {"not-sent", []Check{{Type: "route", Gateway: "lab", Name: "a", Status: "unknown", Code: "http-500"}}, false},
	} {
		r := sampleReceipt(1)
		r.Kind, r.Requests, r.Checks = "observation", tc.requests, append(r.Checks, tc.add...)
		r.Result, r.ID = result(r.Checks), ""
		r.ID = digest(r)
		if r.valid() != tc.want {
			t.Errorf("%s: valid = %v", name, !tc.want)
		}
	}
}

package cli

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func adoptionFixture(t *testing.T) (string, string) {
	t.Helper()
	return adoptionListing(t, `{"combos":[]}`, `{"models":[{"fullModel":"example/model-a-gpu0","provider":"example"}]}`)
}

func adoptionListing(t *testing.T, combos, models string) (string, string) {
	t.Helper()
	return adoptionGateway(t, combos, models, nil)
}

const adoptionKey = "synthetic-inference-key"

// adoptionSendFixture answers inference requests with the served name.
func adoptionSendFixture(t *testing.T, served string) (string, string) {
	t.Helper()
	t.Setenv("LAB_INFERENCE_KEY", adoptionKey)
	home, _ := adoptionGateway(t, `{"combos":[]}`, `{"models":[{"fullModel":"example/model-a-gpu0","provider":"example"}]}`, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+adoptionKey {
			t.Error("request without the key")
		}
		fmt.Fprintf(w, `{"model":%q,"choices":[{"finish_reason":"stop","message":{"content":"private-reply %s"}}]}`, served, adoptionKey)
	})
	return home, "../../docs/examples/ai-decisions/deployment-send.json"
}

// adoptionGateway is a fake gateway. Without infer it takes only GET.
func adoptionGateway(t *testing.T, combos, models string, infer http.HandlerFunc) (string, string) {
	t.Helper()
	home, _ := storedDecisionFixture(t)
	t.Setenv("DOTFILES_HOME", home)
	for _, name := range []string{"JCODE_HOME", "QWEN_HOME", "PI_CODING_AGENT_DIR", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	old := adoptionNow
	adoptionNow = func() time.Time { return time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { adoptionNow = old })
	t.Setenv("FAKE_ADOPTION_TOKEN", "oma_synthetic_only")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if infer != nil && r.Method == "POST" && r.URL.Path == "/v1/chat/completions" {
			infer(w, r)
			return
		}
		if r.Method != "GET" {
			t.Errorf("unexpected method %s", r.Method)
		}
		switch r.URL.Path {
		case "/api/settings":
			fmt.Fprint(w, `{}`)
		case "/api/monitoring/health":
			fmt.Fprint(w, `{"version":"3.8.55"}`)
		case "/api/provider-nodes":
			fmt.Fprint(w, `{"nodes":[],"total":0}`)
		case "/api/providers":
			fmt.Fprint(w, `{"connections":[]}`)
		case "/api/combos":
			fmt.Fprint(w, combos)
		case "/api/models":
			fmt.Fprint(w, models)
		case "/api/provider-models":
			fmt.Fprint(w, `{"hiddenModelsByProvider":{}}`)
		default:
			t.Errorf("unexpected GET %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), "ai:\n  gateways:\n    default: lab\n    lab:\n      url: "+server.URL+"/v1\n      alt_urls: [https://example.invalid/v1]\n      version: 3.8.55\n      token_env: FAKE_ADOPTION_TOKEN\n")
	writeCLITestFile(t, filepath.Join(home, ".pi/agent/settings.json"), `{"defaultModel":"example/model-a-gpu0","defaultProvider":"lab"}`)
	writeCLITestFile(t, filepath.Join(home, ".pi/agent/models.json"), `{"providers":{"lab":{"baseUrl":"https://example.invalid/v1","apiKey":"!touch `+filepath.Join(home, "ran-key")+`"}}}`)
	return home, "../../docs/examples/ai-decisions/deployment.json"
}

func receiptFixture(t *testing.T) (string, string) {
	home, file := adoptionFixture(t)
	if out, diag, err := runDotForTest("--home", home, "ai", "eval", "adopt", "coding-v1", "--deployment", file); err != nil {
		t.Fatalf("%v %s%s", err, out, diag)
	}
	return home, file
}

func TestAdoptionText(t *testing.T) {
	home, file := receiptFixture(t)
	before := treeOf(t, home)
	for name, args := range map[string][]string{"adopt": {"adopt", "coding-v1", "--deployment", file, "--dry-run"}, "adoptions": {"adoptions", "coding-v1"}} {
		out, _, err := runDotForTest(append([]string{"--home", home, "ai", "eval"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(goldenDir, "ai-eval-"+name+".txt")
		if *goldenUpdate {
			if err := os.WriteFile(file, []byte(out), 0600); err != nil {
				t.Fatal(err)
			}
		}
		data, err := os.ReadFile(file)
		if err != nil || string(data) != out {
			t.Fatalf("%s: %v %s", name, err, out)
		}
	}
	if !maps.Equal(before, treeOf(t, home)) {
		t.Fatal("read or dry run wrote state")
	}
	if _, err := os.Stat(filepath.Join(home, "ran-key")); !os.IsNotExist(err) {
		t.Fatal("ran a key command")
	}
}

func TestAdoptionOutcomes(t *testing.T) {
	home, file := adoptionFixture(t)
	t.Setenv("FAKE_ADOPTION_TOKEN", "")
	args := []string{"--home", home, "ai", "eval", "adopt", "coding-v1", "--deployment", file, "--json"}
	before := treeOf(t, home)
	out, _, err := runDotForTest(args...)
	if ErrorExitCode(err) != 1 || !strings.Contains(out, "not-adopted") || !strings.Contains(out, "no-token") || !maps.Equal(before, treeOf(t, home)) {
		t.Fatalf("%s %v", out, err)
	}
	out, _, err = runDotForTest(append(args, "--send")...)
	if ErrorExitCode(err) != 1 || !strings.Contains(out, "refused") || !strings.Contains(out, "no requests entry") || !maps.Equal(before, treeOf(t, home)) {
		t.Fatalf("send without entries: %s %v", out, err)
	}
	out, _, err = runDotForTest(append(args, "--observe")...)
	if err != nil || !strings.Contains(out, "observed") {
		t.Fatalf("%s %v", out, err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".local/share/dotfiles/ai/adoptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"FAKE_ADOPTION_TOKEN", "oma_synthetic_only", "https:", "http:", home, "touch"} {
		if strings.Contains(out+string(data), bad) {
			t.Fatal("sensitive content exposed")
		}
	}
	out, _, err = runDotForTest("--home", home, "ai", "eval", "adopt", "bad", "--deployment", file, "--json")
	if ErrorExitCode(err) != 1 || !strings.Contains(out, "refused") {
		t.Fatal(out, err)
	}
}

func TestAdoptionSend(t *testing.T) {
	args := func(home, file string, more ...string) []string {
		return append([]string{"--home", home, "ai", "eval", "adopt", "coding-v1", "--deployment", file, "--send"}, more...)
	}
	private := func(t *testing.T, home string, texts ...string) {
		t.Helper()
		data, _ := os.ReadFile(filepath.Join(home, ".local/share/dotfiles/ai/adoptions.json"))
		for _, bad := range []string{adoptionKey, "private-reply", "LAB_INFERENCE_KEY", "http:", home} {
			if strings.Contains(strings.Join(texts, "")+string(data), bad) {
				t.Errorf("%q is shown or stored", bad)
			}
		}
	}
	t.Run("match", func(t *testing.T) {
		home, file := adoptionSendFixture(t, "example/model-a")
		out, diag, err := runDotForTest(args(home, file)...)
		if err != nil || !strings.Contains(diag, "Sending 1 model requests:\n  lab example/model-a-gpu0\n") {
			t.Fatalf("%v %s", err, diag)
		}
		private(t, home, out, diag)
		golden := filepath.Join(goldenDir, "ai-eval-adopt-send.txt")
		if *goldenUpdate {
			if err := os.WriteFile(golden, []byte(out), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if want, err := os.ReadFile(golden); err != nil || string(want) != out {
			t.Errorf("%v\n%s", err, out)
		}
		if out, _, err := runDotForTest("--home", home, "ai", "eval", "adoptions", "--json"); err != nil || !strings.Contains(out, `"requests":"sent"`) {
			t.Errorf("%s %v", out, err)
		}
	})
	t.Run("other model", func(t *testing.T) {
		home, file := adoptionSendFixture(t, "example/other")
		before := treeOf(t, home)
		out, diag, err := runDotForTest(args(home, file, "--json")...)
		if ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "did not match") || !strings.Contains(out, "served-not-accepted") || !maps.Equal(before, treeOf(t, home)) {
			t.Fatalf("%s %v", out, err)
		}
		private(t, home, out, diag, err.Error())
	})
	t.Run("not confirmed", func(t *testing.T) {
		home, file := adoptionSendFixture(t, "")
		out, _, err := runDotForTest(args(home, file, "--json")...)
		if ErrorExitCode(err) != 1 || !strings.Contains(err.Error(), "could not be confirmed") || !strings.Contains(out, "served-unknown") {
			t.Fatalf("%s %v", out, err)
		}
	})
	t.Run("unset key", func(t *testing.T) {
		home, file := adoptionSendFixture(t, "example/model-a")
		t.Setenv("LAB_INFERENCE_KEY", "")
		if out, _, err := runDotForTest(args(home, file, "--json")...); ErrorExitCode(err) != 1 || !strings.Contains(out, "refused") {
			t.Fatalf("%s %v", out, err)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		home, file := adoptionSendFixture(t, "example/model-a")
		if out, _, err := runDotForTest(args(home, file, "--dry-run")...); ErrorExitCode(err) != 1 || !strings.Contains(out, "refused") {
			t.Fatalf("%s %v", out, err)
		}
	})
}

// The listing rule shared with recommend accepts a combo name even
// when it has no corresponding model row.
func TestAdoptionListingAcceptsComboName(t *testing.T) {
	for _, tc := range []struct{ combos, outcome string }{
		{`{"combos":[{"id":"x","name":"example/model-a-gpu0","models":[]}]}`, "adopted"},
		{`{"combos":[]}`, "not-listed"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			home, file := adoptionListing(t, tc.combos, `{"models":[]}`)
			out, diag, err := runDotForTest("--home", home, "ai", "eval", "adopt", "coding-v1", "--deployment", file, "--dry-run", "--json")
			if (err == nil) != (tc.outcome == "adopted") || !strings.Contains(out, tc.outcome) {
				t.Fatal(out, diag, err)
			}
		})
	}
}

func TestAdoptionPrivateReason(t *testing.T) {
	dashes := strings.Repeat("-", 5)
	header := dashes + "BEGIN PRIVATE KEY" + dashes
	bearer := "Bearer " + strings.Repeat("fake", 6)
	for i, strategy := range []string{"/private-marker", "at /private-marker", "'/private-marker'", "key=/private-marker", "~/private-marker", `C:\private-marker`, "oma_private-marker", header, bearer, "round-robin"} {
		t.Run(fmt.Sprintf("case-%d", i), func(t *testing.T) {
			want := "Check the combo in gateway doctor"
			if strategy == "round-robin" {
				want = "its strategy round-robin is not priority"
			}
			home, _ := adoptionListing(t, fmt.Sprintf(`{"combos":[{"id":"x","name":"fast","strategy":%q,"models":[{"model":"example/model-a-gpu0"}]}]}`, strategy), `{"models":[{"fullModel":"example/model-a-gpu0","provider":"example"}]}`)
			file := filepath.Join(home, "deployment.json")
			writeCLITestFile(t, file, `{"schema":"dot.ai.deployment/v1","scope":"example","bindings":[{"task":"coding","gateway":"lab","combo":"fast"}]}`)
			// The fixture clock is fixed. Store one observation and preview the other.
			for _, flag := range []string{"--json", "--dry-run"} {
				out, diag, err := runDotForTest("--home", home, "ai", "eval", "adopt", "coding-v1", "--deployment", file, "--observe", flag)
				if err != nil || (strategy != "round-robin" && strings.Contains(out+diag, strategy)) || strings.Contains(out+diag, "private-marker") || !strings.Contains(out, want) || !strings.Contains(out, "undetermined") {
					t.Errorf("%s: unsafe or missing explanation (%v)", flag, err)
				}
			}
			data, err := os.ReadFile(filepath.Join(home, ".local/share/dotfiles/ai/adoptions.json"))
			if err != nil || strings.Contains(string(data), strategy) || strings.Contains(string(data), "private-marker") {
				t.Fatal("unsafe or missing receipts", err)
			}
		})
	}
}

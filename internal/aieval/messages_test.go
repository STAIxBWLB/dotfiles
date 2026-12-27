package aieval

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

var errClosedOutput = errors.New("output closed")

type closedOutput struct{}

func (closedOutput) Write([]byte) (int, error) { return 0, errClosedOutput }

func TestUnwritableSummaryNamesTheStoredRun(t *testing.T) {
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	for _, asJSON := range []bool{false, true} {
		script := &scripted{status: 200, body: chatReplyJSON("served-model", "ok", "stop", -1, -1), end: io.EOF}
		http.DefaultTransport = script
		home := t.TempDir()
		plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-unseen", textCaseJSON, ""))
		err := RunPlan(context.Background(), home, plan, RunOptions{Version: "dev", JSON: asJSON, Out: closedOutput{}})
		if !errors.Is(err, errClosedOutput) {
			t.Fatalf("json=%v: the cause is lost: %v", asJSON, err)
		}
		for _, want := range []string{"run run-unseen is stored", "dot ai eval show run-unseen"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("json=%v: %q is not in %v", asJSON, want, err)
			}
		}
		if runs, err := NewStore(home).Show("run-unseen", false); err != nil || len(runs) != 1 {
			t.Errorf("json=%v: stored runs %v, %v", asJSON, runs, err)
		}
		if script.sent != 1 {
			t.Errorf("json=%v: %d requests", asJSON, script.sent)
		}
	}
}

func TestDirectEndpointErrorNamesTheTrialFile(t *testing.T) {
	for _, url := range []string{"http://127.0.0.1:9", "http://127.0.0.1:9/v1/", "http://127.0.0.1:0/v1", "http://user:pw@127.0.0.1:9/v1"} {
		err := TrialEndpoint{URL: url}.validate()
		if err == nil || !strings.Contains(err.Error(), "endpoint.url in the trial file") || !strings.Contains(err.Error(), "/v1") {
			t.Errorf("%s: %v", url, err)
			continue
		}
		if strings.Contains(err.Error(), "ai.gateways") || strings.Contains(err.Error(), "pw") {
			t.Errorf("%s: %v", url, err)
		}
	}
	if err := (TrialEndpoint{URL: "http://127.0.0.1:9/v1"}).validate(); err != nil {
		t.Error(err)
	}
	// A configured gateway keeps its own message.
	_, err := ResolveTrial(Trial{Endpoint: TrialEndpoint{Gateway: "local"}}, func(string) (string, error) { return "http://127.0.0.1:9", nil })
	if want := config.ValidateGatewayEndpointURL("http://127.0.0.1:9"); err == nil || err.Error() != want.Error() || !strings.Contains(err.Error(), "ai.gateways") {
		t.Errorf("gateway message = %v", err)
	}
}

func TestPlanNeedsAnExistingHome(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	store := NewStore(home)
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-home", textCaseJSON, ""))
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{home, filepath.Join(link, "home"), filepath.Join(parent, "plan.json")} {
		if err := store.WritePlan(path, plan); err == nil || !strings.Contains(err.Error(), "the home is missing") {
			t.Errorf("%s: %v", path, err)
		}
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("something was made: %v, %v", entries, err)
	}
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.WritePlan(filepath.Join(parent, "plan.json"), plan); err != nil {
		t.Fatalf("a plan beside the home: %v", err)
	}
}

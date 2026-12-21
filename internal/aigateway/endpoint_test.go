package aigateway

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestMachineEndpointOrderAndPermissions(t *testing.T) {
	m, _, _ := fixture(t, "linux")
	settings := config.GatewaysConfig{Default: "lab", Fallback: []string{"lab", "local", "lab"}, Entries: map[string]config.GatewayConfig{
		"lab": {URL: "https://lab.example/v1/", AltURLs: []string{"https://alt.example/v1"}, Version: "3.8.53",
			TokenEnv: "OMNIROUTE_TOKEN_NEVER_IN_ENDPOINT", DataDir: filepath.Join(m.home, fixtureSecret)},
		"local": {URL: "http://127.0.0.1:20128/v1", AltURLs: []string{"https://alt.example/v1"}, Version: "3.8.53"},
	}}
	target, err := m.ResolveGateway(settings, "")
	if err != nil || target.Name != "lab" {
		t.Fatalf("synced default: %v, %v", target, err)
	}
	if err := m.writeState(hostState{Use: "local"}); err != nil {
		t.Fatal(err)
	}
	target, err = m.ResolveGateway(settings, "lab")
	if err != nil || target.Name != "lab" {
		t.Fatalf("explicit selection: %v, %v", target, err)
	}
	record, err := m.RefreshEndpoint(t.Context(), settings)
	want := []string{"http://127.0.0.1:20128/v1", "https://alt.example/v1", "https://lab.example/v1"}
	if err != nil || record.Gateway != "local" || record.Schema != endpointSchema ||
		!slices.Equal(record.URLs, want) || record.UpdatedAt.IsZero() {
		t.Fatalf("incorrect record: %+v, %v", record, err)
	}
	path := filepath.Join(m.home, endpointFile)
	for path, mode := range map[string]os.FileMode{path: 0600, filepath.Dir(path): 0700} {
		if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("endpoint mode at %s: %v, %v", path, info, err)
		}
	}
	if got, err := m.ReadEndpoint(); err != nil || !slices.Equal(got.URLs, want) || !got.UpdatedAt.Equal(record.UpdatedAt) {
		t.Fatalf("read record: %+v, %v", got, err)
	}
	raw := load(t, path)
	for _, disallowed := range []string{fixtureSecret, "token_env", "OMNIROUTE_TOKEN_NEVER_IN_ENDPOINT", "data_dir"} {
		if strings.Contains(raw, disallowed) {
			t.Errorf("machine record leaked %s", disallowed)
		}
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReadEndpoint(); err == nil {
		t.Fatal("insecure record was accepted")
	}
	if _, err := m.RefreshEndpoint(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReadEndpoint(); err != nil {
		t.Fatalf("refresh did not restore private mode: %v", err)
	}
}

func TestMachineEndpointRefusesSymlink(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	settings := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": entry}}
	path := filepath.Join(m.home, endpointFile)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(m.home, "other")
	put(t, to, fixtureSecret, 0600)
	if err := os.Symlink(to, path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReadEndpoint(); err == nil {
		t.Fatal("read followed the endpoint symlink")
	}
	if _, err := m.RefreshEndpoint(t.Context(), settings); err == nil {
		t.Fatal("write followed the endpoint symlink")
	}
	if load(t, to) != fixtureSecret {
		t.Fatal("the symlink target changed")
	}
}

func TestGatewaySetupPublishesAndPreservesChoice(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	settings := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{
		"lab": entry, "remote": {URL: "https://remote.example/v1", Version: entry.Version},
	}}
	if err := m.writeState(hostState{Use: "remote"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetupWithEndpoint(t.Context(), settings, Target{Name: "lab", Entry: entry}, "192.0.2.10", false); err != nil {
		t.Fatal(err)
	}
	state, err := m.readState()
	if err != nil || !state.RunsHere || state.Gateway != "lab" || state.Use != "remote" {
		t.Fatalf("setup overwrote the machine switch: %+v, %v", state, err)
	}
	record, err := m.ReadEndpoint()
	if err != nil || record.Gateway != "remote" || !slices.Equal(record.URLs, []string{"https://remote.example/v1"}) {
		t.Fatalf("setup publication: %+v, %v", record, err)
	}
	if name, err := m.EnrolledGateway(""); err != nil || name != "lab" {
		t.Fatalf("remote gateway choice changed the local lifecycle selection: %s, %v", name, err)
	}
	if name, err := m.EnrolledGateway("lab"); err != nil || name != "lab" {
		t.Fatalf("explicit local lifecycle selection: %s, %v", name, err)
	}
}

func TestGatewaySetupNormalizesPublishedEndpoint(t *testing.T) {
	for _, suffix := range []string{"", "/", "/v1", "/v1/"} {
		t.Run(suffix, func(t *testing.T) {
			m, entry, _ := fixture(t, "linux")
			const origin = "http://example.invalid:20128"
			entry.URL = origin + suffix
			entry.AltURLs = []string{origin + "/v1"}
			settings := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": entry}}
			if _, err := m.SetupWithEndpoint(t.Context(), settings, Target{Name: "lab", Entry: entry}, "192.0.2.10", false); err != nil {
				t.Fatal(err)
			}
			record, err := m.ReadEndpoint()
			if err != nil || !slices.Equal(record.URLs, []string{origin + "/v1"}) {
				t.Fatalf("setup publication: %+v, %v", record, err)
			}
		})
	}
}

func TestGatewayRemovedHostChoiceReportsRecovery(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	settings := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": entry}}
	if err := m.writeState(hostState{Use: "former"}); err != nil {
		t.Fatal(err)
	}
	_, err := m.ResolveGateway(settings, "")
	if err == nil || !strings.Contains(err.Error(), `host gateway choice "former" is no longer in ai.gateways`) ||
		!strings.Contains(err.Error(), "dot ai gateway use <name>") || !strings.Contains(err.Error(), "--gateway") {
		t.Fatalf("missing recovery for removed host gateway: %v", err)
	}
	if target, err := m.ResolveGateway(settings, "lab"); err != nil || target.Name != "lab" {
		t.Fatalf("explicit selection with removed host choice: %+v, %v", target, err)
	}
	if _, publishErr := m.RefreshEndpoint(t.Context(), settings); publishErr == nil || publishErr.Error() != err.Error() {
		t.Fatalf("endpoint refresh reported a different recovery: %v", publishErr)
	}
	if _, err := m.SetupWithEndpoint(t.Context(), settings, Target{Name: "lab", Entry: entry}, "192.0.2.10", false); err != nil {
		t.Fatalf("explicit setup with removed host choice: %v", err)
	}
	state, err := m.readState()
	if err != nil || state.Gateway != "lab" || state.Use != "former" {
		t.Fatalf("explicit setup changed the host choice: %+v, %v", state, err)
	}
	if _, err := m.ReadEndpoint(); err == nil {
		t.Fatal("explicit setup published an endpoint for a missing host choice")
	}
}

func TestGatewaySetupKeepsChoiceWrittenDuringActivation(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	settings := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{
		"lab": entry, "remote": {URL: "https://remote.example/v1", Version: entry.Version},
	}}
	transport := m.healthClient.Transport
	m.healthClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		state, err := m.readState()
		if err != nil {
			t.Fatal(err)
		}
		state.Use = "remote"
		if err := m.writeState(state); err != nil {
			t.Fatal(err)
		}
		return transport.RoundTrip(req)
	})
	if _, err := m.SetupWithEndpoint(t.Context(), settings, Target{Name: "lab", Entry: entry}, "192.0.2.10", false); err != nil {
		t.Fatal(err)
	}
	state, err := m.readState()
	if err != nil || !state.RunsHere || state.Gateway != "lab" || state.Use != "remote" || len(state.Events) != 1 {
		t.Fatalf("setup lost enrollment or newer selection: %+v, %v", state, err)
	}
	record, err := m.ReadEndpoint()
	if err != nil || record.Gateway != "remote" {
		t.Fatalf("setup published a stale selection: %+v, %v", record, err)
	}
}

package aigateway

import (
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
		"lab": {URL: "https://lab.example/v1", AltURLs: []string{"https://alt.example/v1"}, Version: "3.8.53",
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
	if _, err := m.EnrolledGateway(""); err == nil {
		t.Fatal("remote gateway choice unexpectedly reached local lifecycle")
	}
	if name, err := m.EnrolledGateway("lab"); err != nil || name != "lab" {
		t.Fatalf("explicit local lifecycle selection: %s, %v", name, err)
	}
}

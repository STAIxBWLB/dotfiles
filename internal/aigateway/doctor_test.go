package aigateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestDoctorNamesRefusedConnectionsAfterInventoryError(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true},{"id":"conn2","provider":"gpu2","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "scope-refused"), "", 0600)
	put(t, filepath.Join(f.dir, "providers-fail-once"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	for _, id := range []string{"conn1", "conn2"} {
		if !hasFailing(got, "tests", id, "refused") {
			t.Fatalf("connection %s must be named as refused after a later read recovers: %+v", id, got)
		}
	}
}

func TestDoctorRefusalKeepsRecoveredInventory(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "scope-refused"), "", 0600)
	// The early read fails, the read inside Routes succeeds, combos fail,
	// and every later providers read fails.
	put(t, filepath.Join(f.dir, "providers-fail-pattern"), "10111111", 0600)
	put(t, filepath.Join(f.dir, "combos-fail"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if !hasFailing(got, "tests", "conn1", "refused") {
		t.Fatalf("a recovered inventory names the refused connection: %+v", got)
	}
}

func TestDoctorTestNamesRefusedConnections(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true},{"id":"conn2","provider":"gpu2","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "scope-refused"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if strings.Contains(f.requests(t), "/test") {
		t.Fatalf("a refused probe must send no test: %s", f.requests(t))
	}
	for _, id := range []string{"conn1", "conn2"} {
		if !hasFailing(got, "tests", id, "refused") {
			t.Fatalf("connection %s must be named as refused: %+v", id, got)
		}
	}
}

func TestHealthUsesGatewayOrigin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != healthPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(`{"status":"healthy"}`))
	}))
	defer srv.Close()
	m := New(t.TempDir(), "linux", true)
	if !m.healthy(context.Background(), config.GatewayConfig{URL: srv.URL + "/custom/v1"}, hostState{}) {
		t.Fatal("a /custom/v1 gateway URL must probe health at the origin")
	}
}

func hasFailing(got []Finding, check, subject, text string) bool {
	for _, f := range got {
		if f.Check == check && f.Subject == subject && f.Fails && strings.Contains(f.Detail, text) {
			return true
		}
	}
	return false
}

func TestHealthOriginIsTheAuthority(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/custom"+healthPath {
			w.Write([]byte(`{"status":"healthy"}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	m := New(t.TempDir(), "linux", true)
	if m.healthy(context.Background(), config.GatewayConfig{URL: srv.URL + "/custom/v1"}, hostState{}) {
		t.Fatal("a healthy prefixed answer must not mask an unhealthy origin")
	}
}

func TestVisionModeIgnoresLegacyKey(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "settings.json"), `{"modalityBridgeVisionEnabled":true,"visionBridgeMode":"describe"}`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	if !hasFailing(got, "bridges", "vision", "mode auto") || hasFailing(got, "bridges", "vision", "describe") {
		t.Fatalf("3.8.55 runs auto when the primary mode is unset: %+v", got)
	}
}

func TestDoctorTestUnexpectedAnswerFails(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "odd-conn1"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}); !hasFailing(got, "tests", "conn1", "no result") {
		t.Fatalf("an answer without a result or skip must fail doctor --test: %+v", got)
	}
}

func TestDoctorKeepsAgentURLCheckWhenRoutesFail(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `not json`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{Agents: []AgentRoute{{"qwen", "http://elsewhere.invalid:9/v1", "g1/qwen"}}})
	if !hasFailing(got, "agent", "qwen", "matches no gateway") {
		t.Fatalf("a management read failure must not hide the base URL check: %+v", got)
	}
}

func TestDoctorTestReportsSkippedConnection(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn9","provider":"gpu2","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "skip-conn9"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if !slices.ContainsFunc(got, func(x Finding) bool {
		return x.Check == "tests" && x.Subject == "conn9" && !x.Fails && strings.Contains(x.Detail, "skipped")
	}) {
		t.Fatalf("a skipped test is reported without failing: %+v", got)
	}
}

func TestStatusHealthUsesOriginNotListener(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer origin.Close()
	m := New(t.TempDir(), "linux", true)
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"healthy"}`)) }))
	defer listener.Close()
	if !m.healthy(context.Background(), config.GatewayConfig{URL: origin.URL + "/v1"}, hostState{RunsHere: true, Scheme: "http", Listen: "127.0.0.1", Port: strings.TrimPrefix(listener.URL, "http://127.0.0.1:")}) {
		t.Skip("listener probe is the lifecycle path")
	}
	if m.healthy(context.Background(), config.GatewayConfig{URL: origin.URL + "/v1"}, hostState{}) {
		t.Fatal("status reads the configured origin, which is unhealthy")
	}
}

func TestEnrolledStatusReadsConfiguredOrigin(t *testing.T) {
	m, entry, calls := fixture(t, "darwin")
	if _, err := m.Setup(t.Context(), "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	put(t, calls, "", 0600)
	if _, err := m.Status(t.Context(), "lab", entry); err != nil {
		t.Fatal(err)
	}
	if got := load(t, calls); !strings.Contains(got, "health http://example.invalid:20128/api/monitoring/health") || strings.Contains(got, "health http://127.0.0.1") {
		t.Fatalf("status must probe the configured origin, not the saved listener: %q", got)
	}
}

func TestDoctorReportsStoredStatusWhenLaterRouteReadFails(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error","lastTested":"2026-12-20T10:00:00Z"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos-fail"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	if !hasFailing(got, "connection", "conn1", "last tested 2026-12-20T10:00:00Z") {
		t.Fatalf("a recovered inventory reports stored status despite a later route error: %+v", got)
	}
}

func TestDoctorAcceptsProviderIDLabel(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"o1","provider":"openai","isActive":true,"testStatus":"active","lastTested":"2026-12-20T10:00:00Z"}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"openai"}}); hasFinding(got, "labels", "openai") {
		t.Fatalf("a provider ID is a valid location key: %+v", got)
	}
}

func TestDoctorListsCombosDespiteCatalogError(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "models.json"), `not json`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	if !slices.ContainsFunc(got, func(x Finding) bool { return x.Check == "combo" && x.Subject == "coding" }) || !hasFinding(got, "routes", "") {
		t.Fatalf("combos read before a catalog error are still listed: %+v", got)
	}
}

func TestLabelShownRedactsNetworkPathKeys(t *testing.T) {
	if got := labelShown("//user:secret@host:1/v1?k=v"); strings.Contains(got, "secret") || strings.Contains(got, "k=v") {
		t.Fatalf("a network-path key must be redacted: %q", got)
	}
}

func TestLabelShownRedactsSpacePrefixedKeys(t *testing.T) {
	for _, key := range []string{" //user:secret@host:1/v1?k=v", "\thttp://user:secret@host:1/v1?k=v"} {
		if got := labelShown(key); strings.Contains(got, "secret") || strings.Contains(got, "k=v") {
			t.Fatalf("a space-prefixed URL key must be redacted: %q", got)
		}
	}
}

func TestDoctorTestFlagsConnectionActivatedDuringRun(t *testing.T) {
	f := newRouteFixture(t, "linux")
	// The first providers read lists conn2 inactive; later reads show it active.
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true},{"id":"conn2","provider":"gpu2","isActive":false}]`, 0600)
	put(t, filepath.Join(f.dir, "activate-after-first-read"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if strings.Contains(f.requests(t), "POST /api/providers/conn2/test") || !hasFailing(got, "tests", "conn2", "no fresh result") {
		t.Fatalf("a connection activated mid-run fails with no fresh result and no extra POST: %+v", got)
	}
}

func TestInactiveConnectionShowsStoredStatus(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn2","provider":"gpu2","isActive":false,"testStatus":"error","lastTested":"2026-12-20T10:00:00Z"}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFailing(got, "connection", "conn2", "inactive with stored status error") {
		t.Fatalf("an inactive connection keeps its stored status: %+v", got)
	}
}

func TestDoctorNeverTestsMalformedActivation(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true},{"id":"bad1","provider":"gpu1","isActive":"false"},{"id":"bad2","provider":"gpu2","isActive":null},{"id":"bad3","provider":"gpu2"}]`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	reqs := f.requests(t)
	if !strings.Contains(reqs, "POST /api/providers/conn1/test") {
		t.Fatalf("the valid active row is tested: %s", reqs)
	}
	for _, id := range []string{"bad1", "bad2", "bad3"} {
		if strings.Contains(reqs, "POST /api/providers/"+id+"/test") || !hasFailing(got, "connection", id, "no boolean isActive") {
			t.Fatalf("%s has a malformed isActive: report it, never POST: %+v %s", id, got, reqs)
		}
	}
}

func TestDoctorLostTestResponseIsUnknown(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "test-status-500"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if !hasFailing(got, "tests", "conn1", "unknown outcome") || !hasFailing(got, "tests", "conn1", "Run dot ai gateway status with the same --gateway, --config and --home as this command (without --test)") {
		t.Fatalf("a lost test response is an unknown outcome with a status re-check: %+v", got)
	}
}

func TestDoctorAcceptsAlternateGatewayURL(t *testing.T) {
	f := newRouteFixture(t, "linux")
	alt := "http://alt.example:20128/v1"
	f.t.Entry.AltURLs = []string{alt}
	gateways := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": f.t.Entry}}
	got := f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{{"listed", alt, "g1/qwen"}, {"unlisted", alt, "gone-model"}}})
	if hasFinding(got, "agent", "listed") {
		t.Fatalf("an alt_urls endpoint with a listed model is valid: %+v", got)
	}
	if !hasFailing(got, "agent", "unlisted", "not listed by the gateway") {
		t.Fatalf("an alt_urls endpoint gets the selected gateway's catalog check: %+v", got)
	}
}

func TestDoctorChecksNamedUnusedLocation(t *testing.T) {
	f := newRouteFixture(t, "linux")
	got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"vendor/model-b"}, NamedLabels: map[string]bool{"vendor/model-b": true}})
	if !hasFailing(got, "labels", "vendor/model-b", "labels unset --location with this key") {
		t.Fatalf("a named key with an unused location fails and keeps its name: %+v", got)
	}
}

func TestLabelMatchIsExactForNonURLKeys(t *testing.T) {
	f := newRouteFixture(t, "linux")
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"g1/qwen/"}}); !hasFinding(got, "labels", "g1/qwen/") {
		t.Fatalf("a model key is matched exactly: %+v", got)
	}
}

func TestNextStepsNeverEmbedConfiguredValues(t *testing.T) {
	// Spec #665 "Next steps": values with spaces, quotes and a tab appear
	// only as subjects, never inside a command line.
	f := newRouteFixture(t, "linux")
	f.t.Name = "lab 'x'\tgw"
	key := "it's a\tkey"
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error","lastTested":"2026-12-20T10:00:00Z"}]`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{key}})
	for _, x := range got {
		if strings.Contains(x.Detail, f.t.Name) || strings.Contains(x.Detail, key) || strings.Contains(x.Detail, "it's") {
			t.Fatalf("a configured value is built into a next step: %+v", x)
		}
	}
	if !hasFailing(got, "labels", key, "dot ai models labels unset") || !hasFailing(got, "labels", key, "shown altered") {
		t.Fatalf("the label step names the command and says the key is shown altered: %+v", got)
	}
	if !hasFailing(got, "connection", "conn1", "run dot ai gateway doctor --test with the same --gateway, --config and --home") {
		t.Fatalf("the --test step is text, not a rebuilt command: %+v", got)
	}
}

func TestAlteredNoteFlagsLineSeparators(t *testing.T) {
	for _, key := range []string{"a\u2028b", "a\u2029b", "a\tb"} {
		if alteredNote(key, key) == "" {
			t.Errorf("%q renders as a space-separated key and must carry the altered note", key)
		}
	}
	if alteredNote("a b", "a b") != "" {
		t.Error("a plain key needs no note")
	}
}

func TestDoctorRefusesDuplicateConnectionIDsBeforeTesting(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true},{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "test-status-500"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if hasFinding(got, "tests", "conn1") {
		t.Fatalf("duplicate connection ids must stop doctor before any POST: %+v", got)
	}
	if _, err := f.m.connections(context.Background(), f.t); err == nil || !strings.Contains(err.Error(), "one id") {
		t.Fatalf("duplicate ids must be refused: %v", err)
	}
}

func TestDoctorWithholdsLabelRemovalWhenAgentDiscoveryFailed(t *testing.T) {
	f := newRouteFixture(t, "linux")
	got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"vendor/model-b"}, InputErrors: []string{"jcode config could not be read"}})
	held := slices.ContainsFunc(got, func(f Finding) bool {
		return f.Check == "labels" && f.Subject == "vendor/model-b" && !f.Fails && strings.Contains(f.Detail, "could not be read")
	})
	if hasFailing(got, "labels", "vendor/model-b", "") || !held {
		t.Fatalf("an unread agent config must withhold removal advice: %+v", got)
	}
}

func TestDoctorFreshFailureNamesARecoveryThatClearsIt(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "fail-conn1"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if !hasFailing(got, "tests", "conn1", "remove it in OmniRoute") || !hasFailing(got, "tests", "conn1", "only contains the failure") {
		t.Fatalf("deactivation is containment; the recovery must clear the finding: %+v", got)
	}
}

func TestDoctorAcceptsPublishedInferenceURLForBareOrigin(t *testing.T) {
	f := newRouteFixture(t, "linux")
	f.t.Entry.URL = strings.TrimSuffix(strings.TrimRight(f.t.Entry.URL, "/"), "/v1")
	f.t.Entry.AltURLs = nil
	published := f.t.Entry.URL + "/v1"
	gateways := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": f.t.Entry}}
	got := f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{{"listed", published, "g1/qwen"}, {"unlisted", published, "gone-model"}}})
	if hasFinding(got, "agent", "listed") {
		t.Fatalf("the published /v1 URL of a bare-origin gateway is the gateway: %+v", got)
	}
	if !hasFailing(got, "agent", "unlisted", "not listed by the gateway") {
		t.Fatalf("the published URL gets the catalog check: %+v", got)
	}
	// A failed route read must not drop membership either.
	put(t, filepath.Join(f.dir, "combos-fail"), "", 0600)
	got = f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{{"listed", published, "g1/qwen"}}})
	if slices.ContainsFunc(got, func(x Finding) bool {
		return x.Check == "agent" && x.Subject == "listed" && strings.Contains(x.Detail, "matches no gateway")
	}) {
		t.Fatalf("with routes unreadable the published URL is still the gateway: %+v", got)
	}
}

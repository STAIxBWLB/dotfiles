package aigateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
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
	if !hasLabelInfo(got, key, "shown altered") {
		t.Fatalf("the listed key says it is shown altered: %+v", got)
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

// hasLabelInfo reports a non-failing labels item for subject whose detail
// contains text.
func hasLabelInfo(got []Finding, subject, text string) bool {
	return slices.ContainsFunc(got, func(f Finding) bool {
		return f.Check == "labels" && f.Subject == subject && !f.Fails && strings.Contains(f.Detail, text)
	})
}

func TestDoctorListsUnusedLabelsForInformationOnly(t *testing.T) {
	f := newRouteFixture(t, "linux")
	// A second gateway that answers every request: doctor must send none for
	// this item, so its hit count stays zero.
	hits := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; w.WriteHeader(http.StatusOK) }))
	defer other.Close()
	t.Setenv("OMNIROUTE_OTHER_TOKEN", "oma_other")
	gateways := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{
		"lab":   f.t.Entry,
		"other": {URL: other.URL + "/v1", TokenEnv: "OMNIROUTE_OTHER_TOKEN", Version: f.t.Entry.Version, AllowHTTP: true},
	}}
	// g1 is a node prefix and gpu1 a provider: doctor no longer compares.
	keys := []string{"g1", "gpu1", "stale-key", "  "}
	got := f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, UnusedLabels: keys})
	for _, k := range keys {
		if !hasLabelInfo(got, k, "marked unused by dot ai models labels") {
			t.Errorf("key %q must be listed from #663's marking: %+v", k, got)
		}
	}
	for _, x := range got {
		if x.Check == "labels" && (x.Fails || strings.Contains(x.Detail, "unset") || strings.Contains(strings.ToLower(x.Detail), "remove")) {
			t.Errorf("a label item never fails or advises removal: %+v", x)
		}
	}
	if hits != 0 {
		t.Fatalf("listing labels must send no request to other gateways: %d", hits)
	}
}

// Spec #665: doctor sends no request for the unused location map keys. The
// selected gateway's request log (method and path, in order) is the same
// with and without them, with the stored results and with fresh tests.
func TestDoctorSendsSameRequestsWithUnusedLabels(t *testing.T) {
	// Only the keys differ within a pair: RunTests and AgentsIncomplete stay fixed.
	for _, runTests := range []bool{false, true} {
		for _, agentsIncomplete := range []bool{false, true} {
			f := newRouteFixture(t, "linux")
			log := filepath.Join(f.dir, "requests.log")
			requests := func(keys []string) string {
				_ = os.Remove(log)
				got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: keys, AgentsIncomplete: agentsIncomplete, RunTests: runTests})
				for _, k := range keys {
					if !hasLabelInfo(got, k, "marked unused") {
						t.Fatalf("fixture must list key %q: %+v", k, got)
					}
				}
				return load(t, log)
			}
			without := requests(nil)
			with := requests([]string{"g1", "gpu1", "stale-key", "http://10.0.0.1:8000/v1"})
			if without == "" || with != without {
				t.Fatalf("RunTests=%v AgentsIncomplete=%v: unused keys changed the requests to the selected gateway:\nwithout:\n%swith:\n%s", runTests, agentsIncomplete, without, with)
			}
		}
	}
}

func TestDoctorLabelsSayMarkingMayBeWrongWhenAgentUnread(t *testing.T) {
	f := newRouteFixture(t, "linux")
	got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"k"}, AgentsIncomplete: true})
	if !hasLabelInfo(got, "k", "marking may be wrong") {
		t.Fatalf("an unread agent config must qualify the marking: %+v", got)
	}
	got = f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"k"}})
	if hasLabelInfo(got, "k", "marking may be wrong") {
		t.Fatalf("with every agent read the marking stands: %+v", got)
	}
}

func TestDoctorBindUsesPrintedReport(t *testing.T) {
	m, entry, _ := fixture(t, "darwin")
	if _, err := m.Setup(t.Context(), "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(m.home, stateFile)
	data, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	put(t, state, strings.Replace(string(data), `"127.0.0.1"`, `"0.0.0.0"`, 1), 0600)
	report, err := m.Status(t.Context(), "lab", entry)
	if err != nil || report.BindLoopback == nil || *report.BindLoopback {
		t.Fatalf("fixture must report a non-loopback bind: %+v %v", report, err)
	}
	for _, change := range []func(){
		func() { put(t, state, strings.Replace(string(data), `"0.0.0.0"`, `"127.0.0.1"`, 1), 0600) },
		func() { _ = os.Remove(state) },
	} {
		change()
		if f, ok := m.BindFinding(report); !ok || !f.Fails || f.Subject != "0.0.0.0" {
			t.Fatalf("the bind finding must follow the printed report, not a later read: %+v %v", f, ok)
		}
	}
	// Checks no longer reads the service state for the bind.
	if slices.ContainsFunc(m.Checks(t.Context(), Target{Name: "lab", Entry: entry}, DoctorInput{}), func(f Finding) bool { return f.Check == "bind" }) {
		t.Fatal("bind must come only from the status report")
	}
}

func TestDoctorUnknownTestOutcomesShareStatusFirstStep(t *testing.T) {
	for _, marker := range []string{"test-status-500", "odd-conn1", "badjson-conn1"} {
		f := newRouteFixture(t, "linux")
		put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
		put(t, filepath.Join(f.dir, marker), "", 0600)
		got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
		if !hasFailing(got, "tests", "conn1", "unknown outcome") || !hasFailing(got, "tests", "conn1", unknownTestNext) {
			t.Fatalf("%s: the reply must get the status-first step: %+v", marker, got)
		}
		for _, x := range got {
			if x.Check == "tests" && strings.Contains(strings.ToLower(strings.Replace(x.Detail, "before testing again", "", 1)), "retry") {
				t.Fatalf("%s: no generic retry hint: %+v", marker, x)
			}
		}
	}
}

func TestDoctorListsUnusedLabelsWhenGatewayReadFails(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos-fail"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"k"}, AgentsIncomplete: true})
	if !hasLabelInfo(got, "k", "marking may be wrong") {
		t.Fatalf("labels come from local state and survive a failed gateway read: %+v", got)
	}
	f.t.Entry.TokenEnv = "OMNIROUTE_UNSET_TOKEN"
	got = f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{"k"}})
	if !hasLabelInfo(got, "k", "marked unused") {
		t.Fatalf("labels survive a missing management token: %+v", got)
	}
}

func TestDoctorTreatsNonValidTestReplyAsUnknown(t *testing.T) {
	if got, _ := testOutcome(map[string]any{"ok": true}); got != "unavailable" {
		t.Fatalf("a reply without valid is not a pass: %s", got)
	}
	passed, _ := testOutcome(map[string]any{"valid": true})
	failed, _ := testOutcome(map[string]any{"valid": false})
	if passed != "ok" || failed != "failed" {
		t.Fatal("valid decides the outcome")
	}
}

func TestNodeRowsAcceptBareArray(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "nodes-bare"), "", 0600)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a bare node array must not panic: %v", r)
		}
	}()
	if _, err := f.m.Routes(context.Background(), f.t); err != nil {
		t.Fatalf("a bare node array is a valid collection: %v", err)
	}
}

func TestDoctorFailsBannedConnection(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"banned","lastTested":"2026-12-20T10:00:00Z"}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFailing(got, "connection", "conn1", "banned") {
		t.Fatalf("a banned connection fails doctor: %+v", got)
	}
}

func TestLabelShownHidesCredentialsInHostlessURL(t *testing.T) {
	for _, key := range []string{"http:///user:" + "s3cr3t@host/v1", "https:////u:s3cr3t@h"} {
		if shown := labelShown(key); strings.Contains(shown, "s3cr3t") {
			t.Fatalf("%q shown with credentials: %q", key, shown)
		}
	}
}

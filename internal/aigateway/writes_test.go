package aigateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelAddValidatesBareProviderModelID(t *testing.T) {
	const vendor = "vendor/model+"
	bare := vendor + strings.Repeat("m", 240-len(vendor))
	for _, arg := range []string{bare, "g1/" + bare} {
		f := newRouteFixture(t, "linux")
		preview, err := f.m.ModelAdd(t.Context(), f.t, "gpu1", arg, 0, true)
		if err != nil || len(preview.Plan) != 1 || !strings.Contains(preview.Plan[0], "model="+bare+" ") {
			t.Fatalf("preview did not use the bare ID: %v", err)
		}
		if _, err := f.m.ModelAdd(t.Context(), f.t, "gpu1", arg, 0, false); err != nil {
			t.Fatal(err)
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(load(t, filepath.Join(f.dir, "manual.json"))), &rows); err != nil ||
			len(rows) != 1 || rows[0]["id"] != bare {
			t.Fatalf("gateway did not store the exact model ID: %v", err)
		}
	}
	for _, arg := range []string{bare + "x", "g1/" + bare + "x", "g1/model\nwith-control"} {
		f := newRouteFixture(t, "linux")
		if _, err := f.m.ModelAdd(t.Context(), f.t, "gpu1", arg, 0, false); err == nil ||
			strings.Contains(f.requests(t), "POST /api/provider-models") {
			t.Fatalf("invalid model ID reached the mutation: %v", err)
		}
	}
}

func TestNodeWriteTestsOnlyPreflightConnections(t *testing.T) {
	for _, test := range []struct {
		name, rows, wantTest string
	}{
		{"empty set", `[{"id":"late","provider":"gpu1","isActive":false}]`, "unavailable"},
		{"one covered", `[{"id":"early","provider":"gpu1","isActive":true},{"id":"late","provider":"gpu1","isActive":false}]`, "partial"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRouteFixture(t, "linux")
			put(t, filepath.Join(f.dir, "connections.json"), test.rows, 0600)
			// Activate the late connection after the write and its read-back,
			// on the inventory read that precedes the connection tests.
			put(t, filepath.Join(f.dir, "activate-on"), "/api/providers 6", 0600)
			res, err := f.m.NodeSetURL(t.Context(), f.t, "gpu1", "https://standby.example/v1", false)
			if err != nil || res.Test != test.wantTest || !strings.Contains(strings.Join(res.Notes, "\n"), "Skipped: late") {
				t.Fatalf("test=%q notes=%v error=%v", res.Test, res.Notes, err)
			}
			requests := f.requests(t)
			covered := test.name == "one covered"
			if strings.Contains(requests, "POST /api/providers/late/test") ||
				strings.Contains(requests, "POST /api/providers/early/test") != covered ||
				strings.Contains(requests, "GET "+adminScopeProbe) != covered {
				t.Fatal("test requests did not match the preflight scope")
			}
		})
	}
}

func TestNodeWriteReportsPartialTestCoverage(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"),
		`[{"id":"pass","provider":"gpu1","isActive":true},{"id":"leased","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "skip-leased"), "", 0600)
	res, err := f.m.NodeSetURL(t.Context(), f.t, "gpu1", "https://standby.example/v1", false)
	if err != nil || res.Test != "partial" || !strings.Contains(strings.Join(res.Notes, "\n"), "Skipped: leased") {
		t.Fatalf("test=%q notes=%v error=%v", res.Test, res.Notes, err)
	}
}

func TestRedirectedWriteKeepsGatewayOriginGuidance(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "patch-status"), "307", 0600)
	res, err := f.m.ComboSet(t.Context(), f.t, "fast", []string{"g1/qwen"}, false)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusTemporaryRedirect ||
		!strings.Contains(err.Error(), "Redirects are refused") ||
		!strings.Contains(err.Error(), "ai.gateways.<name>.url at the gateway origin") ||
		res.Snapshot == "" || !strings.Contains(err.Error(), res.Snapshot) {
		t.Fatalf("redirect did not preserve the HTTP refusal and snapshot: %v", err)
	}
}

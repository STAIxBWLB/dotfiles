package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// Issue #742: a very long unknown comboDefaults key that every combo repeats
// must not grow the doctor text or JSON report.
func TestAIGatewayDoctorReportBoundedWithLongSettingsKey(t *testing.T) {
	const combos = 20
	home := t.TempDir()
	g := newProviderGateway(t, home, "          shared: true\n")
	g.conns = []map[string]any{
		{"id": "o1", "provider": "openai", "name": "openai-credits", "authType": "apikey", "isActive": true, "testStatus": "active"},
	}
	g.models = []any{map[string]any{"provider": "openai", "model": "gpt-x", "fullModel": "openai/gpt-x", "available": true}}
	for i := range combos {
		g.combos = append(g.combos, map[string]any{"id": fmt.Sprintf("c%d", i), "name": fmt.Sprintf("combo%d", i), "models": []any{"openai/gpt-x"}})
	}
	upstream, err := url.Parse(g.url)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	var key atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/settings" {
			proxy.ServeHTTP(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"modalityBridgeVisionEnabled": false, "modalityBridgeAudioEnabled": false,
			"comboDefaults": map[string]any{key.Load().(string): 0},
		})
	}))
	t.Cleanup(server.Close)
	g.configure(t, home, server.URL, "          shared: true\n")
	for _, args := range [][]string{{"ai", "gateway", "doctor"}, {"ai", "gateway", "doctor", "--json"}} {
		report := func(k string) string {
			key.Store(k)
			out, diag, err := runDotForTest(args...)
			if err != nil {
				t.Fatalf("%v: an undetermined combo must not fail doctor: %v\n%s%s", args, err, out, diag)
			}
			if !strings.Contains(out+diag, "comboDefaults") {
				t.Fatalf("%v: the report does not name comboDefaults:\n%s%s", args, out, diag)
			}
			return out + diag
		}
		short := report("futureKnob")
		long := report(strings.Repeat("futureKnob", 200))
		// The key is shown in at most 43 bytes, once per combo.
		if grown := len(long) - len(short); grown > combos*43 {
			t.Fatalf("%v: a 2000-byte key grew the report by %d bytes", args, grown)
		}
	}
}

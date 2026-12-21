package aigateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// The test binary doubles as a fake omniroute when invoked through a symlink
// of that name. Route commands must never run it: it records the call and fails.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "omniroute" {
		os.WriteFile(filepath.Join(filepath.Dir(os.Args[0]), "cli-called"), []byte(strings.Join(os.Args[1:], " ")), 0600)
		os.Exit(99)
	}
	os.Exit(m.Run())
}

const routeSecret = "oma_route-secret-SHOULD-NOT-LEAK"

// fakeGateway serves the 3.8.53 management routes from JSON files in dir.
func fakeGateway(t *testing.T, dir string) *httptest.Server {
	read := func(name string) any {
		var v any
		data, _ := os.ReadFile(filepath.Join(dir, name))
		json.Unmarshal(data, &v)
		return v
	}
	write := func(name string, v any) {
		data, _ := json.Marshal(v)
		os.WriteFile(filepath.Join(dir, name), data, 0600)
	}
	frozen := func() bool { _, err := os.Stat(filepath.Join(dir, "frozen")); return err == nil }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := os.OpenFile(filepath.Join(dir, "requests.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		fmt.Fprintf(f, "%s %s\n", r.Method, r.URL.RequestURI())
		f.Close()
		if r.Header.Get("Authorization") != "Bearer "+routeSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if status, err := os.ReadFile(filepath.Join(dir, "status")); err == nil {
			code, _ := strconv.Atoi(strings.TrimSpace(string(status)))
			w.Header().Set("Location", "http://elsewhere.invalid/")
			w.WriteHeader(code)
			fmt.Fprint(w, `"error body"`)
			return
		}
		// A "mutate" file "<path> <n>" adds a row on the nth GET of path,
		// as another writer would between dot's read and its re-check.
		if spec, err := os.ReadFile(filepath.Join(dir, "mutate")); err == nil && r.Method == "GET" {
			var mpath string
			var n int
			fmt.Sscanf(string(spec), "%s %d", &mpath, &n)
			if mpath == r.URL.Path {
				count, _ := os.ReadFile(filepath.Join(dir, "mutate-count"))
				c, _ := strconv.Atoi(string(count))
				c++
				os.WriteFile(filepath.Join(dir, "mutate-count"), []byte(strconv.Itoa(c)), 0600)
				if c == n {
					file := map[string]string{"/api/providers": "connections.json", "/api/provider-models": "manual.json"}[mpath]
					list, _ := read(file).([]any)
					write(file, append(list, map[string]any{"id": "intruder", "provider": "gpu1"}))
				}
			}
		}
		// "activate-on" "<path> <n>" activates every connection on the nth GET.
		if spec, err := os.ReadFile(filepath.Join(dir, "activate-on")); err == nil && r.Method == "GET" {
			var apath string
			var n int
			fmt.Sscanf(string(spec), "%s %d", &apath, &n)
			if apath == r.URL.Path {
				count, _ := os.ReadFile(filepath.Join(dir, "activate-count"))
				c, _ := strconv.Atoi(string(count))
				c++
				os.WriteFile(filepath.Join(dir, "activate-count"), []byte(strconv.Itoa(c)), 0600)
				if c == n {
					conns, _ := read("connections.json").([]any)
					for _, row := range conns {
						row.(map[string]any)["isActive"] = true
					}
					write("connections.json", conns)
				}
			}
		}
		// "rename-prefix-on" "<path> <n>" renames gpu1's prefix on the nth GET.
		if spec, err := os.ReadFile(filepath.Join(dir, "rename-prefix-on")); err == nil && r.Method == "GET" {
			var rpath string
			var n int
			fmt.Sscanf(string(spec), "%s %d", &rpath, &n)
			if rpath == r.URL.Path {
				count, _ := os.ReadFile(filepath.Join(dir, "rename-count"))
				c, _ := strconv.Atoi(string(count))
				c++
				os.WriteFile(filepath.Join(dir, "rename-count"), []byte(strconv.Itoa(c)), 0600)
				if c == n {
					list, _ := read("nodes.json").([]any)
					for _, row := range list {
						if m := row.(map[string]any); m["id"] == "gpu1" {
							m["prefix"] = "renamed"
						}
					}
					write("nodes.json", list)
				}
			}
		}
		emit := func(v any) { json.NewEncoder(w).Encode(v) }
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		nodes, _ := read("nodes.json").([]any)
		path := r.URL.Path
		switch {
		case r.Method == "GET" && path == "/api/provider-nodes":
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			end := min(len(nodes), offset+limit)
			emit(map[string]any{"nodes": nodes[min(offset, end):end], "total": len(nodes)})
		case r.Method == "PUT" && strings.HasPrefix(path, "/api/provider-nodes/"):
			// 3.8.53 replaces these fields and requires name and prefix.
			if body["name"] == nil || body["prefix"] == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, n := range nodes {
				row := n.(map[string]any)
				if row["id"] != strings.TrimPrefix(path, "/api/provider-nodes/") || frozen() {
					continue
				}
				data, _ := json.Marshal(body)
				os.WriteFile(filepath.Join(dir, "put-body.json"), data, 0600)
				// 3.8.55 replaces only the fields present in the body.
				for _, k := range []string{"name", "prefix", "baseUrl", "customHeaders"} {
					if v, ok := body[k]; ok {
						row[k] = v
					}
				}
				// 3.8.53 normalizes Anthropic URLs and copies the base URL
				// into every attached connection's providerSpecificData.
				stored, _ := body["baseUrl"].(string)
				stored = strings.TrimSpace(stored)
				if row["type"] == "anthropic-compatible" {
					stored = strings.TrimSuffix(stored, "/")
					suffix := regexp.MustCompile(`(?i)/messages(\?[^#]*)?$`)
					if strings.HasPrefix(row["id"].(string), "anthropic-compatible-cc-") {
						suffix = regexp.MustCompile(`(?i)/(v\d+/)?messages(\?[^#]*)?$`)
					}
					stored = suffix.ReplaceAllString(stored, "")
				}
				row["baseUrl"] = stored
				conns, _ := read("connections.json").([]any)
				for _, c := range conns {
					crow := c.(map[string]any)
					if crow["provider"] != row["id"] {
						continue
					}
					psd, _ := crow["providerSpecificData"].(map[string]any)
					if psd == nil {
						psd = map[string]any{}
					}
					if _, err := os.Stat(filepath.Join(dir, "psd-drift")); err != nil {
						psd["baseUrl"] = stored
					}
					psd["nodeName"] = row["name"]
					// A body with customHeaders rewrites each connection's own.
					if h, ok := body["customHeaders"]; ok {
						psd["customHeaders"] = h
					}
					crow["providerSpecificData"] = psd
				}
				if _, err := os.Stat(filepath.Join(dir, "drop-conns-on-put")); err == nil {
					conns = []any{}
				}
				write("connections.json", conns)
			}
			write("nodes.json", nodes)
			emit(map[string]any{"ok": true})
		case r.Method == "GET" && path == "/api/providers" && func() bool {
			_, err := os.Stat(filepath.Join(dir, "providers-fail-once"))
			return err == nil
		}():
			os.Remove(filepath.Join(dir, "providers-fail-once"))
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == "GET" && path == "/api/providers":
			emit(map[string]any{"connections": read("connections.json")})
		case r.Method == "POST" && strings.HasPrefix(path, "/api/providers/") && strings.HasSuffix(path, "/test"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/providers/"), "/test")
			if _, err := os.Stat(filepath.Join(dir, "refuse-"+id)); err == nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			// 3.8.55 stores the result on the connection record.
			status := "active"
			if _, err := os.Stat(filepath.Join(dir, "test-status-500")); err == nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if _, err := os.Stat(filepath.Join(dir, "skip-"+id)); err == nil {
				// A skipped test leaves the stored result in place.
				emit(map[string]any{"skipped": true})
				return
			}
			if _, err := os.Stat(filepath.Join(dir, "fail-"+id)); err == nil {
				status = "error"
				emit(map[string]any{"valid": false, "error": "connection refused"})
			} else {
				emit(map[string]any{"valid": true})
			}
			conns, _ := read("connections.json").([]any)
			for _, c := range conns {
				if crow := c.(map[string]any); crow["id"] == id {
					crow["testStatus"], crow["lastTested"] = status, "2026-12-21T00:00:00Z"
				}
			}
			write("connections.json", conns)
		case r.Method == "GET" && path == "/api/combos":
			combos := read("combos.json")
			// 3.8.55 recomputes hiddenMembers on every GET
			// (chunks/92185.js); "derive-hidden" mimics that.
			if _, err := os.Stat(filepath.Join(dir, "derive-hidden")); err == nil {
				list, _ := combos.([]any)
				for _, c := range list {
					m := c.(map[string]any)
					m["hiddenMembers"] = []any{fmt.Sprint(len(anyList(m["models"])))}
				}
			}
			emit(map[string]any{"combos": combos})
		case r.Method == "GET" && (path == "/api/system/version" || path == "/api/monitoring/health"):
			// 3.8.55 refuses a scoped token on /api/system/version;
			// "system-version-refused" mimics that.
			if _, err := os.Stat(filepath.Join(dir, "system-version-refused")); err == nil && path == "/api/system/version" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			// "health-version-missing" mimics a health payload without version.
			if _, err := os.Stat(filepath.Join(dir, "health-version-missing")); err == nil && path == "/api/monitoring/health" {
				emit(map[string]any{"status": "healthy"})
				return
			}
			// The fixture runs 3.8.55 unless "running-version" says
			// otherwise; "unknown" answers 404 as a server without it.
			v, err := os.ReadFile(filepath.Join(dir, "running-version"))
			if err != nil {
				v = []byte("3.8.55")
			}
			if strings.TrimSpace(string(v)) == "denied" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if strings.TrimSpace(string(v)) == "unknown" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			emit(map[string]any{"current": strings.TrimSpace(string(v)), "version": strings.TrimSpace(string(v))})
		case r.Method == "PATCH" && strings.HasPrefix(path, "/api/combos/") && func() bool {
			_, err := os.Stat(filepath.Join(dir, "patch-status"))
			return err == nil
		}():
			code, _ := os.ReadFile(filepath.Join(dir, "patch-status"))
			n, _ := strconv.Atoi(strings.TrimSpace(string(code)))
			w.WriteHeader(n)
		case r.Method == "PATCH" && strings.HasPrefix(path, "/api/combos/"):
			data, _ := json.Marshal(body)
			os.WriteFile(filepath.Join(dir, "patch-body.json"), data, 0600)
			combos := read("combos.json").([]any)
			for _, c := range combos {
				row := c.(map[string]any)
				if row["id"] == strings.TrimPrefix(path, "/api/combos/") && !frozen() {
					for k, v := range body {
						row[k] = v
					}
					// 3.8.55 mirrors the models into an existing routes.chat.
					if routes, ok := row["routes"].(map[string]any); ok {
						if chat, ok := routes["chat"].(map[string]any); ok && body["models"] != nil {
							chat["models"] = body["models"]
						}
					}
				}
			}
			write("combos.json", combos)
			if code, err := os.ReadFile(filepath.Join(dir, "status-after-patch")); err == nil {
				os.WriteFile(filepath.Join(dir, "status"), code, 0600)
			}
			emit(map[string]any{"ok": true})
		case r.Method == "GET" && path == "/api/models":
			emit(map[string]any{"models": read("models.json")})
		case r.Method == "GET" && path == "/api/cli/tokens":
			// 3.8.55 reserves this route for the admin scope.
			if _, err := os.Stat(filepath.Join(dir, "scope-refused")); err == nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if _, err := os.Stat(filepath.Join(dir, "probe-503")); err == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			// Not JSON, with a marker: the probe must not read or print it.
			fmt.Fprint(w, "TOKEN-LIST-MARKER not json")
		case r.Method == "GET" && path == "/api/settings":
			emit(read("settings.json"))
		case r.Method == "GET" && path == "/api/provider-models":
			all, _ := read("manual.json").([]any)
			list := []any{}
			for _, row := range all {
				if p, _ := row.(map[string]any)["provider"].(string); p == "" || p == r.URL.Query().Get("provider") {
					list = append(list, row)
				}
			}
			emit(map[string]any{"models": list})
		case r.Method == "POST" && path == "/api/provider-models":
			list, _ := read("manual.json").([]any)
			if !frozen() {
				row := map[string]any{"id": body["modelId"], "provider": body["provider"], "apiKey": routeSecret}
				if n, ok := body["max_input_tokens"]; ok {
					row["inputTokenLimit"] = n
				}
				list = append(list, row)
			}
			write("manual.json", list)
			emit(map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type routeFixture struct {
	m    *Manager
	t    Target
	dir  string
	home string
}

func newRouteFixture(t *testing.T, platform string) routeFixture {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "bin")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, "omniroute")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("OMNIROUTE_LAB_TOKEN", routeSecret)
	put(t, filepath.Join(dir, "nodes.json"), `[
 {"id":"gpu1","name":"GPU 1","prefix":"g1","baseUrl":"http://10.0.0.1:8000/v1","customHeaders":{"Authorization":"Bearer `+routeSecret+`"},"apiKey":"`+routeSecret+`"},
 {"id":"gpu2","name":"GPU 2","prefix":"g2","baseUrl":"http://10.0.0.2:8000/v1","enabled":false}]`, 0600)
	put(t, filepath.Join(dir, "connections.json"), `[
 {"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active","apiKey":"`+routeSecret+`","providerSpecificData":{"baseUrl":"http://10.0.0.1:8000/v1","nodeName":"old","apiKey":"`+routeSecret+`","extraApiKeys":["`+routeSecret+`-2",{"value":"`+routeSecret+`-3"}],"x-api-key":"`+routeSecret+`-4","oauth":{"refresh":"`+routeSecret+`-5"}}},
 {"id":"conn2","provider":"gpu2","isActive":false}]`, 0600)
	put(t, filepath.Join(dir, "combos.json"), `[
 {"id":"c1","name":"coding","strategy":"priority","models":[{"model":"g1/qwen","weight":3},{"model":"g2/qwen"}],"config":{"retries":2}},
 {"id":"c2","name":"fast","models":["g1/small"]}]`, 0600)
	put(t, filepath.Join(dir, "models.json"), `[{"provider":"gpu1","model":"qwen","fullModel":"gpu1/qwen","available":true},{"provider":"gpu2","model":"qwen","fullModel":"gpu2/qwen","available":true},{"provider":"gpu1","model":"small","fullModel":"gpu1/small","available":true},{"provider":"gpu1","model":"off","fullModel":"gpu1/off","available":false}]`, 0600)
	put(t, filepath.Join(dir, "settings.json"), `{"modalityBridgeVisionEnabled":false,"modalityBridgeAudioEnabled":false}`, 0600)
	srv := fakeGateway(t, dir)
	m := New(home, platform, true)
	t.Cleanup(func() {
		if data, err := os.ReadFile(filepath.Join(dir, "cli-called")); err == nil {
			t.Errorf("route code ran omniroute %s", data)
		}
	})
	return routeFixture{m, Target{Name: "lab", Entry: config.GatewayConfig{URL: srv.URL + "/v1", TokenEnv: "OMNIROUTE_LAB_TOKEN", Version: "3.8.55"}}, dir, home}
}

func (f routeFixture) requests(t *testing.T) string {
	return load(t, filepath.Join(f.dir, "requests.log"))
}

func TestRoutesReadsNodesCombosAndModels(t *testing.T) {
	f := newRouteFixture(t, "linux")
	r, err := f.m.Routes(context.Background(), f.t)
	if err != nil {
		t.Fatal(err)
	}
	if r.Schema != RoutesSchema || len(r.Nodes) != 2 || r.Nodes[1].Active || r.Nodes[0].Prefix != "g1" {
		t.Fatalf("unexpected routes: %+v", r)
	}
	if !slices.Equal(r.Combos[0].Targets, []string{"g1/qwen", "g2/qwen"}) || !slices.Equal(r.Models, []string{"g1/off", "g1/qwen", "g1/small", "g2/qwen", "gpu1/off", "gpu1/qwen", "gpu1/small", "gpu2/qwen"}) {
		t.Fatalf("unexpected combos/models: %+v", r)
	}
	out, _ := json.Marshal(r)
	if strings.Contains(string(out), routeSecret) {
		t.Fatal("routes JSON leaked a credential")
	}
	if !strings.Contains(f.requests(t), "GET /api/provider-nodes?offset=0") {
		t.Fatal("routes must read nodes over HTTP")
	}
}

func TestComboSetSendsCompleteArrayAndKeepsFields(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	dry, err := f.m.ComboSet(ctx, f.t, "coding", []string{"g2/qwen", "g1/qwen", "g1/small"}, true)
	if err != nil || dry.Snapshot != "" {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "patch-body.json")); err == nil {
		t.Fatal("dry run must not patch")
	}
	before := load(t, filepath.Join(f.dir, "combos.json"))
	res, err := f.m.ComboSet(ctx, f.t, "coding", []string{"g2/qwen", "g1/qwen", "g1/small"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(res.Snapshot); err != nil || !strings.HasPrefix(res.Snapshot, filepath.Join(f.home, backupDir)) {
		t.Fatalf("snapshot missing: %s", res.Snapshot)
	}
	var body map[string][]any
	json.Unmarshal([]byte(load(t, filepath.Join(f.dir, "patch-body.json"))), &body)
	if len(body) != 1 || len(body["models"]) != 3 {
		t.Fatalf("PATCH body must hold only the complete models array: %v", body)
	}
	if kept, _ := body["models"][1].(map[string]any); kept["weight"] != float64(3) {
		t.Fatalf("existing target lost its fields: %v", body["models"])
	}
	var was, now []map[string]any
	json.Unmarshal([]byte(before), &was)
	json.Unmarshal([]byte(load(t, filepath.Join(f.dir, "combos.json"))), &now)
	if !sameExcept(was[0], now[0], "models") || !sameExcept(was[1], now[1]) {
		t.Fatal("other combo fields changed")
	}
}

func TestReadBackMismatchNamesSnapshot(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "frozen"), "", 0600)
	ctx := context.Background()
	for _, write := range []func() (WriteResult, error){
		func() (WriteResult, error) { return f.m.ComboSet(ctx, f.t, "coding", []string{"g2/qwen"}, false) },
		func() (WriteResult, error) { return f.m.NodeSetURL(ctx, f.t, "gpu1", "http://10.0.0.9:8000/v1", false) },
		func() (WriteResult, error) { return f.m.ModelAdd(ctx, f.t, "gpu1", "new-model", 0, false) },
	} {
		res, err := write()
		var rb *ReadBackError
		if !errors.As(err, &rb) || res.Snapshot == "" || !strings.Contains(err.Error(), res.Snapshot) {
			t.Fatalf("want read-back error naming the snapshot, got %v (%+v)", err, res)
		}
		if _, err := os.Stat(res.Snapshot); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNodeWritesSnapshotApplyAndTest(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	res, err := f.m.NodeSetURL(ctx, f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err != nil || res.Test != "ok" || res.Snapshot == "" {
		t.Fatalf("set-url: %+v %v", res, err)
	}
	if !strings.Contains(f.requests(t), "PUT /api/provider-nodes/gpu1\nGET /api/provider-nodes?offset=0&limit=100\nGET /api/providers\nGET /api/providers\nGET /api/providers\nPOST /api/providers/conn1/test") {
		t.Fatalf("node write must PUT, read back and test: %s", f.requests(t))
	}
	if res, err = f.m.ModelAdd(ctx, f.t, "gpu1", "new-model", 4096, false); err != nil || res.Snapshot == "" {
		t.Fatalf("model add: %+v %v", res, err)
	}
	if _, err = f.m.ModelAdd(ctx, f.t, "gpu1", "new-model", 0, false); err == nil {
		t.Fatal("model add must refuse an existing model")
	}
}

func TestNoSecretInArgvOutputOrBackups(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	var outputs []any
	r, _ := f.m.Routes(ctx, f.t)
	outputs = append(outputs, r)
	for _, write := range []func() (WriteResult, error){
		func() (WriteResult, error) { return f.m.NodeSetURL(ctx, f.t, "gpu1", "http://10.0.0.9:8000/v1", false) },
		func() (WriteResult, error) { return f.m.ComboSet(ctx, f.t, "fast", []string{"g1/qwen"}, false) },
		func() (WriteResult, error) { return f.m.ModelAdd(ctx, f.t, "gpu1", "m2", 0, false) },
	} {
		res, err := write()
		if err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, res)
	}
	outputs = append(outputs, f.m.Checks(ctx, f.t, DoctorInput{}))
	data, _ := json.Marshal(outputs)
	if strings.Contains(string(data), routeSecret) || strings.Contains(f.requests(t), routeSecret) {
		t.Fatal("credential leaked into output or a request URL")
	}
	filepath.WalkDir(filepath.Join(f.home, stateDir), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(load(t, path), routeSecret) {
			t.Fatalf("credential leaked into %s", path)
		}
		return nil
	})
}

func hasFinding(fs []Finding, check, subject string) bool {
	return slices.ContainsFunc(fs, func(f Finding) bool { return f.Check == check && f.Subject == subject && f.Fails })
}

func TestDoctorFindings(t *testing.T) {
	f := newRouteFixture(t, "darwin")
	ctx := context.Background()
	gateways := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": f.t.Entry}}
	clean := f.m.Checks(ctx, f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{{"qwen", f.t.Entry.URL, "g1/qwen"}}})
	if slices.ContainsFunc(clean, func(x Finding) bool { return x.Fails }) {
		t.Fatalf("clean gateway reported %+v", clean)
	}
	put(t, filepath.Join(f.dir, "settings.json"), `{"visionBridgeEnabled":true,"modalityBridgeVisionMode":"auto","modalityBridgeAudioEnabled":true}`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error","lastTested":"2026-12-20T10:00:00Z"},{"id":"conn2","provider":"gpu2","isActive":false}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen"]},{"id":"c3","name":"slow","models":["g2/qwen","g1/qwen"]}]`, 0600)
	put(t, filepath.Join(f.home, stateFile), `{"gateway":"lab","runs_here":true,"listen":"0.0.0.0","port":"20128"}`, 0600)
	got := f.m.Checks(ctx, f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{
		{"qwen", f.t.Entry.URL, "gone-model"},
		{"pi", "http://elsewhere:1/v1", "x"},
	}, UnusedLabels: []string{"g1", "stale-key"}})
	for _, want := range [][2]string{{"bridges", "vision"}, {"bridges", "audio"}, {"bind", "0.0.0.0"}, {"combo", "coding"}, {"combo", "slow"}, {"agent", "qwen"}, {"agent", "pi"}, {"labels", "stale-key"}} {
		if !hasFinding(got, want[0], want[1]) {
			t.Errorf("missing finding %v in %+v", want, got)
		}
	}
	if hasFinding(got, "labels", "g1") {
		t.Error("a label keyed by a node prefix is in use")
	}
}

func TestComboModelsKeepsStepIdentity(t *testing.T) {
	current := []any{
		map[string]any{"model": "g1/qwen", "connectionId": "a"},
		map[string]any{"model": "g1/qwen", "connectionId": "b"},
		map[string]any{"comboName": "fallback"},
		map[string]any{"providerId": "g2", "modelPattern": "*"},
	}
	targets := []string{"g2/*", "combo:fallback", "g1/qwen", "g1/qwen"}
	got := comboModels(current, targets)
	want := []any{current[3], current[2], current[0], current[1]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("steps lost identity: %v", got)
	}
	if c := comboFrom(map[string]any{"id": "x", "models": current}); !slices.Equal(c.Targets, []string{"g1/qwen", "g1/qwen", "combo:fallback", "g2/*"}) {
		t.Fatalf("targets: %v", c.Targets)
	}
}

func TestTransportFailures(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	for _, code := range []string{"302", "403", "500"} {
		put(t, filepath.Join(f.dir, "status"), code, 0600)
		_, err := f.m.Routes(ctx, f.t)
		var he *HTTPError
		if !errors.As(err, &he) || !strings.Contains(err.Error(), "GET /api/provider-nodes returned HTTP "+code) || strings.Contains(err.Error(), "elsewhere") {
			t.Fatalf("status %s: %v", code, err)
		}
	}
	os.Remove(filepath.Join(f.dir, "status"))
	put(t, filepath.Join(f.dir, "settings.json"), `"denied"`, 0600)
	if got := f.m.Checks(ctx, f.t, DoctorInput{}); !hasFinding(got, "bridges", "") {
		t.Fatalf("an unreadable settings response must fail the bridge check: %+v", got)
	}
	before := load(t, filepath.Join(f.dir, "requests.log"))
	t.Setenv("OMNIROUTE_LAB_TOKEN", "")
	if _, err := f.m.Routes(ctx, f.t); err == nil || !strings.Contains(err.Error(), "OMNIROUTE_LAB_TOKEN is empty") {
		t.Fatalf("empty token: %v", err)
	}
	if load(t, filepath.Join(f.dir, "requests.log")) != before {
		t.Fatal("an empty token must send no request")
	}
}

func TestNodeSetURLKeepsStoredFields(t *testing.T) {
	f := newRouteFixture(t, "linux")
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false); err != nil {
		t.Fatal(err)
	}
	if got := load(t, filepath.Join(f.dir, "nodes.json")); !strings.Contains(got, `"customHeaders":{"Authorization"`) || !strings.Contains(got, `"name":"GPU 1"`) {
		t.Fatalf("PUT dropped stored node fields: %s", got)
	}
}

func TestSnapshotNameIsBounded(t *testing.T) {
	f := newRouteFixture(t, "linux")
	long := strings.Repeat("m", 200)
	path, err := f.m.snapshot(f.t, "model-add-"+long+"-"+long, map[string]any{"id": long})
	if err != nil || len(filepath.Base(path)) > 200 || !strings.Contains(load(t, path), long) {
		t.Fatalf("snapshot name not bounded: %s %v", path, err)
	}
}

func TestDoctorLabelsCheckOtherGateways(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	other := newRouteFixture(t, "linux")
	put(t, filepath.Join(other.dir, "nodes.json"), `[{"id":"far","prefix":"farp","baseUrl":"http://10.9.9.9/v1"}]`, 0600)
	gateways := config.GatewaysConfig{Entries: map[string]config.GatewayConfig{"lab": f.t.Entry, "remote": other.t.Entry}}
	got := f.m.Checks(ctx, f.t, DoctorInput{Gateways: gateways, UnusedLabels: []string{"farp", "stale"}})
	if hasFinding(got, "labels", "farp") || !hasFinding(got, "labels", "stale") {
		t.Fatalf("labels across gateways: %+v", got)
	}
	gateways.Entries["broken"] = config.GatewayConfig{URL: other.t.Entry.URL, Version: "3.8.53"}
	got = f.m.Checks(ctx, f.t, DoctorInput{Gateways: gateways, UnusedLabels: []string{"stale"}, InputErrors: []string{"bad.json unreadable"}})
	if hasFinding(got, "labels", "stale") || !slices.ContainsFunc(got, func(x Finding) bool { return x.Check == "labels" && !x.Fails }) || !hasFinding(got, "inputs", "") {
		t.Fatalf("unreadable gateway must downgrade, input errors must fail: %+v", got)
	}
}

func TestStatusChecksRunNoConnectionTest(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "fail-conn1"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	if strings.Contains(f.requests(t), "/test") || hasFinding(got, "combo", "coding") {
		t.Fatalf("status checks must read stored results only: %+v %s", got, f.requests(t))
	}
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error"}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("a stored failed test must be reported: %+v", got)
	}
}

func TestDoctorReadsPinnedConnectionResult(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[
 {"id":"good","provider":"gpu1","isActive":true,"testStatus":"active"},{"id":"bad","provider":"gpu1","isActive":true,"testStatus":"error"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[{"model":"g1/qwen","connectionId":"bad"}]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("doctor must read the pinned connection's stored result: %+v", got)
	}
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[{"model":"g1/qwen","connectionId":"good"}]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); hasFinding(got, "combo", "coding") {
		t.Fatalf("another connection's failure must not count: %+v", got)
	}
}

func TestDoctorTestFlagRunsFreshTests(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "fail-conn1"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); hasFinding(got, "combo", "coding") {
		t.Fatalf("without --test the stored passing result counts: %+v", got)
	}
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if !strings.Contains(f.requests(t), "POST /api/providers/conn1/test") || !hasFinding(got, "combo", "coding") {
		t.Fatalf("--test must run the test and judge the fresh result: %+v %s", got, f.requests(t))
	}
	if strings.Contains(f.requests(t), "POST /api/providers/conn2/test") {
		t.Fatal("--test must skip inactive connections")
	}
}

func TestDoctorSendsNoWriteAndReportsStoredTime(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error","lastTested":"2026-12-20T10:00:00Z"}]`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	if !hasFinding(got, "combo", "coding") || !slices.ContainsFunc(got, func(x Finding) bool { return strings.Contains(x.Detail, "recorded 2026-12-20T10:00:00Z") }) {
		t.Fatalf("doctor must fail on the stored result and say when it was recorded: %+v", got)
	}
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
	got = f.m.Checks(context.Background(), f.t, DoctorInput{})
	if hasFinding(got, "combo", "coding") || !slices.ContainsFunc(got, func(x Finding) bool { return x.Check == "combo" && !x.Fails }) {
		t.Fatalf("no stored result must be a non-failing could-not-run finding: %+v", got)
	}
	for _, line := range strings.Split(f.requests(t), "\n") {
		if line != "" && !strings.HasPrefix(line, "GET ") {
			t.Fatalf("doctor sent a non-GET request: %s", line)
		}
	}
}

func TestModelAddStripsNodePrefix(t *testing.T) {
	f := newRouteFixture(t, "linux")
	if _, err := f.m.ModelAdd(context.Background(), f.t, "gpu1", "g1/qwen", 0, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(load(t, filepath.Join(f.dir, "manual.json")), `"id":"qwen"`) {
		t.Fatal("model add must send the ID without the node prefix")
	}
}

func TestRedactKeepsLimits(t *testing.T) {
	got := redact(map[string]any{"inputTokenLimit": 1.0, "outputTokenLimit": 2.0, "apiKey": "x", "customHeaders": map[string]any{}, "accessToken": "y"}).(map[string]any)
	if len(got) != 2 || got["inputTokenLimit"] == nil || got["outputTokenLimit"] == nil {
		t.Fatalf("redaction: %v", got)
	}
}

func TestStepConnectionsAndStepsKept(t *testing.T) {
	combo := map[string]any{"allowedConnectionIds": []any{"c9"}}
	if got := stepConnections(map[string]any{"model": "g1/q", "allowedConnectionIds": []any{"a", "b"}}, combo); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("step allowlist: %v", got)
	}
	if got := stepConnections("g1/q", combo); !slices.Equal(got, []string{"c9"}) {
		t.Fatalf("combo allowlist: %v", got)
	}
	sent := []any{map[string]any{"model": "g1/q", "weight": 3}}
	if stepsKept(sent, []any{map[string]any{"model": "g1/q"}}) || !stepsKept(sent, []any{map[string]any{"model": "g1/q", "weight": 3.0, "id": "x"}}) {
		t.Fatal("step read-back must compare the fields dot sent")
	}
}

func TestTestNodeReturnsRefusal(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true}]`, 0600)
	if _, err := f.m.TestNode(context.Background(), f.t, "gpu1", nil); err != nil {
		t.Fatal(err)
	}
	f.t.Entry.TokenEnv = "OMNIROUTE_OTHER_TOKEN"
	t.Setenv("OMNIROUTE_OTHER_TOKEN", "oma_wrong")
	if _, err := f.m.TestNode(context.Background(), f.t, "gpu1", nil); err == nil {
		t.Fatal("a refused test must be an error, not a result")
	}
}

func TestNodeSetURLConnectionSideEffects(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	dry, err := f.m.NodeSetURL(ctx, f.t, "gpu1", "http://10.0.0.9:8000/v1", true)
	if err != nil || !slices.Equal(dry.Connections, []string{"conn1"}) || !strings.Contains(strings.Join(dry.Plan, "\n"), "connections conn1") {
		t.Fatalf("dry run must list attached connections: %+v %v", dry, err)
	}
	res, err := f.m.NodeSetURL(ctx, f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(res.Notes, "\n")
	if !strings.Contains(notes, "last writer wins") || !strings.Contains(notes, "connection conn1: providerSpecificData keys also changed: nodeName") {
		t.Fatalf("notes: %q", notes)
	}
	snap := load(t, res.Snapshot)
	if !strings.Contains(snap, `"nodeName": "old"`) || strings.Contains(snap, routeSecret) {
		t.Fatalf("snapshot must hold redacted providerSpecificData: %s", snap)
	}
	put(t, filepath.Join(f.dir, "psd-drift"), "", 0600)
	_, err = f.m.NodeSetURL(ctx, f.t, "gpu1", "http://10.0.0.7:8000/v1", false)
	var rb *ReadBackError
	if !errors.As(err, &rb) || !strings.Contains(err.Error(), "conn1") {
		t.Fatalf("a connection baseUrl mismatch must fail read-back: %v", err)
	}
}

func TestAnthropicMessagesNormalization(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"ant","type":"anthropic-compatible","name":"A","prefix":"a","baseUrl":"http://10.0.0.3/v1"}]`, 0600)
	ctx := context.Background()
	dry, err := f.m.NodeSetURL(ctx, f.t, "ant", "http://10.0.0.4/v1/messages", true)
	if err != nil || !strings.Contains(dry.Plan[0], "stored as http://10.0.0.4/v1)") {
		t.Fatalf("dry run must show the stored URL: %+v %v", dry, err)
	}
	if _, err := f.m.NodeSetURL(ctx, f.t, "ant", "http://10.0.0.4/v1/messages", false); err != nil {
		t.Fatalf("normalized URL must pass read-back: %v", err)
	}
	if res, _ := f.m.NodeSetURL(ctx, f.t, "ant", "http://10.0.0.5/v1/messages", true); res.After.(Node).BaseURL != "http://10.0.0.5/v1" {
		t.Fatalf("dry run After must hold the stored URL: %+v", res.After)
	}
	for _, c := range []struct{ typ, id, in, want string }{
		{"openai-compatible", "o", " http://x/v1/messages ", "http://x/v1/messages"},
		{"anthropic-compatible", "a", "http://x/v1/messages/", "http://x/v1"},
		{"anthropic-compatible", "a", "http://x/v1/Messages?beta=true", "http://x/v1"},
		{"anthropic-compatible", "anthropic-compatible-cc-relay", "http://x/api/v1/messages", "http://x/api"},
		{"anthropic-compatible", "anthropic-compatible-cc-relay", "http://x/api/v2/messages?x=1", "http://x/api"},
		{"anthropic-compatible", "a", "http://x/api/v1/messages", "http://x/api/v1"},
	} {
		if got := normalizeNodeURL(c.typ, c.id, c.in); got != c.want {
			t.Errorf("normalizeNodeURL(%s, %s, %q) = %q, want %q", c.typ, c.id, c.in, got, c.want)
		}
	}
	put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"anthropic-compatible-cc-relay","type":"anthropic-compatible","name":"C","prefix":"cc","baseUrl":"http://10.0.0.3/api"}]`, 0600)
	if _, err := f.m.NodeSetURL(ctx, f.t, "anthropic-compatible-cc-relay", "http://10.0.0.6/api/v1/messages", false); err != nil {
		t.Fatalf("Claude Code URL must pass read-back: %v", err)
	}
}

func TestEveryAppliedWriteSaysLastWriterWins(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	for _, write := range []func() (WriteResult, error){
		func() (WriteResult, error) { return f.m.ComboSet(ctx, f.t, "fast", []string{"g1/qwen"}, false) },
		func() (WriteResult, error) { return f.m.ModelAdd(ctx, f.t, "gpu1", "m3", 0, false) },
	} {
		res, err := write()
		if err != nil || !slices.Contains(res.Notes, lastWriterWins) {
			t.Fatalf("missing last writer wins note: %+v %v", res, err)
		}
	}
}

func TestComboNamesWithSpacesAndBrackets(t *testing.T) {
	if !validName("Coding [GPU] fast") || !validName("combo:my combo") || validName(" lead") || validName("a\nb") {
		t.Fatal("combo name validation")
	}
}

func TestSnapshotHoldsNoFixtureSecret(t *testing.T) {
	f := newRouteFixture(t, "linux")
	res, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err != nil {
		t.Fatal(err)
	}
	snap := load(t, res.Snapshot)
	for _, secret := range []string{routeSecret, routeSecret + "-2", routeSecret + "-3", routeSecret + "-4", routeSecret + "-5", "route-secret"} {
		if strings.Contains(snap, secret) {
			t.Fatalf("snapshot holds %s: %s", secret, snap)
		}
	}
	if !strings.Contains(snap, `"nodeName": "old"`) {
		t.Fatalf("snapshot lost non-secret fields: %s", snap)
	}
}

func TestRoutesListManualModels(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "manual.json"), `[{"id":"hand","provider":"gpu1"}]`, 0600)
	r, err := f.m.Routes(context.Background(), f.t)
	if err != nil || !slices.Contains(r.Models, "g1/hand") || !slices.Contains(r.Models, "gpu1/hand") || slices.Contains(r.Models, "g2/hand") {
		t.Fatalf("manual models must be listed: %v %v", r.Models, err)
	}
	gateways := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": f.t.Entry}}
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{{"qwen", f.t.Entry.URL, "g1/hand"}}}); hasFinding(got, "agent", "qwen") {
		t.Fatalf("an agent on a manual model is routed: %+v", got)
	}
}

func TestWritesRefuseDriftAfterSnapshot(t *testing.T) {
	f := newRouteFixture(t, "linux")
	ctx := context.Background()
	// Node write: connections are read twice before the snapshot.
	put(t, filepath.Join(f.dir, "mutate"), "/api/providers 3", 0600)
	_, err := f.m.NodeSetURL(ctx, f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err == nil || !strings.Contains(err.Error(), "connections of node gpu1 changed") || strings.Contains(f.requests(t), "PUT ") {
		t.Fatalf("connection drift must refuse before the PUT: %v", err)
	}
	os.Remove(filepath.Join(f.dir, "mutate-count"))
	put(t, filepath.Join(f.dir, "mutate"), "/api/provider-models 2", 0600)
	_, err = f.m.ModelAdd(ctx, f.t, "gpu1", "new", 0, false)
	if err == nil || !strings.Contains(err.Error(), "models of node gpu1 changed") || strings.Contains(f.requests(t), "POST /api/provider-models") {
		t.Fatalf("model list drift must refuse before the POST: %v", err)
	}
}

func TestModelAddRejectsEmptyID(t *testing.T) {
	f := newRouteFixture(t, "linux")
	if _, err := f.m.ModelAdd(context.Background(), f.t, "gpu1", "g1/", 0, true); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("an empty model ID after the prefix must be refused: %v", err)
	}
}

func TestFailedTestSurvivesLaterRefusal(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"bad","provider":"gpu1","isActive":true},{"id":"gone","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "fail-bad"), "", 0600)
	// The fake refuses the test request for "gone" with HTTP 403.
	put(t, filepath.Join(f.dir, "refuse-gone"), "", 0600)
	got, err := f.m.TestNode(context.Background(), f.t, "gpu1", nil)
	if got != "failed" || err == nil {
		t.Fatalf("want failed plus the refusal, got %q %v", got, err)
	}
}

func TestReadBackHTTPFailureNamesRequest(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "status-after-patch"), "503", 0600)
	_, err := f.m.ComboSet(context.Background(), f.t, "fast", []string{"g1/qwen"}, false)
	var rb *ReadBackError
	if !errors.As(err, &rb) || !strings.Contains(err.Error(), "GET /api/combos returned HTTP 503") {
		t.Fatalf("read-back failure must name method, path and status: %v", err)
	}
}

func TestComboSetAcceptsChatRouteMirror(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen","g2/qwen"],"routes":{"chat":{"models":["g1/qwen","g2/qwen"],"strategy":"priority"},"vision":{"models":["g1/qwen"]}}}]`, 0600)
	if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"g2/qwen", "g1/qwen"}, false); err != nil {
		t.Fatalf("the server's chat mirror must pass read-back: %v", err)
	}
}

func TestNodeWriteFailsWhenConnectionDisappears(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "drop-conns-on-put"), "", 0600)
	_, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	var rb *ReadBackError
	if !errors.As(err, &rb) || !strings.Contains(err.Error(), "conn1") {
		t.Fatalf("a missing connection must fail read-back: %v", err)
	}
}

func TestNodeWriteRefusedTestExitsNonzero(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"bad","provider":"gpu1","isActive":true},{"id":"gone","provider":"gpu1","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "fail-bad"), "", 0600)
	put(t, filepath.Join(f.dir, "refuse-gone"), "", 0600)
	res, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err == nil || res.Test != "failed" || !strings.Contains(err.Error(), res.Snapshot) {
		t.Fatalf("want failed test plus an error naming the snapshot: %+v %v", res, err)
	}
}

func TestStepAllowlistBeatsPinAndBadSecondaryIsUnchecked(t *testing.T) {
	if got := stepConnections(map[string]any{"connectionId": "a", "allowedConnectionIds": []any{"b", "c"}}, nil); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("explicit allowlist must win over the pin: %v", got)
	}
	f := newRouteFixture(t, "linux")
	gateways := config.GatewaysConfig{Entries: map[string]config.GatewayConfig{"lab": f.t.Entry, "bad": {URL: "ftp://x", TokenEnv: "OMNIROUTE_LAB_TOKEN", Version: "3.8.53"}}}
	got := f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, UnusedLabels: []string{"stale"}})
	if hasFinding(got, "labels", "stale") {
		t.Fatalf("an invalid secondary gateway must leave labels unchecked: %+v", got)
	}
}

func TestRedactTypedRowsAndExactURLAndStringMirror(t *testing.T) {
	data, _ := json.Marshal(redact([]map[string]any{{"id": "m", "apiKey": routeSecret, "headers": map[string]any{"x": routeSecret}}}))
	if strings.Contains(string(data), routeSecret) || !strings.Contains(string(data), `"id":"m"`) {
		t.Fatalf("typed rows must be redacted: %s", data)
	}
	if !routesKept(map[string]any{"chat": map[string]any{"models": []any{"a", "b"}}}, map[string]any{"chat": map[string]any{"models": []any{"b", "a"}}}, []any{"b", "a"}) {
		t.Fatal("a mirrored string order must pass")
	}
	if routesKept(map[string]any{"chat": map[string]any{"models": []any{"a", "b"}}}, map[string]any{"chat": map[string]any{"models": []any{"a", "b"}}}, []any{"b", "a"}) {
		t.Fatal("an unmirrored string order must fail read-back")
	}
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "psd-drift"), "", 0600)
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"providerSpecificData":{"baseUrl":"http://10.0.0.9:8000/v1/"}}]`, 0600)
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false); err == nil {
		t.Fatal("a connection URL differing by a trailing slash must fail read-back")
	}
}

func TestDoctorModelCheckWithSharedGatewayURL(t *testing.T) {
	f := newRouteFixture(t, "linux")
	gateways := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": f.t.Entry, "alias": f.t.Entry, "zz": f.t.Entry}}
	for i := 0; i < 5; i++ {
		got := f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{{"qwen", f.t.Entry.URL, "gone-model"}}})
		if !hasFinding(got, "agent", "qwen") {
			t.Fatalf("a missing model must be reported whichever entry shares the URL: %+v", got)
		}
	}
}

func TestDoctorJudgesFreshOutcomeNotStoredStatus(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error"}]`, 0600)
	put(t, filepath.Join(f.dir, "skip-conn1"), "", 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if hasFinding(got, "combo", "coding") || !slices.ContainsFunc(got, func(x Finding) bool {
		return x.Subject == "coding" && strings.Contains(x.Detail, "no fresh test result")
	}) {
		t.Fatalf("a skipped fresh test must not fail on an old stored error: %+v", got)
	}
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active","lastTested":"2026-12-20T10:00:00Z"}]`, 0600)
	got = f.m.Checks(context.Background(), f.t, DoctorInput{})
	if !slices.ContainsFunc(got, func(x Finding) bool {
		return !x.Fails && strings.Contains(x.Detail, "passed its last stored test") && strings.Contains(x.Detail, "recorded 2026-12-20T10:00:00Z")
	}) {
		t.Fatalf("a passing stored result must be shown with its time: %+v", got)
	}
}

func TestDoctorUsesRawStepOfFirstTarget(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"good","provider":"gpu1","isActive":true,"testStatus":"active"},{"id":"bad","provider":"gpu1","isActive":true,"testStatus":"error"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[{"unknown":true},{"model":"g1/qwen","connectionId":"bad"}]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("the pin of the step that yields the first target must apply: %+v", got)
	}
}

func TestRedactStripsRelativeEndpointQuery(t *testing.T) {
	got := redact(map[string]any{"chatPath": "/chat?key=" + routeSecret, "modelsPath": "models#frag", "name": "a?b"}).(map[string]any)
	if got["chatPath"] != "/chat" || got["modelsPath"] != "models" || got["name"] != "a?b" {
		t.Fatalf("endpoint queries must be stripped: %v", got)
	}
}

// recordingTransport records request URLs and answers 200 with an empty
// node list, so the transport guard can be tested on any origin.
type recordingTransport struct{ urls *[]string }

func (r recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	*r.urls = append(*r.urls, req.URL.String())
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"nodes":[],"total":0}`)), Header: http.Header{}, Request: req}, nil
}

func TestTokenTransportGuard(t *testing.T) {
	t.Setenv("OMNIROUTE_LAB_TOKEN", routeSecret)
	var urls []string
	m := New(t.TempDir(), "linux", true)
	m.mgmtClient = &http.Client{Transport: recordingTransport{&urls}}
	target := func(raw string, allow bool) Target {
		return Target{Name: "lab", Entry: config.GatewayConfig{URL: raw, TokenEnv: "OMNIROUTE_LAB_TOKEN", Version: "3.8.55", AllowHTTP: allow}}
	}
	if _, err := m.nodeRows(context.Background(), target("http://10.0.0.5:20128/v1", false)); err == nil || !strings.Contains(err.Error(), "allow_http") || len(urls) != 0 {
		t.Fatalf("non-loopback http without allow_http must refuse before any request: %v %v", err, urls)
	}
	for _, c := range []struct {
		raw   string
		allow bool
	}{{"http://10.0.0.5:20128/v1", true}, {"http://127.0.0.1:20128/v1", false}, {"http://localhost:20128/v1", false}, {"http://[::1]:20128/v1", false}, {"https://gw.example:443/v1", false}} {
		before := len(urls)
		if _, err := m.nodeRows(context.Background(), target(c.raw, c.allow)); err != nil || len(urls) == before {
			t.Fatalf("%s (allow_http=%v) must send: %v", c.raw, c.allow, err)
		}
	}
}

func TestRefusedScopeBlocksWriteAndFailsDoctorTest(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "scope-refused"), "", 0600)
	before := load(t, filepath.Join(f.dir, "nodes.json"))
	_, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err == nil || !errors.Is(err, ErrScopeRefused) || strings.Contains(f.requests(t), "PUT ") || load(t, filepath.Join(f.dir, "nodes.json")) != before {
		t.Fatalf("a refused scope check must write nothing: %v %s", err, f.requests(t))
	}
	if _, err := os.Stat(filepath.Join(f.home, backupDir)); err == nil {
		t.Fatal("a refused scope check must leave no snapshot")
	}
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	if !hasFinding(got, "tests", "") || strings.Contains(f.requests(t), "/test") {
		t.Fatalf("doctor --test must fail on a refused scope and run no test: %+v", got)
	}
	os.Remove(filepath.Join(f.dir, "scope-refused"))
	put(t, filepath.Join(f.dir, "refuse-conn1"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}); !hasFinding(got, "tests", "conn1") {
		t.Fatalf("a test refused with 403 must fail doctor --test: %+v", got)
	}
}

func TestDoctorKnowsGatewayOriginLabel(t *testing.T) {
	f := newRouteFixture(t, "linux")
	origin, _ := gatewayOrigin(f.t.Entry.URL)
	gateways := config.GatewaysConfig{Default: "lab", Entries: map[string]config.GatewayConfig{"lab": f.t.Entry}}
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{Gateways: gateways, UnusedLabels: []string{origin}}); hasFinding(got, "labels", origin) {
		t.Fatalf("a gateway origin label is in use: %+v", got)
	}
}

func TestScopeProbeDiscardsBody(t *testing.T) {
	f := newRouteFixture(t, "linux")
	if err := f.m.checkTestScope(context.Background(), f.t); err != nil {
		t.Fatalf("a non-JSON probe body must not be parsed: %v", err)
	}
	res, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true})
	data, _ := json.Marshal([]any{res, got, fmt.Sprint(err)})
	if err != nil || strings.Contains(string(data), "TOKEN-LIST-MARKER") {
		t.Fatalf("probe body leaked or write failed: %v %s", err, data)
	}
}

func TestDoctorTestHTTPFailuresFail(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"active"}]`, 0600)
	put(t, filepath.Join(f.dir, "test-status-500"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}); !hasFinding(got, "tests", "conn1") {
		t.Fatalf("a test POST with HTTP 500 must fail doctor --test: %+v", got)
	}
	os.Remove(filepath.Join(f.dir, "test-status-500"))
	put(t, filepath.Join(f.dir, "probe-503"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}); !hasFinding(got, "tests", "") {
		t.Fatalf("a probe with HTTP 503 must fail doctor --test: %+v", got)
	}
	os.Remove(filepath.Join(f.dir, "probe-503"))
	put(t, filepath.Join(f.dir, "skip-conn1"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}); slices.ContainsFunc(got, func(x Finding) bool { return x.Fails }) {
		t.Fatalf("an explicit skipped response stays non-failing: %+v", got)
	}
}

func TestNodeWriteRefusesActivationDrift(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":false,"providerSpecificData":{"baseUrl":"http://10.0.0.1:8000/v1"}}]`, 0600)
	put(t, filepath.Join(f.dir, "activate-on"), "/api/providers 3", 0600)
	_, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err == nil || !strings.Contains(err.Error(), "changed") || strings.Contains(f.requests(t), "PUT ") {
		t.Fatalf("a connection activated after the scope decision must refuse before the PUT: %v", err)
	}
}

func TestSnapshotNamesGateway(t *testing.T) {
	f := newRouteFixture(t, "linux")
	res, err := f.m.ComboSet(context.Background(), f.t, "fast", []string{"g1/qwen"}, false)
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := gatewayOrigin(f.t.Entry.URL)
	if snap := load(t, res.Snapshot); !strings.Contains(snap, `"gateway": "lab"`) || !strings.Contains(snap, `"origin": "`+origin+`"`) {
		t.Fatalf("snapshot must name its gateway and origin: %s", snap)
	}
}

func TestStatusRefusesDisallowedTransportBeforeHealth(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	m := New(t.TempDir(), "linux", true)
	if _, err := m.Status(context.Background(), "lab", config.GatewayConfig{URL: "http://10.255.255.1:20128/v1", TokenEnv: "OMNIROUTE_LAB_TOKEN", Version: "3.8.55"}); err == nil || !strings.Contains(err.Error(), "allow_http") {
		t.Fatalf("status must refuse a disallowed transport: %v", err)
	}
	t.Setenv("OMNIROUTE_EMPTY_TOKEN", "")
	if _, err := m.Status(context.Background(), "lab", config.GatewayConfig{URL: srv.URL + "/v1", TokenEnv: "OMNIROUTE_EMPTY_TOKEN", Version: "3.8.55"}); err == nil || hits != 0 {
		t.Fatalf("status must refuse an empty token before any request: %v hits=%d", err, hits)
	}
}

func TestBridgesDefaultEnabledWhenUnset(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "settings.json"), `{}`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	if !hasFinding(got, "bridges", "vision") || !hasFinding(got, "bridges", "audio") {
		t.Fatalf("unset bridge flags are enabled by default in 3.8.55: %+v", got)
	}
	put(t, filepath.Join(f.dir, "settings.json"), `{"visionBridgeEnabled":false,"modalityBridgeAudioEnabled":false}`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); hasFinding(got, "bridges", "vision") || hasFinding(got, "bridges", "audio") {
		t.Fatalf("explicit false and the legacy vision flag must be honored: %+v", got)
	}
}

func TestDoctorTestEnumerationFailureFails(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "providers-fail-once"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}); !hasFinding(got, "tests", "") {
		t.Fatalf("a failed connection listing must fail doctor --test: %+v", got)
	}
}

func TestAmbiguousMutationErrorSaysCompare(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "patch-status"), "500", 0600)
	_, err := f.m.ComboSet(context.Background(), f.t, "fast", []string{"g1/qwen"}, false)
	if err == nil || !strings.Contains(err.Error(), "uncertain") || !strings.Contains(err.Error(), "Compare dot ai gateway routes") || strings.Contains(err.Error(), "and retry") {
		t.Fatalf("a 5xx write must not suggest a blind retry: %v", err)
	}
	put(t, filepath.Join(f.dir, "patch-status"), "400", 0600)
	if _, err = f.m.ComboSet(context.Background(), f.t, "fast", []string{"g1/qwen"}, false); err == nil || !strings.Contains(err.Error(), "Nothing was changed") {
		t.Fatalf("a 4xx write is a definite refusal: %v", err)
	}
}

func TestDoctorReportsEveryFreshFailure(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true},{"id":"conn2","provider":"gpu2","isActive":true}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen"]}]`, 0600)
	put(t, filepath.Join(f.dir, "fail-conn2"), "", 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{RunTests: true}); !hasFinding(got, "tests", "conn2") {
		t.Fatalf("a failed test outside first targets must fail doctor --test: %+v", got)
	}
}

func TestDoctorFollowsNestedFirstTarget(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"outer","models":[{"kind":"combo-ref","comboName":"inner"}]},{"id":"c2","name":"inner","models":["g2/qwen"]},{"id":"c3","name":"loop","models":[{"kind":"combo-ref","comboName":"loop"}]}]`, 0600)
	got := f.m.Checks(context.Background(), f.t, DoctorInput{})
	if !hasFinding(got, "combo", "outer") {
		t.Fatalf("a nested first target on an inactive node must be reported: %+v", got)
	}
	if !slices.ContainsFunc(got, func(x Finding) bool { return x.Subject == "loop" && strings.Contains(x.Detail, "cannot be evaluated") }) {
		t.Fatalf("an unresolvable nested route must be reported: %+v", got)
	}
}

func TestRoutesListConfiguredAliases(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"gpu1","model":"qwen","fullModel":"gpu1/qwen","alias":"fast-coder"},{"provider":"gpu1","model":"small","fullModel":"gpu1/small","alias":"small"}]`, 0600)
	r, err := f.m.Routes(context.Background(), f.t)
	if err != nil || !slices.Contains(r.Models, "fast-coder") || slices.Contains(r.Models, "small") {
		t.Fatalf("configured aliases are listed, fallback names are not: %v %v", r.Models, err)
	}
}

func TestModelAddRefusesPrefixDrift(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "rename-prefix-on"), "/api/provider-nodes 2", 0600)
	_, err := f.m.ModelAdd(context.Background(), f.t, "gpu1", "g1/new", 0, false)
	if err == nil || !strings.Contains(err.Error(), "current prefix") || strings.Contains(f.requests(t), "POST /api/provider-models") {
		t.Fatalf("a renamed prefix must refuse before the POST: %v", err)
	}
}

func TestComboSelectorAmbiguity(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"fast","name":"coding","models":["g1/qwen"]},{"id":"c2","name":"fast","models":["g1/small"]}]`, 0600)
	if _, err := f.m.ComboSet(context.Background(), f.t, "fast", []string{"g1/qwen"}, true); err == nil || !strings.Contains(err.Error(), "more than one") {
		t.Fatalf("an ID that is another combo's name must be refused: %v", err)
	}
	if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"g1/small"}, true); err != nil {
		t.Fatalf("an unambiguous name resolves: %v", err)
	}
}

func TestLabelFindingHidesURLCredentials(t *testing.T) {
	f := newRouteFixture(t, "linux")
	key := "http://user:" + routeSecret + "@10.9.9.9:8000/v1?key=" + routeSecret
	got := f.m.Checks(context.Background(), f.t, DoctorInput{UnusedLabels: []string{key}})
	data, _ := json.Marshal(got)
	if strings.Contains(string(data), routeSecret) || !hasFinding(got, "labels", "http://10.9.9.9:8000/v1") {
		t.Fatalf("label findings must hide URL credentials: %s", data)
	}
}

func TestComboSetNormalizesComboNameTarget(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen"]},{"id":"c2","name":"fast","models":["g1/small"]}]`, 0600)
	res, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"g1/qwen", "fast"}, false)
	if err != nil || !slices.Equal(res.After.([]string), []string{"g1/qwen", "combo:fast"}) {
		t.Fatalf("a bare combo name must be written and verified as a combo reference: %+v %v", res, err)
	}
}

func TestNodeSetURLNeedsHostname(t *testing.T) {
	f := newRouteFixture(t, "linux")
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://:8000/v1", true); err == nil {
		t.Fatal("a URL without a host name must be refused")
	}
}

func TestNodeWriteKeepsConnectionHeaders(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"providerSpecificData":{"baseUrl":"http://10.0.0.1:8000/v1","customHeaders":{"X-Conn":"own-value"}}}]`, 0600)
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(load(t, filepath.Join(f.dir, "put-body.json")), "customHeaders") {
		t.Fatal("the PUT must not carry customHeaders, which would overwrite connection headers")
	}
	if !strings.Contains(load(t, filepath.Join(f.dir, "connections.json")), `"X-Conn":"own-value"`) {
		t.Fatal("a connection's own headers must survive a node URL change")
	}
	if !strings.Contains(load(t, filepath.Join(f.dir, "nodes.json")), `"customHeaders":{"Authorization"`) {
		t.Fatal("the node's stored headers must be kept")
	}
}

func TestSnapshotOmitsRequestTemplates(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "nodes.json"), `[{"id":"gpu1","name":"GPU 1","prefix":"g1","baseUrl":"http://10.0.0.1:8000/v1","customJsonConfig":{"body":{"upstream":"`+routeSecret+`-json"}}}]`, 0600)
	res, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false)
	if err != nil {
		t.Fatal(err)
	}
	snap := load(t, res.Snapshot)
	if strings.Contains(snap, routeSecret) || !strings.Contains(snap, "omitted: request template") {
		t.Fatalf("a request template must be left out of the snapshot: %s", snap)
	}
}

func TestComboSetKeepsExplicitModelStepAndRefusesAmbiguousName(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"gpu1","model":"qwen","fullModel":"gpu1/qwen","alias":"fast"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":[{"model":"g1/qwen"},{"model":"fast","weight":2}]},{"id":"c2","name":"fast","models":["g1/small"]},{"id":"c3","name":"other","models":["g1/qwen"]}]`, 0600)
	res, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"fast", "g1/qwen"}, false)
	if err != nil || !slices.Equal(res.After.([]string), []string{"fast", "g1/qwen"}) || !strings.Contains(load(t, filepath.Join(f.dir, "patch-body.json")), `"weight":2`) {
		t.Fatalf("an existing model step must keep its type and fields: %+v %v", res, err)
	}
	if _, err := f.m.ComboSet(context.Background(), f.t, "other", []string{"fast"}, true); err == nil || !strings.Contains(err.Error(), "combo:fast") {
		t.Fatalf("a bare name that is both a model and a combo must be refused: %v", err)
	}
}

func TestDoctorResolvesAliasFirstTarget(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"gpu2","model":"qwen","fullModel":"gpu2/qwen","alias":"coder"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["coder"]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("an alias first target on an inactive node must fail doctor: %+v", got)
	}
}

func TestPreflightGuardsPlainHTTPWithOrWithoutToken(t *testing.T) {
	plain := Target{Name: "lab", Entry: config.GatewayConfig{URL: "http://10.9.9.9:20128/v1", Version: "3.8.55"}}
	if err := Preflight(plain); err == nil || !strings.Contains(err.Error(), "allow_http") {
		t.Fatalf("plain non-loopback HTTP needs allow_http even without a token: %v", err)
	}
	m := New(t.TempDir(), "linux", true)
	if _, err := m.Status(context.Background(), "lab", plain.Entry); err == nil || !strings.Contains(err.Error(), "allow_http") {
		t.Fatalf("status must refuse before the health probe: %v", err)
	}
	if got := m.Checks(context.Background(), plain, DoctorInput{}); !slices.ContainsFunc(got, func(x Finding) bool { return x.Fails }) {
		t.Fatalf("doctor checks must fail without sending a request: %+v", got)
	}
	allowed := plain
	allowed.Entry.AllowHTTP = true
	if err := Preflight(allowed); err != nil {
		t.Fatalf("allow_http admits plain HTTP: %v", err)
	}
	t.Setenv("OMNIROUTE_LAB_TOKEN", routeSecret)
	withToken := plain
	withToken.Entry.TokenEnv = "OMNIROUTE_LAB_TOKEN"
	if err := Preflight(withToken); err == nil || !strings.Contains(err.Error(), "allow_http") {
		t.Fatalf("a token over plain non-loopback HTTP must be refused: %v", err)
	}
}

func TestNodeSetURLRefusesHeaderLossBefore3855(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"providerSpecificData":{"baseUrl":"http://10.0.0.1:8000/v1","customHeaders":{"X-Conn":"own"}}}]`, 0600)
	f.t.Entry.Version = "3.8.55"
	for _, running := range []string{"unknown", "3.8.53"} {
		put(t, filepath.Join(f.dir, "running-version"), running, 0600)
		if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false); err == nil || !strings.Contains(err.Error(), "custom headers") || strings.Contains(f.requests(t), "PUT ") {
			t.Fatalf("running %q with pin 3.8.55 would or might erase headers, so the write must stop before the PUT: %v", running, err)
		}
	}
	put(t, filepath.Join(f.dir, "running-version"), "3.8.55", 0600)
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", false); err != nil {
		t.Fatalf("3.8.55 keeps headers when they are omitted: %v", err)
	}
}

func TestDoctorChecksBuiltinProviderFirstTarget(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"oa1","provider":"openai","isActive":true,"testStatus":"error"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai/gpt-x"]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("a built-in provider first target with a failed stored test must fail doctor: %+v", got)
	}
}

func TestNodeSetURLRefusesPortOutOfRange(t *testing.T) {
	f := newRouteFixture(t, "linux")
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:65536/v1", true); err == nil {
		t.Fatal("a port above 65535 must be refused in the preview too")
	}
}

func TestDoctorResolvesBuiltinProviderAlias(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"friendliai","model":"m","fullModel":"friendli/m"}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"fr1","provider":"friendliai","isActive":true,"testStatus":"error"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["friendli/m"]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("a provider alias prefix must resolve to its connections: %+v", got)
	}
}

func TestNodeSetURLRefusesBareQueryOrFragment(t *testing.T) {
	f := newRouteFixture(t, "linux")
	for _, raw := range []string{"http://10.0.0.9:8000/v1?", "http://10.0.0.9:8000/v1#"} {
		if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", raw, true); err == nil {
			t.Fatalf("%q must be refused", raw)
		}
	}
}

func TestComboSetIgnoresDerivedHiddenMembers(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "derive-hidden"), "", 0600)
	if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"g2/qwen"}, false); err != nil {
		t.Fatalf("hiddenMembers is recomputed on every GET, so a changed value is not a read-back mismatch: %v", err)
	}
}

func TestNodeSetURLRefusesSystemOneNode(t *testing.T) {
	f := newRouteFixture(t, "linux")
	nodes := load(t, filepath.Join(f.dir, "nodes.json"))
	put(t, filepath.Join(f.dir, "nodes.json"), strings.Replace(nodes, `"id":"gpu1"`, `"id":"gpu1","type":"systemone-compatible"`, 1), 0600)
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", true); err == nil || !strings.Contains(err.Error(), "System One") || strings.Contains(f.requests(t), "PUT ") {
		t.Fatalf("a System One node update leaves connection URLs stale, so it must be refused before the PUT: %v", err)
	}
}

func TestNodeSetURLHeaderGuardVersionEvidence(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"providerSpecificData":{"customHeaders":{"X-Conn":"own"}}}]`, 0600)
	for _, v := range []string{"3.8", "3.8.55.1", "3.8.55-rc"} {
		put(t, filepath.Join(f.dir, "running-version"), v, 0600)
		if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", true); err == nil || !strings.Contains(err.Error(), "custom headers") {
			t.Fatalf("version %q is not evidence that headers survive: %v", v, err)
		}
	}
}

func TestDoctorResolvesComboReferenceByName(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":"error"}]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["combo:x2"]},{"id":"x2","name":"other","models":["g2/qwen"]},{"id":"c3","name":"x2","models":["g1/qwen"]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("combo:x2 names the combo called x2, whose first target failed: %+v", got)
	}
}

func TestNodeSetURLNamesScopedTokenVersionLimit(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"providerSpecificData":{"customHeaders":{"X-Conn":"own"}}}]`, 0600)
	put(t, filepath.Join(f.dir, "running-version"), "denied", 0600)
	_, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", true)
	if err == nil || !strings.Contains(err.Error(), "cannot read the running OmniRoute version") || strings.Contains(err.Error(), "Upgrade") {
		t.Fatalf("a 401 from the version route must name the token limit, not ask for an upgrade: %v", err)
	}
}

func TestRequestRefusesUnscopedCredential(t *testing.T) {
	f := newRouteFixture(t, "linux")
	t.Setenv("OMNIROUTE_LAB_TOKEN", "sk-inference-key-SHOULD-NOT-LEAK")
	for _, err := range []error{Preflight(f.t), func() error { _, err := f.m.Routes(context.Background(), f.t); return err }()} {
		if err == nil || !strings.Contains(err.Error(), "OMNIROUTE_LAB_TOKEN") || strings.Contains(err.Error(), "SHOULD-NOT-LEAK") {
			t.Fatalf("a non-oma_ credential must be refused by name only: %v", err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(f.dir, "requests.log")); len(data) != 0 {
		t.Fatalf("no request may be sent: %s", data)
	}
}

func TestDoctorReportsKnownProviderWithNoConnections(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"openai","model":"gpt-x","fullModel":"openai/gpt-x"}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), `[]`, 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["openai/gpt-x"]}]`, 0600)
	if got := f.m.Checks(context.Background(), f.t, DoctorInput{}); !hasFinding(got, "combo", "coding") {
		t.Fatalf("a listed provider with no connections is inactive and must be reported: %+v", got)
	}
}

func TestComboSetAllowsAliasOfAllowedProvider(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "models.json"), `[{"provider":"openai","model":"gpt-x","fullModel":"openai/gpt-x","alias":"quick"}]`, 0600)
	combos := load(t, filepath.Join(f.dir, "combos.json"))
	put(t, filepath.Join(f.dir, "combos.json"), strings.Replace(combos, `"name":"coding",`, `"name":"coding","allowedProviders":["g1","openai"],`, 1), 0600)
	if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"g1/qwen", "quick"}, true); err != nil {
		t.Fatalf("alias quick resolves to allowed provider openai: %v", err)
	}
}

func TestDoctorStoredActiveWithoutTestTimeIsUntested(t *testing.T) {
	if got, _ := storedResult([]connection{{ID: "a", Provider: "p", Active: true, Test: "active"}}, "p", nil); got == "ok" {
		t.Fatal("active without a recorded test time is not a passed test")
	}
}

func TestComboSetReorderKeepsNodeIDAllowlist(t *testing.T) {
	f := newRouteFixture(t, "linux")
	combos := load(t, filepath.Join(f.dir, "combos.json"))
	put(t, filepath.Join(f.dir, "combos.json"), strings.Replace(combos, `"name":"coding",`, `"name":"coding","allowedProviders":["gpu1"],`, 1), 0600)
	if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"g2/qwen", "g1/qwen"}, false); err != nil {
		t.Fatalf("a models-only PATCH keeps allowedProviders, so a reorder by prefix is safe: %v", err)
	}
	if body := load(t, filepath.Join(f.dir, "patch-body.json")); strings.Contains(body, "allowedProviders") || strings.Contains(body, "overrideAllowedProviders") {
		t.Fatalf("the PATCH must send models only: %s", body)
	}
	if !strings.Contains(load(t, filepath.Join(f.dir, "combos.json")), `"allowedProviders":["gpu1"]`) {
		t.Fatal("allowedProviders must be unchanged after the reorder")
	}
}

func TestCollectionRefusesNonObjectRows(t *testing.T) {
	if _, err := collection(map[string]any{"connections": []any{"x", 3}}, "connections", "connections"); err == nil {
		t.Fatal("rows that are not objects must not read as an empty inventory")
	}
	if rows, err := collection(map[string]any{"connections": []any{}}, "connections", "connections"); err != nil || len(rows) != 0 {
		t.Fatalf("an empty array is a valid empty inventory: %v", err)
	}
}

func TestComboSetAcceptsLongExistingTarget(t *testing.T) {
	f := newRouteFixture(t, "linux")
	long := "g1/" + strings.Repeat("m", 250)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen","`+long+`"]}]`, 0600)
	if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{long, "g1/qwen"}, true); err != nil {
		t.Fatalf("a target up to 300 characters is valid: %v", err)
	}
	if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{"g1/" + strings.Repeat("m", 300)}, true); err == nil {
		t.Fatal("a target over 300 characters must be refused")
	}
}

func TestComboSetDryRunRefusesCycle(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen"]},{"id":"c2","name":"inner","models":["combo:coding"]}]`, 0600)
	for _, target := range []string{"combo:coding", "combo:inner"} {
		if _, err := f.m.ComboSet(context.Background(), f.t, "coding", []string{target, "g1/qwen"}, true); err == nil || !strings.Contains(err.Error(), "itself") {
			t.Fatalf("%s makes a cycle and must be refused in the preview: %v", target, err)
		}
	}
}

func TestConnectionRowsNeedIdentity(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"provider":"gpu1","isActive":true}]`, 0600)
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", true); err == nil || !strings.Contains(err.Error(), "without an id") {
		t.Fatalf("a connection row without id must be refused: %v", err)
	}
}

func TestNodeSetURLReadsVersionWithScopedToken(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "connections.json"), `[{"id":"conn1","provider":"gpu1","isActive":true,"providerSpecificData":{"customHeaders":{"X-Conn":"own"}}}]`, 0600)
	put(t, filepath.Join(f.dir, "system-version-refused"), "", 0600)
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", true); err != nil {
		t.Fatalf("the authenticated health route gives the version to a scoped token: %v", err)
	}
	put(t, filepath.Join(f.dir, "health-version-missing"), "", 0600)
	if _, err := f.m.NodeSetURL(context.Background(), f.t, "gpu1", "http://10.0.0.9:8000/v1", true); err == nil || !strings.Contains(err.Error(), "cannot read the running OmniRoute version") {
		t.Fatalf("with neither route giving a version the update must stop: %v", err)
	}
}

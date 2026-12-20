package aigateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// The test binary doubles as a fake omniroute when invoked through a symlink
// of that name. Its state lives in JSON files next to the symlink.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "omniroute" {
		os.Exit(fakeOmniRoute(filepath.Dir(os.Args[0]), os.Args[1:]))
	}
	os.Exit(m.Run())
}

const routeSecret = "route-secret-SHOULD-NOT-LEAK"

func fakeOmniRoute(dir string, args []string) int {
	logf, _ := os.OpenFile(filepath.Join(dir, "argv.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	logf.WriteString(strings.Join(args, " ") + "\n")
	logf.Close()
	if os.Getenv("OMNIROUTE_API_KEY") != routeSecret {
		return 7 // the credential must arrive through the environment
	}
	for len(args) > 0 && strings.HasPrefix(args[0], "--") {
		if args[0] == "--no-color" {
			args = args[1:]
		} else {
			args = args[2:]
		}
	}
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
	emit := func(v any) { json.NewEncoder(os.Stdout).Encode(v) }
	frozen := func() bool { _, err := os.Stat(filepath.Join(dir, "frozen")); return err == nil }
	nodes := func() []any { return read("nodes.json").([]any) }
	cmd := strings.Join(args[:min(3, len(args))], " ")
	switch {
	case cmd == "nodes list":
		emit(map[string]any{"items": nodes()})
	case strings.HasPrefix(cmd, "nodes get "):
		for _, n := range nodes() {
			if n.(map[string]any)["id"] == args[2] {
				emit(n)
				return 0
			}
		}
		return 1
	case strings.HasPrefix(cmd, "nodes update "):
		list := nodes()
		for _, n := range list {
			row := n.(map[string]any)
			if row["id"] != args[2] || frozen() {
				continue
			}
			for i := 3; i+1 < len(args); i += 2 {
				switch args[i] {
				case "--endpoint":
					row["baseUrl"] = args[i+1]
				case "--enabled":
					row["enabled"] = args[i+1] == "true"
				}
			}
		}
		write("nodes.json", list)
		emit(map[string]any{"ok": true})
	case strings.HasPrefix(cmd, "nodes test "):
		if _, err := os.Stat(filepath.Join(dir, "fail-"+args[2])); err == nil {
			emit(map[string]any{"ok": false, "error": "connection refused"})
			return 1
		}
		emit(map[string]any{"ok": true})
	case cmd == "api combos get-api-combos":
		emit(map[string]any{"combos": read("combos.json")})
	case cmd == "api combos patch-api-combos-id-":
		var id, body string
		for i := 3; i+1 < len(args); i += 2 {
			switch args[i] {
			case "--id":
				id = args[i+1]
			case "--body":
				body = args[i+1]
			}
		}
		data, err := os.ReadFile(strings.TrimPrefix(body, "@"))
		if err != nil {
			return 1
		}
		os.WriteFile(filepath.Join(dir, "patch-body.json"), data, 0600)
		var patch map[string]any
		json.Unmarshal(data, &patch)
		combos := read("combos.json").([]any)
		for _, c := range combos {
			row := c.(map[string]any)
			if row["id"] == id && !frozen() {
				for k, v := range patch {
					row[k] = v
				}
			}
		}
		write("combos.json", combos)
		emit(map[string]any{"ok": true})
	case cmd == "api models get-api-v1-models":
		emit(map[string]any{"object": "list", "data": read("models.json")})
	case cmd == "api settings get-api-settings":
		emit(read("settings.json"))
	case strings.HasPrefix(cmd, "models manual "):
		v := read("manual.json")
		if v == nil {
			v = []any{}
		}
		emit(v)
	case strings.HasPrefix(cmd, "models add "):
		list, _ := read("manual.json").([]any)
		if !frozen() {
			row := map[string]any{"id": args[3], "apiKey": routeSecret}
			if len(args) > 5 && args[4] == "--context-window" {
				row["contextWindow"] = json.Number(args[5])
			}
			list = append(list, row)
		}
		write("manual.json", list)
		emit(map[string]any{"ok": true})
	default:
		return 2
	}
	return 0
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
	t.Setenv("OMNIROUTE_API_KEY", routeSecret)
	put(t, filepath.Join(dir, "nodes.json"), `[
 {"id":"gpu1","name":"GPU 1","prefix":"g1","baseUrl":"http://10.0.0.1:8000/v1","enabled":true,"customHeaders":{"Authorization":"Bearer `+routeSecret+`"},"apiKey":"`+routeSecret+`"},
 {"id":"gpu2","name":"GPU 2","prefix":"g2","baseUrl":"http://10.0.0.2:8000/v1","enabled":false}]`, 0600)
	put(t, filepath.Join(dir, "combos.json"), `[
 {"id":"c1","name":"coding","strategy":"priority","models":[{"model":"g1/qwen","weight":3},{"model":"g2/qwen"}],"config":{"retries":2}},
 {"id":"c2","name":"fast","models":["g1/small"]}]`, 0600)
	put(t, filepath.Join(dir, "models.json"), `[{"id":"g1/qwen"},{"id":"g2/qwen"},{"id":"g1/small"}]`, 0600)
	put(t, filepath.Join(dir, "settings.json"), `{"modalityBridgeVisionEnabled":false,"modalityBridgeAudioEnabled":false}`, 0600)
	m := New(home, platform, true)
	return routeFixture{m, Target{Name: "lab", Entry: config.GatewayConfig{URL: "http://127.0.0.1:20128/v1", Context: "lab", Version: "3.8.53"}}, dir, home}
}

func (f routeFixture) argv(t *testing.T) string { return load(t, filepath.Join(f.dir, "argv.log")) }

func TestRoutesReadsNodesCombosAndModels(t *testing.T) {
	f := newRouteFixture(t, "linux")
	r, err := f.m.Routes(context.Background(), f.t)
	if err != nil {
		t.Fatal(err)
	}
	if r.Schema != RoutesSchema || len(r.Nodes) != 2 || r.Nodes[1].Active || r.Nodes[0].Prefix != "g1" {
		t.Fatalf("unexpected routes: %+v", r)
	}
	if !slices.Equal(r.Combos[0].Targets, []string{"g1/qwen", "g2/qwen"}) || !slices.Equal(r.Models, []string{"g1/qwen", "g1/small", "g2/qwen"}) {
		t.Fatalf("unexpected combos/models: %+v", r)
	}
	out, _ := json.Marshal(r)
	if strings.Contains(string(out), routeSecret) {
		t.Fatal("routes JSON leaked a credential")
	}
	if !strings.Contains(f.argv(t), "--context lab") {
		t.Fatal("route reads must use the configured context")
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
		func() (WriteResult, error) { return f.m.NodeSetEnabled(ctx, f.t, "gpu2", true, false) },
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
	if !strings.Contains(f.argv(t), "nodes test gpu1") {
		t.Fatal("node write must run nodes test")
	}
	if res, err = f.m.NodeSetEnabled(ctx, f.t, "gpu2", true, false); err != nil || res.Snapshot == "" {
		t.Fatalf("enable: %+v %v", res, err)
	}
	if res, err = f.m.ModelAdd(ctx, f.t, "gpu1", "new-model", 4096, false); err != nil || res.Snapshot == "" {
		t.Fatalf("model add: %+v %v", res, err)
	}
	if !strings.Contains(f.argv(t), "models add gpu1 new-model --context-window 4096") {
		t.Fatal("model add argv mismatch")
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
	if strings.Contains(string(data), routeSecret) || strings.Contains(f.argv(t), routeSecret) {
		t.Fatal("credential leaked into output or argv")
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
	clean := f.m.Checks(ctx, f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{{"qwen", "http://127.0.0.1:20128/v1", "g1/qwen"}}})
	if len(clean) != 0 {
		t.Fatalf("clean gateway reported %+v", clean)
	}
	put(t, filepath.Join(f.dir, "settings.json"), `{"visionBridgeEnabled":true,"modalityBridgeVisionMode":"auto","modalityBridgeAudioEnabled":true}`, 0600)
	put(t, filepath.Join(f.dir, "fail-gpu1"), "", 0600)
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c1","name":"coding","models":["g1/qwen"]},{"id":"c3","name":"slow","models":["g2/qwen","g1/qwen"]}]`, 0600)
	put(t, filepath.Join(f.home, stateFile), `{"gateway":"lab","runs_here":true,"listen":"0.0.0.0","port":"20128"}`, 0600)
	got := f.m.Checks(ctx, f.t, DoctorInput{Gateways: gateways, Agents: []AgentRoute{
		{"qwen", "http://127.0.0.1:20128/v1", "gone-model"},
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

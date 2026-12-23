package aigateway

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// A very long unknown key in comboDefaults is cut once and shown cut,
// however many combos repeat the reason.
func TestComboFirstLongComboDefaultsKeyBounded(t *testing.T) {
	f := newRouteFixture(t, "linux")
	var combos strings.Builder
	combos.WriteString("[")
	for i := 0; i < 20; i++ {
		if i > 0 {
			combos.WriteString(",")
		}
		combos.WriteString(`{"id":"c` + string(rune('a'+i)) + `","name":"x` + string(rune('a'+i)) + `","models":["g1/qwen"]}`)
	}
	combos.WriteString("]")
	put(t, filepath.Join(f.dir, "combos.json"), combos.String(), 0600)
	put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
	routes, _ := f.m.Routes(context.Background(), f.t)
	conns, _ := f.m.connections(context.Background(), f.t)
	longKey := strings.Repeat("futureKnob", 200)
	var details []string
	f.m.judgeCombos(context.Background(), f.t, routes, conns, nil, map[string]any{
		"comboDefaults": map[string]any{longKey: 0},
	}, nil, func(check, subject, detail string, fails bool) {
		details = append(details, detail)
	})
	total, named := 0, 0
	for _, d := range details {
		total += len(d)
		if strings.Contains(d, "comboDefaults") {
			named++
		}
		if strings.Contains(d, longKey) {
			t.Fatalf("the long key is shown in full: %s", d)
		}
	}
	if named == 0 {
		t.Fatalf("no finding names comboDefaults: %v", details)
	}
	if total > 10000 {
		t.Fatalf("the repeated reason is unbounded: %d bytes over %d findings", total, len(details))
	}
}

// The fallback reason names the running release and the map release; an
// identity match keeps the plain wording.
func TestComboFirstHiddenFallbackNamesReleases(t *testing.T) {
	run := func(running string) Finding {
		f := newRouteFixture(t, "linux")
		if running != "" {
			put(t, filepath.Join(f.dir, "running-version"), running, 0600)
		}
		put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["deepseek/v3"]}]`, 0600)
		put(t, filepath.Join(f.dir, "connections.json"), deepseekFails, 0600)
		put(t, filepath.Join(f.dir, "models.json"), dsListed, 0600)
		put(t, filepath.Join(f.dir, "hidden.json"), `{"openai":["m"]}`, 0600)
		x, _ := comboFinding(f.m.Checks(context.Background(), f.t, DoctorInput{}), "x")
		return x
	}
	x := run("3.9.0")
	if x.Fails || !strings.Contains(x.Detail, "3.9.0") || !strings.Contains(x.Detail, "3.8.55") || strings.Contains(x.Detail, "could be") {
		t.Fatalf("the fallback names both releases and drops the could-be wording: %+v", x)
	}
	x = run("unknown")
	if x.Fails || !strings.Contains(x.Detail, "unknown") || !strings.Contains(x.Detail, "3.8.55") {
		t.Fatalf("an unreadable running release is named as unknown: %+v", x)
	}
	if x := run(""); !x.Fails {
		t.Fatalf("on the map release an unrelated hidden entry does not hide the step: %+v", x)
	}
}

// A non-ASCII key longer than the cut must stay valid UTF-8 after the cut.
func TestComboFirstNonASCIIKeyStaysValidUTF8(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"x","models":["g1/qwen"]}]`, 0600)
	put(t, filepath.Join(f.dir, "connections.json"), okConns, 0600)
	routes, _ := f.m.Routes(context.Background(), f.t)
	conns, _ := f.m.connections(context.Background(), f.t)
	longKey := strings.Repeat("가나다", 20)
	var details []string
	f.m.judgeCombos(context.Background(), f.t, routes, conns, nil, map[string]any{
		"comboDefaults": map[string]any{longKey: 0},
	}, nil, func(check, subject, detail string, fails bool) {
		details = append(details, detail)
	})
	var reasons []string
	for _, d := range details {
		if strings.Contains(d, "comboDefaults") {
			reasons = append(reasons, d)
		}
	}
	if len(reasons) == 0 {
		t.Fatal("expected a finding naming the cut key")
	}
	for _, d := range reasons {
		if !strings.Contains(d, "...") || strings.Contains(d, longKey) {
			t.Fatalf("the non-ASCII key must be shown cut: %s", d)
		}
		if !utf8.ValidString(d) {
			t.Fatalf("the cut left invalid UTF-8: %q", d)
		}
	}
}

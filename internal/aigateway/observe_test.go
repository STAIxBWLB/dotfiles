package aigateway

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestObserveListed(t *testing.T) {
	f := newRouteFixture(t, "linux")
	put(t, filepath.Join(f.dir, "combos.json"), `[{"id":"c","name":"coding","models":[{"kind":"model","id":"a","model":"g1/qwen"},{"kind":"model","id":"b","model":"g2/qwen"}],"hiddenMembers":[{"endpoint":"chat","stepId":"a"}]}]`, 0600)
	got, err := f.m.Observe(t.Context(), f.t)
	c := got.Combos["coding"]
	if err != nil || !got.Listed["coding"] || !got.Listed["g1/qwen"] || c.First != "g2/qwen" || c.Ambiguous || strings.Join(c.Targets, ",") != "g1/qwen,g2/qwen" {
		t.Fatalf("%+v %v", got, err)
	}
	put(t, filepath.Join(f.dir, "hidden-absent"), "", 0600)
	if _, err := f.m.Observe(t.Context(), f.t); err == nil {
		t.Fatal("unknown visibility passed")
	}
	t.Setenv(f.t.Entry.TokenEnv, "")
	if _, err := f.m.Observe(t.Context(), f.t); !errors.Is(err, ErrNoToken) {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(f.requests(t)), "\n") {
		if !strings.HasPrefix(line, "GET ") {
			t.Fatalf("unexpected request: %s", line)
		}
	}
}

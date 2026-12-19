package module

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Bun reads $XDG_CONFIG_HOME/.bunfig.toml as soon as XDG_CONFIG_HOME is set,
// even when the directory does not exist, and never falls back to
// ~/.bunfig.toml then. dot has to write the file Bun actually reads.
func TestBunfigXDGLocation(t *testing.T) {
	rc, _ := bunfigRunContext(t)
	xdg := filepath.Join(rc.HomeDir, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dest := filepath.Join(xdg, ".bunfig.toml")

	res, err := (&NodeModule{}).Check(t.Context(), rc)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if want := "write " + dest; !hasChange(res.Changes, want) {
		t.Fatalf("missing %q in Check changes %+v", want, res.Changes)
	}

	if _, err := (&NodeModule{}).Apply(t.Context(), rc); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the written bunfig: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}
	if _, err := os.Lstat(filepath.Join(rc.HomeDir, ".bunfig.toml")); !os.IsNotExist(err) {
		t.Errorf("dot also wrote the bunfig Bun ignores: %v", err)
	}
}

func TestBunfigXDGOutsideTheHomeKeepsTheHomeFile(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	outside := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", outside)

	res, err := (&NodeModule{}).Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !slices.ContainsFunc(res.Messages, func(m string) bool {
		return strings.Contains(m, "outside the selected home")
	}) {
		t.Errorf("Apply does not warn that Bun reads %s instead: %q", outside, res.Messages)
	}
	if _, err := os.Lstat(dest); err != nil {
		t.Errorf("dot did not manage %s: %v", dest, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, ".bunfig.toml")); !os.IsNotExist(err) {
		t.Errorf("dot wrote outside the selected home: %v", err)
	}
}

// XDG_CONFIG_HOME naming the selected home itself makes Bun read exactly the
// ~/.bunfig.toml dot writes there, so the outside-the-home warning and its
// advice to move XDG_CONFIG_HOME would both be wrong.
func TestBunfigXDGSameAsTheHomeIsNotOutside(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	t.Setenv("XDG_CONFIG_HOME", rc.HomeDir)

	res, err := (&NodeModule{}).Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.ContainsFunc(res.Messages, func(m string) bool {
		return strings.Contains(m, "outside the selected home")
	}) {
		t.Errorf("Apply reports XDG_CONFIG_HOME=%s outside the selected home it names: %q", rc.HomeDir, res.Messages)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the written bunfig: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}
}

func hasChange(changes []Change, description string) bool {
	return slices.ContainsFunc(changes, func(c Change) bool { return c.Description == description })
}

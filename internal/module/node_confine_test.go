package module

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNodeConfinesDirectories(t *testing.T) {
	for _, parent := range []string{".config/pnpm", ".cache", ".local/share", ".local/share/pnpm/store"} {
		t.Run(parent, func(t *testing.T) {
			rc, _ := bunfigRunContext(t)
			outside := t.TempDir()
			link := filepath.Join(rc.HomeDir, parent)
			if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			m := &NodeModule{}
			_, check := m.Check(t.Context(), rc)
			_, apply := m.Apply(t.Context(), rc)
			for _, err := range []error{check, apply} {
				if err == nil || !strings.Contains(err.Error(), link) || !strings.Contains(err.Error(), "home") {
					t.Errorf("want refusal naming %s and the home, got %v", link, err)
				}
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("outside directory changed: %v, %v", entries, err)
			}
		})
	}
}

func TestNodeConfinesFiles(t *testing.T) {
	for _, rel := range []string{".config/pnpm/npmrc", ".bunfig.toml"} {
		for _, kind := range []string{"hard link", "symlink", "parent link"} {
			if kind == "parent link" && rel == ".bunfig.toml" {
				continue
			}
			t.Run(rel+"/"+kind, func(t *testing.T) {
				rc, _ := bunfigRunContext(t)
				other := t.TempDir()
				dest, original := filepath.Join(rc.HomeDir, rel), filepath.Join(other, filepath.Base(rel))
				const body = "private original\n"
				if err := os.WriteFile(original, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				src, link := original, dest
				if kind == "parent link" {
					src, link = other, filepath.Dir(dest)
				}
				if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
					t.Fatal(err)
				}
				makeLink := os.Symlink
				if kind == "hard link" {
					makeLink = os.Link
				}
				if err := makeLink(src, link); err != nil {
					t.Fatal(err)
				}
				m := &NodeModule{}
				_, check := m.Check(t.Context(), rc)
				_, apply := m.Apply(t.Context(), rc)
				for _, err := range []error{check, apply} {
					if err == nil || !strings.Contains(err.Error(), link) || !strings.Contains(err.Error(), "link") {
						t.Errorf("want actionable link refusal for %s, got %v", link, err)
					}
				}
				for _, name := range []string{dest, original} {
					if got, err := os.ReadFile(name); err != nil || string(got) != body {
						t.Errorf("changed %s: %v", name, err)
					}
				}
				if _, err := os.Stat(filepath.Join(rc.HomeDir, ".local/share/dotfiles/backup")); !os.IsNotExist(err) {
					t.Errorf("unexpected backup of linked file: %v", err)
				}
			})
		}
	}
}

// Replace the destination after its original bytes have been checked, just
// as the runner announces the write. The replacement must not be followed.
func TestNodeConfinesReplacementAfterCheck(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	outside := filepath.Join(t.TempDir(), "outside")
	// The target carries dot's header, so the module owns it and replaces it;
	// a bunfig without the header is left alone and never reached here.
	const checked = bunfigBody + "# checked\n"
	for name, body := range map[string]string{dest: checked, outside: "other home"} {
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := &NodeModule{}
	if _, err := m.Check(t.Context(), rc); err != nil {
		t.Fatal(err)
	}
	swapped := false
	rc.Runner.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if !swapped && a.Key == "path" && a.Value.String() == dest {
				swapped = true
				if err := os.Rename(dest, dest+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, dest); err != nil {
					t.Fatal(err)
				}
			}
			return a
		},
	}))
	_, err := m.Apply(t.Context(), rc)
	if !swapped || err == nil || !strings.Contains(err.Error(), dest) {
		t.Errorf("expected a refusal after the swap (%t), got %v", swapped, err)
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "other home" {
		t.Errorf("wrote through the replacement link: %v", err)
	}
	copies, err := filepath.Glob(filepath.Join(rc.HomeDir, ".local/share/dotfiles/backup/.bunfig.toml.*"))
	if err != nil || len(copies) != 1 {
		t.Fatalf("expected one backup of the checked file, got %v, %v", copies, err)
	}
	if got, err := os.ReadFile(copies[0]); err != nil || string(got) != checked {
		t.Fatalf("backed up unchecked bytes: %v", err)
	}
}

func TestNodeConfinesSafeParents(t *testing.T) {
	rc, bunfig := bunfigRunContext(t)
	for _, dir := range []string{"config", "cache"} {
		if err := os.Mkdir(filepath.Join(rc.HomeDir, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(rc.HomeDir, "config"), filepath.Join(rc.HomeDir, ".config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cache", filepath.Join(rc.HomeDir, ".cache")); err != nil {
		t.Fatal(err)
	}
	m := &NodeModule{}
	rc.DryRun, rc.Runner.DryRun = true, true
	if _, err := m.Check(t.Context(), rc); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Apply(t.Context(), rc); err != nil {
		t.Fatal(err)
	}
	for _, name := range append(pnpmDirs(rc), bunfig) {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("dry run touched %s: %v", name, err)
		}
	}
	rc.DryRun, rc.Runner.DryRun = false, false
	if _, err := m.Apply(t.Context(), rc); err != nil {
		t.Fatal(err)
	}
	for _, name := range append(pnpmDirs(rc), pnpmNpmrcPath(rc), bunfig) {
		if _, err := os.Stat(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(bunfig, 0400); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Apply(t.Context(), rc); err != nil {
		t.Fatalf("unchanged file required write access: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rc.HomeDir, ".local/share/dotfiles/backup")); !os.IsNotExist(err) {
		t.Errorf("backed up unchanged files: %v", err)
	}
}

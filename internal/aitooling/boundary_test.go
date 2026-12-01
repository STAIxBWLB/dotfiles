package aitooling

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestFamilyInstallAndSelectedSkillsPreserveSkillTrees(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		existing, explicitHome bool
	}{
		{"absent/explicit-home", false, true},
		{"absent/profile-overrides", false, false},
		{"populated/explicit-home", true, true},
		{"populated/profile-overrides", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			home := e.opts.HomeDir
			hub := t.TempDir()
			alternateCodex := t.TempDir()
			t.Setenv("AGENTHUB_HOME", hub)
			t.Setenv("CODEX_HOME", alternateCodex)
			e.opts.ExplicitHome = tc.explicitHome

			roots := []string{
				filepath.Join(home, ".agenthub", "skills"),
				filepath.Join(hub, "skills"),
				filepath.Join(home, ".claude", "skills"),
				filepath.Join(home, ".codex", "skills"),
				filepath.Join(home, ".pi", "agent", "skills"),
				filepath.Join(home, ".qwen", "skills"),
				filepath.Join(home, ".config", "opencode", "skills"),
				filepath.Join(home, ".gemini", "skills"),
				filepath.Join(home, ".gemini", "antigravity", "skills"),
				filepath.Join(home, ".agents", "skills"),
				filepath.Join(home, ".kimi-code", "skills"),
				filepath.Join(home, ".grok", "skills"),
				filepath.Join(home, ".jcode", "skills"),
				filepath.Join(home, ".maru", "skills"),
				filepath.Join(alternateCodex, "skills"),
			}
			if tc.existing {
				for _, root := range roots {
					dir := filepath.Join(root, "foreign-skill")
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("foreign skill"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("foreign-skill", filepath.Join(root, "foreign-link")); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := snapshotSkillsBoundary(t, roots)
			assertUnchanged := func(stage string) {
				t.Helper()
				after := snapshotSkillsBoundary(t, roots)
				if !maps.Equal(before, after) {
					t.Errorf("%s changed a skill tree", stage)
					for path, entry := range after {
						if old, ok := before[path]; !ok || old != entry {
							t.Errorf("created or modified %s", path)
						}
					}
					for path := range before {
						if _, ok := after[path]; !ok {
							t.Errorf("removed %s", path)
						}
					}
				}
			}

			ctx := context.Background()
			calls := 0
			fakeFamilyNPM(t, e, &calls)
			install, err := e.FamilyInstall(ctx, "askill", "", false)
			if err != nil || install.Status != "activated" || calls != 1 {
				t.Fatalf("family install = %+v, %v, npm calls = %d", install, err, calls)
			}
			assertUnchanged("family install")

			// The fixture reports successful federation without making any skill
			// writes. Any change seen by the snapshot comes from dot itself.
			bin := e.askillBinary()
			script := `#!/bin/sh
case "$1" in
  capabilities)
    printf '%s\n' '{"schemaVersion":2,"targets":["claude","codex"],"selectedSync":true,"list":true}'
    ;;
  setup)
    [ "$3" = --skills ] && [ "$4" = demo ] && [ "$5" = --json ] || exit 2
    mode=preview
    if [ "$6" = --apply ]; then mode=apply; fi
    printf '{"mode":"%s","rows":[{"host":"%s","name":"demo","change":"add"}]}\n' "$mode" "$2"
    ;;
  *) exit 2 ;;
esac
`
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			fakeBinary(t, e, "bun")
			e.exec = execute
			selection := config.AIToolingConfig{Agents: []string{"claude", "codex"}, Skills: []string{"demo"}}
			if r := e.skills(ctx, selection, Inspect); r.Status != "missing" {
				t.Fatalf("skill inspection = %+v", r)
			}
			assertUnchanged("skill inspection")
			if r := e.skills(ctx, selection, Ensure); r.Status != "applied" {
				t.Fatalf("skill apply = %+v", r)
			}
			assertUnchanged("skill apply")
		})
	}
}

type skillBoundaryEntry struct {
	mode    fs.FileMode
	modTime time.Time
	content string
}

func snapshotSkillsBoundary(t *testing.T, roots []string) map[string]skillBoundaryEntry {
	t.Helper()
	entries := make(map[string]skillBoundaryEntry)
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if path == root && errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			entry := skillBoundaryEntry{mode: info.Mode(), modTime: info.ModTime()}
			switch {
			case info.Mode().IsRegular():
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				entry.content = string(data)
			case info.Mode()&fs.ModeSymlink != 0:
				entry.content, err = os.Readlink(path)
				if err != nil {
					return err
				}
			}
			entries[path] = entry
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return entries
}

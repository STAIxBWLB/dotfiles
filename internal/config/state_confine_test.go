package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfineExplicitState(t *testing.T) {
	for _, rel := range []string{".config", ".config/dotfiles", ".config/dotfiles/config.yaml"} {
		t.Run(rel, func(t *testing.T) {
			home, other := t.TempDir(), t.TempDir()
			file := StatePathForHome(other)
			const contents = "profile: server\n"
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(home, rel)
			if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(other, rel), link); err != nil {
				t.Fatal(err)
			}
			state, readErr := LoadStateForHome(home)
			if state != nil {
				t.Error("loaded state through an escaping link")
			}
			writeErr := SaveStateForHome(home, &UserState{Profile: "minimal"})
			for _, err := range []error{readErr, writeErr} {
				if err == nil || !strings.Contains(err.Error(), StatePathForHome(home)) || !strings.Contains(err.Error(), "home") {
					t.Errorf("expected a refusal naming the state path and the home, got %v", err)
				}
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != contents {
				t.Errorf("other state changed: %v", err)
			}
			if _, err := os.Readlink(link); err != nil {
				t.Errorf("link was replaced: %v", err)
			}
		})
	}
}

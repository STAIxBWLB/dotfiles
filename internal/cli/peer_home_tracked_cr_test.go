package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #538: the tracked list ends records at LF only, so `tracked set` refuses a
// bare CR before it replaces the list; it never stores report and notes.
func TestPeerHomeTrackedSetRefusesCarriageReturn(t *testing.T) {
	_, root := goldenSyncFixture(t)
	list := filepath.Join(root, ".dotfiles", "peer", "home-paths-tracked.txt")
	run := func(stdin string) error {
		cmd := NewRootCmd("dev", "test")
		var out, errb bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errb)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetArgs([]string{"peer", "home-paths", "tracked", "set", "--json"})
		return cmd.Execute()
	}
	if err := run(".claude/a\r\n"); err != nil {
		t.Fatalf("CRLF list refused: %v", err)
	}
	if body, err := os.ReadFile(list); err != nil || string(body) != ".claude/a\n" {
		t.Fatalf("list = %q, %v", body, err)
	}
	if err := run("report\rnotes\n"); err == nil || !strings.Contains(err.Error(), "carriage return") {
		t.Fatalf("report<CR>notes accepted: %v", err)
	}
	if body, err := os.ReadFile(list); err != nil || string(body) != ".claude/a\n" {
		t.Fatalf("refused set replaced the list: %q, %v", body, err)
	}
}

func TestPeerHomeSetRefusesExcludedAliases(t *testing.T) {
	home, root := goldenSyncFixture(t)
	canonical := filepath.Join(home, ".claude", "skills", "synced")
	if err := os.MkdirAll(canonical, 0o755); err != nil {
		t.Fatal(err)
	}
	excluded, err := os.Stat(canonical)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		alias, leaf string
		canonical   string
		cause       string
	}{
		{".claude/skills/ſynced", "/missing.md", canonical, "excluded account-managed skills"},
		{".claude/sKills/synced", "/missing.md", canonical, "excluded account-managed skills"},
		{".CLAUDE/Skills/SyNcEd", "/missing.md", canonical, "excluded account-managed skills"},
		{".claude/ſkills", "", filepath.Dir(canonical), "replace that entry with \".claude/skills\""},
		{".claude/sKills", "", filepath.Dir(canonical), "replace that entry with \".claude/skills\""},
	} {
		t.Run(tc.alias, func(t *testing.T) {
			target := excluded
			if tc.canonical != canonical {
				target, err = os.Stat(tc.canonical)
				if err != nil {
					t.Fatal(err)
				}
			}
			if info, err := os.Stat(filepath.Join(home, tc.alias)); err != nil || !os.SameFile(target, info) {
				t.Skip("fixture volume does not resolve this spelling as an alias")
			}
			for _, tracked := range []bool{false, true} {
				args := []string{"peer", "home-paths"}
				listName := "home-paths.txt"
				if tracked {
					args = append(args, "tracked")
					listName = "home-paths-tracked.txt"
				}
				list := filepath.Join(root, ".dotfiles", "peer", listName)
				writeCLITestFile(t, list, ".claude/keep\n")
				cmd := NewRootCmd("dev", "test")
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				cmd.SetIn(strings.NewReader(tc.alias + tc.leaf + "\n"))
				cmd.SetArgs(append(args, "set", "--json"))
				if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.cause) {
					t.Fatalf("%s accepted %s: %v", listName, tc.alias, err)
				}
				if got, err := os.ReadFile(list); err != nil || string(got) != ".claude/keep\n" {
					t.Fatalf("%s changed: %q, %v", listName, got, err)
				}
			}
		})
	}
}

func TestPeerHomeSetRefusesAsuiteSecretsStore(t *testing.T) {
	_, root := goldenSyncFixture(t)
	for _, tracked := range []bool{false, true} {
		listName := "home-paths.txt"
		args := []string{"peer", "home-paths"}
		if tracked {
			listName = "home-paths-tracked.txt"
			args = append(args, "tracked")
		}
		list := filepath.Join(root, ".dotfiles", "peer", listName)
		if err := os.WriteFile(list, []byte(".ssh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, entry := range []string{".agenthub/suite/secrets", ".agenthub/suite/secrets/token.age"} {
			cmd := NewRootCmd("dev", "test")
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetIn(strings.NewReader(entry + "\n"))
			cmd.SetArgs(append(append([]string{}, args...), "set", "--json"))
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "asuite secrets store") ||
				!strings.Contains(err.Error(), "must never be synced") {
				t.Fatalf("%s accepted %q without naming the reason: %v", listName, entry, err)
			}
			if got, err := os.ReadFile(list); err != nil || string(got) != ".ssh\n" {
				t.Fatalf("%s changed after refusing %q: %q, %v", listName, entry, got, err)
			}
		}
	}
}

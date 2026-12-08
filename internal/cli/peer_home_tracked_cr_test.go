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

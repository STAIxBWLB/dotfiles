package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/syncer"
)

// The hint opens the layers of the store and home the status was read from (#829).
func TestSyncStatus_SecretsHintNamesStoreAndHome(t *testing.T) {
	t.Setenv("DOTFILES_HOME", "")
	f := newSyncCLIFixture(t)
	for _, profile := range []string{syncer.DefaultProfile, syncer.PeerProfile} {
		allow := syncer.ResolveLocalPathsForProfile(f.local, profile).AllowFile
		writeCLITestFile(t, allow, "/notes/.env\n")
	}
	const text = "allowed: 1 pattern(s) in allow.txt — these sync to the target unless always excluded "
	hint := func(args ...string) string {
		t.Helper()
		out, errOut, err := runDotForTest(append([]string{"sync", "status"}, args...)...)
		if err != nil {
			t.Fatalf("sync status %q: %v\n%s", args, err, errOut)
		}
		for _, line := range strings.Split(out+errOut, "\n") {
			if _, rest, ok := strings.Cut(line, text); ok {
				return strings.TrimSpace(rest)
			}
		}
		t.Fatalf("sync status %q has no secrets hint:\n%s", args, out)
		return ""
	}

	quoted := "'" + f.home + "'"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "(dot sync filters show)"},
		{[]string{"--store=" + syncer.DefaultProfile}, "(dot sync filters show)"},
		{[]string{"--store=peer"}, "(dot sync filters show --store=peer)"},
		{[]string{"--home", f.home}, "(dot --home " + quoted + " sync filters show)"},
		{[]string{"--home", f.home, "--store=peer"}, "(dot --home " + quoted + " sync filters show --store=peer)"},
	} {
		if got := hint(tc.args...); got != tc.want {
			t.Errorf("%q: hint = %q, want %q", tc.args, got, tc.want)
		}
	}

	// A home that would paste as another path is not spelled out.
	odd := filepath.Join(t.TempDir(), "a\x1bb")
	if err := os.Symlink(f.home, odd); err != nil {
		t.Skip(err)
	}
	if got := hint("--home", odd); strings.ContainsRune(got, '\x1b') || strings.Contains(got, "dot --home") {
		t.Errorf("hint for a home with a control character = %q", got)
	}
}

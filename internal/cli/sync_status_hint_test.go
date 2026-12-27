package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/syncer"
)

// The hint opens the filter chain the status was read from, and a command with
// options is never wrapped: a cut --store=peer opens another store (#829).
func TestSyncStatus_SecretsHintNamesStoreAndHome(t *testing.T) {
	f := newSyncCLIFixture(t)
	for _, profile := range []string{syncer.DefaultProfile, syncer.PeerProfile} {
		allow := syncer.ResolveLocalPathsForProfile(f.local, profile).AllowFile
		writeCLITestFile(t, allow, "/notes/.env\n")
	}
	status := func(envHome string, args ...string) string {
		t.Helper()
		t.Setenv("DOTFILES_HOME", envHome)
		out, errOut, err := runDotForTest(append([]string{"--color=never", "--ascii", "sync", "status"}, args...)...)
		if err != nil {
			t.Fatalf("sync status %q: %v\n%s", args, err, errOut)
		}
		return out
	}

	// A direct allow match wins over ignore.txt and exclude.txt, so the row
	// names what can still stop the file (#837).
	row := strings.Join(strings.Fields(status("")), " ")
	if !strings.Contains(row, "an earlier exclusion or an excluded parent directory can still prevent the transfer") || strings.Contains(row, "other exclusions still apply") {
		t.Errorf("Secrets row:\n%s", row)
	}

	home := "--home " + shellQuote(f.home) + " "
	for _, columns := range []string{"", "80"} {
		t.Setenv("COLUMNS", columns)
		for _, tc := range []struct {
			env  string
			args []string
			want string // empty: the short hint inside the sentence
		}{
			{"", nil, ""},
			{"", []string{"--store=" + syncer.DefaultProfile}, ""},
			{"", []string{"--store=peer"}, "dot sync filters show --store=peer"},
			{"", []string{"--home", f.home}, "dot " + home + "sync filters show"},
			{"", []string{"--home", f.home, "--store=peer"}, "dot " + home + "sync filters show --store=peer"},
			{f.home, []string{"--store=peer"}, "dot " + home + "sync filters show --store=peer"},
			{"", []string{"--filter-mode=exclude"}, "dot sync filters show --filter-mode=exclude"},
		} {
			out := status(tc.env, tc.args...)
			var commands []string
			for _, line := range strings.Split(out, "\n") {
				// The whole line is what a user copies.
				if line = strings.TrimSpace(line); strings.HasPrefix(line, "dot ") {
					commands = append(commands, line)
				}
			}
			if tc.want == "" {
				if len(commands) != 0 || !strings.Contains(strings.Join(strings.Fields(out), " "), "(dot sync filters show)") {
					t.Errorf("COLUMNS=%q %q: want only the short hint in:\n%s", columns, tc.args, out)
				}
				continue
			}
			if len(commands) != 1 || commands[0] != tc.want {
				t.Errorf("COLUMNS=%q DOTFILES_HOME=%q %q: commands = %q, want %q", columns, tc.env, tc.args, commands, tc.want)
			}
		}
	}

	// A home that would paste as another path is not spelled out.
	odd := filepath.Join(t.TempDir(), "a\x1bb")
	if err := os.Symlink(f.home, odd); err != nil {
		t.Skip(err)
	}
	if out := status("", "--home", odd); strings.Contains(out, "dot --home") || strings.Contains(out, "command below") || !strings.Contains(strings.Join(strings.Fields(out), " "), "(dot sync filters show with the same options)") {
		t.Errorf("status for a home with a control character:\n%s", out)
	}
}

// A preview leaves a lost filter file lost; only a run that may write lays out
// the default one. The refusal of the previews says so.
func TestPeerStore_OnlyAWritingRunRestoresFilterFiles(t *testing.T) {
	t.Setenv("DOTFILES_HOME", "")
	f := newSyncCLIFixture(t)
	paths := syncer.ResolveLocalPathsForProfile(f.local, syncer.PeerProfile)
	if _, err := syncer.Bootstrap(syncer.BootstrapOptions{Profile: syncer.PeerProfile, Home: f.home}); err != nil {
		t.Fatal(err)
	}
	writeCLITestFile(t, paths.IgnoreFile, "/private/\n")
	if err := os.Remove(paths.IgnoreFile); err != nil {
		t.Fatal(err)
	}
	if out, errOut, err := runDotForTest("sync", "filters", "show", "--store=peer"); err != nil {
		t.Fatalf("filters show: %v\n%s%s", err, out, errOut)
	}
	if _, err := os.Lstat(paths.IgnoreFile); !os.IsNotExist(err) {
		t.Fatalf("a read-only command wrote ignore.txt (stat err: %v)", err)
	}
	if _, err := syncer.Bootstrap(syncer.BootstrapOptions{Profile: syncer.PeerProfile, Home: f.home}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(paths.IgnoreFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "/private/") || !strings.HasPrefix(string(body), "#") {
		t.Errorf("the default ignore.txt = %q", body)
	}
}

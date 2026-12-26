package module

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// TestPackagesApply_InstallHomebrew runs Apply on a host without Homebrew, with
// a fake curl. PATH is one temporary directory and must stay that way: with
// /bin or /usr/bin in it, the real curl would stand behind the fake and could
// install Homebrew on the host.
func TestPackagesApply_InstallHomebrew(t *testing.T) {
	// Apply puts every prefix directory that exists in front of PATH, with or
	// without a brew in it, so the fakes would no longer come first.
	for _, dir := range []string{"/opt/homebrew/bin", "/home/linuxbrew/.linuxbrew/bin", "/home/linuxbrew/.linuxbrew/sbin"} {
		if _, err := os.Stat(dir); err == nil {
			t.Skipf("the Homebrew prefix directory %s exists, and Apply would put it in front of the fakes; a host without one runs these rows", dir)
		}
	}
	const ran = "printf ran > \"$FAKE_RAN\"\n"
	for _, tc := range []struct {
		name     string
		body     string // the script that curl prints
		curlErr  string
		curlExit string
		ran      bool
		want     []string // parts of the error; none means success
		not      string
	}{
		{
			name: "failed download", body: ran, curlErr: "curl: (7) Failed to connect", curlExit: "7",
			want: []string{"could not download the Homebrew install script", "curl: (7) Failed to connect"}, not: "not found in PATH",
		},
		{
			name: "no brew appears", body: ran, curlExit: "0", ran: true,
			want: []string{"homebrew installed but not found in PATH"}, not: "download",
		},
		{name: "brew appears", body: ran + "/bin/mv \"$FAKE_BREW\" \"$PATH/brew\"\n", curlExit: "0", ran: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, tmp, records := t.TempDir(), t.TempDir(), t.TempDir()
			called, marker, brewCalls := filepath.Join(records, "curl"), filepath.Join(records, "script"), filepath.Join(records, "brew-calls")
			brew := filepath.Join(records, "brew")
			for file, content := range map[string]string{
				filepath.Join(bin, "curl"): "#!/bin/sh\nprintf called > \"$FAKE_CALLED\"\nprintf '%s' \"$FAKE_BODY\"\nprintf '%s' \"$FAKE_ERR\" >&2\nexit \"$FAKE_EXIT\"\n",
				// Everything the config asks for is installed already.
				brew: "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FAKE_BREW_CALLS\"\ncase \"$1\" in list) echo git ;; *) exit 1 ;; esac\n",
			} {
				if err := os.WriteFile(file, []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("/bin/sh", filepath.Join(bin, "sh")); err != nil {
				t.Fatal(err)
			}
			for name, value := range map[string]string{
				"PATH": bin, "TMPDIR": tmp, "FAKE_CALLED": called, "FAKE_RAN": marker, "FAKE_BREW": brew, "FAKE_BREW_CALLS": brewCalls,
				"FAKE_BODY": tc.body, "FAKE_ERR": tc.curlErr, "FAKE_EXIT": tc.curlExit,
			} {
				t.Setenv(name, value)
			}
			runner := exec.NewRunner(false, slog.New(slog.NewTextHandler(io.Discard, nil)))
			rc := &RunContext{Config: &config.Config{Packages: []string{"git"}}, Runner: runner, Brew: exec.NewBrew(runner), Out: io.Discard}

			result, err := (&PackagesModule{}).Apply(context.Background(), rc)

			if _, statErr := os.Stat(called); statErr != nil {
				t.Errorf("curl was not called: %v", statErr)
			}
			if _, statErr := os.Stat(marker); (statErr == nil) != tc.ran {
				t.Errorf("script ran: %v, want %v", statErr == nil, tc.ran)
			}
			if len(tc.want) > 0 {
				if err == nil || result != nil {
					t.Fatalf("Apply = %+v, %v; want an error alone", result, err)
				}
				for _, part := range tc.want {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("error %q does not contain %q", err, part)
					}
				}
				if strings.Contains(err.Error(), tc.not) || strings.Count(err.Error(), "install homebrew:") > 1 {
					t.Errorf("error = %q", err)
				}
				return
			}
			if err != nil || !result.Changed || !slices.Equal(result.Messages, []string{"installed Homebrew"}) {
				t.Fatalf("Apply = %+v, %v", result, err)
			}
			calls, err := os.ReadFile(brewCalls)
			if err != nil || strings.TrimSpace(string(calls)) != "list --formula -1" {
				t.Errorf("brew calls = %q, %v; want only the list", calls, err)
			}
		})
	}
}

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeLaunchctl answers bootout with 0 and print with the given statuses in
// turn, repeating the last one.
func fakeLaunchctl(t *testing.T, printErr error, printCodes ...int) *[]string {
	t.Helper()
	var calls []string
	oldRun, oldLaunchd, oldPoll := noindexLaunchctl, noindexLaunchd, noindexPollInterval
	t.Cleanup(func() { noindexLaunchctl, noindexLaunchd, noindexPollInterval = oldRun, oldLaunchd, oldPoll })
	noindexLaunchd, noindexPollInterval = true, time.Millisecond
	noindexLaunchctl = func(_ context.Context, args ...string) (int, error) {
		calls = append(calls, args[0])
		if args[0] != "print" {
			return 0, nil
		}
		if printErr != nil {
			return 0, printErr
		}
		code := printCodes[0]
		if len(printCodes) > 1 {
			printCodes = printCodes[1:]
		}
		return code, nil
	}
	return &calls
}

// leftoverPlist installs a plist in a temp HOME, without --home, so uninstall
// takes the launchctl path.
func leftoverPlist(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	plist := noindexPlistPath(home)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return plist
}

func TestNoindexUninstallRemovesPlistOnceLaunchdDropsTheJob(t *testing.T) {
	plist := leftoverPlist(t)
	calls := fakeLaunchctl(t, nil, 0, 0, launchctlNoSuchService)
	out, _, err := runDotForTest("--color=never", "noindex", "uninstall")
	if err != nil || !strings.Contains(out, "noindex LaunchAgent removed") {
		t.Fatalf("uninstall: out=%q err=%v", out, err)
	}
	if _, err := os.Stat(plist); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plist still present: %v", err)
	}
	if got := strings.Join(*calls, " "); got != "bootout print print print" {
		t.Fatalf("launchctl calls = %q, want bootout then print until the job is gone", got)
	}
}

// A job that stays loaded, a print that fails for another reason, and a probe
// that cannot run all leave the plist in place and say how to finish.
func TestNoindexUninstallKeepsPlistWhenRemovalIsUnconfirmed(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code int
		want string
	}{
		"still loaded":     {code: 0, want: "still loaded"},
		"unexpected print": {code: 5, want: "exited 5"},
		"probe failed":     {err: errors.New(`exec: "launchctl": executable file not found in $PATH`), want: "could not check"},
	} {
		t.Run(name, func(t *testing.T) {
			plist := leftoverPlist(t)
			fakeLaunchctl(t, tc.err, tc.code)
			out, _, err := runDotForTest("--color=never", "noindex", "uninstall")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "plist is kept") {
				t.Fatalf("uninstall: out=%q err=%v, want an error naming %q", out, err, tc.want)
			}
			if _, err := os.Stat(plist); err != nil {
				t.Fatalf("plist removed although the job may still be loaded: %v", err)
			}
		})
	}
}

// A home whose default roots cannot even be checked is an incomplete scan,
// not a clean one.
func TestNoindexReportsIncompleteScan(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can traverse any directory")
	}
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o755) })
	out, stderr, err := runDotForTest("--home", home, "--color=never", "noindex")
	if err != nil || strings.Contains(out, "nothing found") || !strings.Contains(stderr, "could not be read") || !strings.Contains(out, "permission denied") {
		t.Fatalf("noindex on an unreadable home: out=%q stderr=%q err=%v", out, stderr, err)
	}
}

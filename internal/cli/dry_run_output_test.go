package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/appsettings"
	"github.com/STAIxBWLB/dotfiles/internal/noindex"
	"github.com/STAIxBWLB/dotfiles/internal/secrets"
	"github.com/STAIxBWLB/dotfiles/internal/syncer"
	"github.com/STAIxBWLB/dotfiles/internal/tunnel"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// Render engine events only: these snapshots never invoke package managers,
// launchd, OAuth, a tunnel or a secrets writer.
func TestTask3PreviewGoldens(t *testing.T) {
	pinColorEnv(t)
	t.Setenv("COLUMNS", "")
	for _, tc := range []struct {
		name, locale string
		mode         ui.ColorMode
	}{
		{"off", "en_US.UTF-8", ui.ColorNever},
		{"on", "en_US.UTF-8", ui.ColorAlways},
		{"ascii", "C", ui.ColorNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore, warning := ui.SetPresentation(func(key string) string {
				if key == "LANG" {
					return tc.locale
				}
				return ""
			}, false)
			if warning != "" {
				t.Fatal(warning)
			}
			defer restore()
			var out, errOut bytes.Buffer
			p := &Printer{Out: ui.NewColorWriter(&out, tc.mode, false), Err: ui.NewColorWriter(&errOut, tc.mode, false)}
			apps := renderAppsEvent(p)
			apps(appsettings.Event{Kind: appsettings.EventDryRunTap, Tokens: []string{"vendor/tools"}})
			apps(appsettings.Event{Kind: appsettings.EventDryRunInstall, Tokens: []string{"terminal-app"}})
			renderSecretsEvent(p)(secrets.Event{Kind: secrets.EventScaffoldPreview, Path: "/fixture/secret file"})
			printPeerHooks(p, []syncer.HookResult{
				{Phase: "on_activate", Action: "app-open Terminal", DryRun: true, Detail: "would open Terminal"},
				{Phase: "on_activate", Action: "app-open Terminal", DryRun: true, Detail: "skipped: needs macOS"},
				{Phase: "on_deactivate", Action: "launchd-bootout com.example.agent", DryRun: true, Detail: "would: 1 job disabled, 1 loaded job booted out"},
			})
			printPeerScheduleDryRun(p, &syncer.PeerScheduleResult{Plist: "/fixture/peer.plist", DryRun: true})
			printPeerScheduleDryRun(p, &syncer.PeerScheduleResult{Plist: "/fixture/peer.plist", DryRun: true, Off: true})
			for _, event := range []tunnel.Event{
				{Kind: tunnel.EventCloudflaredWouldInstall},
				{Kind: tunnel.EventCertWouldLogin, Path: "/fixture/cloudflared"},
				{Kind: tunnel.EventRemoteLoginWouldEnable},
			} {
				renderTunnelEvent(p, "fixture", "fixture.example", event)
			}
			if errOut.Len() != 0 {
				t.Fatalf("preview rows leaked to stderr: %q", errOut.String())
			}
			if strings.Contains(out.String(), "dry-run:") || strings.Contains(out.String(), "[dry-run]") {
				t.Fatalf("legacy preview prefix survived: %q", out.String())
			}
			var snapshot bytes.Buffer
			encoder := json.NewEncoder(&snapshot)
			encoder.SetEscapeHTML(false)
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(strings.SplitAfter(out.String(), "\n")); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join("testdata", "task3-previews-"+tc.name+".golden")
			if os.Getenv("UPDATE_CLI_PREVIEW_GOLDENS") == "1" {
				if err := os.WriteFile(target, snapshot.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(snapshot.Bytes(), want) {
				t.Fatalf("preview output differs:\ngot %s\nwant %s", snapshot.String(), want)
			}
		})
	}
}

func TestNoindexReportsWithoutWriting(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	if noindex.Protected(root) {
		t.Skipf("temp dir %s is itself under a path Spotlight skips", root)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("COLUMNS", "")
	cache := filepath.Join(root, "node_modules")
	if err := os.Mkdir(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	// The report prints real paths, and a temp dir can sit behind a symlink.
	if resolved, err := filepath.EvalSymlinks(cache); err == nil {
		cache = resolved
	}
	out, stderr, err := runDotForTest("--home", home, "--color=never", "noindex", "-v", root)
	if err != nil || stderr != "" || !strings.Contains(out, "1 directories sit where Spotlight can index them") || !strings.Contains(out, cache) {
		t.Fatalf("noindex report: out=%q stderr=%q err=%v", out, stderr, err)
	}
	entries, err := os.ReadDir(cache)
	if err != nil || len(entries) != 0 {
		t.Fatalf("report wrote into %s: %v %v", cache, entries, err)
	}

	// An installed job from an older release is named, so it is not left
	// running a report every six hours.
	plist := noindexPlistPath(home)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, err = runDotForTest("--home", home, "--color=never", "noindex", root)
	// The hint keeps --home, or following it would act on the invoking
	// user's own home, and puts it before the subcommand on its own line.
	scoped := "dot --home " + shellQuote(home) + " noindex uninstall"
	if err != nil || !strings.Contains(stderr, "\n  "+ui.MarkNext+" "+scoped+"\n") {
		t.Fatalf("noindex with a leftover job: stderr=%q err=%v", stderr, err)
	}
	// A pipe narrower than the command still gets it whole on one line, so
	// it pastes as one command.
	t.Setenv("COLUMNS", "30")
	_, stderr, err = runDotForTest("--home", home, "--color=never", "noindex", root)
	if err != nil || !strings.Contains(stderr, "\n  "+ui.MarkNext+" "+scoped+"\n") {
		t.Fatalf("leftover hint at COLUMNS=30: stderr=%q err=%v, want the command unbroken", stderr, err)
	}
	t.Setenv("COLUMNS", "")

	// The flag older docs gave setup still reaches the retirement reason.
	for _, args := range [][]string{{"noindex", "setup"}, {"noindex", "setup", "--interval", "6h"}} {
		t.Setenv("COLUMNS", "30")
		_, stderr, err = runDotForTest(append([]string{"--home", home, "--color=never"}, args...)...)
		report := "dot --home " + shellQuote(home) + " noindex"
		if err == nil || !strings.Contains(err.Error(), "retired") ||
			!strings.Contains(stderr, "  "+ui.MarkNext+" "+report+"\n") || !strings.Contains(stderr, "  "+ui.MarkNext+" "+scoped+"\n") {
			t.Fatalf("%v: stderr=%q err=%v, want the retirement reason and both commands unbroken with --home kept", args, stderr, err)
		}
		t.Setenv("COLUMNS", "")
	}
	if _, err := os.Stat(plist); err != nil {
		t.Fatalf("setup touched the leftover plist: %v", err)
	}
}

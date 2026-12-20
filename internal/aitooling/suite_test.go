package aitooling

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
)

func TestSuiteReleaseChecksumBeforePublish(t *testing.T) {
	const archiveName = "asuite-v0.1.1-aarch64-apple-darwin.tar.gz"
	const bin = "#!/bin/sh\ncase \"$0\" in */dotfiles/asuite/.staging-*/extracted/asuite) ;; *) exit 75 ;; esac\nprintf 'asuite 0.1.1\\n'\n"
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: "asuite", Mode: 0o755, Size: int64(len(bin))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tarWriter, bin); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tarWriter.Close(), gzipWriter.Close()); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))
	for _, tc := range []struct{ name, digest string }{
		{"mismatch", strings.Repeat("0", 64)},
		{"verified", digest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/" + archiveName:
					_, _ = w.Write(archive.Bytes())
				case "/asuite-v0.1.1-aarch64-apple-darwin.sha256":
					_, _ = fmt.Fprintf(w, "%s  %s\n", tc.digest, archiveName)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			err := e.installSuiteRelease(context.Background(), server.URL, "0.1.1", "aarch64-apple-darwin")
			if paths, globErr := filepath.Glob(filepath.Join(e.opts.HomeDir, suiteRootRel, ".staging-*")); globErr != nil || len(paths) != 0 {
				t.Fatalf("staging paths after install = %v, %v", paths, globErr)
			}
			if tc.name == "mismatch" {
				if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
					t.Fatalf("wrong digest: %v", err)
				}
				if path := e.SuiteBinary(); path != "" {
					t.Fatalf("published an unverified executable: %s", path)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			installed := filepath.Join(e.opts.HomeDir, suiteBinaryRel)
			got, err := os.ReadFile(installed)
			if string(got) != bin || err != nil || e.SuiteBinary() != installed {
				t.Fatalf("installed binary mismatch: %v", err)
			}
			if _, err := os.Stat(e.FamilyRoot()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy store was created: %v", err)
			}
		})
	}
}

func TestRunSuiteDoesNotProbeVersionBeforeAdmission(t *testing.T) {
	e := testEngine(t)
	path := fakeBinary(t, e, "asuite")
	marker := filepath.Join(e.opts.HomeDir, "invoked")
	t.Setenv("ASUITE_TEST_MARKER", marker)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n: > \"$ASUITE_TEST_MARKER\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var acquired bool
	e.acquire = func(_ context.Context, opts resourceguard.Options) (func(), error) {
		acquired = true
		if opts.ScopeKey != "tooling" {
			t.Fatalf("wrong admission scope: %s", opts.ScopeKey)
		}
		return nil, &resourceguard.DeferredError{Reason: "maintenance slot busy"}
	}
	err := e.RunSuite(context.Background(), "", nil, io.Discard, io.Discard, "install", "--all")
	var deferred *resourceguard.DeferredError
	if !acquired || !errors.As(err, &deferred) {
		t.Fatalf("expected admission deferral, got %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("asuite ran under deferral: %v", err)
	}
}

func TestRunSuiteRejectsOldVersion(t *testing.T) {
	e := testEngine(t)
	path := fakeBinary(t, e, "asuite")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 42\nprintf 'asuite 0.1.1\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := e.RunSuite(context.Background(), "0.1.2", nil, io.Discard, io.Discard, "list", "--json")
	if err == nil || !strings.Contains(err.Error(), "asuite 0.1.1 is older than required 0.1.2; run dot ai suite install") {
		t.Fatalf("old version was not refused: %v", err)
	}
}

// #91 item 6: an explicit lower --version is refused unless allowDowngrade.
func TestInstallSuiteRefusesDowngradeWithoutConsent(t *testing.T) {
	e := testEngine(t)
	writeDoctorSuite(t, e, "0.2.0")
	e.acquire = func(context.Context, resourceguard.Options) (func(), error) { return func() {}, nil }
	_, err := e.InstallSuite(context.Background(), "0.1.2", "0.1.2", false)
	if err == nil || !strings.Contains(err.Error(), "newer than the requested 0.1.2") || !strings.Contains(err.Error(), "--allow-downgrade") {
		t.Fatalf("downgrade err = %v", err)
	}
	res, err := e.InstallSuite(context.Background(), "", "", false)
	if err != nil || !strings.Contains(res.Detail, "already available") {
		t.Fatalf("default install = %+v, %v", res, err)
	}
	res, err = e.InstallSuite(context.Background(), "", "0.2.0", false)
	if err != nil || !strings.Contains(res.Detail, "already available") {
		t.Fatalf("same version = %+v, %v", res, err)
	}
}

func TestSuiteInstallHintsUseTheSelectedHome(t *testing.T) {
	for _, tc := range []struct {
		name, script, cause, verb string
	}{
		{"missing", "", "asuite binary is missing", "run"},
		{"version probe", "#!/bin/sh\nexit 1\n", "check asuite version", "run"},
		{"older than minimum", "#!/bin/sh\nprintf 'asuite 0.1.1\\n'\n", "older than required", "run"},
		{"install failure", "", "asuite install directory", "retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, explicit := range []bool{false, true} {
				e := testEngine(t)
				e.opts.ExplicitHome = explicit
				ctx := context.Background()
				var err error
				if tc.name == "install failure" {
					// Reject the local destination before downloading anything.
					if err := os.WriteFile(filepath.Join(e.opts.HomeDir, ".local"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
					_, err = e.InstallSuite(ctx, "", "", false)
				} else {
					if tc.script != "" {
						bin := fakeBinary(t, e, "asuite")
						if err := os.WriteFile(bin, []byte(tc.script), 0o700); err != nil {
							t.Fatal(err)
						}
					}
					err = e.RunSuite(ctx, "", nil, io.Discard, io.Discard, "list", "--json")
				}
				want := "; " + tc.verb + " dot ai suite install"
				if explicit {
					want += " --home '" + e.opts.HomeDir + "'"
				}
				if err == nil || !strings.Contains(err.Error(), tc.cause) || !strings.HasSuffix(err.Error(), want) {
					t.Errorf("explicit home=%v, error = %v, want cause %q and suffix %q", explicit, err, tc.cause, want)
				}
			}
		})
	}
}

func TestInstallSuiteRepairsPATHLinksWithoutReinstalling(t *testing.T) {
	e := testEngine(t)
	writeDoctorSuite(t, e, DefaultSuiteMinimum)
	ctx := context.Background()
	home, managed := e.opts.HomeDir, filepath.Join(e.opts.HomeDir, suiteBinaryRel)
	dir := filepath.Join(home, suitePATHDir)
	e.opts.DryRun = true
	plan, err := e.InstallSuite(ctx, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range suitePATHNames {
		if !strings.Contains(plan.Detail, "would link "+filepath.Join(dir, name)+" to "+managed) {
			t.Errorf("dry run omitted %s: %s", name, plan.Detail)
		}
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run created a PATH directory: %v", err)
	}
	e.opts.DryRun = false
	result, err := e.InstallSuite(ctx, "", "", false)
	if err != nil || len(result.Warnings) != 0 || result.Path != managed || !strings.Contains(result.Detail, "already available") {
		t.Fatalf("install = %+v, %v", result, err)
	}
	for _, name := range suitePATHNames {
		path := filepath.Join(dir, name)
		target, err := filepath.EvalSymlinks(path)
		realManaged, wantErr := filepath.EvalSymlinks(managed)
		if err != nil || wantErr != nil || target != realManaged {
			t.Fatalf("%s resolves to %q, %v; want %q, %v", path, target, err, realManaged, wantErr)
		}
	}
	before, err := os.Lstat(filepath.Join(dir, "ast"))
	if err != nil {
		t.Fatal(err)
	}
	result, err = e.InstallSuite(ctx, "", "", false)
	after, statErr := os.Lstat(filepath.Join(dir, "ast"))
	if err != nil || statErr != nil || len(result.Warnings) != 0 || result.Path != "" || !os.SameFile(before, after) {
		t.Fatalf("repeat install changed the path: %+v, %v, %v", result, err, statErr)
	}
}

func TestInstallSuitePreservesForeignAlias(t *testing.T) {
	for _, kind := range []string{"file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			e := testEngine(t)
			writeDoctorSuite(t, e, DefaultSuiteMinimum)
			alias := filepath.Join(e.opts.HomeDir, suitePATHDir, "ast")
			const foreign = "foreign-entry"
			if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
				t.Fatal(err)
			}
			read := os.Readlink
			if kind == "symlink" {
				if err := os.Symlink(foreign, alias); err != nil {
					t.Fatal(err)
				}
			} else {
				writeDoctorFile(t, alias, foreign, 0o700)
				read = func(path string) (string, error) {
					data, err := os.ReadFile(path)
					return string(data), err
				}
			}
			result, err := e.InstallSuite(context.Background(), "", "", false)
			if err != nil || len(result.Warnings) != 1 ||
				!strings.Contains(result.Warnings[0], alias) ||
				!strings.Contains(result.Warnings[0], "remove or rename") ||
				!strings.Contains(result.Warnings[0], "dot ai suite install --home") {
				t.Fatalf("install = %+v, %v", result, err)
			}
			if got, err := read(alias); err != nil || got != foreign {
				t.Fatalf("foreign alias = %q, %v", got, err)
			}
			if _, err := os.Readlink(filepath.Join(filepath.Dir(alias), "asuite")); err != nil {
				t.Fatalf("asuite was not linked: %v", err)
			}
		})
	}
}

// suiteStoreForMode arranges one store-precedence mode and returns its suite store root.
func suiteStoreForMode(t *testing.T, e *Engine, mode string) string {
	t.Helper()
	suiteHome, hubHome := filepath.Join(t.TempDir(), "suite-home"), t.TempDir()
	if err := os.Symlink(t.TempDir(), suiteHome); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_SUITE_HOME", " "+suiteHome+" ")
	t.Setenv("AGENTHUB_HOME", hubHome)
	e.opts.ExplicitHome = mode == "explicit-home"
	switch mode {
	case "suite-home":
		return suiteHome
	case "hub-home":
		t.Setenv("AGENT_SUITE_HOME", "")
		return filepath.Join(hubHome, "suite")
	}
	return filepath.Join(e.opts.HomeDir, ".agenthub", "suite")
}

func TestInstallSuiteAcceptsStoreLauncher(t *testing.T) {
	for _, mode := range []string{"explicit-home", "suite-home", "hub-home"} {
		t.Run(mode, func(t *testing.T) {
			e := testEngine(t)
			writeDoctorSuite(t, e, DefaultSuiteMinimum)
			store := suiteStoreForMode(t, e, mode)
			launcher := filepath.Join(store, "bin", "asuite")
			writeDoctorFile(t, launcher, "", 0o700)
			alias := filepath.Join(e.opts.HomeDir, suitePATHDir, "asuite")
			if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(launcher, alias); err != nil {
				t.Fatal(err)
			}
			result, err := e.InstallSuite(context.Background(), "", "", false)
			if err != nil || len(result.Warnings) != 0 {
				t.Fatalf("install = %+v, %v", result, err)
			}
			if got, err := os.Readlink(alias); err != nil || got != launcher {
				t.Fatalf("launcher link = %q, %v", got, err)
			}
			if findings := e.suitePATHFindings(); len(findings) != 0 {
				t.Fatalf("doctor findings = %+v", findings)
			}
			ast := filepath.Join(filepath.Dir(alias), "ast")
			if err := os.Remove(ast); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(launcher, ast); err != nil {
				t.Fatal(err)
			}
			if findings := e.suitePATHFindings(); len(findings) != 1 || findings[0].Path != ast || findings[0].State != SuiteFindingWarn {
				t.Fatalf("doctor findings for ast = %+v", findings)
			}
		})
	}
}

func TestInstallSuiteAcceptsStoreAlias(t *testing.T) {
	for _, mode := range []string{"explicit-home", "suite-home", "hub-home"} {
		t.Run(mode, func(t *testing.T) {
			e := testEngine(t)
			writeDoctorSuite(t, e, DefaultSuiteMinimum)
			store := suiteStoreForMode(t, e, mode)
			storeAlias := filepath.Join(store, "bin", "ast")
			writeDoctorFile(t, storeAlias, "", 0o700)
			ast := filepath.Join(e.opts.HomeDir, suitePATHDir, "ast")
			if err := os.MkdirAll(filepath.Dir(ast), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(storeAlias, ast); err != nil {
				t.Fatal(err)
			}
			result, err := e.InstallSuite(context.Background(), "", "", false)
			if err != nil || len(result.Warnings) != 0 {
				t.Fatalf("install = %+v, %v", result, err)
			}
			if got, err := os.Readlink(ast); err != nil || got != storeAlias {
				t.Fatalf("store alias link = %q, %v", got, err)
			}
			before, err := os.Lstat(ast)
			if err != nil {
				t.Fatal(err)
			}
			result, err = e.InstallSuite(context.Background(), "", "", false)
			after, statErr := os.Lstat(ast)
			if err != nil || statErr != nil || len(result.Warnings) != 0 || result.Path != "" || !os.SameFile(before, after) {
				t.Fatalf("repeat install changed the store alias: %+v, %v, %v", result, err, statErr)
			}
			if findings := e.suitePATHFindings(); len(findings) != 0 {
				t.Fatalf("doctor findings = %+v", findings)
			}
			foreign := filepath.Join(e.opts.HomeDir, "elsewhere", "ast")
			writeDoctorFile(t, foreign, "", 0o700)
			if err := os.Remove(ast); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(foreign, ast); err != nil {
				t.Fatal(err)
			}
			result, err = e.InstallSuite(context.Background(), "", "", false)
			if err != nil || len(result.Warnings) != 1 ||
				!strings.Contains(result.Warnings[0], "store alias "+storeAlias) ||
				!strings.Contains(result.Warnings[0], "remove or rename") {
				t.Fatalf("install with a foreign ast = %+v, %v", result, err)
			}
			if got, err := os.Readlink(ast); err != nil || got != foreign {
				t.Fatalf("install repointed a foreign ast: %q, %v", got, err)
			}
			if findings := e.suitePATHFindings(); len(findings) != 1 || findings[0].Path != ast ||
				!strings.Contains(findings[0].Detail, "store alias "+storeAlias) {
				t.Fatalf("doctor findings for a foreign ast = %+v", findings)
			}
		})
	}
}

func TestInstallSuiteFollowsSymlinkedPATHDirectory(t *testing.T) {
	for _, kind := range []string{"directory", "file"} {
		t.Run(kind, func(t *testing.T) {
			e := testEngine(t)
			writeDoctorSuite(t, e, DefaultSuiteMinimum)
			dir := filepath.Join(e.opts.HomeDir, suitePATHDir)
			resolved := filepath.Join(t.TempDir(), kind)
			if kind == "directory" {
				if err := os.Mkdir(resolved, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				writeDoctorFile(t, resolved, "keep", 0o600)
			}
			if err := os.Symlink(resolved, dir); err != nil {
				t.Fatal(err)
			}
			result, err := e.InstallSuite(context.Background(), "", "", false)
			if err != nil {
				t.Fatal(err)
			}
			findings := e.suitePATHFindings()
			if kind == "file" {
				resolved, err := filepath.EvalSymlinks(resolved)
				if err != nil {
					t.Fatal(err)
				}
				if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], resolved) ||
					len(findings) != 1 || findings[0].Path != resolved || !strings.Contains(findings[0].Next, dir) {
					t.Fatalf("install = %+v; doctor findings = %+v", result, findings)
				}
				return
			}
			if len(result.Warnings) != 0 || len(findings) != 0 {
				t.Fatalf("install = %+v; doctor findings = %+v", result, findings)
			}
			managed := filepath.Join(e.opts.HomeDir, suiteBinaryRel)
			for _, name := range suitePATHNames {
				if got, err := os.Readlink(filepath.Join(resolved, name)); err != nil || got != managed {
					t.Fatalf("%s link = %q, %v; want %q", name, got, err, managed)
				}
			}
		})
	}
}

func TestSuiteForeignLinkMessageNamesAcceptedTargets(t *testing.T) {
	e := testEngine(t)
	dir := filepath.Join(e.opts.HomeDir, suitePATHDir)
	for _, name := range suitePATHNames {
		writeDoctorFile(t, filepath.Join(dir, name), "unmanaged", 0o700)
	}
	findings := e.suitePATHFindings()
	if len(findings) != 2 {
		t.Fatalf("doctor findings = %+v", findings)
	}
	for _, f := range findings {
		launcher := strings.Contains(f.Detail, "store launcher")
		if !strings.Contains(f.Detail, "managed asuite binary") || launcher != (filepath.Base(f.Path) == "asuite") ||
			!strings.Contains(f.Next, "remove or rename") {
			t.Errorf("finding for %s = %+v", f.Path, f)
		}
	}
}

// TestSuiteLinkResolvesDotDotAfterSymlink follows the OS: in hop/../store/bin/ast
// the kernel resolves hop before "..", so a lexical join reaches the wrong file.
func TestSuiteLinkResolvesDotDotAfterSymlink(t *testing.T) {
	for _, name := range suitePATHNames {
		t.Run(name, func(t *testing.T) {
			e := testEngine(t)
			writeDoctorSuite(t, e, DefaultSuiteMinimum)
			store := suiteStoreForMode(t, e, "explicit-home")
			entry := map[string]string{"asuite": "asuite", "ast": "ast"}[name]
			writeDoctorFile(t, filepath.Join(store, "bin", entry), "", 0o700)
			dir := filepath.Join(e.opts.HomeDir, suitePATHDir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// hop points outside the PATH directory, where no store exists.
			elsewhere := filepath.Join(t.TempDir(), "a", "b")
			if err := os.MkdirAll(elsewhere, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, filepath.Join(dir, "hop")); err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(dir, filepath.Join(store, "bin", entry))
			if err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, name)
			if err := os.Symlink("hop/../"+rel, link); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if _, err := e.suiteLinkState(root, name); !errors.Is(err, errForeignSuiteLink) {
				t.Fatalf("hop/.. link state = %v, want foreign", err)
			}
			result, err := e.InstallSuite(context.Background(), "", "", false)
			if err != nil || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "remove or rename") {
				t.Fatalf("install = %+v, %v", result, err)
			}
			if findings := e.suitePATHFindings(); len(findings) != 1 || findings[0].Path != link {
				t.Fatalf("doctor findings = %+v", findings)
			}
			// The same target without the symlink hop is the accepted store entry.
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(rel, link); err != nil {
				t.Fatal(err)
			}
			if _, err := e.suiteLinkState(root, name); err != nil {
				t.Fatalf("plain relative store link = %v, want accepted", err)
			}
		})
	}
}

// TestSuiteLinkRejectsTrailingSlashAlias: the OS cannot open a regular store
// alias as a directory, so "<alias>/" must stay foreign.
func TestSuiteLinkRejectsTrailingSlashAlias(t *testing.T) {
	e := testEngine(t)
	writeDoctorSuite(t, e, DefaultSuiteMinimum)
	store := suiteStoreForMode(t, e, "explicit-home")
	alias := filepath.Join(store, "bin", "ast")
	writeDoctorFile(t, alias, "", 0o700)
	link := filepath.Join(e.opts.HomeDir, suitePATHDir, "ast")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(alias+"/", link); err != nil {
		t.Fatal(err)
	}
	astFinding := func() bool {
		for _, f := range e.suitePATHFindings() {
			if f.Path == link && strings.Contains(f.Detail, "store alias") {
				return true
			}
		}
		return false
	}
	if !astFinding() {
		t.Fatalf("doctor findings = %+v", e.suitePATHFindings())
	}
	result, err := e.InstallSuite(context.Background(), "", "", false)
	if err != nil || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "remove or rename") || !astFinding() {
		t.Fatalf("install = %+v, %v", result, err)
	}
}

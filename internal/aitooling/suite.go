package aitooling

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
)

const (
	DefaultSuiteMinimum = "0.1.3"
	suiteReleases       = "https://github.com/STAIxBWLB/agent-suite/releases/download"
	suiteInstallHint    = "dot ai suite install"
	suiteRootRel        = ".local/share/dotfiles/asuite"
	suiteBinaryRel      = suiteRootRel + "/bin/asuite"
)

func (e *Engine) SuiteBinary() string {
	if managed := e.managedSuiteBinary(); managed != "" {
		return managed
	}
	return e.find("asuite")
}

func (e *Engine) managedSuiteBinary() string {
	managed := filepath.Join(e.opts.HomeDir, suiteBinaryRel)
	if info, err := os.Lstat(managed); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
		return managed
	}
	return ""
}

func suiteMinimum(minimum string) (string, error) {
	if minimum == "" {
		return DefaultSuiteMinimum, nil
	}
	if !stableVersion.MatchString(minimum) {
		return "", fmt.Errorf("modules.ai.suite_min_version must be X.Y.Z")
	}
	return strings.TrimPrefix(minimum, "v"), nil
}

func compareSuiteVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range as {
		x, y := strings.TrimLeft(as[i], "0"), strings.TrimLeft(bs[i], "0")
		if order := cmp.Compare(len(x), len(y)); order != 0 {
			return order
		}
		if order := strings.Compare(x, y); order != 0 {
			return order
		}
	}
	return 0
}

func (e *Engine) suiteEnvironment() []string {
	env := e.environment()
	if e.opts.ExplicitHome {
		for _, key := range []string{"AGENT_SUITE_HOME", "AGENTHUB_HOME", "PI_CODING_AGENT_DIR", "QWEN_HOME", "JCODE_HOME", "GEMINI_CLI_HOME", "ORCA_USER_DATA_PATH"} {
			env = slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(entry, key+"=") })
		}
	}
	return resourceguard.LimitedEnvironment(env)
}

func (e *Engine) suiteVersion(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := osexec.CommandContext(ctx, bin, "--version")
	cmd.Env = e.suiteEnvironment()
	cmd.WaitDelay = 2 * time.Second
	var out limitedBuffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("check asuite version: %w", err)
	}
	fields := strings.Fields(out.String())
	if len(fields) != 2 || fields[0] != "asuite" || !stableVersion.MatchString(fields[1]) {
		return "", errors.New("asuite did not report a stable version")
	}
	return strings.TrimPrefix(fields[1], "v"), nil
}

func (e *Engine) validateSuiteHome() error {
	if !filepath.IsAbs(e.opts.HomeDir) {
		return errors.New("tooling home must be absolute; pass an absolute --home or set DOTFILES_HOME to an absolute directory")
	}
	return e.validateProviderProfiles()
}

func (e *Engine) suiteSlot(ctx context.Context, purpose string) (func(), error) {
	// Share the host-wide maintenance admission used by dot admit --class maintenance.
	return e.acquire(ctx, resourceguard.Options{HomeDir: e.opts.HomeDir, Purpose: purpose, ScopeKey: "tooling"})
}

// RunSuite checks the version and admits family operations that can write.
func (e *Engine) RunSuite(ctx context.Context, minimum string, in io.Reader, out, stderr io.Writer, args ...string) error {
	bin := e.SuiteBinary()
	if bin == "" {
		return fmt.Errorf("asuite binary is missing; run %s", e.doctorDotCommand(suiteInstallHint))
	}
	minimum, err := suiteMinimum(minimum)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New("asuite command required")
	}
	if err := e.validateSuiteHome(); err != nil {
		return err
	}
	if args[0] != "list" && args[0] != "blocks" && !slices.Contains(args[1:], "--dry-run") {
		release, err := e.suiteSlot(ctx, "agent suite family operation")
		if err != nil {
			return err
		}
		defer release()
	}
	installed, err := e.suiteVersion(ctx, bin)
	if err != nil {
		// A version probe is not the requested operation and has no passthrough exit code.
		return fmt.Errorf("%v; run %s", err, e.doctorDotCommand(suiteInstallHint))
	}
	if compareSuiteVersions(installed, minimum) < 0 {
		return fmt.Errorf("asuite %s is older than required %s; run %s", installed, minimum, e.doctorDotCommand(suiteInstallHint))
	}
	cmd := osexec.CommandContext(ctx, bin, args...)
	cmd.Env = e.suiteEnvironment()
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, stderr
	// Keep the native ExitError so the CLI can return asuite's code. The shared
	// resource supervisor returns a formatted error without the exit status.
	return cmd.Run()
}

// SuiteInstallResult identifies the binary when installation or its PATH links changed.
type SuiteInstallResult struct {
	Detail   string
	Version  string
	Path     string
	Warnings []string
}

// InstallSuite installs a verified asuite release, defaulting to the configured minimum.
// A requested version below the installed one is refused unless allowDowngrade.
func (e *Engine) InstallSuite(ctx context.Context, minimum, version string, allowDowngrade bool) (SuiteInstallResult, error) {
	minimum, err := suiteMinimum(minimum)
	if err != nil {
		return SuiteInstallResult{}, err
	}
	requested := version != ""
	if version == "" {
		version = minimum
	}
	if !stableVersion.MatchString(version) {
		return SuiteInstallResult{}, errors.New("asuite version must be X.Y.Z")
	}
	version = strings.TrimPrefix(version, "v")
	if compareSuiteVersions(version, minimum) < 0 {
		return SuiteInstallResult{}, fmt.Errorf("asuite %s is below the required version %s; pass --version at or above the minimum or lower modules.ai.suite_min_version", version, minimum)
	}
	target, err := suiteTarget(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return SuiteInstallResult{}, err
	}
	if e.opts.DryRun {
		return e.withSuitePATHLinks(SuiteInstallResult{Detail: "would install asuite " + version}, version), nil
	}
	if err := e.validateSuiteHome(); err != nil {
		return SuiteInstallResult{}, err
	}
	release, err := e.suiteSlot(ctx, "install asuite")
	if err != nil {
		return SuiteInstallResult{}, err
	}
	defer release()
	if bin := e.managedSuiteBinary(); bin != "" {
		if current, err := e.suiteVersion(ctx, bin); err == nil {
			order := compareSuiteVersions(current, version)
			switch {
			case order == 0, order > 0 && !requested:
				return e.withSuitePATHLinks(SuiteInstallResult{Detail: fmt.Sprintf("asuite %s is already available at %s", current, bin)}, current), nil
			case order > 0 && !allowDowngrade:
				return SuiteInstallResult{}, fmt.Errorf("asuite %s is installed at %s, newer than the requested %s; pass --allow-downgrade to replace it", current, bin, version)
			}
		}
	}
	base := suiteReleases + "/v" + version
	if err := e.installSuiteRelease(ctx, base, version, target); err != nil {
		return SuiteInstallResult{}, fmt.Errorf("install asuite %s: %w; retry %s", version, err, e.doctorDotCommand(suiteInstallHint))
	}
	path := filepath.Join(e.opts.HomeDir, suiteBinaryRel)
	return e.withSuitePATHLinks(SuiteInstallResult{Detail: fmt.Sprintf("installed asuite %s at %s", version, path), Version: version, Path: path}, version), nil
}

func suiteTarget(goos, goarch string) (string, error) {
	arch := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[goarch]
	osPart := map[string]string{"darwin": "apple-darwin", "linux": "unknown-linux-gnu"}[goos]
	if arch == "" || osPart == "" {
		return "", fmt.Errorf("no asuite release for %s/%s", goos, goarch)
	}
	return arch + "-" + osPart, nil
}

func (e *Engine) installSuiteRelease(ctx context.Context, base, version, target string) error {
	root, err := os.OpenRoot(e.opts.HomeDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := e.ensureSuiteDir(root, suiteRootRel); err != nil {
		return err
	}
	stagingRel := filepath.Join(suiteRootRel, ".staging-"+rand.Text())
	if err := root.Mkdir(stagingRel, 0o700); err != nil {
		return err
	}
	defer func() { _ = root.RemoveAll(stagingRel) }()
	staging := filepath.Join(e.opts.HomeDir, stagingRel)
	stem := "asuite-v" + version + "-" + target
	archive := stem + ".tar.gz"
	runner := exec.NewProbeRunner()
	checksumPath := filepath.Join(staging, stem+".sha256")
	if _, err := fileutil.DownloadMetadataFile(ctx, runner, base+"/"+stem+".sha256", checksumPath); err != nil {
		return err
	}
	checksumFile, err := os.Open(checksumPath)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(checksumFile, 4097))
	_ = checksumFile.Close()
	if err != nil {
		return err
	}
	if len(body) > 4096 {
		return errors.New("asuite checksum asset exceeds 4096 bytes")
	}
	archivePath := filepath.Join(staging, archive)
	sum, err := fileutil.DownloadFile(ctx, runner, base+"/"+archive, archivePath)
	if err != nil {
		return err
	}
	if err := verifyReleaseSHA256(body, archive, sum); err != nil {
		return err
	}
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	extracted := filepath.Join(staging, "extracted")
	if err := os.Mkdir(extracted, 0o700); err != nil {
		return err
	}
	if err := fileutil.ExtractTarGz(file, extracted, 0); err != nil {
		return err
	}
	bin := filepath.Join(extracted, "asuite")
	info, err := os.Lstat(bin)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return errors.New("asuite archive lacks a regular executable asuite")
	}
	got, err := e.suiteVersion(ctx, bin)
	if err != nil {
		return fmt.Errorf("downloaded asuite archive failed version verification: %v", err)
	}
	if got != version {
		return fmt.Errorf("asuite archive contains version %s, want %s", got, version)
	}
	binary, err := os.Open(bin)
	if err != nil {
		return err
	}
	defer binary.Close()
	return e.publishSuite(root, binary)
}

func (e *Engine) ensureSuiteDir(root *os.Root, dir string) error {
	var checked string
	for _, component := range strings.Split(dir, string(filepath.Separator)) {
		checked = filepath.Join(checked, component)
		info, err := root.Lstat(checked)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(checked, 0o755); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if !info.IsDir() {
			return fmt.Errorf("asuite install directory %s must be a real directory; move or replace the existing entry", filepath.Join(e.opts.HomeDir, checked))
		}
	}
	return nil
}

func (e *Engine) publishSuite(root *os.Root, binary io.Reader) error {
	dir := filepath.Dir(suiteBinaryRel)
	if err := e.ensureSuiteDir(root, dir); err != nil {
		return err
	}
	if info, err := root.Lstat(suiteBinaryRel); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to replace non-regular asuite at %s; move or remove the existing entry", filepath.Join(e.opts.HomeDir, suiteBinaryRel))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := filepath.Join(dir, ".asuite-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	_, err = io.Copy(f, binary)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, suiteBinaryRel)
}

package remote

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	artifactMount  = "/dot-artifacts"
	artifactPrefix = ".dot-artifacts-"
)

type artifact struct {
	name string
	info os.FileInfo
}

type artifactSet []artifact

func (files artifactSet) omitFrom(listing []byte) []byte {
	if len(files) == 0 {
		return listing
	}
	selected := make(map[string]bool, len(files))
	for _, item := range files {
		selected[item.name] = true
	}
	out := make([]byte, 0, len(listing))
	for rel := range strings.SplitSeq(string(listing), "\x00") {
		if rel != "" && !selected[rel] {
			out = append(out, rel...)
			out = append(out, 0)
		}
	}
	return out
}

func (p *inputPolicy) artifacts(b *inputBudget) (artifactSet, error) {
	var files artifactSet
	seen := make(map[string]bool)
	for _, rel := range b.options.Artifacts {
		if rel == "." || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\*?[\x00") || seen[rel] {
			return nil, fmt.Errorf("invalid or duplicate --artifact %q; select an individual checkout-relative file", rel)
		}
		seen[rel] = true
		// Exclusion rules match case-sensitively, so a spelling that only
		// resolves on a case-insensitive filesystem would slip past them.
		if canonical, ok := onDiskSpelling(p.root, rel); ok && canonical != rel {
			return nil, fmt.Errorf("--artifact %q differs in letter case from the file on disk; pass %q", rel, canonical)
		}
		if p.tracked[rel] {
			return nil, fmt.Errorf("--artifact %q is tracked by Git; select generated output instead", rel)
		}
		build := false
		parts := strings.Split(rel, "/")
		for i, component := range parts {
			switch strings.ToLower(component) {
			case "node_modules", "target", "dist", ".next", ".turbo", "coverage", "test-results", ".venv", "venv":
				build = build || i < len(parts)-1
			default:
				// Artifacts do not opt a path out of secret, VCS, or runtime exclusions.
				if snapshotExcluded(strings.ToLower(component)) || strings.EqualFold(component, "CACHEDIR.TAG") {
					return nil, fmt.Errorf("--artifact %q is an excluded input; select a different build output", rel)
				}
			}
		}
		if artifactExcludedPath(strings.ToLower(rel)) {
			return nil, fmt.Errorf("--artifact %q is an excluded input; select a different build output", rel)
		}
		if !build && !p.taggedInput(rel) {
			return nil, fmt.Errorf("--artifact %q must be inside a build or tagged cache directory", rel)
		}
		f, err := openInput(p.root, rel)
		if err != nil {
			return nil, fmt.Errorf("--artifact %q must be a readable regular file with no symlink components", rel)
		}
		info, err := f.Stat()
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("cannot inspect --artifact %q; check the file and its permissions", rel)
		}
		for _, prior := range files {
			if strings.EqualFold(prior.name, rel) || os.SameFile(prior.info, info) {
				return nil, fmt.Errorf("--artifact %q collides with %q; select one of those files", rel, prior.name)
			}
		}
		if err := b.add(rel, info.Size()); err != nil {
			return nil, err
		}
		files = append(files, artifact{name: rel, info: info})
	}
	return files, nil
}

// Use the same rsync matching as the normal transfer for operator exclusions.
// Check every ancestor explicitly because rsync can admit an explicitly listed
// file even when a directory-only rule would have pruned its parent.
func (d Deps) checkExtraArtifactExcludes(ctx context.Context, cfg Config, rsync, root string, files artifactSet) error {
	patterns := cfg.extraExcludes()
	if len(files) == 0 || len(patterns) == 0 {
		return nil
	}
	if rsync == "" {
		var err error
		rsync, err = d.localRsync(ctx)
		if err != nil {
			return fmt.Errorf("checking remote.exclude_extra for --artifact: %w", err)
		}
	}
	filters := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		filters = append(filters, "--exclude="+pattern)
	}
	var names []byte
	seen := make(map[string]bool)
	for _, item := range files {
		for name := item.name; name != "."; name = path.Dir(name) {
			if seen[name] {
				break
			}
			names = append(names, name...)
			names = append(names, 0)
			seen[name] = true
		}
	}
	kept, err := d.rsyncKeepsWithFilters(ctx, rsync, root, filters, names)
	if err != nil {
		return fmt.Errorf("could not check --artifact against remote.exclude_extra. Check local rsync and the checkout before retrying: %w", err)
	}
	for _, item := range files {
		for name := item.name; name != "."; name = path.Dir(name) {
			if !kept[name] {
				return fmt.Errorf("--artifact %q is excluded by remote.exclude_extra. Select a different build output", item.name)
			}
		}
	}
	return nil
}

// onDiskSpelling resolves rel one component at a time against directory
// listings. ok is false when a component has no entry with that spelling or
// one differing only in case; the open that follows then reports the error.
func onDiskSpelling(root, rel string) (string, bool) {
	dir := root
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return "", false
		}
		match := ""
		for _, e := range entries {
			if e.Name() == part {
				match = part
				break
			}
			if match == "" && strings.EqualFold(e.Name(), part) {
				match = e.Name()
			}
		}
		if match == "" {
			return "", false
		}
		parts[i] = match
		dir = filepath.Join(dir, match)
	}
	return strings.Join(parts, "/"), true
}

func artifactExcludedPath(rel string) bool {
	for _, parent := range builtinExcludes {
		if !strings.Contains(parent, "/") {
			continue
		}
		for suffix := rel; suffix != "."; {
			if suffix == parent || strings.HasPrefix(suffix, parent+"/") {
				return true
			}
			_, rest, found := strings.Cut(suffix, "/")
			if !found {
				break
			}
			suffix = rest
		}
	}
	return false
}

func (files artifactSet) describe(out io.Writer, budget inputBudget) {
	for _, item := range files {
		fmt.Fprintf(out, "  artifact %q (%d bytes)\n", item.name, item.info.Size())
	}
	if budget.options.MaxBytes > 0 {
		fmt.Fprintf(out, "  estimated candidate inputs: %d bytes (limit %d; not transfer bytes)\n", budget.total, budget.options.MaxBytes)
	}
}

type checkedArtifactReader struct {
	ctx context.Context
	io.Reader
}

func (r checkedArtifactReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func archiveArtifact(ctx context.Context, w *tar.Writer, root string, item artifact) (string, error) {
	file, err := openInput(root, item.name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(info, item.info) || info.Size() != item.info.Size() || !info.ModTime().Equal(item.info.ModTime()) {
		return "", fmt.Errorf("file changed after the input check")
	}
	header := &tar.Header{Name: item.name, Mode: int64(info.Mode().Perm()), Size: info.Size(), Typeflag: tar.TypeReg}
	if err := w.WriteHeader(header); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(w, h), checkedArtifactReader{ctx: ctx, Reader: file}, info.Size()); err != nil {
		return "", err
	}
	after, err := file.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return "", fmt.Errorf("file changed during the input copy")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type artifactMountSpec struct {
	dir, single string
}

func (a artifactMountSpec) mount() string {
	if a.dir == "" {
		return ""
	}
	return ` --mount "type=bind,src=${HOME:?}/"` + ShellQuote(a.dir+",dst="+artifactMount+",readonly")
}

func (a artifactMountSpec) environment(argv []string) []string {
	if a.dir == "" {
		return argv
	}
	argv = append(argv, "-e", "DOT_ARTIFACT_DIR="+artifactMount, "-e", "DOT_ARTIFACT="+a.single)
	return argv
}

// stageArtifacts uploads a private archive independently of command stdin.
// SSH has to finish extraction and verify every digest before dispatch.
func (d Deps) stageArtifacts(ctx context.Context, h Host, root string, files artifactSet, timing *Timings) (artifactMountSpec, func(), error) {
	noop := func() {}
	if len(files) == 0 {
		return artifactMountSpec{}, noop, nil
	}
	for _, cache := range h.Caches {
		if path.Clean(cache.Target) == artifactMount || strings.HasPrefix(path.Clean(cache.Target), artifactMount+"/") {
			return artifactMountSpec{}, noop, fmt.Errorf("a configured cache overlaps %s; choose a different cache mount target", artifactMount)
		}
	}
	tmp, err := os.CreateTemp("", "dot-remote-artifacts-")
	if err != nil {
		return artifactMountSpec{}, noop, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	w := tar.NewWriter(tmp)
	var checks strings.Builder
	for _, item := range files {
		sum, err := archiveArtifact(ctx, w, root, item)
		if err != nil {
			return artifactMountSpec{}, noop, fmt.Errorf("could not copy --artifact %q; close writers and check the input before retrying: %w", item.name, err)
		}
		fmt.Fprintf(&checks, "size=$(wc -c < %s); test \"$size\" -eq %d; hash=$(sha256sum < %s); test \"${hash%%%% *}\" = %s\n",
			ShellQuote("./"+item.name), item.info.Size(), ShellQuote("./"+item.name), ShellQuote(sum))
	}
	if err := w.Close(); err != nil {
		return artifactMountSpec{}, noop, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return artifactMountSpec{}, noop, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return artifactMountSpec{}, noop, err
	}
	mount := artifactMountSpec{dir: artifactPrefix + hex.EncodeToString(id[:])}
	dir := `"${HOME:?}"/` + ShellQuote(mount.dir)
	if len(files) == 1 {
		mount.single = artifactMount + "/" + files[0].name
	}
	cleanup := func() {
		defer timing.begin(phaseCleanup)()
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if _, err := d.capture(cleanupCtx, SSHArgv(h.SSH, "rm -rf -- "+dir), nil); err != nil {
			timing.noteCleanup(1)
			fmt.Fprintln(d.errOut(), "dot remote: could not remove the private artifact staging directory; check SSH access and staging permissions in the remote home")
		}
	}
	script := "set -eu\numask 077\nmkdir -m 700 -- " + dir +
		"\ntrap " + ShellQuote("status=$?; if [ \"$status\" -ne 0 ]; then rm -rf -- "+dir+"; fi") + " EXIT" +
		"\ntrap 'exit 1' HUP INT TERM\ncd " + dir +
		"\ntar -xpf - --no-same-owner\n" + checks.String()
	stop := timing.begin(phaseArtifacts)
	exit, sig, err := d.ex()(ctx, SSHArgv(h.SSH, script), tmp, io.Discard, io.Discard)
	stop()
	if sig != 0 {
		timing.markInterrupted()
	}
	if err != nil || sig != 0 || exit != 0 || ctx.Err() != nil {
		cleanup()
		return artifactMountSpec{}, noop, fmt.Errorf("private artifact transfer or validation failed; check SSH, free space in the remote home, tar and sha256sum before retrying")
	}
	return mount, cleanup, nil
}

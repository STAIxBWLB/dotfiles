package aieval

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// maxArchiveBytes bounds one container archive and the stored tree
// sizes a plan checks against the sandbox work limit.
const maxArchiveBytes = 512 << 20

var commitIDPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// validate checks the repository case fields that need no repository
// access. The commit and path checks live in checkRepository, because
// they read Git objects.
func (r *RepositoryCase) validate(check string) error {
	switch check {
	case "function", "patch", "build":
	default:
		return errors.New("invalid case check. Repository cases use function, patch or build")
	}
	if r == nil {
		return errors.New("repository cases need a repository object with source, repository, base, reference, prompt, edit_paths, check_paths, image, command and timeout_seconds")
	}
	if r.Source == "" {
		return errors.New("repository source is required. Name the repository with a text label")
	}
	if !filepath.IsAbs(r.Repository) {
		return errors.New("repository repository must be an absolute path to a local Git repository")
	}
	if !commitIDPattern.MatchString(r.Base) {
		return errors.New("repository base must be a full commit id in that repository")
	}
	if !commitIDPattern.MatchString(r.Reference) {
		return errors.New("repository reference must be a full commit id in that repository")
	}
	if r.Base == r.Reference {
		return errors.New("repository base and reference must differ")
	}
	if r.Prompt == "" {
		return errors.New("repository prompt is required")
	}
	if !validImageRef(r.Image) {
		return errors.New("repository image must be a local image as name@sha256:<digest> or sha256:<id>; a tag alone is refused")
	}
	if err := validArgv(r.Command, "command"); err != nil {
		return err
	}
	if check == "build" {
		if err := validArgv(r.BuildCommand, "build_command"); err != nil {
			return err
		}
	} else if len(r.BuildCommand) != 0 {
		return errors.New("repository build_command is only used by build cases. Remove it")
	}
	if r.TimeoutSecs == nil || *r.TimeoutSecs <= 0 || *r.TimeoutSecs > maxTimeoutSecs {
		return fmt.Errorf("repository timeout_seconds must be a positive integer no larger than %d seconds. Reduce timeout_seconds", maxTimeoutSecs)
	}
	if len(r.EditPaths) == 0 {
		return errors.New("repository edit_paths must name at least one file")
	}
	if check == "function" && len(r.EditPaths) != 1 {
		return errors.New("function cases have exactly one edit_path")
	}
	if len(r.CheckPaths) == 0 {
		return errors.New("repository check_paths must name at least one file")
	}
	for _, group := range []struct {
		name  string
		paths []string
	}{{"context_paths", r.ContextPaths}, {"edit_paths", r.EditPaths}, {"check_paths", r.CheckPaths}} {
		for _, p := range group.paths {
			if err := validRepoPath(p); err != nil {
				return errors.New("repository " + group.name + ": " + err.Error())
			}
		}
	}
	// Only check_paths must be disjoint: a context file may be the
	// same file as an edit target, but a check file may never be
	// sent as context or edited.
	seen := map[string]bool{}
	for _, p := range r.CheckPaths {
		if seen[p] {
			return fmt.Errorf("repository check_paths repeats %s. Name each check file once", p)
		}
		seen[p] = true
	}
	for _, group := range []struct {
		name  string
		paths []string
	}{{"context_paths", r.ContextPaths}, {"edit_paths", r.EditPaths}} {
		for _, p := range group.paths {
			if seen[p] {
				return fmt.Errorf("repository path %s is in check_paths and %s. Check files are taken from the reference only", p, group.name)
			}
		}
	}
	all := append(append(append([]string{}, r.ContextPaths...), r.EditPaths...), r.CheckPaths...)
	for i := 0; i < len(all); i++ {
		for j := 0; j < len(all); j++ {
			if i != j && pathIsParent(all[i], all[j]) {
				return fmt.Errorf("repository path %s is a parent directory of %s. Name single files", all[i], all[j])
			}
		}
	}
	return nil
}

func validRepoPath(p string) error {
	if p == "" || path.IsAbs(p) || p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") {
		return fmt.Errorf("path %q must be relative and have no .. part", p)
	}
	if strings.Contains(p, "//") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("path %q must name a single file", p)
	}
	return nil
}

func pathIsParent(parent, child string) bool {
	return strings.HasPrefix(child, parent+"/")
}

func validArgv(argv []string, name string) error {
	if len(argv) == 0 {
		return errors.New("repository " + name + " must be a non-empty list of arguments")
	}
	for _, arg := range argv {
		if arg == "" {
			return errors.New("repository " + name + " must not contain empty arguments")
		}
	}
	return nil
}

func validImageRef(image string) bool {
	if image == "" || strings.ContainsAny(image, " \t\n\r") {
		return false
	}
	if strings.HasPrefix(image, "sha256:") {
		return len(image) == len("sha256:")+64 && isHex(image[len("sha256:"):])
	}
	at := strings.LastIndex(image, "@")
	if at <= 0 || !strings.HasPrefix(image[at+1:], "sha256:") || len(image[at+1:]) != len("sha256:")+64 || !isHex(image[at+1+len("sha256:"):]) {
		return false
	}
	// A name with a tag as well as a digest is still identified by the
	// digest, so accept it; a bare tag has no @ and was refused above.
	return true
}

func isHex(s string) bool {
	for _, c := range s {
		if c < '0' || '9' < c && (c < 'a' || 'f' < c) {
			return false
		}
	}
	return len(s) > 0
}

// git runs one git command in the repository with a fixed environment,
// so no filter, hook, replacement ref or credential helper can run
// while dot reads objects. It never fetches.
func git(ctx context.Context, repo, gitDir string, args ...string) ([]byte, error) {
	cmd := osexec.CommandContext(ctx, "git", args...)
	cmd.Dir = repo
	cmd.Env = []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_PROMISOR=0",
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(repo),
		"GIT_PAGER=cat",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
	}
	if gitDir != "" {
		cmd.Env = append(cmd.Env, "GIT_DIR="+gitDir)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func repoGitDir(repo string) (string, error) {
	out, err := git(context.Background(), repo, "", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", errors.New("repository is not a local Git repository. Check the path")
	}
	return strings.TrimSpace(string(out)), nil
}

// checkRepository verifies that a repository case's commits exist and
// every named path is a regular file in the commit that needs it. It
// reports only the field, the path or the commit, never the repository
// path itself.
func checkRepository(ctx context.Context, rc *RepositoryCase, gitDir string) error {
	for _, commit := range []struct{ name, id string }{{"base", rc.Base}, {"reference", rc.Reference}} {
		out, err := git(ctx, rc.Repository, gitDir, "cat-file", "-t", commit.id)
		if err != nil || strings.TrimSpace(string(out)) != "commit" {
			return errors.New("repository " + commit.name + " " + commit.id + " is not a commit in the repository")
		}
	}
	trees, err := repoTrees(ctx, rc, gitDir)
	if err != nil {
		return err
	}
	baseTree, refTree := trees[rc.Base], trees[rc.Reference]
	for _, p := range rc.ContextPaths {
		if err := checkFilePath(baseTree, p, "base"); err != nil {
			return err
		}
	}
	for _, p := range rc.EditPaths {
		// An edit may create a file, so absence in base is allowed,
		// but a link, submodule or non-file leaf is refused. The
		// file must exist in reference, where the control reads it.
		if err := checkFilePath(baseTree, p, "base"); err != nil && !isMissing(err) {
			return err
		}
		if err := checkFilePath(refTree, p, "reference"); err != nil {
			return err
		}
	}
	for _, p := range rc.CheckPaths {
		// A check file may be new in reference, but in base it must
		// not be a link, submodule or non-file.
		if err := checkFilePath(baseTree, p, "base"); err != nil && !isMissing(err) {
			return err
		}
		if err := checkFilePath(refTree, p, "reference"); err != nil {
			return err
		}
	}
	return nil
}

func checkFilePath(tree map[string]string, p, commit string) error {
	mode, ok := tree[p]
	if !ok {
		return &repoPathError{path: p, kind: "missing"}
	}
	if mode == "120000" {
		return &repoPathError{path: p, kind: "link"}
	}
	if mode == "160000" {
		return &repoPathError{path: p, kind: "submodule"}
	}
	if mode != "100644" && mode != "100755" {
		return &repoPathError{path: p, kind: "not-file"}
	}
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if m, ok := tree[dir]; ok && (m == "120000" || m == "160000") {
			return &repoPathError{path: p, kind: "below"}
		}
	}
	return nil
}

type repoPathError struct{ path, kind string }

func (e *repoPathError) Error() string {
	switch e.kind {
	case "missing":
		return fmt.Sprintf("repository path %s is missing in the commit that needs it", e.path)
	case "link":
		return fmt.Sprintf("repository path %s is a symbolic link in the commit", e.path)
	case "submodule":
		return fmt.Sprintf("repository path %s is a submodule in the commit", e.path)
	case "below":
		return fmt.Sprintf("repository path %s lies below a symbolic link or submodule in the commit", e.path)
	default:
		return fmt.Sprintf("repository path %s is not a regular file in the commit", e.path)
	}
}

func isMissing(err error) bool {
	var pe *repoPathError
	return errors.As(err, &pe) && pe.kind == "missing"
}

// repoTrees reads every tree entry of the two commits as a path to
// mode map, from Git objects only.
func repoTrees(ctx context.Context, rc *RepositoryCase, gitDir string) (map[string]map[string]string, error) {
	out := make(map[string]map[string]string, 2)
	for _, commit := range []string{rc.Base, rc.Reference} {
		raw, err := git(ctx, rc.Repository, gitDir, "ls-tree", "-r", "-z", "--full-tree", commit)
		if err != nil {
			return nil, fmt.Errorf("cannot read the tree of repository commit %s", commit)
		}
		tree := map[string]string{}
		for _, rec := range bytes.Split(raw, []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			meta, p, ok := strings.Cut(string(rec), "\t")
			if !ok {
				continue
			}
			mode, _, _ := strings.Cut(meta, " ")
			tree[p] = mode
		}
		out[commit] = tree
	}
	return out, nil
}

// treeBytes reads the full content of one commit's files as a path to
// content map, with modes, from Git objects only. Gitlinks are kept
// as empty entries without reading the submodule commit, and
// symlinks keep their stored target. limit, when positive, refuses
// the tree once its regular files exceed it, before reading more
// blobs than the limit allows.
func treeBytes(ctx context.Context, rc *RepositoryCase, gitDir, commit string, limit int64) (map[string]treeEntry, error) {
	raw, err := git(ctx, rc.Repository, gitDir, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, fmt.Errorf("cannot read the tree of repository commit %s", commit)
	}
	out := map[string]treeEntry{}
	var total int64
	for _, rec := range bytes.Split(raw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, p, ok := strings.Cut(string(rec), "\t")
		if !ok {
			continue
		}
		parts := strings.Fields(meta)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "160000" {
			out[p] = treeEntry{mode: parts[0]}
			continue
		}
		data, err := git(ctx, rc.Repository, gitDir, "cat-file", "-p", parts[2])
		if err != nil {
			return nil, fmt.Errorf("cannot read repository commit %s", commit)
		}
		if parts[0] == "100644" || parts[0] == "100755" {
			total += int64(len(data))
			if limit > 0 && total > limit {
				return nil, fmt.Errorf("repository commit %s holds more than %d bytes of files", commit, limit)
			}
		}
		out[p] = treeEntry{mode: parts[0], data: data}
	}
	return out, nil
}

type treeEntry struct {
	mode string
	data []byte
}

// commitTreeSize returns the total size of a commit's regular files.
// When limit is positive it refuses as soon as the running total
// exceeds it, without buffering the whole tree first.
func commitTreeSize(ctx context.Context, rc *RepositoryCase, gitDir, commit string, limit int64) (int64, error) {
	raw, err := git(ctx, rc.Repository, gitDir, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return 0, fmt.Errorf("cannot read the tree of repository commit %s", commit)
	}
	var total int64
	for _, rec := range bytes.Split(raw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, p, ok := strings.Cut(string(rec), "\t")
		if !ok {
			continue
		}
		parts := strings.Fields(meta)
		if len(parts) != 3 || (parts[0] != "100644" && parts[0] != "100755") {
			continue
		}
		data, err := git(ctx, rc.Repository, gitDir, "cat-file", "-p", parts[2])
		if err != nil {
			return 0, fmt.Errorf("cannot read repository commit %s", commit)
		}
		total += int64(len(data))
		if limit > 0 && total > limit {
			return 0, fmt.Errorf("repository commit %s holds more than %d bytes of files", commit, limit)
		}
		_ = p
	}
	return total, nil
}

// buildArchive writes a tar of a commit's files as Git stores them,
// with overrides applied: files from another commit replace the base
// entries. Links and submodules become empty directories; nothing
// else in the tree is touched. No .git, no hook or filter runs.
func buildArchive(ctx context.Context, rc *RepositoryCase, gitDir, base string, overrides map[string]treeEntry, workLimit int64) ([]byte, error) {
	tree, err := treeBytes(ctx, rc, gitDir, base, workLimit)
	if err != nil {
		return nil, err
	}
	for p, e := range overrides {
		tree[p] = e
	}
	paths := make([]string, 0, len(tree))
	for p := range tree {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, p := range paths {
		e := tree[p]
		if e.mode == "160000" {
			// A submodule is an empty directory, never a link.
			if err := tw.WriteHeader(&tar.Header{Name: p + "/", Typeflag: tar.TypeDir, Mode: 0755, ModTime: epochTime}); err != nil {
				return nil, err
			}
			continue
		}
		if e.mode == "120000" {
			// A symlink is preserved as Git stores it; the tar
			// writer carries the stored target in Linkname.
			if err := tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeSymlink, Linkname: string(e.data), Mode: 0777, ModTime: epochTime}); err != nil {
				return nil, err
			}
			continue
		}
		if e.mode != "100644" && e.mode != "100755" {
			continue
		}
		mode := int64(0644)
		if e.mode == "100755" {
			mode = 0755
		}
		if err := tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(e.data)), ModTime: epochTime}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(e.data); err != nil {
			return nil, err
		}
		if buf.Len() > maxArchiveBytes {
			return nil, errors.New("repository archive exceeds the size limit")
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var epochTime = time.Unix(0, 0).UTC()

// writeEntriesArchive writes a tar of the given entries, sorted by
// path, as Git stores them. It is the restore archive of a build
// control: only the check files, from the reference commit.
func writeEntriesArchive(entries map[string]treeEntry) ([]byte, error) {
	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, p := range paths {
		e := entries[p]
		if e.mode == "160000" {
			if err := tw.WriteHeader(&tar.Header{Name: p + "/", Typeflag: tar.TypeDir, Mode: 0755, ModTime: epochTime}); err != nil {
				return nil, err
			}
			continue
		}
		if e.mode == "120000" {
			if err := tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeSymlink, Linkname: string(e.data), Mode: 0777, ModTime: epochTime}); err != nil {
				return nil, err
			}
			continue
		}
		if e.mode != "100644" && e.mode != "100755" {
			continue
		}
		mode := int64(0644)
		if e.mode == "100755" {
			mode = 0755
		}
		if err := tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(e.data)), ModTime: epochTime}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fileAt reads one file from a commit.
func fileAt(ctx context.Context, rc *RepositoryCase, gitDir, commit, p string) (treeEntry, error) {
	raw, err := git(ctx, rc.Repository, gitDir, "ls-tree", "-z", "--full-tree", commit, "--", p)
	if err != nil {
		return treeEntry{}, fmt.Errorf("cannot read repository path %s in commit %s", p, commit)
	}
	meta, _, ok := strings.Cut(strings.TrimRight(string(raw), "\x00"), "\t")
	if !ok {
		return treeEntry{}, fmt.Errorf("repository path %s is missing in commit %s", p, commit)
	}
	parts := strings.Fields(meta)
	if len(parts) != 3 {
		return treeEntry{}, fmt.Errorf("cannot read repository path %s in commit %s", p, commit)
	}
	data, err := git(ctx, rc.Repository, gitDir, "cat-file", "-p", parts[2])
	if err != nil {
		return treeEntry{}, fmt.Errorf("cannot read repository path %s in commit %s", p, commit)
	}
	return treeEntry{mode: parts[0], data: data}, nil
}

// planRepositoryChecks runs the plan-time repository checks: commits
// exist, every named path is a regular file where needed, and the
// base files fit in the sandbox work limit. It returns the per-case
// context file sizes for the plan output.
func planRepositoryChecks(ctx context.Context, trial Trial) ([]PlanRepositoryInfo, error) {
	infos := []PlanRepositoryInfo{}
	for _, c := range trial.Cases {
		if c.Kind != "repository" {
			continue
		}
		rc := c.Repository
		gitDir, err := repoGitDir(rc.Repository)
		if err != nil {
			return nil, err
		}
		if err := checkRepository(ctx, rc, gitDir); err != nil {
			return nil, fmt.Errorf("case %s: %w", c.ID, err)
		}
		var limit int64
		if trial.Sandbox != nil {
			limit = *trial.Sandbox.WorkBytes
		}
		if _, err := commitTreeSize(ctx, rc, gitDir, rc.Base, limit); err != nil {
			return nil, fmt.Errorf("case %s: %w", c.ID, err)
		}
		info := PlanRepositoryInfo{ID: c.ID, Source: rc.Source, Base: rc.Base, Reference: rc.Reference, Image: rc.Image, Command: rc.Command, BuildCommand: rc.BuildCommand}
		for _, p := range rc.ContextPaths {
			e, err := fileAt(ctx, rc, gitDir, rc.Base, p)
			if err != nil {
				return nil, fmt.Errorf("case %s: %w", c.ID, err)
			}
			info.Context = append(info.Context, PlanContextFile{Path: p, Size: int64(len(e.data))})
		}
		infos = append(infos, info)
	}
	return infos, nil
}

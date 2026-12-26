package aieval

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	osexec "os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	validCommitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	validImageRef = regexp.MustCompile(`^([^\s@-][^\s@]*@)?sha256:[0-9a-f]{64}$`)
)

// validate checks what can be checked without the repository.
func (r *RepositoryCase) validate(check string) error {
	if check != "function" && check != "patch" && check != "build" {
		return errors.New("invalid case check. Repository cases use function, patch or build")
	}
	if r == nil {
		return errors.New("repository cases need a repository object. Add source, repository, base, reference, prompt, edit_paths, check_paths, image, command and timeout_seconds")
	}
	switch {
	case r.Source == "":
		return errors.New("repository source is required. Name the repository with a text label")
	case !filepath.IsAbs(r.Repository):
		return errors.New("repository path must be absolute. Name a local Git repository")
	case !validCommitID.MatchString(r.Base) || !validCommitID.MatchString(r.Reference):
		return errors.New("repository base and reference must be full commit IDs. Use the output of git rev-parse")
	case r.Prompt == "":
		return errors.New("repository prompt is required. Describe the task")
	case !validImageRef.MatchString(r.Image):
		return errors.New("repository image must be a local image as name@sha256:<digest> or sha256:<id>. A tag alone can move, so add the digest")
	case check != "build" && r.BuildCommand != nil:
		return errors.New("repository build_command is only used by build cases. Remove it")
	case r.TimeoutSecs == nil || *r.TimeoutSecs <= 0 || *r.TimeoutSecs > maxTimeoutSecs:
		return fmt.Errorf("repository timeout_seconds must be from 1 to %d. Set it to a value in this range", maxTimeoutSecs)
	case len(r.EditPaths) == 0:
		return errors.New("repository edit_paths must name at least one file. Name the files the reply may change")
	case check == "function" && len(r.EditPaths) != 1:
		return errors.New("function cases have exactly one file in edit_paths. Use check patch for several files")
	case len(r.CheckPaths) == 0:
		return errors.New("repository check_paths must name at least one file. Name the files that judge the result")
	}
	if err := validWords("command", r.Command); err != nil {
		return err
	}
	if check == "build" {
		if err := validWords("build_command", r.BuildCommand); err != nil {
			return err
		}
	}
	return r.validatePaths()
}

func validWords(name string, words []string) error {
	if len(words) == 0 || words[0] == "" {
		return fmt.Errorf("repository %s must be a list that begins with a program. Give the program and its arguments", name)
	}
	for _, word := range words {
		if strings.ContainsRune(word, 0) {
			return fmt.Errorf("repository %s holds a NUL character. Remove it", name)
		}
	}
	return nil
}

func (r *RepositoryCase) validatePaths() error {
	var all []string
	for _, group := range []struct {
		name  string
		paths []string
	}{{"context_paths", r.ContextPaths}, {"edit_paths", r.EditPaths}, {"check_paths", r.CheckPaths}} {
		for i, p := range group.paths {
			if p == "" || p == "." || path.IsAbs(p) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") || strings.ContainsFunc(p, unicode.IsControl) {
				return fmt.Errorf("repository %s holds %q. Use relative paths of single files without . or .. parts", group.name, p)
			}
			if slices.Contains(group.paths[:i], p) {
				return fmt.Errorf("repository %s repeats %q. Name each file once", group.name, p)
			}
		}
		all = append(all, group.paths...)
	}
	for _, p := range r.CheckPaths {
		if slices.Contains(r.EditPaths, p) || slices.Contains(r.ContextPaths, p) {
			return fmt.Errorf("repository check_paths and another list both hold %q. A file that judges the result is neither sent nor edited: remove it from one list", p)
		}
	}
	for _, parent := range all {
		for _, p := range all {
			if strings.HasPrefix(p, parent+"/") {
				return fmt.Errorf("repository path %q is a parent directory of %q. Name single files", parent, p)
			}
		}
	}
	return nil
}

// gitCommand reads a repository. It sees no user or system configuration, runs
// no hook or filter, ignores replacement refs and never fetches. Git before 2.45
// does not know GIT_NO_LAZY_FETCH, but it may use no protocol either.
func gitCommand(ctx context.Context, repo string, args ...string) *osexec.Cmd {
	cmd := osexec.CommandContext(ctx, "git", args...)
	cmd.Dir = repo
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=",
		"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(repo),
	}
	return cmd
}

// treeFile is one entry of a commit.
type treeFile struct {
	path, mode, object string
	size               int64
}

func (f treeFile) regular() bool { return f.mode == "100644" || f.mode == "100755" }

// repoTree is what a commit holds, without content.
type repoTree struct {
	field string // base or reference
	files map[string]treeFile
	dirs  map[string]bool
}

// openRepository returns the resolved path of a repository.
func openRepository(ctx context.Context, repo string) (string, error) {
	resolved, err := filepath.EvalSymlinks(repo)
	if err == nil {
		err = gitCommand(ctx, resolved, "rev-parse", "--git-dir").Run()
	}
	if err != nil {
		return "", errors.New("the repository cannot be read. Check that its path is a Git repository that belongs to you")
	}
	return resolved, nil
}

func readTree(ctx context.Context, repo, field, commit string) (repoTree, error) {
	tree := repoTree{field: field, files: map[string]treeFile{}, dirs: map[string]bool{}}
	// Git also takes the start of an ID, and a branch may have the form of one.
	// Only an ID that resolves to itself stays the same commit.
	resolved, err := gitCommand(ctx, repo, "rev-parse", "--verify", "--quiet", commit+"^{commit}").Output()
	if err != nil || strings.TrimSpace(string(resolved)) != commit {
		return tree, fmt.Errorf("%s %s is not the full ID of a commit in the repository. Fetch it with git, or correct the ID", field, commit)
	}
	missing := fmt.Errorf("the repository does not hold all files of %s %s, and dot fetches nothing. Fetch them with git and retry", field, commit)
	out, err := gitCommand(ctx, repo, "ls-tree", "-r", "-l", "-z", "--full-tree", commit).Output()
	if err != nil {
		return tree, missing
	}
	for record := range bytes.SplitSeq(out, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		meta, name, _ := strings.Cut(string(record), "\t")
		words := strings.Fields(meta)
		if len(words) != 4 || name == "" {
			return tree, missing
		}
		file := treeFile{path: name, mode: words[0], object: words[2]}
		if words[1] == "blob" {
			if file.size, err = strconv.ParseInt(words[3], 10, 64); err != nil {
				return tree, missing
			}
		}
		tree.files[name] = file
		for dir := path.Dir(name); dir != "." && !tree.dirs[dir]; dir = path.Dir(dir) {
			tree.dirs[dir] = true
		}
	}
	return tree, nil
}

// check refuses a path that is not a regular file in a real directory. A file
// that is not needed may be absent.
func (t repoTree) check(p string, needed bool) error {
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if _, ok := t.files[dir]; ok {
			return fmt.Errorf("path %q lies below %q, which is a link, a submodule or a file in %s. Name a file in a real directory", p, dir, t.field)
		}
	}
	file, ok := t.files[p]
	switch {
	case t.dirs[p]:
		return fmt.Errorf("path %q is a directory in %s. Name single files", p, t.field)
	case !ok && needed:
		return fmt.Errorf("path %q is missing in %s. Correct the path or the commit", p, t.field)
	case ok && !file.regular():
		return fmt.Errorf("path %q is a link or a submodule in %s. Name a regular file", p, t.field)
	}
	return nil
}

// repository is a case whose commits and paths were checked.
type repository struct {
	path          string
	base          repoTree
	context       []treeFile // from base
	edits, checks []treeFile // from reference
	// restoreSize is the size of the archive that writes the check files of a
	// build case again. Other cases have none.
	restoreSize int64
}

// readRepository checks the commits and the paths of a case, and that the files
// fit in work bytes. It reads no content.
func readRepository(ctx context.Context, tc TrialCase, work int64) (repository, error) {
	rc := tc.Repository
	var repo repository
	var err error
	if repo.path, err = openRepository(ctx, rc.Repository); err != nil {
		return repo, err
	}
	if repo.base, err = readTree(ctx, repo.path, "base", rc.Base); err != nil {
		return repo, err
	}
	reference, err := readTree(ctx, repo.path, "reference", rc.Reference)
	if err != nil {
		return repo, err
	}
	for _, p := range rc.ContextPaths {
		if err := repo.base.check(p, true); err != nil {
			return repo, err
		}
		if err := reference.check(p, false); err != nil {
			return repo, err
		}
		repo.context = append(repo.context, repo.base.files[p])
	}
	for _, group := range []struct {
		paths []string
		into  *[]treeFile
	}{{rc.EditPaths, &repo.edits}, {rc.CheckPaths, &repo.checks}} {
		for _, p := range group.paths {
			if err := repo.base.check(p, false); err != nil {
				return repo, err
			}
			if err := reference.check(p, true); err != nil {
				return repo, err
			}
			*group.into = append(*group.into, reference.files[p])
		}
	}
	if tc.Check == "build" {
		if repo.restoreSize, err = archiveSize(repo.checks); err != nil {
			return repo, err
		}
	}
	for _, tree := range []struct {
		name  string
		files []treeFile
		more  int64
	}{
		{"base", slices.Collect(maps.Values(repo.base.files)), 0},
		{"the before control", repo.files(false), pages(repo.restoreSize)},
		{"the reference control", repo.files(true), pages(repo.restoreSize)},
	} {
		used := tree.more
		for _, f := range tree.files {
			used += pages(f.size)
		}
		if used > work {
			return repo, fmt.Errorf("the files of %s need %d bytes, more than sandbox.work_bytes (%d). Raise work_bytes, and memory_bytes above it", tree.name, used, work)
		}
	}
	return repo, nil
}

// pageSize is the memory page that sizes are counted with. On Linux docker runs
// on this kernel. Elsewhere it has a kernel of its own, usually with 4 KiB. The
// container checks that its pages are not larger. Tests replace it.
var pageSize = func() int64 {
	if runtime.GOOS == "linux" {
		return int64(os.Getpagesize())
	}
	return 4096
}

// pages is what a file takes in the in-memory directory.
func pages(size int64) int64 { return (size + pageSize() - 1) / pageSize() * pageSize() }

// files lists the tree of a control by path: base with the check files of
// reference, and when solved its edited files too.
func (r repository) files(solved bool) []treeFile {
	files := maps.Clone(r.base.files)
	for _, f := range r.checks {
		files[f.path] = f
	}
	if solved {
		for _, f := range r.edits {
			files[f.path] = f
		}
	}
	return slices.SortedFunc(maps.Values(files), func(a, b treeFile) int { return strings.Compare(a.path, b.path) })
}

// blobs copies objects out of a repository, with one process for all of them.
type blobs struct {
	cmd *osexec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func openBlobs(ctx context.Context, repo string) (*blobs, error) {
	b := &blobs{cmd: gitCommand(ctx, repo, "cat-file", "--batch")}
	in, err := b.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := b.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	b.in, b.out = in, bufio.NewReader(out)
	return b, b.cmd.Start()
}

var errBlob = errors.New("the repository does not hold a file of the commit. Fetch it with git and retry")

func (b *blobs) copy(w io.Writer, f treeFile) error {
	if _, err := io.WriteString(b.in, f.object+"\n"); err != nil {
		return err
	}
	head, err := b.out.ReadString('\n')
	if err != nil {
		return err
	}
	if head != fmt.Sprintf("%s blob %d\n", f.object, f.size) {
		return errBlob
	}
	if _, err := io.CopyN(w, b.out, f.size); err != nil {
		return err
	}
	_, err = b.out.Discard(1)
	return err
}

func (b *blobs) close() {
	_ = b.in.Close()
	_, _ = io.Copy(io.Discard, b.out)
	_ = b.cmd.Wait()
}

// maxLink bounds the target of a symbolic link, which is held in memory.
const maxLink = 4096

// writeFiles adds files as Git stores them. A submodule is an empty directory.
func writeFiles(tw *tar.Writer, prefix string, files []treeFile, content func(io.Writer, treeFile) error) error {
	for _, f := range files {
		// Every tar reads long names in this format, busybox included.
		head := tar.Header{Typeflag: tar.TypeReg, Name: prefix + f.path, Mode: 0o644, Size: f.size, Format: tar.FormatGNU}
		switch f.mode {
		case "100644":
		case "100755":
			head.Mode = 0o755
		case "120000":
			if f.size > maxLink {
				return errBlob
			}
			var target bytes.Buffer
			if err := content(&target, f); err != nil {
				return err
			}
			head.Typeflag, head.Size, head.Linkname = tar.TypeSymlink, 0, target.String()
		case "160000":
			head.Typeflag, head.Name, head.Mode = tar.TypeDir, head.Name+"/", 0o755
		default:
			return errBlob
		}
		if err := tw.WriteHeader(&head); err != nil {
			return err
		}
		if head.Typeflag == tar.TypeReg {
			if err := content(tw, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// archiveSize is the size of the archive that writeFiles makes of regular files.
func archiveSize(files []treeFile) (int64, error) {
	var size countWriter
	tw := tar.NewWriter(&size)
	err := writeFiles(tw, "", files, func(w io.Writer, f treeFile) error {
		_, err := io.CopyN(w, zeros{}, f.size)
		return err
	})
	return int64(size), errors.Join(err, tw.Close())
}

type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// writeArchive streams the input of a control: the files below tree/, the
// directories for HOME and TMPDIR and, for a build, an archive with the check
// files. No file is held in memory, so only work_bytes limits the size.
func (r repository) writeArchive(ctx context.Context, w io.Writer, solved bool) error {
	return r.archive(ctx, w, solved, "", "")
}

func (r repository) writeAnswer(ctx context.Context, w io.Writer, check, answer string) error {
	if r.restoreSize == 0 {
		size, err := archiveSize(r.checks)
		if err != nil {
			return err
		}
		r.restoreSize = size
	}
	return r.archive(ctx, w, false, check, answer)
}

func (r repository) archive(ctx context.Context, w io.Writer, solved bool, check, answer string) error {
	content, err := openBlobs(ctx, r.path)
	if err != nil {
		return err
	}
	defer content.close()
	tw := tar.NewWriter(w)
	for _, dir := range []string{"home/", "tmp/", "tree/"} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir, Mode: 0o755, Format: tar.FormatGNU}); err != nil {
			return err
		}
	}
	if r.restoreSize > 0 {
		checks := "restore.tar"
		if check != "" {
			checks = "checks.tar"
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: checks, Mode: 0o600, Size: r.restoreSize, Format: tar.FormatGNU}); err != nil {
			return err
		}
		inner := tar.NewWriter(tw)
		if err := writeFiles(inner, "", r.checks, content.copy); err != nil {
			return err
		}
		if err := inner.Close(); err != nil {
			return err
		}
	}
	prefix := "tree/"
	var files []treeFile
	if check == "" {
		files = r.files(solved)
	} else {
		// The patch sees only base edit files. The other base files stay
		// in the test tree, and the checks are restored after the change.
		rest := maps.Clone(r.base.files)
		for _, f := range r.checks {
			delete(rest, f.path)
		}
		for _, edit := range r.edits {
			if f, ok := rest[edit.path]; ok && check != "function" {
				files = append(files, f)
			}
			delete(rest, edit.path)
		}
		if check != "function" {
			prefix = "editable/"
			if err := tw.WriteHeader(&tar.Header{Name: prefix, Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
				return err
			}
		}
		if err := writeFiles(tw, "tree/", slices.Collect(maps.Values(rest)), content.copy); err != nil {
			return err
		}
		name, mode := "answer", int64(0600)
		if check == "function" {
			name = "tree/" + r.edits[0].path
			mode = 0644
			if r.base.files[r.edits[0].path].mode == "100755" {
				mode = 0755
			}
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(answer)), Format: tar.FormatGNU}); err != nil {
			return err
		}
		if _, err := io.WriteString(tw, answer); err != nil {
			return err
		}
	}
	if err := writeFiles(tw, prefix, files, content.copy); err != nil {
		return err
	}
	return tw.Close()
}

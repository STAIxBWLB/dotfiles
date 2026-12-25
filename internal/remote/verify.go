package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	osexec "os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
	"golang.org/x/text/unicode/norm"
)

// VerifyOptions is one `dot remote verify` request.
type VerifyOptions struct {
	// Path is the checkout whose commit is verified; empty means the checkout
	// the current directory belongs to.
	Path     string
	HostName string
	// Command is CMD. Empty means the matching remote.projects entry's verify.
	Command []string
	// Dirty verifies a throwaway commit of the working tree instead of HEAD.
	Dirty     bool
	Wait      time.Duration
	Ignore    admission.IgnoreSet
	IgnoreSrc string
	// IgnoreFrom splits Ignore by where each rule comes from.
	IgnoreFrom []IgnoreOrigin
	DryRun     bool
	Home       string
	Inputs     InputOptions
	Timing     *Timings
	Launch     LaunchOptions
}

// verifyAuthor names the throwaway commit --dirty writes, so it needs no git
// identity of its own and never looks like the person's work.
var verifyAuthor = []string{
	"GIT_AUTHOR_NAME=dot remote verify", "GIT_AUTHOR_EMAIL=dot-remote@localhost",
	"GIT_COMMITTER_NAME=dot remote verify", "GIT_COMMITTER_EMAIL=dot-remote@localhost",
}

// SnapshotCommit returns the commit verify sends: HEAD, or with dirty a commit
// object of the working tree as it is (tracked plus untracked-not-ignored
// files), with built-in excludes applied, whose parent is HEAD. The tree is
// staged in a throwaway index, so the checkout's own index is untouched, and
// commit-tree moves no ref.
func SnapshotCommit(ctx context.Context, checkout string, dirty bool) (string, error) {
	head, err := gitIn(ctx, checkout, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("%s has no commit to verify: %w", checkout, err)
	}
	if !dirty {
		return head, nil
	}
	files, err := dirtyInputs(ctx, checkout, head)
	if err != nil {
		return "", err
	}
	return files.commit(ctx, checkout)
}

type retainedBlob struct {
	path string
	oid  string
}

type dirtyInput struct {
	head     string
	files    []byte
	remove   []byte
	gitlinks []byte
	retained []retainedBlob
	policy   *inputPolicy
}

// Compute the exact staging list before opening the temporary index. Git's
// own listing still decides what is ignored, and HEAD supplies staged deletes.
func dirtyInputs(ctx context.Context, checkout, head string) (dirtyInput, error) {
	result := dirtyInput{head: head}
	headTree, err := gitInInput(ctx, checkout, nil, nil, "ls-tree", "-r", "-z", head)
	if err != nil {
		return result, err
	}
	index, err := gitInInput(ctx, checkout, nil, nil, "ls-files", "-t", "--cached", "-z")
	if err != nil {
		return result, err
	}
	listing, err := gitInInput(ctx, checkout, nil, nil, gitListArgs()...)
	if err != nil {
		return result, err
	}
	headLinks := make(map[string]bool)
	headBlobs := make(map[string]string)
	var headPaths []byte
	for record := range strings.SplitSeq(string(headTree), "\x00") {
		meta, rel, ok := strings.Cut(record, "\t")
		if ok {
			headPaths = append(headPaths, rel...)
			headPaths = append(headPaths, 0)
			_, kindAndOID, _ := strings.Cut(meta, " ")
			kind, oid, _ := strings.Cut(kindAndOID, " ")
			switch kind {
			case "commit":
				headLinks[rel] = true
			case "blob":
				headBlobs[rel] = oid
			}
		}
	}
	var tracked []byte
	skipWorktree := make(map[string]bool)
	for entry := range strings.SplitSeq(string(index), "\x00") {
		if len(entry) < 3 {
			continue
		}
		rel := entry[2:]
		tracked = append(tracked, rel...)
		tracked = append(tracked, 0)
		if entry[0] == 'S' {
			skipWorktree[rel] = true
		}
	}
	result.policy = newInputPolicy(checkout, nulUnion(tracked, headPaths))
	// Git reports untracked embedded repositories with a trailing slash.
	// Normalize the names before comparing the current listing with HEAD.
	var inputs []byte
	current := make(map[string]bool)
	var caseNames map[string]bool
	for listed := range strings.SplitSeq(string(listing), "\x00") {
		rel := strings.TrimSuffix(listed, "/")
		if rel != "" {
			current[rel] = true
			inputs = append(inputs, rel...)
			inputs = append(inputs, 0)
		}
	}
	for rel := range strings.SplitSeq(string(nulUnion(inputs, headPaths)), "\x00") {
		if rel == "" {
			continue
		}
		abs := filepath.Join(checkout, filepath.FromSlash(rel))
		remove := snapshotExcluded(rel) || (!result.policy.tracked[rel] && result.policy.taggedInput(rel)) ||
			blockedByNonDirectory(checkout, rel)
		if !remove {
			info, err := os.Lstat(abs)
			switch {
			case os.IsNotExist(err):
				if skipWorktree[rel] {
					if oid := headBlobs[rel]; oid != "" {
						result.retained = append(result.retained, retainedBlob{path: rel, oid: oid})
					}
					continue // Preserve an entry omitted by the sparse checkout.
				}
				remove = true
			case err != nil:
				return result, fmt.Errorf("cannot inspect dirty input %q; check the checkout permissions", rel)
			case !current[rel]:
				if caseNames == nil {
					caseNames = make(map[string]bool, len(current))
					for name := range current {
						caseNames[aliasKey(name)] = true
					}
				}
				if caseNames[aliasKey(rel)] {
					exact, err := matchesCheckoutSpelling(checkout, rel)
					if err != nil {
						return result, fmt.Errorf("cannot check the spelling of dirty input %q; check the checkout permissions: %w", rel, err)
					}
					remove = !exact
				}
			}
			if !remove && info.IsDir() {
				_, err := os.Lstat(filepath.Join(abs, ".git"))
				switch {
				case os.IsNotExist(err):
					if headLinks[rel] {
						continue // An uninitialized submodule keeps HEAD's gitlink.
					}
					remove = true
				case err != nil:
					return result, fmt.Errorf("cannot inspect the embedded repository %q; check the checkout permissions: %w", rel, err)
				default:
					if !result.policy.tracked[rel] && result.policy.taggedInput(rel+"/") {
						continue
					}
					oid, err := gitIn(ctx, abs, nil, "--git-dir=.git", "rev-parse", "--verify", "HEAD^{commit}")
					if err != nil {
						return result, fmt.Errorf("cannot snapshot embedded repository %q; check that it has a commit: %w", rel, err)
					}
					result.gitlinks = append(result.gitlinks, "160000 "+oid+"\t"+rel...)
					result.gitlinks = append(result.gitlinks, 0)
					continue
				}
			}
		}
		if remove {
			result.remove = append(result.remove, rel...)
			result.remove = append(result.remove, 0)
		} else {
			result.files = append(result.files, rel...)
			result.files = append(result.files, 0)
		}
	}
	return result, nil
}

// For a path reported only by HEAD, stat may find a differently spelled
// path on a case-insensitive filesystem. Check the real directory entries.
// aliasKey folds the spellings a case-insensitive, normalization-insensitive
// filesystem treats as one name: letter case, and NFC versus NFD (which
// Git keeps apart when core.precomposeunicode=false).
func aliasKey(name string) string {
	return strings.ToLower(norm.NFC.String(name))
}

func matchesCheckoutSpelling(checkout, rel string) (bool, error) {
	for _, component := range strings.Split(rel, "/") {
		entries, err := os.ReadDir(checkout)
		if err != nil {
			return false, err
		}
		found := false
		for _, entry := range entries {
			if entry.Name() == component {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
		checkout = filepath.Join(checkout, component)
	}
	return true, nil
}

func (files dirtyInput) countRetained(ctx context.Context, checkout string, budget *inputBudget) error {
	if budget.options.MaxBytes == 0 || len(files.retained) == 0 {
		return nil
	}
	var input strings.Builder
	for _, blob := range files.retained {
		input.WriteString(blob.oid)
		input.WriteByte('\n')
	}
	out, err := gitInInput(ctx, checkout, nil, []byte(input.String()), "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return fmt.Errorf("cannot estimate retained sparse files; check the local Git objects: %w", err)
	}
	sizes := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(sizes) != len(files.retained) {
		return fmt.Errorf("could not read all retained sparse file sizes; check the local Git objects")
	}
	for i, blob := range files.retained {
		size, err := strconv.ParseInt(sizes[i], 10, 64)
		if err != nil || size < 0 {
			return fmt.Errorf("cannot estimate retained sparse input %q; check the local Git objects", blob.path)
		}
		if err := budget.add(blob.path, size); err != nil {
			return err
		}
	}
	return nil
}

func (files dirtyInput) commit(ctx context.Context, checkout string) (string, error) {
	tmp, err := os.MkdirTemp("", "dot-remote-verify-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := append([]string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}, verifyAuthor...)
	if _, err := gitIn(ctx, checkout, env, "read-tree", files.head); err != nil {
		return "", err
	}
	if len(files.remove) > 0 {
		if _, err := gitInInput(ctx, checkout, env, files.remove, "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return "", err
		}
	}
	if len(files.files) > 0 {
		if _, err := gitInInput(ctx, checkout, env, files.files, "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
			return "", err
		}
	}
	if len(files.gitlinks) > 0 {
		if _, err := gitInInput(ctx, checkout, env, files.gitlinks, "update-index", "-z", "--index-info"); err != nil {
			return "", err
		}
	}
	tree, err := gitIn(ctx, checkout, env, "write-tree")
	if err != nil {
		return "", err
	}
	return gitIn(ctx, checkout, env, "commit-tree", tree, "-p", files.head, "-m", "dot remote verify: working tree")
}

// gitIn runs one git command in dir with extra environment and returns its
// trimmed stdout.
func gitIn(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	out, err := gitInInput(ctx, dir, env, nil, args...)
	return strings.TrimSpace(string(out)), err
}

// gitInInput preserves NUL-separated filenames byte for byte.
func gitInInput(ctx context.Context, dir string, env []string, input []byte, args ...string) ([]byte, error) {
	cmd := osexec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(append(os.Environ(), "LC_ALL=C", "LANG=C"), env...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// snapshotExcluded applies run's built-in patterns to every path component,
// including excluded parent directories and the env template exception.
func snapshotExcluded(rel string) bool {
	parts := strings.Split(rel, "/")
	for start := range parts {
		for end := start + 1; end <= len(parts); end++ {
			candidate := strings.Join(parts[start:end], "/")
			if candidate == envTemplateInclude {
				continue
			}
			for _, pattern := range builtinExcludes {
				if matched, _ := path.Match(pattern, candidate); matched {
					return true
				}
			}
		}
	}
	return false
}

var bareUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// BareName is the bare repository one checkout's commits go to: one per
// repository, shared by all its worktrees, named by the common dir's
// repository name plus a short hash of its absolute path.
func BareName(commonDir string) string {
	name := filepath.Base(commonDir)
	if name == ".git" {
		name = filepath.Base(filepath.Dir(commonDir))
	}
	sum := sha1.Sum([]byte(commonDir))
	return bareUnsafe.ReplaceAllString(name, "-") + "-" + hex.EncodeToString(sum[:])[:8]
}

// VerifyRef is the ref one verify run pushes its commit to, and deletes after
// the job. It is unique per run: two machines verifying the same path share a
// mirror key, and a shared ref could be replaced between this run's push and
// its container's fetch, so the container would test the other commit.
func VerifyRef(rel, sha, nonce string) string {
	return "refs/verify/" + MirrorKey(rel) + "/" + shortSHA(sha) + "-" + nonce
}

// verifyNonce is the random part of one run's ref.
func verifyNonce() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// VerifyContainer is the container a verify of one checkout runs in.
func (h Host) VerifyContainer(rel string) string { return h.Prefix + "-verify-" + MirrorKey(rel) }

// baseRef is the base sent beside the commit: the local ref it reads and the
// branch it becomes in the bare repo. Empty when the checkout has none.
type baseRef struct {
	Local  string // a full local ref, e.g. refs/remotes/origin/main
	Branch string // e.g. main
}

// resolveBase turns the configured base (or the remote default branch) into a
// ref the push can send. A configured base that does not resolve is an error;
// a missing default is not, since a repo without a remote has none.
func resolveBase(ctx context.Context, checkout, configured string) (baseRef, error) {
	name := configured
	if name == "" {
		head, err := gitIn(ctx, checkout, nil, "symbolic-ref", "-q", "refs/remotes/origin/HEAD")
		if err == nil && head != "" {
			name = head
		} else if _, err := gitIn(ctx, checkout, nil, "rev-parse", "-q", "--verify", "refs/remotes/origin/main"); err == nil {
			name = "refs/remotes/origin/main"
		} else {
			return baseRef{}, nil
		}
	}
	full, err := gitIn(ctx, checkout, nil, "rev-parse", "--symbolic-full-name", name)
	if err != nil || full == "" {
		return baseRef{}, fmt.Errorf("the verify base %q does not name a branch in %s (remote.projects.<path>.base)", name, checkout)
	}
	var branch string
	switch {
	case strings.HasPrefix(full, "refs/remotes/"):
		rest := strings.TrimPrefix(full, "refs/remotes/")
		if _, b, ok := strings.Cut(rest, "/"); ok {
			branch = b
		}
	case strings.HasPrefix(full, "refs/heads/"):
		branch = strings.TrimPrefix(full, "refs/heads/")
	}
	if branch == "" || branch == "HEAD" {
		return baseRef{}, fmt.Errorf("the verify base %q is not a branch (%s)", name, full)
	}
	return baseRef{Local: full, Branch: branch}, nil
}

// verifyCheckout is the script the container runs as root: it makes a fresh
// checkout owned by the host user's UID and GID ($U/$G, set from the host), with
// the base branch fetched beside the target, then drops to that user with no
// capabilities and runs CMD there.
func verifyCheckout(ref string, base baseRef, command []string) string {
	return `mkdir -p /v && chown "$U:$G" /v && home=$(getent passwd "$U" | cut -d: -f6); ` +
		`exec setpriv --reuid="$U" --regid="$G" --init-groups --inh-caps=-all ` +
		`env HOME="${home:-/tmp}" PATH="$PATH" bash -c ` + ShellQuote(verifyInner(ref, base, command))
}

// verifyInner is the unprivileged part: the fresh checkout, then CMD.
func verifyInner(ref string, base baseRef, command []string) string {
	// Every refspec is one quoted word: a branch name may hold ';' or '$(',
	// which git accepts, and this script is handed to a shell.
	fetch := "git fetch -q origin " + ShellQuote("+"+ref+":refs/verify/target")
	if base.Branch != "" {
		fetch = "git fetch -q origin " + ShellQuote("+"+VerifyBaseRef(ref)+":refs/remotes/origin/"+base.Branch) +
			" " + ShellQuote("+"+ref+":refs/verify/target")
	}
	return "git init -q /v/r && cd /v/r && git remote add origin /git/repo.git && " + fetch +
		" && git checkout -q --detach refs/verify/target && " + CommandScript(command)
}

// VerifyCommand is the remote shell command a verify sends: the host user's
// ids, then the container with the bare repo mounted read-only.
func VerifyCommand(h Host, container, bare, ref string, base baseRef, command []string) string {
	return verifyCommand(h, container, bare, ref, base, command, "", artifactMountSpec{}, "")
}

func verifyCommand(h Host, container, bare, ref string, base baseRef, command []string, owner string, artifacts artifactMountSpec, platform string) string {
	argv := []string{"--init", "--user", "0", "-i", "--name", container}
	if owner != "" {
		argv = append(argv, "--label", "net.staix.dot.remote-owner="+owner)
	}
	if h.CPUs > 0 {
		argv = append(argv, "--cpus", fmt.Sprint(h.CPUs))
	}
	argv = appendLaunchPlatform(argv, platform)
	argv = append(argv, "--memory", h.Memory)
	for _, cache := range h.Caches {
		argv = append(argv, "-v", h.Volume(cache.Name)+":"+cache.Target)
	}
	for _, pair := range h.EnvPairs() {
		argv = append(argv, "-e", pair.Key+"="+pair.Value)
	}
	argv = artifacts.environment(argv)
	argv = append(argv, h.Image(), "bash", "-c", verifyCheckout(ref, base, command))
	mount := `-v "$HOME"/` + ShellQuote(path.Join(h.GitRoot, bare)) + ":/git/repo.git:ro" + artifacts.mount()
	return `U=$(id -u) G=$(id -g); ` + h.Runtime + ` run --rm -e U="$U" -e G="$G" ` + mount + " " + ShellJoin(argv)
}

// bareInitScript creates the owner-only bare repo tree and the repo, once.
func bareInitScript(h Host, bare string) string {
	root, repo := ShellQuote(h.GitRoot), ShellQuote(path.Join(h.GitRoot, bare))
	return `cd "$HOME" && mkdir -p ` + root + ` && chmod 700 ` + root +
		` && { test -d ` + repo + ` || git init -q --bare ` + repo + `; }`
}

// Verify pushes the checkout's exact commit to an owner-only bare repo on the
// host, checks it out fresh in a container beside the base branch and runs CMD
// there. The ref is deleted afterwards on every path that pushed it.
func (d Deps) Verify(ctx context.Context, cfg Config, opts VerifyOptions) (result error) {
	timing := opts.Timing
	attempt := startLaunch("verify", opts.Launch)
	defer func() { attempt.finish(ctx, d, result) }()
	if !opts.Dirty && opts.Inputs.used() {
		return fmt.Errorf("input budgeting and --artifact require verify --dirty; clean verify uses only HEAD")
	}
	checkout, err := d.checkoutPath(ctx, opts.Path)
	if err != nil {
		return err
	}
	pool := cfg.PoolHosts(opts.HostName, checkout)
	var h Host
	if len(pool) == 0 {
		h, err = cfg.HostFor(opts.HostName, checkout)
		if err != nil {
			return err
		}
	} else if err := poolIgnoreRefusal(opts.Ignore, opts.IgnoreSrc, opts.IgnoreFrom); err != nil {
		return err
	}
	if err := cfg.RefuseRoots(checkout, resolveExisting(opts.Home)); err != nil {
		return err
	}
	if err := d.refuseEvidenceSource(checkout); err != nil {
		return err
	}
	rel, err := cfg.Rel(checkout)
	if err != nil {
		return err
	}
	project, _ := cfg.Match(checkout)
	expect, err := readPlanExpectation(opts.Launch.Expect)
	if err != nil {
		return err
	}
	command := opts.Command
	if len(command) == 0 && project.Verify != "" {
		command = []string{project.Verify}
	}
	// Resolving a plan below already asks the host, so the record comes first.
	if !opts.DryRun {
		if err := attempt.correlate(d, opts.Launch.Correlate, command); err != nil {
			return err
		}
	}
	var candidate poolCandidate
	var bare string
	var base baseRef
	var plan LaunchPlan
	resolvePlan := func(h Host, image poolImage) (LaunchPlan, error) {
		settings := effectiveLaunchSettings(h, opts.Wait, opts.Ignore, opts.Inputs)
		settings.Dirty = opts.Dirty
		return d.resolveVerifyLaunch(ctx, h, image, checkout, base, opts.Launch.Version, settings)
	}
	if opts.Launch.Plan || expect.id != "" {
		if len(pool) > 0 && expect.id == "" {
			candidate, err = d.previewPool(ctx, cfg, pool, checkout, rel, true, opts.Launch.Plan, timing)
			if err != nil {
				return err
			}
			h = candidate.host
		}
		attempt.host(h)
		stop := timing.begin(phaseSnapshot)
		bare, base, err = verifyTarget(ctx, checkout, project.Base)
		stop()
		if err != nil {
			return err
		}
		if len(pool) > 0 && expect.id != "" {
			candidate, plan, err = d.resolvePoolPlan(ctx, cfg, pool, checkout, rel, true, timing, expect, resolvePlan)
			h = candidate.host
		} else {
			plan, err = resolvePlan(h, candidate.image)
		}
		if err != nil {
			return err
		}
		if opts.Launch.Plan {
			if candidate.State == "busy" {
				plan.Busy = candidate.Reason
			}
			return plan.write(d.out())
		}
		attempt.host(h)
		attempt.resolved(plan)
		if err := expect.compare(plan); err != nil {
			return err
		}
	}
	if len(command) == 0 {
		return fmt.Errorf("no verify command for %s: pass -- COMMAND, or set remote.projects.<path>.verify", checkout)
	}
	// A dry run previews without taking any leases. A plain execution
	// still takes its leases before resolving the Git base.
	if opts.DryRun {
		if len(pool) > 0 {
			candidate, err = d.previewPool(ctx, cfg, pool, checkout, rel, true, false, timing)
			if err != nil {
				return err
			}
			h = candidate.host
		}
		container := h.VerifyContainer(rel)
		if opts.Inputs.used() {
			stop := timing.begin(phaseListing)
			_, artifacts, budget, err := d.prepareDirtyInputs(ctx, cfg, checkout, opts.Inputs)
			stop()
			if err != nil {
				return err
			}
			artifacts.describe(d.out(), budget)
		}
		stop := timing.begin(phaseSnapshot)
		bare, base, err := verifyTarget(ctx, checkout, project.Base)
		stop()
		if err != nil {
			return err
		}
		ref := VerifyRef(rel, "<sha>", "<nonce>")
		ui.WriteDryRun(d.out(), fmt.Sprintf("push %s (%s) to %s:%s as %s", checkout, map[bool]string{true: "working tree", false: "HEAD"}[opts.Dirty], h.SSH, path.Join(h.GitRoot, bare), ref))
		if base.Branch != "" {
			ui.WriteDryRun(d.out(), fmt.Sprintf("send the base %s as %s", base.Local, base.Branch))
		}
		ui.WriteDryRun(d.out(), fmt.Sprintf("run in %s on %s", container, h.Name))
		// The argv stays one raw line: a report row would wrap it.
		_, _ = fmt.Fprintf(d.out(), "  %s\n", strings.Join(SSHArgv(h.SSH, VerifyCommand(h, container, bare, ref, base, command)), " "))
		return nil
	}
	admissionOptions := admitOptions{
		Scope: PathScope(checkout), Cwd: checkout, Wait: opts.Wait, Ignore: opts.Ignore, IgnoreSrc: opts.IgnoreSrc, IgnoreFrom: opts.IgnoreFrom,
		Busy: func(holder *admission.Lease) string { return pathBusyReason(checkout, holder) }, Timing: timing,
	}
	attempt.host(h)
	var leases *Leases
	if len(pool) > 0 {
		if expect.id != "" {
			planned := candidate
			admissionOptions.PlannedHost = &planned
		}
		candidate, leases, err = d.admitPool(ctx, cfg, pool, checkout, rel, true, admissionOptions)
		h = candidate.host
	} else {
		admissionOptions.Container = h.VerifyContainer(rel)
		leases, err = d.admit(ctx, h, admissionOptions)
	}
	if err != nil {
		return err
	}
	defer timing.release(leases)
	attempt.host(h)
	container := h.VerifyContainer(rel)
	var files dirtyInput
	var artifacts artifactSet
	if opts.Dirty {
		var budget inputBudget
		stop := timing.begin(phaseListing)
		files, artifacts, budget, err = d.prepareDirtyInputs(ctx, cfg, checkout, opts.Inputs)
		stop()
		if err != nil {
			return err
		}
		if opts.Inputs.MaxBytes > 0 {
			artifacts.describe(d.errOut(), budget)
		}
	}
	if plan.PlanID == "" {
		stop := timing.begin(phaseSnapshot)
		bare, base, err = verifyTarget(ctx, checkout, project.Base)
		stop()
		if err != nil {
			return err
		}
		if attempt != nil {
			plan = attempt.resolveBestEffort(resolvePlan(h, candidate.image))
		}
	}
	if plan.PlanID != "" {
		h.Ref = plan.imageRef()
	}
	stop := timing.begin(phaseReadiness)
	err = d.prepareContainer(ctx, h, container, PathScope(checkout), true)
	stop()
	if err != nil {
		return err
	}

	var sha string
	stop = timing.begin(phaseSnapshot)
	if opts.Dirty {
		sha, err = files.commit(ctx, checkout)
	} else {
		sha, err = SnapshotCommit(ctx, checkout, false)
	}
	stop()
	if err != nil {
		return err
	}
	artifactMount, cleanupArtifacts, err := d.stageArtifacts(ctx, h, checkout, artifacts, timing)
	if err != nil {
		return err
	}
	defer cleanupArtifacts()
	ref := VerifyRef(rel, sha, d.nonce())
	remoteCommand := verifyCommand(h, container, bare, ref, base, command, d.containerOwner(PathScope(checkout)), artifactMount, plan.Platform)
	stop = timing.begin(phaseReadiness)
	_, err = d.capture(ctx, SSHArgv(h.SSH, bareInitScript(h, bare)), nil)
	stop()
	if err != nil {
		return fmt.Errorf("creating the bare repo %s on %s: %w", path.Join(h.GitRoot, bare), h.Name, err)
	}
	refspecs := []string{"+" + sha + ":" + ref}
	if base.Branch != "" {
		source := base.Local
		if plan.BaseCommit != "" {
			source = plan.BaseCommit
		}
		refspecs = append(refspecs, "+"+source+":"+VerifyBaseRef(ref))
	}
	push := append([]string{"env", "GIT_SSH_COMMAND=ssh -o BatchMode=yes", "git", "-C", checkout, "push", "-q", "--no-verify",
		h.SSH + ":" + path.Join(h.GitRoot, bare)}, refspecs...)
	// From here the ref may be on the host, so every path deletes it.
	defer d.deleteVerifyRefs(ctx, h, bare, ref, base.Branch != "", timing)
	var pushOut, pushErr bytes.Buffer
	stop = timing.begin(phasePush)
	exit, sig, err := d.ex()(ctx, push, nil, &pushOut, &pushErr)
	stop()
	if sig != 0 {
		timing.markInterrupted()
		return &ExitCode{Code: 128 + int(sig), Err: fmt.Errorf("pushing %s to %s interrupted by signal %d", shortSHA(sha), h.Name, sig)}
	}
	if err != nil {
		return fmt.Errorf("pushing %s to %s: %w", shortSHA(sha), h.Name, err)
	}
	if exit != 0 {
		return fmt.Errorf("pushing %s to %s exited %d: %s; check ssh access and remote repository permissions, then retry `dot remote verify`", shortSHA(sha), h.Name, exit, tail(pushErr.String()))
	}
	what := ""
	if opts.Dirty {
		what = ", working tree"
	}
	if len(artifacts) != 0 {
		what += ", supplemental inputs"
	}
	fmt.Fprintf(d.errOut(), "dot remote: verifying %s at %s%s in %s on %s\n", rel, shortSHA(sha), what, container, h.Name)
	started := d.now()
	runErr := d.runTimedContainer(ctx, h, container, remoteCommand, timing, attempt, plan.Image, expect.id != "")
	fmt.Fprintf(d.errOut(), "dot remote: verify %s %s finished in %s\n", rel, shortSHA(sha), d.now().Sub(started).Round(time.Second))
	return runErr
}

func (d Deps) prepareDirtyInputs(ctx context.Context, cfg Config, checkout string, options InputOptions) (dirtyInput, artifactSet, inputBudget, error) {
	budget := inputBudget{options: options}
	head, err := gitIn(ctx, checkout, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return dirtyInput{}, nil, budget, fmt.Errorf("%s has no commit to verify: %w", checkout, err)
	}
	files, err := dirtyInputs(ctx, checkout, head)
	if err != nil {
		return files, nil, budget, err
	}
	if options.MaxBytes < 0 {
		return files, nil, budget, fmt.Errorf("--max-input-bytes must be zero for unlimited input or a positive byte count")
	}
	artifacts, err := files.policy.artifacts(&budget)
	if err != nil {
		return files, nil, budget, err
	}
	if err := d.checkExtraArtifactExcludes(ctx, cfg, "", checkout, artifacts); err != nil {
		return files, nil, budget, err
	}
	files.files = artifacts.omitFrom(files.files)
	if err := files.countRetained(ctx, checkout, &budget); err != nil {
		return files, nil, budget, err
	}
	if err := budget.countListing(checkout, files.files); err != nil {
		return files, nil, budget, err
	}
	return files, artifacts, budget, nil
}

// verifyTarget reads the bare repo name and the base a checkout's verify uses.
func verifyTarget(ctx context.Context, checkout, configuredBase string) (string, baseRef, error) {
	common, err := gitIn(ctx, checkout, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", baseRef{}, fmt.Errorf("%s is not a git checkout, and verify sends commits: %w", checkout, err)
	}
	base, err := resolveBase(ctx, checkout, configuredBase)
	if err != nil {
		return "", baseRef{}, err
	}
	return BareName(common) + ".git", base, nil
}

// VerifyBaseRef is the per-run ref the base branch is pushed to, beside the
// target: a shared refs/heads/<branch> could be replaced by another machine's
// verify between this run's push and its fetch.
func VerifyBaseRef(ref string) string { return ref + "-base" }

// deleteVerifyRefs removes this run's target ref and, when one was pushed, its
// base ref, reporting rather than hiding a failure. The context is detached: an
// interrupted verify still cleans up.
func (d Deps) deleteVerifyRefs(ctx context.Context, h Host, bare, ref string, withBase bool, timing *Timings) {
	defer timing.begin(phaseCleanup)()
	refs := []string{ref}
	if withBase {
		refs = append(refs, VerifyBaseRef(ref))
	}
	for _, r := range refs {
		if !d.deleteVerifyRef(ctx, h, bare, r) {
			timing.noteCleanup(1)
		}
	}
}

// deleteVerifyRef removes one pushed ref.
func (d Deps) deleteVerifyRef(ctx context.Context, h Host, bare, ref string) bool {
	script := `cd "$HOME" && git -C ` + ShellQuote(path.Join(h.GitRoot, bare)) + ` update-ref -d ` + ShellQuote(ref)
	if _, err := d.capture(context.WithoutCancel(ctx), SSHArgv(h.SSH, script), nil); err != nil {
		ui.WriteWarning(d.errOut(), fmt.Sprintf("remote: could not delete %s in %s on %s (%v); delete it with `%s`",
			ref, path.Join(h.GitRoot, bare), h.Name, err,
			sshCommand(h, `git -C "$HOME"/`+quotedWord(path.Join(h.GitRoot, bare))+" update-ref -d "+quotedWord(ref))))
		return false
	}
	return true
}

// nonce is this run's random ref suffix; Deps.Nonce fixes it in tests.
func (d Deps) nonce() string {
	if d.Nonce != nil {
		return d.Nonce()
	}
	return verifyNonce()
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

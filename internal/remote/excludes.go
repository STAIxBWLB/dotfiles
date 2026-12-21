package remote

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// builtinExcludes are never sent to a host, even when the local repository
// tracks them. They are the directories that only ever hold this machine's
// build products, the nested worktrees that hold whole other checkouts, and
// the secrets and agent runtime state that must not leave the laptop.
//
// A pattern without a slash matches at any depth, which is what every entry
// here wants: node_modules under a workspace package is the same directory as
// the one at the top.
var builtinExcludes = []string{
	// VCS metadata: the mirror is fed by git's own listing, never by a copy.
	".git",
	// Dependency and build directories.
	"node_modules",
	"target",
	"dist",
	".venv",
	"venv",
	".next",
	".turbo",
	"coverage",
	"test-results",
	// Nested worktrees hold another checkout of the same repository.
	".worktrees",
	".claude/worktrees",
	".qwen/worktrees",
	".codex/worktrees",
	// macOS noise.
	".DS_Store",
	// Secrets and agent runtime state.
	".env",
	".env.*",
	".dev.vars",
	"*.pem",
	"*.key",
	".vercel",
	".maru",
	".agenthub",
}

// envTemplateInclude is the one exception to the .env.* rule: a template with
// no values in it is what a container needs to be told about the variables a
// project expects.
const envTemplateInclude = ".env.example"

// BuiltinExcludes returns the never-sent patterns.
func BuiltinExcludes() []string { return append([]string(nil), builtinExcludes...) }

// Excludes is the built-in list plus the operator's extra entries. The extras
// only add: no configured entry can remove a built-in one.
func (c Config) Excludes() []string {
	return append(BuiltinExcludes(), c.extraExcludes()...)
}

func (c Config) extraExcludes() []string {
	var out []string
	for _, extra := range c.ExcludeExtra {
		extra = strings.TrimSpace(extra)
		if extra != "" {
			out = append(out, extra)
		}
	}
	return out
}

// ExcludeArgs renders the rsync filter arguments for a transfer: the env
// template include first, then one exclude per pattern.
func ExcludeArgs(excludes []string) []string {
	args := make([]string, 0, len(excludes)+1)
	args = append(args, "--include="+envTemplateInclude)
	for _, pattern := range excludes {
		args = append(args, "--exclude="+pattern)
	}
	return args
}

const cacheTagSignature = "Signature: 8a477f597d28d172789f06886806bc55"

type inputPolicy struct {
	root    string
	tagged  map[string]bool
	tracked map[string]bool
}

func newInputPolicy(root string, tracked []byte) *inputPolicy {
	p := &inputPolicy{root: root, tagged: make(map[string]bool), tracked: make(map[string]bool)}
	for rel := range strings.SplitSeq(string(tracked), "\x00") {
		if rel != "" {
			p.tracked[rel] = true
		}
	}
	return p
}

// taggedInput checks only ancestors of listed paths. It never scans a cache.
func (p *inputPolicy) taggedInput(rel string) bool {
	if !safeRelPath(strings.TrimSuffix(rel, "/")) {
		return false
	}
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		tagged, checked := p.tagged[dir]
		if !checked {
			tagged = validCacheTag(p.root, dir+"/CACHEDIR.TAG")
			p.tagged[dir] = tagged
		}
		if tagged {
			return true
		}
	}
	return false
}

func (p *inputPolicy) filterTagged(listing []byte) []byte {
	out := make([]byte, 0, len(listing))
	for rel := range strings.SplitSeq(string(listing), "\x00") {
		if rel != "" && (p.tracked[rel] || !p.taggedInput(rel)) {
			out = append(out, rel...)
			out = append(out, 0)
		}
	}
	return out
}

func validCacheTag(root, rel string) bool {
	f, err := openInput(root, rel)
	if err != nil {
		return false
	}
	defer f.Close()
	var signature [len(cacheTagSignature)]byte
	_, err = io.ReadFull(f, signature[:])
	return err == nil && bytes.Equal(signature[:], []byte(cacheTagSignature))
}

// Open each component relative to the already opened directory so a symlink
// swap cannot turn a selected artifact or cache marker into another file.
func openInput(root, rel string) (*os.File, error) {
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), rel)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("input %q must be a regular file", rel)
	}
	return f, nil
}

// InputOptions apply to a single run or dirty verify. A zero limit is unlimited.
type InputOptions struct {
	MaxBytes   int64
	AllowLarge bool
	Artifacts  []string
}

func (o InputOptions) used() bool { return o.MaxBytes != 0 || o.AllowLarge || len(o.Artifacts) != 0 }

type inputBudget struct {
	options InputOptions
	total   int64
}

func (b *inputBudget) add(rel string, size int64) error {
	if size < 0 || size > math.MaxInt64-b.total {
		return fmt.Errorf("estimated input bytes overflow at %q", rel)
	}
	b.total += size
	if b.options.MaxBytes > 0 && b.total > b.options.MaxBytes && !b.options.AllowLarge {
		return fmt.Errorf("estimated input exceeds --max-input-bytes (%d) at %q (%d bytes so far); reduce the inputs or pass --allow-large-input", b.options.MaxBytes, rel, b.total)
	}
	return nil
}

func (b *inputBudget) countListing(root string, listing []byte) error {
	if b.options.MaxBytes < 0 {
		return fmt.Errorf("--max-input-bytes must be zero for unlimited input or a positive byte count")
	}
	if b.options.MaxBytes == 0 {
		return nil
	}
	for rel := range strings.SplitSeq(string(listing), "\x00") {
		if rel == "" || blockedByNonDirectory(root, rel) {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cannot estimate input %q; check its permissions or remove it from the input set", rel)
		}
		if !info.IsDir() {
			if err := b.add(rel, info.Size()); err != nil {
				return err
			}
		}
	}
	return nil
}

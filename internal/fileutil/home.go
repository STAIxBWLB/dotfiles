package fileutil

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// HomeDirName returns a name for subsequent descriptor-relative operations.
// os.Root follows relative links inside the home. For an absolute directory
// link, re-anchor the existing prefix to the same root before doing any I/O.
func HomeDirName(root *os.Root, dir string) (string, error) {
	name, err := filepath.Rel(root.Name(), dir)
	if err != nil || !filepath.IsLocal(name) {
		return "", fmt.Errorf("%s is outside the selected home. Choose a directory inside %s", dir, root.Name())
	}
	if _, err := root.Stat(name); err == nil || errors.Is(err, os.ErrNotExist) {
		return name, nil
	}

	home, err := filepath.Abs(root.Name())
	if err == nil {
		home, err = filepath.EvalSymlinks(home)
	}
	if err != nil {
		return "", fmt.Errorf("resolve home %s: %w. Check the selected home and its permissions", root.Name(), err)
	}
	// A parent may exist before the directory itself does.
	for prefix := name; prefix != "."; prefix = filepath.Dir(prefix) {
		real, err := filepath.EvalSymlinks(filepath.Join(home, prefix))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			rel, err := filepath.Rel(home, real)
			if err == nil && filepath.IsLocal(rel) {
				tail, err := filepath.Rel(prefix, name)
				if err == nil {
					return filepath.Join(rel, tail), nil
				}
			}
		}
		break
	}
	return "", fmt.Errorf("cannot resolve %s inside the selected home. Check permissions and replace escaping links with in-home directories", dir)
}

func homeFileName(root *os.Root, path string) (string, error) {
	dir, err := HomeDirName(root, filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("checking %s: %w", path, err)
	}
	return filepath.Join(dir, filepath.Base(path)), nil
}

func checkHomeFile(info os.FileInfo, path string) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Nlink != 1 {
		return fmt.Errorf("%s must be a regular file with one link inside the selected home. Move it aside or replace it with a separate regular file and retry", path)
	}
	return nil
}

// ValidateHomeFile checks the leaf without following it. Check and Apply
// preflight every target before creating any directories.
func ValidateHomeFile(root *os.Root, path string) error {
	name, err := homeFileName(root, path)
	if err != nil {
		return err
	}
	_, err = homeFileInfo(root, name, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func homeFileInfo(root *os.Root, name, path string) (os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("checking %s: %w. Check permissions and links inside the selected home", path, err)
	}
	return info, checkHomeFile(info, path)
}

// os.Root can follow relative links within the home. Verify the descriptor
// against the leaf as well, before reading or truncating. Nonblocking open
// avoids waiting on a FIFO substituted between the two checks.
func openChecked(root *os.Root, name, path string, expected os.FileInfo, flags int) (*os.File, error) {
	f, err := root.OpenFile(name, flags|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w. Check file permissions and links inside the selected home", path, err)
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(expected, current) {
		_ = f.Close()
		return nil, fmt.Errorf("%s changed during apply. Check the file and retry", path)
	}
	if err := checkHomeFile(current, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// ReadHomeFile reads a single-link regular file under the selected home.
func ReadHomeFile(root *os.Root, path string) ([]byte, error) {
	name, err := homeFileName(root, path)
	if err != nil {
		return nil, err
	}
	info, err := homeFileInfo(root, name, path)
	if err != nil {
		return nil, err
	}
	f, err := openChecked(root, name, path, info, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w. Check file permissions and retry", path, err)
	}
	return data, nil
}

// HomeWrite reports what EnsureHomeFile did.
type HomeWrite struct {
	Changed    bool   // dot wrote the file
	Left       bool   // an existing file dot does not own was left alone
	BackupPath string // copy taken of the replaced file, empty when none was taken
}

// tempPrefix names the temporary file dot writes before renaming it over the
// target.
const tempPrefix = ".dot-write-"

// renameHomeFile renames within the home. It is a variable so tests can drive
// the boundary where the temporary file becomes the target.
var renameHomeFile = func(root *os.Root, oldName, newName string) error {
	return root.Rename(oldName, newName)
}

// linkHomeFile publishes a new file under a name that must still be free. A
// hard link is the rename that keeps the base's O_CREATE|O_EXCL guarantee: it
// fails when the name exists instead of replacing it. It is a variable so tests
// can drive the same boundary.
var linkHomeFile = func(root *os.Root, oldName, newName string) error {
	return root.Link(oldName, newName)
}

// chownHomeFile sets the owner dot carries onto a replacement. Only a
// privileged process can change a file's owner, so the unprivileged case is a
// no-op; tests pin the uid and gid dot asks for instead.
var chownHomeFile = func(root *os.Root, name string, uid, gid int) error {
	return root.Chown(name, uid, gid)
}

// createHomeTemp reserves a temporary file in name's directory. os.Root has no
// CreateTemp, so the name carries the process id and is reserved with O_EXCL.
func createHomeTemp(root *os.Root, name string, mode os.FileMode) (string, *os.File, error) {
	dir, base := filepath.Split(name)
	for attempt := 0; attempt < 100; attempt++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s%s.%d.%d", tempPrefix, base, os.Getpid(), attempt))
		f, err := root.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		return candidate, f, nil
	}
	return "", nil, fmt.Errorf("no free temporary name beside %s", name)
}

// unchangedHomeFile proves name still denotes the file whose bytes were read,
// so a destination replaced after the check is refused instead of replaced.
// expected is nil for a file dot is creating, which must still be absent.
func unchangedHomeFile(root *os.Root, name, path string, expected os.FileInfo) error {
	current, err := root.Lstat(name)
	switch {
	case expected == nil && errors.Is(err, os.ErrNotExist):
		return nil
	case expected == nil:
		return fmt.Errorf("%s appeared during apply. Check the file and retry", path)
	case err != nil:
		return fmt.Errorf("checking %s: %w. Check file permissions and retry", path, err)
	case !os.SameFile(expected, current):
		return fmt.Errorf("%s changed during apply. Check the file and retry", path)
	}
	return nil
}

// carryHomeOwner copies the replaced file's owner onto its replacement. A
// rename replaces the inode, so an apply run as an administrator over another
// user's home would otherwise leave the file owned by whoever ran dot, and a
// restrictive mode would lock the target user out of it. An owner dot cannot
// carry stops the replacement before it lands: a file that changed hands
// silently is worse than one left as its owner wrote it. An unprivileged caller
// owns the file it writes, so the chown it makes changes nothing and succeeds.
func carryHomeOwner(root *os.Root, name string, replaced os.FileInfo) error {
	if replaced == nil {
		return nil
	}
	st, ok := replaced.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return chownHomeFile(root, name, int(st.Uid), int(st.Gid))
}

// replaceHomeFile writes content beside name and renames it over name, so a
// reader of the target sees either the old file or the new one and never a
// partly written file.
func replaceHomeFile(root *os.Root, name, path string, content []byte, perm os.FileMode, expected os.FileInfo) error {
	// A new file keeps the mode the kernel gives it after applying umask.
	// Stage replacements privately, then restore the existing permissions.
	mode := perm
	if expected != nil {
		mode = 0o600
	}
	tmpName, tmp, err := createHomeTemp(root, name, mode)
	if err != nil {
		return fmt.Errorf("creating a temporary file beside %s: %w. Check write permission on its directory, then re-run the same dot apply command", path, err)
	}
	written, err := tmp.Write(content)
	if err == nil && written != len(content) {
		err = io.ErrShortWrite
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil && expected != nil {
		err = root.Chmod(tmpName, expected.Mode().Perm())
	}
	if err == nil {
		if chownErr := carryHomeOwner(root, tmpName, expected); chownErr != nil {
			_ = root.Remove(tmpName)
			return fmt.Errorf("carrying the owner of %s onto its replacement: %w. Run the same dot apply command as the file's owner, then retry", path, chownErr)
		}
	}
	if err == nil {
		err = unchangedHomeFile(root, name, path, expected)
	}
	if err == nil && expected == nil {
		err = publishNewHomeFile(root, tmpName, name, path)
		if err != nil {
			var leftover *leftoverTempNameError
			if errors.As(err, &leftover) {
				// The publish reported on itself: the target holds the content and
				// only its temporary name is left, which the "replacing …" wrap
				// below would deny.
				return err
			}
		}
	}
	if err == nil && expected != nil {
		// ponytail: known ceiling. See docs/CEILINGS.md (replacing a home file keeps a check-then-rename window).
		err = renameHomeFile(root, tmpName, name)
	}
	if err != nil {
		// Only the name this call reserved is removed; another process's
		// file in the same directory is not dot's to delete.
		_ = root.Remove(tmpName)
		return fmt.Errorf("replacing %s: %w. Check free space and write permission on its directory, then re-run the same dot apply command", path, err)
	}
	return nil
}

// publishNewHomeFile gives a file dot is creating its final name. The name was
// free when dot checked it, but another process may have taken it since, and a
// link refuses that target where a rename would replace it, keeping the
// O_CREATE|O_EXCL guarantee of the former direct creation. The link keeps the
// written inode, so the temporary name is dropped to leave one link.
func publishNewHomeFile(root *os.Root, tmpName, name, path string) error {
	if err := linkHomeFile(root, tmpName, name); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s appeared during apply. Check the file and retry", path)
		}
		return err
	}
	// The link published the requested file, so a removal that fails leaves an
	// extra name beside it, not an unwritten target. checkHomeFile accepts only
	// a file with one link, so that leftover is what later runs refuse until it
	// is deleted, and the failure names it.
	if err := root.Remove(tmpName); err != nil {
		return &leftoverTempNameError{target: path, temp: filepath.Join(root.Name(), tmpName), err: err}
	}
	return nil
}

// leftoverTempNameError reports a home file that reached its final name while
// the temporary name dot wrote it under stayed behind.
type leftoverTempNameError struct {
	target string
	temp   string
	err    error
}

func (e *leftoverTempNameError) Error() string {
	return fmt.Sprintf("%s holds the requested content, but its temporary name %s was left behind: %v. Delete that temporary file so later runs accept %s again", e.target, e.temp, e.err, e.target)
}

func (e *leftoverTempNameError) Unwrap() error { return e.err }

// EnsureHomeFile keeps the original descriptor live through backup and
// replacement so a different file cannot reuse its identity during the check.
// owns, when set, decides whether an existing file may be replaced at all; a
// file it rejects is reported as left alone instead.
func EnsureHomeFile(runner *exec.Runner, root *os.Root, path string, content []byte, perm os.FileMode, owns func(old, content []byte) bool) (HomeWrite, error) {
	name, err := homeFileName(root, path)
	if err != nil {
		return HomeWrite{}, err
	}
	old, err := homeFileInfo(root, name, path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return HomeWrite{}, err
	}
	var backupPath string
	if old != nil {
		source, err := openChecked(root, name, path, old, os.O_RDONLY)
		if err != nil {
			return HomeWrite{}, err
		}
		defer source.Close()
		data, err := io.ReadAll(source)
		if err != nil {
			return HomeWrite{}, fmt.Errorf("reading %s: %w. Check file permissions and retry", path, err)
		}
		// An unchanged file is reported before any write access is needed.
		if bytes.Equal(data, content) {
			return HomeWrite{}, nil
		}
		if owns != nil && !owns(data, content) {
			return HomeWrite{Left: true}, nil
		}
		// The rename itself needs only the directory, so the replacement also
		// checks the target's write permission, and does it before taking a
		// backup copy that would otherwise be discarded.
		target, err := openChecked(root, name, path, old, os.O_WRONLY)
		if err != nil {
			return HomeWrite{}, fmt.Errorf("%s: dot cannot replace this file, so check its owner and write permission, then re-run the same dot apply command: %w", path, err)
		}
		_ = target.Close()
		backupPath, err = backupFromCopy(runner, root.Name(), path, root, func(string) ([]byte, error) { return data, nil })
		if err != nil {
			return HomeWrite{}, &BackupError{Path: path, Dir: filepath.Join(root.Name(), backupDir), Err: err}
		}
	}
	if runner.DryRun {
		return HomeWrite{Changed: true}, nil
	}
	runner.Logger.Info("write file", "path", path, "size", len(content))
	if err := replaceHomeFile(root, name, path, content, perm, old); err != nil {
		return HomeWrite{}, err
	}
	return HomeWrite{Changed: true, BackupPath: backupPath}, nil
}

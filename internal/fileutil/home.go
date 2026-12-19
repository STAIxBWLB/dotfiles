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
	Changed bool // dot wrote the file
	Left    bool // an existing file dot does not own was left alone
}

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
		if bytes.Equal(data, content) {
			return HomeWrite{}, nil
		}
		if owns != nil && !owns(data, content) {
			return HomeWrite{Left: true}, nil
		}
		if err := backupFrom(runner, root.Name(), path, root, func(string) ([]byte, error) { return data, nil }); err != nil {
			return HomeWrite{}, fmt.Errorf("backing up %s: %w. Check the backup directory and its permissions under %s", path, err, root.Name())
		}
	}
	if runner.DryRun {
		return HomeWrite{Changed: true}, nil
	}
	runner.Logger.Info("write file", "path", path, "size", len(content))
	var f *os.File
	if old == nil {
		f, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			return HomeWrite{}, fmt.Errorf("creating %s: %w. Check write permissions and links inside the selected home", path, err)
		}
	} else {
		f, err = openChecked(root, name, path, old, os.O_WRONLY)
		if err != nil {
			return HomeWrite{}, err
		}
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return HomeWrite{}, fmt.Errorf("truncating %s: %w. Check write permissions and retry", path, err)
		}
	}
	_, err = f.Write(content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return HomeWrite{}, fmt.Errorf("writing %s: %w. Check free space and permissions, then retry", path, err)
	}
	return HomeWrite{Changed: true}, nil
}

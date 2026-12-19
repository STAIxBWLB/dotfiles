//go:build darwin || linux

package fileutil

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A second directory taking the selected home's name must receive neither
// the file nor its backup. Both belong to the home we actually opened.
func TestConfineBackupToOpenedHome(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	moved := filepath.Join(parent, "moved")
	create := func(body string) {
		t.Helper()
		if err := os.Mkdir(home, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "file"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	create("checked")
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(home, moved); err != nil {
		t.Fatal(err)
	}
	create("other")
	runner, _ := runnerWithLog()
	written, err := EnsureHomeFile(runner, root, filepath.Join(home, "file"), []byte("updated"), 0644, nil)
	if err != nil || !written.Changed {
		t.Fatalf("write to opened home = %+v, %v", written, err)
	}
	assertNoBackupDir(t, "replacement", home)
	for file, want := range map[string]string{
		filepath.Join(home, "file"):  "other",
		filepath.Join(moved, "file"): "updated",
		onlyBackup(t, moved):         "checked",
	} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want {
			t.Errorf("read %s = %q, %v, want %q", file, got, err, want)
		}
	}
}

// Replacing a home file renames a new inode over the target, so the owner has
// to be carried across explicitly: `dot apply --home <another user's home>` run
// by an administrator would otherwise leave the file owned by whoever ran dot,
// and a restrictive mode would lock the target user out of it. Only root can
// change a file's owner, so the call is pinned rather than its effect: the uid
// and gid dot passes must be the replaced file's, not the caller's.
func TestHomeReplacementCarriesTheReplacedOwner(t *testing.T) {
	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatalf("opening the home: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })

	path := filepath.Join(home, ".bunfig.toml")
	if err := os.WriteFile(path, []byte("# stale\n"), 0o600); err != nil {
		t.Fatalf("writing the stale bunfig: %v", err)
	}
	// A group the caller belongs to but does not run under separates the
	// replaced file's owner from the caller's own without needing root, so an
	// implementation that chowns to the caller stays red.
	if gid, ok := otherGroup(); ok {
		if err := os.Chown(path, -1, gid); err != nil {
			t.Fatalf("setting the stale bunfig's group to %d: %v", gid, err)
		}
	}
	replaced, err := root.Lstat(".bunfig.toml")
	if err != nil {
		t.Fatalf("stat of the stale bunfig: %v", err)
	}
	want, ok := replaced.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("the stale bunfig carries no unix owner: %T", replaced.Sys())
	}

	type owner struct{ uid, gid int }
	var got []owner
	previous := chownHomeFile
	chownHomeFile = func(_ *os.Root, name string, uid, gid int) error {
		if !strings.HasPrefix(filepath.Base(name), tempPrefix) {
			t.Errorf("chown target %q is not the temporary file beside the target", name)
		}
		got = append(got, owner{uid: uid, gid: gid})
		return nil
	}
	t.Cleanup(func() { chownHomeFile = previous })

	runner, _ := runnerWithLog()
	if _, err := EnsureHomeFile(runner, root, path, []byte("# Managed by dotfiles-v2\n"), 0o644, nil); err != nil {
		t.Fatalf("replacing the bunfig: %v", err)
	}

	wantOwner := owner{uid: int(want.Uid), gid: int(want.Gid)}
	if len(got) != 1 || got[0] != wantOwner {
		t.Errorf("the replacement carried %v, want exactly one chown to %v (the replaced file's owner); a rename replaces the inode, so the owner is lost without it", got, wantOwner)
	}
}

// otherGroup returns a group the caller belongs to but does not run under.
func otherGroup() (int, bool) {
	groups, err := syscall.Getgroups()
	if err != nil {
		return 0, false
	}
	for _, gid := range groups {
		if gid != syscall.Getegid() {
			return gid, true
		}
	}
	return 0, false
}

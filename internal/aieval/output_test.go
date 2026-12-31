package aieval

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/text/unicode/norm"
)

// A mount can give a directory of the state a second path, whose parents are
// not those of the state. The test cannot mount, so it passes the parents.
func TestDirectoryOfTheStateByAnotherPath(t *testing.T) {
	root := t.TempDir()
	runs := filepath.Join(root, "eval", acceptedSet)
	if err := os.MkdirAll(runs, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{root: true, runs: true, t.TempDir(): false} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if held, problem := searchState(root, []os.FileInfo{info}); held != want || problem != "" {
			t.Errorf("%s: %v %q", path, held, problem)
		}
	}
}

// Links above the state directory, and that directory itself as a link, are
// followed. A link to a file inside it leads to no directory.
func TestOutputWithLinksToTheState(t *testing.T) {
	for _, step := range []string{".local", ".local/share", ".local/share/dotfiles", stateDir} {
		home, moved := t.TempDir(), t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, filepath.Dir(step)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, filepath.Join(home, step)); err != nil {
			t.Fatal(err)
		}
		store := NewStore(home)
		if err := os.MkdirAll(store.setPath(false), 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(home, "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(file, filepath.Join(home, stateDir, "models.json")); err != nil {
			t.Fatal(err)
		}
		real, err := filepath.EvalSymlinks(store.setPath(false))
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{real, store.setPath(false)} {
			if err := store.CheckOutput(filepath.Join(dir, "copy.json"), "copy"); err == nil || !strings.Contains(err.Error(), "is inside the AI state directory") {
				t.Errorf("%s is a link, output in %s: %v", step, dir, err)
			}
		}
		if err := store.CheckOutput(filepath.Join(t.TempDir(), "copy.json"), "copy"); err != nil {
			t.Errorf("%s is a link, output outside: %v", step, err)
		}
	}
}

// Following a link to a directory could lead through more links, so each one
// inside the state directory is refused by name, whatever the output path is.
// An output path inside the state directory is refused as such.
func TestOutputWithALinkToADirectoryInTheState(t *testing.T) {
	for _, step := range []string{"eval", "eval/accepted", "eval/quarantine", "eval/journal", "archive", "gateway/backups/old"} {
		home, first, second := t.TempDir(), t.TempDir(), t.TempDir()
		link := filepath.Join(home, stateDir, step)
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(first, link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(second, filepath.Join(first, "next")); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{first, second, t.TempDir()} {
			err := NewStore(home).CheckOutput(filepath.Join(dir, "copy.json"), "copy")
			if err == nil || !strings.Contains(err.Error(), `"`+stateDir+"/"+step+`" in the home is a symbolic link to a directory`) || !strings.Contains(err.Error(), "Replace the link") || strings.Contains(err.Error(), home) {
				t.Errorf("%s is a link, output in %s: %v", step, dir, err)
			}
		}
		if step == "archive" {
			if err := NewStore(home).CheckOutput(filepath.Join(home, stateDir, "copy.json"), "copy"); err == nil || !strings.Contains(err.Error(), "is inside the AI state directory") {
				t.Errorf("an output beside the link: %v", err)
			}
		}
	}
}

// A file system can take two spellings of a missing name for one name.
func TestOutputTakesThePlaceOfAMissingStepInAnotherSpelling(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{".local", ".LOCAL", ".Local"} {
		if err := NewStore(home).CheckOutput(filepath.Join(home, name), "copy"); err == nil || !strings.Contains(err.Error(), "takes the place") {
			t.Errorf("%s: %v", name, err)
		}
	}
	composed, decomposed := norm.NFC.String("café"), norm.NFD.String("café")
	for _, pair := range [][2]string{{composed, decomposed}, {composed, strings.ToUpper(decomposed)}, {"straße", "STRASSE"}} {
		if foldName(pair[0]) != foldName(pair[1]) {
			t.Errorf("%+q and %+q can be one name", pair[0], pair[1])
		}
	}
	if foldName("cafe") == foldName(composed) {
		t.Error("an accent makes another name")
	}
}

// Another process can create the directories between this check and the write,
// so a path without a parent directory is refused at once.
func TestOutputInAStoreThatDoesNotExistYet(t *testing.T) {
	root := t.TempDir()
	home, link := filepath.Join(root, "home"), filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	store := NewStore(home)
	state := filepath.Dir(store.dir)
	inside := []string{
		filepath.Join(state, "promotions.json"),
		filepath.Join(store.setPath(false), "copy.json"),
		strings.Replace(filepath.Join(state, "promotions.json"), root, link, 1),
		link + "/../" + filepath.Base(root) + "/home/.LOCAL/share/dotfiles/ai/promotions.json",
		filepath.Dir(state), // the place of a directory that leads to it
	}
	if err := store.CheckOutput(filepath.Join(root, "copy.json"), "copy"); err == nil || !strings.Contains(err.Error(), "the home is missing") || !strings.Contains(err.Error(), "--home") {
		t.Errorf("a missing home: %v", err)
	}
	for _, made := range []string{home, filepath.Dir(state), state, store.setPath(false)} {
		if err := os.MkdirAll(made, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, path := range inside {
			if store.CheckOutput(path, "copy") == nil {
				t.Errorf("%s would be in the store or take its place", path)
			}
		}
		if path := filepath.Join(root, "copy.json"); store.CheckOutput(path, "copy") != nil {
			t.Errorf("%s is outside the store", path)
		}
	}
	if err := store.CheckOutput(filepath.Join(root, "missing", "copy.json"), "copy"); err == nil || !strings.Contains(err.Error(), "parent directory is missing") || !strings.Contains(err.Error(), "Create the directory") {
		t.Errorf("a missing parent: %v", err)
	}
}

// Where the state will be is unknown while a step to it cannot be followed, so
// every path is refused, and the refusal names the step.
func TestOutputWithAStepThatCannotBeFollowed(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "copy.json")
	deep := strings.Repeat("/a", 36)
	for name, target := range map[string]string{
		"absolute": filepath.Join(root, "new-home"), "relative": "new-home", "dotdot": "staging/../home", "self": "self", "file": "plain",
	} {
		if err := os.WriteFile(filepath.Join(root, "plain"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, "home"), 0o700); err != nil && !os.IsExist(err) {
			t.Fatal(err)
		}
		link := filepath.Join(root, name)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		for _, home := range []string{link, link + deep} {
			for _, path := range []string{output, filepath.Join(root, "new-home"), filepath.Join(root, "staging")} {
				if err := NewStore(home).CheckOutput(path, "copy"); err == nil || !strings.Contains(err.Error(), "the home is missing, is not a directory") || strings.Contains(err.Error(), root) {
					t.Errorf("home %s, output %s: %v", name, path, err)
				}
			}
		}
	}
	if err := NewStore("relative").CheckOutput(output, "copy"); err == nil || !strings.Contains(err.Error(), "not an absolute path") {
		t.Errorf("a relative home: %v", err)
	}
	for _, step := range []string{".local", ".local/share", ".local/share/dotfiles", stateDir, stateDir + "/eval", stateDir + "/eval/accepted", stateDir + "/eval/quarantine", stateDir + "/eval/journal"} {
		for _, tc := range []struct{ name, target, want string }{
			{"broken link", filepath.Join(root, "runs"), "Repair or remove the link"},
			{"loop", filepath.Base(step), "Repair or remove the link"},
			{"link to a file", filepath.Join(root, "plain"), "Repair or remove the link"},
			{"file", "", "is not a directory. Move it aside"},
		} {
			home := t.TempDir()
			path := filepath.Join(home, step)
			err := os.MkdirAll(filepath.Dir(path), 0o700)
			if err == nil && tc.target != "" {
				err = os.Symlink(tc.target, path)
			} else if err == nil {
				err = os.WriteFile(path, nil, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, output := range []string{output, filepath.Join(root, "runs")} {
				if err := NewStore(home).CheckOutput(output, "copy"); err == nil || !strings.Contains(err.Error(), `"`+step+`" in the home`) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), home) {
					t.Errorf("%s at %s: %v", tc.name, step, err)
				}
			}
		}
	}
	// A broken link beside the stores can be one of them later.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "runs"), filepath.Join(home, stateDir, "decisions.json")); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(home).CheckOutput(filepath.Join(root, "runs"), "copy"); err == nil || !strings.Contains(err.Error(), `"`+stateDir+`/decisions.json" in the home`) {
		t.Errorf("the target of a store link: %v", err)
	}
}

// A directory that cannot be listed can hide the one the file would go to.
func TestOutputBesideAStateDirectoryThatCannotBeListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists every directory")
	}
	home, output := t.TempDir(), filepath.Join(t.TempDir(), "copy.json")
	store := NewStore(home)
	state := filepath.Dir(store.dir)
	if err := os.MkdirAll(store.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(state, 0o700) })
	// Without the right to enter it, the runs cannot be found at all.
	for mode, name := range map[os.FileMode]string{0o300: stateDir, 0: stateDir + "/eval"} {
		if err := os.Chmod(state, mode); err != nil {
			t.Fatal(err)
		}
		if err := store.CheckOutput(output, "copy"); err == nil || !strings.Contains(err.Error(), `"`+name+`" in the home cannot be read`) || !strings.Contains(err.Error(), "readable") {
			t.Errorf("mode %v: %v", mode, err)
		}
	}
	// A linked store is named also where the list does not show it.
	if err := os.Chmod(state, 0o300); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), store.setPath(false)); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckOutput(output, "copy"); err == nil || !strings.Contains(err.Error(), `accepted" in the home is a symbolic link to a directory`) {
		t.Errorf("a linked store: %v", err)
	}
}

func TestPlanStaysOutOfTheOtherStores(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	state := filepath.Dir(store.dir)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-out", textCaseJSON, ""))
	for _, name := range []string{"decisions.json", "promotions.json", "my-plan.json"} {
		path := filepath.Join(state, name)
		if err := store.WritePlan(path, plan); err == nil || !strings.Contains(err.Error(), "AI state directory") || !strings.Contains(err.Error(), "--output") {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s was made: %v", name, err)
		}
	}
	if err := store.WritePlan(filepath.Join(home, "plan.json"), plan); err != nil {
		t.Error(err)
	}
}

// A network file system can make the link and lose the reply, or repeat the
// request and find its own link there, and a link that reported no error can
// have published the file of another process. The file tells what happened.
func TestLinkResultIsCheckedAgainstTheFile(t *testing.T) {
	dir := t.TempDir()
	tmp, linked, other := filepath.Join(dir, "tmp"), filepath.Join(dir, "linked"), filepath.Join(dir, "other")
	for _, path := range []string{tmp, other} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(tmp, linked); err != nil {
		t.Skip(err)
	}
	own, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	closed, err := os.Open(tmp)
	if err != nil || closed.Close() != nil {
		t.Fatal(err)
	}
	absent, below := filepath.Join(dir, "absent"), filepath.Join(tmp, "x")
	const uncertain = "may have been written"
	for _, tc := range []struct {
		name string
		own  *os.File
		path string
		err  error
		want string
	}{
		{"made", own, linked, nil, ""},
		{"made, reply lost", own, linked, syscall.EIO, ""},
		{"made, request repeated", own, linked, syscall.EEXIST, ""},
		{"made of another file", own, other, nil, "a file this command did not write"},
		{"made and removed", own, absent, nil, "was removed right after"},
		{"made, cannot be checked", own, below, nil, uncertain + ": its directory cannot be read"},
		{"taken by another file", own, other, syscall.EEXIST, "already exists"},
		{"another file, reply lost", own, other, syscall.EIO, "a file this command did not write"},
		{"not made", own, absent, syscall.EPERM, "its directory cannot be written"},
		{"temporary file gone before the link", own, absent, syscall.ENOENT, "removed while the output was written, so nothing was published"},
		{"cannot be checked", own, below, syscall.EIO, uncertain + ": its directory cannot be read"},
		{"request repeated, cannot be checked", own, below, syscall.EEXIST, uncertain + ": its directory cannot be read"},
		{"own file cannot be checked", closed, linked, syscall.EIO, uncertain + ": the file this command wrote cannot be checked"},
		{"made, own file cannot be checked", closed, linked, nil, uncertain + ": the file this command wrote cannot be checked"},
	} {
		err := checkLink(tc.own, tc.path, "the plan file", tc.err)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		if errors.As(err, new(UncertainError)) != strings.HasPrefix(tc.want, uncertain) {
			t.Errorf("%s: %T, a caller tells an uncertain link by its type", tc.name, err)
		}
		if errors.As(err, new(PublishedError)) {
			t.Errorf("%s: %T, nothing of this command was written", tc.name, err)
		}
	}
}

// A temporary name that holds another file before the link is not linked.
func TestExportLinksOnlyTheWrittenFile(t *testing.T) {
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, "tmp"), filepath.Join(dir, "plan.json")
	if err := os.WriteFile(tmp, []byte("ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	own, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	linkAs(t, func(from, to string) error {
		t.Errorf("linked %s to a temporary name that holds another file", to)
		return os.Link(from, to)
	})
	for _, replace := range []func() error{
		func() error { return os.Remove(tmp) },
		func() error { return os.WriteFile(tmp, []byte("theirs"), 0o600) },
	} {
		if err := replace(); err != nil {
			t.Fatal(err)
		}
		err := publish(own, tmp, path, "the plan file")
		if err == nil || !strings.Contains(err.Error(), "nothing was published") || errors.As(err, new(PublishedError)) || errors.As(err, new(UncertainError)) {
			t.Errorf("a replaced temporary file: %v", err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("the plan file was made: %v", err)
		}
	}
	// A descriptor that cannot be read says nothing about a replacement.
	closed, err := os.Open(tmp)
	if err != nil || closed.Close() != nil {
		t.Fatal(err)
	}
	if err := publish(closed, tmp, path, "the plan file"); err == nil || !strings.Contains(err.Error(), "cannot be checked, so nothing was published") {
		t.Errorf("a descriptor that cannot be read: %v", err)
	}
}

// The second descriptor is of the file that was created, not of a file that
// took its name in between.
func TestReopenRefusesAnotherFile(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	read, err := reopen(f)
	if err != nil {
		t.Fatal(err)
	}
	_ = read.Close()
	theirs := filepath.Join(dir, "theirs")
	if err := os.WriteFile(theirs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(theirs, f.Name()); err != nil {
		t.Fatal(err)
	}
	if read, err := reopen(f); err == nil {
		_ = read.Close()
		t.Error("a descriptor of the file that took the name")
	}
}

// linkAs makes the export link through f, which can act as another process
// does between the write and the link.
func linkAs(t *testing.T, f func(from, to string) error) {
	t.Helper()
	old := link
	t.Cleanup(func() { link = old })
	link = f
}

// Another process can put its own file under the temporary name right before
// the link. The link then publishes that file. The export must not call it
// written, and the file is not this command's to remove.
func TestExportDoesNotPublishAReplacedFile(t *testing.T) {
	dir := t.TempDir()
	theirs := filepath.Join(t.TempDir(), "theirs")
	if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	var tmp string
	linkAs(t, func(from, to string) error {
		tmp = from
		if err := os.Rename(theirs, from); err != nil {
			t.Fatal(err)
		}
		return os.Link(from, to)
	})
	err := WriteExportAs(filepath.Join(dir, "plan.json"), []byte("ours\n"), "the plan file")
	if err == nil || !strings.Contains(err.Error(), "did not write") || !strings.Contains(err.Error(), "Check whose file it is before you delete it") {
		t.Errorf("the output holds the file of another process: %v", err)
	}
	if errors.As(err, new(PublishedError)) || errors.As(err, new(UncertainError)) {
		t.Errorf("%T: the output is neither written nor in doubt", err)
	}
	if data, err := os.ReadFile(tmp); err != nil || string(data) != "theirs" {
		t.Errorf("the file of the other process under the temporary name: %q, %v", data, err)
	}
}

// The temporary name can also be taken over after the link. The output is
// complete then, and the file under the temporary name stays.
func TestExportDoesNotRemoveAReplacedFile(t *testing.T) {
	dir := t.TempDir()
	theirs := filepath.Join(t.TempDir(), "theirs")
	if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	var tmp string
	linkAs(t, func(from, to string) error {
		tmp = from
		err := os.Link(from, to)
		if renameErr := os.Rename(theirs, from); renameErr != nil {
			t.Fatal(renameErr)
		}
		return err
	})
	path := filepath.Join(dir, "plan.json")
	if err := WriteExportAs(path, []byte("ours\n"), "the plan file"); err != nil {
		t.Error(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "ours\n" {
		t.Errorf("the plan file: %q, %v", data, err)
	}
	if data, err := os.ReadFile(tmp); err != nil || string(data) != "theirs" {
		t.Errorf("the file of the other process under the temporary name: %q, %v", data, err)
	}
}

// Both lookups of the cleanup report a temporary file that was not checked.
func TestRemoveTempMarksAFileItCouldNotCheck(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "tmp")
	if err := os.WriteFile(tmp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	own, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	closed, err := os.Open(tmp)
	if err != nil || closed.Close() != nil {
		t.Fatal(err)
	}
	if err := removeTemp(closed, tmp); !errors.Is(err, errTempUnchecked) {
		t.Errorf("a written file that cannot be checked: %v", err)
	}
	if err := removeTemp(own, filepath.Join(tmp, "x")); !errors.Is(err, errTempUnchecked) {
		t.Errorf("a name that cannot be looked up: %v", err)
	}
	if _, err := os.Lstat(tmp); err != nil {
		t.Errorf("the temporary file was removed unchecked: %v", err)
	}
	if err := removeTemp(own, tmp); err != nil {
		t.Errorf("the own temporary file: %v", err)
	}
	if err := removeTemp(own, tmp); err != nil {
		t.Errorf("a name that is gone: %v", err)
	}
}

// A temporary file that cannot be looked at was not shown to be the one this
// command wrote, and no removal was tried. The message must not say to delete
// it unseen, as it does after a removal that failed (#862).
func TestExportTellsATemporaryFileItCannotCheckFromOneItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root enters and writes every directory")
	}
	for _, tc := range []struct {
		name      string
		mode      os.FileMode
		want, not string
	}{
		{"cannot be checked", 0, "cannot check a temporary file", "Delete "},
		{"can list but cannot look up names", 0o444, "search permission", "read the directory"},
		{"cannot be removed", 0o555, "cannot remove a temporary file", "cannot check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			var tmp string
			linkAs(t, func(from, to string) error {
				tmp = filepath.Base(from)
				err := os.Link(from, to)
				if chmodErr := os.Chmod(dir, tc.mode); chmodErr != nil {
					t.Fatal(chmodErr)
				}
				return err
			})
			err := WriteExportAs(filepath.Join(dir, "plan.json"), []byte("{}\n"), "the plan file")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.not) || !strings.Contains(err.Error(), tmp) {
				t.Errorf("want %q with the name %s and without %q: %v", tc.want, tmp, tc.not, err)
			}
			if tc.mode == 0o444 && err != nil {
				output, cleanup, _ := strings.Cut(err.Error(), "\n")
				if !strings.Contains(output, "--output path cannot be checked") || !strings.Contains(output, "search permission") ||
					!strings.Contains(cleanup, "search permission") || strings.Contains(err.Error(), "directory cannot be read") {
					t.Errorf("both checks need search permission and the directory can still be listed: %v", err)
				}
			}
		})
	}
}

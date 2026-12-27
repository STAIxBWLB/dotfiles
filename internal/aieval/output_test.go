package aieval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"
)

// A directory of the store can have a second path, by a mount or a link. A
// link stands in for the mount here: both give one directory two paths.
func TestOutputInADirectoryOfTheStoreByAnotherPath(t *testing.T) {
	home, runs := t.TempDir(), t.TempDir()
	store := NewStore(home)
	if err := os.MkdirAll(store.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(runs, store.setPath(false)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(runs, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(runs, "copy.json"), filepath.Join(runs, "sub", "copy.json")} {
		if err := store.CheckOutput(path, "copy"); err == nil || !strings.Contains(err.Error(), "is inside the AI state directory") {
			t.Errorf("%s is in the accepted set: %v", path, err)
		}
	}
	if beside := filepath.Join(filepath.Dir(runs), "copy.json"); store.CheckOutput(beside, "copy") != nil {
		t.Errorf("%s is outside the store", beside)
	}
}

// A file system can take two spellings of a missing name for one name.
func TestOutputTakesThePlaceOfAMissingHomeInAnotherSpelling(t *testing.T) {
	parent := t.TempDir()
	composed, decomposed := norm.NFC.String("café"), norm.NFD.String("café")
	for home, names := range map[string][]string{
		composed:   {decomposed, strings.ToUpper(composed), strings.ToUpper(decomposed)},
		decomposed: {composed},
		"straße":   {"STRASSE"},
	} {
		store := NewStore(filepath.Join(parent, home))
		for _, name := range names {
			if store.CheckOutput(filepath.Join(parent, name), "copy") == nil {
				t.Errorf("%+q takes the place of the home %+q", name, home)
			}
		}
		if store.CheckOutput(filepath.Join(parent, "cafe"), "copy") != nil {
			t.Errorf("cafe is not the home %+q", home)
		}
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
	for _, made := range []string{root, home, filepath.Dir(state), state, store.setPath(false)} {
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

// A home can be a link that is made before its target.
func TestOutputTakesThePlaceOfAMissingLinkTarget(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The second link leads to the first one, so the order counts.
	for _, tc := range [][2]string{
		{"absolute", filepath.Join(root, "new-home")}, {"relative", "sub/../new-home"}, {"second", "absolute"},
		{"loop", "loop/x"}, {"self", "self"},
	} {
		name, target := tc[0], tc[1]
		link := filepath.Join(root, name)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		err := NewStore(link).CheckOutput(filepath.Join(root, "new-home"), "copy")
		if loop := name == "loop" || name == "self"; !loop && (err == nil || !strings.Contains(err.Error(), "takes the place")) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := NewStore(filepath.Join(root, "absolute")).CheckOutput(filepath.Join(root, "copy.json"), "copy"); err != nil {
		t.Error(err)
	}
	// The same holds for a link inside the state directory.
	store := NewStore(filepath.Join(root, "home"))
	if err := os.MkdirAll(filepath.Dir(store.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "runs"), store.dir); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckOutput(filepath.Join(root, "runs"), "copy"); err == nil || !strings.Contains(err.Error(), "takes the place") {
		t.Errorf("the target of the evaluation link: %v", err)
	}
}

// A directory that cannot be listed can hide the one the file would go to.
func TestOutputBesideAStateDirectoryThatCannotBeListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists every directory")
	}
	home, runs := t.TempDir(), t.TempDir()
	store := NewStore(home)
	state := filepath.Dir(store.dir)
	if err := os.MkdirAll(store.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(runs, store.setPath(false)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(state, 0o700) })
	if err := store.CheckOutput(filepath.Join(runs, "copy.json"), "copy"); err == nil || !strings.Contains(err.Error(), "is inside the AI state directory") {
		t.Errorf("a file among the runs: %v", err)
	}
	if err := store.CheckOutput(filepath.Join(t.TempDir(), "copy.json"), "copy"); err == nil || !strings.Contains(err.Error(), state+" cannot be read") || !strings.Contains(err.Error(), "readable") {
		t.Errorf("an incomplete check: %v", err)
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

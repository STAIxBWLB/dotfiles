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
		if !store.HoldsOutput(path) || !store.contains(path) {
			t.Errorf("%s is in the accepted set", path)
		}
	}
	if beside := filepath.Join(filepath.Dir(runs), "copy.json"); store.HoldsOutput(beside) {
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
			if !store.HoldsOutput(filepath.Join(parent, name)) {
				t.Errorf("%+q takes the place of the home %+q", name, home)
			}
		}
		if store.HoldsOutput(filepath.Join(parent, "cafe")) {
			t.Errorf("cafe is not the home %+q", home)
		}
	}
}

// Another process can create the directories between this check and the write.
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
	for range 2 {
		for _, path := range inside {
			if !store.HoldsOutput(path) {
				t.Errorf("%s would be in the store or take its place", path)
			}
		}
		for _, path := range []string{filepath.Join(home, "missing", "copy.json"), state + "-copies/copy.json"} {
			if store.HoldsOutput(path) {
				t.Errorf("%s is outside the store", path)
			}
		}
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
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

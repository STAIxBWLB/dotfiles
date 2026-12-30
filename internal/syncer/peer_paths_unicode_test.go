package syncer

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// The key is the canonical form of the folded canonical form, as
// golang.org/x/text gives it for a name its tables know (a Cherokee letter
// apart, which TestOneNameKeyIsOneForEveryLetterCase holds), and each entry of
// the Unicode 17 tables holds in it. A build whose own tables are as new has to
// agree with every entry, which is what tells a wrong entry from a right one.
func TestOneNameKeyHoldsUnicode17(t *testing.T) {
	plain := func(s string) string { return norm.NFD.String(cases.Fold().String(norm.NFD.String(s))) }
	current := plain("Ɤ") == plain("ɤ")
	one := func(a, b string) {
		t.Helper()
		if oneNameKey(a) != oneNameKey(b) {
			t.Errorf("%+q and %+q have two keys", a, b)
		}
		if current && plain(a) != plain(b) {
			t.Errorf("%+q and %+q are two names by the tables of this build", a, b)
		}
	}
	for _, f := range unicode17Folds {
		for r := f.lo; r <= f.hi; r++ {
			one(string(r), string(f.to+r-f.lo))
		}
	}
	for r, parts := range unicode17Decompositions {
		one(string(r), string(parts))
	}
	t.Run("combining classes", func(t *testing.T) {
		major, _, _ := strings.Cut(norm.Version, ".")
		version, err := strconv.Atoi(major)
		if err != nil {
			t.Fatal(err)
		}
		if version < 17 {
			t.Skipf("normalization tables are Unicode %s", norm.Version)
		}
		for _, c := range unicode17Classes {
			for r := c.lo; r <= c.hi; r++ {
				if want := norm.NFD.PropertiesString(string(r)).CCC(); c.class != want {
					t.Errorf("%U: combining class %d, want %d", r, c.class, want)
				}
			}
		}
	})
	acute, dot := strings.TrimPrefix(norm.NFD.String("á"), "a"), strings.TrimPrefix(norm.NFD.String("ạ"), "a")
	for _, c := range unicode17Classes {
		other := acute
		if combiningClass([]rune(acute)[0]) == c.class {
			other = dot
		}
		for r := c.lo; r <= c.hi; r++ {
			one("a"+string(r)+other, "a"+other+string(r))
		}
	}

	// A mark that folds to a letter: where it stands before the fold decides
	// which marks meet after it.
	iota := strings.TrimPrefix(norm.NFD.String("ᾳ"), "α")
	one("α"+iota+acute, "α"+acute+iota)
	for _, name := range []string{
		"", "Result.CSV", "Maß", "ẞ", "ﬃ", "ŉ", "İ", "ı", "ǅ", "Σς", "É", norm.NFD.String("É"), "한글", norm.NFD.String("한글"),
		"ᾳ", "ᾼ", "α" + iota + acute, "α" + acute + iota, "a" + dot + acute, "a" + acute + dot, "K", "Å", "ǆ",
	} {
		if got, want := oneNameKey(name), plain(name); got != want {
			t.Errorf("oneNameKey(%+q) = %+q, want %+q", name, got, want)
		}
	}
}

// No disk is asked here, so this holds on every system: a key is its own key,
// and the letters that are one letter in another case share it. A fold that
// trades two letters for each other instead of taking both to one breaks both.
func TestOneNameKeyIsOneForEveryLetterCase(t *testing.T) {
	failed := 0
	for r := rune(0); r <= unicode.MaxRune && failed < 10; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		key := oneNameKey(string(r))
		if again := oneNameKey(key); again != key {
			failed++
			t.Errorf("the key %+q of %U has another key, %+q", key, r, again)
		}
		for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
			if got := oneNameKey(string(other)); got != key {
				failed++
				t.Errorf("%U and %U are one letter in two cases, and their keys are %+q and %+q", r, other, key, got)
			}
		}
	}
}

// A name of the newer tables that is typed in the other Unicode form is still
// the name of the disk, whatever tables the build has.
func TestListedAsTakesAUnicode17FormFromTheDisk(t *testing.T) {
	for r, parts := range unicode17Decompositions {
		dir := t.TempDir()
		stored, typed := "x"+string(r), "x"+string(parts)
		if err := os.WriteFile(filepath.Join(dir, stored), nil, 0o644); err != nil {
			t.Skipf("this volume does not take %q: %v", stored, err)
		}
		info, err := os.Lstat(filepath.Join(dir, typed))
		if err != nil {
			t.Skip("this volume keeps the two Unicode forms apart, or has older tables")
		}
		entry, sameName, err := listedAs(dir, typed, info)
		if err != nil || entry != stored || !sameName {
			t.Errorf("listedAs(%q) = %q, %v, %v, want %q as the same name", typed, entry, sameName, err, stored)
		}
	}
}

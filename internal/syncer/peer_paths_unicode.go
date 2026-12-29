package syncer

import (
	"cmp"
	"slices"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// ponytail: what Unicode 16 and 17 added to case folding, canonical
// decomposition and combining classes. golang.org/x/text takes its tables from
// the Go that builds it, and a Go older than 1.27 gives it Unicode 15, while
// the disk of a covered Mac keeps names by Unicode 17. A build with newer
// tables finds every entry here in its own, which TestOneNameKeyHoldsUnicode17
// checks. The limit is a disk with names newer than Unicode 17; delete the
// three tables once go.mod names Go 1.27 or later.
var (
	// A letter from lo to hi folds to the one as far from to as it is from lo.
	unicode17Folds = []struct{ lo, hi, to rune }{
		{0x1C89, 0x1C89, 0x1C8A},
		{0xA7CB, 0xA7CB, 0x0264},
		{0xA7CC, 0xA7CC, 0xA7CD},
		{0xA7CE, 0xA7CE, 0xA7CF},
		{0xA7D2, 0xA7D2, 0xA7D3},
		{0xA7D4, 0xA7D4, 0xA7D5},
		{0xA7DA, 0xA7DA, 0xA7DB},
		{0xA7DC, 0xA7DC, 0x019B},
		{0x10D50, 0x10D65, 0x10D70},
		{0x16EA0, 0x16EB8, 0x16EBB},
	}
	// Each in full: no letter on the right is taken apart or folded again.
	unicode17Decompositions = map[rune][]rune{
		0x105C9: {0x105D2, 0x0307},
		0x105E4: {0x105DA, 0x0307},
		0x11383: {0x11382, 0x113C9},
		0x11385: {0x11384, 0x113BB},
		0x1138E: {0x1138B, 0x113C2},
		0x11391: {0x11390, 0x113C9},
		0x113C5: {0x113C2, 0x113C2},
		0x113C7: {0x113C2, 0x113B8},
		0x113C8: {0x113C2, 0x113C9},
		0x16121: {0x1611E, 0x1611E},
		0x16122: {0x1611E, 0x16129},
		0x16123: {0x1611E, 0x1611F},
		0x16124: {0x16129, 0x1611F},
		0x16125: {0x1611E, 0x16120},
		0x16126: {0x1611E, 0x1611E, 0x1611F},
		0x16127: {0x1611E, 0x16129, 0x1611F},
		0x16128: {0x1611E, 0x1611E, 0x16120},
		0x16D68: {0x16D67, 0x16D67},
		0x16D69: {0x16D63, 0x16D67},
		0x16D6A: {0x16D63, 0x16D67, 0x16D67},
	}
	unicode17Classes = []struct {
		lo, hi rune
		class  uint8
	}{
		{0x0897, 0x0897, 230},
		{0x1ACF, 0x1ADC, 230},
		{0x1ADD, 0x1ADD, 220},
		{0x1AE0, 0x1AE5, 230},
		{0x1AE6, 0x1AE6, 220},
		{0x1AE7, 0x1AEA, 230},
		{0x1AEB, 0x1AEB, 234},
		{0x10D69, 0x10D6D, 230},
		{0x10EFA, 0x10EFB, 220},
		{0x113CE, 0x113D0, 9},
		{0x1612F, 0x1612F, 9},
		{0x1E5EE, 0x1E5EE, 230},
		{0x1E5EF, 0x1E5EF, 220},
		{0x1E6E3, 0x1E6E3, 230},
		{0x1E6E6, 0x1E6E6, 230},
		{0x1E6EE, 0x1E6EF, 230},
		{0x1E6F5, 0x1E6F5, 230},
	}
)

// A Cherokee letter folds to its capital, and golang.org/x/text gives each of
// the two cases the other one, which leaves them two names. Here a capital
// stays and a small letter becomes its capital, in any Unicode version.
var cherokeeFolds = []struct{ lo, hi, to rune }{
	{0x13A0, 0x13F5, 0x13A0},
	{0x13F8, 0x13FD, 0x13F0},
	{0xAB70, 0xABBF, 0x13A0},
}

// oneNameFolds come before the fold of golang.org/x/text.
var oneNameFolds = slices.Concat(cherokeeFolds, unicode17Folds)

// oneNameKey is the same for two names that a disk may keep as one: full case
// folding, in any Unicode form. No disk is asked, so the key has to be at least
// as wide as the widest disk that peer sync covers, which is APFS without
// letter case; TestPairKeyIsAsWideAsTheDisk holds it against the disk.
//
// The marks are put in order before the fold as well as after it: a mark can
// fold to a letter, and where it stood then decides which marks meet.
func oneNameKey(name string) string {
	fold := cases.Fold()
	var folded []rune
letters:
	for _, r := range canonicalRunes(name) {
		if r < utf8.RuneSelf {
			folded = append(folded, unicode.ToLower(r))
			continue
		}
		for _, f := range oneNameFolds {
			if f.lo <= r && r <= f.hi {
				folded = append(folded, f.to+r-f.lo)
				continue letters
			}
		}
		folded = append(folded, []rune(fold.String(string(r)))...)
	}
	return string(canonicalRunes(string(folded)))
}

// canonicalRunes is the canonical decomposition of s (its form NFD). It takes
// each letter apart on its own and sorts the marks itself: norm.NFD.String puts
// a joiner (U+034F) into a run of more than 30 marks, and a disk keeps such a
// run in any order as one name.
func canonicalRunes(s string) []rune {
	var out []rune
	for _, r := range s {
		switch parts, later := unicode17Decompositions[r]; {
		case r < utf8.RuneSelf:
			out = append(out, r)
		case later:
			out = append(out, parts...)
		default:
			out = append(out, []rune(norm.NFD.String(string(r)))...)
		}
	}
	for i := 0; i < len(out); i++ {
		run := i
		for run < len(out) && combiningClass(out[run]) != 0 {
			run++
		}
		if run > i {
			slices.SortStableFunc(out[i:run], func(a, b rune) int { return cmp.Compare(combiningClass(a), combiningClass(b)) })
			i = run
		}
	}
	return out
}

// combiningClass is zero for a letter that starts a run of marks, and else the
// rank of the mark in the canonical order.
func combiningClass(r rune) uint8 {
	if r < utf8.RuneSelf {
		return 0
	}
	for _, c := range unicode17Classes {
		if c.lo <= r && r <= c.hi {
			return c.class
		}
	}
	return norm.NFD.PropertiesString(string(r)).CCC()
}

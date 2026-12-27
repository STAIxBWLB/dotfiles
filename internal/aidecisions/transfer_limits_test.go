package aidecisions

import (
	"bytes"
	"strings"
	"testing"
)

func TestImportSizeLimit(t *testing.T) {
	const limit = 64 << 20
	src := moved(t)
	data := exported(t, src)
	padded := append(bytes.Clone(data), bytes.Repeat([]byte("\n"), limit-len(data))...)
	atLimit := exportFile(t, padded)
	over := exportFile(t, append(padded, '\n'))

	dst := Store{t.TempDir()}
	for _, dry := range []bool{true, false} {
		r, err := dst.Import(over, dry)
		if err == nil || r.Outcome != "refused" || !strings.Contains(r.Reason, "64 MiB") || !strings.Contains(r.Reason, "dot ai eval decisions export") {
			t.Fatalf("one byte over the limit: %+v %v", r, err)
		}
	}
	if stored(t, dst) != "" {
		t.Fatal("a refused import wrote the store")
	}
	if r, err := dst.Import(atLimit, false); err != nil || len(r.Decisions) != 3 {
		t.Fatalf("at the limit: %+v %v", r, err)
	}
	if !bytes.Equal(exported(t, dst), data) {
		t.Fatal("the import at the limit changed the decisions")
	}
}

// scoped returns example(id, prev) in another scope.
func scoped(id, prev, scope string) Decision {
	d := example(id, prev)
	d.Scope = scope
	return d
}

func TestImportReportsAllConflicts(t *testing.T) {
	here, there := seeded(t), seeded(t)
	selectOK(t, here, example("same", ""), false)
	selectOK(t, here, scoped("mine", "", "lab"), false)
	selectOK(t, here, scoped("left", "", "zoo"), false)

	changed := example("same", "")
	changed.Reason = "another reason"
	selectOK(t, there, changed, false)
	selectOK(t, there, scoped("yours", "", "lab"), false)
	selectOK(t, there, scoped("right", "", "zoo"), false)
	file := exportFile(t, exported(t, there))

	was := stored(t, here)
	for _, dry := range []bool{true, false} {
		r, err := here.Import(file, dry)
		if err == nil || r.Outcome != "refused" {
			t.Fatalf("%+v %v", r, err)
		}
		for _, want := range []string{"decision same is already recorded here with different content", "scope lab has two current decisions, mine here and yours", "scope zoo has two current decisions, left here and right"} {
			if strings.Count(r.Reason, want) != 1 {
				t.Errorf("want %q once in %q", want, r.Reason)
			}
		}
		// The changed decision is one conflict, not also one of its scope.
		if strings.Contains(r.Reason, "scope team") {
			t.Errorf("the ID conflict is reported twice: %q", r.Reason)
		}
	}
	if stored(t, here) != was {
		t.Error("a refused import changed the store")
	}
}

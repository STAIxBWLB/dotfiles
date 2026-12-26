package aiserving_test

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

func TestJournalKeepsOneEntryPerHost(t *testing.T) {
	t.Parallel()
	f := setup(t, side, false)
	for _, name := range []string{"box", "attic", "box"} {
		f.change.Host = name
		if _, err := f.do(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	text := f.journal(t)
	if strings.Count(text, `"host": "box"`) != 1 || strings.Index(text, `"attic"`) > strings.Index(text, `"box"`) || strings.Count(text, `"host"`) != 2 {
		t.Errorf("journal = %s", text)
	}
	info, err := os.Stat(filepath.Join(f.rt.Dir, "serving.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}
	if result, err := aiserving.Recover(t.Context(), f.rt, "cellar", timing); err != nil || result.State != "" || f.journal(t) != text {
		t.Errorf("recover of an unknown host = %+v, %v", result, err)
	}
}

func TestDamagedJournalRefuses(t *testing.T) {
	t.Parallel()
	good := setup(t, side, false)
	if _, err := good.do(t.Context()); err != nil {
		t.Fatal(err)
	}
	text := good.journal(t)
	replace := func(old, next string) string {
		if !strings.Contains(text, old) {
			t.Fatalf("%q is not in %s", old, text)
		}
		return strings.Replace(text, old, next, 1)
	}
	target := "          \"generation\": \"started-1\",\n" // the last one is of the stop
	stop := strings.LastIndex(text, target)
	if stop < 0 {
		t.Fatalf("no stop in %s", text)
	}
	entry := text[strings.Index(text, "    {") : strings.LastIndex(text, "    }")+5]
	for name, damaged := range map[string]string{
		"empty": "", "cut": text[:len(text)/2], "trailing": text + "{}",
		"schema":        replace("journal/v1", "journal/v2"),
		"unknown field": replace(`"host": "box"`, `"host": "box", "note": "x"`),
		"repeated":      replace(`"host": "box"`, `"host": "box", "host": "box"`),
		"host":          replace(`"host": "box"`, `"host": "http://x"`),
		"launch":        replace(`"launch": "new"`, `"launch": "--key=x y"`),
		"state":         replace(`"state": "restored"`, `"state": "done"`),
		"before":        replace(`"state": "running"`, `"state": "?"`),
		"kind":          replace(`"kind": "start"`, `"kind": "remove"`),
		"transition":    replace(`"transition": "side-by-side"`, `"transition": "x"`),
		"no generation": replace(`"generation": "old-1"`, `"generation": ""`),
		"no target":     text[:stop] + text[stop+len(target):],
		"two entries":   replace(entry, entry+",\n"+entry),
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, side, false)
			if err := os.WriteFile(filepath.Join(f.rt.Dir, "serving.json"), []byte(damaged), 0600); err != nil {
				t.Fatal(err)
			}
			f.refusesJournal(t)
			if f.journal(t) != damaged {
				t.Error("the journal was rewritten")
			}
		})
	}
	for name, prepare := range map[string]func(dir string) error{
		"mode of the file": func(dir string) error {
			path := filepath.Join(dir, "serving.json")
			return errors.Join(os.WriteFile(path, []byte(text), 0600), os.Chmod(path, 0644)) // whatever the umask is
		},
		"link": func(dir string) error {
			return os.Symlink(filepath.Join(good.rt.Dir, "serving.json"), filepath.Join(dir, "serving.json"))
		},
		"directory as file": func(dir string) error { return os.Mkdir(filepath.Join(dir, "serving.json"), 0700) },
		"FIFO":              func(dir string) error { return syscall.Mkfifo(filepath.Join(dir, "serving.json"), 0600) },
		"FIFO in the lock": func(dir string) error {
			lock := filepath.Join(dir, "serving.lock")
			return errors.Join(os.Mkdir(lock, 0700), syscall.Mkfifo(filepath.Join(lock, "lock.pid"), 0600))
		},
		"mode of the directory": func(dir string) error { return os.Chmod(dir, 0755) },
		"no directory":          os.Remove,
		"linked directory": func(dir string) error {
			return errors.Join(os.Remove(dir), os.Symlink(good.rt.Dir, dir))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, side, false)
			if err := prepare(f.rt.Dir); err != nil {
				t.Fatal(err)
			}
			f.refusesJournal(t)
		})
	}
}

// A start that does not fit the plan would make a recovery take an
// instance for the wrong one.
func TestJournalWithUnfitStartRefuses(t *testing.T) {
	for _, mode := range modes {
		f := setup(t, mode, false)
		f.change.Run = func(context.Context) error { panic("not reached") }
		f.After = func(_ int, r servingtest.Received) {
			if r.Kind == aiserving.KindStart {
				panic(errDied)
			}
		}
		if !dies(func() { _, _ = f.do(t.Context()) }) {
			t.Fatal("the switch did not end")
		}
		f.After = nil
		good, sent := f.journal(t), len(f.Received())
		name := map[string]string{side: "chat-2", exclusive: "chat", fresh: "chat"}[mode]
		start := `"kind": "start",` + "\n" + `          "service": "` + name + `",` + "\n" + `          "launch": "new"`
		edits := map[string][2]string{
			"restoring":     {start, start + ",\n          \"restoring\": true"},
			"other launch":  {start, strings.Replace(start, `"new"`, `"old"`, 1)},
			"other service": {start, strings.Replace(start, `"`+name+`"`, `"embed"`, 1)},
		}
		for what, edit := range edits {
			damaged := strings.Replace(good, edit[0], edit[1], 1)
			if damaged == good {
				t.Fatalf("%s, %s: %q is not in %s", mode, what, edit[0], good)
			}
			if err := os.WriteFile(filepath.Join(f.rt.Dir, "serving.json"), []byte(damaged), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := f.recover(); !errors.Is(err, aiserving.ErrJournal) || len(f.Received()) != sent || f.journal(t) != damaged {
				t.Errorf("%s, %s: %v, %q", mode, what, err, f.changes())
			}
		}
		if err := os.WriteFile(filepath.Join(f.rt.Dir, "serving.json"), []byte(good), 0600); err != nil {
			t.Fatal(err)
		}
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
			t.Errorf("%s: recover = %+v, %v", mode, result, err)
		}
	}
}

// The old instance is stopped and nothing is started yet, so a journal that
// lost it would let a recovery end without bringing it back.
func TestJournalWithUnfitStateBeforeRefuses(t *testing.T) {
	f := setup(t, exclusive, false)
	good, count := f.rt, 0
	f.rt = aiserving.OnSave(f.rt, func() {
		if count++; count == 5 { // the entry, the policy and the stop
			panic(errDied)
		}
	})
	if !dies(func() { _, _ = f.do(t.Context()) }) {
		t.Fatal("the switch did not end")
	}
	f.rt = good
	text, sent := f.journal(t), len(f.Received())
	before := `"before": {
        "state": "running",
        "generation": "old-1",
        "launch": "old",
        "restart_policy": "always"
      }`
	for name, edit := range map[string][2]string{
		"state":              {before, strings.Replace(before, "running", "stopped", 1)},
		"whole state":        {before, `"before": {` + "\n        \"state\": \"stopped\"\n      }"},
		"generation":         {before, strings.Replace(before, "old-1", "old-2", 1)},
		"neighbor state":     {`"service": "embed",` + "\n          \"state\": \"running\"", `"service": "embed",` + "\n          \"state\": \"stopped\""},
		"policy of a change": {`"policy": "no"`, `"policy": "on-failure"`},
		"transition":         {`"transition": "exclusive"`, `"transition": "side-by-side"`},
		"policy from before": {before, strings.Replace(before, "always", "no", 1)},
		"previous policy":    {`"previous_policy": "always"`, `"previous_policy": "no"`},
		"kept":               {`"state": "running",` + "\n      \"started_at\"", `"state": "kept",` + "\n      \"started_at\""},
	} {
		damaged := strings.Replace(text, edit[0], edit[1], 1)
		if damaged == text {
			t.Fatalf("%s: %q is not in %s", name, edit[0], text)
		}
		if err := os.WriteFile(filepath.Join(f.rt.Dir, "serving.json"), []byte(damaged), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.recover(); !errors.Is(err, aiserving.ErrJournal) || len(f.Received()) != sent || f.journal(t) != damaged {
			t.Errorf("%s: %v, %q", name, err, f.changes())
		}
	}
	if err := os.WriteFile(filepath.Join(f.rt.Dir, "serving.json"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
		t.Errorf("recover = %+v, %v", result, err)
	}
	f.asBefore(t)
}

// A kept entry shows each change of the plan in effect.
func TestKeptJournalWithoutItsChangesRefuses(t *testing.T) {
	for _, mode := range modes {
		f := setup(t, mode, true)
		if result, err := f.do(t.Context()); err != nil || result.State != aiserving.StateKept {
			t.Fatalf("%s: result = %+v, %v", mode, result, err)
		}
		good, sent := f.journal(t), len(f.Received())
		last := strings.LastIndex(good, "        {\n")
		edits := map[string]string{
			"keep":            strings.Replace(good, `"keep": true`, `"keep": false`, 1),
			"seen":            strings.Replace(good, `"seen": "planned"`, `"seen": "unknown"`, 1),
			"last seen":       good[:last] + strings.Replace(good[last:], `"seen": "planned"`, `"seen": "before"`, 1),
			"last generation": good[:last] + strings.Replace(good[last:], "started-1", "started-2", 1),
			"no last change":  strings.TrimRight(good[:last], ",\n") + good[strings.LastIndex(good, "\n      ],"):],
			"failed step":     strings.Replace(good, `"state": "kept",`, `"state": "kept",`+"\n      \"failed_step\": \"keep\",", 1),
		}
		for what, damaged := range edits {
			if damaged == good {
				t.Fatalf("%s, %s: nothing changed in %s", mode, what, good)
			}
			if err := os.WriteFile(filepath.Join(f.rt.Dir, "serving.json"), []byte(damaged), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := f.recover(); !errors.Is(err, aiserving.ErrJournal) || len(f.Received()) != sent {
				t.Errorf("%s, %s: %v", mode, what, err)
			}
		}
	}
}

// Every entry that a switch or a recovery writes is accepted again. setup reads
// back each write; this test reaches every state in every way a change can fail.
func TestWrittenJournalIsAccepted(t *testing.T) {
	faults := map[string]servingtest.Fault{
		"none": {}, "error": {Error: true}, "no effect": {NoEffect: true}, "error without effect": {Error: true, NoEffect: true},
		"hang": {Hang: true}, "hang without effect": {Hang: true, NoEffect: true},
	}
	seen := map[string]bool{}
	each(t, func(t *testing.T, mode string, keep bool) {
		for name, fault := range faults {
			for at := 1; at <= 6; at++ {
				for _, lasting := range []bool{false, true} { // also for the restore
					f := setup(t, mode, keep)
					f.Fault = func(n int, _ servingtest.Received) servingtest.Fault {
						if n == at || lasting && n > at {
							return fault
						}
						return servingtest.Fault{}
					}
					result, _ := f.do(t.Context())
					seen[mode+" "+string(result.State)] = true
					failed, err := f.recover()
					if errors.Is(err, aiserving.ErrJournal) || failed.State == "" {
						t.Errorf("%s at %d, lasting %v: recover = %+v, %v", name, at, lasting, failed, err)
					}
					f.Fault = nil
					settled, err := f.recover()
					if err != nil || !settled.State.Settled() {
						t.Errorf("%s at %d, lasting %v: last recover = %+v, %v, %q", name, at, lasting, settled, err, f.changes())
					}
					// A settled entry does not stand in the way of the next switch.
					f.change.Seen = get(f.Host().Services["chat"].Generation)
					if _, err := f.do(t.Context()); errors.Is(err, aiserving.ErrJournal) || errors.Is(err, aiserving.ErrUnsettled) {
						t.Errorf("%s at %d, lasting %v: next switch: %v", name, at, lasting, err)
					}
				}
			}
		}
	})
	for _, mode := range modes {
		for _, state := range []aiserving.EntryState{aiserving.StateKept, aiserving.StateRestored, aiserving.StateRecoveryRequired} {
			if !seen[mode+" "+string(state)] {
				t.Errorf("no %s entry for %s", state, mode)
			}
		}
	}
}

func TestJournalOfAnotherUserRefuses(t *testing.T) {
	f := setup(t, side, false)
	defer aiserving.SetJournalOwner(os.Geteuid() + 1)()
	f.refusesJournal(t)
}

func TestAmbiguousJournalDirectoryRefuses(t *testing.T) {
	f := setup(t, side, false)
	dir := f.rt.Dir
	root := filepath.Dir(dir)
	child := filepath.Join(dir, "child")
	if err := errors.Join(os.Mkdir(child, 0700), os.Mkdir(filepath.Join(root, "a"), 0755), os.Symlink(child, filepath.Join(root, "a", "link")),
		os.Symlink(dir, filepath.Join(root, "alias"))); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root) // So the relative path leads to the real directory.
	for _, path := range []string{root + "/a/link/..", root + "/alias/", root + "/alias", dir + "/", dir + "/.", filepath.Base(dir), ""} {
		f.rt.Dir = path
		if _, err := f.do(t.Context()); !errors.Is(err, aiserving.ErrJournal) || len(f.Received()) != 0 {
			t.Errorf("%q: %v", path, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, "a")); err != nil || len(entries) != 1 {
		t.Errorf("a holds %v, %v", entries, err)
	}
}

func (f *fixture) refusesJournal(t *testing.T) {
	t.Helper()
	_, err := f.do(t.Context())
	_, recoverErr := f.recover()
	if !errors.Is(err, aiserving.ErrJournal) || !errors.Is(recoverErr, aiserving.ErrJournal) || len(f.Received()) != 0 {
		t.Errorf("switch: %v, recover: %v, changes %q", err, recoverErr, f.changes())
	}
}

// What is not a lock stays, however old it is.
func TestUnrelatedFileInThePlaceOfTheLock(t *testing.T) {
	t.Parallel()
	for name, put := range map[string]func(dir, path string) error{
		"file": func(_, path string) error { return os.WriteFile(path, []byte("mine"), 0600) },
		"link": func(dir, path string) error {
			other := filepath.Join(filepath.Dir(dir), "other")
			return errors.Join(os.Mkdir(other, 0700), os.WriteFile(filepath.Join(other, "note"), []byte("mine"), 0600), os.Symlink(other, path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, side, true)
			path := filepath.Join(f.rt.Dir, "serving.lock")
			if err := put(f.rt.Dir, path); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			f.refusesJournal(t)
			if _, err := f.recover(); err == nil || !strings.Contains(err.Error(), "serving.lock") || strings.Contains(err.Error(), f.rt.Dir) {
				t.Errorf("error = %v", err)
			}
			if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) {
				t.Errorf("the entry was replaced: %v", err)
			}
			if name == "link" {
				path = filepath.Join(path, "note")
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "mine" {
				t.Errorf("content = %q, %v", data, err)
			}
		})
	}
}

// A write that fails for want of space says so, without the path. The hook is
// shared, so this test does not run beside others.
func TestFailedJournalWriteNamesItsNextStep(t *testing.T) {
	f := setup(t, side, true)
	cause := &fs.PathError{Op: "write", Path: f.rt.Dir, Err: syscall.ENOSPC}
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, aiserving.ErrJournal) || !strings.Contains(err.Error(), "free space") || strings.Contains(err.Error(), f.rt.Dir) || strings.Contains(err.Error(), "mode 0600") {
			t.Errorf("error = %v", err)
		}
	}
	reset := aiserving.FailJournalWrites(cause)
	defer func() { reset() }()
	_, err := f.do(t.Context())
	if check(err); len(f.Received()) != 0 || f.journal(t) != "" {
		t.Errorf("changes = %q", f.changes())
	}
	reset()
	f.change.Run = func(context.Context) error { reset = aiserving.FailJournalWrites(cause); return nil }
	result, err := f.do(t.Context())
	if check(err); result.State != aiserving.StateRecoveryRequired {
		t.Errorf("result = %+v", result)
	}
	reset()
	if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
		t.Errorf("recover = %+v, %v", result, err)
	}
	f.asBefore(t)
}

func TestJournalThatCannotBeWritten(t *testing.T) {
	t.Parallel()
	for at, kept := range map[int]int{1: 1, 2: 2, 4: 4} {
		f := setup(t, side, true)
		count := 0
		f.rt = aiserving.OnSave(f.rt, func() {
			if count++; count == at {
				// The next write finds a directory in the place of the file.
				path := filepath.Join(f.rt.Dir, "serving.json")
				if err := errors.Join(os.Rename(path, path+".kept"), os.Mkdir(path, 0700)); err != nil {
					t.Error(err)
				}
			}
		})
		result, err := f.do(t.Context())
		if err == nil || result.State != aiserving.StateRecoveryRequired {
			t.Errorf("after %d writes: %+v, %v", at, result, err)
		}
		path := filepath.Join(f.rt.Dir, "serving.json")
		if err := errors.Join(os.Remove(path), os.Rename(path+".kept", path)); err != nil {
			t.Fatal(err)
		}
		f.rt = aiserving.OnSave(f.rt, nil)
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
			t.Errorf("after %d writes, recover = %+v, %v", kept, result, err)
		}
		f.asBefore(t)
	}
}

// The journal is checked again before each write. When its mode or owner changes
// during a switch or a recovery, no further change is sent, nothing repairs the
// mode, and a recovery works once the operator has set it back. The runtime here
// has no read-back of the tests, which would notice the change by itself.
func TestJournalPermissionsAreCheckedAtEachWrite(t *testing.T) {
	mode := func(name string, drifted, good os.FileMode) func(t *testing.T, dir string) (func(), func()) {
		return func(t *testing.T, dir string) (func(), func()) {
			path := filepath.Join(dir, name)
			set := func(mode os.FileMode) {
				if err := os.Chmod(path, mode); err != nil {
					t.Error(err)
				}
			}
			undo := func() {
				if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != drifted {
					t.Errorf("the mode was repaired: %v, %v", info, err)
				}
				set(good)
			}
			return func() { set(drifted) }, undo
		}
	}
	for name, prepare := range map[string]func(t *testing.T, dir string) (drift, undo func()){
		"file":      mode("serving.json", 0644, 0600),
		"directory": mode("", 0755, 0700),
		"owner": func(t *testing.T, _ string) (func(), func()) {
			reset := func() {}
			t.Cleanup(func() { reset() })
			return func() { reset = aiserving.SetJournalOwner(os.Geteuid() + 1) }, func() { reset(); reset = func() {} }
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string, keep bool) {
				// At 0 the function makes the change, else the call with that number.
				for at := 0; ; at++ {
					f := setup(t, mode, keep)
					f.rt = aiserving.Runtime{Adapter: f.Runtime, Dir: f.rt.Dir, Clock: f.Clock}
					drift, undo := prepare(t, f.rt.Dir)
					sent, text := -1, ""
					now := func() {
						sent, text = len(f.Received()), f.journal(t)
						drift()
					}
					if at == 0 {
						f.change.Run = func(context.Context) error { now(); return nil }
					}
					f.After = func(n int, _ servingtest.Received) {
						if n == at {
							now()
						}
					}
					result, err := f.do(t.Context())
					if sent < 0 { // The switch has fewer changes.
						if at < 3 {
							t.Errorf("only %d changes", at-1)
						}
						return
					}
					if !errors.Is(err, aiserving.ErrJournal) || result.State != aiserving.StateRecoveryRequired {
						t.Errorf("at %d: result = %+v, %v", at, result, err)
					}
					if _, err := f.recover(); !errors.Is(err, aiserving.ErrJournal) {
						t.Errorf("at %d: recover = %v", at, err)
					}
					if len(f.Received()) != sent || f.journal(t) != text {
						t.Errorf("at %d: %d changes before, then %q, journal %s", at, sent, f.changes(), f.journal(t))
					}
					undo()
					f.After = nil
					if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
						t.Errorf("at %d: last recover = %+v, %v", at, result, err)
					}
					f.asBefore(t)
				}
			})
			// During the first reading of a recovery.
			f := setup(t, side, false)
			f.rt = aiserving.Runtime{Adapter: f.Runtime, Dir: f.rt.Dir, Clock: f.Clock}
			f.After = func(int, servingtest.Received) { panic(errDied) }
			if !dies(func() { _, _ = f.do(t.Context()) }) {
				t.Fatal("the switch did not end")
			}
			f.After = nil
			drift, undo := prepare(t, f.rt.Dir)
			sent, text, drifted := len(f.Received()), f.journal(t), false
			f.OnInspect = func(int, *host) error {
				if !drifted {
					drifted = true
					drift()
				}
				return nil
			}
			result, err := f.recover()
			if !errors.Is(err, aiserving.ErrJournal) || result.State != aiserving.StateRecoveryRequired || len(f.Received()) != sent || f.journal(t) != text {
				t.Errorf("recover = %+v, %v, %q", result, err, f.changes())
			}
			undo()
			if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
				t.Errorf("last recover = %+v, %v", result, err)
			}
			f.asBefore(t)
		})
	}
}

// The packages of the module, tests left out: none uses the switch, and the
// switch uses none that could reach a runtime or the dot config.
const emptyJournal = "{\n  \"schema\": \"dot.ai.serving.journal/v1\",\n  \"entries\": null\n}\n"

// Whoever changes or removes the file during a switch: no write replaces it.
func TestChangedJournalIsLeftAsItIs(t *testing.T) {
	t.Parallel()
	for name, drift := range map[string]func(path string, data []byte) error{
		"truncated": func(path string, data []byte) error { return os.WriteFile(path, data[:len(data)/2], 0600) },
		"another valid journal": func(path string, _ []byte) error {
			return os.WriteFile(path, []byte(emptyJournal), 0600)
		},
		"removed": func(path string, _ []byte) error { return os.Remove(path) },
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string, keep bool) {
				// At 0 the function makes the change, else the call with that number.
				for at := 0; ; at++ {
					f := setup(t, mode, keep)
					path := filepath.Join(f.rt.Dir, "serving.json")
					sent, good, drifted := -1, "", ""
					now := func() {
						sent, good = len(f.Received()), f.journal(t)
						if err := drift(path, []byte(good)); err != nil {
							t.Error(err)
						}
						drifted = f.journal(t)
					}
					if at == 0 {
						f.change.Run = func(context.Context) error { now(); return nil }
					}
					f.After = func(n int, _ servingtest.Received) {
						if n == at {
							now()
						}
					}
					result, err := f.do(t.Context())
					if sent < 0 { // The switch has fewer changes.
						if at < 3 {
							t.Errorf("only %d changes", at-1)
						}
						return
					}
					if !errors.Is(err, aiserving.ErrJournal) || result.State != aiserving.StateRecoveryRequired || len(f.Received()) != sent {
						t.Errorf("at %d: result = %+v, %v, %d changes before, then %q", at, result, err, sent, f.changes())
					}
					if _, err := os.Lstat(path); f.journal(t) != drifted || os.IsNotExist(err) != (name == "removed") {
						t.Errorf("at %d: the journal was written: %v, %s", at, err, f.journal(t))
					}
					f.After = nil
					if err := os.WriteFile(path, []byte(good), 0600); err != nil {
						t.Fatal(err)
					}
					if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
						t.Errorf("at %d: recover = %+v, %v", at, result, err)
					}
					f.asBefore(t)
				}
			})
		})
	}
	// Before the first write of a switch.
	for name, there := range map[string]bool{"removed before the entry": true, "created before the entry": false} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, side, true)
			path := filepath.Join(f.rt.Dir, "serving.json")
			write := func() error { return os.WriteFile(path, []byte(emptyJournal), 0600) }
			if there {
				if err := write(); err != nil {
					t.Fatal(err)
				}
			}
			f.OnInspect = func(int, *host) error {
				if there {
					return os.Remove(path)
				}
				return write()
			}
			result, err := f.do(t.Context())
			if !errors.Is(err, aiserving.ErrJournal) || result.State != "" || len(f.Received()) != 0 {
				t.Errorf("result = %+v, %v, %q", result, err, f.changes())
			}
			if want := map[bool]string{false: emptyJournal}[there]; f.journal(t) != want {
				t.Errorf("journal = %s", f.journal(t))
			}
		})
	}
}

func TestImports(t *testing.T) {
	t.Parallel()
	const module = "github.com/STAIxBWLB/dotfiles/"
	root := filepath.Join("..", "..")
	imports := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			name, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			imports[filepath.ToSlash(relative)] = append(imports[filepath.ToSlash(relative)], strings.TrimPrefix(name, module))
		}
		return nil
	})
	if err != nil || len(imports["internal/cli"]) == 0 {
		t.Fatalf("read %d packages, %v", len(imports), err)
	}
	const serving, fake = "internal/aiserving", "internal/aiserving/servingtest"
	for name, used := range imports {
		if slices.Contains(used, fake) || slices.Contains(used, serving) && name != fake {
			t.Errorf("%s imports the serving switch", name)
		}
	}
	for _, name := range []string{serving, fake} {
		for _, direct := range imports[name] {
			if direct == "net" || strings.HasPrefix(direct, "net/") && direct != "net/netip" || direct == "os/exec" {
				t.Errorf("%s imports %s", name, direct)
			}
		}
	}
	seen, next := map[string]bool{}, []string{serving, fake}
	for len(next) > 0 {
		name := next[0]
		next = next[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		next = append(next, imports[name]...)
	}
	for _, name := range []string{"internal/aieval", "internal/aideploy", "internal/aigateway", "internal/cli", "internal/config"} {
		if seen[name] {
			t.Errorf("the serving switch reaches %s", name)
		}
	}
}

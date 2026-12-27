package aiserving

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

const (
	journalSchema = "dot.ai.serving.journal/v1"
	journalFile   = "serving.json"
	lockDir       = "serving.lock"
)

var (
	// ErrLocked: another switch or recovery uses the journal directory.
	ErrLocked = errors.New("another serving switch is running. Wait for it to finish")
	// ErrUnsettled: the last switch on the host has not ended.
	ErrUnsettled = errors.New("the last serving switch on this host is not settled. Recover it first")
	// ErrJournal: the journal cannot be read or written. A file that is not
	// valid is never rewritten.
	ErrJournal = errors.New("the serving journal is not usable. It must be a valid file (mode 0600) in an existing directory (mode 0700), both must belong to you, neither may be a link, and nothing else may change the file during a switch. Name the directory by its absolute path, without \"..\" or a slash at the end")
)

// journalError is a failure with its own next step that counts as ErrJournal.
type journalError string

func (e journalError) Error() string        { return string(e) }
func (e journalError) Is(target error) bool { return target == ErrJournal }

const (
	// None has the cause in it, which could name a path.
	errUnfit   journalError = "the serving journal entry does not fit the changes of the switch and was not written. The file still has the entry from before. If that one is not settled, inspect the host and recover it. Report this as a defect of dot"
	errRelease              = "the serving journal lock could not be removed. The returned state still holds. Check that the journal directory has mode 0700 and is writable, end the process that %s, then recover the host"
	errWrite   journalError = "the serving journal or its lock could not be written. Check the free space and the write access of its directory, then retry. After a switch that has begun, recover the host"
)

// errLock is about something under a name that the lock helper uses.
func errLock(name string) error {
	return journalError("something that is not a lock has the name " + name + " in the journal directory, or is in the lock directory of that name, and it was left as it is. Move it away or name another directory, then retry")
}

// EntryState is the state of the last switch on a host.
type EntryState string

const (
	StateRunning          EntryState = "running"
	StateKept             EntryState = "kept"
	StateRestored         EntryState = "restored"
	StateRecoveryRequired EntryState = "recovery-required"
)

// Settled reports whether nothing is left to recover.
func (s EntryState) Settled() bool { return s == StateKept || s == StateRestored }

// Entry is the journal of the last switch on one host. It holds labels and IDs
// only.
type Entry struct {
	Host       string      `json:"host"`
	Service    string      `json:"service"`
	Second     string      `json:"second_service,omitempty"`
	Transition Transition  `json:"transition"`
	Keep       bool        `json:"keep"`
	Launch     string      `json:"launch"`
	Restart    string      `json:"restart_policy,omitempty"`
	Before     Instance    `json:"before"`
	Others     []Neighbor  `json:"others,omitempty"`
	Operations []Operation `json:"operations,omitempty"`
	State      EntryState  `json:"state"`
	FailedStep Step        `json:"failed_step,omitempty"`
	StartedAt  time.Time   `json:"started_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

// Instance is the service as it was before the switch.
type Instance struct {
	State      RunState `json:"state"`
	Generation string   `json:"generation,omitempty"`
	Launch     string   `json:"launch,omitempty"`
	Restart    string   `json:"restart_policy,omitempty"`
}

// Neighbor is another service on the host as it was before the switch.
type Neighbor struct {
	Service    string   `json:"service"`
	State      RunState `json:"state"`
	Generation string   `json:"generation,omitempty"`
}

// Kind is a kind of change.
type Kind string

const (
	KindRestart Kind = "set-restart"
	KindStop    Kind = "stop"
	KindStart   Kind = "start"
)

// Operation is one change. It is written before the change is sent, and again
// with Seen afterwards.
type Operation struct {
	ID         string    `json:"op"`
	Kind       Kind      `json:"kind"`
	Service    string    `json:"service"`
	Generation string    `json:"generation,omitempty"` // for a start, the one it made
	Launch     string    `json:"launch,omitempty"`
	Policy     string    `json:"policy,omitempty"`
	Previous   string    `json:"previous_policy,omitempty"`
	Restoring  bool      `json:"restoring,omitempty"`
	Seen       Seen      `json:"seen,omitempty"`
	At         time.Time `json:"at"`
}

type journalDocument struct {
	Schema  string  `json:"schema"`
	Entries []Entry `json:"entries"`
}

type journal struct {
	dir      string
	document journalDocument
	// file is what this run last read or wrote, or nil without a file.
	file    []byte
	release func() error
}

// openJournal takes the lock and reads the journal. The directory belongs to
// the caller and is not created.
func openJournal(dir string) (*journal, error) {
	// The check and every later access must mean the same directory. A path with
	// "..", or a slash at its end, could lead past a link.
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, ErrJournal
	}
	if err := checkJournalDir(dir); err != nil {
		return nil, err
	}
	// The lock helper moves an abandoned lock to the second name and removes
	// what is there, before and after that.
	for _, name := range []string{lockDir, fmt.Sprintf("%s.stale.%d", lockDir, os.Getpid())} {
		if err := checkLockDir(dir, name); err != nil {
			return nil, err
		}
	}
	release, err := fileutil.AcquirePIDLockChecked(filepath.Join(dir, lockDir), fileutil.LockOptions{Label: "another serving switch is running"})
	if errors.Is(err, fileutil.ErrLockHeld) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, errWrite
	}
	j := &journal{dir: dir, release: release}
	if j.document, j.file, err = readJournal(filepath.Join(dir, journalFile)); err != nil {
		return nil, j.close(err, "reported this error")
	}
	return j, nil
}

// close releases the lock and adds to err when that fails.
func (j *journal) close(err error, owner string) error {
	if j.release() != nil {
		return errors.Join(err, journalError(fmt.Sprintf(errRelease, owner))) // The cause has a path in it.
	}
	return err
}

// checkLockDir accepts a name that is free, or a directory with only the files
// of a lock in it. The helper would remove anything else, and it reads the
// process ID, where a FIFO would never answer.
func checkLockDir(dir, name string) error {
	path := filepath.Join(dir, name)
	lock, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return ErrJournal
	}
	if !lock.IsDir() {
		return errLock(name)
	}
	entries, err := os.ReadDir(path)
	if err != nil && !os.IsNotExist(err) {
		return ErrJournal
	}
	for _, entry := range entries {
		if file := entry.Name(); file != "lock.pid" && file != "lock.pid.tmp" || !entry.Type().IsRegular() {
			return errLock(name)
		}
	}
	return nil
}

// writeJournal puts the journal in place in one step. Tests replace it.
var writeJournal = func(path string, data []byte) error {
	return dotexec.NewRunner(false, slog.New(slog.DiscardHandler)).WriteFileAtomic(path, data, 0o600)
}

// journalOwner is who must own the directory and the file. Tests replace it.
var journalOwner = os.Geteuid

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == journalOwner()
}

func checkJournalDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || !owned(info) {
		return ErrJournal
	}
	return nil
}

// checkJournalFile accepts a file that is not there yet.
func checkJournalFile(path string) (exists bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !owned(info) {
		return false, ErrJournal
	}
	return true, nil
}

// readJournal also returns the content of the file, or nil without a file.
func readJournal(path string) (journalDocument, []byte, error) {
	empty := journalDocument{Schema: journalSchema}
	if exists, err := checkJournalFile(path); err != nil || !exists {
		return empty, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return empty, nil, ErrJournal
	}
	var document journalDocument
	if json.Unmarshal(data, &document) != nil || !document.valid() {
		return empty, nil, ErrJournal
	}
	// Only this package writes the file. Any other form, such as an unknown or
	// repeated field, does not come back as the same bytes.
	if again, err := document.encode(); err != nil || !bytes.Equal(again, data) {
		return empty, nil, ErrJournal
	}
	return document, data, nil
}

func (d journalDocument) encode() ([]byte, error) {
	data, err := json.MarshalIndent(d, "", "  ")
	return append(data, '\n'), err
}

func (d journalDocument) valid() bool {
	if d.Schema != journalSchema {
		return false
	}
	for i, e := range d.Entries {
		if !e.valid() || i > 0 && d.Entries[i-1].Host >= e.Host {
			return false
		}
	}
	return true
}

func (e Entry) valid() bool {
	labels, tokens := []string{e.Host, e.Service}, []string{e.Launch}
	optional := func(texts ...string) {
		for _, text := range texts {
			if text != "" {
				tokens = append(tokens, text)
			}
		}
	}
	if e.Second != "" {
		labels = append(labels, e.Second)
	}
	optional(e.Restart, string(e.FailedStep), e.Before.Generation, e.Before.Launch, e.Before.Restart)
	if e.Before.State == Running {
		tokens = append(tokens, e.Before.Generation, e.Before.Launch, e.Before.Restart)
	}
	states := []RunState{e.Before.State}
	for _, n := range e.Others {
		labels, states = append(labels, n.Service), append(states, n.State)
		optional(n.Generation)
		if n.State == Running {
			tokens = append(tokens, n.Generation)
		}
	}
	for _, op := range e.Operations {
		if !slices.Contains([]Kind{KindRestart, KindStop, KindStart}, op.Kind) ||
			!slices.Contains([]Seen{"", SeenPlanned, SeenBefore, SeenForeign, SeenUnknown}, op.Seen) {
			return false
		}
		labels, tokens = append(labels, op.Service), append(tokens, op.ID)
		optional(op.Generation, op.Launch, op.Policy, op.Previous)
	}
	for _, label := range labels {
		if !validLabel(label) {
			return false
		}
	}
	for _, token := range tokens {
		if !validToken(token) {
			return false
		}
	}
	for _, state := range states {
		if state != Running && state != Stopped && state != Absent {
			return false
		}
	}
	return (e.Transition == SideBySide || e.Transition == Exclusive) &&
		(e.State == StateRunning || e.State == StateRecoveryRequired || e.State.Settled()) &&
		e.fits() && e.settledAsShown()
}

// fits reports whether the parts of the entry agree: only a service that ran
// has an instance to put back, and every change is one that the plan or its
// restore makes. A recovery tells its own instances from others by them.
func (e *Entry) fits() bool {
	ran := e.Before.State == Running
	if !ran && e.Before != (Instance{State: e.Before.State}) || (e.Second != "") != (ran && e.Transition == SideBySide) {
		return false
	}
	for _, n := range e.Others {
		if n.State != Running && n.Generation != "" {
			return false
		}
	}
	name := e.Service
	if e.Second != "" {
		name = e.Second
	}
	for _, op := range e.Operations {
		onOld := ran && op.Service == e.Service
		old := onOld && op.Generation == e.Before.Generation
		if op.Kind == KindStart && op.Seen == SeenPlanned && op.Generation == "" {
			return false
		}
		if op.Kind != KindStart && op.Generation == "" {
			return false // It names no instance.
		}
		var ok bool
		switch {
		case op.Kind == KindStart && op.Restoring:
			ok = onOld && op.Launch == e.Before.Launch
		case op.Kind == KindStart:
			ok = op.Service == name && op.Launch == e.Launch
		case op.Kind == KindStop && op.Restoring:
			ok = op.Service == name
		case op.Kind == KindStop:
			ok = old
		case op.Restoring:
			ok = onOld && op.Policy == e.Before.Restart
		default:
			ok = old && op.Policy == RestartNo && op.Previous == e.Before.Restart ||
				e.Keep && op.Service == name && op.Policy == e.Restart && op.Previous == RestartNo
		}
		if !ok {
			return false
		}
	}
	return true
}

// settledAsShown reports whether the changes of a kept entry led to it. An open
// entry can end anywhere. For a restored one the last reading decided, not the
// changes: the old instance may be back without a start of the restore.
func (e *Entry) settledAsShown() bool {
	if e.State == StateKept {
		// Every change of the plan, in its order and seen in effect.
		want := []Kind{KindStart, KindRestart}
		if e.Before.State == Running {
			want = []Kind{KindRestart, KindStop, KindStart, KindRestart}
			if e.Second != "" {
				want = []Kind{KindStart, KindRestart, KindStop, KindRestart}
			}
		}
		if !e.Keep || e.FailedStep != "" || len(e.Operations) != len(want) {
			return false
		}
		made := ""
		for i, op := range e.Operations {
			if op.Kind != want[i] || op.Restoring || op.Seen != SeenPlanned {
				return false
			}
			if op.Kind == KindStart {
				made = op.Generation
			}
		}
		last := e.Operations[len(want)-1]
		return last.Generation == made && last.Policy == e.Restart
	}
	return true
}

func compareHost(a, b Entry) int { return strings.Compare(a.Host, b.Host) }

func (j *journal) find(host string) (Entry, bool) {
	i, ok := slices.BinarySearchFunc(j.document.Entries, Entry{Host: host}, compareHost)
	if !ok {
		return Entry{}, false
	}
	return j.document.Entries[i], true
}

// save puts the entry in the place of the one of its host. The file holds the
// old or the new journal whole. This is the only write of the journal, and it
// repeats the checks of the directory and the file: the writer keeps the mode
// of the file it replaces, so a mode that changed meanwhile would stay and the
// next recovery would refuse the journal. A file that is gone, or that is not
// the one this run last read or wrote, is left as it is. last runs right before
// the write; its error ends the save.
//
// What the reader would refuse is not written: one such entry would block every
// host in the file.
func (j *journal) save(e Entry, last func() error) error {
	next := journalDocument{Schema: journalSchema, Entries: slices.Clone(j.document.Entries)}
	e.Operations = slices.Clone(e.Operations)
	if i, ok := slices.BinarySearchFunc(next.Entries, e, compareHost); ok {
		next.Entries[i] = e
	} else {
		next.Entries = slices.Insert(next.Entries, i, e)
	}
	if !next.valid() {
		return errUnfit
	}
	data, err := next.encode()
	if err != nil {
		return ErrJournal
	}
	path := filepath.Join(j.dir, journalFile)
	if err := checkJournalDir(j.dir); err != nil {
		return err
	}
	exists, err := checkJournalFile(path)
	if err != nil {
		return err
	}
	if exists != (j.file != nil) {
		return ErrJournal
	}
	if exists {
		if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, j.file) {
			return ErrJournal
		}
	}
	if err := last(); err != nil {
		return err
	}
	if err := writeJournal(path, data); err != nil {
		return errWrite
	}
	j.document, j.file = next, data
	return nil
}

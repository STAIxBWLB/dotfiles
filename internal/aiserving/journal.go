package aiserving

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	ErrJournal = errors.New("the serving journal is not usable. It must be a valid owner-only file (mode 0600) in an existing owner-only directory (mode 0700), and neither may be a link. Name the directory by its absolute path, without \"..\" or a slash at the end")
)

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
	release  func()
}

// openJournal takes the lock and reads the journal. The directory belongs to
// the caller and is not created.
func openJournal(dir string) (*journal, error) {
	// The check and every later access must mean the same directory. A path with
	// "..", or a slash at its end, could lead past a link.
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, ErrJournal
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, ErrJournal
	}
	// The lock helper reads the process ID. A FIFO there would never answer.
	pid, err := os.Lstat(filepath.Join(dir, lockDir, "lock.pid"))
	if err == nil && !pid.Mode().IsRegular() {
		return nil, ErrJournal
	}
	release, err := fileutil.AcquirePIDLock(filepath.Join(dir, lockDir), fileutil.LockOptions{Label: "another serving switch is running"})
	if errors.Is(err, fileutil.ErrLockHeld) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, ErrJournal
	}
	document, err := readJournal(filepath.Join(dir, journalFile))
	if err != nil {
		release()
		return nil, err
	}
	return &journal{dir: dir, document: document, release: release}, nil
}

func readJournal(path string) (journalDocument, error) {
	empty := journalDocument{Schema: journalSchema}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return empty, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return empty, ErrJournal
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return empty, ErrJournal
	}
	var document journalDocument
	if json.Unmarshal(data, &document) != nil || !document.valid() {
		return empty, ErrJournal
	}
	// Only this package writes the file. Any other form, such as an unknown or
	// repeated field, does not come back as the same bytes.
	if again, err := document.encode(); err != nil || !bytes.Equal(again, data) {
		return empty, ErrJournal
	}
	return document, nil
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
		(e.State != StateKept || e.Keep) && e.Keep == (e.Restart != "") &&
		(e.Second != "") == (e.Transition == SideBySide && e.Before.State == Running) && e.Second != e.Service &&
		e.operationsFit()
}

// newName is the service name of the instance that the switch starts.
func (e *Entry) newName() string {
	if e.Second != "" {
		return e.Second
	}
	return e.Service
}

// operationsFit reports whether every operation is one that this switch or its
// restore sends. A recovery goes by them to tell its own instances from others.
func (e *Entry) operationsFit() bool {
	ids, started, restoring := map[string]bool{}, false, false
	was := e.Before
	for _, op := range e.Operations {
		if ids[op.ID] || restoring && !op.Restoring {
			return false
		}
		ids[op.ID], restoring = true, op.Restoring
		old := was.State == Running && op.Service == e.Service
		fits := false
		switch op.Kind {
		case KindStart:
			if op.Restoring {
				fits = old && op.Launch == was.Launch
			} else {
				fits = !started && op.Service == e.newName() && op.Launch == e.Launch
				started = true
			}
			fits = fits && (op.Seen != SeenPlanned || op.Generation != "")
		case KindStop:
			if op.Restoring {
				fits = started && op.Service == e.newName() && op.Generation != "" && op.Generation != was.Generation
			} else {
				fits = old && op.Generation == was.Generation
			}
		case KindRestart:
			if op.Restoring {
				fits = old && op.Generation != "" && op.Policy == was.Restart
			} else {
				fits = old && op.Generation == was.Generation && op.Previous == was.Restart && op.Policy == RestartNo ||
					e.Keep && started && op.Service == e.newName() && op.Generation != "" && op.Previous == RestartNo && op.Policy == e.Restart
			}
		}
		if !fits {
			return false
		}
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
// old or the new journal whole.
func (j *journal) save(e Entry) error {
	next := journalDocument{Schema: journalSchema, Entries: slices.Clone(j.document.Entries)}
	e.Operations = slices.Clone(e.Operations)
	if i, ok := slices.BinarySearchFunc(next.Entries, e, compareHost); ok {
		next.Entries[i] = e
	} else {
		next.Entries = slices.Insert(next.Entries, i, e)
	}
	data, err := next.encode()
	if err != nil {
		return ErrJournal
	}
	runner := dotexec.NewRunner(false, slog.New(slog.DiscardHandler))
	if err := runner.WriteFileAtomic(filepath.Join(j.dir, journalFile), data, 0o600); err != nil {
		return ErrJournal
	}
	j.document = next
	return nil
}

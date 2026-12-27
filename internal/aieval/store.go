package aieval

import (
	"encoding/json"
	"errors"
	"fmt"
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
	acceptedSet   = "accepted"
	quarantineSet = "quarantine"
)

type Store struct {
	home string
	dir  string
}

// stateDir is the AI state directory, as a path from the home.
const stateDir = ".local/share/dotfiles/ai"

func NewStore(home string) Store {
	if !filepath.IsAbs(home) {
		return Store{}
	}
	home = filepath.Clean(home)
	return Store{home: home, dir: filepath.Join(home, stateDir, "eval")}
}

type StoredRun struct {
	Run
	Reasons []string `json:"quarantine_reasons,omitempty"`
}

type records struct {
	accepted    map[string]StoredRun
	quarantined map[string]StoredRun
	// reserved holds the IDs of trials that have a journal. Only the trial
	// itself may store a run under such an ID.
	reserved map[string]bool
}

func (r records) set(quarantined bool) map[string]StoredRun {
	if quarantined {
		return r.quarantined
	}
	return r.accepted
}

func (s Store) checkHome() error {
	if s.dir == "" {
		return errors.New("evaluation home is missing or relative. Pass --home with an absolute path")
	}
	return nil
}

func (s Store) load() (records, error) {
	if err := s.checkHome(); err != nil {
		return records{}, err
	}
	accepted, err := s.loadSet(false)
	if err != nil {
		return records{}, err
	}
	quarantined, err := s.loadSet(true)
	return records{accepted: accepted, quarantined: quarantined}, err
}

func (s Store) loadSet(quarantined bool) (map[string]StoredRun, error) {
	dir := s.setPath(quarantined)
	found := make(map[string]StoredRun)
	if err := s.checkStoreDir(dir); err != nil {
		if os.IsNotExist(err) {
			return found, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, withCause("cannot list evaluation records. Check the evaluation store permissions", err)
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue // A writer can have a temp file while a read is in progress.
		}
		if !validID.MatchString(name) {
			return nil, errors.New("invalid evaluation store record name. Restore the store from an export")
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return nil, fmt.Errorf("record %s is not a private regular file. Restore its file or permissions", name)
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		var record StoredRun
		if err != nil || json.Unmarshal(data, &record) != nil || record.ID != name || record.validate() != nil ||
			(len(record.Reasons) > 0) != quarantined {
			return nil, fmt.Errorf("cannot read evaluation record %s. Restore it from an export or check its permissions", name)
		}
		found[name] = record
	}
	return found, nil
}

func (s Store) setPath(quarantined bool) string {
	if quarantined {
		return filepath.Join(s.dir, quarantineSet)
	}
	return filepath.Join(s.dir, acceptedSet)
}

// Inspect from the selected home down, stopping at the first symlink or
// missing component. Checking only the leaf would follow symlinked parents.
// ponytail: this preflight assumes the store tree is stable during the command.
// If concurrent filesystem tampering must be supported, use os.Root throughout
// the store, including its shared lock and atomic writer.
func (s Store) checkStoreDir(path string) error {
	relative, err := filepath.Rel(s.home, path)
	if err != nil || !filepath.IsLocal(relative) {
		return errors.New("evaluation store is outside the selected home. Check the --home path")
	}
	parent := s.home
	for component := range strings.SplitSeq(relative, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		info, err := os.Lstat(parent)
		if os.IsNotExist(err) {
			return err
		}
		if err != nil {
			return withCause("cannot inspect the evaluation store directory. Check its parent directories and permissions", err)
		}
		if !info.IsDir() {
			return errors.New("evaluation store path contains a symlink or non-directory. Use real directories under the selected home")
		}
		if (parent == s.dir || parent == path) && info.Mode().Perm() != 0700 {
			return errors.New("evaluation store requires private directories. Set the store and its record directories to mode 0700")
		}
	}
	return nil
}

func (s Store) makePrivateDir(path string) error {
	err := s.checkStoreDir(path)
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return withCause("cannot create the evaluation store directory. Check its parent directory and permissions", err)
	}
	return s.checkStoreDir(path)
}

var errStoreLocked = errors.New("another evaluation import is running. Retry when it finishes")

// lockForTrial waits for the store. A trial shares it with imports and with
// other trials, and must not lose its result to a lock held for a moment.
func (s Store) lockForTrial() (func(), error) {
	const wait, step = 30 * time.Second, 20 * time.Millisecond
	for deadline := time.Now().Add(wait); ; time.Sleep(step) {
		release, err := s.lock()
		if !errors.Is(err, errStoreLocked) || time.Now().After(deadline) {
			return release, err
		}
	}
}

func (s Store) lock() (func(), error) {
	if err := s.makePrivateDir(s.dir); err != nil {
		return nil, err
	}
	lockDir := filepath.Join(s.dir, ".import.lock")
	if err := checkLock(lockDir); err != nil {
		return nil, err
	}
	release, err := privateLock(lockDir, "another evaluation import is running")
	if err != nil {
		if errors.Is(err, fileutil.ErrLockHeld) {
			return nil, errStoreLocked
		}
		return nil, withCause("cannot lock the evaluation store. Check its permissions and retry", err)
	}
	return release, nil
}

// privateLock takes a lock with the modes of the store: the shared helper
// leaves them to the umask.
func privateLock(dir, label string) (func(), error) {
	release, err := fileutil.AcquirePIDLock(dir, fileutil.LockOptions{Label: label})
	if err != nil {
		return nil, err
	}
	if err := errors.Join(os.Chmod(dir, 0700), os.Chmod(filepath.Join(dir, "lock.pid"), 0600)); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (s Store) save(change pendingRecord) error {
	dir := s.setPath(change.quarantined)
	if err := s.makePrivateDir(dir); err != nil {
		return err
	}
	data, err := json.Marshal(change.record)
	if err != nil {
		return fmt.Errorf("cannot encode evaluation record %s. Check the input values and retry", change.record.ID)
	}
	runner := dotexec.NewRunner(false, slog.Default())
	path := filepath.Join(dir, change.record.ID+".json")
	if err := runner.WriteFileAtomic(path, append(data, '\n'), 0600); err != nil {
		return withCause(fmt.Sprintf("cannot save evaluation record %s. Check store permissions and retry the import", change.record.ID), err)
	}
	return nil
}

type ImportSummary struct {
	Schema string        `json:"schema"`
	DryRun bool          `json:"dry_run"`
	Files  []FileOutcome `json:"files"`
}

type FileOutcome struct {
	File    string       `json:"file"`
	Outcome string       `json:"outcome"`
	Reason  string       `json:"reason,omitempty"`
	Runs    []RunOutcome `json:"runs,omitempty"`
}

type RunOutcome struct {
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

type pendingRecord struct {
	record      StoredRun
	quarantined bool
	index       int
}

var ErrFilesRefused = errors.New("one or more evaluation files were refused. Check the import summary and retry the refused files")

func (s Store) Import(paths []string, dryRun bool) (ImportSummary, error) {
	return s.importFiles(paths, dryRun, "")
}

// importFiles is Import with the ID of the trial that is storing its own run,
// or "".
func (s Store) importFiles(paths []string, dryRun bool, owner string) (ImportSummary, error) {
	summary := ImportSummary{Schema: "dot.ai.eval.import/v1", DryRun: dryRun, Files: []FileOutcome{}}
	if err := s.checkHome(); err != nil {
		return summary, err
	}
	var loaded *records
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	refused := false
	for i, path := range paths {
		outcome := FileOutcome{File: filepath.Base(path)}
		data, err := readInput(path)
		var file Document
		if err == nil {
			file, err = Decode(data, strings.EqualFold(filepath.Ext(path), ".csv"))
		}
		if err != nil {
			outcome.Outcome, outcome.Reason = "refused", err.Error()
			summary.Files = append(summary.Files, outcome)
			refused = true
			continue
		}
		if loaded == nil {
			if !dryRun {
				if release, err = s.lock(); owner != "" && errors.Is(err, errStoreLocked) {
					release, err = s.lockForTrial()
				}
			}
			if err == nil {
				var initial records
				if initial, err = s.load(); err == nil {
					initial.reserved, err = s.journaledIDs(owner)
				}
				loaded = &initial
			}
			if err != nil {
				summary.markPending(paths[i:])
				return summary, err
			}
		}
		provenance := Provenance{
			SourceName: outcome.File, SourceSHA256: FileDigest(data),
			ImportedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		outcome.Outcome = "applied"
		changes, err := loaded.plan(file, provenance, &outcome)
		if err != nil {
			outcome.Outcome, outcome.Reason = "refused", err.Error()
			summary.Files = append(summary.Files, outcome)
			refused = true
			continue
		}
		for _, change := range changes {
			if !dryRun {
				if err := s.save(change); err != nil {
					outcome.Outcome, outcome.Reason = "incomplete", err.Error()
					markRunsPending(outcome.Runs[change.index:])
					summary.Files = append(summary.Files, outcome)
					summary.markPending(paths[i+1:])
					return summary, err
				}
			}
			loaded.set(change.quarantined)[change.record.ID] = change.record
		}
		summary.Files = append(summary.Files, outcome)
	}
	if refused {
		return summary, ErrFilesRefused
	}
	return summary, nil
}

func readInput(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("cannot open the evaluation input as a regular file. Check its path and permissions")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read the evaluation file. Check its path and permissions")
	}
	return data, nil
}

func (s *ImportSummary) markPending(paths []string) {
	for _, path := range paths {
		s.Files = append(s.Files, FileOutcome{File: filepath.Base(path), Outcome: "not applied"})
	}
}

func markRunsPending(runs []RunOutcome) {
	for i := range runs {
		runs[i].Outcome, runs[i].Reason = "not applied", ""
	}
}

func (r records) plan(doc Document, provenance Provenance, outcome *FileOutcome) ([]pendingRecord, error) {
	outcome.Runs = make([]RunOutcome, len(doc.Runs))
	for i, run := range doc.Runs {
		outcome.Runs[i] = RunOutcome{ID: run.ID, Outcome: "not applied"}
	}
	var changes []pendingRecord
	for i, run := range doc.Runs {
		change, status, reason, err := r.classify(run, provenance)
		if err != nil {
			markRunsPending(outcome.Runs)
			outcome.Runs[i].Outcome, outcome.Runs[i].Reason = "refused", err.Error()
			return nil, err
		}
		outcome.Runs[i].Outcome, outcome.Runs[i].Reason = status, reason
		if change != nil {
			change.index = i
			changes = append(changes, *change)
		}
	}
	known := make(map[string]bool)
	for _, change := range changes {
		if !change.quarantined {
			known[change.record.ID] = true
		}
	}
	for _, change := range changes {
		run := change.record
		if run.RerunOf != "" && !change.quarantined && !known[run.RerunOf] && r.accepted[run.RerunOf].ID == "" {
			outcome.Runs[change.index].Reason = "rerun_of is unresolved: " + run.RerunOf
		}
	}
	return changes, nil
}

const alreadyImported = "already imported"

const privateChecksumMismatch = "declared private_checksum differs from the computed checksum"

func (r records) classify(run Run, provenance Provenance) (*pendingRecord, string, string, error) {
	public, err := run.publicDigest()
	if err != nil {
		return nil, "", "", errors.New("cannot compute evaluation checksum. Check the run's values and retry")
	}
	private, err := run.privateDigest()
	if err != nil {
		return nil, "", "", errors.New("cannot compute private checksum. Check the run's private values and retry")
	}
	reasons := quarantineReasons(run, public, private)
	if run.Provenance == nil {
		run.Provenance = &provenance
	}
	if len(reasons) > 0 {
		return r.quarantine(run, reasons)
	}
	existing, found := r.accepted[run.ID]
	if !found && r.reserved[run.ID] {
		return nil, "", "", fmt.Errorf("run ID %s belongs to a trial that is not finished. Wait for it or close it with dot ai eval run PLAN-FILE --close, or import the run under a new ID", run.ID)
	}
	if !found {
		run.Checksum, run.PrivateChecksum = public, private
		return &pendingRecord{record: StoredRun{Run: run}}, "stored", "", nil
	}
	switch {
	case existing.Checksum != public:
		return nil, "", "", fmt.Errorf("run %s conflicts with an accepted run. Import the changed run under a new ID, with rerun_of if it repeats the original", run.ID)
	case private == "" || existing.PrivateChecksum == private:
		return nil, alreadyImported, "", nil
	case existing.PrivateChecksum != "":
		return nil, "", "", fmt.Errorf("run %s conflicts with stored private content. Give the changed run a new ID", run.ID)
	default:
		upgraded := existing
		upgraded.Cases = slices.Clone(existing.Cases)
		privateByCase := make(map[string]*Private, len(run.Cases))
		for _, c := range run.Cases {
			privateByCase[c.ID] = c.Private
		}
		for i := range upgraded.Cases {
			upgraded.Cases[i].Private = privateByCase[upgraded.Cases[i].ID]
		}
		upgraded.PrivateChecksum = private
		return &pendingRecord{record: upgraded}, "private content added", "", nil
	}
}

func (r records) quarantine(run Run, reasons []string) (*pendingRecord, string, string, error) {
	reason := strings.Join(reasons, "; ")
	if existing, found := r.quarantined[run.ID]; found {
		before, after := existing.Run, run
		before.Provenance, after.Provenance = nil, nil
		left, leftErr := contentDigest(before)
		right, rightErr := contentDigest(after)
		if leftErr == nil && rightErr == nil && left == right {
			return nil, "already quarantined", reason, nil
		}
		return nil, "", "", fmt.Errorf("run %s conflicts with a quarantined record. Correct the run or give it a new ID", run.ID)
	}
	return &pendingRecord{quarantined: true, record: StoredRun{run, reasons}}, "quarantined", reason, nil
}

func quarantineReasons(run Run, public, private string) []string {
	var reasons []string
	for _, total := range run.Totals {
		count, passes := countCases(run.Cases, total)
		if count > 0 && ((total.Cases != nil && *total.Cases != count) ||
			(total.Passed != nil && *total.Passed != passes)) {
			reasons = append(reasons, "declared totals disagree with case observations")
			break
		}
	}
	if run.Checksum != "" && run.Checksum != public {
		reasons = append(reasons, "declared checksum differs from the computed checksum")
	}
	if run.PrivateChecksum != "" && run.PrivateChecksum != private {
		reasons = append(reasons, privateChecksumMismatch)
	}
	return reasons
}

func countCases(cases []Case, total Total) (count, passes int64) {
	for _, c := range cases {
		if c.Kind == total.Kind && (total.Category == "" || c.Category == total.Category) {
			count++
			if c.Status == "pass" {
				passes++
			}
		}
	}
	return count, passes
}

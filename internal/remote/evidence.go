package remote

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// A plan and a receipt say nothing about the command, so two commands under one
// plan ID look the same to a reader. With --correlate, a run also keeps a
// record on this machine that binds its receipt to the command, and gives the
// caller a random handle for it. The command's fingerprint stays in that
// record: a short command can be guessed from its hash, so no output carries it.

const (
	evidenceSchema    = "dot.remote.evidence/v1"
	correlationSchema = "dot.remote.correlation/v1"
	commandSchema     = "dot.remote.command/v1"

	// evidencePending is the state of a record whose launch has not reported.
	// It stays when the process was killed, so it is never read as a pass.
	evidencePending = "pending"
	evidenceMaxAge  = 30 * 24 * time.Hour
	maxEvidenceSize = 64 << 10
)

var (
	correlationPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	handlePattern      = regexp.MustCompile(`^[a-f0-9]{32}$`)
	// evidenceTemp is the name WriteFileAtomic gives its temporary file: the
	// number is a decimal without a leading zero.
	evidenceTemp = regexp.MustCompile(`^\.dot-write-(0|[1-9][0-9]*)$`)
)

// ValidCorrelation reports whether id may be passed to --correlate.
func ValidCorrelation(id string) bool { return correlationPattern.MatchString(id) }

// evidenceRecord is the local file. It never holds the arguments, an
// environment value or the SSH destination.
type evidenceRecord struct {
	Schema      string     `json:"schema"`
	Handle      string     `json:"handle"`
	Correlation string     `json:"correlation_id"`
	Operation   string     `json:"operation"`
	PlanID      *string    `json:"plan_id"`
	Command     string     `json:"command_sha256"`
	State       string     `json:"state"`
	Exit        *int       `json:"exit_status"`
	Created     time.Time  `json:"created_at"`
	Started     *time.Time `json:"started_at"`
	Ended       *time.Time `json:"ended_at"`
}

// correlationLine is the public part of a finished record.
type correlationLine struct {
	Schema      string  `json:"schema"`
	Correlation string  `json:"correlation_id"`
	Handle      string  `json:"handle"`
	Operation   string  `json:"operation"`
	PlanID      *string `json:"plan_id"`
	State       string  `json:"state"`
	Exit        *int    `json:"exit_status"`
}

// commandIdentity fingerprints a command as CommandScript runs it: one argument
// is a shell script, several are an argv.
func commandIdentity(operation string, command []string) string {
	mode := "argv"
	if len(command) == 1 {
		mode = "shell"
	}
	// Arguments are bytes, not text: as strings, JSON would replace every
	// invalid UTF-8 byte with one character and two commands could match.
	args := make([][]byte, len(command))
	for i, arg := range command {
		args[i] = []byte(arg)
	}
	data, _ := json.Marshal(struct {
		Schema    string   `json:"schema"`
		Operation string   `json:"operation"`
		Mode      string   `json:"mode"`
		Args      [][]byte `json:"args"`
	}{commandSchema, operation, mode, args}) // These field types always encode.
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// evidencePath sits beside the admission state root, like sentRoot. It is empty
// when there is no state directory, and then there are no records either.
func (d Deps) evidencePath() string {
	if d.StoreErr != nil || d.Store == nil || d.Store.Root == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(d.Store.Root), "remote-evidence")
}

// refuseEvidenceSource refuses a source that would send the evidence records
// to the host. source is already resolved. Ancestors are compared as files, so
// a link or another spelling of the same directory does not hide it.
func (d Deps) refuseEvidenceSource(source string) error {
	root := d.evidencePath()
	if root == "" {
		return nil
	}
	resolved := resolveNearest(root)
	if !hasAncestor(resolved, source) && !hasAncestor(source, resolved) {
		return nil
	}
	return fmt.Errorf("refusing to send %s: it contains or lies inside %s, whose records stay on this machine; pass a checkout outside it", source, root)
}

// hasAncestor reports whether ancestor is path or a directory above it.
func hasAncestor(path, ancestor string) bool {
	want, err := os.Stat(ancestor)
	if err != nil {
		return false
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, want) {
			return true
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

// evidenceRoot is the directory for reading and writing records. Records are
// written and deleted in it, so a link to another directory is refused.
func (d Deps) evidenceRoot() (string, error) {
	if d.StoreErr != nil {
		return "", d.StoreErr
	}
	if d.Store == nil || d.Store.Root == "" {
		return "", errors.New("no state directory to keep it in")
	}
	root := d.evidencePath()
	if info, err := os.Lstat(root); err == nil && !info.IsDir() {
		return "", fmt.Errorf("%s is a link or a file, not a directory: move it away", root)
	}
	return root, nil
}

func (d Deps) writeEvidence(record evidenceRecord) error {
	root, err := d.evidenceRoot()
	if err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return err
	}
	runner := d.Runner
	if runner == nil {
		runner = exec.NewProbeRunner()
	}
	return runner.WriteFileAtomic(filepath.Join(root, record.Handle+".json"), append(data, '\n'), 0o600)
}

func (d Deps) readEvidence(handle string) (evidenceRecord, error) {
	unknown := fmt.Errorf("no remote evidence for this handle on this machine: pass the handle of a dot.remote.correlation/v1 line printed here in the last %d days, or run the command again with --correlate",
		int(evidenceMaxAge.Hours()/24))
	if !handlePattern.MatchString(handle) {
		return evidenceRecord{}, unknown
	}
	root, err := d.evidenceRoot()
	if err != nil {
		return evidenceRecord{}, fmt.Errorf("reading remote evidence: %w", err)
	}
	name := filepath.Join(root, handle+".json")
	unreadable := func(err error) error {
		return fmt.Errorf("reading remote evidence: %w; check that you own %s and can read the files in it", err, root)
	}
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return evidenceRecord{}, unknown
	}
	if err != nil {
		return evidenceRecord{}, unreadable(err)
	}
	invalid := fmt.Errorf("the remote evidence record %s is not valid: run the command again with --correlate", name)
	if !info.Mode().IsRegular() || info.Size() > maxEvidenceSize {
		return evidenceRecord{}, invalid
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return evidenceRecord{}, unreadable(err)
	}
	record, ok := decodeEvidence(data, handle)
	if !ok {
		return evidenceRecord{}, invalid
	}
	// The receipt says passed only for a started command that exited 0.
	if record.State == "passed" && (record.Started == nil || record.Exit == nil || *record.Exit != 0) {
		return evidenceRecord{}, invalid
	}
	return record, nil
}

// decodeEvidence reports whether data is the record that handle names.
func decodeEvidence(data []byte, handle string) (evidenceRecord, bool) {
	var record evidenceRecord
	err := json.Unmarshal(data, &record)
	return record, err == nil && record.Schema == evidenceSchema && record.Handle == handle
}

// pruneEvidence deletes records older than evidenceMaxAge, and the temporary
// files WriteFileAtomic left behind when it was interrupted. A file that only
// has the name of a record is not dot's to delete.
func (d Deps) pruneEvidence() error {
	root, err := d.evidenceRoot()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var failed error
	for _, entry := range entries {
		handle, isRecord := strings.CutSuffix(entry.Name(), ".json")
		if (!isRecord || !handlePattern.MatchString(handle)) && !evidenceTemp.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || d.now().Sub(info.ModTime()) <= evidenceMaxAge {
			continue
		}
		name := filepath.Join(root, entry.Name())
		if isRecord {
			if info.Size() > maxEvidenceSize {
				continue
			}
			data, err := os.ReadFile(name)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				failed = errors.Join(failed, err)
			}
			if _, ok := decodeEvidence(data, handle); !ok {
				continue
			}
		}
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// correlate writes the pending record. It runs before anything asks the host,
// so a launch that could not keep its evidence never reaches it.
func (a *launchAttempt) correlate(d Deps, id string, command []string) error {
	if a == nil || id == "" {
		return nil
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return fmt.Errorf("creating a remote evidence handle: %w", err)
	}
	record := &evidenceRecord{
		Schema: evidenceSchema, Handle: hex.EncodeToString(random), Correlation: id,
		Operation: a.receipt.Operation, PlanID: a.receipt.PlanID,
		Command: commandIdentity(a.receipt.Operation, command),
		State:   evidencePending, Created: d.now().UTC(),
	}
	if err := d.writeEvidence(*record); err != nil {
		return fmt.Errorf("could not write the remote evidence record, so nothing was launched: %w; fix the state directory or drop --correlate", err)
	}
	if err := d.pruneEvidence(); err != nil {
		ui.WriteWarning(d.errOut(), fmt.Sprintf("remote: could not delete old evidence records: %v; check that you own the directory and can write to it", err))
	}
	a.evidence = record
	return nil
}

// finishEvidence copies the finished receipt into the record and prints the
// public line. The state is the receipt's: nothing here decides a pass.
func (a *launchAttempt) finishEvidence(d Deps, out io.Writer) {
	if a.evidence == nil {
		return
	}
	record := *a.evidence
	record.PlanID, record.State, record.Exit = a.receipt.PlanID, a.receipt.State, a.receipt.Exit
	record.Started, record.Ended = a.receipt.Started, &a.receipt.Ended
	if err := d.writeEvidence(record); err != nil {
		ui.WriteWarning(out, fmt.Sprintf("remote: could not record how this launch ended (%v), so its evidence stays unknown: fix the state directory and run the command again if you need the evidence", err))
		return
	}
	data, err := json.Marshal(correlationLine{
		Schema: correlationSchema, Correlation: record.Correlation, Handle: record.Handle,
		Operation: record.Operation, PlanID: record.PlanID, State: record.State, Exit: record.Exit,
	})
	if err == nil {
		_, _ = out.Write(append(data, '\n'))
	}
}

// CheckEvidence reports whether the launch behind handle passed with this
// operation, plan and command. It reads local state only, and it does not know
// the source: the caller compares the commit or tree.
func (d Deps) CheckEvidence(handle, operation, expect string, command []string) error {
	expected, err := readPlanExpectation(expect)
	if err != nil {
		return err
	}
	record, err := d.readEvidence(handle)
	if err != nil {
		return err
	}
	var differs []string
	if record.Operation != operation {
		differs = append(differs, "operation")
	}
	if record.PlanID != nil && *record.PlanID != expected.id {
		differs = append(differs, "plan")
	}
	// The identity covers the operation, so compare the command under the
	// recorded one: a different operation alone is not a different command.
	if record.Command != commandIdentity(record.Operation, command) {
		differs = append(differs, "command")
	}
	if len(differs) > 0 {
		return &ExitCode{Code: planMismatchExit, Err: fmt.Errorf("this evidence is for a different %s: run the command you want evidence for with --correlate", strings.Join(differs, " and "))}
	}
	if record.State == evidencePending {
		return errors.New("this launch did not report a result, so its outcome is unknown: run the command again with --correlate")
	}
	if record.State != "passed" || record.PlanID == nil {
		if record.State == "passed" {
			return errors.New("this launch passed without a resolved plan, so it proves nothing about the environment: run it again with --expect-plan and --correlate")
		}
		return fmt.Errorf("this launch did not pass (state %q): run the command again with --correlate", record.State)
	}
	return nil
}

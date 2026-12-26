package aieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

const journalDir = "journal"

// journalState is the on-disk record of an in-flight run. It lives
// outside the accepted and quarantined sets, owner-only, and is
// written before the first request and after each case.
type journalState struct {
	RequestsStarted bool        `json:"requests_started,omitempty"`
	PlanID          string      `json:"plan_id"`
	Checksum        string      `json:"checksum"`
	Harness         string      `json:"harness_version"`
	StartedAt       time.Time   `json:"started_at"`
	Cases           []Case      `json:"cases"`
	FinishedIDs     []string    `json:"finished_ids"`
	KeepPrivate     bool        `json:"keep_private"`
	Served          servedModel `json:"served"`
	// Total is the number of cases. The plan itself stays out, because it holds
	// the prompts, and --close gets it from the operator.
	Total int `json:"total"`
	// The plan file that started the run. Plan does not carry them.
	SourceName   string `json:"source_name,omitempty"`
	SourceDigest string `json:"source_sha256,omitempty"`
}

func (s Store) journalPath(id string) string {
	return filepath.Join(s.dir, journalDir, id+".json")
}

func (s Store) runLockDir(id string) string {
	return filepath.Join(s.dir, journalDir, "."+id+".lock")
}

// journalEntries lists the journal directory, which must be a real directory of
// the store.
func (s Store) journalEntries() ([]os.DirEntry, error) {
	dir := filepath.Join(s.dir, journalDir)
	if err := s.checkStoreDir(dir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, withCause("cannot list evaluation journals. Check the evaluation store permissions", err)
	}
	return entries, nil
}

// readJournal reads one journal. A link could show another store, and a FIFO
// would never answer.
func (s Store) readJournal(id string) ([]byte, error) {
	path := s.journalPath(id)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the journal of run %s is not a regular file. Move %s aside and restore the journal from a copy", id, path)
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, errors.New("cannot read an evaluation journal. Check the evaluation store permissions")
	}
	return data, err
}

// journaledIDs lists the run IDs that have a journal, except owner.
func (s Store) journaledIDs(owner string) (map[string]bool, error) {
	entries, err := s.journalEntries()
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool)
	for _, entry := range entries {
		if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok && validID.MatchString(id) && id != owner {
			ids[id] = true
		}
	}
	return ids, nil
}

// reserve writes the first journal of a run. The store lock keeps an import
// from taking the ID between the check and the write.
func (s Store) reserve(state journalState) error {
	release, err := s.lockForTrial()
	if err != nil {
		return err
	}
	defer release()
	if err := s.refuseDuplicate(state.PlanID); err != nil {
		return err
	}
	return s.writeJournal(state)
}

// removeJournal ends a run that is already stored.
func (s Store) removeJournal(id string) error {
	if err := os.Remove(s.journalPath(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("run %s is stored, but its journal could not be removed. Check the permissions of the evaluation store, then run dot ai eval run PLAN-FILE --close", id)
	}
	return nil
}

// RefuseDuplicate refuses a run ID that is already stored or journaled.
func (s Store) RefuseDuplicate(id string) error { return s.refuseDuplicate(id) }

// refuseDuplicate refuses a run ID that is already stored or journaled.
func (s Store) refuseDuplicate(id string) error {
	if _, err := os.Lstat(s.journalPath(id)); err == nil {
		return fmt.Errorf("run %s already has a journal. Run dot ai eval status and close it with run --close first", id)
	}
	loaded, err := s.load()
	if err != nil {
		return err
	}
	if _, ok := loaded.accepted[id]; ok {
		return fmt.Errorf("run %s is already stored. A plan runs once; write a new trial with a new id and rerun_of if it repeats the original", id)
	}
	if _, ok := loaded.quarantined[id]; ok {
		return fmt.Errorf("run %s is already stored (quarantined). Write a new trial with a new id", id)
	}
	return nil
}

// checkPlanGateway re-resolves the gateway name at run time through
// the supplied resolver and refuses when the URL moved.
func (s Store) checkPlanGateway(plan Plan, opts RunOptions) error {
	if opts.Resolve == nil || plan.Route != "gateway" || plan.Gateway == "" {
		return nil
	}
	url, err := opts.Resolve(plan.Gateway)
	if err != nil {
		return fmt.Errorf("gateway %s no longer resolves: %w", plan.Gateway, err)
	}
	if url != plan.URL {
		return fmt.Errorf("gateway %s now resolves to %s, not the planned %s. Run dot ai eval plan again", plan.Gateway, opts.show(url), opts.show(plan.URL))
	}
	return nil
}

// runTrial runs the cases and stores the run. stored reports whether the store
// holds this run, also when a later step failed.
func (s Store) runTrial(ctx context.Context, plan Plan, ex *executor) (stored bool, err error) {
	id := plan.Trial.ID
	if err := s.makePrivateDir(filepath.Join(s.dir, journalDir)); err != nil {
		return false, err
	}
	if err := checkLock(s.runLockDir(id)); err != nil {
		return false, err
	}
	release, err := privateLock(s.runLockDir(id), "another trial with this run id is running")
	if err != nil {
		if errors.Is(err, fileutil.ErrLockHeld) {
			return false, fmt.Errorf("run %s is already running. Wait for it to finish or use a new trial id", id)
		}
		return false, errors.New("cannot lock the evaluation run. Check the evaluation store permissions and retry")
	}
	defer release()
	state := journalState{
		PlanID:      id,
		Checksum:    plan.Checksum,
		Harness:     plan.Harness,
		StartedAt:   ex.started,
		KeepPrivate: ex.keepPrivate,
		Total:       len(plan.Trial.Cases),

		SourceName:   plan.ProvenanceName,
		SourceDigest: plan.SourceDigest,
	}
	if err := s.reserve(state); err != nil {
		return false, err
	}
	repositoryPlan := hasRepositoryCases(plan.Trial)
	if repositoryPlan {
		ex.controls, err = ex.controlPlan(ctx, plan)
		if ctx.Err() != nil {
			err = errors.Join(withoutContext(err), fmt.Errorf("repository controls stopped (%w). Check total_timeout_seconds and retry the plan", ctx.Err()))
		}
		if err = errors.Join(err, failedControl(ex.controls)); err != nil {
			return false, errors.Join(err, s.discardJournal(id))
		}
	}
	ex.saveServed = func(served servedModel) error {
		state.Served = served
		return s.writeJournal(state)
	}
	cases := make([]Case, 0, len(plan.Trial.Cases))
	var prepareErr error
	stop := false
	for _, tc := range plan.Trial.Cases {
		if stop || ctx.Err() != nil {
			cases = append(cases, missingCase(tc))
			continue
		}
		if tc.Kind == "repository" {
			tc.Prompt, err = ex.repos[imageIndex(plan, tc.ID)].prompt(ctx, tc)
			if err != nil {
				err = fmt.Errorf("case %s: cannot read the context files. Check the repository and plan again", tc.ID)
				if !state.RequestsStarted {
					return false, errors.Join(err, s.discardJournal(id))
				}
				prepareErr = err
				stop = true
				cases = append(cases, missingCase(tc))
				continue
			}
		}
		// This write separates a repeatable control run from a run that
		// might already have sent a request (including a warm-up).
		if repositoryPlan && !state.RequestsStarted {
			if ctx.Err() != nil {
				return false, errors.Join(ctx.Err(), s.discardJournal(id))
			}
			state.RequestsStarted = true
			if err := s.writeJournal(state); err != nil {
				return false, errors.Join(err, s.discardJournal(id))
			}
		}
		result, end := ex.executeCase(ctx, tc)
		ex.interrupted = ex.interrupted || end.interrupted
		stop = end.stop
		cases = append(cases, result)
		state.Cases = append(state.Cases, result)
		if result.Status != "missing" {
			state.FinishedIDs = append(state.FinishedIDs, tc.ID)
		}
		err := ex.saveErr
		if err == nil {
			err = s.writeJournal(state)
		}
		if err != nil {
			return false, notStored(id, err)
		}
	}
	if repositoryPlan && !state.RequestsStarted {
		return false, errors.Join(ctx.Err(), s.discardJournal(id))
	}
	if err := s.storeRun(plan, buildRun(plan, state, cases)); err != nil {
		return false, err
	}
	return true, errors.Join(prepareErr, ex.cleanupErr, s.removeJournal(id))
}

func missingCase(tc TrialCase) Case {
	return Case{ID: tc.ID, Kind: tc.Kind, Category: tc.Category, Status: "missing"}
}

func buildRun(plan Plan, state journalState, cases []Case) Run {
	for i, tc := range plan.Trial.Cases {
		if tc.Kind == "repository" {
			cases[i].Source = repositorySource(plan, tc)
		}
	}
	trial := plan.Trial
	resolved := ResolvedTrial{Trial: trial, Route: plan.Route, Target: plan.Gateway, URL: plan.URL}
	run := Run{
		ID:         trial.ID,
		RerunOf:    trial.RerunOf,
		CacheState: trial.CacheState,
		StartedAt:  state.StartedAt.Format(time.RFC3339Nano),
		Config:     resolved.ConfigForRun(plan.Harness),
		Cases:      cases,
	}
	if run.Config != nil {
		run.Config.FirstOutputDefinition = firstOutputDefinition
		if !state.Served.Mixed {
			run.Config.ServedModel = state.Served.Name
		}
	}
	run.Totals = computeTotals(cases)
	return run
}

func computeTotals(cases []Case) []Total {
	groups := map[string]*int64{}
	passed := map[string]*int64{}
	for _, c := range cases {
		key := c.Kind + "\x00" + c.Category
		if groups[key] == nil {
			var n int64
			groups[key] = &n
			var p int64
			passed[key] = &p
		}
		*groups[key]++
		if c.Status == "pass" {
			*passed[key]++
		}
	}
	var totals []Total
	for key := range groups {
		kind, category, _ := strings.Cut(key, "\x00")
		totals = append(totals, Total{Kind: kind, Category: category, Cases: groups[key], Passed: passed[key]})
	}
	return totals
}

func (s Store) writeJournal(state journalState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return withCause("cannot encode the evaluation journal", err)
	}
	path := s.journalPath(state.PlanID)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".journal-*")
	if err != nil {
		return withCause("cannot write the evaluation journal. Check the evaluation store permissions", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return withCause("cannot write the evaluation journal. Check the evaluation store permissions", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return withCause("cannot write the evaluation journal. Check the evaluation store permissions", err)
	}
	if err := tmp.Close(); err != nil {
		return withCause("cannot write the evaluation journal. Check the evaluation store permissions", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return withCause("cannot write the evaluation journal. Check the evaluation store permissions", err)
	}
	return nil
}

// storeRun stores the finished run as accepted via the import path,
// with provenance naming the plan file and its checksum. The
// provenance is preset so the import path keeps it as recorded.
func (s Store) storeRun(plan Plan, run Run) error {
	digest := plan.SourceDigest
	if digest == "" {
		digest = plan.Checksum
	}
	run.Provenance = &Provenance{SourceName: plan.ProvenanceName, SourceSHA256: digest}
	doc := Document{Schema: Schema, Runs: []Run{run}}
	data, err := CanonicalJSON(doc, true)
	if err != nil {
		return notStored(run.ID, withCause("cannot encode the finished run", err))
	}
	// After a crash the store can hold the run already. That needs no write, so
	// a full or missing temporary directory must not keep the journal.
	if s.holds(data) {
		return nil
	}
	// Import by value through a temp file so classification, checksum
	// and quarantine rules stay single-sourced.
	dir := ""
	if hasRepositoryCases(plan.Trial) {
		// A private run may contain generated source. Keep even the import
		// staging file inside the owner-only evaluation store.
		dir = s.dir
	}
	path, err := stageFile(dir, data)
	if err != nil {
		return notStored(run.ID, withCause("cannot write the finished run to a temporary file", err))
	}
	defer os.Remove(path)
	summary, err := s.importFiles([]string{path}, false, run.ID)
	if err != nil && !errors.Is(err, ErrFilesRefused) {
		return notStored(run.ID, err)
	}
	if len(summary.Files) == 1 {
		file := summary.Files[0]
		// A quarantined record is not the stored run of this trial.
		if err == nil && len(file.Runs) == 1 && file.Runs[0].Outcome != "quarantined" {
			return nil
		}
		if file.Reason != "" {
			return notStored(run.ID, errors.New(file.Reason))
		}
	}
	return notStored(run.ID, errors.New("the store did not accept it"))
}

// holds reports whether importing the document of one run would change nothing.
// The import itself reports any problem met here.
func (s Store) holds(data []byte) bool {
	doc, err := Decode(data, false)
	if err != nil || len(doc.Runs) != 1 {
		return false
	}
	loaded, err := s.load()
	if err != nil {
		return false
	}
	_, outcome, _, err := loaded.classify(doc.Runs[0], Provenance{})
	return err == nil && outcome == alreadyImported
}

func stageFile(dir string, data []byte) (path string, err error) {
	file, err := os.CreateTemp(dir, "dot-ai-eval-run-*.json")
	if err != nil {
		return "", err
	}
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(file.Name())
	}
	return file.Name(), err
}

// causeError keeps the system error behind a message. Error leaves it out, so
// the text of import, show and export stays as it is.
type causeError struct {
	text  string
	cause error
}

func withCause(text string, cause error) error { return &causeError{text, cause} }

func (e *causeError) Error() string { return e.text }
func (e *causeError) Unwrap() error { return e.cause }

// notStored reports a local failure after the first request. The journal still
// holds the results, so the way on is always the same.
func notStored(id string, err error) error {
	return fmt.Errorf("run %s was not stored: %s. Its journal is kept. Fix the cause and run dot ai eval run PLAN-FILE --close", id, reasonOf(err))
}

// reasonOf gives an error with its system cause, to stand inside a message.
func reasonOf(err error) string {
	var caused *causeError
	if errors.As(err, &caused) && caused.cause != nil {
		// The advice of the first message is for its own command.
		step, _, _ := strings.Cut(caused.text, ". ")
		return step + ": " + strings.TrimSuffix(caused.cause.Error(), ".")
	}
	return strings.TrimSuffix(err.Error(), ".")
}

type StatusEntry struct {
	ID        string `json:"id"`
	State     string `json:"state"` // "running" or "interrupted"
	Finished  int    `json:"finished"`
	Total     int    `json:"total"`
	StartedAt string `json:"started_at"`
}

type StatusReport struct {
	Schema  string        `json:"schema"`
	Entries []StatusEntry `json:"entries"`
}

// Status lists journal entries. A journal whose lock is held is
// running; one with no holder is interrupted.
func (s Store) Status(id string) ([]StatusEntry, error) {
	entries, err := s.journalEntries()
	if err != nil {
		return nil, err
	}
	out := []StatusEntry{} // JSON has an empty list, not null.
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || !validID.MatchString(strings.TrimSuffix(name, ".json")) {
			continue
		}
		runID := strings.TrimSuffix(name, ".json")
		if id != "" && id != runID {
			continue
		}
		data, err := s.readJournal(runID)
		if os.IsNotExist(err) {
			continue // The run ended after the listing.
		}
		if err != nil {
			return nil, err
		}
		var state journalState
		if json.Unmarshal(data, &state) != nil {
			return nil, errors.New("cannot read an evaluation journal. Check its contents")
		}
		if err := checkLock(s.runLockDir(runID)); err != nil {
			return nil, err
		}
		running := lockHeld(s.runLockDir(runID)) && !fileutil.PIDLockIsStale(s.runLockDir(runID))
		st := "interrupted"
		if running {
			st = "running"
		}
		out = append(out, StatusEntry{
			ID:        runID,
			State:     st,
			Finished:  len(state.FinishedIDs),
			Total:     state.Total,
			StartedAt: state.StartedAt.Format(time.RFC3339Nano),
		})
	}
	return out, nil
}

// checkLock refuses a lock that is not a directory with a regular file, before
// anything reads it: a FIFO would never answer.
func checkLock(dir string) error {
	pid := filepath.Join(dir, "lock.pid")
	info, err := os.Lstat(dir)
	if err == nil && !info.IsDir() {
		return fmt.Errorf("the evaluation lock %s is not a directory. Move it aside and retry", dir)
	}
	if info, err = os.Lstat(pid); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("the evaluation lock file %s is not a regular file. Move %s aside and retry", pid, dir)
	}
	return nil
}

func lockHeld(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "lock.pid"))
	return err == nil
}

// CloseRun finalizes an interrupted run from its journal without
// sending anything: finished cases are kept, the rest are missing.
// Idempotent: if the store already holds a run with the same
// checksum, only the journal is removed.
func (s Store) CloseRun(plan Plan) error {
	id := plan.Trial.ID
	if err := s.checkHome(); err != nil {
		return err
	}
	if hasRepositoryCases(plan.Trial) {
		release, err := s.lockRun(id, "Wait for it to finish before closing")
		if err != nil {
			return err
		}
		defer release()
		return errors.Join(closeRepositories(plan), s.closeJournal(plan, nil))
	}
	none := fmt.Errorf("no journal for run %s. Nothing to close", id)
	if _, err := os.Lstat(s.journalPath(id)); os.IsNotExist(err) {
		return none
	}
	if err := s.makePrivateDir(filepath.Join(s.dir, journalDir)); err != nil {
		return err
	}
	if err := checkLock(s.runLockDir(id)); err != nil {
		return err
	}
	release, err := privateLock(s.runLockDir(id), "another trial with this run id is running")
	if err != nil {
		if errors.Is(err, fileutil.ErrLockHeld) {
			return fmt.Errorf("run %s is still running. Wait for it to finish before closing", id)
		}
		return errors.New("cannot lock the evaluation run. Check the evaluation store permissions and retry")
	}
	defer release()
	return s.closeJournal(plan, none)
}

func (s Store) discardJournal(id string) error {
	if err := os.Remove(s.journalPath(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot discard the unstarted journal for %s. Check permissions and run dot ai eval run PLAN-FILE --close", id)
	}
	return nil
}

func (s Store) closeJournal(plan Plan, none error) error {
	id := plan.Trial.ID
	data, err := s.readJournal(id)
	if os.IsNotExist(err) {
		return none
	}
	if err != nil {
		return err
	}
	var state journalState
	if json.Unmarshal(data, &state) != nil {
		return fmt.Errorf("the journal of run %s is not readable JSON. Restore %s from a copy, or move it aside to give up its results", id, s.journalPath(id))
	}
	if state.Checksum != plan.Checksum {
		return fmt.Errorf("the journal of run %s belongs to another plan file. Close it with the plan file that started it, which has checksum %s. A new plan cannot close it", id, state.Checksum)
	}
	if hasRepositoryCases(plan.Trial) && !state.RequestsStarted {
		return s.discardJournal(id)
	}
	// The run came from the file that started it, also when this one is a
	// renamed or reformatted copy.
	if state.SourceDigest != "" {
		plan.ProvenanceName, plan.SourceDigest = state.SourceName, state.SourceDigest
	}
	byID := make(map[string]Case, len(state.Cases))
	for _, c := range state.Cases {
		byID[c.ID] = c
	}
	cases := make([]Case, 0, len(plan.Trial.Cases))
	for _, tc := range plan.Trial.Cases {
		c, finished := byID[tc.ID]
		if !finished {
			c = missingCase(tc)
		}
		cases = append(cases, c)
	}
	// If the store already holds this run, importing it again changes nothing.
	if err := s.storeRun(plan, buildRun(plan, state, cases)); err != nil {
		return err
	}
	return s.removeJournal(id)
}

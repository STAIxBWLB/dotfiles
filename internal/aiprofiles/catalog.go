package aiprofiles

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

type Catalog struct {
	home string
	dir  string
	path string
}

func NewCatalog(home string) Catalog {
	if !filepath.IsAbs(home) {
		return Catalog{}
	}
	home = filepath.Clean(home)
	dir := filepath.Join(home, ".local/share/dotfiles/ai")
	return Catalog{home: home, dir: dir, path: filepath.Join(dir, "model-profiles.json")}
}

func (c Catalog) checkHome() error {
	if c.path == "" {
		return errors.New("model profile home is missing or relative. Pass --home with an absolute path")
	}
	return nil
}

type ImportResult struct {
	Schema   string           `json:"schema"`
	DryRun   bool             `json:"dry_run"`
	File     string           `json:"file"`
	Outcome  string           `json:"outcome"`
	Reason   string           `json:"reason,omitempty"`
	Profiles []ProfileOutcome `json:"profiles"`
}

type ProfileOutcome struct {
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

var ErrRefused = errors.New("model profile file was refused. Check the import report and retry")

// resetStored marks profile rows that were tentatively reported stored as
// not applied when the file as a whole is refused.
func resetStored(result *ImportResult) {
	for i := range result.Profiles {
		if result.Profiles[i].Outcome == "stored" {
			result.Profiles[i].Outcome = "not applied"
			result.Profiles[i].Reason = result.Reason
		}
	}
}

func (c Catalog) Import(path string, dryRun bool) (result ImportResult, err error) {
	result = ImportResult{Schema: "dot.ai.profiles.import/v1", DryRun: dryRun, File: filepath.Base(path), Profiles: []ProfileOutcome{}}
	defer func() {
		if err != nil {
			resetStored(&result)
		}
	}()
	if looksLikeCredential(result.File) {
		result.File = ""
		result.Outcome, result.Reason = "refused", "provenance.source_name looks like a credential. Rename the input file and retry"
		return result, ErrRefused
	}
	if err := c.checkHome(); err != nil {
		result.Outcome, result.Reason = "refused", err.Error()
		return result, err
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		result.Outcome, result.Reason = "refused", "cannot open the model profile input as a regular file. Check its path and permissions"
		return result, ErrRefused
	}
	data, err := os.ReadFile(path)
	if err != nil {
		result.Outcome, result.Reason = "refused", "cannot read the model profile file. Check its path and permissions"
		return result, ErrRefused
	}
	doc, err := Decode(data)
	if err != nil {
		result.Outcome, result.Reason = "refused", err.Error()
		return result, ErrRefused
	}
	var release func()
	if !dryRun {
		release, err = c.lock()
		if err != nil {
			result.Outcome, result.Reason = "refused", err.Error()
			return result, err
		}
		defer release()
	}
	current, err := c.load()
	if err != nil {
		result.Outcome, result.Reason = "refused", err.Error()
		return result, err
	}
	merged := slices.Clone(current)
	index := make(map[string]int, len(merged))
	for i, p := range merged {
		index[p.ID] = i
	}
	changed := false
	for _, p := range doc.Profiles {
		outcome := ProfileOutcome{ID: p.ID}
		if i, ok := index[p.ID]; ok {
			before, err1 := contentDigest(merged[i])
			after, err2 := contentDigest(p)
			if err1 == nil && err2 == nil && before == after {
				outcome.Outcome = "already imported"
			} else {
				outcome.Outcome = "refused"
				outcome.Reason = fmt.Sprintf("profile %s conflicts with the stored profile. Import the changed profile under a new ID, with supersedes if it replaces the original", p.ID)
				result.Profiles = append(result.Profiles, outcome)
				result.Outcome, result.Reason = "refused", outcome.Reason
				return result, ErrRefused
			}
		} else {
			if p.Provenance == nil {
				p.Provenance = &Provenance{
					SourceName: result.File, SourceSHA256: aieval.FileDigest(data),
					ImportedAt: time.Now().UTC().Format(time.RFC3339Nano),
				}
			}
			index[p.ID] = len(merged)
			merged = append(merged, p)
			outcome.Outcome = "stored"
			changed = true
		}
		result.Profiles = append(result.Profiles, outcome)
	}
	if err := validateMerged(merged); err != nil {
		result.Outcome, result.Reason = "refused", err.Error()
		return result, ErrRefused
	}
	if changed && !dryRun {
		if err := c.save(merged); err != nil {
			result.Outcome, result.Reason = "refused", err.Error()
			return result, err
		}
	}
	result.Outcome = "applied"
	return result, nil
}

func validateMerged(merged []Profile) error {
	if err := checkCrossCatalog(merged); err != nil {
		return err
	}
	for _, p := range merged {
		if err := p.validate(); err != nil {
			return err
		}
	}

	return nil
}

func (c Catalog) load() ([]Profile, error) {
	if err := c.checkDir(c.dir); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	info, err := os.Lstat(c.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot inspect the model profile catalog. Check its permissions")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, fmt.Errorf("model profile catalog %q must be a regular file with mode 0600. Restore its file or permissions", c.path)
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		return nil, errors.New("cannot read the model profile catalog. Check its permissions")
	}
	invalid := func(cause error) error {
		return fmt.Errorf("invalid model profile catalog %q: %w. To restore an export, move this file aside before importing", c.path, cause)
	}
	doc, err := Decode(data)
	if err != nil {
		return nil, invalid(err)
	}
	if err := checkCrossCatalog(doc.Profiles); err != nil {
		return nil, invalid(err)
	}
	for _, p := range doc.Profiles {
		if p.Provenance == nil {
			return nil, invalid(fmt.Errorf("profile %s lacks provenance", p.ID))
		}
	}
	return doc.Profiles, nil
}

func (c Catalog) lock() (func(), error) {
	if err := c.makePrivateDir(c.dir); err != nil {
		return nil, err
	}
	lockDir := filepath.Join(c.dir, ".model-profiles.lock")
	const busy = "another model profile catalog change is running"
	release, err := fileutil.AcquirePIDLock(lockDir, fileutil.LockOptions{Label: busy})
	if err != nil {
		if errors.Is(err, fileutil.ErrLockHeld) {
			return nil, errors.New(busy + ". Retry when it finishes")
		}
		return nil, errors.New("cannot lock the model profile catalog. Check its permissions and retry")
	}
	if os.Chmod(lockDir, 0700) != nil || os.Chmod(filepath.Join(lockDir, "lock.pid"), 0600) != nil {
		release()
		return nil, errors.New("cannot secure the model profile lock. Check the catalog permissions")
	}
	return release, nil
}

func (c Catalog) makePrivateDir(path string) error {
	if err := c.checkDir(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return errors.New("cannot create the model profile directory. Check its parent directory and permissions")
	}
	return c.checkDir(path)
}

// checkDir rejects symlinks and non-directories from the home down to
// the catalog directory. Only the catalog file itself is owner-only;
// the directory is shared with other dot state under
// ~/.local/share/dotfiles/ai, so no mode is required on it.
func (c Catalog) checkDir(path string) error {
	relative, err := filepath.Rel(c.home, path)
	if err != nil || !filepath.IsLocal(relative) {
		return errors.New("model profile catalog is outside the selected home. Check the --home path")
	}
	parent := c.home
	for component := range strings.SplitSeq(relative, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		info, err := os.Lstat(parent)
		if os.IsNotExist(err) {
			return err
		}
		if err != nil {
			return errors.New("cannot inspect the model profile directory. Check its parent directories and permissions")
		}
		if !info.IsDir() {
			return errors.New("model profile path contains a symlink or non-directory. Use real directories under the selected home")
		}
	}
	return nil
}

func (c Catalog) save(profiles []Profile) error {
	sortProfiles(profiles)
	data, err := aieval.CanonicalJSON(Document{Schema: Schema, Profiles: profiles}, true)
	if err != nil {
		return errors.New("cannot encode the model profile catalog. Check the profile values and retry")
	}
	runner := dotexec.NewRunner(false, slog.Default())
	if err := runner.WriteFileAtomic(c.path, data, 0600); err != nil {
		return errors.New("cannot save the model profile catalog. Check its permissions and retry")
	}
	return nil
}

func (c Catalog) List() ([]Profile, error) {
	if err := c.checkHome(); err != nil {
		return nil, err
	}
	profiles, err := c.load()
	if err != nil {
		return nil, err
	}
	sortProfiles(profiles)
	return profiles, nil
}

func (c Catalog) Show(id string) ([]Profile, error) {
	if err := c.checkHome(); err != nil {
		return nil, err
	}
	if !validID.MatchString(id) || looksLikeCredential(id) {
		return nil, errors.New("invalid profile ID. Use an ID listed by dot ai models profiles list")
	}
	profiles, err := c.load()
	if err != nil {
		return nil, err
	}
	for _, p := range profiles {
		if p.ID == id {
			return []Profile{p}, nil
		}
	}
	return nil, fmt.Errorf("profile %s is not in the catalog. List profiles with dot ai models profiles list", id)
}

func (c Catalog) Export(ids []string) ([]byte, error) {
	profiles, err := c.List()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return c.encode(profiles)
	}
	byID := make(map[string]Profile, len(profiles))
	for _, p := range profiles {
		byID[p.ID] = p
	}
	selected := make([]Profile, 0, len(ids))
	seen := make(map[string]bool)
	for _, id := range ids {
		if !validID.MatchString(id) || looksLikeCredential(id) {
			return nil, errors.New("invalid profile ID. Use an ID listed by dot ai models profiles list")
		}
		p, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("profile %s is not in the catalog. List profiles with dot ai models profiles list", id)
		}
		if !seen[id] {
			selected = append(selected, p)
			seen[id] = true
		}
	}
	sortProfiles(selected)
	return c.encode(selected)
}

func (c Catalog) encode(profiles []Profile) ([]byte, error) {
	if profiles == nil {
		profiles = []Profile{}
	}
	data, err := aieval.CanonicalJSON(Document{Schema: Schema, Profiles: profiles}, true)
	if err != nil {
		return nil, errors.New("cannot encode the model profile export. Check the catalog records")
	}
	return data, nil
}

// Derived reports: current, superseded_by and supersedes_unresolved are
// computed from the whole catalog, never stored.

type ReportedProfile struct {
	Profile
	Current              bool     `json:"current"`
	SupersededBy         string   `json:"superseded_by,omitempty"`
	SupersedesUnresolved []string `json:"supersedes_unresolved,omitempty"`
}

func Report(profiles []Profile) []ReportedProfile {
	ids := make(map[string]bool, len(profiles))
	for _, p := range profiles {
		ids[p.ID] = true
	}
	by := map[string]string{}
	for _, p := range profiles {
		if p.Supersedes != "" {
			by[p.Supersedes] = p.ID
		}
	}
	out := make([]ReportedProfile, 0, len(profiles))
	for _, p := range profiles {
		r := ReportedProfile{Profile: p, Current: by[p.ID] == ""}
		if superseder, ok := by[p.ID]; ok {
			r.SupersededBy = superseder
		}
		if p.Supersedes != "" && !ids[p.Supersedes] {
			r.SupersedesUnresolved = []string{p.Supersedes}
		}
		out = append(out, r)
	}
	return out
}

func (c Catalog) ReportFor(ids []string) ([]ReportedProfile, error) {
	all, err := c.List()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return Report(all), nil
	}
	want := map[string]bool{}
	for _, id := range ids {
		if !validID.MatchString(id) || looksLikeCredential(id) {
			return nil, errors.New("invalid profile ID. Use an ID listed by dot ai models profiles list")
		}
		want[id] = true
	}
	reported := Report(all)
	selected := make([]ReportedProfile, 0, len(ids))
	for _, r := range reported {
		if want[r.ID] {
			delete(want, r.ID)
			selected = append(selected, r)
		}
	}
	if len(want) > 0 {
		for id := range want {
			return nil, fmt.Errorf("profile %s is not in the catalog. List profiles with dot ai models profiles list", id)
		}
	}
	return selected, nil
}

// EvidenceStatus maps a run evidence entry against the accepted eval set.
type EvidenceStatus string

const (
	StatusAvailable  EvidenceStatus = "available"
	StatusChanged    EvidenceStatus = "changed"
	StatusMissing    EvidenceStatus = "missing"
	StatusUnreadable EvidenceStatus = "unreadable"
)

func EvidenceStatuses(checksums map[string]string, readable bool, list []Evidence) []EvidenceStatus {
	out := make([]EvidenceStatus, len(list))
	for i, e := range list {
		switch {
		case e.Run == "":
			out[i] = ""
		case !readable:
			out[i] = StatusUnreadable
		case checksums[e.Run] == e.Checksum:
			out[i] = StatusAvailable
		case checksums[e.Run] != "":
			out[i] = StatusChanged
		default:
			out[i] = StatusMissing
		}
	}
	return out
}

// Report variants carry a per-entry evidence status for JSON output.

type EvidenceReport struct {
	Evidence
	Status EvidenceStatus `json:"status,omitempty"`
}

type JudgmentReport struct {
	Judgment
	Evidence []EvidenceReport `json:"evidence,omitempty"`
}

type ObservationReport struct {
	Observation
	Evidence []EvidenceReport `json:"evidence,omitempty"`
}

type LimitationReport struct {
	Limitation
	Evidence []EvidenceReport `json:"evidence,omitempty"`
}

type ProfileReport struct {
	ReportedProfile
	Judgments    []JudgmentReport    `json:"judgments,omitempty"`
	Observations []ObservationReport `json:"observations,omitempty"`
	Limitations  []LimitationReport  `json:"limitations,omitempty"`
}

func reportEvidence(list []Evidence, checksums map[string]string, readable bool) []EvidenceReport {
	if len(list) == 0 {
		return nil
	}
	statuses := EvidenceStatuses(checksums, readable, list)
	out := make([]EvidenceReport, len(list))
	for i, e := range list {
		out[i] = EvidenceReport{Evidence: e, Status: statuses[i]}
	}
	return out
}

func ReportWithEvidence(profiles []Profile, checksums map[string]string, readable bool) []ProfileReport {
	return ReportWithEvidenceFrom(Report(profiles), checksums, readable)
}

// ReportWithEvidenceFrom derives evidence statuses for already-reported
// profiles, so callers that computed status over the whole catalog keep
// it when selecting a subset.
func ReportWithEvidenceFrom(reported []ReportedProfile, checksums map[string]string, readable bool) []ProfileReport {
	out := make([]ProfileReport, 0, len(reported))
	for _, r := range reported {
		pr := ProfileReport{ReportedProfile: r}
		pr.Judgments = nil
		pr.Observations = nil
		pr.Limitations = nil
		for _, j := range r.Judgments {
			pr.Judgments = append(pr.Judgments, JudgmentReport{Judgment: j, Evidence: reportEvidence(j.Evidence, checksums, readable)})
		}
		for _, o := range r.Observations {
			pr.Observations = append(pr.Observations, ObservationReport{Observation: o, Evidence: reportEvidence(o.Evidence, checksums, readable)})
		}
		for _, l := range r.Limitations {
			pr.Limitations = append(pr.Limitations, LimitationReport{Limitation: l, Evidence: reportEvidence(l.Evidence, checksums, readable)})
		}
		out = append(out, pr)
	}
	return out
}

// StateDir checks the shared AI state path without creating it on reads.
func (c Catalog) StateDir(create bool) (string, error) {
	if err := c.checkHome(); err != nil {
		return "", err
	}
	if create {
		return c.dir, c.makePrivateDir(c.dir)
	}
	err := c.checkDir(c.dir)
	if os.IsNotExist(err) {
		err = nil
	}
	return c.dir, err
}

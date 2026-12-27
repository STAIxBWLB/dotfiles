package aideploy

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
)

type Promotion struct {
	ID                 string             `json:"id"`
	Decision           string             `json:"decision"`
	DecisionChecksum   string             `json:"decision_checksum"`
	DeploymentChecksum string             `json:"deployment_checksum"`
	Fingerprint        string             `json:"fingerprint"`
	State              string             `json:"state"`
	Started            string             `json:"started_at"`
	Finished           string             `json:"finished_at"`
	Operations         []JournalOperation `json:"operations"`
	Requests           string             `json:"requests"`
	Checks             []Check            `json:"checks"`
	Receipt            string             `json:"receipt"`
	RolledBack         string             `json:"rolled_back_at"`
	Note               string             `json:"note,omitempty"`
}

type JournalOperation struct {
	Kind     string               `json:"kind"`
	Gateway  string               `json:"gateway"`
	Object   string               `json:"object"`
	Status   string               `json:"status"`
	Seen     string               `json:"seen"`
	Before   string               `json:"before"`
	After    string               `json:"after"`
	Snapshot string               `json:"snapshot,omitempty"`
	Note     string               `json:"note,omitempty"`
	Targets  []string             `json:"targets"`
	Previous []string             `json:"previous,omitempty"`
	Node     string               `json:"node,omitempty"`
	Model    string               `json:"model,omitempty"`
	Context  int                  `json:"context_tokens,omitempty"`
	Steps    aigateway.ComboProof `json:"steps,omitempty"`
	// Keep the apply evidence intact while a reverse write is in flight.
	Rollback     string `json:"rollback,omitempty"`
	RollbackSeen string `json:"rollback_seen,omitempty"`
	// The writer can verify a normalized reply that differs from the snapshot.
	RestoredDigest string        `json:"restored_digest,omitempty"`
	Files          []JournalFile `json:"files,omitempty"`
}

// JournalFile identifies a config without storing its directory.
type JournalFile struct {
	Name         string `json:"name"`
	PathDigest   string `json:"path_digest"`
	TargetDigest string `json:"target_digest,omitempty"`
	Before       string `json:"before"`
	After        string `json:"after"`
	Backup       string `json:"backup,omitempty"`
}

func (s Store) timestamp() string {
	now := s.Now
	if now == nil {
		now = time.Now
	}
	return now().UTC().Format(time.RFC3339Nano)
}

func (p Promotion) identifier() string {
	return digest([]string{p.Decision, p.Fingerprint, p.Started})
}

func pending(plan PromotionPlan, start string) Promotion {
	p := Promotion{
		Decision: plan.Decision, DecisionChecksum: plan.DecisionChecksum,
		DeploymentChecksum: plan.DeploymentChecksum, Fingerprint: plan.Fingerprint,
		State: "pending", Started: start, Requests: "not-sent", Checks: []Check{},
	}
	p.ID = p.identifier()
	for _, op := range plan.Operations {
		j := JournalOperation{Kind: op.Kind, Gateway: op.Gateway, Object: op.Object, Status: "waiting", Previous: op.Before, Targets: op.After, Before: op.digests[0]}
		switch op.Kind {
		case "model-add":
			j.Node, j.Model, j.Context = op.node, op.model, op.Context
		case "combo-set":
			j.Before = digest(op.combo["models"])
			j.Steps = aigateway.PlannedSteps(op.combo, op.After)
		case "client-model":
			var after []string
			for _, f := range op.edits.EditedFiles() {
				file := JournalFile{Name: filepath.Base(f.File), PathDigest: digest(f.File), Before: aieval.FileDigest(f.Before), After: aieval.FileDigest(f.After)}
				if target, err := filepath.EvalSymlinks(f.File); err == nil {
					file.TargetDigest = digest(target)
				}
				j.Files = append(j.Files, file)
				after = append(after, file.After)
			}
			j.Before, j.After = digest(op.digests), digest(after)
		}
		p.Operations = append(p.Operations, j)
	}
	return p
}

type journal struct {
	Promotions []Promotion `json:"promotions"`
	Checksum   string      `json:"checksum"`
}

var errJournal = errors.New("cannot read or update the promotion journal. Check space and restore a valid owner-only promotions.json (0600) before retrying")

func (p Promotion) validRequests() bool {
	if p.Requests == "not-sent" {
		return p.Checks != nil && len(p.Checks) == 0 && p.State != "verified"
	}
	if p.Requests != "sent" || len(p.Checks) == 0 {
		return false
	}
	seen := map[[2]string]bool{}
	for _, c := range p.Checks {
		key := [2]string{c.Gateway, c.Name}
		known := slices.Contains(checkCodes["served"], c.Code) || unknownServed(c.Code)
		if c.Type != "served" || c.Task != "" || c.Expected != nil || c.Actual != nil || seen[key] ||
			!config.ValidGatewayName(c.Gateway) || !safeName(c.Gateway) || !safeName(c.Name) ||
			!known || c.Status != status(c.Code) {
			return false
		}
		seen[key] = true
	}
	// Rollback changes the state but retains the original request evidence.
	if p.Operations[0].Rollback != "" || p.State == p.servedState() {
		return true
	}
	// A stopped process leaves the last request unknown. Recovery keeps
	// those checks when it settles the pending entry as degraded.
	return (p.State == "pending" || p.State == "degraded") && p.Checks[len(p.Checks)-1].Code == "served-unknown"
}

func (p Promotion) servedState() string {
	switch result(p.Checks) {
	case "match":
		return "verified"
	case "differs":
		return "degraded"
	default:
		return "applied"
	}
}

func (p Promotion) valid() bool {
	if p.ID != p.identifier() || !aiprofiles.ValidID(p.Decision) || publicName(p.Decision) != p.Decision ||
		!aiprofiles.ValidChecksum(p.Fingerprint) || !aiprofiles.ValidChecksum(p.DecisionChecksum) ||
		!aiprofiles.ValidChecksum(p.DeploymentChecksum) || len(p.Operations) == 0 || !p.validRequests() ||
		p.Note != "" || (p.State == "rolled-back") != (p.RolledBack != "") {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, p.Started); err != nil {
		return false
	}
	// A pending rollback retains the original apply time and receipt.
	undo := p.State == "rolled-back" || p.Operations[0].Rollback != ""
	if p.State == "pending" && !undo {
		if p.Finished != "" {
			return false
		}
	} else {
		if !slices.Contains([]string{"pending", "applied", "verified", "degraded", "rolled-back"}, p.State) {
			return false
		}
		if _, err := time.Parse(time.RFC3339Nano, p.Finished); err != nil {
			return false
		}
	}
	if p.State == "rolled-back" {
		if _, err := time.Parse(time.RFC3339Nano, p.RolledBack); err != nil {
			return false
		}
	}
	if p.Receipt != "" && !aiprofiles.ValidChecksum(p.Receipt) {
		return false
	}
	success := p.State == "applied" || p.State == "verified"
	// A receipt can survive interruption between comparison and verification.
	mustBeDone := success || p.Receipt != "" || p.Requests == "sent"
	// At most one operation can have been started without finishing.
	waiting := false
	for _, op := range p.Operations {
		if !op.valid() || waiting && op.Status != "waiting" || mustBeDone && op.Status != "done" {
			return false
		}
		if (op.Rollback != "") != undo || undo && success {
			return false
		}
		switch op.Rollback {
		case "":
		case "skipped":
			if op.Status == "done" {
				return false
			}
		case "kept":
			if op.Kind != "model-add" || op.Status != "done" {
				return false
			}
		case "already-undone", "undone":
			if op.Status == "waiting" {
				return false
			}
		case "started", "outstanding":
			if op.Status != "done" || op.Kind == "model-add" || p.State == "rolled-back" || op.Rollback == "started" && p.State != "pending" {
				return false
			}
		default:
			return false
		}
		if op.RollbackSeen != "" && (!undo || !slices.Contains([]string{"before", "after", "other", "not-read"}, op.RollbackSeen)) {
			return false
		}
		waiting = op.Status != "done"
	}
	return true
}

func validBase(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && publicName(name) == name
}

func (op JournalOperation) valid() bool {
	if op.RestoredDigest != "" && (op.Kind != "combo-set" || op.Status != "done" || op.Rollback != "undone" ||
		op.RollbackSeen != "before" || !aiprofiles.ValidChecksum(op.RestoredDigest)) {
		return false
	}
	if !aiprofiles.ValidChecksum(op.Before) || len(op.Targets) == 0 || op.Snapshot != "" && !validBase(op.Snapshot) {
		return false
	}
	switch op.Status {
	case "waiting":
		if op.Seen != "" {
			return false
		}
	case "started":
		if !slices.Contains([]string{"", "before", "other", "not-read"}, op.Seen) {
			return false
		}
	case "done":
		if op.Seen != "after" || !aiprofiles.ValidChecksum(op.After) {
			return false
		}
	default:
		return false
	}
	names := append([]string{op.Gateway, op.Object}, op.Targets...)
	for _, name := range append(names, op.Previous...) {
		if publicName(name) != name {
			return false
		}
	}
	switch op.Kind {
	case "model-add":
		return publicName(op.Node) == op.Node && publicName(op.Model) == op.Model
	case "combo-set":
		return len(op.Steps) == len(op.Targets)
	case "client-model":
		for _, f := range op.Files {
			if !validBase(f.Name) || f.Backup != "" && !validBase(f.Backup) || !aiprofiles.ValidChecksum(f.PathDigest) ||
				f.TargetDigest != "" && !aiprofiles.ValidChecksum(f.TargetDigest) || !aiprofiles.ValidChecksum(f.Before) || !aiprofiles.ValidChecksum(f.After) {
				return false
			}
		}
		return len(op.Files) > 0
	}
	return false
}

func (s Store) readJournal() (journal, error) {
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(false)
	if err != nil {
		return journal{}, errJournal
	}
	path := filepath.Join(dir, "promotions.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return journal{Promotions: []Promotion{}}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return journal{}, errJournal
	}
	data, err := os.ReadFile(path)
	var doc journal
	if err != nil || !strict(data, &doc) || doc.Promotions == nil || doc.Checksum != digest(doc.Promotions) {
		return journal{}, errJournal
	}
	seen := map[string]bool{}
	for _, p := range doc.Promotions {
		if seen[p.ID] || !p.valid() {
			return journal{}, errJournal
		}
		seen[p.ID] = true
	}
	return doc, nil
}

// save runs under the host change lock. Never replace a damaged or
// externally changed journal, even midway through a promotion.
func (doc *journal) save(s Store) error {
	for _, p := range doc.Promotions {
		if !p.valid() {
			return errJournal
		}
	}
	current, err := s.readJournal()
	if err != nil || current.Checksum != doc.Checksum {
		return errJournal
	}
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(true)
	if err != nil {
		return errJournal
	}
	doc.Checksum = digest(doc.Promotions)
	data, err := aieval.CanonicalJSON(doc, true)
	if err != nil || dotexec.NewRunner(false, slog.New(slog.DiscardHandler)).WriteFileAtomic(filepath.Join(dir, "promotions.json"), data, 0600) != nil {
		return errJournal
	}
	return nil
}

// Promotions lists the local journal without acquiring or creating a lock.
func (s Store) Promotions(id string) ([]Promotion, error) {
	doc, err := s.readJournal()
	if err != nil {
		return nil, err
	}
	rows := slices.DeleteFunc(doc.Promotions, func(p Promotion) bool { return id != "" && id != p.ID })
	for i := range rows {
		if rows[i].State == "pending" {
			rows[i].Note = "running or interrupted"
		}
	}
	slices.Reverse(rows)
	slices.SortStableFunc(rows, func(a, b Promotion) int {
		x, _ := time.Parse(time.RFC3339Nano, a.Started)
		y, _ := time.Parse(time.RFC3339Nano, b.Started)
		return y.Compare(x)
	})
	return rows, nil
}

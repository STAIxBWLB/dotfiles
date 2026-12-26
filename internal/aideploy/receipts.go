package aideploy

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

type Receipt struct {
	ID                 string  `json:"id,omitempty"`
	Kind               string  `json:"kind"`
	Decision           string  `json:"decision"`
	DecisionChecksum   string  `json:"decision_checksum"`
	Scope              string  `json:"scope"`
	DeploymentChecksum string  `json:"deployment_checksum"`
	Started            string  `json:"started_at"`
	Finished           string  `json:"finished_at"`
	Requests           string  `json:"requests"`
	Result             string  `json:"result"`
	Checks             []Check `json:"checks"`
}

type receipts struct {
	Receipts []Receipt `json:"receipts"`
}

func digest(v any) string {
	data, _ := aieval.CanonicalJSON(v, false)
	return aieval.FileDigest(data)
}

var checkCodes = map[string][]string{
	"gateway":       {"", "no-token", "failed"},
	"route":         {"", "not-listed", "not-read", "no-route"},
	"combo-targets": {"", "missing-combo", "missing-target", "extra-target", "other-order", "ambiguous-target", "not-read"},
	"combo-first":   {"", "other-first", "undetermined", "not-read"},
	"client":        {"", "other-gateway", "other-model", "no-fallback-order", "not-configured", "config-unreadable"},
	"served":        {"", "served-not-accepted", "served-fallback"},
}

// A failed request keeps the failure_type of a trial as its code.
var servedUnknown = []string{"served-unknown", "ambiguous-served", "cached", "timeout", "connection", "reply-too-large", "invalid-reply"}

var httpCode = regexp.MustCompile(`^http-[0-9]{1,3}$`)

func unknownServed(code string) bool {
	return slices.Contains(servedUnknown, code) || httpCode.MatchString(code)
}

func (r Receipt) valid() bool {
	start, e1 := time.Parse(time.RFC3339Nano, r.Started)
	end, e2 := time.Parse(time.RFC3339Nano, r.Finished)
	if e1 != nil || e2 != nil || end.Before(start) {
		return false
	}
	id := r.ID
	r.ID = ""
	if id != digest(r) || !aiprofiles.ValidChecksum(r.DecisionChecksum) || !aiprofiles.ValidChecksum(r.DeploymentChecksum) {
		return false
	}
	if !aiprofiles.ValidID(r.Decision) || !aiprofiles.ValidID(r.Scope) || !receiptName(r.Decision) || !receiptName(r.Scope) {
		return false
	}
	sent := slices.ContainsFunc(r.Checks, func(c Check) bool { return c.Type == "served" })
	if r.Requests != map[bool]string{true: "sent", false: "not-sent"}[sent] || len(r.Checks) == 0 || r.Result != result(r.Checks) {
		return false
	}
	if r.Kind != "observation" && (r.Kind != "adoption" || r.Result != "match") {
		return false
	}
	for _, c := range r.Checks {
		known := slices.Contains(checkCodes[c.Type], c.Code) || c.Type == "served" && unknownServed(c.Code)
		if !known || !config.ValidGatewayName(c.Gateway) || c.Status != status(c.Code) || !receiptName(c.Gateway) || c.Name != "" && !receiptName(c.Name) || c.Task != "" && !aiprofiles.ValidTask(c.Task) {
			return false
		}
		for _, list := range [][]string{c.Expected, c.Actual} {
			for _, name := range list {
				if !receiptName(name) {
					return false
				}
			}
		}
	}
	return true
}

var errReceipts = errors.New("invalid adoption store. Restore the owner-only file with mode 0600 and retry")

func readReceipts(dir string) (receipts, error) {
	path := filepath.Join(dir, "adoptions.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return receipts{[]Receipt{}}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return receipts{}, errReceipts
	}
	data, err := os.ReadFile(path)
	var doc receipts
	if err != nil || !strict(data, &doc) || doc.Receipts == nil {
		return receipts{}, errReceipts
	}
	seen := map[string]bool{}
	for _, r := range doc.Receipts {
		if !r.valid() || seen[r.ID] {
			return receipts{}, errReceipts
		}
		seen[r.ID] = true
	}
	return doc, nil
}

func (s Store) record(r Receipt) error {
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(true)
	if err != nil {
		return errReceipts
	}
	unlock, err := fileutil.AcquirePIDLock(filepath.Join(dir, ".adoptions.lock"), fileutil.LockOptions{Label: "another adoption is running"})
	if err != nil {
		return errors.New("cannot lock adoption store. Check permissions or retry after the other writer finishes")
	}
	defer unlock()
	doc, err := readReceipts(dir)
	if err != nil {
		return err
	}
	if !r.valid() || slices.ContainsFunc(doc.Receipts, func(item Receipt) bool { return item.ID == r.ID }) {
		return errors.New("invalid or repeated receipt. Check the clock and retry")
	}
	doc.Receipts = append(doc.Receipts, r)
	data, err := aieval.CanonicalJSON(doc, true)
	if err != nil || dotexec.NewRunner(false, slog.Default()).WriteFileAtomic(filepath.Join(dir, "adoptions.json"), data, 0600) != nil {
		return errors.New("cannot save receipt. Check permissions and free space")
	}
	return nil
}

func (s Store) Adoptions(id string) ([]Receipt, error) {
	if id != "" && !aiprofiles.ValidID(id) {
		return nil, errors.New("invalid decision ID. Use decisions list")
	}
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(false)
	if err != nil {
		return nil, errReceipts
	}
	doc, err := readReceipts(dir)
	if err != nil {
		return nil, err
	}
	rows := slices.DeleteFunc(doc.Receipts, func(r Receipt) bool { return id != "" && r.Decision != id })
	slices.SortStableFunc(rows, func(a, b Receipt) int {
		x, _ := time.Parse(time.RFC3339Nano, a.Finished)
		y, _ := time.Parse(time.RFC3339Nano, b.Finished)
		return y.Compare(x)
	})
	return rows, nil
}

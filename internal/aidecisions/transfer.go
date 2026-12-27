package aidecisions

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

const exportSchema = "dot.ai.decisions.export/v1"

// maxExportBytes keeps a wrong or damaged file from filling the memory. A
// decision takes about 1 KiB.
const maxExportBytes = 64 << 20

type exportDocument struct {
	Schema  string   `json:"schema"`
	Records []record `json:"records"`
}

type ImportReport struct {
	Schema    string           `json:"schema"`
	DryRun    bool             `json:"dry_run"`
	Outcome   string           `json:"outcome"`
	Reason    string           `json:"reason"`
	Decisions []ImportDecision `json:"decisions"`
}

type ImportDecision struct {
	ID         string      `json:"id"`
	Scope      string      `json:"scope"`
	Outcome    string      `json:"outcome"`
	Reason     string      `json:"reason"`
	References []Reference `json:"references"`
}

// Export returns every recorded decision in ID order. It adds no time of its
// own, so the same store always gives the same bytes.
func (s Store) Export() ([]byte, error) {
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(false)
	if err != nil {
		return nil, err
	}
	doc, _, err := load(dir)
	if err != nil {
		return nil, err
	}
	out := exportDocument{exportSchema, append([]record{}, doc.Records...)}
	slices.SortFunc(out.Records, func(a, b record) int { return cmp.Compare(a.Decision.ID, b.Decision.ID) })
	return aieval.CanonicalJSON(out, true)
}

// readExport checks the file by itself, before anything is created or locked.
// An export holds the whole store, so its own chain has to be complete.
func readExport(path string) (document, chain, error) {
	// Stat first: opening a named pipe would wait for a writer.
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return document{}, chain{}, errors.New("cannot open the decision export. Name a regular file made by dot ai eval decisions export")
	}
	f, err := os.Open(path)
	if err != nil {
		return document{}, chain{}, errors.New("cannot open the decision export file. Check its permissions")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxExportBytes+1))
	if err != nil {
		return document{}, chain{}, errors.New("cannot read the decision export file. Check the disk and retry")
	}
	if len(data) > maxExportBytes {
		return document{}, chain{}, errors.New("the decision export is larger than 64 MiB, the most an import reads. Check that the file is the one made by dot ai eval decisions export, and make it again if it is not")
	}
	var in exportDocument
	if err := decodeAs(data, &in, exportSchema); err != nil {
		return document{}, chain{}, err
	}
	if in.Schema != exportSchema {
		return document{}, chain{}, errors.New("this is not a " + exportSchema + " file. Make one with dot ai eval decisions export, or use a newer dot")
	}
	doc := document{in.Records}
	c, err := doc.check()
	if err != nil {
		return doc, c, fmt.Errorf("invalid decision export: %w. Export the whole store again with dot ai eval decisions export and import that file unchanged", err)
	}
	return doc, c, nil
}

// Import adds the decisions of an export file, all of them or none.
func (s Store) Import(path string, dryRun bool) (result ImportReport, err error) {
	result = ImportReport{Schema: "dot.ai.decisions.import/v1", DryRun: dryRun, Outcome: "refused", Decisions: []ImportDecision{}}
	defer func() {
		if err == nil {
			return
		}
		result.Reason = err.Error()
		for i := range result.Decisions {
			if result.Decisions[i].Outcome == "stored" {
				result.Decisions[i].Outcome = "not applied"
			}
		}
	}()
	in, incoming, err := readExport(path)
	if err != nil {
		return result, err
	}
	write := !dryRun && len(in.Records) > 0
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(write)
	if err != nil {
		return result, err
	}
	if write {
		release, err := lock(dir)
		if err != nil {
			return result, err
		}
		defer release()
	}
	doc, local, err := load(dir)
	if err != nil {
		return result, err
	}
	same := func(a, b record) bool { return a.Checksum == b.Checksum && *a.Historical == *b.Historical }
	known := len(doc.Records)
	var conflicts []string
	slices.SortFunc(in.Records, func(a, b record) int { return cmp.Compare(a.Decision.ID, b.Decision.ID) })
	for _, r := range in.Records {
		row := ImportDecision{ID: r.Decision.ID, Scope: r.Decision.Scope, Outcome: "stored", References: []Reference{}}
		if old, ok := local.byID[row.ID]; !ok {
			doc.Records = append(doc.Records, r)
		} else if same(old, r) {
			row.Outcome = "already recorded"
		} else {
			row.Outcome = "refused"
			row.Reason = fmt.Sprintf("decision %s is already recorded here with different content. Compare both homes with dot ai eval decisions show %s", row.ID, row.ID)
			conflicts = append(conflicts, row.Reason)
		}
		result.Decisions = append(result.Decisions, row)
	}
	// One chain continues the other only when it holds the same record. The ID
	// alone can belong to another scope or to a changed decision.
	for _, r := range in.Records {
		scope := r.Decision.Scope
		here, there := local.current[scope], incoming.current[scope]
		if here == "" || r.Decision.ID != there || here == there {
			continue
		}
		theirs, inFile := incoming.byID[here]
		ours, inHere := local.byID[there]
		fileKnowsHere := inFile && same(theirs, local.byID[here])
		hereKnowsFile := inHere && same(ours, r)
		if !fileKnowsHere && !hereKnowsFile {
			conflicts = append(conflicts, fmt.Sprintf("scope %s has two current decisions, %s here and %s in the file. Compare both homes with dot ai eval decisions list. To use the file's choice here, record it with dot ai eval select under a new ID that supersedes %s", scope, here, there, here))
		}
	}
	if len(conflicts) > 0 {
		return result, errors.New(strings.Join(conflicts, ". "))
	}
	merged, err := doc.index()
	if err != nil {
		return result, fmt.Errorf("the file does not fit the decisions recorded here: %w. Compare both homes with dot ai eval decisions list", err)
	}
	if !dryRun && len(doc.Records) > known {
		if err := doc.save(dir); err != nil {
			return result, err
		}
	}
	refs := s.lookup()
	for i, r := range in.Records {
		result.Decisions[i].References = refs.references(r.Decision, merged, true)
	}
	result.Outcome = "applied"
	return result, nil
}

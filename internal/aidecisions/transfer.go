package aidecisions

import (
	"cmp"
	"encoding/json"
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

// maxRecordBytes keeps a wrong or damaged file from filling the memory. A
// decision takes about 1 KiB, and select reads at most 1 MiB for one.
const maxRecordBytes = 64 << 20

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
	doc, err := decodeExport(f)
	if err != nil {
		return document{}, chain{}, err
	}
	c, err := doc.index()
	if err != nil {
		return doc, c, invalidExport(err)
	}
	return doc, c, nil
}

func invalidExport(err error) error {
	return fmt.Errorf("invalid decision export: %w. Export the whole store again with dot ai eval decisions export and import that file unchanged", err)
}

// decodeExport reads one record at a time and keeps only checked ones. An
// export has its records before its schema, so an error in the content waits
// until the schema shows that the file is an export at all.
func decodeExport(f io.Reader) (document, error) {
	in := &valueReader{r: f}
	dec := json.NewDecoder(in)
	broken := func() error {
		switch {
		case in.err == errValueTooLarge:
			return errors.New("the decision export has a decision larger than 64 MiB, the most an import reads for one. Check that the file is the one made by dot ai eval decisions export, and make it again if it is not")
		case in.err != nil && in.err != io.EOF:
			return errors.New("cannot read the decision export file. Check the disk and retry")
		}
		return errors.New("invalid decision JSON. Use UTF-8 and check the file syntax")
	}
	token := func() (json.Token, error) {
		in.left = maxRecordBytes
		return dec.Token()
	}
	more := func() bool {
		in.left = maxRecordBytes
		return dec.More()
	}
	var raw json.RawMessage
	value := func() error {
		in.left = maxRecordBytes
		return dec.Decode(&raw)
	}

	var doc document
	other := errors.New("this is not a " + exportSchema + " file. Make one with dot ai eval decisions export, or use a newer dot")
	open, err := token()
	if err != nil {
		return doc, broken()
	}
	if open != json.Delim('{') {
		return doc, other
	}
	seen := map[string]bool{}
	var wrong error // the first error in the content
	for more() {
		if wrong != nil && seen["schema"] {
			return doc, wrong
		}
		key, err := token()
		if err != nil {
			return doc, broken()
		}
		name, _ := key.(string)
		if seen[name] {
			return doc, fmt.Errorf("duplicate decision JSON field %s. Give each field one value", name)
		}
		switch name {
		case "schema":
			var schema string
			if value() != nil {
				return doc, broken()
			}
			if err := decodeAs(raw, &schema, exportSchema); err != nil {
				return doc, fmt.Errorf("schema: %w", err)
			}
			if schema != exportSchema {
				return doc, other
			}
		case "records":
			open, err := token()
			if err != nil {
				return doc, broken()
			}
			if open == nil {
				break // null, refused below
			}
			if open != json.Delim('[') {
				return doc, errors.New("records: decision JSON expected an array. Check the " + exportSchema + " field types")
			}
			doc.Records = []record{}
			for number := 1; more(); number++ {
				if wrong != nil && seen["schema"] {
					return doc, wrong
				}
				if value() != nil {
					return doc, broken()
				}
				if wrong != nil {
					continue
				}
				var r record
				if err := decodeAs(raw, &r, exportSchema); err != nil {
					wrong = fmt.Errorf("records: array entry %d: %w", number, err)
				} else if err := r.check(number); err != nil {
					wrong = invalidExport(err)
				} else {
					doc.Records = append(doc.Records, r)
				}
			}
			if _, err := token(); err != nil {
				return doc, broken()
			}
		default:
			if value() != nil {
				return doc, broken()
			}
			if wrong == nil {
				wrong = errors.New("unknown decision JSON field. Use " + exportSchema + " field names or a newer dot")
			}
			continue // Do not keep the names of a file that is no export.
		}
		seen[name] = true
	}
	if _, err := token(); err != nil {
		return doc, broken()
	}
	if _, err := token(); err != io.EOF {
		return doc, broken()
	}
	if !seen["schema"] {
		return doc, other
	}
	if wrong != nil {
		return doc, wrong
	}
	if doc.Records == nil {
		return doc, invalidExport(errors.New("no records array"))
	}
	return doc, nil
}

var errValueTooLarge = errors.New("value too large")

// valueReader stops when one value takes more than left bytes. The decoder
// reads ahead, so a value can pass with up to twice the limit.
type valueReader struct {
	r    io.Reader
	left int
	err  error
}

func (v *valueReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.left == 0 {
		v.err = errValueTooLarge
		return 0, v.err
	}
	n, err := v.r.Read(p[:min(len(p), v.left)])
	v.left -= n
	v.err = err
	return n, err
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

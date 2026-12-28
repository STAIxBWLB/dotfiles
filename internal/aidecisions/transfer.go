package aidecisions

import (
	"bytes"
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

// These limits keep a wrong or damaged file from filling the memory. A decision
// takes about 1 KiB. Each list entry needs a comma, and an entry of three bytes
// can take a hundred times as much in memory. Only tests change them.
var (
	maxRecordBytes  = 64 << 20
	maxRecordCommas = 1 << 20
)

// overLimit names the limit that one decision of an export passes, if any.
func overLimit(raw []byte) string {
	switch {
	case len(raw) > maxRecordBytes:
		return "larger than 64 MiB"
	case bytes.Count(raw, []byte(",")) > maxRecordCommas:
		return "made of more than 1048576 comma-separated parts"
	}
	return ""
}

// overLimit measures the record as an export writes it, so that select and
// import take only what a later import takes too.
func (r record) overLimit() string {
	data, _ := aieval.CanonicalJSON(exportDocument{exportSchema, []record{r}}, true) // The types of digest.
	return overLimit(bytes.TrimSpace(data[bytes.IndexByte(data, '[')+1 : bytes.LastIndexByte(data, ']')]))
}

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
	in := &exportReader{r: f}
	dec := json.NewDecoder(in)
	dec.UseNumber()
	broken := func() error {
		switch {
		case in.err == errValueTooLarge:
			return errors.New("the file has a value larger than 64 MiB that is no decision. Name the file made by dot ai eval decisions export")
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
		in.left = maxRecordBytes + 2 // with the comma and the space before it
		return dec.Decode(&raw)
	}
	// skip reads the rest of a value token by token, whatever its size.
	skip := func(t json.Token) error {
		for depth := 0; ; {
			switch t {
			case json.Delim('{'), json.Delim('['):
				depth++
			case json.Delim('}'), json.Delim(']'):
				depth--
			}
			if depth == 0 {
				return nil
			}
			var err error
			if t, err = token(); err != nil || depth > 10000 { // the depth Decode allows
				return broken()
			}
		}
	}

	tooLarge := func(number int, limit string) error {
		return fmt.Errorf("entry %d of the records is %s, the most an import takes for one decision. Check that the file is the one made by dot ai eval decisions export. If it is, copy .local/share/dotfiles/ai/decisions.json of the home that made it to the same path in a home without decisions instead, and keep its mode 0600", number, limit)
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
	seen, ids := map[string]bool{}, map[string]bool{}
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
				if err := skip(open); err != nil {
					return doc, err
				}
				if wrong == nil {
					wrong = errors.New("records: decision JSON expected an array. Check the " + exportSchema + " field types")
				}
				break
			}
			doc.Records = []record{}
			for number := 1; more(); number++ {
				if wrong != nil && seen["schema"] {
					return doc, wrong
				}
				err := value()
				if in.err == errValueTooLarge {
					if wrong == nil {
						wrong = tooLarge(number, "larger than 64 MiB")
					}
					if seen["schema"] {
						return doc, wrong
					}
					// The decoder keeps its error, so a new one reads the rest.
					if in.skipRecords() != nil {
						return doc, broken()
					}
					dec = json.NewDecoder(in)
					dec.UseNumber()
					for range 3 { // up to the open array
						if _, err := token(); err != nil {
							return doc, broken()
						}
					}
					break
				}
				if err != nil {
					return doc, broken()
				}
				if wrong != nil {
					continue
				}
				var r record
				if limit := overLimit(raw); limit != "" {
					wrong = tooLarge(number, limit)
				} else if err := decodeAs(raw, &r, exportSchema); err != nil {
					wrong = fmt.Errorf("records: array entry %d: %w", number, err)
				} else if err := r.check(number); err != nil {
					wrong = invalidExport(err)
				} else if limit := r.overLimit(); limit != "" {
					wrong = tooLarge(number, limit)
				} else if ids[r.Decision.ID] {
					wrong = invalidExport(errors.New("duplicate decision ID"))
				} else {
					ids[r.Decision.ID] = true
					doc.Records = append(doc.Records, r)
				}
			}
			if _, err := token(); err != nil {
				return doc, broken()
			}
		default:
			first, err := token()
			if err != nil {
				return doc, broken()
			}
			if err := skip(first); err != nil {
				return doc, err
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

// exportReader stops when one value takes more than left bytes. The decoder
// reads ahead, so it can hold up to twice the limit. White space between the
// records becomes one space, so that it counts for none of them.
type exportReader struct {
	r    io.Reader
	left int
	err  error

	depth                  int
	quoted, escaped, space bool // the state after the last byte
}

func (v *exportReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.left == 0 {
		v.err = errValueTooLarge
		return 0, v.err
	}
	for {
		n, err := v.r.Read(p[:min(len(p), v.left)])
		kept := v.squeeze(p[:n])
		v.left -= kept
		v.err = err
		if kept > 0 || n == 0 || err != nil {
			return kept, err
		}
	}
}

// skipRecords drops the rest of the records array. The next read starts the
// file again with an empty array in its place.
func (v *exportReader) skipRecords() error {
	buf := make([]byte, 32<<10)
	for {
		n, err := v.r.Read(buf)
		for i := range n {
			if v.squeeze(buf[i : i+1]); v.depth < 2 {
				rest := io.MultiReader(strings.NewReader(`{"records":[]`), bytes.NewReader(buf[i+1:n]), v.r)
				*v = exportReader{r: rest}
				return nil
			}
		}
		if err != nil {
			v.err = err
			return err
		}
	}
}

func (v *exportReader) squeeze(p []byte) int {
	n := 0
	for _, c := range p {
		space := false
		switch {
		case v.escaped:
			v.escaped = false
		case v.quoted:
			v.escaped, v.quoted = c == '\\', c != '"'
		case c == '"':
			v.quoted = true
		case c == '{' || c == '[':
			v.depth++
		case c == '}' || c == ']':
			v.depth--
		case v.depth < 3 && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			if v.space {
				continue
			}
			c, space = ' ', true
		}
		v.space = space
		p[n] = c
		n++
	}
	return n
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

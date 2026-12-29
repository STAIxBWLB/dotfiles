package aiprofiles

import (
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

// ConvertReport is the dot.ai.profiles.convert/v1 document.
type ConvertReport struct {
	Schema          string             `json:"schema"`
	File            string             `json:"file"`
	Outcome         string             `json:"outcome"`
	Reason          string             `json:"reason,omitempty"`
	Rows            int                `json:"rows"`
	Converted       int                `json:"converted"`
	AlreadyRecorded int                `json:"already_recorded"`
	Unresolved      int                `json:"unresolved"`
	Profiles        []ConvertedProfile `json:"profiles"`
	Details         []ConvertDetail    `json:"details"`
}

type ConvertedProfile struct {
	ID         string `json:"id"`
	Supersedes string `json:"supersedes"`
	Judgments  int    `json:"judgments"`
}

type ConvertDetail struct {
	Row     int    `json:"row"`
	Outcome string `json:"outcome"`
	Code    string `json:"code"`
	Name    string `json:"name"`
	Profile string `json:"profile,omitempty"`
}

const maxConvertBytes = 1024 * 1024

var convertColumns = []string{"name", "task", "fit", "reason", "date", "reference", "run", "checksum"}

// RefuseConvert is the report of a refused call. A refusal can come after rows
// were counted. It reports none of them, so it never looks like a partial
// conversion.
func RefuseConvert(file string, err error) ConvertReport {
	name := filepath.Base(file)
	if looksLikeCredential(name) || textHoldsBadURL(name) {
		name = ""
	}
	return ConvertReport{
		Schema: "dot.ai.profiles.convert/v1", File: name, Outcome: "refused", Reason: err.Error(),
		Profiles: []ConvertedProfile{}, Details: []ConvertDetail{},
	}
}

// Convert turns a judgments CSV into profiles that supersede the current
// ones. It never writes the catalog. A dry run also leaves output unwritten.
func (c Catalog) Convert(file, suffix, output string, dryRun bool) (ConvertReport, error) {
	result := ConvertReport{
		Schema: "dot.ai.profiles.convert/v1", File: filepath.Base(file),
		Profiles: []ConvertedProfile{}, Details: []ConvertDetail{},
	}
	refuse := func(err error) (ConvertReport, error) { return RefuseConvert(file, err), err }
	if looksLikeCredential(result.File) || textHoldsBadURL(result.File) {
		return refuse(errors.New("judgments CSV file name looks like a credential. Rename the file and retry"))
	}
	if suffix == "" {
		return refuse(errors.New("supply the required --id-suffix"))
	}
	if err := c.checkHome(); err != nil {
		return refuse(err)
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return refuse(errors.New("cannot open the judgments CSV as a regular file. Check its path and permissions"))
	}
	if info.Size() > maxConvertBytes {
		return refuse(errors.New("judgments CSV is larger than 1 MiB. Split the table and retry"))
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return refuse(errors.New("cannot read the judgments CSV. Check its path and permissions"))
	}
	if !utf8.Valid(data) {
		return refuse(errors.New("judgments CSV is not UTF-8. Save it as UTF-8 and retry"))
	}
	records, err := parseConvertCSV(data)
	if err != nil {
		return refuse(err)
	}
	profiles, err := c.load()
	if err != nil {
		return refuse(err)
	}
	var checksums map[string]string
	readable := true
	checksums, err = aieval.NewStore(c.home).AcceptedChecksums()
	if err != nil {
		readable = false
	}
	current := currentProfileIDs(profiles)
	byID := make(map[string]Profile, len(profiles))
	for _, p := range profiles {
		byID[p.ID] = p
	}
	type pending struct {
		source Profile
		next   Profile
		count  int
	}
	pendingByID := map[string]*pending{}
	var order []string
	seenRows := map[string]bool{}
	for i, rec := range records {
		row := i + 1
		key := fmt.Sprintf("%q", rec.values) // A cell can hold any separator.
		if seenRows[key] {
			result.Unresolved++
			result.Details = append(result.Details, ConvertDetail{Row: row, Outcome: "unresolved", Code: "repeated-row", Name: rec.get("name")})
			continue
		}
		seenRows[key] = true
		target, judgment, code := convertRow(rec, profiles, current, byID, checksums, readable)
		if code != "" {
			result.Unresolved++
			result.Details = append(result.Details, ConvertDetail{Row: row, Outcome: "unresolved", Code: code, Name: rec.get("name"), Profile: target.ID})
			continue
		}
		if slices.ContainsFunc(target.Judgments, func(j Judgment) bool { return judgmentsEqual(j, judgment) }) {
			result.AlreadyRecorded++
			continue
		}
		p, ok := pendingByID[target.ID]
		// Different names or an omitted checksum can spell the same judgment.
		if ok && slices.ContainsFunc(p.next.Judgments, func(j Judgment) bool { return judgmentsEqual(j, judgment) }) {
			result.Unresolved++
			result.Details = append(result.Details, ConvertDetail{Row: row, Outcome: "unresolved", Code: "repeated-row", Name: rec.get("name"), Profile: target.ID})
			continue
		}
		result.Converted++
		if !ok {
			p = &pending{source: target, next: makeSuccessor(target, target.ID+suffix)}
			pendingByID[target.ID] = p
			order = append(order, target.ID)
		}
		p.next.Judgments = append(p.next.Judgments, judgment)
		p.count++
	}
	result.Rows = len(records)
	merged := slices.Clone(profiles)
	used := map[string]bool{}
	for _, p := range profiles {
		used[p.ID] = true
		used[p.Supersedes] = true
	}
	for _, id := range order {
		p := pendingByID[id]
		if !validID.MatchString(p.next.ID) || looksLikeCredential(p.next.ID) {
			return refuse(fmt.Errorf("the new ID for profile %s is invalid. Use a short --id-suffix from a-z, 0-9, dot, underscore and hyphen", id))
		}
		if used[p.next.ID] {
			return refuse(fmt.Errorf("new profile ID %s is already in use. Choose another --id-suffix", p.next.ID))
		}
		used[p.next.ID] = true
		if err := p.next.validate(); err != nil {
			return refuse(err)
		}
		merged = append(merged, p.next)
		result.Profiles = append(result.Profiles, ConvertedProfile{ID: p.next.ID, Supersedes: p.next.Supersedes, Judgments: p.count})
	}
	if err := validateMerged(merged); err != nil {
		return refuse(err)
	}
	if result.Unresolved > 0 {
		result.Outcome = "unresolved"
		return result, fmt.Errorf("%d row(s) unresolved. Correct the table and retry", result.Unresolved)
	}
	if result.Converted == 0 {
		result.Outcome = "already-recorded"
		return result, nil
	}
	if output != "" {
		if err := aieval.NewStore(c.home).CheckOutput(output, "converted profiles output"); err != nil {
			return refuse(err)
		}
		doc := Document{Schema: Schema, Profiles: make([]Profile, 0, len(order))}
		for _, id := range order {
			doc.Profiles = append(doc.Profiles, pendingByID[id].next)
		}
		data, err := aieval.CanonicalJSON(doc, true)
		if err != nil {
			return refuse(errors.New("cannot encode the converted profiles. Check the profile values and retry"))
		}
		if dryRun {
			err = aieval.CheckExportPath(output, "converted profiles")
		} else {
			err = writeExport(output, data, "converted profiles")
		}
		var published aieval.PublishedError
		if errors.As(err, &published) {
			result.Outcome, result.Reason = "converted", err.Error()
			return result, err
		}
		if errors.As(err, new(aieval.UncertainError)) {
			result.Outcome, result.Reason = "uncertain", err.Error()
			return result, err
		}
		if err != nil {
			return refuse(err)
		}
	}
	result.Outcome = "converted"
	return result, nil
}

// writeExport is replaced in tests: no real file system gives the errors of a
// link that cannot be checked on request.
var writeExport = aieval.WriteExportAs

type convertRecord struct {
	values []string
	cols   map[string]int
}

func (r convertRecord) get(name string) string {
	if i, ok := r.cols[name]; ok && i < len(r.values) {
		return r.values[i]
	}
	return ""
}

func parseConvertCSV(data []byte) ([]convertRecord, error) {
	text := strings.TrimPrefix(string(data), "\ufeff")
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = false
	all, err := reader.ReadAll()
	if err != nil {
		return nil, errors.New("malformed judgments CSV. Check the file syntax and retry")
	}
	if len(all) == 0 {
		return nil, errors.New("judgments CSV has no header. Add a header row and retry")
	}
	header := all[0]
	cols := map[string]int{}
	for i, name := range header {
		if !slices.Contains(convertColumns, name) {
			return nil, fmt.Errorf("unknown name in judgments CSV header column %d. Use %s", i+1, strings.Join(convertColumns, ", "))
		}
		if _, dup := cols[name]; dup {
			return nil, fmt.Errorf("repeated column %s in the judgments CSV header. List each column once", name)
		}
		cols[name] = i
	}
	for _, required := range []string{"name", "task", "fit", "reason", "date"} {
		if _, ok := cols[required]; !ok {
			return nil, fmt.Errorf("judgments CSV is missing the required column %s. Add it to the header", required)
		}
	}
	out := make([]convertRecord, 0, len(all)-1)
	for i, row := range all[1:] {
		if len(row) != len(header) {
			return nil, fmt.Errorf("judgments CSV row %d has %d fields for %d header columns. Check the row and retry", i+1, len(row), len(header))
		}
		rec := convertRecord{values: row, cols: cols}
		for _, name := range convertColumns {
			if v := rec.get(name); v != "" && (looksLikeCredential(v) || textHoldsBadURL(v)) {
				return nil, fmt.Errorf("judgments CSV row %d column %s looks like a credential or holds a URL with user information or a query. Remove it and retry", i+1, name)
			}
		}
		if rec.get("checksum") != "" && rec.get("run") == "" {
			return nil, fmt.Errorf("judgments CSV row %d has a checksum without a run. Add the run and retry", i+1)
		}
		out = append(out, rec)
	}
	return out, nil
}

func currentProfileIDs(profiles []Profile) map[string]bool {
	current := make(map[string]bool, len(profiles))
	for _, p := range profiles {
		current[p.ID] = true
	}
	for _, p := range profiles {
		if p.Supersedes != "" {
			delete(current, p.Supersedes)
		}
	}
	return current
}

// convertRow resolves one record and builds its judgment. A non-empty code
// means the row is unresolved; target names the resolved profile when one
// was found.
func convertRow(rec convertRecord, profiles []Profile, current map[string]bool, byID map[string]Profile, checksums map[string]string, readable bool) (Profile, Judgment, string) {
	name, task, fit, reason, date := rec.get("name"), rec.get("task"), rec.get("fit"), rec.get("reason"), rec.get("date")
	if name == "" || task == "" || fit == "" || reason == "" || date == "" {
		return Profile{}, Judgment{}, "missing-value"
	}
	if !slices.Contains(tasks, task) {
		return Profile{}, Judgment{}, "unknown-task"
	}
	if !slices.Contains(fits, fit) {
		return Profile{}, Judgment{}, "unknown-fit"
	}
	if !validDate(date) {
		return Profile{}, Judgment{}, "invalid-date"
	}
	target, code := resolveConvertName(name, profiles, current, byID)
	if code != "" {
		return Profile{}, Judgment{}, code
	}
	run, checksum, reference := rec.get("run"), rec.get("checksum"), rec.get("reference")
	judgment := Judgment{Task: task, Fit: fit, Reason: reason, Date: date}
	if reference != "" {
		judgment.Evidence = append(judgment.Evidence, Evidence{Reference: reference})
	}
	if run != "" {
		accepted, ok := checksums[run]
		if !readable || !ok {
			return target, Judgment{}, "no-run"
		}
		if checksum == "" {
			checksum = accepted
		}
		if checksum != accepted {
			return target, Judgment{}, "run-changed"
		}
		judgment.Evidence = append(judgment.Evidence, Evidence{Run: run, Checksum: checksum})
	}
	return target, judgment, ""
}

func resolveConvertName(name string, profiles []Profile, current map[string]bool, byID map[string]Profile) (Profile, string) {
	if named, ok := byID[name]; ok {
		if current[named.ID] {
			return named, ""
		}
		// Follow superseded-by links to the current end of the chain.
		end := named
		seen := map[string]bool{named.ID: true}
		for {
			var next *Profile
			for i := range profiles {
				if profiles[i].Supersedes == end.ID {
					next = &profiles[i]
					break
				}
			}
			if next == nil || seen[next.ID] {
				break
			}
			seen[next.ID] = true
			end = *next
		}
		if current[end.ID] && end.Model == named.Model && variantDigest(end.Variant) == variantDigest(named.Variant) {
			return end, ""
		}
		return Profile{}, "superseded-variant"
	}
	var aliasMatch *Profile
	for i := range profiles {
		if !current[profiles[i].ID] {
			continue
		}
		if slices.Contains(profiles[i].Aliases, name) {
			p := profiles[i]
			aliasMatch = &p
		}
	}
	if aliasMatch != nil {
		return *aliasMatch, ""
	}
	var modelMatch *Profile
	for i := range profiles {
		if !current[profiles[i].ID] || profiles[i].Model != name {
			continue
		}
		if modelMatch != nil {
			return Profile{}, "ambiguous-name"
		}
		p := profiles[i]
		modelMatch = &p
	}
	if modelMatch != nil {
		return *modelMatch, ""
	}
	return Profile{}, "no-profile"
}

func judgmentsEqual(a, b Judgment) bool {
	return a.Task == b.Task && a.Fit == b.Fit && a.Reason == b.Reason && a.Date == b.Date &&
		slices.Equal(a.Evidence, b.Evidence)
}

// makeSuccessor copies a stored profile under a new ID for set and convert.
// Judgments are cloned because both callers append to them.
func makeSuccessor(old Profile, newID string) Profile {
	next := old
	next.ID, next.Supersedes = newID, old.ID
	next.Provenance = nil
	next.Judgments = slices.Clone(old.Judgments)
	return next
}

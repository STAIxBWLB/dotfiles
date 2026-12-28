package aidecisions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"unsafe"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

// lowLimits keeps the tests at a limit fast. The race detector makes a file of
// the full size take minutes.
const lowerBy = 16

func lowLimits(t *testing.T) {
	size, commas := maxRecordBytes, maxRecordCommas
	t.Cleanup(func() { maxRecordBytes, maxRecordCommas = size, commas })
	maxRecordBytes, maxRecordCommas = size/lowerBy, commas/lowerBy
}

// The messages name the limits in words.
func TestImportLimits(t *testing.T) {
	if maxRecordBytes != 64<<20 || maxRecordCommas != 1048576 {
		t.Fatal(maxRecordBytes, maxRecordCommas)
	}
}

// The limit applies to one decision, so every export can be imported again.
func TestImportSizeLimit(t *testing.T) {
	lowLimits(t)
	limit := maxRecordBytes
	data := exported(t, moved(t))
	pad := func(size int, at string) string {
		i := bytes.Index(data, []byte(at)) + len(at)
		return exportFile(t, slices.Concat(data[:i], bytes.Repeat([]byte("\n"), size), data[i:]))
	}
	dst := Store{t.TempDir()}
	inOneRecord := pad(limit+1<<20, `"checksum":`)
	for _, dry := range []bool{true, false} {
		r, err := dst.Import(inOneRecord, dry)
		if err == nil || r.Outcome != "refused" || !strings.Contains(r.Reason, "64 MiB") || !strings.Contains(r.Reason, "dot ai eval decisions export") {
			t.Fatalf("a decision over the limit: %+v %v", r, err)
		}
	}
	if stored(t, dst) != "" {
		t.Fatal("a refused import wrote the store")
	}

	// Three records with space between them: more than the limit in one file.
	gap := slices.Concat([]byte("\n    },"), bytes.Repeat([]byte("\n"), 40<<20/lowerBy), []byte("{"))
	file := bytes.ReplaceAll(data, []byte("\n    },\n    {"), gap)
	if len(file) < limit {
		t.Fatal(len(file))
	}
	if r, err := dst.Import(exportFile(t, file), false); err != nil || len(r.Decisions) != 3 {
		t.Fatalf("a file over the limit of one decision: %+v %v", r, err)
	}
	if !bytes.Equal(exported(t, dst), data) {
		t.Fatal("the import changed the decisions")
	}
}

// The limit counts the bytes of the decision itself, wherever it is in the file.
func TestImportSizeLimitIsExact(t *testing.T) {
	lowLimits(t)
	data := string(exported(t, moved(t)))
	start := strings.Index(data, "[") + 1
	end := strings.LastIndex(data, "\n  ]")
	records := strings.Split(strings.TrimSpace(data[start:end]), "\n    },\n    ")
	for i := range records[:len(records)-1] {
		records[i] += "\n    }"
	}
	for _, at := range []int{0, len(records) - 1} {
		for _, over := range []int{0, 1} {
			sized := slices.Clone(records)
			sized[at] = "{" + strings.Repeat("\n", maxRecordBytes+over-len(sized[at])) + sized[at][1:]
			if len(sized[at]) != maxRecordBytes+over {
				t.Fatal(len(sized[at]))
			}
			gap := "," + strings.Repeat(" \n", 1<<20)
			_, err := (Store{t.TempDir()}).Import(exportFile(t, []byte(data[:start]+strings.Join(sized, gap)+data[end:])), true)
			if over == 0 && err != nil || over == 1 && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("entry %d of the records is larger than 64 MiB", at+1))) {
				t.Errorf("record %d, %d over the limit: %v", at+1, over, err)
			}
		}
	}
}

// White space inside a string is content, also after an escaped quote.
func TestExportReaderKeepsStrings(t *testing.T) {
	const in = "{ \n \"a \\\"  b\\\\\" :\t\n [ {  \"c\":  1 } ,\n\n {} ] }"
	const want = "{ \"a \\\"  b\\\\\" : [ {  \"c\":  1 } , {} ] }"
	for _, r := range []io.Reader{strings.NewReader(in), iotest.OneByteReader(strings.NewReader(in))} {
		if got, err := io.ReadAll(&exportReader{r: r, left: maxRecordBytes}); err != nil || string(got) != want {
			t.Errorf("got %q %v", got, err)
		}
	}
}

// A larger file of another kind can lie beside the export.
func TestImportNamesALargeForeignFile(t *testing.T) {
	lowLimits(t)
	const entry = `{"output":"0123456789"},`
	runs := "[" + strings.Repeat(entry, maxRecordBytes/len(entry)+1) + "{}]"
	want := "this is not a " + exportSchema + " file"
	for name, c := range map[string]struct{ file, want string }{
		"unknown field":  {`{"runs":` + runs + `,"schema":"other/v1"}`, want},
		"records object": {`{"records":{"runs":` + runs + `},"schema":"other/v1"}`, want},
		"single value":   {`{"text":"` + strings.Repeat("x", 2*maxRecordBytes+1) + `","schema":"other/v1"}`, "that is no decision"},
		"many commas":    {`{"records":[{"note":"` + strings.Repeat(",", maxRecordCommas+1) + `"}],"schema":"other/v1"}`, want},
		"large record":   {`{"records":[{"text":"` + strings.Repeat(`x\\\"]`, maxRecordBytes) + `"},{}],"schema":"other/v1"}`, want},
		"no schema":      {`{"records":[{"runs":` + runs + `}]}`, want},
		"cut file":       {`{"records":[{"runs":` + runs + `}],"schema`, "JSON"},
		"cut record":     {`{"records":[{"runs":` + runs, "JSON"},
		"large export":   {`{"records":[{"runs":` + runs + `}],"schema":"` + exportSchema + `"}`, "entry 1 of the records is larger than 64 MiB"},
		"nesting":        {`{"runs":` + strings.Repeat("[", 20000), "JSON"},
	} {
		if _, err := (Store{t.TempDir()}).Import(exportFile(t, []byte(c.file)), true); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
}

// The rest of a file after an entry over the limit is read, but not kept.
func TestImportSkipsALargeRecordInConstantMemory(t *testing.T) {
	lowLimits(t)
	took := func(size int) uint64 {
		text := io.LimitReader(repeated("x"), int64(size))
		file := io.MultiReader(strings.NewReader(`{"records":[{"text":"`), text, strings.NewReader(`"}],"schema":"other/v1"}`))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := decodeExport(file)
		runtime.ReadMemStats(&after)
		if err == nil || !strings.Contains(err.Error(), "this is not a "+exportSchema+" file") {
			t.Fatal(err)
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	small, large := took(2*maxRecordBytes), took(10*maxRecordBytes)
	if large > small+uint64(maxRecordBytes) {
		t.Errorf("%d KiB for a small entry, %d KiB for a large one", small>>10, large>>10)
	}
}

// repeated is an endless reader of one byte.
type repeated string

func (r repeated) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r[0]
	}
	return len(p), nil
}

// The first repeat settles the refusal, so no later copy is kept.
func TestImportStopsAtTheFirstRepeatedDecision(t *testing.T) {
	data := string(exported(t, moved(t)))
	start, end := strings.Index(data, "[")+1, strings.LastIndex(data, "\n  ]")
	first, _, _ := strings.Cut(data[start:end], "\n    },")
	first += "\n    }"
	copies := first + strings.Repeat(","+first, 50)
	for name, c := range map[string]struct {
		file, want string
	}{
		"schema last":            {`{"records":[` + copies + `],"schema":"` + exportSchema + `"}`, "duplicate decision ID"},
		"schema first, cut file": {`{"schema":"` + exportSchema + `","records":[` + copies, "duplicate decision ID"},
		"other schema":           {`{"records":[` + copies + `],"schema":"other/v1"}`, "this is not a " + exportSchema + " file"},
	} {
		doc, err := decodeExport(strings.NewReader(c.file))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
		if len(doc.Records) != 1 {
			t.Errorf("%s: %d records kept", name, len(doc.Records))
		}
	}
}

// An export can have the name of the store too, so the advice names the store.
func TestImportNamesTheStoreToCopy(t *testing.T) {
	lowLimits(t)
	_, err := decodeExport(strings.NewReader(`{"schema":"` + exportSchema + `","records":[{"text":"` + strings.Repeat("x", 2*maxRecordBytes) + `"}]}`))
	for _, want := range []string{".local/share/dotfiles/ai/decisions.json", "a home without decisions", "mode 0600"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q in %v", want, err)
		}
	}
}

// The limits are for one decision. No limit applies to the whole file. The size
// is space inside the records, which counts like any content but costs no
// digest: with text of that size the race detector takes minutes.
func TestImportTakesAFileOver64MiB(t *testing.T) {
	data := exported(t, moved(t))
	at := []byte(`"checksum":`)
	space := bytes.Repeat([]byte("\n"), 22<<20)
	file := exportFile(t, bytes.ReplaceAll(data, at, slices.Concat(at, space)))
	if info, err := os.Stat(file); err != nil || info.Size() <= 64<<20 {
		t.Fatal(info, err)
	}
	dst := Store{t.TempDir()}
	if r, err := dst.Import(file, false); err != nil || len(r.Decisions) != 3 {
		t.Fatalf("%d decisions, %v", len(r.Decisions), err)
	}
	if !bytes.Equal(exported(t, dst), data) {
		t.Fatal("the import changed the decisions")
	}
}

// One damaged decision can name millions of choices as well.
func TestImportLimitsTheEntriesOfADecision(t *testing.T) {
	lowLimits(t)
	file := exportFile(t, []byte(`{"records":[{"decision":{"choices":[`+strings.Repeat("null,", 12<<20/lowerBy)+`null]}}],"schema":"`+exportSchema+`"}`))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := (Store{t.TempDir()}).Import(file, true)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "entry 1 of the records is made of more than 1048576 comma") {
		t.Fatal(err)
	}
	// The file and the copies of the decoder, but no list of choices.
	if took := after.TotalAlloc - before.TotalAlloc; took > 8*uint64(maxRecordBytes) {
		t.Errorf("the import took %d MiB", took>>20)
	}
}

// Select and import measure a decision alike: as the bytes of an export.
func TestDecisionLimitsAreInclusive(t *testing.T) {
	lowLimits(t)
	yes := true
	r := record{Decision: example("one", ""), Historical: &yes, RecordedAt: "2026-01-01T00:00:00Z"}
	r.Decision.Reason = ""
	r.Checksum = r.Decision.digest()
	file, err := aieval.CanonicalJSON(exportDocument{exportSchema, []record{r}}, true)
	if err != nil {
		t.Fatal(err)
	}
	raw := file[bytes.Index(file, []byte("    {"))+4 : bytes.LastIndex(file, []byte("    }"))+5]
	for name, c := range map[string]struct {
		pad  string
		room int
	}{
		"bytes":  {"x", maxRecordBytes - len(raw)},
		"commas": {",", maxRecordCommas - bytes.Count(raw, []byte(","))},
	} {
		for _, over := range []int{0, 1} {
			r.Decision.Reason = strings.Repeat(c.pad, c.room+over)
			if limit := r.overLimit(); (limit != "") != (over == 1) {
				t.Errorf("%s, %d over the limit: %q", name, over, limit)
			}
		}
	}
}

// A file without indentation can be smaller than the next export of it.
func TestImportMeasuresTheNextExport(t *testing.T) {
	lowLimits(t)
	yes := true
	r := record{Decision: example("one", ""), Historical: &yes, RecordedAt: "2026-01-01T00:00:00Z"}
	r.Decision.Reason = strings.Repeat("long reason ", 4<<20/lowerBy)
	r.Decision.Choices[0].Rejected = slices.Repeat([]Rejection{{"z", "r"}}, 300000/lowerBy)
	r.Checksum = r.Decision.digest()
	data, err := json.Marshal(exportDocument{exportSchema, []record{r}})
	if err != nil || len(data) > maxRecordBytes {
		t.Fatal(len(data), err)
	}
	s, file := Store{t.TempDir()}, exportFile(t, data)
	for _, dry := range []bool{true, false} {
		if _, err := s.Import(file, dry); err == nil || !strings.Contains(err.Error(), "entry 1 of the records is larger than 64 MiB") {
			t.Errorf("dry %v: %v", dry, err)
		}
	}
	if stored(t, s) != "" {
		t.Error("a refused import wrote the store")
	}
}

// Select adds the variant of the catalog to each choice. It must not record
// what an import would refuse.
func TestSelectRefusesWhatImportWould(t *testing.T) {
	lowLimits(t)
	s := seeded(t)
	devices := make([]string, 300000/lowerBy)
	for i := range devices {
		devices[i] = fmt.Sprintf("gpu%d", i)
	}
	p := aiprofiles.Profile{ID: "wide", Model: "same", Variant: &aiprofiles.Variant{Devices: devices}, Routes: []aiprofiles.Route{{Gateway: "lab", Model: "a-1"}}}
	if _, err := aiprofiles.NewCatalog(s.Home).Import(input(t, aiprofiles.Document{Schema: aiprofiles.Schema, Profiles: []aiprofiles.Profile{p}}), false); err != nil {
		t.Fatal(err)
	}
	d := example("wide", "")
	c := Choice{Primary: Selection{Profile: "wide", Routes: []Route{{Gateway: "lab", Model: "a-1"}}}, Exceptions: []Exception{{"wide", "no-evidence", "trial"}}}
	d.Choices = nil
	for _, task := range []string{"coding", "bug-fix", "review", "long-context"} {
		c.Task = task
		d.Choices = append(d.Choices, c)
	}
	was := stored(t, s)
	for _, dry := range []bool{true, false} {
		if r, err := s.Select(input(t, d), false, dry); err == nil || r.Outcome != "refused" || !strings.Contains(r.Reason, "could not be imported") {
			t.Fatalf("dry %v: %s %v", dry, r.Outcome, err)
		}
	}
	if stored(t, s) != was {
		t.Fatal("a refused selection was recorded")
	}
	d.Choices = d.Choices[:1]
	selectOK(t, s, d, false)
	if _, err := (Store{t.TempDir()}).Import(exportFile(t, exported(t, s)), true); err != nil {
		t.Fatal(err)
	}
}

// Indentation makes a stored decision larger than its input file.
func TestImportTakesTheLargestInput(t *testing.T) {
	src, dst := seeded(t), Store{t.TempDir()}
	d := example("large", "")
	d.Choices[0].Rejected = slices.Repeat([]Rejection{{"z", "r"}}, 30000)
	selectOK(t, src, d, true)
	data := exported(t, src)
	if r, err := dst.Import(exportFile(t, data), false); err != nil || len(r.Decisions) != 1 {
		t.Fatal(r.Reason, err)
	}
	if !bytes.Equal(exported(t, dst), data) {
		t.Fatal("the import changed the decision")
	}
}

// A small file can name millions of records. Only checked ones may be kept.
func TestImportChecksRecordsBeforeKeepingThem(t *testing.T) {
	const count = 1 << 18
	nulls := strings.Repeat("null,", count) + "null"
	for name, c := range map[string]struct{ file, want string }{
		"schema first": {`{"schema":"` + exportSchema + `","records":[` + nulls + `]}`, "record 1: "},
		"schema last":  {`{"records":[` + nulls + `],"schema":"` + exportSchema + `"}`, "record 1: "},
		"other schema": {`{"records":[` + nulls + `],"schema":"other/v1"}`, "this is not a " + exportSchema + " file"},
	} {
		file := exportFile(t, []byte(c.file))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := (Store{t.TempDir()}).Import(file, true)
		runtime.ReadMemStats(&after)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
		// The race detector makes the decoder allocate about 100 bytes for each.
		if took := after.TotalAlloc - before.TotalAlloc; took > uint64(unsafe.Sizeof(record{}))*count {
			t.Errorf("%s: the import took %d MiB", name, took>>20)
		} else {
			t.Logf("%s: %d KiB", name, took>>10)
		}
	}
}

func TestImportReadsTheFileStrictly(t *testing.T) {
	data := string(exported(t, moved(t)))
	const last = `"schema": "` + exportSchema + `"`
	if !strings.HasSuffix(data, last+"\n}\n") {
		t.Fatal(data[len(data)-80:])
	}
	with := func(end string) string { return strings.TrimSuffix(data, last+"\n}\n") + end }
	record := with("")
	record = record[strings.Index(record, "["):strings.LastIndex(record, ",")]
	for name, c := range map[string]struct{ file, want string }{
		"other schema":               {with(`"schema":"other/v1"}`), "this is not a " + exportSchema + " file"},
		"other schema, wrong record": {`{"records":[{"name":1}],"schema":"other/v1"}`, "this is not a " + exportSchema + " file"},
		"no schema":                  {`{"records":[]}`, "this is not a " + exportSchema + " file"},
		"null":                       {`null`, "this is not a " + exportSchema + " file"},
		"array":                      {record, "this is not a " + exportSchema + " file"},
		"empty":                      {``, "JSON"},
		"second document":            {data + data, "JSON"},
		"text at the end":            {data + "x", "JSON"},
		"cut file":                   {data[:len(data)-3], "JSON"},
		"comma at the end":           {with(last + ",}"), "JSON"},
		"comma in records":           {`{"records":[,],` + last + `}`, "JSON"},
		"duplicate schema":           {with(last + "," + last + "}"), "duplicate decision JSON field schema"},
		"duplicate records":          {with(last + `,"records":[]}`), "duplicate decision JSON field records"},
		"case of a key":              {with(`"Schema":"` + exportSchema + `"}`), "this is not a " + exportSchema + " file"},
		"invalid UTF-8 key":          {with(last + ",\"sch\xffema\":1}"), "unknown decision JSON field"},
		"invalid UTF-8 value":        {with("\"schema\":\"\xff\"}"), "JSON"},
		"lone surrogate":             {with(`"schema":"\ud800"}`), "JSON"},
		"number as schema":           {with(`"schema":1}`), "field types"},
		"records object":             {`{"records":{},` + last + `}`, "expected an array"},
		"unknown record field":       {`{"records":[{"name":1}],` + last + `}`, "array entry 1: unknown decision JSON field"},
	} {
		s := Store{t.TempDir()}
		if r, err := s.Import(exportFile(t, []byte(c.file)), false); err == nil || r.Outcome != "refused" || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
		if stored(t, s) != "" {
			t.Errorf("%s: a refused import wrote the store", name)
		}
	}
}

// scoped returns example(id, prev) in another scope.
func scoped(id, prev, scope string) Decision {
	d := example(id, prev)
	d.Scope = scope
	return d
}

// The current decision of one side can have an ID that the other side uses in
// another scope. That is no evidence that one chain continues the other.
func TestImportReportsScopeConflictBesideForeignID(t *testing.T) {
	withForeign, plain := seeded(t), seeded(t)
	selectOK(t, withForeign, scoped("yours", "", "lab"), false)
	selectOK(t, withForeign, scoped("mine", "", "zoo"), false)
	selectOK(t, plain, scoped("mine", "", "lab"), false)
	for _, tc := range []struct {
		here, there Store
		want        string
	}{
		{plain, withForeign, "scope lab has two current decisions, mine here and yours in the file"},
		{withForeign, plain, "scope lab has two current decisions, yours here and mine in the file"},
	} {
		file, was := exportFile(t, exported(t, tc.there)), stored(t, tc.here)
		for _, dry := range []bool{true, false} {
			r, err := tc.here.Import(file, dry)
			if err == nil || !strings.Contains(r.Reason, "decision mine is already recorded here with different content") || strings.Count(r.Reason, tc.want) != 1 {
				t.Errorf("dry %v: want the ID conflict and %q in %q", dry, tc.want, r.Reason)
			}
		}
		if stored(t, tc.here) != was {
			t.Error("a refused import changed the store")
		}
	}
}

func TestImportReportsAllConflicts(t *testing.T) {
	here, there := seeded(t), seeded(t)
	selectOK(t, here, example("same", ""), false)
	selectOK(t, here, scoped("mine", "", "lab"), false)
	selectOK(t, here, scoped("left", "", "zoo"), false)

	changed := example("same", "")
	changed.Reason = "another reason"
	selectOK(t, there, changed, false)
	selectOK(t, there, scoped("yours", "", "lab"), false)
	selectOK(t, there, scoped("right", "", "zoo"), false)
	file := exportFile(t, exported(t, there))

	was := stored(t, here)
	for _, dry := range []bool{true, false} {
		r, err := here.Import(file, dry)
		if err == nil || r.Outcome != "refused" {
			t.Fatalf("%+v %v", r, err)
		}
		for _, want := range []string{"decision same is already recorded here with different content", "scope lab has two current decisions, mine here and yours", "scope zoo has two current decisions, left here and right"} {
			if strings.Count(r.Reason, want) != 1 {
				t.Errorf("want %q once in %q", want, r.Reason)
			}
		}
		// The changed decision is one conflict, not also one of its scope.
		if strings.Contains(r.Reason, "scope team") {
			t.Errorf("the ID conflict is reported twice: %q", r.Reason)
		}
	}
	if stored(t, here) != was {
		t.Error("a refused import changed the store")
	}
}

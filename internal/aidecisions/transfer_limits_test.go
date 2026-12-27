package aidecisions

import (
	"bytes"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The limit applies to one decision, so every export can be imported again.
func TestImportSizeLimit(t *testing.T) {
	const limit = 64 << 20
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
	gap := slices.Concat([]byte("\n    },"), bytes.Repeat([]byte("\n"), 40<<20), []byte("{"))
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
	const count = 4 << 20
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
		// A kept record takes more than 100 bytes.
		if took := after.TotalAlloc - before.TotalAlloc; took > 100*count {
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

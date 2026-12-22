package aieval

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func evalJSON(runs string) string {
	return `{"schema":"dot.ai.eval/v1","runs":[` + runs + `]}`
}

func TestDecodeStrict(t *testing.T) {
	tests := []struct {
		name, input string
	}{
		{"syntax", "{"},
		{"trailing", evalJSON("") + " {}"},
		{"schema", `{"schema":"dot.ai.eval/v2","runs":[]}`},
		{"field", evalJSON(`{"id":"r","config":{"token":"fixture-secret"}}`)},
		{"case-folded field", evalJSON(`{"ID":"r"}`)},
		{"duplicate key", evalJSON(`{"id":"r","id":"s"}`)},
		{"parent ID", evalJSON(`{"id":"../x"}`)},
		{"absolute ID", evalJSON(`{"id":"/x"}`)},
		{"empty ID", evalJSON(`{"id":""}`)},
		{"tab ID", evalJSON(`{"id":"x\ty"}`)},
		{"long ID", evalJSON(`{"id":"` + strings.Repeat("x", 65) + `"}`)},
		{"duplicate run", evalJSON(`{"id":"r"},{"id":"r"}`)},
		{"duplicate case", evalJSON(`{"id":"r","cases":[{"id":"c","kind":"service","status":"fail"},{"id":"c","kind":"service","status":"pass"}]}`)},
		{"case without status", evalJSON(`{"id":"r","cases":[{"id":"c","kind":"service"}]}`)},
		{"unsupported status", evalJSON(`{"id":"r","cases":[{"id":"c","kind":"service","status":"unknown"}]}`)},
		{"negative", evalJSON(`{"id":"r","config":{"seed":-1}}`)},
		{"fractional count", evalJSON(`{"id":"r","config":{"seed":1.5}}`)},
		{"negative time", evalJSON(`{"id":"r","cases":[{"id":"c","kind":"load","status":"error","wall_seconds":-1.5}]}`)},
		{"URL credentials", evalJSON(`{"id":"r","config":{"target":"https://user:fixture-secret@example.test"}}`)},
		{"URL query", evalJSON(`{"id":"r","config":{"target":"https://example.test?key=fixture-secret"}}`)},
		{"non UTC", evalJSON(`{"id":"r","started_at":"2026-01-03T04:05:06+02:00"}`)},
		{"totals pair", evalJSON(`{"id":"r","totals":[{"kind":"load"},{"kind":"load","category":""}]}`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Decode([]byte(test.input), false)
			if err == nil || strings.Contains(err.Error(), "fixture-secret") {
				t.Fatalf("decode error = %v", err)
			}
		})
	}
}

func TestDecodeUnicodeEscapes(t *testing.T) {
	escape := func(unit rune) string { return fmt.Sprintf(`\u%04x`, unit) }
	const face = '😀'
	high, low := utf16.EncodeRune(face)
	for _, tc := range []struct {
		name, run string
	}{
		{"lone high", `{"id":"r","config":{"scenario":"` + escape(high) + `"}}`},
		{"lone low", `{"id":"r","config":{"scenario":"` + escape(low) + `"}}`},
		{"high followed by high", `{"id":"r","config":{"scenario":"` + escape(high) + escape(high) + `"}}`},
		{"unpaired escape in key", `{"id":"r","` + escape(low) + `":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode([]byte(evalJSON(tc.run)), false)
			if err == nil || !strings.Contains(err.Error(), "unpaired UTF-16 surrogate") || !strings.Contains(err.Error(), "retry") {
				t.Fatalf("decode error = %v", err)
			}
		})
	}
	for _, tc := range []struct{ raw, want string }{
		{escape(high) + escape(low), string(face)},
		{`\` + escape(high), escape(high)},
		{"�", "�"},
	} {
		doc, err := Decode([]byte(evalJSON(`{"id":"r","config":{"scenario":"`+tc.raw+`"}}`)), false)
		if err != nil || doc.Runs[0].Config.Scenario != tc.want {
			t.Fatalf("valid scenario did not survive decode: %v", err)
		}
	}
}

func TestDecodeCSVRejectsInvalidUTF8(t *testing.T) {
	data := []byte("schema,run_id,case_id,kind,status,category\ndot.ai.eval/v1,r,c,service,pass,")
	data = append(data, 0xff, '\n')
	if _, err := Decode(data, true); err == nil || !strings.Contains(err.Error(), "not UTF-8") {
		t.Fatalf("CSV decode error = %v", err)
	}
}

func TestCanonicalExchange(t *testing.T) {
	raw := evalJSON(`{"id":"trial","config":{"requested_model":"lab/alias","served_model":"lab/revision","seed":0},"cases":[{"id":"b","kind":"load","status":"missing","wall_seconds":null},{"id":"a","kind":"repository","status":"fail","category":"fix","wall_seconds":1.50,"private":{"prompt":"fixture only"}}]}`)
	doc, err := Decode([]byte(raw), false)
	if err != nil {
		t.Fatal(err)
	}
	run := doc.Runs[0]
	public, count := run.withoutPrivate()
	got, err := canonicalJSON(public, false)
	want := `{"cases":[{"category":"fix","id":"a","kind":"repository","status":"fail","wall_seconds":1.5},{"id":"b","kind":"load","status":"missing"}],"config":{"requested_model":"lab/alias","seed":0,"served_model":"lab/revision"},"id":"trial"}`
	if err != nil || count != 1 || string(got) != want || !run.Incomplete() {
		t.Fatalf("canonical = %s, omitted = %d, error = %v", got, count, err)
	}
	csv := "schema,run_id,case_id,kind,status,category,wall_seconds,config.requested_model,config.served_model,config.seed\n" +
		"dot.ai.eval/v1,trial,b,load,missing,,,lab/alias,lab/revision,0\n" +
		"dot.ai.eval/v1,extra,a,service,pass,,,,,\n" +
		"dot.ai.eval/v1,trial,a,repository,fail,fix,1.500,lab/alias,lab/revision,0\n"
	other, err := Decode([]byte(csv), true)
	if err != nil {
		t.Fatal(err)
	}
	left, _ := run.publicDigest()
	right, _ := other.Runs[0].publicDigest()
	if left == "" || left != right || len(other.Runs) != 2 {
		t.Fatalf("JSON digest %q, CSV digest %q", left, right)
	}
}

func TestCSVRefusals(t *testing.T) {
	const header = "schema,run_id,case_id,kind,status,config.seed\n"
	const first = "dot.ai.eval/v1,trial,a,load,pass,0\n"
	tests := map[string]string{
		"missing column":       "schema,run_id,case_id,kind\n",
		"unknown column":       "schema,run_id,case_id,kind,status,headers\n",
		"duplicate column":     "schema,run_id,case_id,kind,status,status\n",
		"malformed row":        header + "dot.ai.eval/v1,trial,a,load,pass\n",
		"wrong schema":         header + "dot.ai.eval/v0,trial,a,load,pass,0\n",
		"duplicate case":       header + first + first,
		"conflicting metadata": header + first + "dot.ai.eval/v1,trial,b,load,pass,1\n",
		"bad number":           header + "dot.ai.eval/v1,trial,a,load,pass,x\n",
		"hexadecimal decimal":  "schema,run_id,case_id,kind,status,wall_seconds\ndot.ai.eval/v1,trial,a,load,pass,0x1p+1\n",
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Decode([]byte(input), true)
			if err == nil {
				t.Fatal("invalid CSV accepted")
			}
			if name == "conflicting metadata" && !strings.Contains(err.Error(), "trial differs in column config.seed at CSV rows 2 and 3") {
				t.Fatal(err)
			}
		})
	}
}

func TestPublishedExamples(t *testing.T) {
	for _, example := range []struct{ name, id string }{
		{"history.json", "lab-cold"},
		{"history.csv", "lab-warm"},
	} {
		t.Run(example.name, func(t *testing.T) {
			path := filepath.Join("..", "..", "docs", "examples", "ai-eval", example.name)
			store := NewStore(t.TempDir())
			summary, err := store.Import([]string{path}, false)
			if err != nil || len(summary.Files) != 1 || summary.Files[0].Outcome != "applied" {
				t.Fatalf("import = %+v, %v", summary, err)
			}
			runs, err := store.Show("", false)
			if err != nil || len(runs) != 1 || runs[0].ID != example.id {
				t.Fatalf("accepted runs = %+v, %v", runs, err)
			}
		})
	}
}

func TestCanonicalDecimalRoundTrip(t *testing.T) {
	const canonical = `{"cases":[{"first_output_seconds":0,"id":"c","kind":"load","latency_seconds":1e-6,"output_tokens_per_second":1e5,"status":"pass","wall_seconds":1e20}],"config":{"seed":9223372036854775807},"id":"r"}`
	raw := evalJSON(`{"id":"r","checksum":"` + fileDigest([]byte(canonical)) + `","config":{"seed":9223372036854775807},"cases":[{"id":"c","kind":"load","status":"pass","first_output_seconds":-0,"wall_seconds":100000000000000000000,"latency_seconds":0.000001,"output_tokens_per_second":100000}]}`)
	store := NewStore(t.TempDir())
	path := fixtureFile(t, t.TempDir(), "numbers.json", raw)
	summary, err := store.Import([]string{path}, false)
	if err != nil || summary.Files[0].Runs[0].Outcome != "stored" {
		t.Fatalf("import = %+v, %v", summary, err)
	}
	exported, _, err := store.Export(nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Decode(exported, false)
	if err != nil || len(doc.Runs) != 1 {
		t.Fatalf("decode export = %+v, %v", doc, err)
	}
	digest, err := doc.Runs[0].publicDigest()
	if err != nil || digest != fileDigest([]byte(canonical)) {
		t.Fatalf("exported digest = %s, %v", digest, err)
	}
}

func TestEvaluationJSONRefusalMessages(t *testing.T) {
	for raw, want := range map[string]string{
		`[]`:               "evaluation JSON expected an object. Check the dot.ai.eval/v1 field types",
		`{"runs":{}}`:      "runs: evaluation JSON expected an array. Check the dot.ai.eval/v1 field types",
		`{"unexpected":1}`: "unknown evaluation JSON field. Use dot.ai.eval/v1 field names or a newer dot",
	} {
		if _, err := Decode([]byte(raw), false); err == nil || err.Error() != want {
			t.Errorf("Decode(%s): %v, want %s", raw, err, want)
		}
	}
}

package aimodels

import "testing"

func TestQwenFileKeyLineBreaks(t *testing.T) {
	// Use the actual Unicode line and paragraph separators in the fixtures.
	for _, sep := range []struct{ name, text string }{
		{"line", " "},
		{"paragraph", " "},
	} {
		s := sep.text
		for _, tc := range []struct{ name, input, want string }{
			{"after export", "export" + s + "TARGET=two", "two"},
			{"before equals", "TARGET" + s + "=two", "two"},
			{"after equals", "TARGET=" + s + "'two#inside'", "two#inside"},
			{"after colon", "TARGET:" + s + "two", "two"},
			{"before colon", "TARGET" + s + ": two", ""},
			{"mixed spacing", "export \t" + s + " TARGET " + s + "=" + s + "\"two#inside\"" + s + "OTHER=three", "two#inside"},
			{"after single quotes", "OTHER='one'" + s + "TARGET=two", "two"},
			{"after double quotes", "OTHER=\"one\" " + s + " TARGET=two", "two"},
			{"after backticks", "OTHER=`one`" + s + "TARGET=two", "two"},
			{"after comment", "# note" + s + "TARGET=two", "two"},
			{"after inline comment", "OTHER=one # note" + s + "TARGET=two", "two"},
			{"bare content", "TARGET=one" + s + "OTHER=two", "one" + s + "OTHER=two"},
			{"no assignment in bare value", "OTHER=one" + s + "TARGET=two", ""},
			{"quoted content", "TARGET='one" + s + "two'", "one" + s + "two"},
			{"no assignment in quoted value", "OTHER='one" + s + "TARGET=two" + s + "three'", ""},
		} {
			t.Run(sep.name+"/"+tc.name, func(t *testing.T) {
				if qwenFileKey(tc.input, "TARGET") != tc.want {
					t.Fatal("unexpected dotenv assignment boundary")
				}
			})
		}
	}
}

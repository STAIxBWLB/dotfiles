package aieval

import (
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	allowedReply = `{"model":"served-model","choices":[{"finish_reason":"stop","delta":{"content":"ok"},"message":{"content":"ok"}}]}`
	nestedOther  = `{"meta":{"model":"other"}}`
)

// A reply is one JSON value. What follows it is broken text, where a literal
// "model" counts at any depth.
func TestNameAfterTheFirstValueStopsTheTrial(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		cases  string
		body   string
	}{
		"error reply":        {503, textCaseJSON, `{"model":"served-model"} ` + nestedOther},
		"plain reply":        {200, textCaseJSON, allowedReply + " " + nestedOther},
		"no space between":   {200, textCaseJSON, allowedReply + nestedOther},
		"scalar first":       {503, textCaseJSON, "1 " + nestedOther},
		"string first":       {503, textCaseJSON, `"x"` + nestedOther},
		"one stream event":   {200, streamCaseJSON, "data: " + allowedReply + " " + nestedOther + "\n\ndata: [DONE]\n\n"},
		"event, two lines":   {200, streamCaseJSON, "data: " + allowedReply + " {\"meta\":\ndata: {\"model\":\"other\"}}\n\ndata: [DONE]\n\n"},
		"event of a failure": {503, streamCaseJSON, "data: " + allowedReply + nestedOther + "\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			m, url := replies(t, tc.body)
			m.respond = func(int, recordedRequest) (int, http.Header, string) { return tc.status, nil, tc.body }
			second := strings.NewReplacer(`"x1"`, `"z9"`, `"s1"`, `"z9"`).Replace(tc.cases)
			home := t.TempDir()
			_ = runPlan(t, home, planFor(t, trialFor(t, url, "run-second", tc.cases+","+second, "")), RunOptions{Out: io.Discard})
			if m.count() != 1 || storedCase(t, home, "run-second", "z9").Status != "missing" {
				t.Fatalf("%d requests were sent", m.count())
			}
		})
	}
}

func namesIn(data string) []string {
	return modelNames(nil, replyParts{events: []streamEvent{{data: []byte(data)}}})
}

func TestNamesAroundASyntaxError(t *testing.T) {
	for data, want := range map[string][]string{
		`{"model":"a","meta":{"model":"nested"}}`:        {"a"},
		" {\"model\":\"a\",\"m\":{\"model\":\"n\"}} \n":  {"a"},
		`[{"model":"nested"}]`:                           nil,
		`{"model":"a"}{"meta":{"model":"b"}}`:            {"a", "b"},
		`null {"meta":{"model":"b"}}`:                    {"b"},
		`["MODEL":"model":"b"]`:                          {"model", "b"},
		`{"model":"a"} "model":"model" : "model":"last"`: {"a", "model", "last"},
	} {
		if got := namesIn(data); !slices.Equal(got, want) {
			t.Errorf("%s: names %q, want %q", data, got, want)
		}
	}
}

// literalNames finds the fields written literally as "model" without the code
// under test: it tries every offset from the given one.
func literalNames(data string, from int) (names []string) {
	const field = `"model"`
	for ; from+len(field) <= len(data); from++ {
		if !strings.EqualFold(data[from:from+len(field)], field) {
			continue
		}
		rest, ok := strings.CutPrefix(strings.TrimLeft(data[from+len(field):], " \t\r\n"), ":")
		rest = strings.TrimLeft(rest, " \t\r\n")
		if !ok || !strings.HasPrefix(rest, `"`) {
			continue
		}
		for end := 1; end < len(rest); end++ {
			if rest[end] == '\\' {
				end++
			} else if rest[end] == '"' {
				var name string
				if json.Unmarshal([]byte(rest[:end+1]), &name) != nil {
					name = rest[:end+1]
				}
				names = append(names, name)
				break
			}
		}
	}
	return names
}

func TestEveryLiteralNameAfterASyntaxErrorCounts(t *testing.T) {
	fragments := []string{
		"{", "}", "[", "]", ":", ":", ",", " ", "\n", `"`, `\`, "1", "null", "1e400", "x",
		`"model"`, `"MODEL"`, `"meta"`, `"a"`, `"b"`, `"\u0063"`, `"\q"`,
		`"model":"d"`, `{"model":"e"}`, `{"meta":{"model":"f"}}`,
	}
	random := rand.New(rand.NewPCG(707, 3))
	broken, found := 0, 0
	for range 100_000 {
		var text strings.Builder
		for range 1 + random.IntN(9) {
			text.WriteString(fragments[random.IntN(len(fragments))])
		}
		data := text.String()
		var value any
		var syntax *json.SyntaxError
		if !errors.As(json.Unmarshal([]byte(data), &value), &syntax) {
			continue
		}
		broken++
		want := literalNames(data, max(0, int(syntax.Offset)-1))
		got := namesIn(data)
		for _, name := range want {
			found++
			if name != "" && !slices.Contains(got, name) {
				t.Fatalf("%q: name %q is missing from %q", data, name, got)
			}
		}
	}
	if broken < 50_000 || found < 5_000 {
		t.Fatalf("only %d broken texts with %d names were tried", broken, found)
	}
}

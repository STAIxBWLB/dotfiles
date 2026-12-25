package aieval

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// scripted answers every request with one body. After the body the read ends
// with end, or with the error of a context that cancel has just ended.
type scripted struct {
	status int
	body   string
	end    error
	cancel context.CancelFunc
	// late cancels when the whole body has been delivered, before the read
	// that reports the end.
	late  bool
	small bool // one byte per read
	sent  int
}

func (s *scripted) RoundTrip(req *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, req.Body)
	s.sent++
	body := &scriptedBody{Reader: strings.NewReader(s.body), script: s, ctx: req.Context()}
	return &http.Response{StatusCode: s.status, Header: http.Header{}, Body: body, Request: req}, nil
}

type scriptedBody struct {
	io.Reader
	script *scripted
	ctx    context.Context
}

func (b *scriptedBody) Close() error { return nil }

func (b *scriptedBody) Read(p []byte) (int, error) {
	if b.script.small {
		p = p[:1]
	}
	n, err := b.Reader.Read(p)
	if !errors.Is(err, io.EOF) {
		if b.script.late {
			b.script.cancel()
			<-b.ctx.Done()
		}
		return n, err
	}
	if b.script.cancel != nil && !b.script.late {
		b.script.cancel()
		<-b.ctx.Done()
		return n, b.ctx.Err()
	}
	return n, b.script.end
}

// runScript runs a trial of the given cases against the script and returns the
// stored first case.
func runScript(t *testing.T, script *scripted, cases string, first string) (Case, error) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = script
	defer func() { http.DefaultTransport = previous }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if script.cancel != nil {
		script.cancel = cancel
	}
	home := t.TempDir()
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-reply", cases, ""))
	err := RunPlan(ctx, home, plan, RunOptions{Version: "dev", Out: io.Discard})
	return storedCase(t, home, "run-reply", first), err
}

// The contract of issue 707, part 3: every kind of reply, every kind of name
// and every way a request can end.
func TestReplyOutcomes(t *testing.T) {
	const (
		plain  = `{NAME"choices":[{"finish_reason":"stop","message":{"content":"ok hi"}}]}`
		stream = `data: {NAME"choices":[{"delta":{"content":"ok hi"},"finish_reason":"stop"}]}` + "\n\n"
	)
	cut := errors.New("connection reset")
	kinds := map[string]struct {
		cases   string
		status  int
		body    string
		held    string // the part that arrives before an interrupt
		end     error
		failure string // with an accepted name
		noName  string
	}{
		"plain":      {textCaseJSON, 200, plain, plain, io.EOF, "", "served-unknown"},
		"streamed":   {streamCaseJSON, 200, stream + "data: [DONE]\n\n", stream, io.EOF, "", "served-unknown"},
		"HTTP error": {textCaseJSON, 503, `{NAME"error":"down"}`, `{NAME"err`, io.EOF, "http-503", "http-503"},
		"cut off":    {textCaseJSON, 200, plain[:30], plain[:30], cut, "connection", "connection"},
	}
	names := map[string]string{"accepted": `"model":"served-model",`, "not accepted": `"model":"other",`, "no name": ""}
	for kindName, kind := range kinds {
		id := kind.cases[7:9]
		for nameKind, name := range names {
			for _, mode := range []string{"normal", "interrupted", "interrupted on the last case"} {
				t.Run(kindName+"/"+nameKind+"/"+mode, func(t *testing.T) {
					script := &scripted{status: kind.status, body: strings.Replace(kind.body, "NAME", name, 1), end: kind.end}
					failure := map[string]string{"accepted": kind.failure, "no name": kind.noName, "not accepted": "served-not-accepted"}[nameKind]
					status := map[bool]string{true: "pass", false: "error"}[failure == ""]
					stops := strings.HasPrefix(failure, "served-")
					if mode != "normal" {
						script.body = strings.Replace(kind.held, "NAME", name, 1)
						script.cancel = func() {}
						stops = true
						if nameKind != "not accepted" {
							status, failure = "missing", ""
						}
					}
					cases := kind.cases
					if mode != "interrupted on the last case" {
						cases += "," + strings.Replace(kind.cases, id, "last", 1)
					}
					c, err := runScript(t, script, cases, id)
					if c.Status != status || c.FailureType != failure {
						t.Errorf("case = %+v", c)
					}
					if (err != nil) != stops {
						t.Errorf("run error = %v", err)
					}
					if want := map[bool]int{true: 1, false: 2}[stops]; script.sent != want {
						t.Errorf("sent %d requests, want %d", script.sent, want)
					}
				})
			}
		}
	}
}

// A reply that was complete when the interrupt came keeps its result. A stream
// is complete at its end marker, so its connection is not read any further.
func TestCompleteReplyKeepsItsResultAfterAnInterrupt(t *testing.T) {
	const event = `data: {"model":"served-model","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n"
	for name, tc := range map[string]struct {
		cases, body string
		end         error
	}{
		"plain":       {textCaseJSON, chatReplyJSON("served-model", "ok", "stop", -1, -1), io.EOF},
		"open stream": {streamCaseJSON, event + "data: [DONE]\n\n", context.Canceled},
	} {
		script := &scripted{status: 200, body: tc.body, end: tc.end, cancel: func() {}, late: true}
		c, err := runScript(t, script, tc.cases, tc.cases[7:9])
		if c.Status != "pass" || err != nil {
			t.Errorf("%s: case = %+v, run error = %v", name, c, err)
		}
	}
}

func TestReplyOutcomeEdges(t *testing.T) {
	const event = `data: {"model":"served-model","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n"
	unnamed := strings.Replace(event, `"model":"served-model",`, "", 1)
	big := strings.Repeat(" ", maxReplyBytes)
	for name, tc := range map[string]struct {
		cases   string
		status  int
		body    string
		end     error
		failure string
	}{
		"stream without end marker or name": {streamCaseJSON, 200, unnamed, io.EOF, "served-unknown"},
		"stream without end marker":         {streamCaseJSON, 200, event, io.EOF, "invalid-reply"},
		"stream open after the end marker":  {streamCaseJSON, 200, event + "data: [DONE]\n", errors.New("must not be read"), ""},
		"name after the end marker":         {streamCaseJSON, 200, event + "data: [DONE]\n\ndata: {\"model\":\"other\"}\n\n", io.EOF, "served-not-accepted"},
		"too large without a name":          {textCaseJSON, 200, big + "  ", io.EOF, "reply-too-large"},
		"too large with another name":       {textCaseJSON, 200, `{"model":"other"}` + big, io.EOF, "served-not-accepted"},
		"at the limit":                      {textCaseJSON, 200, big, io.EOF, "served-unknown"},
		"malformed without a name":          {textCaseJSON, 200, "oops", io.EOF, "served-unknown"},
		"null choice":                       {textCaseJSON, 200, `{"model":"served-model","choices":[null]}`, io.EOF, "invalid-reply"},
		"choice without message":            {textCaseJSON, 200, `{"model":"served-model","choices":[{"finish_reason":"stop"}]}`, io.EOF, "invalid-reply"},
		"null choice in stream":             {streamCaseJSON, 200, "data: {\"model\":\"served-model\",\"choices\":[null]}\n\n" + event + "data: [DONE]\n\n", io.EOF, "invalid-reply"},
		"empty":                             {textCaseJSON, 200, "", io.EOF, "served-unknown"},
		"malformed with a name":             {textCaseJSON, 200, `{"model":"served-model",`, io.EOF, "invalid-reply"},
		"negative count without a name":     {textCaseJSON, 200, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":-1}}`, io.EOF, "served-unknown"},
		"request timeout inside a reply":    {textCaseJSON, 200, `{"model":"served-model",`, context.DeadlineExceeded, "timeout"},
		"error body cut off":                {textCaseJSON, 503, `{"err`, io.ErrUnexpectedEOF, "http-503"},
		"event stream to a plain request":   {textCaseJSON, 200, strings.Replace(event, "served-model", "other", 1), io.EOF, "served-not-accepted"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := runScript(t, &scripted{status: tc.status, body: tc.body, end: tc.end}, tc.cases, tc.cases[7:9])
			if c.FailureType != tc.failure || (c.Status == "pass") != (tc.failure == "") {
				t.Errorf("case = %+v", c)
			}
		})
	}
}

// A token total that is too large must not hide why the trial stopped.
func TestToolIdentityWinsOverTokenOverflow(t *testing.T) {
	const usage = `{"prompt_tokens":9223372036854775807}`
	home := t.TempDir()
	_, url := replies(t, withUsage(toolCallReplyJSON("served-model", "lookup", `{"q":"x"}`), usage),
		withUsage(chatReplyJSON("other", "42", "stop", -1, -1), usage))
	if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-sum", toolCaseJSON, "")), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if c := storedCase(t, home, "run-sum", "t1"); c.FailureType != "served-not-accepted" || c.InputTokens != nil {
		t.Fatalf("t1 = %+v", c)
	}
}

func TestModelNames(t *testing.T) {
	check := func(stream bool, table map[string]string) {
		for body, want := range table {
			if got := strings.Join(modelNames(nil, divide([]byte(body), stream)), " "); got != want {
				t.Errorf("stream %v, %q: names %q, want %q", stream, body, got, want)
			}
		}
	}
	whole := map[string]string{ // one JSON value, whatever was requested
		`{"model":"a","x":1e400,"MODEL":"b"}`:                          "a b",
		`{"model":"a","meta":{"model":"nested"},"list":["model","x"]}`: "a",
		`{"model":"a","x":1e400,"meta":{"model":"nested"}}`:            "a",
		`{"model":"a","text":"\"model\":\"quoted\""}`:                  "a",
		`{"m\u006fdel":"b"}`:                                           "b",
		"\ufeff{\"model\":\"b\"}":                                      "b",
		"\n{\"model\":\n\"b\"}\n":                                      "b",
		`[{"model":"nested"}]`:                                         "",
		"":                                                             "",
	}
	check(false, whole)
	check(true, whole)
	check(false, map[string]string{
		`{"model":"a"} {"model":"b"}`:                        "a b",
		`{"a":oops,"model":"b"}`:                             "b",
		`{"a":[{,"model":"b"}`:                               "b",
		`{"model":"a" "model":"b"}`:                          "a b",
		"{\"model\":\"b\nb\"}":                               "\"b\nb\"",
		`{"model":"a","meta":{"model":"nested"},"cut":"off`:  "a",
		`{"m\u006fdel":"a","cut":"off`:                       "a",
		`{"model":"cut o`:                                    "",
		"data: {\"model\":\"a\"}\n\ndata: {\"model\":\"b\"}": "a b",
	})
	// The second name is split over two data lines.
	const events = "data: {\"model\":\"a\"}\n\ndata: {\"model\":\ndata: \"b\",\"choices\":[]}\n\n"
	streams := map[string]string{
		events:                            "a b",
		strings.TrimSpace(events)[:60]:    "a b",
		"data: {\"m\\u006fdel\":\"b\"}\n": "b",
		"data: {\"model\":\"a\"}\rdata: {\"model\":\"b\"}\r":       "a b",
		"data: {oops\n\n: note\nevent: x\ndata: {\"model\":\"b\"}": "b",
		": note\r\rdata: {\"model\":\"b\"}\r\rdata: [DONE]\r\r":    "b",
		": note\r\n\r\ndata: {\"model\":\r\ndata: \"b\"}\r\n":      "b",
		"oops\n{\"model\":\"b\"}\n":                                "b",
		`{"model":"a","cut":"off`:                                  "a",
		`{"error":{"model":"b"},"cut":"off`:                        "b",
	}
	for _, line := range []string{"{}", "[", "[]", "{", `{"x":`, `"x"`, "1", "null", "oops", "\ufeff", " ", ": note", "data: {}", "data: [DONE]"} {
		streams[line+"\n"+events] = "a b"
		streams[line+"\n\n"+events] = "a b"
	}
	check(true, streams)
	if got := modelNames([]string{"h", "", "h"}, divide([]byte(`{"model":"b"}`), false)); !slices.Equal(got, []string{"h", "b"}) {
		t.Errorf("with headers: %q", got)
	}
}

// The parser and the name collector see the same events.
func TestTextBeforeEventsHidesNoModel(t *testing.T) {
	const reply = "data: {\"model\":\"served-model\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"model\":\ndata: \"NAME\",\"choices\":[{\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	two := streamCaseJSON + "," + strings.Replace(streamCaseJSON, "s1", "last", 1)
	for _, line := range []string{"", "{}\n", "[\n", "[]\n\n", "\ufeff"} {
		for name, sent := range map[string]int{"served-model": 2, "other": 1} {
			script := &scripted{status: 200, body: line + strings.Replace(reply, "NAME", name, 1), end: io.EOF}
			c, _ := runScript(t, script, two, "s1")
			if (c.Status == "pass") != (sent == 2) || (c.FailureType == "served-not-accepted") != (sent == 1) || script.sent != sent {
				t.Errorf("%q, %s: sent %d, case = %+v", line, name, script.sent, c)
			}
		}
	}
}

func TestNothingIsAnsweredAfterTheFinishReason(t *testing.T) {
	for after, ok := range map[string]bool{
		`{"choices":[],"usage":{"prompt_tokens":1}}`:                      true,
		`{"choices":[{"delta":{}}]}`:                                      true,
		`{"choices":[{"delta":{"content":"","tool_calls":[{}]}}]}`:        true,
		`{"choices":[{"delta":{"content":"hi"}}]}`:                        false,
		`{"choices":[{"delta":{"reasoning_content":"hm"}}]}`:              false,
		`{"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`:            false,
		`{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`: false,
	} {
		body := streamReply(`{"model":"served-model","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`, after)
		c, _ := runScript(t, &scripted{status: 200, body: body, end: io.EOF}, streamCaseJSON, "s1")
		if (c.Status == "pass") != ok || !ok && c.FailureType != "invalid-reply" {
			t.Errorf("%s: case = %+v", after, c)
		}
	}
}

// Each line break of an event stream ends a line, in any split of the reads.
func TestStreamLineBreaks(t *testing.T) {
	for _, br := range []string{"\n", "\r\n", "\r"} {
		for name, want := range map[string]string{"served-model": "", "other": "served-not-accepted"} {
			body := ": note" + br + br + `data: {"model":"` + name + `","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + br + br + "data: [DONE]" + br
			// The read after the marker would fail.
			c, _ := runScript(t, &scripted{status: 200, body: body, end: errors.New("must not be read"), small: true}, streamCaseJSON, "s1")
			if c.FailureType != want || (c.Status == "pass") != (want == "") {
				t.Errorf("%q, %s: case = %+v", br, name, c)
			}
		}
	}
}

func TestFirstOutputIsTheArrivalOfItsEvent(t *testing.T) {
	raw := rawReply{arrived: []arrival{{10, 1}, {20, 2}, {30, 3}}}
	for size, want := range map[int]decimal{5: 1, 10: 1, 11: 2, 30: 3} {
		if got := raw.arrivalOf(size); got == nil || *got != want {
			t.Errorf("%d bytes: %v, want %v", size, got, want)
		}
	}
	for placeholder, want := range map[string]decimal{`null`: 2, `{}`: 2, `{"index":0}`: 1} {
		first := `data: {"choices":[{"delta":{"tool_calls":[` + placeholder + `]}}]}` + "\n\n"
		all := first + `data: {"choices":[{"finish_reason":"stop","delta":{"content":"hi"}}]}` + "\n\n"
		raw := rawReply{status: 200, data: []byte(all), arrived: []arrival{{len(first), 1}, {len(all), 2}}}
		if out := (&executor{}).decide(raw, true); out.firstOutput == nil || *out.firstOutput != want {
			t.Errorf("%s: first output %v, want %v", placeholder, out.firstOutput, want)
		}
	}
	var read rawReply
	read.readRaw(context.Background(), strings.NewReader("data: [DONE]\n"), time.Now(), true)
	if len(read.arrived) != 1 || read.err != nil {
		t.Errorf("read = %+v", read)
	}
}

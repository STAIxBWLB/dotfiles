package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// One test per item of "What dot defends against" in issue 707, part 3.

func TestKeyMustBeVisibleASCII(t *testing.T) {
	const word = "s3cret-value"
	for name, key := range map[string]string{
		"space at the end": word + " ", "tab at the end": word + "\t", "space at the start": " " + word,
		"line break": word + "\n", "inner line break": "s3cret\r\nvalue", "not ASCII": word + "é", "control": word + "\x7f",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("EVAL_KEY_ASCII", key)
			home := t.TempDir()
			m, url := replies(t, chatReplyJSON("served-model", "ok", "stop", -1, -1))
			err := runPlan(t, home, planFor(t, trialFor(t, url, "run-ascii", textCaseJSON, `,"key_env":"EVAL_KEY_ASCII"`)), RunOptions{})
			if err == nil || !strings.Contains(err.Error(), "EVAL_KEY_ASCII") || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error = %v", err)
			}
			if entries, readErr := os.ReadDir(home); readErr != nil || len(entries) != 0 || m.count() != 0 {
				t.Errorf("sent %d requests, home holds %v, %v", m.count(), entries, readErr)
			}
		})
	}
}

func TestEchoedKeyIsNeitherKeptNorSentOn(t *testing.T) {
	const key = `!k"<&\~` // Its JSON form differs from its text.
	t.Setenv("EVAL_KEY_ECHOED", key)
	home := t.TempDir()
	echo := chatReplyJSON("served-model", "ok 42 "+key, "stop "+key, -1, -1)
	id := toolCallReplyJSON("served-model", "lookup", `{"q":"x"}`)
	encoded, _ := json.Marshal("call " + key)
	m, url := replies(t, echo,
		id, echo, // a clean call ID; the second reply echoes the key
		strings.Replace(id, `"call-1"`, string(encoded), 1))
	cases := textCaseJSON + "," + toolCaseJSON + "," + strings.Replace(toolCaseJSON, `"t1"`, `"t2"`, 1)
	if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-echo", cases, `,"key_env":"EVAL_KEY_ECHOED"`)), RunOptions{KeepPrivate: true}); err != nil {
		t.Fatal(err)
	}
	if c := storedCase(t, home, "run-echo", "t2"); c.FailureType != "invalid-reply" || m.count() != 4 {
		t.Errorf("sent %d requests, t2 = %+v", m.count(), c)
	}
	if c := storedCase(t, home, "run-echo", "t1"); c.Status != "pass" || c.FinishReason != "stop [key redacted]" {
		t.Errorf("t1 = %+v", c)
	}
	exported, _, err := NewStore(home).Export([]string{"run-echo"}, false, true)
	if err != nil || !bytes.Contains(exported, []byte("ok 42 [key redacted]")) {
		t.Fatalf("export = %s, %v", exported, err)
	}
	kept := map[string][]byte{"export": exported}
	for i, req := range m.requests {
		kept[fmt.Sprint("request ", i+1)] = req.Body
	}
	_ = filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			kept[path], _ = os.ReadFile(path)
		}
		return nil
	})
	for place, data := range kept {
		for _, form := range []string{key, string(encoded[6 : len(encoded)-1]), `!k\"\u003c\u0026\\~`} {
			if bytes.Contains(data, []byte(form)) {
				t.Errorf("%s holds the key", place)
			}
		}
	}
}

func TestRedirectIsJudgedByStatusAndNames(t *testing.T) {
	two := textCaseJSON + "," + strings.Replace(textCaseJSON, "x1", "last", 1)
	for location, headers := range map[string]http.Header{
		"no Location": {}, "malformed Location": {"Location": {"http://[::1"}}, "Location": {"Location": {"/elsewhere"}},
	} {
		for name, want := range map[string]struct {
			failure string
			sent    int
		}{"a": {"http-302", 2}, "other": {"served-not-accepted", 1}, "": {"http-302", 2}} {
			t.Run(location+"/"+name, func(t *testing.T) {
				sent := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					sent++
					for key, values := range headers {
						w.Header()[key] = values
					}
					if name != "" {
						w.Header().Set("X-Omniroute-Model", name)
					}
					w.WriteHeader(http.StatusFound)
				}))
				defer srv.Close()
				home := t.TempDir()
				err := runPlan(t, home, gatewayPlan(t, srv.URL, "run-302", two, "a"), RunOptions{})
				if c := storedCase(t, home, "run-302", "x1"); c.FailureType != want.failure || sent != want.sent || (err != nil) != (want.sent == 1) {
					t.Errorf("sent %d, x1 = %+v, %v", sent, c, err)
				}
			})
		}
	}
}

func TestReplyWithTwoMeaningsIsInvalid(t *testing.T) {
	const (
		plain  = `{"model":"served-model","choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":1}}`
		stream = `{"model":"served-model","choices":[{"finish_reason":"stop","delta":{"content":"hi"}}],"usage":{"prompt_tokens":1}}`
	)
	for name, change := range map[string][2]string{
		"top":              {`{"model"`, `{"choices":[],"model"`},
		"model":            {`{"model"`, `{"model":"served-model","model"`},
		"message":          {`{"content":`, `{"content":"no","content":`},
		"letter case":      {`{"content":`, `{"Content":"no","content":`},
		"usage":            {`{"prompt_tokens":`, `{"prompt_tokens":-1,"prompt_tokens":`},
		"unread, nested":   {`{"model"`, `{"x":[{"y":1,"y":2}],"model"`},
		"two choices":      {`"choices":[`, `"choices":[{"index":1},`},
		"two, one index":   {`"choices":[`, `"choices":[{"index":0},`},
		"not repeated":     {`{"model"`, `{"x":[{"y":1},{"y":2}],"model"`},
		"another bad name": {`{"model"`, `{"model":"other","model"`},
	} {
		for form, tc := range map[string][3]string{"plain": {textCaseJSON, plain, "x1"}, "stream": {streamCaseJSON, stream, "s1"}} {
			t.Run(form+"/"+name, func(t *testing.T) {
				body := strings.Replace(tc[1], change[0], change[1], 1)
				if body == tc[1] {
					if body = strings.Replace(body, `{"content":`, change[1], 1); body == tc[1] {
						t.Fatal("the reply was not changed")
					}
				}
				if form == "stream" {
					body = streamReply(body)
				}
				home := t.TempDir()
				_, url := replies(t, body)
				err := runPlan(t, home, planFor(t, trialFor(t, url, "run-two", tc[0], "")), RunOptions{})
				want := "invalid-reply"
				switch name {
				case "not repeated":
					want = ""
				case "another bad name":
					want = "served-not-accepted"
				}
				c := storedCase(t, home, "run-two", tc[2])
				if err != nil || c.FailureType != want || (c.Status == "pass") != (want == "") || want != "" && c.InputTokens != nil {
					t.Errorf("case = %+v, %v", c, err)
				}
			})
		}
	}
}

// The second accepted name comes from a tool case that is then interrupted.
func TestInterruptedCaseKeepsTheDisagreement(t *testing.T) {
	for second, want := range map[string]string{"b": "", "served-model": "served-model"} {
		home, dead := t.TempDir(), t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		journal := NewStore(home).journalPath("run-mixed")
		sent := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			switch sent++; sent {
			case 1:
				_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
			case 2:
				_, _ = io.WriteString(w, toolCallReplyJSON(second, "lookup", `{"q":"x"}`))
			default:
				// What a process that died here would leave.
				copied := NewStore(dead)
				data, err := os.ReadFile(journal)
				if err == nil {
					err = copied.makePrivateDir(filepath.Dir(copied.journalPath("run-mixed")))
				}
				if err == nil {
					err = os.WriteFile(copied.journalPath("run-mixed"), data, 0600)
				}
				if err != nil {
					t.Error(err)
				}
				cancel()
				<-r.Context().Done()
			}
		}))
		trial := trialFor(t, srv.URL, "run-mixed", textCaseJSON+","+toolCaseJSON, "")
		trial.AcceptServed = append(trial.AcceptServed, "b")
		plan := planFor(t, trial)
		if err := RunPlan(ctx, home, plan, RunOptions{Version: "dev", Out: io.Discard}); err == nil {
			t.Error("an interrupted run must fail")
		}
		if err := NewStore(dead).CloseRun(plan); err != nil {
			t.Error(err)
		}
		srv.Close()
		for how, where := range map[string]string{"run": home, "--close": dead} {
			runs, err := NewStore(where).Show("run-mixed", false)
			if err != nil || runs[0].Config.ServedModel != want || storedCase(t, where, "run-mixed", "x1").Status != "pass" ||
				storedCase(t, where, "run-mixed", "t1").Status != "missing" {
				t.Errorf("%s after %s: %+v, %v", second, how, runs, err)
			}
		}
	}
}

func TestLocalFailureNamesCauseAndClose(t *testing.T) {
	t.Run("temporary directory", func(t *testing.T) {
		home := t.TempDir()
		_, url := replies(t, chatReplyJSON("served-model", "ok", "stop", -1, -1))
		plan := planFor(t, trialFor(t, url, "run-tmp", textCaseJSON, ""))
		blocked := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(blocked, nil, 0600); err != nil {
			t.Fatal(err)
		}
		usable := os.Getenv("TMPDIR")
		t.Setenv("TMPDIR", blocked)
		err := runPlan(t, home, plan, RunOptions{})
		if err == nil || !strings.Contains(err.Error(), "temporary file: ") || !strings.Contains(err.Error(), "not a directory") ||
			!strings.Contains(err.Error(), "dot ai eval run PLAN-FILE --close") {
			t.Fatalf("error = %v", err)
		}
		t.Setenv("TMPDIR", usable)
		if err := NewStore(home).CloseRun(plan); err != nil {
			t.Fatal(err)
		}
		if c := storedCase(t, home, "run-tmp", "x1"); c.Status != "pass" {
			t.Fatalf("x1 = %+v", c)
		}
	})
	t.Run("journal", func(t *testing.T) {
		home := t.TempDir()
		journal := NewStore(home).journalPath("run-disk")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// A directory in the place of the journal makes the next write fail.
			_ = os.Remove(journal)
			_ = os.MkdirAll(filepath.Join(journal, "x"), 0700)
			_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
		}))
		defer srv.Close()
		err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-disk", textCaseJSON, "")), RunOptions{})
		if err == nil || !strings.Contains(err.Error(), "cannot write the evaluation journal: ") || !strings.Contains(err.Error(), "PLAN-FILE --close") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestManyModelNamesTakeLinearTime(t *testing.T) {
	const count = 300_000
	var body strings.Builder
	for i := range count {
		fmt.Fprintf(&body, `{"model":"%06x"}`, i)
	}
	trial := Trial{}
	for i := range count {
		trial.AcceptServed = append(trial.AcceptServed, fmt.Sprintf("%06x", i))
	}
	ex := &executor{plan: Plan{Trial: trial}}
	start := time.Now()
	if out := ex.decide(rawReply{status: 200, data: []byte(body.String())}, false); out.stop || out.failureType != "invalid-reply" {
		t.Fatalf("outcome = %+v", out)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("took %s", took)
	}
}

// The body of a 101 is the connection itself, and closing the request does not
// end a read of it.
func TestSwitchingProtocolsDoesNotOutlastTheTimeouts(t *testing.T) {
	two := textCaseJSON + "," + strings.Replace(textCaseJSON, "x1", "last", 1)
	for name, want := range map[string]struct {
		failure string
		sent    int32
	}{"a": {"http-101", 2}, "other": {"served-not-accepted", 1}} {
		var sent atomic.Int32
		done := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			sent.Add(1)
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\nX-Omniroute-Model: " + name + "\r\n\r\n")
			_ = rw.Flush()
			<-done
		}))
		home := t.TempDir()
		start := time.Now()
		_ = runPlan(t, home, gatewayPlan(t, srv.URL, "run-101", two, "a"), RunOptions{})
		took := time.Since(start)
		close(done)
		srv.Close()
		if c := storedCase(t, home, "run-101", "x1"); c.FailureType != want.failure || sent.Load() != want.sent || took > 4*time.Second {
			t.Errorf("%s: sent %d in %s, x1 = %+v", name, sent.Load(), took, c)
		}
	}
}

// The key in a call ID counts before the function and its arguments.
func TestKeyInCallIDIsInvalidBeforeTheCheck(t *testing.T) {
	t.Setenv("EVAL_KEY_ID", "s3cret")
	call := strings.Replace(toolCallReplyJSON("served-model", "other_tool", `{"q":"wrong"}`), "call-1", "call-s3cret", 1)
	home := t.TempDir()
	m, url := replies(t, call)
	if err := runPlan(t, home, planFor(t, trialFor(t, url, "run-id", toolCaseJSON, `,"key_env":"EVAL_KEY_ID"`)), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if c := storedCase(t, home, "run-id", "t1"); c.Status != "error" || c.FailureType != "invalid-reply" || m.count() != 1 {
		t.Fatalf("sent %d, t1 = %+v", m.count(), c)
	}
}

func TestJournalHoldsNoPrompt(t *testing.T) {
	home := t.TempDir()
	journal := NewStore(home).journalPath("run-prompt")
	var kept []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		kept, _ = os.ReadFile(journal)
		_, _ = io.WriteString(w, chatReplyJSON("served-model", "ok", "stop", -1, -1))
	}))
	defer srv.Close()
	cases := strings.Replace(textCaseJSON, `"prompt":"p"`, `"prompt":"a private prompt"`, 1)
	if err := runPlan(t, home, planFor(t, trialFor(t, srv.URL, "run-prompt", cases, "")), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(kept, []byte(`"total": 1`)) || bytes.Contains(kept, []byte("private prompt")) {
		t.Fatalf("journal = %s", kept)
	}
}

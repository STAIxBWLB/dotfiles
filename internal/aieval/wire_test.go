package aieval

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// An HTTP/2 peer may refuse a stream before it answers. The transport then
// sends the request again by itself, unless it cannot get the body back.
func TestRefusedHTTP2StreamIsNotSentAgain(t *testing.T) {
	const headers, reset, settings, refusedStream = 1, 3, 4, 7
	var requests atomic.Int32
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{NextProtos: []string{"h2"}}
	srv.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
		"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
			frame := func(kind, flags byte, stream uint32, payload ...byte) {
				head := []byte{0, 0, byte(len(payload)), kind, flags}
				_, _ = conn.Write(append(binary.BigEndian.AppendUint32(head, stream), payload...))
			}
			if _, err := io.CopyN(io.Discard, conn, int64(len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))); err != nil {
				return
			}
			frame(settings, 0, 0)
			for head := make([]byte, 9); ; {
				if _, err := io.ReadFull(conn, head); err != nil {
					return
				}
				size := int64(head[0])<<16 | int64(head[1])<<8 | int64(head[2])
				if _, err := io.CopyN(io.Discard, conn, size); err != nil {
					return
				}
				switch {
				case head[3] == settings && head[4] == 0:
					frame(settings, 1, 0)
				case head[3] == headers:
					requests.Add(1)
					frame(reset, 0, binary.BigEndian.Uint32(head[5:]), 0, 0, 0, refusedStream)
				}
			}
		},
	}
	srv.StartTLS()
	defer srv.Close()
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	defer transport.CloseIdleConnections()
	plan := planFor(t, trialFor(t, srv.URL, "run-h2", textCaseJSON, ""))
	ex := &executor{transport: transport, timeout: 5 * time.Second, url: plan.URL, plan: plan}
	out := ex.request(t.Context(), chatRequest{Model: "m"}, false)
	if requests.Load() != 1 || out.failureType != "connection" {
		t.Fatalf("%d requests were sent, outcome %+v", requests.Load(), out)
	}
}

func checkRunLockModes(t *testing.T, store Store, id string) {
	t.Helper()
	dir := store.runLockDir(id)
	for path, want := range map[string]os.FileMode{dir: 0700, filepath.Join(dir, "lock.pid"): 0600} {
		var got os.FileMode
		for deadline := time.Now().Add(5 * time.Second); got != want && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if info, err := os.Stat(path); err == nil {
				got = info.Mode().Perm()
			}
		}
		if got != want {
			t.Errorf("%s has mode %o, want %o", filepath.Base(path), got, want)
		}
	}
}

func TestCloseHoldsAPrivateLock(t *testing.T) {
	store := NewStore(t.TempDir())
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-lock", textCaseJSON, ""))
	if err := store.makePrivateDir(filepath.Join(store.dir, journalDir)); err != nil {
		t.Fatal(err)
	}
	if err := store.writeJournal(journalState{PlanID: "run-lock", Checksum: plan.Checksum, StartedAt: time.Now().UTC(), Total: 1}); err != nil {
		t.Fatal(err)
	}
	// Closing waits for the store, so its own lock can be looked at.
	release, err := store.lock()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- store.CloseRun(plan) }()
	checkRunLockModes(t, store, "run-lock")
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The size limit counts the bytes that were sent, so dot asks for no compression
// and unpacks nothing. A name that compression hides was not read.
func TestCompressedReplyIsJudgedAsSent(t *testing.T) {
	pack := func(text string) string {
		var packed bytes.Buffer
		w := gzip.NewWriter(&packed)
		_, _ = io.WriteString(w, text)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return packed.String()
	}
	empty := pack("")
	padding := strings.Repeat(empty, maxReplyBytes/len(empty)+1)
	for name, kind := range map[string]struct{ cases, id, body string }{
		"plain":  {textCaseJSON, "x1", chatReplyJSON("served-model", "ok", "stop", -1, -1)},
		"stream": {streamCaseJSON, "s1", streamReply(`{"model":"served-model","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`)},
	} {
		// gzip copies a short text as it is. The spaces make it compress, so the
		// name is not in the bytes that are sent.
		packed := pack(kind.body + strings.Repeat(" ", 500))
		if strings.Contains(packed, "model") {
			t.Fatal("the name is readable in the compressed reply")
		}
		second := strings.Replace(kind.cases, `"`+kind.id+`"`, `"z9"`, 1)
		for reply, tc := range map[string]struct {
			status   int
			body     string
			encoding string
			header   string // the gateway's model header
			want     string // failure type, empty for a pass
			requests int
		}{
			"as asked":       {200, kind.body, "", "", "", 2},
			"compressed 200": {200, packed, "gzip", "", "served-unknown", 1},
			"compressed 503": {503, packed, "gzip", "", "http-503", 2},
			"other header":   {503, packed, "gzip", "other", "served-not-accepted", 1},
			"large":          {200, padding + packed, "gzip", "", "reply-too-large", 2},
		} {
			t.Run(name+", "+reply, func(t *testing.T) {
				var requests, asked atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if got := r.Header.Values("Accept-Encoding"); len(got) == 1 && got[0] == "identity" {
						asked.Add(1)
					}
					if tc.encoding != "" {
						w.Header().Set("Content-Encoding", tc.encoding)
					}
					if tc.header != "" {
						w.Header().Set("X-Omniroute-Model", tc.header)
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer srv.Close()
				home := t.TempDir()
				cases := kind.cases + "," + second
				plan := planFor(t, trialFor(t, srv.URL, "run-gzip", cases, ""))
				if tc.header != "" {
					plan = gatewayPlan(t, srv.URL, "run-gzip", cases, "served-model")
				}
				_ = runPlan(t, home, plan, RunOptions{Out: io.Discard})
				if c := storedCase(t, home, "run-gzip", kind.id); c.FailureType != tc.want || (tc.want == "") != (c.Status == "pass") {
					t.Errorf("case = %+v", c)
				}
				if int(requests.Load()) != tc.requests || asked.Load() != requests.Load() {
					t.Errorf("%d requests, %d of them asked for no compression", requests.Load(), asked.Load())
				}
			})
		}
	}
}

func TestPlanIsNotWrittenIntoTheStore(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-out", textCaseJSON, ""))
	if err := store.WritePlan(filepath.Join(home, "first.json"), plan); err != nil {
		t.Fatalf("without a store there is nothing to refuse: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Fatalf("the check made a store: %v", err)
	}
	if _, err := store.Import([]string{runFile(t, "run-stored")}, false); err != nil {
		t.Fatal(err)
	}
	accepted, journals := store.setPath(false), filepath.Join(store.dir, journalDir)
	if err := store.makePrivateDir(journals); err != nil {
		t.Fatal(err)
	}
	content := func() string {
		var all strings.Builder
		if err := filepath.WalkDir(store.dir, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				fmt.Fprintln(&all, path, err)
				return err
			}
			data, err := os.ReadFile(path)
			fmt.Fprintf(&all, "%s %q\n", path, data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return all.String()
	}
	before := content()
	link := filepath.Join(home, "link")
	if err := os.Symlink(accepted, link); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		filepath.Join(accepted, "a.json"), filepath.Join(journals, "a.json"), filepath.Join(store.dir, "a.json"),
		link + "/a.json", link + "/../a.json", "a.json", "../journal/a.json",
	}
	// Where letter case does not count, another spelling is the same directory.
	if other := strings.ToUpper(accepted); dirExists(other) {
		paths = append(paths, filepath.Join(other, "a.json"))
	}
	// Chdir sets PWD too, as a shell does that enters the store by a link.
	for _, dir := range []string{accepted, link} {
		t.Chdir(dir)
		for _, path := range paths {
			if err := store.WritePlan(path, plan); err == nil || !strings.Contains(err.Error(), "inside the AI state directory") {
				t.Errorf("%s from %s: %v", path, dir, err)
			}
		}
	}
	if after := content(); after != before {
		t.Errorf("the store changed:\n%s\nbefore:\n%s", after, before)
	}
	if loaded, err := store.load(); err != nil || len(loaded.accepted) != 1 {
		t.Errorf("the store is not readable: %v", err)
	}
	if err := store.WritePlan(filepath.Join(home, "a.json"), plan); err != nil {
		t.Errorf("outside the store: %v", err)
	}
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func TestPlanWithAFieldOutsideTheChecksumIsRefused(t *testing.T) {
	structured := `{"id":"j1","kind":"service","check":"structured","category":"structured","prompt":"p","expect_json":{"a":1}}`
	data, err := json.Marshal(planFor(t, trialFor(t, "http://127.0.0.1:9", "run-field", textCaseJSON+","+structured, "")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePlan(data); err != nil {
		t.Fatal(err)
	}
	unknown := strings.Replace(string(data), "{", `{"-":"x",`, 1)
	if _, err := DecodePlan([]byte(unknown)); err == nil || !strings.Contains(err.Error(), "unknown plan JSON field") {
		t.Errorf("a field that is never read: %v", err)
	}
	for _, tc := range []struct {
		check, field string
		ok           bool
	}{
		{"text", `"question":""`, false},
		{"text", `"question":null`, true},
		{"structured", `"expect_contains":[]`, false},
		{"structured", `"expect_contains":null`, true},
	} {
		check := `"check":"` + tc.check + `"`
		edited := strings.Replace(string(data), check, check+","+tc.field, 1)
		if edited == string(data) {
			t.Fatal("the plan has no such case")
		}
		if _, err := DecodePlan([]byte(edited)); (err == nil) != tc.ok || err != nil && !strings.Contains(err.Error(), "does not apply to check "+tc.check) {
			t.Errorf("%s: %v", tc.field, err)
		}
	}
}

// A file where the store or a directory above it belongs would block the store.
func TestPlanDoesNotTakeThePlaceOfTheStore(t *testing.T) {
	home := t.TempDir()
	store := NewStore(home)
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-out", textCaseJSON, ""))
	refused := func(path string) {
		t.Helper()
		if err := store.WritePlan(path, plan); err == nil || !strings.Contains(err.Error(), "takes the place") {
			t.Errorf("%s: %v", path, err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s was made: %v", path, err)
		}
	}
	refused(filepath.Join(home, ".local"))
	data := filepath.Dir(store.dir)
	if err := os.MkdirAll(filepath.Dir(data), 0700); err != nil {
		t.Fatal(err)
	}
	refused(data)
	// Its parent is missing, so there is no place for the file.
	if err := store.WritePlan(store.dir, plan); err == nil {
		t.Error("a plan was written without a parent directory")
	}
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	refused(store.dir)
	refused(filepath.Join(link, "eval"))
	refused(filepath.Join(data, "EVAL"))
	t.Chdir(link)
	refused("eval")
	for _, path := range []string{filepath.Join(home, "eval-plan.json"), filepath.Join(home, "eval")} {
		if err := store.WritePlan(path, plan); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
	if _, err := store.Import([]string{runFile(t, "run-first")}, false); err != nil {
		t.Fatalf("the store cannot be used: %v", err)
	}
}

// A plan has to appear at its path in one step. Otherwise a failed write has to
// clean up at a path that may hold another file by then.
func TestPlanAppearsWhole(t *testing.T) {
	store, dir := NewStore(t.TempDir()), t.TempDir()
	plan := planFor(t, trialFor(t, "http://127.0.0.1:9", "run-out", textCaseJSON, ""))
	for i := range 200 {
		path := filepath.Join(dir, fmt.Sprintf("plan-%d.json", i))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		var data []byte
		var readErr error
		read := make(chan struct{})
		go func() {
			defer close(read)
			for {
				if data, readErr = os.ReadFile(path); !os.IsNotExist(readErr) || ctx.Err() != nil {
					return
				}
			}
		}()
		err := store.WritePlan(path, plan)
		if err != nil {
			cancel()
		}
		<-read
		cancel()
		if err != nil || readErr != nil {
			t.Fatalf("plan %d: write %v, read %v", i, err, readErr)
		}
		if whole, err := os.ReadFile(path); err != nil || !bytes.Equal(data, whole) {
			t.Fatalf("plan %d was visible with %d of %d bytes: %v", i, len(data), len(whole), err)
		}
	}
	if left, err := filepath.Glob(filepath.Join(dir, ".*")); err != nil || len(left) != 0 {
		t.Errorf("files left behind: %v, %v", left, err)
	}
	path := filepath.Join(dir, "mine.json")
	if err := os.WriteFile(path, []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.WritePlan(path, plan); err == nil || !strings.Contains(err.Error(), "--output") {
		t.Errorf("an existing file: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "mine" {
		t.Errorf("the existing file changed: %q, %v", data, err)
	}
}

func TestStreamedToolCallIDWithTheKeyIsInvalid(t *testing.T) {
	t.Setenv("EVAL_KEY_RUN", "s3cret-value")
	for id, want := range map[string]string{`"id":"call-1"`: "", `"id":"x-s3cret-value"`: "invalid-reply", `"ID":"s3cret-value"`: "invalid-reply"} {
		_, url := replies(t, streamReply(`{"model":"served-model","choices":[{"delta":{"content":"hi","tool_calls":[{"index":0,`+id+`}]},"finish_reason":"stop"}]}`))
		home := t.TempDir()
		plan := planFor(t, trialFor(t, url, "run-id", streamCaseJSON, `, "key_env": "EVAL_KEY_RUN"`))
		if err := runPlan(t, home, plan, RunOptions{Out: io.Discard}); err != nil {
			t.Fatal(err)
		}
		if c := storedCase(t, home, "run-id", "s1"); c.FailureType != want || (want == "") != (c.Status == "pass") {
			t.Errorf("%s: %+v", id, c)
		}
	}
}

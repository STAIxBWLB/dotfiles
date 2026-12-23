package aieval

import (
	"crypto/tls"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

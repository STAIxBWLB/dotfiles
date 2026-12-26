package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const fixText = "--- a/src/main.txt\n+++ b/src/main.txt\n@@ -1 +1 @@\n-broken\n+solved\n"

func TestRepositoryAnswer(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"", ""}, {"  ", ""}, {"text", "text"}, {"```\n```", ""}, {"```\nx", ""},
		{"note\n```diff\n" + fixText + "```\nend", fixText},
		{"```\nx\n```\n```\ny\n```", ""}, {"~~~go\n  a\n~~~", "  a\n"},
	} {
		got, ok := repositoryAnswer(tc.text)
		if ok != (tc.want != "") || ok && got != tc.want {
			t.Errorf("%q: %q %t", tc.text, got, ok)
		}
	}
}

func TestRepositorySend(t *testing.T) {
	add := "diff --git a/src/new.txt b/src/new.txt\nnew file mode 100644\n--- /dev/null\n+++ b/src/new.txt\n@@ -0,0 +1 @@\n+added\n"
	for _, tc := range []struct{ name, answer, want string }{
		{"patch", fixText, ""}, {"function", "solved\n", ""}, {"build", fixText, ""}, {"warm", fixText, ""},
		{"new file", fixText + add, ""}, {"wrong", "bad diff\n", "patch-does-not-apply"},
		{"bad format", "```\nx\n```\n```\ny\n```", "reply-format"},
		{"empty", " ", "reply-format"},
		{"test file", strings.ReplaceAll(fixText, "src/main.txt", "check.sh"), "patch-outside-paths"},
		{"rename", "diff --git a/src/main.txt b/other\nsimilarity index 100%\nrename from src/main.txt\nrename to other\n", "patch-outside-paths"},
		{"outside", strings.ReplaceAll(add, "src/new.txt", "unlisted"), "patch-outside-paths"},
		{"absolute", strings.ReplaceAll(fixText, "a/src", "/src"), "patch-outside-paths"},
		{"parent", strings.ReplaceAll(fixText, "a/src", "a/../src"), "patch-outside-paths"},
		{"link", strings.Replace(add, "100644", "120000", 1), "patch-outside-paths"},
		{"gitlink", strings.Replace(add, "100644", "160000", 1), "patch-outside-paths"},
		{"check", strings.Replace(fixText, "solved", "wrong", 1), "check-failed"},
		{"build fail", strings.Replace(fixText, "solved", "wrong", 1), "build-failed"},
		{"time", strings.Replace(fixText, "solved", "slow", 1), "check-timeout"},
		{"oom", fixText, "check-out-of-memory"}, {"output", strings.Replace(fixText, "solved", "verbose", 1), "check-output-too-large"},
		{"runtime", fixText, "sandbox"}, {"identity", fixText, "served-not-accepted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRuntime(t, "sh")
			home := t.TempDir()
			store := NewStore(home)
			m := &mock{}
			srv := httptest.NewServer(m)
			defer srv.Close()
			plan := planned(t, newTestRepo(t), func(c *TrialCase, tr *Trial) {
				tr.Endpoint.URL = srv.URL + "/v1"
				rc := c.Repository
				switch tc.name {
				case "function":
					c.Check, c.Category = "function", "function"
					rc.EditPaths = rc.EditPaths[:1]
				case "build", "build fail":
					c.Check, c.Category = "build", "build"
					rc.BuildCommand = sh("rm -rf tests && ln -s ../tmp tests && echo changed > check.sh && ! grep -q wrong src/main.txt")
					rc.Command = sh("grep -q original check.sh && grep -q new tests/new.sh && grep -q solved src/main.txt")
				case "warm":
					tr.CacheState = "warm"
				case "time":
					*rc.TimeoutSecs = 1
					rc.Command = sh("if grep -q slow src/main.txt; then sleep 5; fi; grep -q solved src/main.txt")
				case "output":
					rc.Command = sh("if grep -q verbose src/main.txt; then yes; fi; grep -q solved src/main.txt")
				case "new file":
					rc.Command = sh("grep -q added src/new.txt")
				default:
					rc.Command = sh("echo untrusted-tail; grep -q solved src/main.txt")
				}
			})
			m.respond = func(n int, req recordedRequest) (int, http.Header, string) {
				data, err := store.readJournal(plan.Trial.ID)
				var state journalState
				if err != nil || json.Unmarshal(data, &state) != nil || !state.RequestsStarted || strings.TrimSpace(f.read("count")) != "2" {
					t.Error("request before controls and start note")
				}
				text := string(req.Body)
				for _, part := range []string{"README.md", "context", "broken", "Solve it.", "src/main.txt"} {
					if !strings.Contains(text, part) {
						t.Errorf("missing %s", part)
					}
				}
				for _, private := range []string{"solved", "check.sh", "tests/new.sh", "original", "untrusted-tail", `"stream":true`} {
					if strings.Contains(text, private) {
						t.Errorf("sent %s", private)
					}
				}
				model, reply := "served-model", tc.answer
				switch tc.name {
				case "oom":
					f.set("oom", "")
				case "runtime":
					f.set("no-state", "")
				case "identity":
					model = "wrong"
				case "warm":
					if n == 1 {
						reply = "discard this"
					}
				}
				return 200, nil, chatReplyJSON(model, reply, "stop", 7, 3)
			}
			var out bytes.Buffer
			if err := RunPlan(t.Context(), home, plan, RunOptions{Out: &out, JSON: true, Version: "dev", KeepPrivate: true}); err != nil {
				t.Fatal(err)
			}
			if !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"controls"`) || strings.Contains(out.String(), "untrusted-tail") {
				t.Fatal(out.String())
			}
			if m.count() != plan.Requests || m.count() == 2 && !bytes.Equal(m.requests[0].Body, m.requests[1].Body) || len(f.left()) != 0 {
				t.Fatal("requests or cleanup")
			}
			runs, err := store.selectRuns([]string{plan.Trial.ID}, false)
			if err != nil || len(runs) != 1 {
				t.Fatalf("stored: %v", err)
			}
			row := runs[0].Cases[0]
			want := "fail"
			if tc.want == "" {
				want = "pass"
			} else if tc.name == "runtime" || tc.name == "identity" {
				want = "error"
			}
			if row.Status != want || row.FailureType != tc.want || row.Kind != "repository" || !strings.HasPrefix(row.Source, "example@") || row.WallSeconds == nil || *row.OutputTokens != 3 {
				t.Fatalf("row %+v", row)
			}
			if tc.name == "patch" && (row.Private == nil || row.Private.Output != fixText || row.Private.Patch != fixText || !strings.Contains(row.Private.Prompt, "Solve it.")) {
				t.Fatal("private fields")
			}
			shared, _, err := store.Export(nil, false, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{"src/main", "untrusted-tail", "check.sh", "Solve it.", "broken", "solved", "discard this"} {
				if strings.Contains(string(shared), private) {
					t.Errorf("export leaked %s", private)
				}
			}
		})
	}
}

func TestRepositoryRecovery(t *testing.T) {
	for _, started := range []bool{false, true} {
		for _, cleanup := range []bool{false, true} {
			f := newFakeRuntime(t, "sh")
			plan := planned(t, newTestRepo(t), nil)
			s := NewStore(t.TempDir())
			release, err := s.lockRun(plan.Trial.ID, "busy")
			if err != nil {
				t.Fatal(err)
			}
			err = s.reserve(journalState{PlanID: plan.Trial.ID, Checksum: plan.Checksum, RequestsStarted: started, StartedAt: time.Now().UTC()})
			release()
			if err != nil {
				t.Fatal(err)
			}
			f.add("a", plan.Checksum)
			f.add("b", "another")
			if !cleanup {
				f.set("rm-fails", "")
			}
			// Closing this private run must not depend on staging source
			// in the host temporary directory.
			temp := os.TempDir()
			t.Setenv("TMPDIR", s.journalPath(plan.Trial.ID))
			err = s.CloseRun(plan)
			t.Setenv("TMPDIR", temp)
			if (err == nil) != cleanup || err != nil && !strings.Contains(err.Error(), "--close") {
				t.Fatalf("close %v", err)
			}
			if _, statErr := os.Stat(s.journalPath(plan.Trial.ID)); !os.IsNotExist(statErr) {
				t.Fatalf("journal left started=%v cleanup=%v err=%v", started, cleanup, err)
			}
			runs, _ := s.Show(plan.Trial.ID, false)
			if started != (len(runs) == 1) || started && runs[0].Cases[0].Status != "missing" {
				t.Fatal("start note not honored")
			}
			if !cleanup {
				f.unset("rm-fails")
				if err := s.CloseRun(plan); err != nil {
					t.Fatal(err)
				}
			}
			if left := f.left(); len(left) != 1 || left[0] != sandboxLabel+"=another" {
				t.Fatal(left)
			}
		}
	}
}

func TestRepositoryControlsBeforeSend(t *testing.T) {
	for _, reason := range []string{"failed", "interrupt", "timeout", "leftover"} {
		f := newFakeRuntime(t, "sh")
		home := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		m := &mock{respond: func(int, recordedRequest) (int, http.Header, string) { return 500, nil, "" }}
		srv := httptest.NewServer(m)
		plan := planned(t, newTestRepo(t), func(c *TrialCase, tr *Trial) {
			tr.Endpoint.URL = srv.URL + "/v1"
			c.Repository.Command = sh("echo private-tail")
			if reason == "timeout" {
				*tr.TotalTimeoutSecs = 1
				c.Repository.Command = sh("sleep 10")
			}
		})
		switch reason {
		case "interrupt":
			cancel()
		case "leftover":
			f.add("d", plan.Checksum)
			f.set("rm-fails", "")
		}
		var out bytes.Buffer
		err := RunPlan(ctx, home, plan, RunOptions{Version: "dev", Out: &out})
		cancel()
		srv.Close()
		if reason == "leftover" {
			if err == nil || !strings.Contains(err.Error(), "--close") || f.started() {
				t.Fatal(err)
			}
			f.unset("rm-fails")
			if closeErr := NewStore(home).CloseRun(plan); closeErr != nil {
				t.Fatal(closeErr)
			}
		}
		if err == nil || strings.Contains(err.Error(), "private-tail") || reason == "failed" && !strings.Contains(out.String(), "private-tail") || m.count() != 0 || len(f.left()) != 0 {
			t.Fatalf("%v %s", err, out.String())
		}
		if err := NewStore(home).RefuseDuplicate(plan.Trial.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRepositorySource(t *testing.T) {
	newFakeRuntime(t, "sh")
	plan := planned(t, newTestRepo(t), nil)
	tc := plan.Trial.Cases[0]
	base := Case{ID: tc.ID, Kind: tc.Kind, Category: tc.Category, Source: repositorySource(plan, tc)}
	for _, change := range []func(*RepositoryCase, *Plan){
		func(r *RepositoryCase, _ *Plan) { r.Prompt += " changed" },
		func(r *RepositoryCase, _ *Plan) { r.Command = sh("false") },
		func(_ *RepositoryCase, p *Plan) { p.Images[0].ID = "another" },
		func(_ *RepositoryCase, p *Plan) { p.Trial.Sandbox.PIDs = ptrInt64(32) },
	} {
		other := plan
		other.Images = append([]ResolvedImage{}, plan.Images...)
		limits := *plan.Trial.Sandbox
		other.Trial.Sandbox = &limits
		rc := *tc.Repository
		change(&rc, &other)
		c := tc
		c.Repository = &rc
		row := base
		row.Source = repositorySource(other, c)
		if pairBlocker(base, row) != "source-differs" {
			t.Fatal("compared changed case")
		}
	}
}

func TestRepositoryAfterStart(t *testing.T) {
	for _, kind := range []string{"interrupt", "total", "cleanup", "warm identity"} {
		t.Run(kind, func(t *testing.T) {
			f := newFakeRuntime(t, "sh")
			home := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := &mock{respond: func(_ int, _ recordedRequest) (int, http.Header, string) {
				model := "served-model"
				switch kind {
				case "interrupt":
					cancel()
				case "total":
					time.Sleep(3 * time.Second)
				case "cleanup":
					f.set("rm-fails", "")
				case "warm identity":
					model = "other"
				}
				return 200, nil, chatReplyJSON(model, fixText, "stop", 5, 6)
			}}
			srv := httptest.NewServer(m)
			defer srv.Close()
			plan := planned(t, newTestRepo(t), func(_ *TrialCase, tr *Trial) {
				tr.Endpoint.URL = srv.URL + "/v1"
				if kind == "warm identity" {
					tr.CacheState = "warm"
				}
				if kind == "total" {
					*tr.TotalTimeoutSecs = 3
					*tr.RequestTimeoutSecs = 3
				}
			})
			var out bytes.Buffer
			err := RunPlan(ctx, home, plan, RunOptions{Out: &out, Version: "dev"})
			if m.count() != 1 {
				t.Fatal("wrong request count", m.count(), err)
			}
			s := NewStore(home)
			runs, readErr := s.selectRuns(nil, false)
			if readErr != nil || len(runs) != 1 {
				t.Fatal(readErr, err)
			}
			row := runs[0].Cases[0]
			if row.Private != nil || !strings.HasPrefix(row.Source, "example@") {
				t.Fatal(row)
			}
			switch kind {
			case "cleanup":
				if err == nil || !strings.Contains(err.Error(), "--close") || row.Status != "pass" {
					t.Fatal(row, err)
				}
				f.unset("rm-fails")
				if err := s.CloseRun(plan); err != nil {
					t.Fatal(err)
				}
			case "warm identity":
				if row.FailureType != "served-not-accepted" || strings.TrimSpace(f.read("count")) != "2" {
					t.Fatal(row)
				}
			default:
				if err == nil || row.Status != "missing" {
					t.Fatal(row, err)
				}
			}
			if _, err := os.Stat(s.journalPath(plan.Trial.ID)); !os.IsNotExist(err) || len(f.left()) != 0 {
				t.Fatal("unfinished cleanup")
			}
		})
	}
}

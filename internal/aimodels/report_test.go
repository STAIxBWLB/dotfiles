package aimodels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func modelFile(t *testing.T, file, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func inspectFixture(t *testing.T, opts Options, targets ...Target) Report {
	t.Helper()
	r, err := Inspect(t.Context(), targets, opts)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), testKey) || len(r.Agents) != len(targets) {
		t.Fatal("unsafe or incomplete report")
	}
	return r
}

func TestProbeSharedRoutes(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-Omniroute-Provider", "provider-a")
		fmt.Fprint(w, `{"model":"org/deepseek-v4.1-flash"}`)
	}))
	defer srv.Close()
	home := t.TempDir()
	envFile := filepath.Join(home, ".jcode", "config", "jcode", "fixture.env")
	modelFile(t, envFile, "UNRELATED=other\nDOT_TEST_JCODE_626="+testKey+"\n")
	opts := Options{Home: home}
	var targets []Target
	for _, agent := range []string{"qwen", "pi", "jcode", "opencode"} {
		targets = append(targets, Target{Agent: agent, BaseURL: srv.URL + "/v1", Model: "coding", Label: "Qwen chain", Key: KeySource{Literal: testKey}})
	}
	targets[2].Key = KeySource{Env: "DOT_TEST_JCODE_626", DotEnv: envFile}
	targets[3].BaseURL += "/"
	for _, a := range inspectFixture(t, opts, targets...).Agents {
		if a.Status != "not-probed" || !a.ObservedAt.IsZero() {
			t.Errorf("unexpected offline state %+v", a)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) || calls.Load() != 0 {
		t.Fatal("offline run created state or sent a request")
	}
	opts.Probe = true
	for _, a := range inspectFixture(t, opts, targets...).Agents {
		if a.Status != "label-mismatch" || a.ResolvedModel != "org/deepseek-v4.1-flash" || a.Location != "" || a.Provider != "provider-a" {
			t.Errorf("wrong observation: %+v", a)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one shared request, got %d", calls.Load())
	}
	file := filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json")
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected private model state: %v", err)
	}
	data, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(data), testKey) || strings.Contains(string(data), "UNRELATED") {
		t.Fatal("missing or unsafe state")
	}
	targets[0].Key.Literal = "separate-credential"
	targets[1].Model = "other"
	targets[2].BaseURL = srv.URL + "/other-base"
	targets[3].Label = "Team DeepSeek-V4.1-Flash route"
	r := inspectFixture(t, opts, targets...)
	if calls.Load() != 5 || r.Agents[3].Status != "ok" {
		t.Fatalf("distinct requests = %d, report = %+v", calls.Load(), r)
	}
	targets[0].Key = KeySource{}
	targets[1].Key = KeySource{Env: "DOT_TEST_MISSING_626", DotEnv: filepath.Join(home, "absent")}
	r = inspectFixture(t, opts, targets[:2]...)
	if calls.Load() != 5 || r.Agents[0].Status != "auth-missing" || r.Agents[1].Status != "auth-missing" {
		t.Fatalf("probed without key: %+v", r)
	}
}

func TestModelChangesAndHistory(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("X-Omniroute-Provider", fmt.Sprintf("provider-%d", n))
		fmt.Fprintf(w, `{"model":"org/model-%d"}`, n)
	}))
	defer server.Close()
	opts := Options{Home: t.TempDir(), Probe: true, History: true}
	opts.LocationFile = filepath.Join(opts.Home, ".config", "dotfiles", "ai-locations.yaml")
	modelFile(t, opts.LocationFile, "locations:\n  provider-1: First room\n  org/model-1: Second room\n")
	target := Target{Agent: "pi", BaseURL: server.URL + "/v1", Model: "coding", Key: KeySource{Literal: testKey}}
	first := inspectFixture(t, opts, target)
	if first.Agents[0].Location != "First room" || len(first.Changes) != 0 || first.Agents[0].ObservedAt.IsZero() {
		t.Fatalf("unexpected first observation: %+v", first)
	}
	opts.Probe = false
	target.BaseURL = "https://example.invalid/v1"
	modelFile(t, opts.LocationFile, "locations:\n  org/model-1: Second room\n")
	offline := inspectFixture(t, opts, target)
	if len(offline.Changes) != 2 || offline.Changes[0].Field != "endpoint" || offline.Changes[0].Was != server.URL || offline.Changes[1].Now != "Second room" || len(offline.History) != 0 || calls.Load() != 1 {
		t.Fatalf("offline drift: %+v", offline)
	}
	if offline.Agents[0].ObservedEndpoint != server.URL || !offline.Agents[0].ObservedAt.Equal(first.Agents[0].ObservedAt) {
		t.Fatal("old response attributed to new endpoint")
	}
	target.BaseURL = server.URL + "/v1"
	opts.Probe = true
	second := inspectFixture(t, opts, target)
	if second.Agents[0].Status != "changed" || second.Agents[0].Location != "unmapped" || !slices.Equal(second.History, second.Changes) || len(second.History) != 3 {
		t.Fatalf("expected three changes: %+v", second)
	}
	for i, want := range [][3]string{{"resolved_model", "org/model-1", "org/model-2"}, {"provider", "provider-1", "provider-2"}, {"location", "First room", "unmapped"}} {
		c := second.Changes[i]
		if c.Field != want[0] || c.Was != want[1] || c.Now != want[2] {
			t.Fatalf("change: %+v", c)
		}
	}
	opts.Probe = false
	target.Model = "another"
	r := inspectFixture(t, opts, target)
	if len(r.Changes) != 1 || r.Changes[0].Field != "configured_model" || r.Agents[0].ResolvedModel != "" {
		t.Fatalf("crossed alias records: %+v", r)
	}
	opts.Probe = true
	for range 27 {
		inspectFixture(t, opts, target)
	}
	opts.Probe = false
	target.Model = "coding"
	r = inspectFixture(t, opts, target)
	if len(r.History) != 50 || r.History[49].Now != "provider-29" || r.Agents[0].ResolvedModel != "org/model-2" || r.Changes[0].Was != "another" {
		t.Fatalf("history length %d, wrong last record: %+v", len(r.History), r.Agents[0])
	}
	for _, invalid := range []string{"locations: [broken", "locations: {}\n---\nlocations: {}"} {
		modelFile(t, opts.LocationFile, invalid)
		r = inspectFixture(t, opts, target)
		if r.Warning == "" || r.Agents[0].Location != "" || r.Agents[0].ResolvedModel == "" {
			t.Fatalf("malformed map: %+v", r)
		}
	}
}

// Hold one probe inside its request while a second run commits. Both start
// with the same baseline, and each has one model change to preserve.
func TestInterleavedModelProbes(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 2 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprintf(w, `{"model":"model-%d"}`, n)
	}))
	defer server.Close()
	opts := Options{Home: t.TempDir(), Probe: true, History: true, Timeout: 5 * time.Second}
	a := Target{Agent: "pi", BaseURL: server.URL, Model: "shared", Key: KeySource{Literal: testKey}}
	b := a
	b.Agent = "qwen"
	inspectFixture(t, opts, a, b)
	type result struct {
		report Report
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := Inspect(t.Context(), []Target{a}, opts)
		done <- result{report, err}
	}()
	select {
	case <-entered:
	case <-done:
		t.Fatal("first run returned before sending the probe")
	case <-time.After(opts.Timeout):
		t.Fatal("first probe did not start")
	}
	second, err := Inspect(t.Context(), []Target{b}, opts)
	close(release)
	first := <-done
	if err != nil || first.err != nil || len(second.Changes) != 1 || len(first.report.Changes) != 1 {
		t.Fatal("both overlapping probes must complete and record a change")
	}
	saved := inspectFixture(t, Options{Home: opts.Home, History: true}, a, b)
	if saved.Agents[0].ResolvedModel != "model-2" || saved.Agents[1].ResolvedModel != "model-3" ||
		len(saved.History) != 2 || saved.History[0] != second.Changes[0] || saved.History[1] != first.report.Changes[0] ||
		!slices.Equal(saved.History, first.report.History) || calls.Load() != 3 {
		t.Fatal("overlapping writes lost an observation or its history")
	}
}

// A second run can refresh the same route while the first waits for a
// different agent. Finishing last must not roll that newer result back.
func TestInterleavedModelProbesSameRoute(t *testing.T) {
	opts := Options{Home: t.TempDir(), Probe: true}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 2 {
			other := Target{Agent: "pi", BaseURL: "http://" + r.Host, Model: "first", Key: KeySource{Literal: testKey}}
			report, err := Inspect(r.Context(), []Target{other}, opts)
			if err != nil || len(report.Agents) != 1 || report.Agents[0].ResolvedModel != "model-3" {
				t.Error("concurrent refresh failed")
			}
		}
		fmt.Fprintf(w, `{"model":"model-%d"}`, n)
	}))
	defer server.Close()
	first := Target{Agent: "pi", BaseURL: server.URL, Model: "first", Key: KeySource{Literal: testKey}}
	second := Target{Agent: "qwen", BaseURL: server.URL, Model: "second", Key: KeySource{Literal: testKey}}
	run := inspectFixture(t, opts, first, second)
	if run.Agents[0].ResolvedModel != "model-1" || len(run.Changes) != 0 {
		t.Fatal("the late run must report its own sample without a backwards change")
	}
	saved := inspectFixture(t, Options{Home: opts.Home, History: true}, first, second)
	if saved.Agents[0].ResolvedModel != "model-3" || saved.Agents[1].ResolvedModel != "model-2" || len(saved.History) != 0 {
		t.Fatal("an older sample replaced a newer observation or introduced a backwards change")
	}
}

// The user switches aliases while the old run is still probing. A late
// result belongs in its own cache entry, without selecting that alias again.
func TestInterleavedModelProbesAliasSwitch(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   int32
	}{
		{"during original request", 2},
		{"while waiting for another agent", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{Home: t.TempDir(), Probe: true, History: true}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == tc.at {
					next := Target{Agent: "pi", BaseURL: "http://" + r.Host, Model: "b", Key: KeySource{Literal: testKey}}
					run, err := Inspect(r.Context(), []Target{next}, opts)
					if err != nil || len(run.Changes) != 2 {
						t.Error("the concurrent probe must record the alias and backend change")
					}
				}
				if n == tc.at+1 {
					fmt.Fprint(w, `{"model":"backend-b"}`)
					return
				}
				fmt.Fprint(w, `{"model":"backend-a"}`)
			}))
			defer server.Close()
			a := Target{Agent: "pi", BaseURL: server.URL, Model: "a", Key: KeySource{Literal: testKey}}
			b := a
			b.Model = "b"
			other := a
			other.Agent, other.Model = "qwen", "other"
			inspectFixture(t, opts, a)
			late := inspectFixture(t, opts, a, other)
			opts.Probe = false
			current := inspectFixture(t, opts, b, other)
			previous := inspectFixture(t, opts, a)
			if len(late.Changes) != 0 || len(current.Changes) != 0 || current.Agents[0].ResolvedModel != "backend-b" ||
				len(current.History) != 2 || current.History[0].Field != "configured_model" ||
				current.History[0].Was != "a" || current.History[0].Now != "b" || !slices.Equal(late.History, current.History) {
				t.Error("the old run reversed the selected alias or its history")
			}
			if !previous.Agents[0].ObservedAt.Equal(late.Agents[0].ObservedAt) || previous.Agents[0].ResolvedModel != "backend-a" ||
				!current.Agents[1].ObservedAt.Equal(late.Agents[1].ObservedAt) || calls.Load() != 4 {
				t.Error("the old run lost an observation")
			}
			opts.Probe = true
			back := inspectFixture(t, opts, a)
			if len(back.History) != 4 || back.History[2].Field != "configured_model" ||
				back.History[2].Was != "b" || back.History[2].Now != "a" {
				t.Error("a subsequent intentional switch back must still be recorded")
			}
		})
	}
}

// B commits a selection while A is in flight. A still owns its backend
// changes, even if it also proposed a switch from a third alias.
func TestInterleavedModelProbesAliasBackendHistory(t *testing.T) {
	original := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Omniroute-Provider", "old-provider")
		fmt.Fprint(w, `{"model":"old-backend"}`)
	}))
	defer original.Close()
	for _, previous := range []string{"a", "c"} {
		t.Run("from "+previous, func(t *testing.T) {
			opts := Options{Home: t.TempDir(), Probe: true, History: true}
			opts.LocationFile = filepath.Join(opts.Home, "locations.yaml")
			modelFile(t, opts.LocationFile, "locations:\n  old-provider: here\n  new-provider: there\n")
			b := Target{Agent: "pi", Model: "b", BaseURL: original.URL, Key: KeySource{Literal: testKey}}
			seed := b
			seed.Model = previous
			inspectFixture(t, opts, seed)
			moved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := Inspect(r.Context(), []Target{b}, opts); err != nil {
					t.Error(err)
				}
				w.Header().Set("X-Omniroute-Provider", "new-provider")
				fmt.Fprint(w, `{"model":"new-backend"}`)
			}))
			defer moved.Close()
			a := b
			a.Model, a.BaseURL = "a", moved.URL
			late := inspectFixture(t, opts, a)
			offline := opts
			offline.Probe = false
			saved := inspectFixture(t, offline, b)
			if len(saved.Changes) != 0 || saved.Agents[0].ResolvedModel != "old-backend" {
				t.Fatal("the late probe displaced alias B")
			}
			want := [][3]string{
				{"configured_model", previous, "b"},
				{"endpoint", original.URL, moved.URL},
				{"resolved_model", "old-backend", "new-backend"},
				{"provider", "old-provider", "new-provider"},
				{"location", "here", "there"},
			}
			if len(saved.History) != len(want) || !slices.Equal(late.History, saved.History) {
				t.Fatalf("expected the switch and all four backend changes in history, got %+v", saved.History)
			}
			for i, entry := range saved.History {
				if [3]string{entry.Field, entry.Was, entry.Now} != want[i] ||
					(i > 0 && !slices.Contains(late.Changes, entry)) {
					t.Errorf("unexpected history change %d: %+v", i, entry)
				}
			}
		})
	}
}

// A samples first but waits on another agent. It commits after B reads
// the initial state, so the new selection must be ordered by probe time.
func TestInterleavedModelProbesOlderAliasCommitsDuringSwitch(t *testing.T) {
	opts := Options{Home: t.TempDir(), Probe: true, History: true, Timeout: 5 * time.Second}
	sampled, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 2:
			close(sampled)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		case 3:
			close(release)
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		fmt.Fprint(w, `{"model":"shared-backend"}`)
	}))
	defer server.Close()
	a := Target{Agent: "pi", BaseURL: server.URL, Model: "a", Key: KeySource{Literal: testKey}}
	b, other := a, a
	b.Model = "b"
	other.Agent, other.Model = "qwen", "other"
	go func() {
		_, err := Inspect(t.Context(), []Target{a, other}, opts)
		done <- err
	}()
	select {
	case <-sampled:
	case <-done:
		t.Fatal("the first run ended before probing the other agent")
	case <-time.After(opts.Timeout):
		t.Fatal("the first run did not reach the other agent")
	}
	run := inspectFixture(t, opts, b)
	opts.Probe = false
	saved := inspectFixture(t, opts, b, other)
	if len(run.Changes) != 1 || run.Changes[0].Field != "configured_model" ||
		run.Changes[0].Was != "a" || run.Changes[0].Now != "b" || !slices.Equal(saved.History, run.Changes) ||
		len(saved.Changes) != 0 || saved.Agents[1].ResolvedModel != "shared-backend" {
		t.Fatal("the older sample's late commit suppressed the newer alias switch")
	}
}

func TestModelStateLockContention(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ai", "models.json")
	release, err := lockModelState(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	unexpected, err := lockModelState(ctx, file)
	release()
	if unexpected != nil {
		unexpected()
		t.Fatal("two writers acquired the same lock")
	}
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("expected an actionable lock cancellation, got %v", err)
	}
	release, err = lockModelState(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	release()
	modelFile(t, file, "blocked")
	if release, err := lockModelState(t.Context(), filepath.Join(file, "state")); err == nil {
		release()
		t.Fatal("accepted a regular file as the lock directory")
	}
}

func TestModelStateRechecksVersionBeforeSave(t *testing.T) {
	opts := Options{Home: t.TempDir(), Probe: true}
	file := filepath.Join(opts.Home, ".local", "share", "dotfiles", "ai", "models.json")
	modelFile(t, file, `{"version":1,"last":{},"records":{}}`)
	const newer = `{"version":2,"last":{},"records":{}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile(file, []byte(newer), 0600); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"model":"demo"}`)
	}))
	defer server.Close()
	target := Target{Agent: "pi", BaseURL: server.URL, Model: "demo", Key: KeySource{Literal: testKey}}
	if _, err := Inspect(t.Context(), []Target{target}, opts); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatal("did not refuse a newer state written during the probe")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != newer {
		t.Fatal("probe overwrote the newer state")
	}
}

func TestModelStateErrors(t *testing.T) {
	opts := Options{Home: t.TempDir()}
	file := filepath.Join(opts.Home, ".local", "share", "dotfiles", "ai", "models.json")
	modelFile(t, file, `{"version":2,"last":{},"records":{}}`)
	if _, err := Inspect(t.Context(), nil, opts); err == nil {
		t.Fatal("unknown state version accepted")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), nil, opts); err == nil {
		t.Fatal("nonregular state accepted")
	}
	if err := saveState(file, state{}); err == nil {
		t.Fatal("ignored state write failure")
	}
	blocked := filepath.Join(file, "blocked")
	modelFile(t, blocked, "regular file")
	if err := saveState(filepath.Join(blocked, "models.json"), state{}); err == nil {
		t.Fatal("ignored invalid parent directory")
	}
	if err := saveState(filepath.Join(file, "sub", "state"), state{History: []Change{{At: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}}}); err == nil {
		t.Fatal("invalid observation time saved")
	}
	if _, warning := readLocations(file); warning == "" {
		t.Fatal("unreadable map ignored")
	}
}

func TestProbeDoesNotSaveWhenStateDirectoryBecomesBlocked(t *testing.T) {
	opts := Options{Home: t.TempDir(), Probe: true}
	dir := filepath.Dir(modelStateFile(opts.Home))
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile(dir, []byte("blocked"), 0600); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"model":"demo"}`)
	}))
	defer server.Close()
	target := Target{Agent: "pi", BaseURL: server.URL, Model: "demo", Key: KeySource{Literal: testKey}}
	if _, err := Inspect(t.Context(), []Target{target}, opts); err == nil || !strings.Contains(err.Error(), "create model state directory") {
		t.Fatalf("probe did not report blocked directory: %v", err)
	}
}

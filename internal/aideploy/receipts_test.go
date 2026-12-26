package aideploy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func sampleReceipt(i int) Receipt {
	now := time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC).Format(time.RFC3339Nano)
	r := Receipt{Kind: "adoption", Decision: "id", Scope: "lab", Result: "match", Requests: "not-sent", DecisionChecksum: digest("decision"), DeploymentChecksum: digest("file"), Started: now, Finished: now, Checks: []Check{{Type: "gateway", Gateway: "lab", Status: "match"}}}
	r.ID = digest(r)
	return r
}

func TestStoredReceiptNamesFromV2104(t *testing.T) {
	s, id, file, _ := promoteFixture(t, false)
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(true)
	if err != nil {
		t.Fatal(err)
	}
	r := sampleReceipt(1)
	r.Checks = []Check{{Type: "route", Gateway: "lab", Status: "match", Name: "model-oma_v1", Expected: []string{"lab//model"}, Actual: []string{"lab//model"}}}
	r.ID = ""
	r.ID = digest(r)
	if err := os.WriteFile(filepath.Join(dir, "adoptions.json"), receiptBytes(t, r), 0600); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.Adoptions(""); err != nil || len(rows) != 1 || rows[0].ID != r.ID {
		t.Errorf("cannot list legacy receipt: %v %v", rows, err)
	}
	if _, err := s.Adopt(t.Context(), id, file, Options{Observe: true}); err != nil {
		t.Fatalf("cannot append alongside legacy receipt: %v", err)
	}
	if rows, err := s.Adoptions(""); err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, name := range []string{"model-oma_v1", "lab//model"} {
		if publicName(name) == name {
			t.Error("accepted legacy name in new journal", name)
		}
	}
	for _, name := range []string{"oma_private", "https://example.invalid", "../file"} {
		r.Checks[0].Name = name
		r.ID = ""
		r.ID = digest(r)
		if r.valid() {
			t.Error("accepted a name forbidden by v2.104.0")
		}
	}
}

func TestReceiptStore(t *testing.T) {
	s := Store{Home: t.TempDir()}
	r := sampleReceipt(1)
	if rows, err := s.Adoptions(""); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if entries, _ := os.ReadDir(s.Home); len(entries) > 0 {
		t.Fatal("dry run created state")
	}
	if err := s.record(r); err != nil {
		t.Fatal(err)
	}
	if err := s.record(r); err == nil {
		t.Fatal("duplicate ID accepted")
	}
	var wg sync.WaitGroup
	for _, i := range []int{2, 3} {
		wg.Go(func() { _ = s.record(sampleReceipt(i)) })
	}
	wg.Wait()
	rows, err := s.Adoptions("id")
	if err != nil || len(rows) < 2 || rows[len(rows)-1].ID != r.ID {
		t.Fatal(err, rows)
	}
	if rows, err = s.Adoptions("other"); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if _, err = s.Adoptions("bad/id"); err == nil {
		t.Fatal("invalid filter accepted")
	}
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(false)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "adoptions.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock := filepath.Join(dir, ".adoptions.lock")
	if err := os.WriteFile(unlock, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.record(sampleReceipt(5)); err == nil {
		t.Fatal("lock ignored")
	}
	if err := os.Remove(unlock); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("failed write changed store")
	}
	for _, failure := range []string{"mode", "truncated", "symlink", "bad checksum"} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		switch failure {
		case "mode":
			err = os.WriteFile(path, before, 0600)
			if err == nil {
				err = os.Chmod(path, 0644)
			}
		case "truncated":
			err = os.WriteFile(path, before[:10], 0600)
		case "symlink":
			err = os.Symlink("missing", path)
		case "bad checksum":
			r.Scope = "other"
			err = os.WriteFile(path, receiptBytes(t, r), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Adoptions(""); err == nil {
			t.Errorf("%s read", failure)
		}
		if err := s.record(sampleReceipt(4)); err == nil {
			t.Errorf("%s overwritten", failure)
		}
	}
}

func receiptBytes(t *testing.T, r Receipt) []byte {
	t.Helper()
	data, err := json.Marshal(receipts{[]Receipt{r}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

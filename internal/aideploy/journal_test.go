package aideploy

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const journalRel = ".local/share/dotfiles/ai/promotions.json"

func TestPromotionRejectsInvalidVerification(t *testing.T) {
	f, o, _ := promotionSendFixture(t)
	out, err := f.ApplyPromotion(t.Context(), o, ready(t, f.Store, o).Fingerprint)
	if err != nil || out.Outcome != "verified" {
		t.Fatal(out, err)
	}
	for name, edit := range map[string]func(*Promotion){
		"no requests": func(p *Promotion) { p.Requests, p.Checks = "not-sent", []Check{} },
		"no checks":   func(p *Promotion) { p.Checks = nil },
		"duplicate":   func(p *Promotion) { p.Checks[1] = p.Checks[0] },
		"unsafe":      func(p *Promotion) { p.Checks[0].Name = "https://private.invalid" },
		"reply":       func(p *Promotion) { p.Checks[0].Actual = []string{replyText} },
		"not served":  func(p *Promotion) { p.Checks[0].Type = "route" },
		"wrong code":  func(p *Promotion) { p.Checks[0].Code = "cached" },
		"unknown":     func(p *Promotion) { p.Checks[0].Status, p.Checks[0].Code = "unknown", "cached" },
		"differs":     func(p *Promotion) { p.Checks[0].Status, p.Checks[0].Code = "differs", "served-fallback" },
	} {
		p := *out.Promotion
		p.Checks = slices.Clone(p.Checks)
		edit(&p)
		if p.valid() {
			t.Error("accepted", name)
		}
	}
}

func TestJournalOffline(t *testing.T) {
	s := Store{Home: t.TempDir()}
	rows, err := s.Promotions("")
	entries, _ := os.ReadDir(s.Home)
	if err != nil || len(rows) != 0 || len(entries) != 0 {
		t.Fatal(rows, err, entries)
	}
	for _, kind := range []string{"truncated", "link", "mode", "wrong checksum", "duplicate", "invalid state", "repeated key"} {
		t.Run(kind, func(t *testing.T) {
			s, o, _ := applyFixture(t)
			p := pending(ready(t, s, o), s.timestamp())
			doc := journal{Promotions: []Promotion{p}}
			switch kind {
			case "duplicate":
				doc.Promotions = append(doc.Promotions, p)
			case "invalid state":
				doc.Promotions[0].State = "applied"
			}
			doc.Checksum = digest(doc.Promotions)
			data, _ := json.Marshal(doc)
			file := filepath.Join(s.Home, journalRel)
			switch kind {
			case "truncated":
				data = data[:len(data)/2]
			case "wrong checksum":
				data = bytes.Replace(data, []byte("pending"), []byte("invalid"), 1)
			case "repeated key":
				data = append([]byte(`{"checksum":"",`), data[1:]...)
			}
			writeAgentConfig(t, s.Home, journalRel, string(data))
			if kind == "mode" {
				if err := os.Chmod(file, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "link" {
				if err := os.Rename(file, file+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(file+".other", file); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Promotions(""); err == nil {
				t.Fatal("accepted journal")
			}
			if _, err := s.ApplyPromotion(t.Context(), o, p.Fingerprint); err == nil {
				t.Fatal("started")
			}
			after, _ := os.ReadFile(file)
			if !bytes.Equal(data, after) {
				t.Fatal("rewrote corrupt journal")
			}
		})
	}
}

func TestPromotionInterruptions(t *testing.T) {
	t.Run("replan", func(t *testing.T) { testPromotionInterruptions(t, false) })
	t.Run("rollback", func(t *testing.T) { testPromotionInterruptions(t, true) })
}

func testPromotionInterruptions(t *testing.T, rollback bool) {
	for i, kind := range []string{"model-add", "combo-set", "qwen", "pi"} {
		for _, point := range []string{"before", "after", "done"} {
			t.Run(kind+"/"+point, func(t *testing.T) {
				s, o, g := applyFixture(t)
				plan := ready(t, s, o)
				doc := journal{Promotions: []Promotion{pending(plan, s.timestamp())}}
				p := &doc.Promotions[0]
				save := func() {
					t.Helper()
					if err := doc.save(s); err != nil {
						t.Fatal(err)
					}
				}
				save()
				for _, f := range g {
					f.applying.Store(true)
				}
				for k := 0; k <= i; k++ {
					j := &p.Operations[k]
					j.Status = "started"
					save()
					if k == i && point == "before" {
						break
					}
					if j.write(t.Context(), s, plan.Operations[k]) != "" {
						t.Fatal("failed write", j.Kind)
					}
					if k == i && point == "after" {
						break
					}
					j.Status, j.Seen = "done", "after"
					save()
				}
				file := filepath.Join(s.Home, journalRel)
				before, _ := os.ReadFile(file)
				info, err := os.Stat(file)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal(err)
				}
				home := treeOfRollback(t, s.Home)
				rows, e := s.Promotions("")
				next, err := s.PlanPromotion(t.Context(), o)
				after, _ := os.ReadFile(file)
				if err != nil || e != nil || len(rows) != 1 || rows[0].Note != "running or interrupted" || !bytes.Equal(before, after) {
					t.Fatal("read changed journal", e, err)
				}
				if rollback {
					preview, e := s.RollbackPromotion(t.Context(), p.ID, true)
					if e != nil || preview.Promotion.Note != "running or interrupted" || !slices.Contains(next.Pending, p.ID) ||
						!maps.Equal(home, treeOfRollback(t, s.Home)) {
						t.Fatal("preview changed interrupted state", preview, e)
					}
					out, e := s.RollbackPromotion(t.Context(), p.ID, false)
					if e != nil || out.Outcome != "rolled-back" {
						t.Fatal(out, e)
					}
					for k, op := range out.Promotion.Operations {
						if k > i && op.Rollback != "skipped" {
							t.Fatal("touched waiting operation", op)
						}
						if op.Kind != "model-add" && k <= i && op.read(t.Context(), s, o) != "before" {
							t.Fatal("not restored", op)
						}
					}
					if g["east"].writes.Load() > 1 || g["west"].writes.Load() > 2 {
						t.Fatal("duplicate mutation")
					}
					return
				}
				// An unconfirmed call must settle the old entry, never replay it.
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err = s.ApplyPromotion(ctx, o, "wrong"); err == nil {
					t.Fatal("confirmed wrong fingerprint")
				}
				rows, e = s.Promotions(p.ID)
				if e != nil || len(rows) != 1 || rows[0].State != "degraded" {
					t.Fatal(e, rows)
				}
				j := rows[0].Operations[i]
				if point == "before" {
					if j.Seen != "before" || j.Status != "started" {
						t.Fatal(j)
					}
				} else if j.Seen != "after" || j.Status != "done" || point == "after" && j.Note != "confirmed-by-read" {
					t.Fatal(j)
				}
				if next.Result == "ready" {
					if _, err = s.ApplyPromotion(t.Context(), o, next.Fingerprint); err != nil {
						t.Fatal(err)
					}
				} else if next.Result != "nothing-to-do" {
					t.Fatal(next.Result)
				}
				if g["west"].writes.Load() != 1 || g["east"].writes.Load() != 1 {
					t.Fatal("duplicate gateway mutation")
				}
			})
		}
	}
}

func TestJournalStopsWrites(t *testing.T) {
	s, o, g := applyFixture(t)
	g["east"].afterWrite = func() {
		if err := os.WriteFile(filepath.Join(s.Home, journalRel), []byte("{"), 0600); err != nil {
			t.Error(err)
		}
	}
	g["east"].applying.Store(true)
	out, err := s.ApplyPromotion(t.Context(), o, ready(t, s, o).Fingerprint)
	if err == nil || out.Outcome != "degraded" || out.Promotion.State != out.Outcome || !strings.Contains(out.Reason, "journal") || g["east"].writes.Load() != 1 || out.Promotion.Operations[1].Status != "waiting" {
		t.Fatal(out, err)
	}
}

func TestPromotionSendJournalInterruption(t *testing.T) {
	for _, stop := range []string{"before first request", "during second request"} {
		t.Run(stop, func(t *testing.T) {
			f, o, _ := promotionSendFixture(t)
			fp := ready(t, f.Store, o).Fingerprint
			file := filepath.Join(f.Home, journalRel)
			// Prevent the next save, leaving exactly the bytes a stopped
			// process would leave. Restore only the mode for recovery.
			blockSave := func() {
				if err := os.Chmod(file, 0400); err != nil {
					t.Error(err)
				}
			}
			var want []string
			if stop == "before first request" {
				o.Announce = func([]string) { blockSave() }
			} else {
				want = []string{"east fast", "west fast"}
				answer := f.answer
				f.answer = func(w http.ResponseWriter, gateway, model string) {
					if len(f.sent()) == 2 {
						blockSave()
					}
					answer(w, gateway, model)
				}
			}
			out, err := f.ApplyPromotion(t.Context(), o, fp)
			if err == nil || out.Outcome != "degraded" || !strings.Contains(out.Reason, "journal") || !slices.Equal(f.sent(), want) {
				t.Fatalf("save failure: %v, sent %q, want %q", err, f.sent(), want)
			}
			if err := os.Chmod(file, 0600); err != nil {
				t.Fatal(err)
			}
			assertJournal := func(state string) {
				t.Helper()
				rows, err := f.Promotions(out.Promotion.ID)
				if err != nil || len(rows) != 1 || rows[0].State != state || rows[0].Receipt == "" || !slices.Equal(f.sent(), want) {
					t.Fatal("recovery lost the receipt or repeated a request", rows, err, f.sent())
				}
				p := rows[0]
				if len(want) == 0 {
					if p.Requests != "not-sent" || len(p.Checks) != 0 || out.Promotion.Requests != "not-sent" {
						t.Fatal("reported an unsent request", p)
					}
					return
				}
				if p.Requests != "sent" || len(p.Checks) != 2 ||
					p.Checks[0].Gateway != "east" || p.Checks[0].Name != "fast" || p.Checks[0].Status != "match" ||
					p.Checks[1].Gateway != "west" || p.Checks[1].Name != "fast" || p.Checks[1].Status != "unknown" || p.Checks[1].Code != "served-unknown" {
					t.Fatal("lost completed or in-flight check", p.Checks)
				}
			}
			assertJournal("pending")
			if retry, err := f.ApplyPromotion(t.Context(), o, fp); err == nil || retry.Outcome != "refused" {
				t.Fatal("replayed promotion", err)
			}
			assertJournal("degraded")
			if _, err := f.RollbackPromotion(t.Context(), out.Promotion.ID, false); err != nil {
				t.Fatal(err)
			}
			assertJournal("rolled-back")
		})
	}
}

func TestPromotionReceiptFailureAndPrivacy(t *testing.T) {
	s, o, g := applyFixture(t)
	g["west"].comboSteps = []any{"west/old", map[string]any{"model": "west/model", "private": "oma_sensitive"}}
	writeAgentConfig(t, s.Home, ".local/share/dotfiles/ai/adoptions.json", "{")
	for _, f := range g {
		f.applying.Store(true)
	}
	out, err := s.ApplyPromotion(t.Context(), o, ready(t, s, o).Fingerprint)
	if err != nil || out.Outcome != "applied" || out.Promotion.Receipt != "" || !strings.Contains(out.Reason, "adopt") {
		t.Fatal(out, err)
	}
	data, _ := os.ReadFile(filepath.Join(s.Home, journalRel))
	report, _ := json.Marshal(out)
	for _, sensitive := range []string{s.Home, "http:", "oma_sensitive", "baseUrl", "modelProviders"} {
		if bytes.Contains(data, []byte(sensitive)) || bytes.Contains(report, []byte(sensitive)) {
			t.Fatal("private value in promotion")
		}
	}
}

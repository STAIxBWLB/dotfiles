package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// reportWorktrees makes the other Mac list rels as its linked worktrees.
func reportWorktrees(t *testing.T, cfg *Config, here, there string, rels ...string) {
	t.Helper()
	reportScan(t, cfg, here, there, "worktrees", rels...)
}

// reportScan makes the fake other Mac report rels in one list of its status.
func reportScan(t *testing.T, cfg *Config, here, there, field string, rels ...string) {
	t.Helper()
	list, err := json.Marshal(rels)
	if err != nil {
		t.Fatal(err)
	}
	fakePeerStatus(t, there, fmt.Sprintf(
		`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)",%q:%s,"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
		PeerStatusSchemaVersion, field, list, cfg.Owner, there, here))
}

// carriedTree is readTree without the store, where a real run keeps its lists.
func carriedTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := readTree(t, root)
	maps.DeleteFunc(tree, func(rel, _ string) bool { return strings.HasPrefix(rel, ".dotfiles/") })
	return tree
}

// regularRuns are the runs of the regular sync that make a plan. Each starts
// without the list of the one before it, as a command does.
var regularRuns = []struct {
	name string
	run  func(cfg *Config) error
}{
	{"diff", func(cfg *Config) error {
		cfg.WorktreeExcludes = nil
		_, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
		return err
	}},
	{"preview", func(cfg *Config) error {
		cfg.WorktreeExcludes = nil
		_, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(true), Probe: peerScheduleRunner(false), SkipHome: true, DryRun: true})
		return err
	}},
	{"sync", func(cfg *Config) error {
		cfg.WorktreeExcludes = nil
		_, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false), SkipHome: true})
		return err
	}},
}

// wantWords checks that a run stopped and that its error says every word.
func wantWords(t *testing.T, what string, err error, words ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: not refused", what)
		return
	}
	for _, word := range words {
		if !strings.Contains(err.Error(), word) {
			t.Errorf("%s: %v; want %q in it", what, err, word)
		}
	}
}

// The rule for a worktree holds its exact spelling, and rsync compares it with
// the sender's path. A plain folder of the sender in another spelling is not
// left out, and a receiver that keeps the two as one name would write it into
// the checkout. The run stops before it moves anything, on every disk (#858).
func TestPeerRunRefusesAPlainFolderInAnotherSpellingOfAWorktree(t *testing.T) {
	for _, tc := range []struct {
		name, worktree, plain string
		runs                  int
	}{
		{"last part", "run/Feature", "run/feature", 3},
		{"part above", "run/Feature", "Run/Feature", 1},
		{"Unicode form", "run/" + norm.NFC.String("é"), "run/" + norm.NFD.String("é"), 1},
		{"ligature", "run/profile", "run/proﬁle", 1},
	} {
		for _, worktreeHere := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, worktree here %v", tc.name, worktreeHere), func(t *testing.T) {
				cfg, here, there := peerPathsSandbox(t, "")
				receiver, sender, plainOn := here, there, "on the other Mac"
				if !worktreeHere {
					receiver, sender, plainOn = there, here, "on this Mac"
					reportWorktrees(t, cfg, here, there, tc.worktree)
				}
				peerWorktree(t, receiver, tc.worktree)
				writeTree(t, sender, map[string]string{tc.plain + "/new.txt": "new"})
				hereBefore, thereBefore := carriedTree(t, here), carriedTree(t, there)
				for _, r := range regularRuns[:tc.runs] {
					wantWords(t, r.name, r.run(cfg), fmt.Sprintf("%q", tc.plain), fmt.Sprintf("%q", tc.worktree), plainOn, "rename one of the two", "ignore.txt", "worktrees.txt")
				}
				wantTree(t, "this Mac", carriedTree(t, here), hereBefore)
				wantTree(t, "the peer", carriedTree(t, there), thereBefore)
				if tc.runs < 3 {
					return
				}
				if _, err := os.Lstat(filepath.Join(receiver, tc.plain)); err != nil {
					t.Skip("this disk keeps the two spellings apart, so no run can write into the checkout here")
				}
				if _, err := os.Lstat(filepath.Join(receiver, tc.worktree, "new.txt")); err == nil {
					t.Error("the run wrote into the checkout")
				}
			})
		}
	}
}

// A marked preview reports the pending rename before comparing names. A real
// run can then leave the renamed folder out or refuse it (#880).
func TestPeerRunComparesTheNamesThatTheRunCarries(t *testing.T) {
	nfc, nfd := norm.NFC.String("é"), norm.NFD.String("é")
	for _, tc := range []struct {
		name, worktree, plain, ignore string
		syncRefused                   bool
	}{
		{"renamed to the worktree", "run/" + nfd, "run/" + nfc, "", false},
		{"renamed to another letter case", "run/F" + nfd, "run/f" + nfc, "", true},
		{"renamed to a name in ignore.txt", "run/F" + nfd, "run/f" + nfc, "/run/f" + nfd + "/\n", false},
		{"already renamed", "run/" + nfc, "run/" + nfd, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, tc.ignore)
			reportWorktrees(t, cfg, here, there, tc.worktree)
			peerWorktree(t, there, tc.worktree)
			writeTree(t, here, map[string]string{tc.plain + "/new.txt": "new"})
			if err := MarkNFDMigration(here); err != nil {
				t.Fatal(err)
			}
			before := readTree(t, filepath.Join(there, "run"))
			for _, r := range regularRuns {
				err := r.run(cfg)
				if r.name != "sync" && !NFDPathNormalized(tc.plain) {
					wantWords(t, r.name, err, "pending NFD", tc.plain, onThisMac, "dot peer sync")
					if err != nil && strings.Contains(err.Error(), "rename one of the two") {
						t.Errorf("compared a name before its rename: %v", err)
					}
				} else if tc.syncRefused {
					wantWords(t, r.name, err, fmt.Sprintf("%q", tc.worktree), "on this Mac", "rename one of the two")
				} else if err != nil {
					t.Errorf("%s: %v", r.name, err)
				}
			}
			wantTree(t, "the peer", readTree(t, filepath.Join(there, "run")), before)
		})
	}
}

// The rename to NFD leaves out what ignore.txt leaves out. Where a rule names the
// old spelling of a folder and its parent, the parent alone is renamed, the rule
// no longer matches, and the run carries the folder in a spelling that is half
// renamed. The run compares that spelling and not the one of a full rename (#858).
func TestPeerSyncComparesAHalfRenamedName(t *testing.T) {
	nfc, nfd := norm.NFC.String("é"), norm.NFD.String("é")
	worktree := "run/" + nfd + "/" + nfd
	cfg, here, there := peerPathsSandbox(t, "/run/"+nfc+"/"+nfc+"/\n")
	reportWorktrees(t, cfg, here, there, worktree)
	peerWorktree(t, there, worktree)
	writeTree(t, here, map[string]string{"run/" + nfc + "/" + nfc + "/new.txt": "new"})
	if err := MarkNFDMigration(here); err != nil {
		t.Fatal(err)
	}
	before := readTree(t, filepath.Join(there, "run"))
	localBefore := readTree(t, here)
	for _, r := range regularRuns[:2] {
		wantWords(t, r.name, r.run(cfg), "pending NFD", fmt.Sprintf("%q", "run/"+nfc), onThisMac, "dot peer sync")
		wantTree(t, "preview", readTree(t, here), localBefore)
	}
	sync := regularRuns[len(regularRuns)-1]
	wantWords(t, sync.name, sync.run(cfg), fmt.Sprintf("%q", "run/"+nfd+"/"+nfc), fmt.Sprintf("%q", worktree), "on this Mac", "rename one of the two")
	wantTree(t, "the peer", readTree(t, filepath.Join(there, "run")), before)
}

// What the rules leave out on the sender cannot reach the checkout, in whatever
// spelling, and stops nothing (#858).
func TestPeerRunGoesOnWhereNoPlainFolderMeetsAWorktree(t *testing.T) {
	t.Run("a worktree in two spellings", func(t *testing.T) {
		cfg, here, there := peerPathsSandbox(t, "")
		reportWorktrees(t, cfg, here, there, "run/feature")
		peerWorktree(t, here, "run/Feature")
		peerWorktree(t, there, "run/feature")
		for _, r := range regularRuns {
			if err := r.run(cfg); err != nil {
				t.Errorf("%s: %v", r.name, err)
			}
		}
	})
	t.Run("a plain folder in ignore.txt", func(t *testing.T) {
		cfg, here, there := peerPathsSandbox(t, "/run/feature/\n")
		peerWorktree(t, here, "run/Feature")
		writeTree(t, there, map[string]string{"run/feature/new.txt": "new"})
		for _, r := range regularRuns {
			if err := r.run(cfg); err != nil {
				t.Errorf("%s: %v", r.name, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(here, "run/Feature/new.txt")); err == nil {
			t.Error("the run wrote into the checkout")
		}
	})
}

// A fixed name in a spelling that a disk may keep as the usual one stops the
// regular run. The usual spelling is left out as before, and a name that is
// fixed at the root only is an ordinary one below it (#858).
func TestPeerRunRefusesAnotherSpellingOfAFixedName(t *testing.T) {
	for _, tc := range []struct{ path, spelled, fixed string }{
		{".dotﬁles/a", ".dotﬁles", ".dotfiles"},
		{".Sync-Conflicts/a", ".Sync-Conflicts", ".sync-conflicts"},
		{"inbox/GDrive/a", "inbox/GDrive", "inbox/gdrive"},
		{"repo/.GIT/config", "repo/.GIT", ".git"},
		{"repo/.claude/Worktrees/t/a", "repo/.claude/Worktrees", ".claude/worktrees"},
		{".dotfiles/a", "", ""},
		{"repo/.git/config", "", ""},
		{"repo/.claude/worktrees/t/a", "", ""},
		{"repo/.dotﬁles/a", "", ""},
		{"repo/inbox/GDrive/a", "", ""},
		{"repo/.Claude/settings.json", "", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			cfg, _, there := peerPathsSandbox(t, "")
			writeTree(t, there, map[string]string{tc.path: "a"})
			err := regularRuns[0].run(cfg)
			if tc.fixed != "" {
				wantWords(t, "diff", err, fmt.Sprintf("%q", tc.spelled), fmt.Sprintf("%q", tc.fixed), "on the other Mac", "rename")
			} else if err != nil {
				t.Error(err)
			}
		})
	}
}

// ruledWorktree is a worktree below run with a capital F, whose rule is size
// bytes long.
func ruledWorktree(t *testing.T, size int) string {
	t.Helper()
	rel := "run/F" + strings.Repeat("[", 254) + "/"
	left := size - len("/"+escapeRsyncPattern(rel))
	rel += strings.Repeat("[", left/2) + strings.Repeat("x", left%2)
	if got := len("/" + escapeRsyncPattern(rel)); got != size {
		t.Fatalf("the rule is %d bytes, want %d", got, size)
	}
	return rel
}

// The same for a named copy, which has no plan: it lists the named folder
// before the first transfer. The preview gives the refusal of the run (#858).
func TestPeerSyncPathsRefusesAPlainFolderInAnotherSpellingOfAWorktree(t *testing.T) {
	long, longest := ruledWorktree(t, rsyncRuleLimit-2), ruledWorktree(t, rsyncRuleLimit-1)
	for _, tc := range []struct{ name, worktree, plain string }{
		{"last part", "run/Feature", "run/feature"},
		{"part above", "run/deep/Feature", "run/Deep/Feature"},
		{"Unicode form", "run/" + norm.NFC.String("é"), "run/" + norm.NFD.String("é")},
		{"rule of 1022 bytes", long, strings.Replace(long, "F", "f", 1)},
		{"rule of 1023 bytes", longest, strings.Replace(longest, "F", "f", 1)},
		{"worktree in a folder that the copy leaves out", "run/node_modules/feature", "run/Node_Modules/feature"},
	} {
		for _, pull := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, pull %v", tc.name, pull), func(t *testing.T) {
				cfg, here, there := peerPathsSandbox(t, "/run/\n")
				receiver, sender, plainOn := here, there, "on the other Mac"
				if !pull {
					receiver, sender, plainOn = there, here, "on this Mac"
				}
				peerWorktree(t, receiver, tc.worktree)
				writeTree(t, sender, map[string]string{"run/a.txt": "a", tc.plain + "/new.txt": "new"})
				hereBefore, thereBefore := readTree(t, here), readTree(t, there)
				for _, dry := range []bool{true, false} {
					_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun, o.PullOnly, o.PushOnly = dry, pull, !pull }, "run")
					wantWords(t, fmt.Sprintf("dry run %v", dry), err, fmt.Sprintf("%q", tc.plain), fmt.Sprintf("%q", tc.worktree), plainOn, "rename one of the two", "ignore.txt", "worktrees.txt")
				}
				wantTree(t, "this Mac", readTree(t, here), hereBefore)
				wantTree(t, "the peer", readTree(t, there), thereBefore)
			})
		}
	}
}

// A folder that the copy leaves out and that cannot be checked for a worktree
// may hold one, so a plain folder in another spelling of it is refused too. An
// unchecked folder that no name meets stops nothing (#858).
func TestPeerSyncPathsRefusesAPlainFolderInAnotherSpellingOfAnUncheckedFolder(t *testing.T) {
	for _, tc := range []struct{ name, unchecked, plain string }{
		{"a closed .git file", "run/node_modules/feature", "run/Node_Modules/feature"},
		{"a closed folder", "run/node_modules", "run/Node_Modules"},
		{"no name meets it", "run/node_modules/feature", "run/other"},
	} {
		for _, pull := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, pull %v", tc.name, pull), func(t *testing.T) {
				if os.Geteuid() == 0 {
					t.Skip("root reads every folder")
				}
				cfg, here, there := peerPathsSandbox(t, "/run/\n")
				receiver, sender, plainOn, uncheckedOn := here, there, "on the other Mac", "on this Mac"
				if !pull {
					receiver, sender, plainOn, uncheckedOn = there, here, uncheckedOn, plainOn
				}
				peerWorktree(t, receiver, "run/node_modules/feature")
				writeTree(t, sender, map[string]string{tc.plain + "/new.txt": "new"})
				closed := filepath.Join(receiver, tc.unchecked)
				if tc.unchecked == "run/node_modules/feature" {
					closed = filepath.Join(closed, ".git")
				}
				before := readTree(t, receiver)
				if err := os.Chmod(closed, 0); err != nil {
					t.Fatal(err)
				}
				open := func() { _ = os.Chmod(closed, 0o755) }
				t.Cleanup(open)
				for _, dry := range []bool{true, false} {
					_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun, o.PullOnly, o.PushOnly = dry, pull, !pull }, "run")
					if tc.plain == "run/other" {
						if err != nil {
							t.Errorf("dry run %v: %v", dry, err)
						}
						continue
					}
					wantWords(t, fmt.Sprintf("dry run %v", dry), err, fmt.Sprintf("%q %s", tc.plain, plainOn), fmt.Sprintf("%q %s", tc.unchecked, uncheckedOn), "could not be checked for worktrees", "chmod u+r", "rename one of the two")
				}
				open()
				if tc.plain != "run/other" {
					wantTree(t, "the receiver", readTree(t, receiver), before)
				}
			})
		}
	}
}

// A named path at or inside another spelling of a known worktree is refused by
// its name alone, also where neither Mac has the worktree any more, and so is
// one of a folder that the other Mac could not check (#858).
func TestPeerSyncPathsRefusesANamedPathInAnotherSpellingOfAWorktree(t *testing.T) {
	for _, named := range []string{"run/feature", "run/feature/new.txt"} {
		cfg, here, there := peerPathsSandbox(t, "/run/\n")
		reportWorktrees(t, cfg, here, there, "run/Feature")
		writeTree(t, here, map[string]string{"run/feature/new.txt": "new"})
		wantNamedRefusal(t, cfg, here, there, named, `"run/feature" on this Mac`, `"run/Feature"`, "worktrees.txt")

		reportScan(t, cfg, here, there, "unscannedWorktreeDirs", "run/Feature")
		wantNamedRefusal(t, cfg, here, there, named, `"run/feature" on this Mac`, `"run/Feature" on the other Mac`, "could not be checked for worktrees")
	}
}

// The regular scan and the store know nothing about this checkout. A copy
// would create a second spelling beside it on a case-sensitive disk (#878).
func TestPeerSyncPathsHiddenWorktree(t *testing.T) {
	for _, tc := range []struct{ worktree, plain, suffix string }{
		{".worktrees/Topic", ".worktrees/topic", ""},
		{".worktrees/Topic", ".worktrees/topic", "/new.txt"},
		{"run/Parent/topic", "run/parent/topic", "/new.txt"},
		{"run/Équipe/topic", "run/" + norm.NFD.String("équipe") + "/topic", ""},
	} {
		for _, pull := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s%s/pull=%v", tc.plain, tc.suffix, pull), func(t *testing.T) {
				cfg, here, there := peerPathsSandbox(t, "/run/\n")
				sender, receiver, plainOn, worktreeOn := here, there, onThisMac, onOtherMac
				if pull {
					sender, receiver, plainOn, worktreeOn = there, here, worktreeOn, plainOn
				}
				peerWorktree(t, receiver, tc.worktree)
				writeTree(t, sender, map[string]string{tc.plain + "/new.txt": "new", "run/first.txt": "first"})
				before := readTree(t, receiver)
				for _, dry := range []bool{true, false} {
					_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) {
						o.DryRun, o.PushOnly, o.PullOnly = dry, !pull, pull
					}, "run/first.txt", tc.plain+tc.suffix)
					wantWords(t, fmt.Sprintf("dry run %v", dry), err, fmt.Sprintf("%q %s", tc.plain, plainOn),
						fmt.Sprintf("linked worktree %q %s", tc.worktree, worktreeOn), "rename")
				}
				wantTree(t, "receiver", readTree(t, receiver), before)
			})
		}
	}
}

func TestPeerSyncPathsHiddenWorktreeExactAndPlain(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	peerWorktree(t, here, ".worktrees/Topic")
	writeTree(t, here, map[string]string{"run/parent/topic/new.txt": "new"})
	writeTree(t, there, map[string]string{"run/Parent/topic/other.txt": "other"})
	want := carriedTree(t, there)
	want[".worktrees/Topic/w.txt"] = "worktree"
	if _, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true }, ".worktrees/Topic"); err != nil {
		t.Fatal(err)
	}
	wantTree(t, "exact worktree", carriedTree(t, there), want)
	_, lookupErr := os.Lstat(filepath.Join(there, "run/parent"))
	_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true }, "run/parent/topic")
	if lookupErr == nil {
		wantWords(t, "plain folder on a disk that folds case", err, "spelled another way")
	} else if err != nil || carriedTree(t, there)["run/parent/topic/new.txt"] != "new" {
		t.Errorf("plain folders should stay separate: %v", err)
	}
}

func TestPeerSyncPathsHiddenWorktreeUnchecked(t *testing.T) {
	for _, pull := range []bool{true, false} {
		cfg, here, there := peerPathsSandbox(t, "/run/\n")
		sender, receiver, on := here, there, onOtherMac
		if pull {
			sender, receiver, on = there, here, onThisMac
		}
		writeTree(t, sender, map[string]string{"run/parent/topic/new.txt": "new"})
		writeTree(t, receiver, map[string]string{"run/Parent/other.txt": "other"})
		if err := os.Symlink(".git", filepath.Join(receiver, "run/Parent/.git")); err != nil {
			t.Fatal(err)
		}
		before := readTree(t, receiver)
		_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly, o.PullOnly = !pull, pull }, "run/parent/topic")
		wantWords(t, "unreadable alternate", err, `"run/Parent" `+on, "run/parent", "repair that path")
		wantTree(t, "receiver", readTree(t, receiver), before)
	}
}

// The stored list keeps the entry of a worktree that is gone. A name in that
// spelling still meets the worktree that the other Mac has in another one (#858).
func TestPeerSyncPathsRefusesANamedPathInTheSpellingOfAStoredWorktree(t *testing.T) {
	for _, named := range []string{"run/feature", "run/feature/new.txt"} {
		cfg, here, there := peerPathsSandbox(t, "")
		if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, []string{"run/feature"}); err != nil {
			t.Fatal(err)
		}
		reportWorktrees(t, cfg, here, there, "run/Feature")
		writeTree(t, here, map[string]string{"run/feature/new.txt": "new"})
		wantNamedRefusal(t, cfg, here, there, named, `"run/feature" on this Mac`, `the linked worktree "run/Feature"`, "worktrees.txt")
	}
}

// Two worktrees under two spellings of one name are left out by the rules, and
// the rest of the named folder is copied, with --verbose too: what it adds to
// the output of the copy is not in the listing (#858).
func TestPeerSyncPathsCopiesBesideAWorktreeInTwoSpellings(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		cfg, here, there := peerPathsSandbox(t, "/run/\n")
		cfg.Verbose = verbose
		peerWorktree(t, here, "run/Feature")
		peerWorktree(t, there, "run/feature")
		writeTree(t, here, map[string]string{"run/a.txt": "a"})
		writeTree(t, there, map[string]string{"run/b.txt": "b"})
		for _, root := range []string{here, there} {
			if err := os.Symlink("a.txt", filepath.Join(root, "run/link")); err != nil {
				t.Fatal(err)
			}
		}
		for _, dry := range []bool{true, false} {
			res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = dry }, "run")
			if err != nil {
				t.Errorf("verbose %v, dry run %v: %v", verbose, dry, err)
			} else if got := fmt.Sprint(res.Pulled, res.Pushed); got != "[run/b.txt] [run/a.txt]" {
				t.Errorf("verbose %v, dry run %v: copied %s, want run/b.txt and run/a.txt", verbose, dry, got)
			}
		}
	}
}

// A record of the listing that is lost could be the plain folder that meets a
// worktree, so a damaged list stops the copy (#858).
func TestListedNamesRefusesADamagedList(t *testing.T) {
	list := "@@written cd+++++++++ run/\n@@written >f+++++++++ run/feature/new.txt\n@@written cL+++++++++ run/link\n"
	got, err := listedNames(list)
	if err != nil || fmt.Sprint(got) != "[run run/feature/new.txt]" {
		t.Errorf("listed %v, %v", got, err)
	}
	for _, damaged := range []string{
		"",
		list + "skipping non-regular file \"run/link\"\n",
		list + "@@written >f+++++++++\n",
		list + "@@written cd+++++++++ run/feat\nure/\n",
		list + "\n@@written cd+++++++++ run/Feature/\n",
		list + "@@written >f+++++++++ run/feat",
		list + "@@written >f+++++++++ \n",
		list + "@@written >f run/feature/new.txt\n",
		list + "@@written xL+++++++++ run/other-link\n",
	} {
		if got, err := listedNames(damaged); err == nil {
			t.Errorf("%q: listed %v, want an error", damaged, got)
		}
	}
}

// A named path compares its fixed names with the key that the disks need.
func TestPeerSyncPathsRefusesAFixedNameWithALigature(t *testing.T) {
	cfg, here, _ := peerPathsSandbox(t, "/.dotﬁles/\n")
	writeTree(t, here, map[string]string{".dotﬁles/a": "a"})
	_, err := syncPaths(t, cfg, nil, ".dotﬁles/a")
	wantWords(t, "named", err, "belongs to dot")
}

// The rules of a named copy for a fixed name match every spelling that the key
// folds to it, so the copy needs no listing for these names (#858). A letter
// that a later Unicode version folds into one of them fails here.
func TestPeerPathFixedExcludesMatchEverySpellingOfTheKey(t *testing.T) {
	var rules []excludePattern
	for _, arg := range peerPathFixedExcludes() {
		rules = append(rules, excludePattern{raw: strings.TrimPrefix(arg, "--exclude=")})
	}
	for _, isDir := range []bool{false, true} {
		for _, name := range append([]string{"inbox/GDrive"}, rootFixedNames...) {
			if !matchesAny(rules, name, isDir) || matchesAny(rules, "sub/"+name, isDir) {
				t.Errorf("want %q excluded only at the workspace root (isDir=%v)", name, isDir)
			}
		}
	}
	keys := map[string][]string{} // key, the letters that fold to it
	for r := rune(1); r < 0x20000; r++ {
		if r != '/' && !unicode.In(r, unicode.Han, unicode.Hangul, unicode.Cs) {
			if key := oneNameKey(string(r)); strings.Trim(key, "abcdefghijklmnopqrstuvwxyz.-") == "" && key != "" {
				keys[key] = append(keys[key], string(r))
			}
		}
	}
	if len(keys["fi"]) == 0 || len(keys["k"]) < 3 {
		t.Fatalf("the letters are not all there: %q", keys)
	}
	// Only inbox/gdrive can appear below a named folder at the root.
	// refusePeerPath checks every spelling of .dotfiles and .sync-conflicts
	// in the first part of the named path itself.
	for _, name := range append([]string{".git", "inbox/gdrive"}, worktreeRoots...) {
		for key, letters := range keys {
			for at := strings.Index(name, key); at >= 0 && at < len(name); {
				for _, letter := range letters {
					spelled := name[:at] + letter + name[at+len(key):]
					for _, isDir := range []bool{false, true} {
						if !matchesAny(rules, spelled, isDir) {
							t.Errorf("no rule leaves out %q, a spelling of %q (isDir=%v)", spelled, name, isDir)
						}
					}
				}
				next := strings.Index(name[at+1:], key)
				if next < 0 {
					break
				}
				at += 1 + next
			}
		}
	}
}

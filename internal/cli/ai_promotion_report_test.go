package cli

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aideploy"
)

func promotionReportCmd(asJSON bool) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Flags().Bool("json", asJSON, "")
	return cmd
}

// The error is all that is left of a lost report. It names a finished change
// with its ID, and never leads from a preview nobody saw to a confirmation.
func TestLostPromotionReportSaysWhatHappened(t *testing.T) {
	promotion := &aideploy.Promotion{ID: "promotion-1"}
	for _, tc := range []struct {
		name       string
		report     aideploy.PromotionReport
		err        error
		want, deny []string
	}{
		{"applied with an error", aideploy.PromotionReport{Outcome: "applied", Reason: "A check is unknown", Promotion: promotion}, errors.New("A check is unknown"),
			[]string{"applied promotion-1. A check is unknown", "dot ai gateway promotions", "same --home"}, nil},
		{"degraded", aideploy.PromotionReport{Outcome: "degraded", Reason: "A write failed", Promotion: promotion}, errors.New("A write failed"),
			[]string{"degraded promotion-1. A write failed", "dot ai gateway promotions", "same --home"}, nil},
		{"rolled back", aideploy.PromotionReport{Outcome: "rolled-back", Reason: "The decision stays current", Promotion: promotion}, nil,
			[]string{"rolled-back promotion-1. The decision stays current", "same --home"}, nil},
		{"preview", aideploy.PromotionReport{DryRun: true, Outcome: "dry-run", Reason: "Rollback checks passed. Use --confirm to undo", Promotion: promotion}, nil,
			[]string{"rollback preview completed and changed nothing", "rollback --dry-run"}, []string{"--confirm", "checks passed"}},
		{"refused preview", aideploy.PromotionReport{DryRun: true, Outcome: "refused", Reason: "drift", Promotion: promotion}, errors.New("drift"),
			[]string{"drift", "rollback --dry-run"}, []string{"--confirm", "completed"}},
	} {
		for _, asJSON := range []bool{false, true} {
			cmd := promotionReportCmd(asJSON)
			cmd.SetOut(fullDisk{})
			err := writePromotionReport(cmd, tc.report, tc.err)
			if ErrorExitCode(err) != 1 {
				t.Fatalf("%s: %v", tc.name, err)
			}
			for _, want := range append(tc.want, "cannot write promotion report") {
				if strings.Count(err.Error(), want) != 1 {
					t.Errorf("%s: want %q once in:\n%v", tc.name, want, err)
				}
			}
			for _, deny := range tc.deny {
				if strings.Contains(err.Error(), deny) {
					t.Errorf("%s: %q in:\n%v", tc.name, deny, err)
				}
			}
		}
	}
}

// A reader that closed the pipe ends the process by signal on the first write,
// before any error. The children have real standard streams to show it.
func TestClosedPipeDoesNotHideAReport(t *testing.T) {
	if args := os.Getenv("DOT_TEST_CLOSED_PIPE"); args != "" {
		adoptionNow = func() time.Time { return time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC) } // the date of the fixtures
		os.Args = append([]string{"dot"}, strings.Split(args, "\n")...)
		os.Exit(ReportError(os.Stderr, Execute("test", "test"))) // as cmd/dot ends
	}
	t.Setenv("COLUMNS", "") // the children must not wrap the messages below
	home, file := storedDecisionFixture(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	defer func() { _ = w.Close() }()
	promote := []string{"ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file}
	// run gives what the child wrote to the stream that is still read, and its
	// exit code. A child that a signal ended has the code -1.
	run := func(args []string, closeStdout bool) (string, int) {
		var open strings.Builder
		cmd := exec.Command(os.Args[0], "-test.run=^TestClosedPipeDoesNotHideAReport$")
		cmd.Env = append(os.Environ(), "DOT_TEST_CLOSED_PIPE="+strings.Join(args, "\n"))
		cmd.Stdout, cmd.Stderr = &open, w
		if closeStdout {
			cmd.Stdout, cmd.Stderr = w, &open
		}
		_ = cmd.Run()
		return open.String(), cmd.ProcessState.ExitCode()
	}
	for _, tc := range []struct {
		name, home, want, lost string
		code                   int // 2 is a usage error, which has no report on standard output
		args                   []string
	}{
		{"relative home, preview", ".", "must be an absolute path", "cannot write promotion report", 1, append(promote[:len(promote):len(promote)], "--dry-run", "--json")},
		{"relative home, confirmed", ".", "must be an absolute path", "cannot write promotion report", 1, append(promote[:len(promote):len(promote)], "--confirm", "x", "--json")},
		{"refused home", filepath.Join(home, "absent") + "/../x", "cannot use home", "cannot write the refusal report", 1, append(promote[:len(promote):len(promote)], "--dry-run", "--json")},
		{"promotion preview", home, "then repeat --dry-run", "cannot write promotion report", 1, append(promote[:len(promote):len(promote)], "--dry-run")},
		{"rollback preview", home, "Unknown promotion", "cannot write promotion report", 1, []string{"ai", "gateway", "rollback", "absent", "--dry-run"}},
		{"conversion", home, "cannot open the judgments CSV", "cannot write the model profile convert report", 1, []string{"ai", "models", "profiles", "convert", filepath.Join(home, "absent.csv"), "--id-suffix", "-x", "--json"}},
		{"empty home, import", "", "--home is empty", "", 2, []string{"ai", "models", "profiles", "import", file, "--json"}},
		{"empty home, set", "", "--home is empty", "", 2, []string{"ai", "models", "profiles", "set", "a", "--new-id", "b", "--json"}},
		{"empty home, convert", "", "--home is empty", "", 2, []string{"ai", "models", "profiles", "convert", file, "--id-suffix", "-x", "--json"}},
		// Cobra checks the arguments before any hook of the command runs.
		{"import without its file", home, "accepts 1 arg(s), received 0", "", 2, []string{"ai", "models", "profiles", "import", "--json"}},
		{"promote without its flags", home, `required flag(s) "decision", "deployment" not set`, "", 2, []string{"ai", "gateway", "promote", "--dry-run"}},
		{"rollback without an ID", home, "accepts 1 arg(s), received 0", "", 2, []string{"ai", "gateway", "rollback", "--dry-run"}},
		{"another command", home, "unknown flag: --absent", "", 2, []string{"status", "--absent"}},
		{"unknown command", home, `unknown command "absent"`, "", 2, []string{"absent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(tc.args[:len(tc.args):len(tc.args)], "--home="+tc.home)
			if got, code := run(args, true); code != tc.code || !strings.Contains(got, tc.want) || !strings.Contains(got, tc.lost) {
				t.Errorf("closed standard output: exit %d, want %q and %q in:\n%s", code, tc.want, tc.lost, got)
			}
			if got, code := run(args, false); code != tc.code || (got == "") != (tc.code == 2) {
				t.Errorf("closed standard error: exit %d\n%s", code, got)
			}
		})
	}
	// The rows above end in a refusal. A plan that completes has no error to
	// print, so a closed standard error costs nothing, and a closed standard
	// output is the only thing that went wrong.
	t.Run("completed plan", func(t *testing.T) {
		home, file := promoteFixtureCLI(t)
		args := []string{"ai", "gateway", "promote", "--decision", "coding-v1", "--deployment", file, "--dry-run", "--home=" + home}
		if got, code := run(args, false); code != 0 || !regexp.MustCompile(`(?m)^Fingerprint sha256:[a-f0-9]{64}$`).MatchString(got) {
			t.Errorf("closed standard error: exit %d\n%s", code, got)
		}
		got, code := run(args, true)
		if code != 1 || !strings.Contains(got, "promotion plan is ready") || !strings.Contains(got, "cannot write promotion report") {
			t.Errorf("closed standard output: exit %d\n%s", code, got)
		}
	})
}

// The other commands keep the default: the list of model requests that nobody
// can read ends adopt before it sends one.
func TestClosedPipeEndsAdoptBeforeItsRequests(t *testing.T) {
	if args := os.Getenv("DOT_TEST_ADOPT_PIPE"); args != "" {
		cmd := NewRootCmd("test", "test")
		cmd.SetArgs(strings.Split(args, "\n"))
		os.Exit(ErrorExitCode(cmd.Execute()))
	}
	t.Setenv("LAB_INFERENCE_KEY", adoptionKey)
	var requests atomic.Int32
	home, _ := adoptionGateway(t, `{"combos":[]}`, `{"models":[{"fullModel":"example/model-a-gpu0","provider":"example"}]}`, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"model":"example/model-a","choices":[{"finish_reason":"stop","message":{"content":"x"}}]}`)
	})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	defer func() { _ = w.Close() }()
	args := []string{"--home=" + home, "ai", "eval", "adopt", "coding-v1", "--deployment", "../../docs/examples/ai-decisions/deployment-send.json", "--send"}
	for _, closed := range []bool{true, false} {
		requests.Store(0)
		var stdout, stderr strings.Builder
		cmd := exec.Command(os.Args[0], "-test.run=^TestClosedPipeEndsAdoptBeforeItsRequests$")
		cmd.Env = append(os.Environ(), "DOT_TEST_ADOPT_PIPE="+strings.Join(args, "\n"))
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if closed {
			cmd.Stderr = w
		}
		_ = cmd.Run()
		if got := requests.Load(); (got == 0) != closed {
			t.Errorf("closed standard error %t: %d requests, exit %d\n%s%s", closed, got, cmd.ProcessState.ExitCode(), stdout.String(), stderr.String())
		}
	}
}

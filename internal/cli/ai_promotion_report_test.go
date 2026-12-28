package cli

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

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
			[]string{"rollback --dry-run"}, []string{"--confirm", "checks passed"}},
		{"refused preview", aideploy.PromotionReport{DryRun: true, Outcome: "refused", Reason: "drift", Promotion: promotion}, errors.New("drift"),
			[]string{"drift", "rollback --dry-run"}, []string{"--confirm"}},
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
// before any error. The child has a real standard output to show it.
func TestClosedPipeDoesNotHideAPromotion(t *testing.T) {
	if os.Getenv("DOT_TEST_CLOSED_PIPE") != "" {
		err := writePromotionReport(promotionReportCmd(true), aideploy.PromotionReport{Outcome: "applied", Promotion: &aideploy.Promotion{ID: "promotion-1"}}, nil)
		PrintError(os.Stderr, err)
		os.Exit(ErrorExitCode(err))
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	defer func() { _ = w.Close() }()
	var stderr strings.Builder
	cmd := exec.Command(os.Args[0], "-test.run=^TestClosedPipeDoesNotHideAPromotion$")
	cmd.Env = append(os.Environ(), "DOT_TEST_CLOSED_PIPE=1")
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 1 || !strings.Contains(stderr.String(), "applied promotion-1") {
		t.Errorf("%v\n%s", err, stderr.String())
	}
}

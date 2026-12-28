package aiprofiles

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The output is there, so the report must not say that the call was refused.
func TestConvertReportsTheOutputItWroteBesideALeftover(t *testing.T) {
	c := convertCatalog(t, Profile{ID: "lab-a", Model: "lab/model", Variant: convertVariant("gpu0")})
	csv := convertCSV(t, "name,task,fit,reason,date\nlab-a,review,suitable,ok,2026-01-03\n")
	dir := t.TempDir()
	if out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete_child", dir).CombinedOutput(); err != nil {
		t.Skipf("no access control lists here: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", dir).Run() })
	output := filepath.Join(dir, "converted.json")
	report, err := c.Convert(csv, "-converted", output, false)
	left, globErr := filepath.Glob(filepath.Join(dir, ".dot-eval-*"))
	if globErr != nil || len(left) != 1 {
		t.Fatalf("want one temporary file, got %v, %v", left, globErr)
	}
	if err == nil || !strings.Contains(err.Error(), "Delete "+filepath.Base(left[0])) || report.Reason != err.Error() {
		t.Errorf("the leftover is not named: %v, reason %q", err, report.Reason)
	}
	if report.Outcome != "converted" || report.Rows != 1 || report.Converted != 1 || len(report.Profiles) != 1 || report.Profiles[0].ID != "lab-a-converted" {
		t.Errorf("report %+v", report)
	}
	if _, err := os.Stat(output); err != nil {
		t.Error(err)
	}
}

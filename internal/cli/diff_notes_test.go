package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/module"
)

// planStubModule is a module whose Check and Apply are never called: the plan
// tests hand the print functions the results a Check would have returned.
type planStubModule struct{ name string }

func (m planStubModule) Name() string { return m.name }

func (m planStubModule) Check(context.Context, *module.RunContext) (*module.CheckResult, error) {
	return nil, nil
}

func (m planStubModule) Apply(context.Context, *module.RunContext) (*module.ApplyResult, error) {
	return nil, nil
}

// dot diff reads CheckAll, and its results carry the reports a module's Check
// owes the user beside its pending changes. A preview that prints only
// satisfaction and changes hides them, leaving the warnings to apply, which a
// user reading the preview never reaches.
func TestModulePlanPrintsCheckNotes(t *testing.T) {
	plan := &modulePlan{
		profile: "test",
		modules: []module.Module{planStubModule{"node"}, planStubModule{"shell"}},
		results: map[string]*module.CheckResult{
			"node": {
				Satisfied: true,
				Notes:     []string{"a bunfig dot does not own is left alone"},
			},
			"shell": {
				Changes: []module.Change{{Description: "write ~/.zshrc"}},
				Notes:   []string{"the login shell reads a setting dot cannot change"},
			},
		},
	}
	notes := []string{
		"a bunfig dot does not own is left alone",
		"the login shell reads a setting dot cannot change",
	}
	cases := map[string]func(*Printer, *modulePlan){
		"summary": printPlanSummary,
		"diff":    printPlanDiff,
	}
	for name, show := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			show(&Printer{Out: &out, Err: &out}, plan)
			printed := out.String()
			for _, note := range notes {
				if !strings.Contains(printed, note) {
					t.Errorf("dot diff (%s) does not print the check note %q:\n%s", name, note, printed)
				}
			}
		})
	}
}

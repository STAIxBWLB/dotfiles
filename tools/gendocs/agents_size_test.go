package main

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Byte budgets for the root AGENTS.md (#571). The root, including the blocks
// `ahub init` writes, stays within rootAgentsBudget; with a personal file of
// personalAgentsAllowance and the headers a client adds, the whole project
// instruction input stays within clientInstructionLimit (Codex's default
// project_doc_max_bytes). An exception needs the repository owner's review.
const (
	rootAgentsBudget        = 12000
	personalAgentsAllowance = 12 * 1024
	clientInstructionLimit  = 32 * 1024
)

// instructionInput models what a client concatenates: each file behind a source
// header naming its path, joined by a blank line. Paths are long synthetic ones,
// not a real home directory, so the result does not depend on this machine.
func instructionInput(personal, root []byte) []byte {
	header := func(p string) []byte {
		return []byte("# AGENTS.md instructions for " + p + "\n\n<INSTRUCTIONS>\n")
	}
	footer := []byte("\n</INSTRUCTIONS>")
	var b bytes.Buffer
	b.Write(header("/home/a-long-synthetic-user-name/.codex/AGENTS.md"))
	b.Write(personal)
	b.Write(footer)
	b.WriteString("\n\n")
	b.Write(header("/home/a-long-synthetic-user-name/workspace/a/long/synthetic/project/path/AGENTS.md"))
	b.Write(root)
	b.Write(footer)
	return b.Bytes()
}

// checkAgentsBytes reports the first byte limit a root AGENTS.md breaks.
func checkAgentsBytes(root []byte) error {
	return checkAgentsBytesWithin(root, rootAgentsBudget, clientInstructionLimit)
}

func checkAgentsBytesWithin(root []byte, budget, limit int) error {
	if len(root) > budget {
		return fmt.Errorf("AGENTS.md is %d B, over the %d B budget; shorten project prose or get an owner-approved exception", len(root), budget)
	}
	personal := bytes.Repeat([]byte("p"), personalAgentsAllowance)
	if n := len(instructionInput(personal, root)); n > limit {
		return fmt.Errorf("a %d B personal file plus AGENTS.md (%d B) and headers is %d B, over %d B; shorten AGENTS.md, or review personalAgentsAllowance with the owner", personalAgentsAllowance, len(root), n, limit)
	}
	return nil
}

func readAgentsTestFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", name))
	if err != nil {
		t.Fatalf("cannot read %s: %v. Restore the tracked file or check its read permissions, then rerun go test ./tools/gendocs/", name, err)
	}
	return data
}

func TestRootAgentsFitsItsByteBudget(t *testing.T) {
	root := readAgentsTestFile(t, "AGENTS.md")
	if err := checkAgentsBytes(root); err != nil {
		t.Fatal(err)
	}
}

// Match the decision job's effective environment, including step overrides.
func agentsTestInput(workflow []byte) (bool, error) {
	var wf struct {
		Env  map[string]string
		Jobs struct {
			Decision struct {
				Env   map[string]string
				Steps []struct {
					ID  string
					Env map[string]string
				}
			}
		}
	}
	if err := yaml.Unmarshal(workflow, &wf); err != nil {
		return false, err
	}
	for _, step := range wf.Jobs.Decision.Steps {
		if step.ID != "decide" {
			continue
		}
		env := make(map[string]string)
		maps.Copy(env, wf.Env)
		maps.Copy(env, wf.Jobs.Decision.Env)
		maps.Copy(env, step.Env)
		if env["TEST_INPUTS"] == "" {
			return false, fmt.Errorf("missing TEST_INPUTS in the decision job's decide step")
		}
		// Use the same extended regular expressions as relevant_files in
		// scripts/ci-decision.sh. An empty TEST_IGNORE disables subtraction.
		for _, key := range []string{"TEST_INPUTS", "TEST_IGNORE"} {
			if env[key] == "" {
				continue
			}
			args := []string{"-E", "-e", env[key]}
			if key == "TEST_IGNORE" {
				args[0] = "-vE"
			}
			cmd := exec.Command("grep", args...)
			cmd.Stdin = strings.NewReader("AGENTS.md\n")
			if out, err := cmd.CombinedOutput(); err != nil {
				if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 {
					return false, nil
				}
				return false, fmt.Errorf("grep %s: %w (%s)", key, err, out)
			}
		}
		return true, nil
	}
	return false, fmt.Errorf("missing decide step in the decision job")
}

// The budget check runs only when CI's decision step sees a test input, so a
// PR that changes only AGENTS.md must count as one.
func TestAgentsIsACITestInput(t *testing.T) {
	const name = ".github/workflows/test.yaml"
	ok, err := agentsTestInput(readAgentsTestFile(t, name))
	if err != nil {
		t.Fatalf("check the decision job in %s: %v", name, err)
	}
	if !ok {
		t.Fatalf("an AGENTS.md-only PR skips the budget check. Include AGENTS.md in TEST_INPUTS and keep it out of TEST_IGNORE in %s", name)
	}
}

func TestAgentsDecisionFilters(t *testing.T) {
	const workflow = `env: {%s}
jobs:
  decision:
    env: {%s}
    steps:
      - id: decide
        env: {%s}
`
	const include = `TEST_INPUTS: '^AGENTS\.md$'`
	const ignore = `TEST_IGNORE: '^AGENTS'`
	for _, tc := range []struct {
		name, workflowEnv, jobEnv, stepEnv string
		want                               bool
	}{
		{"step narrows inputs", include, ignore, "TEST_INPUTS: '^docs/', TEST_IGNORE: ''", false},
		{"step ignores root", include, "", include + ", " + ignore, false},
		{"step clears job ignore", include, ignore, include + ", TEST_IGNORE: ''", true},
		{"inherit job ignore", include, ignore, include, false},
		{"inherit workflow ignore", ignore, "", include, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Appendf(nil, workflow, tc.workflowEnv, tc.jobEnv, tc.stepEnv)
			got, err := agentsTestInput(data)
			if err != nil || got != tc.want {
				t.Errorf("agentsTestInput = %v, %v, want %v\n%s", got, err, tc.want, data)
			}
		})
	}
}

// Negative controls, each at its exact boundary: the root budget, and the
// combined limit with a root inside the budget.
func TestAgentsByteChecksDetectOversize(t *testing.T) {
	if checkAgentsBytes(bytes.Repeat([]byte("r"), rootAgentsBudget+1)) == nil {
		t.Fatal("a root one byte over rootAgentsBudget passed; check the root comparison in checkAgentsBytesWithin")
	}
	if err := checkAgentsBytes(bytes.Repeat([]byte("r"), rootAgentsBudget)); err != nil {
		t.Fatalf("a root at rootAgentsBudget was refused (%v); check the root comparison in checkAgentsBytesWithin", err)
	}
	root := bytes.Repeat([]byte("r"), 100)
	if checkAgentsBytesWithin(root, rootAgentsBudget, personalAgentsAllowance+len(root)) == nil {
		t.Fatal("combined input passed with no space for framing. Include source headers and separators in instructionInput")
	}
	total := len(instructionInput(bytes.Repeat([]byte("p"), personalAgentsAllowance), root))
	if err := checkAgentsBytesWithin(root, rootAgentsBudget, total); err != nil {
		t.Fatalf("combined input at the limit was refused (%v); check the combined comparison", err)
	}
	if checkAgentsBytesWithin(root, rootAgentsBudget, total-1) == nil {
		t.Fatal("combined input one byte over the limit passed; check the combined comparison and the headers in instructionInput")
	}
}

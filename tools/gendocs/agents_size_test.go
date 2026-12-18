package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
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

func TestRootAgentsFitsItsByteBudget(t *testing.T) {
	root, err := os.ReadFile(filepath.Join("..", "..", "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAgentsBytes(root); err != nil {
		t.Fatal(err)
	}
}

// The budget check runs only when CI's decision step sees a test input, so a
// PR that changes only AGENTS.md must count as one.
func TestAgentsIsACITestInput(t *testing.T) {
	wf, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "test.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*TEST_INPUTS: '([^']+)'`).FindSubmatch(wf)
	if m == nil {
		t.Fatal("no TEST_INPUTS in .github/workflows/test.yaml; the agents budget test needs a decision input that names AGENTS.md")
	}
	if !regexp.MustCompile(string(m[1])).MatchString("AGENTS.md") {
		t.Fatalf("TEST_INPUTS %s does not match AGENTS.md; add AGENTS\\.md$ so an AGENTS.md-only PR runs this check", m[1])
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
	total := len(instructionInput(bytes.Repeat([]byte("p"), personalAgentsAllowance), root))
	if err := checkAgentsBytesWithin(root, rootAgentsBudget, total); err != nil {
		t.Fatalf("combined input at the limit was refused (%v); check the combined comparison", err)
	}
	if checkAgentsBytesWithin(root, rootAgentsBudget, total-1) == nil {
		t.Fatal("combined input one byte over the limit passed; check the combined comparison and the headers in instructionInput")
	}
}

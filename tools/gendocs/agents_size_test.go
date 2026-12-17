package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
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
	if len(root) > rootAgentsBudget {
		return fmt.Errorf("AGENTS.md is %d B, over the %d B budget; shorten project prose or get an owner-approved exception", len(root), rootAgentsBudget)
	}
	personal := bytes.Repeat([]byte("p"), personalAgentsAllowance)
	if n := len(instructionInput(personal, root)); n > clientInstructionLimit {
		return fmt.Errorf("a %d B personal file plus AGENTS.md (%d B) and headers is %d B, over %d B", personalAgentsAllowance, len(root), n, clientInstructionLimit)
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

// Negative controls: an oversized root is refused, and so is a root of
// exactly the budget when the limit leaves no room for it.
func TestAgentsByteChecksDetectOversize(t *testing.T) {
	if checkAgentsBytes(bytes.Repeat([]byte("r"), rootAgentsBudget+1)) == nil {
		t.Fatal("an oversized root passed")
	}
	if checkAgentsBytes(bytes.Repeat([]byte("r"), rootAgentsBudget)) != nil {
		t.Fatal("a root at the budget was refused")
	}
	personal := bytes.Repeat([]byte("p"), personalAgentsAllowance)
	if n := len(instructionInput(personal, bytes.Repeat([]byte("r"), clientInstructionLimit-personalAgentsAllowance))); n <= clientInstructionLimit {
		t.Fatalf("combined input of %d B was not over %d B", n, clientInstructionLimit)
	}
}

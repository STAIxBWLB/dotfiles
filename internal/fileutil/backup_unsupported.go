//go:build !darwin && !linux

package fileutil

import (
	"fmt"
	"os"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

func backup(_ *exec.Runner, _ string, path string) error {
	return fmt.Errorf("backing up %q is unsupported on this platform", path)
}

func backupFrom(runner *exec.Runner, home, path string, _ *os.Root, _ func(string) ([]byte, error)) error {
	return backup(runner, home, path)
}

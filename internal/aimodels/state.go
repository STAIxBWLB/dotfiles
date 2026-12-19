package aimodels

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
)

type record struct {
	Observation
	Endpoint string `json:"endpoint"`
	Label    string `json:"label"`
	Location string `json:"location"`
}

// The last selected model detects configuration switches even when the
// agent has previously used both aliases. Each alias keeps its own result.
type state struct {
	Version int                          `json:"version"`
	Last    map[string]string            `json:"last"`
	Records map[string]map[string]record `json:"records"`
	History []Change                     `json:"history"`
}

func loadState(path string) (state, error) {
	var s state
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return state{Version: 1, Last: map[string]string{}, Records: map[string]map[string]record{}, History: []Change{}}, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return s, fmt.Errorf("cannot open model state %s. Check that it is a readable regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return s, fmt.Errorf("read model state %s: %w. Check read permissions and retry", path, err)
	}
	if json.Unmarshal(data, &s) != nil || s.Version != 1 || s.Last == nil || s.Records == nil {
		return s, fmt.Errorf("invalid or unsupported model state %s. Restore the file or move it aside before probing again", path)
	}
	return s, nil
}

func (s *state) remember(row Agent, changes []Change) {
	if s.Records[row.Agent] == nil {
		s.Records[row.Agent] = map[string]record{}
	}
	s.Last[row.Agent] = row.ConfiguredModel
	s.Records[row.Agent][row.ConfiguredModel] = record{row.Observation, row.Endpoint, row.Label, row.Location}
	s.History = append(s.History, changes...)
	if len(s.History) > 50 {
		s.History = s.History[len(s.History)-50:]
	}
}

func saveState(path string, s state) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode model state: %w. Check the observation timestamps", err)
	}
	runner := dotexec.NewRunner(false, slog.Default())
	if err := runner.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create model state directory: %w. Check write permissions under %s", err, filepath.Dir(path))
	}
	if err := runner.WriteFileAtomic(path, append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("save model state %s: %w. Check the file and directory permissions", path, err)
	}
	return nil
}

package aigateway

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

type Event struct {
	Time       time.Time `json:"time"`
	Action     string    `json:"action"`
	State      string    `json:"state"`
	ExitStatus int       `json:"exit_status"`
}

func (m *Manager) recordEvent(ctx context.Context, state hostState, action string, result error) error {
	event := Event{Time: time.Now().UTC(), Action: action, State: m.serviceStatus(ctx)}
	if result != nil {
		event.ExitStatus = 1
	}
	events := append(state.Events, event)
	const keep = 100
	state.Events = events[max(0, len(events)-keep):]
	return errors.Join(result, m.writeServiceState(state))
}

// Logs returns dot's lifecycle events. App output belongs to the managed
// process or journal and is never passed through this interface.
func (m *Manager) Logs(name string) ([]Event, []string, error) {
	state, err := m.readState()
	if err != nil {
		return nil, nil, err
	}
	if !state.RunsHere || state.Gateway != name {
		return nil, nil, errors.New("gateway is not enrolled on this host. Run dot ai gateway setup first")
	}
	var events []Event
	for _, event := range state.Events {
		switch event.Action {
		case "setup", "install", "start", "stop", "restart":
		default:
			continue
		}
		switch event.State {
		case "running", "stopped", "inactive", "failed", "activating", "deactivating", "unavailable":
		default:
			continue
		}
		events = append(events, event)
	}
	if m.platform == "darwin" {
		stdout, stderr := m.logFiles()
		return events, []string{filepath.Clean(stdout), filepath.Clean(stderr)}, nil
	}
	return events, []string{"journalctl --user -u " + unitName}, nil
}

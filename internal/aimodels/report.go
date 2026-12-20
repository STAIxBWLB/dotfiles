// Package aimodels compares configured model routes with observations from
// explicitly requested, one-token chat completions.
package aimodels

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

const DefaultTimeout = 20 * time.Second

type Options struct {
	Home         string
	ExplicitHome bool
	LocationFile string
	Probe        bool
	History      bool
	Timeout      time.Duration
}

// Observation contains only the model and routing metadata. Never serialize
// a Target, which can contain credentials and a private base URL.
type Observation struct {
	ResolvedModel string    `json:"resolved_model"`
	GatewayModel  string    `json:"gateway_model"`
	Provider      string    `json:"provider"`
	ObservedAt    time.Time `json:"observed_at,omitzero"`
}

type Agent struct {
	Agent           string `json:"agent"`
	Endpoint        string `json:"endpoint"`
	ConfiguredModel string `json:"configured_model"`
	Label           string `json:"label"`
	Observation
	ObservedEndpoint string `json:"observed_endpoint"`
	AgeSeconds       int64  `json:"age_seconds"`
	Location         string `json:"location"`
	Status           string `json:"status"`
	LabelMismatch    bool   `json:"label_mismatch"`
	HTTPStatus       int    `json:"http_status,omitempty"`
	KeyHint          string `json:"-"`
}

type Change struct {
	Agent string    `json:"agent"`
	Field string    `json:"field"`
	Was   string    `json:"was"`
	Now   string    `json:"now"`
	At    time.Time `json:"at"`
}

type Report struct {
	Schema              string   `json:"schema"`
	Agents              []Agent  `json:"agents"`
	Changes             []Change `json:"changes"`
	History             []Change `json:"history,omitempty"`
	Warning             string   `json:"-"`
	MissingLocationFile string   `json:"-"`
}

func readLocations(file string) (map[string]string, string) {
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil, ""
	}
	if err != nil {
		return nil, fmt.Sprintf("cannot read %s. Check read permissions to show locations", file)
	}
	var doc struct {
		Locations map[string]string `yaml:"locations"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if decoder.Decode(&doc) != nil || doc.Locations == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Sprintf("invalid location map %s. Set locations to a mapping of provider IDs, model IDs or servers to labels", file)
	}
	return doc.Locations, ""
}

func (a Agent) location(locations map[string]string) string {
	if locations == nil {
		return ""
	}
	for _, id := range []string{a.Provider, a.ResolvedModel, a.Endpoint} {
		if label := locations[id]; id != "" && label != "" {
			return label
		}
	}
	return "unmapped"
}

// Only names of key sources may reach a report. Never include a literal,
// command text or the contents of a referenced file.
func (k KeySource) missingHint(cause error) string {
	switch {
	case k.File != "" && errors.Is(cause, errAgentFileTooLarge):
		return k.File + ": " + errAgentFileTooLarge.Error()
	case k.File != "":
		return "Check that " + k.File + " is a readable regular file containing the key."
	case k.Env != "" && k.DotEnv != "":
		return "Check the environment variable " + k.Env + " or its entry in " + k.DotEnv + "."
	case k.Env != "":
		return "Set the environment variable " + k.Env + " and retry with --probe."
	default:
		return "Check the key source in the agent configuration and retry with --probe."
	}
}

// Lock the directory containing models.json. Atomic replacement changes the
// file's inode, while the directory is stable across all writers. Closing
// this descriptor releases the lock, including on process exit.
func lockModelState(ctx context.Context, file string) (func(), error) {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create model state directory %s: %w. Check parent directory permissions", dir, err)
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open model state directory %s: %w. Check directory read permissions", dir, err)
	}
	closeDir := func() { _ = f.Close() }
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return closeDir, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			closeDir()
			return nil, fmt.Errorf("lock model state in %s: %w. Check filesystem lock support and permissions", dir, err)
		}
		select {
		case <-ctx.Done():
			closeDir()
			return nil, fmt.Errorf("waiting for the model state lock in %s: %w. Let the other probe finish and retry", dir, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Inspect compares each target with the last successful probe. Reading or
// failing to probe must never advance that baseline.
func Inspect(ctx context.Context, targets []Target, opts Options) (Report, error) {
	started := time.Now()
	report := Report{Schema: "dot.ai.models/v1", Agents: []Agent{}, Changes: []Change{}}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultTimeout
	}
	stateFile := filepath.Join(opts.Home, ".local", "share", "dotfiles", "ai", "models.json")
	s, err := loadState(stateFile)
	if err != nil {
		return report, err
	}
	if opts.LocationFile == "" {
		opts.LocationFile = filepath.Join(opts.Home, ".config", "dotfiles", "ai-locations.yaml")
	}
	locations, warning := readLocations(opts.LocationFile)
	report.Warning = warning
	if locations == nil && warning == "" {
		report.MissingLocationFile = opts.LocationFile
	}
	initial := s
	// Check the original state before sending a billable request, but never
	// keep a writer lock across the network or commit that initial snapshot.
	var results []probeResult
	save := false
	if opts.Probe {
		probes := newProbeCache()
		if opts.ExplicitHome {
			probes.commandHome = opts.Home
		}
		results = make([]probeResult, len(targets))
		for i, t := range targets {
			results[i] = probes.run(ctx, t, opts.Timeout)
			save = save || results[i].failure == nil
		}
	}
	if save {
		release, err := lockModelState(ctx, stateFile)
		if err != nil {
			return report, err
		}
		defer release()
		// Compare and append only after reloading, so changes another run
		// committed during our requests appear in both the report and history.
		s, err = loadState(stateFile)
		if err != nil {
			return report, err
		}
	}
	for i, t := range targets {
		cached := s.Records[t.Agent][t.Model]
		row := Agent{
			Agent: t.Agent, ConfiguredModel: t.Model, Label: t.Label,
			Observation: cached.Observation, ObservedEndpoint: cached.Endpoint,
		}
		if base := parseBaseURL(t.BaseURL); base != nil {
			row.Endpoint = base.Scheme + "://" + base.Host
		}
		fresh := false
		if opts.Probe {
			res := results[i]
			if res.failure != nil {
				row.Status = res.failure.status
				row.HTTPStatus = res.failure.code
				row.KeyHint = res.keyHint
			} else {
				row.Observation = res.Observation
				row.ObservedEndpoint = row.Endpoint
				fresh = true
			}
		}
		row.Location = row.location(locations)
		if !row.ObservedAt.IsZero() {
			row.AgeSeconds = max(0, int64(time.Since(row.ObservedAt).Seconds()))
			row.LabelMismatch = row.ResolvedModel != "" && row.Label != "" &&
				!strings.Contains(strings.ToLower(row.Label), strings.ToLower(path.Base(row.ResolvedModel)))
		}
		// A concurrent probe can refresh this alias or switch the agent
		// to another one. In either case compare our sample against the
		// original baseline so we don't report a switch back.
		baseline := s
		newer := func(model string, since time.Time) bool {
			at := s.Records[t.Agent][model].ObservedAt
			return at.After(since) && at.After(initial.Records[t.Agent][model].ObservedAt)
		}
		selected := s.Last[t.Agent]
		superseded := fresh && newer(t.Model, row.ObservedAt)
		// Our alias was chosen before requests started. A different alias
		// observed since then can supersede it even during our request.
		// An earlier observation that merely committed late cannot.
		since := row.ObservedAt
		if selected != initial.Last[t.Agent] {
			since = started
		}
		keepSelection := fresh && selected != t.Model && newer(selected, since)
		if superseded || keepSelection {
			baseline = initial
		}
		changes := baseline.compare(row, fresh)
		if row.Status == "" && !opts.Probe && t.keyCommand != nil {
			// The pi key comes from a command, which runs only with --probe.
			row.Status = "key-command"
		}
		if row.Status == "" {
			switch {
			case len(changes) > 0:
				row.Status = "changed"
			case row.ObservedAt.IsZero():
				row.Status = "not-probed"
			case row.LabelMismatch:
				row.Status = "label-mismatch"
			default:
				row.Status = "ok"
			}
		}
		report.Agents = append(report.Agents, row)
		report.Changes = append(report.Changes, changes...)
		if fresh && !superseded {
			if keepSelection {
				// The concurrent run recorded the switch. Keep this
				// alias's observation and its backend changes in history.
				changes = slices.DeleteFunc(changes, func(c Change) bool {
					return c.Field == "configured_model"
				})
				s.remember(row, changes)
				s.Last[t.Agent] = selected
			} else {
				s.remember(row, changes)
			}
		}
	}
	if opts.History {
		report.History = s.History
	}
	if save {
		err = saveState(stateFile, s)
	}
	return report, err
}

func (s state) compare(row Agent, fresh bool) []Change {
	previous, ok := s.Last[row.Agent]
	if !ok {
		return nil
	}
	last := s.Records[row.Agent][previous]
	var changes []Change
	now := time.Now().UTC()
	add := func(field, was, current string) {
		if was != current {
			changes = append(changes, Change{row.Agent, field, was, current, now})
		}
	}
	add("endpoint", last.Endpoint, row.Endpoint)
	add("configured_model", previous, row.ConfiguredModel)
	if fresh {
		add("resolved_model", last.ResolvedModel, row.ResolvedModel)
		add("provider", last.Provider, row.Provider)
	}
	if (fresh || previous == row.ConfiguredModel) && last.Location != "" && row.Location != "" {
		add("location", last.Location, row.Location)
	}
	return changes
}

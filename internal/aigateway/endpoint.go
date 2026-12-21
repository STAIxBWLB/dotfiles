package aigateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

const (
	endpointFile   = stateDir + "/endpoint.json"
	endpointSchema = "dot.ai.gateway.endpoint/v1"
)

type EndpointRecord struct {
	Schema    string    `json:"schema"`
	Gateway   string    `json:"gateway"`
	URLs      []string  `json:"urls"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ResolveGateway preserves explicit selection and uses the host choice before
// the synced default.
func (m *Manager) ResolveGateway(settings config.GatewaysConfig, requested string) (Target, error) {
	if requested == "" {
		state, err := m.readState()
		if err != nil {
			return Target{}, err
		}
		return resolveGatewayChoice(settings, state.Use)
	}
	name, entry, err := settings.Resolve(requested)
	return Target{Name: name, Entry: entry}, err
}

func resolveGatewayChoice(settings config.GatewaysConfig, choice string) (Target, error) {
	if _, exists := settings.Entries[choice]; choice != "" && !exists {
		return Target{}, fmt.Errorf("host gateway choice %q is no longer in ai.gateways. Run dot ai gateway use <name> with a configured name, or pass --gateway for a single command", choice)
	}
	name, entry, err := settings.Resolve(choice)
	return Target{Name: name, Entry: entry}, err
}

func gatewayURLs(entry config.GatewayConfig) []string {
	return append([]string{entry.URL}, entry.AltURLs...)
}

// inferenceURL is the inference base planEndpoint publishes for a configured
// URL: the URL with a single trailing /v1.
func inferenceURL(configured string) string {
	return strings.TrimSuffix(strings.TrimRight(configured, "/"), "/v1") + "/v1"
}

// memberURLs are the URLs an agent may name for g: the configured URL, the
// published inference URL and the alternates.
func memberURLs(g config.GatewayConfig) []string {
	urls := gatewayURLs(g)
	if g.URL != "" {
		urls = append(urls, inferenceURL(g.URL))
	}
	return urls
}

func planEndpoint(settings config.GatewaysConfig, target Target) (EndpointRecord, error) {
	record := EndpointRecord{Schema: endpointSchema, Gateway: target.Name}
	entries := []config.GatewayConfig{target.Entry}
	for _, name := range settings.Fallback {
		if name == target.Name {
			continue
		}
		if name == "" {
			return EndpointRecord{}, errors.New("empty gateway fallback. List configured names in ai.gateways.fallback")
		}
		_, entry, err := settings.Resolve(name)
		if err != nil {
			return EndpointRecord{}, err
		}
		entries = append(entries, entry)
	}
	for _, entry := range entries {
		// Keep the configured URL for exact-match edits. Publish the
		// inference base with a single trailing /v1 for consumers.
		primary := inferenceURL(entry.URL)
		for _, value := range append([]string{primary}, entry.AltURLs...) {
			if err := config.ValidateGatewayEndpointURL(value); err != nil {
				return EndpointRecord{}, err
			}
			if !slices.Contains(record.URLs, value) {
				record.URLs = append(record.URLs, value)
			}
		}
	}
	return record, nil
}

// PlanEndpointRefresh checks the effective machine choice without publishing.
// Explicit operations can proceed without publishing when the choice is absent or stale.
func (m *Manager) PlanEndpointRefresh(settings config.GatewaysConfig, explicit bool) (EndpointRecord, error) {
	state, err := m.readState()
	if err != nil {
		return EndpointRecord{}, err
	}
	if state.Use == "" && settings.Default == "" {
		return EndpointRecord{}, nil
	}
	if _, exists := settings.Entries[state.Use]; explicit && state.Use != "" && !exists {
		return EndpointRecord{}, nil
	}
	target, err := resolveGatewayChoice(settings, state.Use)
	if err != nil {
		return EndpointRecord{}, err
	}
	return planEndpoint(settings, target)
}

func (m *Manager) ReadEndpoint() (EndpointRecord, error) {
	hint := errors.New("cannot read a valid gateway endpoint record. Run dot ai gateway endpoint --write")
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return EndpointRecord{}, hint
	}
	defer root.Close()
	info, err := root.Lstat(endpointFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 64<<10 {
		return EndpointRecord{}, hint
	}
	data, err := fileutil.ReadHomeFile(root, filepath.Join(m.home, endpointFile))
	var record EndpointRecord
	if err != nil || json.Unmarshal(data, &record) != nil || record.Schema != endpointSchema ||
		!config.ValidGatewayName(record.Gateway) || record.UpdatedAt.IsZero() || len(record.URLs) == 0 {
		return EndpointRecord{}, hint
	}
	for _, value := range record.URLs {
		if config.ValidateGatewayEndpointURL(value) != nil {
			return EndpointRecord{}, hint
		}
	}
	return record, nil
}

func (m *Manager) RefreshEndpoint(ctx context.Context, settings config.GatewaysConfig) (EndpointRecord, error) {
	release, err := m.acquireSelection(ctx)
	if err != nil {
		return EndpointRecord{}, err
	}
	defer release()
	record, err := m.PlanEndpointRefresh(settings, false)
	if err != nil {
		return EndpointRecord{}, err
	}
	if record.Gateway == "" {
		return EndpointRecord{}, errors.New("no gateway is in use. Run dot ai gateway use or set ai.gateways.default")
	}
	return m.writeEndpoint(record)
}

// SetupWithEndpoint publishes the machine choice after successful enrollment.
func (m *Manager) SetupWithEndpoint(ctx context.Context, settings config.GatewaysConfig, target Target, listen string, allowDowngrade bool) (string, error) {
	record, err := m.PlanEndpointRefresh(settings, true)
	if err != nil {
		return "", err
	}
	note, err := m.Setup(ctx, target.Name, target.Entry, listen, allowDowngrade)
	if err == nil && record.Gateway != "" {
		_, err = m.RefreshEndpoint(ctx, settings)
	}
	return note, err
}

func (m *Manager) writeEndpoint(record EndpointRecord) (EndpointRecord, error) {
	record.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return EndpointRecord{}, err
	}
	if err := m.replaceGatewayRecord(endpointFile, append(data, '\n')); err != nil {
		return EndpointRecord{}, fmt.Errorf("cannot write gateway endpoint.json. Check the gateway state directory and rerun dot ai gateway endpoint --write: %w", err)
	}
	return record, nil
}

// Publish dot-owned records from a private sibling temporary file.
func (m *Manager) replaceGatewayRecord(path string, data []byte) error {
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return err
	}
	defer root.Close()
	parent := filepath.Dir(path)
	if err := root.MkdirAll(parent, 0700); err != nil {
		return err
	}
	info, err := root.Lstat(parent)
	if err != nil || !info.IsDir() {
		return errors.New("gateway state directory is not a regular directory")
	}
	dir, err := root.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Chmod(".", 0700); err != nil {
		return err
	}
	name := filepath.Base(path)
	target, err := dir.Lstat(name)
	if err == nil && !target.Mode().IsRegular() || err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("gateway record is not a regular file")
	}
	temp := ".record-" + rand.Text()
	file, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Remove(temp) }()
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Chmod(0600), file.Sync(), file.Close()); err != nil {
		return err
	}
	return dir.Rename(temp, name)
}

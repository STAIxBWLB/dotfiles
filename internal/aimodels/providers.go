package aimodels

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
)

type ProviderReference struct {
	File  string `json:"file"`
	Field string `json:"field"`
	Value string `json:"value"`
}

type ProviderPluginMatch struct {
	File             string `json:"file"`
	Lines            []int  `json:"lines"`
	UnscannedSymlink bool   `json:"unscanned_symlink,omitempty"`
}

type ProviderModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ProviderRow struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Files       []string              `json:"files"`
	Server      string                `json:"server"`
	Models      []ProviderModel       `json:"models"`
	References  []ProviderReference   `json:"references"`
	LocationKey string                `json:"location_key"`
	Location    string                `json:"location"`
	Plugins     []ProviderPluginMatch `json:"plugins"`
}

type ProviderReport struct {
	Schema    string        `json:"schema"`
	Providers []ProviderRow `json:"providers"`
	Warnings  []error       `json:"-"`
}

type ProviderRename struct {
	Old, New string
	Name     *string
	DryRun   bool
}

type ProviderChange struct {
	ProviderReference
	After string
}

type ProviderFileChange struct {
	File, Backup string
}

type ProviderRenameResult struct {
	Changes        []ProviderChange
	Files          []ProviderFileChange
	Plugins        []ProviderPluginMatch
	Warnings       []error
	AlreadyRenamed bool
}

func openCodeProviderInventory(opts Options, getenv func(string) string) (string, []openCodeLayer, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	dir, err := opencodeConfigDir(opts.Home, getenv)
	if err != nil {
		return "", nil, err
	}
	var layers []openCodeLayer
	for _, name := range opencodeConfigFiles {
		path := filepath.Join(dir, name)
		data, present, err := readAgentFile(path)
		if err != nil {
			return "", nil, err
		}
		if !present {
			continue
		}
		layer, err := readOpenCodeLayer(path, data)
		if err != nil {
			return "", nil, err
		}
		layers = append(layers, layer)
	}
	return dir, layers, nil
}

func providerLocationFile(opts Options) string {
	if opts.LocationFile != "" {
		return opts.LocationFile
	}
	return filepath.Join(opts.Home, ".config", "dotfiles", "ai-locations.yaml")
}

func ShowOpenCodeProviders(opts Options, getenv func(string) string, provider string) (ProviderReport, error) {
	report := ProviderReport{Schema: "dot.ai.models.providers/v1", Providers: []ProviderRow{}}
	dir, layers, err := openCodeProviderInventory(opts, getenv)
	if err != nil {
		return report, err
	}
	locations, warning := readLocations(providerLocationFile(opts))
	if warning != "" {
		report.Warnings = append(report.Warnings, errors.New(warning))
	}
	merged := opencodeSettings{Provider: map[string]opencodeProvider{}}
	endpoints := map[string]string{}
	headers := map[string]map[string]string{}
	definitions := map[string][]string{}
	for _, layer := range layers {
		mergeOpencode(&merged, opencodeSettings{Provider: layer.providers, Model: layer.model}, layer.path, endpoints, headers)
		for id := range layer.providers {
			definitions[id] = append(definitions[id], layer.path)
		}
	}
	if provider != "" && len(definitions[provider]) == 0 {
		return report, fmt.Errorf("OpenCode provider %q is absent. Use providers show opencode to list the configured IDs", provider)
	}
	// Only the selected route has an identifiable cached observation.
	// Other providers can match a server label but have no gateway ID.
	activeID, _, _ := strings.Cut(merged.Model, "/")
	var observation Observation
	if locations != nil {
		if targets := opencodeTarget(merged, endpoints, headers, opts.Home); len(targets) > 0 {
			cache, err := loadState(modelStateFile(opts.Home))
			if err != nil {
				report.Warnings = append(report.Warnings, err)
			} else {
				observation = cache.Records["opencode"][targets[0].Model].Observation
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(merged.Provider)) {
		if provider != "" && provider != id {
			continue
		}
		settings := merged.Provider[id]
		row := ProviderRow{
			ID: id, Name: nameValue(settings.Name), Files: definitions[id],
			Models: []ProviderModel{}, References: []ProviderReference{}, Plugins: []ProviderPluginMatch{},
		}
		if base := parseBaseURL(settings.Options.BaseURL); base != nil {
			row.Server = base.Scheme + "://" + base.Host
		}
		for _, key := range slices.Sorted(maps.Keys(settings.Models)) {
			model := settings.Models[key]
			modelID := model.ID
			if modelID == "" {
				modelID = key
			}
			row.Models = append(row.Models, ProviderModel{ID: modelID, Name: nameValue(model.Name)})
		}
		for _, layer := range layers {
			for _, ref := range layer.references {
				if _, ok := ref.renamed(id, id); ref.model && ok {
					row.References = append(row.References, ref.report(layer.path))
				}
			}
		}
		if locations != nil {
			route := Agent{Endpoint: row.Server}
			if id == activeID {
				route.Observation = observation
			}
			row.Location, row.LocationKey = locations.match(route, fieldLocation)
		}
		report.Providers = append(report.Providers, row)
	}
	ids := make([]string, len(report.Providers))
	for i, row := range report.Providers {
		ids[i] = row.ID
	}
	matches, warnings := scanOpenCodePlugins(dir, ids)
	report.Warnings = append(report.Warnings, warnings...)
	for i, row := range report.Providers {
		report.Providers[i].Plugins = append(row.Plugins, matches[row.ID]...)
	}
	return report, nil
}

func (r openCodeReference) renamed(old, new string) (string, bool) {
	if r.model {
		suffix, ok := strings.CutPrefix(r.value, old+"/")
		return new + "/" + suffix, ok
	}
	return new, r.value == old
}

func (r openCodeReference) report(path string) ProviderReference {
	return ProviderReference{File: path, Field: configPointer(r.path), Value: r.value}
}

func scanOpenCodePlugins(dir string, ids []string) (map[string][]ProviderPluginMatch, []error) {
	matches := map[string][]ProviderPluginMatch{}
	if len(ids) == 0 {
		return matches, nil
	}
	var warnings []error
	warn := func(path string) {
		warnings = append(warnings, fmt.Errorf("cannot scan OpenCode plugin path %s. Check its readability and search it by hand", path))
	}
	for _, subdir := range []string{"plugin", "plugins"} {
		root := filepath.Join(dir, subdir)
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if !errors.Is(walkErr, os.ErrNotExist) {
					warn(path)
				}
				return nil
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				for _, id := range ids {
					matches[id] = append(matches[id], ProviderPluginMatch{File: path, Lines: []int{}, UnscannedSymlink: true})
				}
				return nil
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			data, _, err := readAgentFile(path)
			if err != nil {
				warn(path)
				return nil
			}
			if bytes.IndexByte(data, 0) >= 0 {
				return nil
			}
			lines := map[string][]int{}
			number := 0
			for line := range bytes.SplitSeq(data, []byte{'\n'}) {
				number++
				for _, id := range ids {
					if id != "" && bytes.Contains(line, []byte(id)) {
						lines[id] = append(lines[id], number)
					}
				}
			}
			for id, positions := range lines {
				matches[id] = append(matches[id], ProviderPluginMatch{File: path, Lines: positions})
			}
			return nil
		})
	}
	return matches, warnings
}

type providerConfigEdit struct {
	path, target  string
	before, after []byte
}

func RenameOpenCodeProvider(ctx context.Context, opts Options, getenv func(string) string, edit ProviderRename) (ProviderRenameResult, error) {
	var result ProviderRenameResult
	if strings.TrimSpace(edit.Old) == "" || strings.TrimSpace(edit.New) == "" || strings.Contains(edit.New, "/") {
		return result, fmt.Errorf("invalid provider ID. Supply the old ID and a nonempty new ID without '/'")
	}
	dir, layers, err := openCodeProviderInventory(opts, getenv)
	if err != nil {
		return result, err
	}
	var definitions []string
	exists := false
	for _, layer := range layers {
		if _, found := layer.providers[edit.Old]; found {
			definitions = append(definitions, layer.path)
		}
		if _, found := layer.providers[edit.New]; found {
			exists = true
		}
	}
	switch {
	case len(definitions) == 0 && exists:
		result.AlreadyRenamed = true
	case len(definitions) == 0:
		return result, fmt.Errorf("OpenCode provider %q is absent. Use providers show opencode to find the current ID", edit.Old)
	case exists:
		return result, fmt.Errorf("OpenCode provider %q already exists. Choose an unused ID and retry", edit.New)
	case len(definitions) > 1:
		return result, fmt.Errorf("OpenCode provider %q is defined in %s. Consolidate it into one file and retry", edit.Old, strings.Join(definitions, ", "))
	}
	matches, warnings := scanOpenCodePlugins(dir, []string{edit.Old})
	result.Plugins, result.Warnings = matches[edit.Old], warnings
	if result.AlreadyRenamed {
		return result, nil
	}
	var files []providerConfigEdit
	for _, layer := range layers {
		var patches []configPatch
		if layer.path == definitions[0] {
			path := []string{"provider", edit.Old}
			entry := layer.tree.children["provider"].children[edit.Old]
			patches = append(patches, configPatch{entry.keySpan, jsonConfigString(edit.New)})
			result.Changes = append(result.Changes, renamedProviderValue(layer.path, path, edit.Old, edit.New))
			if edit.Name != nil {
				patches = append(patches, jsonFieldPatch(entry, "name", *edit.Name))
				result.Changes = append(result.Changes, renamedProviderValue(layer.path, append(path, "name"), nameValue(layer.providers[edit.Old].Name), *edit.Name))
			}
		}
		for _, ref := range layer.references {
			if next, ok := ref.renamed(edit.Old, edit.New); ok {
				patches = append(patches, configPatch{ref.node.configSpan, jsonConfigString(next)})
				result.Changes = append(result.Changes, ProviderChange{ref.report(layer.path), next})
			}
		}
		if len(patches) == 0 {
			continue
		}
		after, err := applyConfigPatches(layer.data, patches)
		if err != nil {
			return result, configNameError(layer.path, err)
		}
		if _, err := readOpenCodeLayer(layer.path, after); err != nil {
			return result, err
		}
		target, err := configWriteTarget(layer.path)
		if err != nil {
			return result, err
		}
		files = append(files, providerConfigEdit{path: layer.path, target: target, before: layer.data, after: after})
	}
	if err := validateProviderTargets(files); err != nil {
		return result, err
	}
	if edit.DryRun {
		return result, nil
	}
	verify := func() error { return verifyProviderSnapshot(dir, layers) }
	result.Files, err = writeProviderConfigs(ctx, files, verify)
	return result, err
}

func verifyProviderSnapshot(dir string, layers []openCodeLayer) error {
	// A file we're not editing can still acquire a second definition or
	// a new reference after discovery.
	for _, name := range opencodeConfigFiles {
		path := filepath.Join(dir, name)
		data, present, err := readAgentFile(path)
		i := slices.IndexFunc(layers, func(layer openCodeLayer) bool { return layer.path == path })
		if err != nil || present != (i >= 0) || (present && !bytes.Equal(data, layers[i].data)) {
			return configChanged(path)
		}
	}
	return nil
}

func validateProviderTargets(files []providerConfigEdit) error {
	targets := map[string]bool{}
	for _, file := range files {
		target, err := configWriteTarget(file.path)
		if err != nil {
			return err
		}
		if target != file.target {
			return configChanged(file.path)
		}
		if targets[target] {
			return fmt.Errorf("more than one config path points to %s. Give each config file a separate target and retry", target)
		}
		targets[target] = true
	}
	return nil
}

func renamedProviderValue(file string, path []string, before, after string) ProviderChange {
	return ProviderChange{ProviderReference{File: file, Field: configPointer(path), Value: before}, after}
}

func configChanged(path string) error {
	return fmt.Errorf("config %s changed since discovery. Review the new file and retry", path)
}

func writeProviderConfigs(ctx context.Context, files []providerConfigEdit, verify func() error) ([]ProviderFileChange, error) {
	dirs := map[string]string{}
	for _, file := range files {
		dirs[filepath.Dir(file.target)] = file.target
	}
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		release, err := lockModelDirectory(ctx, dirs[dir], "provider rename")
		if err != nil {
			return nil, err
		}
		defer release()
	}
	if err := verify(); err != nil {
		return nil, err
	}
	if err := validateProviderTargets(files); err != nil {
		return nil, err
	}
	runner := dotexec.NewRunner(false, slog.New(slog.DiscardHandler))
	return replaceProviderConfigs(files, runner.WriteFileAtomic)
}

func replaceProviderConfigs(files []providerConfigEdit, write func(string, []byte, fs.FileMode) error) ([]ProviderFileChange, error) {
	// Create every backup before replacing any file. This makes even a
	// backup creation failure leave all the original files intact.
	var receipt []ProviderFileChange
	cleanupBackups := func() {
		for _, file := range receipt {
			_ = os.Remove(file.Backup)
		}
	}
	for _, file := range files {
		backup, err := backupConfig(file.target, file.before)
		if err != nil {
			cleanupBackups()
			return nil, err
		}
		receipt = append(receipt, ProviderFileChange{File: file.path, Backup: backup})
	}
	for i, file := range files {
		if err := write(file.target, file.after, 0600); err != nil {
			var rollback error
			for j := i - 1; j >= 0; j-- {
				updated := files[j]
				current, present, readErr := readAgentFile(updated.target)
				if readErr != nil || !present || !bytes.Equal(current, updated.after) ||
					write(updated.target, updated.before, 0600) != nil {
					rollback = errors.Join(rollback, fmt.Errorf("cannot restore %s. Review backup %s", updated.target, receipt[j].Backup))
				}
			}
			if rollback == nil {
				cleanupBackups()
			}
			return nil, errors.Join(configSaveError(file.target, err), rollback)
		}
	}
	return receipt, nil
}

package aimodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"gopkg.in/yaml.v3"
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

type ProviderMarkdownMatch struct {
	File             string `json:"file"`
	Field            string `json:"field,omitempty"`
	UnscannedSymlink bool   `json:"unscanned_symlink,omitempty"`
}

type ProviderModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ProviderRow struct {
	ID          string                  `json:"id"`
	Name        string                  `json:"name"`
	Files       []string                `json:"files"`
	Server      string                  `json:"server"`
	Models      []ProviderModel         `json:"models"`
	References  []ProviderReference     `json:"references"`
	LocationKey string                  `json:"location_key"`
	Location    string                  `json:"location"`
	Plugins     []ProviderPluginMatch   `json:"plugins"`
	Markdown    []ProviderMarkdownMatch `json:"markdown,omitempty"`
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
	Markdown       []ProviderMarkdownMatch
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
	plugins, warnings := scanOpenCodePlugins(dir, ids)
	markdown, markdownWarnings := scanOpenCodeMarkdown(dir, ids)
	report.Warnings = append(report.Warnings, warnings...)
	report.Warnings = append(report.Warnings, markdownWarnings...)
	for i, row := range report.Providers {
		report.Providers[i].Plugins = append(row.Plugins, plugins[row.ID]...)
		report.Providers[i].Markdown = markdown[row.ID]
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
	warnings := walkOpenCodeProviderFiles(dir, "plugin", []string{"plugin", "plugins"}, nil, func(path string, data []byte, symlink bool) error {
		if symlink {
			for _, id := range ids {
				matches[id] = append(matches[id], ProviderPluginMatch{File: path, Lines: []int{}, UnscannedSymlink: true})
			}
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
	return matches, warnings
}

func scanOpenCodeMarkdown(dir string, ids []string) (map[string][]ProviderMarkdownMatch, []error) {
	return scanOpenCodeMarkdownForPlatform(dir, ids, runtime.GOOS)
}

func scanOpenCodeMarkdownForPlatform(dir string, ids []string, platform string) (map[string][]ProviderMarkdownMatch, []error) {
	matches := map[string][]ProviderMarkdownMatch{}
	if len(ids) == 0 {
		return matches, nil
	}
	// OpenCode uses node-glob's platform default for case matching.
	include := func(path string) bool {
		ext := filepath.Ext(path)
		if platform == "darwin" || platform == "windows" {
			return strings.EqualFold(ext, ".md")
		}
		return ext == ".md"
	}
	warnings := walkOpenCodeProviderFiles(dir, "Markdown", []string{"agent", "agents", "command", "commands"}, include, func(path string, data []byte, symlink bool) error {
		if symlink {
			for _, id := range ids {
				matches[id] = append(matches[id], ProviderMarkdownMatch{File: path, UnscannedSymlink: true})
			}
			return nil
		}
		model, err := openCodeMarkdownModel(data)
		if err != nil {
			return fmt.Errorf("cannot parse OpenCode frontmatter in %s. Check its frontmatter syntax and model field by hand", path)
		}
		provider, name, ok := strings.Cut(model, "/")
		if ok && provider != "" && name != "" && slices.Contains(ids, provider) {
			matches[provider] = append(matches[provider], ProviderMarkdownMatch{File: path, Field: "model"})
		}
		return nil
	})
	return matches, warnings
}

func walkOpenCodeProviderFiles(dir, kind string, subdirs []string, include func(string) bool, visit func(string, []byte, bool) error) []error {
	var warnings []error
	warn := func(path string) {
		warnings = append(warnings, fmt.Errorf("cannot scan OpenCode %s path %s. Check its readability and search it by hand", kind, path))
	}
	for _, subdir := range subdirs {
		root := filepath.Join(dir, subdir)
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if !errors.Is(walkErr, os.ErrNotExist) {
					warn(path)
				}
				return nil
			}
			symlink := entry.Type()&fs.ModeSymlink != 0
			if include != nil && !include(path) {
				if !symlink {
					return nil
				}
				if path != root {
					// Check only the target type. WalkDir never enters the link.
					info, err := os.Stat(path)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						warn(path)
					}
					if err != nil || !info.IsDir() {
						return nil
					}
				}
			}
			var data []byte
			if !symlink {
				if !entry.Type().IsRegular() {
					return nil
				}
				var err error
				data, _, err = readAgentFile(path)
				if err != nil {
					warn(path)
					return nil
				}
			}
			if err := visit(path, data, symlink); err != nil {
				warnings = append(warnings, err)
			}
			return nil
		})
	}
	return warnings
}

// Parse only the leading frontmatter block. An indented delimiter inside a YAML
// scalar belongs to that scalar, and delimiters in the body are irrelevant.
func openCodeMarkdownModel(data []byte) (string, error) {
	newline := []byte{'\n'}
	delimiter := []byte("---")
	line, header, ok := bytes.Cut(bytes.TrimPrefix(data, utf8BOM), newline)
	tag, opening := bytes.CutPrefix(line, delimiter)
	if !ok || !opening {
		return "", nil
	}
	language := string(bytes.TrimSpace(tag))
	if language != "" && language != "json" && !strings.EqualFold(language, "yaml") && !strings.EqualFold(language, "yml") {
		return "", nil
	}
	// gray-matter 4.0.3 closes at a newline followed by the delimiter prefix,
	// or at EOF. bytes.Cut above already consumed the first newline.
	// https://github.com/jonschlinkert/gray-matter/blob/e54a33b394e14a1808b88f939507f374552906e4/index.js#L54-L103
	if bytes.HasPrefix(header, delimiter) {
		return "", nil
	}
	header, _, _ = bytes.Cut(header, []byte("\n---"))
	if openCodeFrontmatterEmpty(header) {
		return "", nil
	}
	if language == "json" {
		// JSON object keys are case-sensitive and only a string model counts.
		var document map[string]json.RawMessage
		if err := json.Unmarshal(header, &document); err != nil {
			return "", err
		}
		var model string
		if err := json.Unmarshal(document["model"], &model); err != nil {
			return "", nil
		}
		return model, nil
	}
	var document struct {
		Model any `yaml:"model"`
	}
	if err := yaml.Unmarshal(header, &document); err != nil {
		return "", err
	}
	model, _ := document.Model.(string)
	return model, nil
}

// gray-matter ignores whole-line comments for the empty check and passes the
// original block to the parser when there is data.
func openCodeFrontmatterEmpty(header []byte) bool {
	for line := range bytes.SplitSeq(header, []byte("\n")) {
		line = bytes.TrimLeftFunc(line, unicode.IsSpace)
		if len(line) == 0 || (len(line) > 1 && line[0] == '#') {
			continue
		}
		return false
	}
	return true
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
	ids := []string{edit.Old}
	plugins, warnings := scanOpenCodePlugins(dir, ids)
	markdown, markdownWarnings := scanOpenCodeMarkdown(dir, ids)
	result.Plugins, result.Markdown = plugins[edit.Old], markdown[edit.Old]
	result.Warnings = append(warnings, markdownWarnings...)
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

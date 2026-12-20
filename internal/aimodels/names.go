package aimodels

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/pelletier/go-toml/v2"
)

const (
	nameOK        = "ok"
	nameMismatch  = "name-mismatch"
	nameMissing   = "no-name"
	nameUnmanaged = "not-managed"
)

// NameRow identifies the actual configured entry and the map key that
// supplied its wanted value. Credentials and routes are not part of this type.
type NameRow struct {
	Agent       string `json:"agent"`
	Scope       string `json:"scope"`
	Configured  string `json:"configured"`
	Current     string `json:"current_name"`
	Wanted      string `json:"wanted_name"`
	Status      string `json:"status"`
	MatchedKey  string `json:"matched_key"`
	SourceFile  string `json:"source_file"`
	SourceField string `json:"source_field"`
}

func (r NameRow) NeedsChange() bool { return r.Status == nameMismatch || r.Status == nameMissing }

type NameReport struct {
	Schema   string    `json:"schema"`
	Rows     []NameRow `json:"rows"`
	Warnings []error   `json:"-"`
}

type NameFileChange struct {
	File, Backup string
	Rows         []NameRow
}

type NameApplyResult struct {
	Files    []NameFileChange
	Refusals []error
}

type nameConfigFile struct {
	path    string
	dialect configDialect
	data    []byte
	refusal error
}

type nameEntry struct {
	row     NameRow
	file    *nameConfigFile
	path    []string
	baseURL string
}

func (f *nameConfigFile) entry(agent, scope, id string, name *string, path ...string) nameEntry {
	return nameEntry{
		row: NameRow{
			Agent: agent, Scope: scope, Configured: id, Current: nameValue(name),
			SourceFile: f.path, SourceField: configPointer(append(slices.Clone(path), fieldName)),
		},
		file: f, path: path,
	}
}

func nameValue(name *string) string {
	if name == nil {
		return ""
	}
	return *name
}

func configNameError(file string, reason error) error {
	return fmt.Errorf("cannot edit %s: %w. Check the config syntax and entry, then retry", file, reason)
}

func openNameConfig(path string, dialect configDialect) (*nameConfigFile, error) {
	data, present, err := readAgentFile(path)
	if err != nil || !present {
		return nil, err
	}
	return &nameConfigFile{path: path, dialect: dialect, data: data}, nil
}

func namesInventory(home string, getenv func(string) string) ([]nameEntry, []error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var entries []nameEntry
	var warnings []error
	for _, agent := range []struct {
		variable, relative, filename string
		dialect                      configDialect
		read                         func(*nameConfigFile) ([]nameEntry, error)
	}{
		{"QWEN_HOME", ".qwen", "settings.json", qwenJSON, qwenNameEntries},
		{"PI_CODING_AGENT_DIR", ".pi/agent", "models.json", piConfigJSON, piNameEntries},
		{"JCODE_HOME", ".jcode", "config.toml", jcodeTOML, jcodeNameEntries},
	} {
		dir, err := agentHome(getenv(agent.variable), agent.variable, home, filepath.Join(home, agent.relative))
		if err != nil {
			warnings = append(warnings, err)
			continue
		}
		file, err := openNameConfig(filepath.Join(dir, agent.filename), agent.dialect)
		if err == nil && file != nil {
			var found []nameEntry
			found, err = agent.read(file)
			entries = append(entries, found...)
		}
		if err != nil {
			warnings = append(warnings, err)
		}
	}
	found, layerWarnings := opencodeNameEntries(home, getenv)
	return append(entries, found...), append(warnings, layerWarnings...)
}

func readNameJSON(file *nameConfigFile, out any) error {
	doc, err := configJSONDocument(file.data, file.dialect)
	if err != nil || json.Unmarshal(doc, out) != nil {
		return configNameError(file.path, errConfigSyntax)
	}
	return nil
}

func qwenNameEntries(file *nameConfigFile) ([]nameEntry, error) {
	var conf qwenSettings
	if err := readNameJSON(file, &conf); err != nil {
		return nil, err
	}
	var out []nameEntry
	for _, family := range conf.ModelProviders.families {
		var entries []qwenProvider
		if json.Unmarshal(conf.ModelProviders.raw[family], &entries) != nil {
			continue
		}
		for i, model := range entries {
			if model.ID == "" {
				continue
			}
			row := file.entry("qwen", "model", model.ID, &model.Name, "modelProviders", family, strconv.Itoa(i))
			row.baseURL = conf.endpoint(model.BaseURL)
			out = append(out, row)
		}
	}
	return out, nil
}

func piNameEntries(file *nameConfigFile) ([]nameEntry, error) {
	var conf piModels
	if err := readNameJSON(file, &conf); err != nil {
		return nil, err
	}
	var out []nameEntry
	add := func(row nameEntry, name *string) {
		if file.refusal == nil && name != nil && *name == "" {
			file.refusal = fmt.Errorf("cannot edit %s: %s has an empty name. Set the name or delete the field by hand, then retry",
				file.path, row.row.SourceField)
		}
		out = append(out, row)
	}
	for _, id := range slices.Sorted(maps.Keys(conf.Providers)) {
		provider := conf.Providers[id]
		add(file.entry("pi", "provider", id, provider.Name, "providers", id), provider.Name)
		for i, model := range provider.Models {
			if model.ID == "" {
				return nil, configNameError(file.path, errConfigEntry)
			}
			row := file.entry("pi", "model", model.ID, model.Name, "providers", id, "models", strconv.Itoa(i))
			row.baseURL = model.BaseURL
			if row.baseURL == "" {
				row.baseURL = provider.BaseURL
			}
			add(row, model.Name)
		}
	}
	return out, nil
}

func jcodeNameEntries(file *nameConfigFile) ([]nameEntry, error) {
	var conf struct {
		Providers map[string]struct {
			BaseURL string `toml:"base_url"`
			Models  []struct {
				ID   string  `toml:"id"`
				Name *string `toml:"name"`
			} `toml:"models"`
		} `toml:"providers"`
	}
	if toml.Unmarshal(file.data, &conf) != nil {
		return nil, configNameError(file.path, errConfigSyntax)
	}
	var out []nameEntry
	for _, id := range slices.Sorted(maps.Keys(conf.Providers)) {
		provider := conf.Providers[id]
		for i, model := range provider.Models {
			if model.ID == "" {
				continue
			}
			row := file.entry("jcode", "model", model.ID, model.Name, "providers", id, "models", strconv.Itoa(i))
			row.baseURL = provider.BaseURL
			out = append(out, row)
		}
	}
	return out, nil
}

func opencodeNameEntries(home string, getenv func(string) string) ([]nameEntry, []error) {
	dir, err := opencodeConfigDir(home, getenv)
	if err != nil {
		return nil, []error{err}
	}
	entries := map[string]nameEntry{}
	named := map[string]bool{}
	endpoints := map[string]string{}
	type modelKey struct{ provider, key string }
	configured := map[modelKey]string{}
	merge := func(row nameEntry, name *string) {
		key := row.row.SourceField
		// If no layer has a name, write into the highest-precedence
		// existing entry. Later layers without name do not erase a winner.
		if name != nil || !named[key] {
			entries[key] = row
			named[key] = name != nil
		}
	}
	var warnings []error
	for _, name := range opencodeConfigFiles {
		file, err := openNameConfig(filepath.Join(dir, name), openCodeJSONC)
		if err != nil {
			warnings = append(warnings, err)
			continue
		}
		if file == nil {
			continue
		}
		var layer opencodeSettings
		if err := readNameJSON(file, &layer); err != nil {
			warnings = append(warnings, err)
			continue
		}
		for id, provider := range layer.Provider {
			if provider.Options.BaseURL != "" {
				endpoints[id] = provider.Options.BaseURL
			}
			merge(file.entry("opencode", "provider", id, provider.Name, "provider", id), provider.Name)
			for key, model := range provider.Models {
				if model.ID != "" {
					configured[modelKey{id, key}] = model.ID
				}
				merge(file.entry("opencode", "model", key, model.Name, "provider", id, "models", key), model.Name)
			}
		}
	}
	out := make([]nameEntry, 0, len(entries))
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[key]
		id := entry.path[1]
		entry.baseURL = endpoints[id]
		if entry.row.Scope == "model" {
			if model := configured[modelKey{id, entry.path[3]}]; model != "" {
				entry.row.Configured = model
			}
		}
		out = append(out, entry)
	}
	return out, warnings
}

func planNames(opts Options, getenv func(string) string) ([]nameEntry, []error, error) {
	if opts.LocationFile == "" {
		opts.LocationFile = filepath.Join(opts.Home, ".config", "dotfiles", "ai-locations.yaml")
	}
	locations, warning := readLocations(opts.LocationFile)
	s, err := loadState(modelStateFile(opts.Home))
	if err != nil {
		return nil, nil, err
	}
	entries, warnings := namesInventory(opts.Home, getenv)
	if warning != "" {
		err = fmt.Errorf("%s", warning)
	}
	for i := range entries {
		entry := &entries[i]
		row := &entry.row
		match := Agent{ConfiguredModel: row.Configured, Observation: Observation{Provider: row.Configured}}
		field := fieldProviderName
		if row.Scope == "model" {
			field = fieldName
			cached := s.Records[row.Agent][row.Configured]
			if base := parseBaseURL(entry.baseURL); base != nil && cached.Endpoint == base.Scheme+"://"+base.Host {
				match.ResolvedModel = cached.ResolvedModel
			}
		}
		if locations != nil {
			row.Wanted, row.MatchedKey = locations.match(match, field)
		}
		switch {
		case row.Wanted == "":
			row.Status = nameUnmanaged
		case row.Current == "":
			row.Status = nameMissing
		case row.Current == row.Wanted:
			row.Status = nameOK
		default:
			row.Status = nameMismatch
		}
	}
	return entries, warnings, err
}

func ModelNames(opts Options, getenv func(string) string) (NameReport, error) {
	entries, warnings, err := planNames(opts, getenv)
	report := NameReport{Schema: "dot.ai.models.names/v1", Rows: []NameRow{}, Warnings: warnings}
	for _, entry := range entries {
		if entry.row.Scope == "model" || entry.row.Status != nameUnmanaged {
			report.Rows = append(report.Rows, entry.row)
		}
	}
	return report, err
}

func ApplyNames(ctx context.Context, opts Options, getenv func(string) string, dryRun bool) (NameApplyResult, error) {
	entries, warnings, err := planNames(opts, getenv)
	result := NameApplyResult{Refusals: warnings}
	if err != nil {
		return result, err
	}
	type filePlan struct {
		file  *nameConfigFile
		rows  []NameRow
		edits []configValueEdit
	}
	files := map[string]*filePlan{}
	for _, entry := range entries {
		file := entry.file
		if !entry.row.NeedsChange() && file.refusal == nil {
			continue
		}
		plan := files[file.path]
		if plan == nil {
			plan = &filePlan{file: file}
			files[file.path] = plan
		}
		if entry.row.NeedsChange() {
			plan.rows = append(plan.rows, entry.row)
			plan.edits = append(plan.edits, configValueEdit{entry.path, fieldName, entry.row.Wanted})
		}
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		plan := files[path]
		if plan.file.refusal != nil {
			result.Refusals = append(result.Refusals, plan.file.refusal)
			continue
		}
		change, err := applyNameFile(ctx, plan.file, plan.rows, plan.edits, dryRun)
		if err != nil {
			result.Refusals = append(result.Refusals, err)
			continue
		}
		result.Files = append(result.Files, change)
	}
	return result, nil
}

func applyNameFile(ctx context.Context, file *nameConfigFile, rows []NameRow, edits []configValueEdit, dryRun bool) (NameFileChange, error) {
	change := NameFileChange{File: file.path, Rows: rows}
	target, err := configWriteTarget(file.path)
	if err != nil {
		return change, err
	}
	newData, err := patchConfigValues(file.data, file.dialect, edits)
	if err != nil {
		return change, configNameError(file.path, err)
	}
	if dryRun {
		return change, nil
	}
	change.Backup, err = writeConfigPatch(ctx, file.path, target, file.data, newData)
	return change, err
}

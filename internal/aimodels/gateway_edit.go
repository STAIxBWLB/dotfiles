package aimodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"
)

// GatewayEditRequest names the references a migration can change.
type GatewayEditRequest struct {
	Action, Old, New     string
	Location, Name       string
	LocationKeys         []string
	Gateway, GatewayFile string
}

// GatewayField identifies a planned edit or a key reference to check. Values
// are kept private in the in-memory edit, even for fields that are not keys.
type GatewayField struct {
	File, Field  string
	KeyReference bool
}

type GatewayEditPlan struct {
	ModelLocation            string
	Fields                   []GatewayField
	files                    []providerConfigEdit
	newMap                   *locationMap
	newMapFile, newMapTarget string
}

type GatewayFileChange struct {
	File, Backup string
}

type gatewayConfigReader struct {
	path    string
	data    []byte
	dialect configDialect
	request GatewayEditRequest
	edits   []configValueEdit
	keys    []GatewayField
}

func PlanGatewayEdits(ctx context.Context, opts Options, getenv func(string) string, request GatewayEditRequest) (GatewayEditPlan, error) {
	var plan GatewayEditPlan
	if err := ctx.Err(); err != nil {
		return plan, err
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if request.Action == "move" {
		if err := plan.gatewayURL(request); err != nil {
			return plan, err
		}
	}
	if request.Action != "replace-server" {
		files := []struct {
			variable, fallback, name string
			dialect                  configDialect
		}{
			{"QWEN_HOME", ".qwen", "settings.json", qwenJSON},
			{"PI_CODING_AGENT_DIR", ".pi/agent", "settings.json", piConfigJSON},
			{"PI_CODING_AGENT_DIR", ".pi/agent", "models.json", piConfigJSON},
			{"JCODE_HOME", ".jcode", "config.toml", jcodeTOML},
		}
		for _, item := range files {
			if request.Action == "move" && item.variable == "PI_CODING_AGENT_DIR" && item.name == "settings.json" {
				continue
			}
			dir, err := agentHome(getenv(item.variable), item.variable, opts.Home, filepath.Join(opts.Home, item.fallback))
			if err != nil {
				return plan, err
			}
			path := filepath.Join(dir, item.name)
			data, present, err := readAgentFile(path)
			if err != nil {
				return plan, err
			}
			if !present {
				continue
			}
			reader := gatewayConfigReader{path: path, data: data, dialect: item.dialect, request: request}
			if err := reader.plan(&plan); err != nil {
				return plan, err
			}
		}
		if err := plan.openCode(opts, getenv, request); err != nil {
			return plan, err
		}
	}
	if err := plan.locations(opts.LocationFile, request); err != nil {
		return plan, err
	}
	return plan, validateProviderTargets(plan.files)
}

func (r *gatewayConfigReader) plan(plan *GatewayEditPlan) error {
	var root map[string]any
	if r.dialect == jcodeTOML {
		if toml.Unmarshal(r.data, &root) != nil {
			return configNameError(r.path, errConfigSyntax)
		}
	} else {
		doc, err := configJSONDocument(r.data, r.dialect)
		if err != nil || json.Unmarshal(doc, &root) != nil || root == nil {
			return configNameError(r.path, errConfigSyntax)
		}
	}
	model := r.request.Action == "replace-model"
	switch r.dialect {
	case qwenJSON:
		main := gatewayObject(root["model"])
		if model {
			r.match(main, []string{"model"}, "name")
		} else if r.match(main, []string{"model"}, "baseUrl") {
			r.key(gatewayObject(gatewayObject(root["security"])["auth"]), []string{"security", "auth"}, "apiKey", "envKey")
		}
		for family, entries := range mapsByKey(gatewayObject(root["modelProviders"])) {
			for i, entry := range gatewayArray(entries) {
				row := gatewayObject(entry)
				path := []string{"modelProviders", family, strconv.Itoa(i)}
				if model {
					r.match(row, path, "id")
				} else if r.match(row, path, "baseUrl") {
					r.key(row, path, "apiKey", "envKey")
				}
			}
		}
	case piConfigJSON:
		if filepath.Base(r.path) == "settings.json" {
			r.match(root, nil, "defaultModel")
		} else {
			for provider, value := range mapsByKey(gatewayObject(root["providers"])) {
				entry := gatewayObject(value)
				path := []string{"providers", provider}
				changed := !model && r.match(entry, path, "baseUrl")
				for i, row := range gatewayArray(entry["models"]) {
					field := "baseUrl"
					if model {
						field = "id"
					}
					changed = r.match(gatewayObject(row), append(slices.Clone(path), "models", strconv.Itoa(i)), field) || changed
				}
				if !model && changed {
					r.key(entry, path, "apiKey")
				}
			}
		}
	case jcodeTOML:
		if model {
			r.match(gatewayObject(root["provider"]), []string{"provider"}, "default_model")
		}
		for provider, value := range mapsByKey(gatewayObject(root["providers"])) {
			entry := gatewayObject(value)
			path := []string{"providers", provider}
			if model {
				r.match(entry, path, "default_model")
				for i, row := range gatewayArray(entry["models"]) {
					r.match(gatewayObject(row), append(slices.Clone(path), "models", strconv.Itoa(i)), "id")
				}
			} else if r.match(entry, path, "base_url") {
				r.key(entry, path, "api_key", "api_key_env", "env_file")
			}
		}
	}
	if len(r.edits) == 0 {
		return nil
	}
	next, err := patchConfigValues(r.data, r.dialect, r.edits)
	if err != nil {
		return configNameError(r.path, err)
	}
	for _, edit := range r.edits {
		plan.field(r.path, append(slices.Clone(edit.entry), edit.field))
	}
	plan.Fields = append(plan.Fields, r.keys...)
	return plan.add(r.path, r.data, next)
}

// mapsByKey iterates config sections in stable order for a reproducible plan.
func mapsByKey(values map[string]any) func(func(string, any) bool) {
	return func(yield func(string, any) bool) {
		for _, key := range slices.Sorted(maps.Keys(values)) {
			if !yield(key, values[key]) {
				return
			}
		}
	}
}

func gatewayObject(value any) map[string]any {
	obj, _ := value.(map[string]any)
	return obj
}

func gatewayArray(value any) []any {
	arr, _ := value.([]any)
	if tables, ok := value.([]map[string]any); ok {
		for _, row := range tables {
			arr = append(arr, row)
		}
	}
	return arr
}

func (r *gatewayConfigReader) match(obj map[string]any, path []string, field string) bool {
	if value, ok := obj[field].(string); !ok || value != r.request.Old || value == r.request.New {
		return false
	}
	r.edits = append(r.edits, configValueEdit{path, field, r.request.New})
	return true
}

func (r *gatewayConfigReader) key(obj map[string]any, path []string, fields ...string) {
	for _, field := range fields {
		if _, ok := obj[field]; ok {
			r.keys = append(r.keys, GatewayField{r.path, configPointer(append(slices.Clone(path), field)), true})
		}
	}
}

func (p *GatewayEditPlan) field(file string, path []string) {
	p.Fields = append(p.Fields, GatewayField{File: file, Field: configPointer(path)})
}

func (p *GatewayEditPlan) add(path string, before, after []byte) error {
	target, err := configWriteTarget(path)
	if err != nil {
		return err
	}
	p.files = append(p.files, providerConfigEdit{path: path, target: target, before: before, after: after})
	return nil
}

func (p *GatewayEditPlan) openCode(opts Options, getenv func(string) string, request GatewayEditRequest) error {
	_, layers, err := openCodeProviderInventory(opts, getenv)
	if err != nil {
		return err
	}
	for _, layer := range layers {
		var patches []configPatch
		if request.Action == "replace-model" {
			for _, ref := range layer.references {
				if !ref.model || (len(ref.path) > 1 && ref.path[0] != "agent") || !gatewayModelMatches(ref.value, request.Old) {
					continue
				}
				newID := request.New
				if ref.value != request.Old || !strings.Contains(newID, "/") {
					provider, _, _ := strings.Cut(ref.value, "/")
					newID = provider + "/" + newID
				}
				patches = append(patches, configPatch{ref.node.configSpan, jsonConfigString(newID)})
				p.field(layer.path, ref.path)
			}
		} else {
			for _, id := range slices.Sorted(maps.Keys(layer.providers)) {
				provider := layer.providers[id]
				if provider.Options.BaseURL != request.Old || request.Old == request.New {
					continue
				}
				path := []string{"provider", id, "options"}
				entry := layer.tree.children["provider"].children[id].children["options"]
				patches = append(patches, jsonFieldPatch(entry, "baseURL", request.New))
				p.field(layer.path, append(slices.Clone(path), "baseURL"))
				for _, key := range []string{"apiKey", "headers"} {
					if entry.children[key] != nil {
						p.Fields = append(p.Fields, GatewayField{layer.path, configPointer(append(slices.Clone(path), key)), true})
					}
				}
			}
		}
		if len(patches) == 0 {
			continue
		}
		next, err := applyConfigPatches(layer.data, patches)
		if err != nil {
			return configNameError(layer.path, err)
		}
		if _, err := readOpenCodeLayer(layer.path, next); err != nil {
			return err
		}
		if err := p.add(layer.path, layer.data, next); err != nil {
			return err
		}
	}
	return nil
}

func gatewayModelMatches(reference, model string) bool {
	_, suffix, ok := strings.Cut(reference, "/")
	return ok && (reference == model || suffix == model)
}

func (p *GatewayEditPlan) locations(file string, request GatewayEditRequest) error {
	if request.Action == "replace-server" && (request.Location == "" || len(request.LocationKeys) == 0) {
		return nil
	}
	m, warning := readLocations(file)
	if warning != "" {
		return errors.New(warning)
	}
	missing := m == nil
	if missing {
		if request.Name == "" && request.Location == "" {
			return nil
		}
		m = decodeLocations([]byte("locations: {}\n"))
	}
	before := len(p.Fields)
	switch request.Action {
	case "replace-server":
		for _, key := range request.LocationKeys {
			if _, exists := m.values[key]; exists {
				changed, err := m.edit(key, map[string]string{fieldLocation: request.Location}, false)
				if err != nil {
					return err
				}
				if changed {
					p.field(file, []string{"locations", key, fieldLocation})
				}
			}
		}
	case "replace-model", "move":
		keys := [][2]string{{request.Old, request.New}}
		if request.Action == "move" {
			// Models reports index a server by its origin. Also honor an
			// explicit full-URL key when the map contains one.
			oldURL, newURL := parseBaseURL(request.Old), parseBaseURL(request.New)
			if oldURL != nil && newURL != nil {
				oldOrigin, newOrigin := oldURL.Scheme+"://"+oldURL.Host, newURL.Scheme+"://"+newURL.Host
				if oldOrigin == request.Old {
					keys[0][1] = newOrigin
				} else {
					keys = append(keys, [2]string{oldOrigin, newOrigin})
				}
			}
		}
		for _, pair := range keys {
			old, new := pair[0], pair[1]
			if _, exists := m.values[old]; !exists || old == new {
				continue
			}
			if err := m.moveKey(old, new); err != nil {
				return err
			}
			p.field(file, []string{"locations", old})
			p.field(file, []string{"locations", new})
		}
		if request.Name != "" {
			changed, err := m.edit(request.New, map[string]string{fieldName: request.Name}, false)
			if err != nil {
				return err
			}
			if changed {
				p.field(file, []string{"locations", request.New, fieldName})
			}
		}
	}
	if request.Action == "replace-model" {
		p.ModelLocation = m.values[request.New][fieldLocation]
	}
	if len(p.Fields) == before {
		return nil
	}
	next, err := m.encode(file)
	if err != nil {
		return err
	}
	if missing {
		target, err := labelTarget(file)
		if err != nil {
			return err
		}
		p.newMap, p.newMapFile, p.newMapTarget = m, file, target
		return nil
	}
	return p.add(file, m.source, next)
}

func (m *locationMap) moveKey(old, new string) error {
	if _, exists := m.values[new]; exists {
		return fmt.Errorf("location map already contains %q. Reconcile the two entries with dot ai models labels before retrying", new)
	}
	if !m.prepareEdit() || m.aliasTargets[m.entries] || mergeSuppliesLabel(m.entries, old) {
		return sharedLabelEditError(old)
	}
	i := explicitLabelIndex(m.entries, old)
	if i < 0 || m.aliasTargets[m.entries.Content[i]] {
		return sharedLabelEditError(old)
	}
	key := m.entries.Content[i]
	key.Value, key.Tag = new, "!!str"
	m.values[new] = m.values[old]
	delete(m.values, old)
	return nil
}

func (p *GatewayEditPlan) gatewayURL(request GatewayEditRequest) error {
	data, present, err := readAgentFile(request.GatewayFile)
	if err != nil {
		return err
	}
	path := []string{"ai", "gateways", request.Gateway, "url"}
	var doc yaml.Node
	if !present || yaml.Unmarshal(data, &doc) != nil || len(doc.Content) != 1 {
		return configNameError(request.GatewayFile, errConfigSyntax)
	}
	aliases := map[*yaml.Node]bool{}
	collectLabelAliases(&doc, aliases)
	node := doc.Content[0]
	for _, component := range path {
		if node.Kind != yaml.MappingNode || aliases[node] || mergeSuppliesLabel(node, component) {
			return configNameError(request.GatewayFile, errConfigEntry)
		}
		i := explicitLabelIndex(node, component)
		if i < 0 {
			return configNameError(request.GatewayFile, errConfigEntry)
		}
		node = node.Content[i+1]
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" || aliases[node] || node.Value != request.Old {
		return configNameError(request.GatewayFile, errConfigEntry)
	}
	node.Value = request.New
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := errors.Join(encoder.Encode(&doc), encoder.Close()); err != nil {
		return configNameError(request.GatewayFile, errConfigSyntax)
	}
	p.field(request.GatewayFile, path)
	return p.add(request.GatewayFile, data, out.Bytes())
}

func ApplyGatewayEdits(ctx context.Context, plan GatewayEditPlan) ([]GatewayFileChange, error) {
	var completed []GatewayFileChange
	if err := validateProviderTargets(plan.files); err != nil {
		return nil, err
	}
	// Check all paths before editing any of them. The existing writer also
	// checks each target under its lock immediately before replacement.
	for _, file := range plan.files {
		data, present, err := readAgentFile(file.target)
		if err != nil || !present || !bytes.Equal(data, file.before) {
			return nil, configChanged(file.path)
		}
	}
	if plan.newMap != nil {
		if err := plan.checkNewMap(); err != nil {
			return nil, err
		}
	}
	for _, file := range plan.files {
		backup, err := writeConfigPatch(ctx, file.path, file.target, file.before, file.after)
		if err != nil {
			return completed, err
		}
		completed = append(completed, GatewayFileChange{file.path, backup})
	}
	if plan.newMap != nil {
		release, err := lockModelDirectory(ctx, plan.newMapTarget, "label map")
		if err != nil {
			return completed, err
		}
		defer release()
		if err := plan.checkNewMap(); err != nil {
			return completed, err
		}
		if err := plan.newMap.save(plan.newMapFile, plan.newMapTarget); err != nil {
			return completed, err
		}
		completed = append(completed, GatewayFileChange{File: plan.newMapFile})
	}
	return completed, nil
}

func (p GatewayEditPlan) checkNewMap() error {
	target, err := labelTarget(p.newMapFile)
	if err != nil {
		return err
	}
	if target != p.newMapTarget {
		return configChanged(p.newMapFile)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		return configChanged(p.newMapFile)
	}
	return nil
}

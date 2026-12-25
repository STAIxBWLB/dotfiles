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
	Action, Old, New                 string
	Location, Name                   string
	LocationKeys                     []string
	Gateway, GatewayURL, GatewayFile string
	SwitchURLs                       map[string]bool // known URLs, true for gateways other than the target
	// Agent limits a replace-model plan to one agent's configs. The
	// location map and every other agent stay untouched.
	Agent string
}

// GatewayField identifies a planned edit or a key reference to check. Values
// are kept private in the in-memory edit, even for fields that are not keys.
type GatewayField struct {
	File         string `json:"file"`
	Field        string `json:"field"`
	KeyReference bool   `json:"-"`
}

type GatewaySkippedField struct {
	Agent string `json:"agent"`
	File  string `json:"file"`
	Field string `json:"field"`
}

type GatewayURLEdit struct {
	File  string `json:"file"`
	Field string `json:"field"`
	Old   string `json:"old_url"`
	New   string `json:"new_url"`
}

type GatewayEditPlan struct {
	ModelLocation            string
	Fields                   []GatewayField
	Skipped                  []GatewaySkippedField
	URLs                     []GatewayURLEdit
	files                    []providerConfigEdit
	newMap                   *locationMap
	newMapFile, newMapTarget string
}

type GatewayFileChange struct {
	File, Backup string
}

type gatewayConfigReader struct {
	agent   string
	path    string
	data    []byte
	dialect configDialect
	request GatewayEditRequest
	edits   []configValueEdit
	keys    []GatewayField
	skipped []GatewaySkippedField
	urls    []GatewayURLEdit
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
			agent, variable, fallback, name string
			dialect                         configDialect
		}{
			{"qwen", "QWEN_HOME", ".qwen", "settings.json", qwenJSON},
			{"pi", "PI_CODING_AGENT_DIR", ".pi/agent", "models.json", piConfigJSON},
			{"pi", "PI_CODING_AGENT_DIR", ".pi/agent", "settings.json", piConfigJSON},
			{"jcode", "JCODE_HOME", ".jcode", "config.toml", jcodeTOML},
		}
		var piProviders map[string]any
		for _, item := range files {
			if request.Agent != "" && item.agent != request.Agent {
				continue
			}
			if request.Action != "replace-model" && item.agent == "pi" && item.name == "settings.json" {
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
			reader := gatewayConfigReader{agent: item.agent, path: path, data: data, dialect: item.dialect, request: request}
			if err := reader.plan(&plan, &piProviders); err != nil {
				return plan, err
			}
		}
		if err := plan.openCode(opts, getenv, request); err != nil {
			return plan, err
		}
	}
	if request.Action != "use" && request.Agent == "" {
		if err := plan.locations(opts.LocationFile, request); err != nil {
			return plan, err
		}
	}
	return plan, validateProviderTargets(plan.files)
}

func (r *gatewayConfigReader) plan(plan *GatewayEditPlan, piProviders *map[string]any) error {
	var root map[string]any
	var qwen qwenSettings
	model := r.request.Action == "replace-model"
	if r.dialect == jcodeTOML {
		if toml.Unmarshal(r.data, &root) != nil {
			return configNameError(r.path, errConfigSyntax)
		}
	} else {
		doc, err := configJSONDocument(r.data, r.dialect)
		if err != nil || json.Unmarshal(doc, &root) != nil || root == nil {
			return configNameError(r.path, errConfigSyntax)
		}
		if model && r.dialect == qwenJSON && json.Unmarshal(doc, &qwen) != nil {
			return configNameError(r.path, errConfigSyntax)
		}
	}
	switch r.dialect {
	case qwenJSON:
		main := gatewayObject(root["model"])
		if model {
			entry := qwenSelectedEntry(qwen)
			r.matchModel(main, []string{"model"}, "name", qwen.endpoint(entry.BaseURL))
		} else if r.matchURL(gatewayString(main, "baseUrl"), []string{"model"}, "baseUrl") {
			r.key(gatewayObject(gatewayObject(root["security"])["auth"]), []string{"security", "auth"}, "apiKey", "envKey")
		}
		providers := gatewayObject(root["modelProviders"])
		for _, family := range slices.Sorted(maps.Keys(providers)) {
			for i, entry := range gatewayArray(providers[family]) {
				row := gatewayObject(entry)
				path := []string{"modelProviders", family, strconv.Itoa(i)}
				if model {
					r.matchModel(row, path, "id", qwen.endpoint(gatewayString(row, "baseUrl")))
				} else if r.matchURL(gatewayString(row, "baseUrl"), path, "baseUrl") {
					r.key(row, path, "apiKey", "envKey")
				}
			}
		}
	case piConfigJSON:
		if filepath.Base(r.path) == "settings.json" {
			entry := gatewayObject((*piProviders)[gatewayString(root, "defaultProvider")])
			endpoint := gatewayString(entry, "baseUrl")
			for _, row := range gatewayArray(entry["models"]) {
				item := gatewayObject(row)
				if gatewayString(item, "id") == r.request.Old {
					endpoint = piModelURL(item, endpoint)
					break
				}
			}
			r.matchModel(root, nil, "defaultModel", endpoint)
		} else {
			providers := gatewayObject(root["providers"])
			*piProviders = providers
			for _, provider := range slices.Sorted(maps.Keys(providers)) {
				entry := gatewayObject(providers[provider])
				path := []string{"providers", provider}
				changed := !model && r.matchURL(gatewayString(entry, "baseUrl"), path, "baseUrl")
				for i, row := range gatewayArray(entry["models"]) {
					item := gatewayObject(row)
					modelPath := append(slices.Clone(path), "models", strconv.Itoa(i))
					if model {
						r.matchModel(item, modelPath, "id", piModelURL(item, gatewayString(entry, "baseUrl")))
					} else {
						changed = r.matchURL(gatewayString(item, "baseUrl"), modelPath, "baseUrl") || changed
					}
				}
				if !model && changed {
					r.key(entry, path, "apiKey")
				}
			}
		}
	case jcodeTOML:
		providers := gatewayObject(root["providers"])
		if model {
			selected := gatewayObject(root["provider"])
			entry := gatewayObject(providers[gatewayString(selected, "default_provider")])
			r.matchModel(selected, []string{"provider"}, "default_model", gatewayString(entry, "base_url"))
		}
		for _, provider := range slices.Sorted(maps.Keys(providers)) {
			entry := gatewayObject(providers[provider])
			path := []string{"providers", provider}
			if model {
				endpoint := gatewayString(entry, "base_url")
				r.matchModel(entry, path, "default_model", endpoint)
				for i, row := range gatewayArray(entry["models"]) {
					r.matchModel(gatewayObject(row), append(slices.Clone(path), "models", strconv.Itoa(i)), "id", endpoint)
				}
			} else if r.matchURL(gatewayString(entry, "base_url"), path, "base_url") {
				r.key(entry, path, "api_key", "api_key_env", "env_file")
			}
		}
	}
	return r.apply(plan)
}

func (r *gatewayConfigReader) apply(plan *GatewayEditPlan) error {
	plan.Skipped = append(plan.Skipped, r.skipped...)
	plan.URLs = append(plan.URLs, r.urls...)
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

func gatewayObject(value any) map[string]any {
	obj, _ := value.(map[string]any)
	return obj
}

func gatewayArray(value any) []any {
	arr, _ := value.([]any)
	return arr
}

func gatewayString(obj map[string]any, field string) string {
	value, _ := obj[field].(string)
	return value
}

func piModelURL(model map[string]any, providerURL string) string {
	if endpoint := gatewayString(model, "baseUrl"); endpoint != "" {
		return endpoint
	}
	return providerURL
}

func normalEndpoint(endpoint string) string {
	return strings.TrimRight(strings.TrimSpace(endpoint), "/")
}

func (r *gatewayConfigReader) usesGateway(endpoint string, path []string, field string) bool {
	if endpoint != "" && (endpoint == r.request.GatewayURL || r.request.Agent != "" && normalEndpoint(endpoint) == normalEndpoint(r.request.GatewayURL)) {
		return true
	}
	r.skipped = append(r.skipped, GatewaySkippedField{r.agent, r.path, configPointer(append(slices.Clone(path), field))})
	return false
}

func (r *gatewayConfigReader) matchModel(obj map[string]any, path []string, field, endpoint string) {
	if value, ok := obj[field].(string); ok && value == r.request.Old && value != r.request.New && r.usesGateway(endpoint, path, field) {
		r.edits = append(r.edits, configValueEdit{path, field, r.request.New})
	}
}

func (r *gatewayConfigReader) matchURL(value string, path []string, field string) bool {
	if value == "" || value == r.request.New {
		return false
	}
	if r.request.Action == "use" {
		replace, known := r.request.SwitchURLs[value]
		pointer := configPointer(append(slices.Clone(path), field))
		if !known {
			r.skipped = append(r.skipped, GatewaySkippedField{r.agent, r.path, pointer})
		}
		if !replace {
			return false
		}
		r.urls = append(r.urls, GatewayURLEdit{r.path, pointer, value, r.request.New})
	} else if value != r.request.Old {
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
	if request.Agent != "" && request.Agent != "opencode" {
		return nil
	}
	_, layers, err := openCodeProviderInventory(opts, getenv)
	if err != nil {
		return err
	}
	var settings opencodeSettings
	if request.Action == "replace-model" {
		settings.Provider = map[string]opencodeProvider{}
		endpointSource := map[string]string{}
		headerSource := map[string]map[string]string{}
		for _, layer := range layers {
			mergeOpencode(&settings, opencodeSettings{Provider: layer.providers}, layer.path, endpointSource, headerSource)
		}
	}
	for _, layer := range layers {
		reader := gatewayConfigReader{agent: "opencode", path: layer.path, data: layer.data, dialect: openCodeJSONC, request: request}
		if request.Action == "replace-model" {
			if err := reader.openCodeModels(layer, settings.Provider); err != nil {
				return err
			}
		} else {
			for _, id := range slices.Sorted(maps.Keys(layer.providers)) {
				provider := layer.providers[id]
				path := []string{"provider", id, "options"}
				if !reader.matchURL(provider.Options.BaseURL, path, "baseURL") {
					continue
				}
				entry := layer.tree.children["provider"].children[id].children["options"]
				for _, key := range []string{"apiKey", "headers"} {
					if entry.children[key] != nil {
						reader.keys = append(reader.keys, GatewayField{layer.path, configPointer(append(slices.Clone(path), key)), true})
					}
				}
			}
		}
		if err := reader.apply(p); err != nil {
			return err
		}
	}
	return nil
}

// ErrOpenCodeModel lets callers report a declaration failure without
// disclosing the layer path or provider-specific config pointers.
var ErrOpenCodeModel = errors.New("would reference an undeclared or mismatched OpenCode model")

func (r *gatewayConfigReader) openCodeModels(layer openCodeLayer, providers map[string]opencodeProvider) error {
	for _, id := range slices.Sorted(maps.Keys(layer.providers)) {
		provider := providers[id]
		models := layer.providers[id].Models
		for _, key := range slices.Sorted(maps.Keys(models)) {
			if models[key].ID == r.request.Old && provider.Models[key].ID == r.request.Old {
				path := []string{"provider", id, "models", key}
				if r.usesGateway(provider.Options.BaseURL, path, "id") {
					r.edits = append(r.edits, configValueEdit{path, "id", r.request.New})
				}
			}
		}
	}
	for _, ref := range layer.references {
		if !ref.model || (len(ref.path) > 1 && ref.path[0] != "agent") {
			continue
		}
		id, key, ok := strings.Cut(ref.value, "/")
		if !ok {
			continue
		}
		provider := providers[id]
		mapped := provider.Models[key].ID
		if mapped != r.request.Old && (mapped != "" || key != r.request.Old) {
			continue
		}
		path, field := ref.path[:len(ref.path)-1], ref.path[len(ref.path)-1]
		if !r.usesGateway(provider.Options.BaseURL, path, field) || mapped != "" {
			continue
		}
		next, declared := provider.Models[r.request.New]
		if !declared || (next.ID != "" && next.ID != r.request.New && next.ID != r.request.Old) {
			entry := configPointer([]string{"provider", id, "models", r.request.New})
			return fmt.Errorf("%s %s %w at %s. Configure that entry before retrying", layer.path, configPointer(ref.path), ErrOpenCodeModel, entry)
		}
		r.edits = append(r.edits, configValueEdit{path, field, id + "/" + r.request.New})
	}
	return nil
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

// EditedFile is one config file a plan would change, with the bytes it
// read. Planning never writes.
type EditedFile struct {
	File   string
	Before []byte
	After  []byte
}

// ReadBack uses the same size and file type checks as the planner.
func (f EditedFile) ReadBack() ([]byte, bool) {
	data, present, err := readAgentFile(f.File)
	return data, present && err == nil
}

// EditedFiles lists the files a plan would edit, in plan order.
func (p GatewayEditPlan) EditedFiles() []EditedFile {
	out := make([]EditedFile, 0, len(p.files))
	for _, f := range p.files {
		out = append(out, EditedFile{File: f.path, Before: f.before, After: f.after})
	}
	return out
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

package aimodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

const (
	fieldLocation     = "location"
	fieldName         = "name"
	fieldProviderName = "provider_name"
)

var labelFields = [...]string{fieldLocation, fieldName, fieldProviderName}

type locationMap struct {
	doc, entries *yaml.Node
	source       []byte
	values       map[string]locationValue
	aliasTargets map[*yaml.Node]bool
}

func readLocations(file string) (*locationMap, string) {
	info, err := os.Stat(file)
	var data []byte
	if err == nil && info.Mode().IsRegular() {
		data, err = os.ReadFile(file)
	}
	if os.IsNotExist(err) {
		return nil, ""
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Sprintf("cannot read %s. Use a readable regular file for the location map, then retry", file)
	}
	if m := decodeLocations(data); m != nil {
		return m, ""
	}
	return nil, fmt.Sprintf("invalid location map %s. Under locations, use nonempty labels or entries with location, name or provider_name, then retry", file)
}

type locationValue map[string]string

// The decoder callback keeps scalar decoding, aliases, and merges in the
// same yaml.v3 decoder that owns the document. A string value is shorthand
// for a location. Mapping fields are validated after yaml.v3 resolves them.
func (v *locationValue) UnmarshalYAML(decode func(any) error) error {
	var scalar string
	if err := decode(&scalar); err == nil {
		if scalar == "" {
			return errors.New("empty location label")
		}
		*v = locationValue{fieldLocation: scalar}
		return nil
	}
	var fields map[string]string
	if err := decode(&fields); err != nil || len(fields) == 0 {
		return errors.New("expected a location label or a mapping of label fields")
	}
	for field, value := range fields {
		if !slices.Contains(labelFields[:], field) || value == "" {
			return errors.New("unknown or empty label field")
		}
	}
	*v = fields
	return nil
}

func decodeLocations(data []byte) *locationMap {
	var doc struct {
		Locations map[string]locationValue `yaml:"locations"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if decoder.Decode(&doc) != nil || doc.Locations == nil || decoder.Decode(new(any)) != io.EOF {
		return nil
	}
	// yaml.v3 leaves null map values at their zero value. Like the legacy
	// string map, they name a key without assigning a location label.
	for key, value := range doc.Locations {
		if value == nil {
			doc.Locations[key] = locationValue{}
		}
	}
	return &locationMap{source: data, values: doc.Locations}
}

// Read operations use the typed decode. The node tree is only needed when
// editing, to find the explicit entry and retain its YAML formatting.
func (m *locationMap) prepareEdit() bool {
	if m.entries != nil {
		return true
	}
	var doc yaml.Node
	if yaml.Unmarshal(m.source, &doc) == nil && len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		root := doc.Content[0].Content
		for i := 0; i < len(root); i += 2 {
			if scalarLabel(root[i]) == "locations" && labelNode(root[i+1]).Kind == yaml.MappingNode {
				m.doc, m.entries = &doc, labelNode(root[i+1])
				m.aliasTargets = map[*yaml.Node]bool{}
				collectLabelAliases(&doc, m.aliasTargets)
				return true
			}
		}
	}
	return false
}

func labelNode(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

func scalarLabel(n *yaml.Node) string {
	n = labelNode(n)
	var value string
	if n.Kind == yaml.ScalarNode {
		// Use yaml.v3's string decoding so legacy non-null scalars retain
		// their original text, including numeric and Boolean spellings.
		_ = n.Decode(&value)
	}
	return value
}

func (m *locationMap) match(a Agent, field string) (value, key string) {
	var keys []string
	switch field {
	case fieldLocation:
		keys = []string{a.Provider, a.ResolvedModel, a.Endpoint}
	case fieldName:
		keys = []string{a.ConfiguredModel, a.ResolvedModel}
	case fieldProviderName:
		keys = []string{a.Provider}
	}
	for _, k := range keys {
		if value := m.values[k][field]; k != "" && value != "" {
			return value, k
		}
	}
	return "", ""
}

func modelStateFile(home string) string {
	return filepath.Join(home, ".local", "share", "dotfiles", "ai", "models.json")
}

// LabelEdit describes one offline operation. For unset, Fields selects the
// fields to remove. An empty selection removes the entry.
type LabelEdit struct {
	Action, Key string
	Fields      map[string]string
	DryRun      bool
	// KeepLocation makes set refuse when the key already has a different
	// location. The check runs on the map as reread under the lock.
	KeepLocation bool
}

type LabelRow struct {
	Key          string   `json:"key"`
	Location     string   `json:"location"`
	Name         string   `json:"name"`
	ProviderName string   `json:"provider_name"`
	Agents       []string `json:"agents"`
	Unused       bool     `json:"unused"`
}

type Labels struct {
	Schema     string        `json:"schema"`
	Rows       []LabelRow    `json:"rows"`
	Unlabelled int           `json:"unlabelled"`
	Changes    []LabelChange `json:"-"`
}

type LabelChange struct {
	Agent, Key, Status string
}

func ManageLabels(ctx context.Context, opts Options, agents []Agent, edit LabelEdit) (Labels, error) {
	var result Labels
	if edit.Action == "set" || edit.Action == "unset" {
		if strings.TrimSpace(edit.Key) == "" {
			return result, fmt.Errorf("label key must be nonempty. Pass a provider ID, model ID or server as the key")
		}
		for field, value := range edit.Fields {
			if !slices.Contains(labelFields[:], field) || (edit.Action == "set" && value == "") {
				return result, fmt.Errorf("invalid label fields or empty value. Set a nonempty value with --location, --name or --provider-name")
			}
		}
		if edit.Action == "set" && len(edit.Fields) == 0 {
			return result, fmt.Errorf("set requires at least one label field. Pass --location, --name or --provider-name with a value")
		}
	}
	file := opts.LocationFile
	target := file
	m, warning := readLocations(file)
	if warning != "" {
		return result, fmt.Errorf("%s", warning)
	}
	if edit.Action != "list" {
		var err error
		target, err = labelTarget(file)
		if err != nil {
			return result, err
		}
		if !edit.DryRun && (m != nil || edit.Action == "set") {
			release, err := lockModelDirectory(ctx, target, "label map")
			if err != nil {
				return result, err
			}
			defer release()
			m, warning = readLocations(target)
			if warning != "" {
				return result, fmt.Errorf("%s", warning)
			}
		}
	}
	if m == nil {
		entries := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{stringNode("locations"), entries}}
		m = &locationMap{doc: &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}, entries: entries, values: map[string]locationValue{}}
	}

	if edit.Action == "list" {
		return m.list(agents), nil
	}
	before := m.matches(agents)
	var changed bool
	switch edit.Action {
	case "set", "unset":
		if held, want := m.values[edit.Key][fieldLocation], edit.Fields[fieldLocation]; edit.KeepLocation && edit.Action == "set" && held != "" && want != "" && held != want {
			return result, fmt.Errorf("the location map already labels key %q as %q, not %q. Change the map with dot ai models labels set, or use the location it has", edit.Key, held, want)
		}
		var err error
		changed, err = m.edit(edit.Key, edit.Fields, edit.Action == "unset")
		if err != nil {
			return result, err
		}
		for i, row := range m.matches(agents) {
			old := before[i]
			if row == "" && old != "" {
				result.Changes = append(result.Changes, LabelChange{agents[i].Agent, old, "stopped"})
			} else if old == "" && row != "" {
				result.Changes = append(result.Changes, LabelChange{agents[i].Agent, row, "started"})
			} else if old != row {
				result.Changes = append(result.Changes, LabelChange{agents[i].Agent, old, "stopped"}, LabelChange{agents[i].Agent, row, "started"})
			}
		}
	case "adopt":
		s, err := loadState(modelStateFile(opts.Home))
		if err != nil {
			return result, err
		}
		names := make([]string, 0, len(agents)+len(s.Last))
		for _, row := range agents {
			names = append(names, row.Agent)
		}
		for name := range s.Last {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			last := s.Records[name][s.Last[name]]
			change := LabelChange{Agent: name}
			switch {
			case last.ObservedAt.IsZero() || last.Provider == "" || last.Endpoint == "":
				change.Status = "no observation"
			case m.values[last.Endpoint][fieldLocation] == "":
				change.Status = "no server label"
			case m.values[last.Provider][fieldLocation] != "":
				change.Status = "provider already labeled"
			default:
				change.Key, change.Status = last.Provider, "adopted"
				if _, err := m.edit(last.Provider, map[string]string{fieldLocation: m.values[last.Endpoint][fieldLocation]}, false); err != nil {
					return Labels{}, err
				}
				changed = true
			}
			result.Changes = append(result.Changes, change)
		}
	default:
		return result, fmt.Errorf("unknown label operation. Use labels list, set, unset or adopt")
	}
	if changed && !edit.DryRun {
		return result, m.save(file, target)
	}
	return result, nil
}

func (m *locationMap) matches(agents []Agent) []string {
	keys := make([]string, len(agents))
	for i, row := range agents {
		_, keys[i] = m.match(row, fieldLocation)
	}
	return keys
}

func (m *locationMap) list(agents []Agent) Labels {
	result := Labels{Schema: "dot.ai.models.labels/v1", Rows: []LabelRow{}}
	byKey := map[string][]string{}
	for i, key := range m.matches(agents) {
		if key == "" {
			result.Unlabelled++
		} else {
			byKey[key] = append(byKey[key], agents[i].Agent)
		}
	}
	keys := make([]string, 0, len(m.values))
	for key := range m.values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fields := m.values[key]
		names := byKey[key]
		result.Rows = append(result.Rows, LabelRow{
			Key: key, Location: fields[fieldLocation], Name: fields[fieldName], ProviderName: fields[fieldProviderName],
			Agents: append([]string{}, names...), Unused: len(names) == 0,
		})
	}
	return result
}

func stringNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func (m *locationMap) edit(key string, fields map[string]string, unset bool) (bool, error) {
	current, exists := m.values[key]
	changes := make(map[string]string, len(fields))
	for field, value := range fields {
		if unset && current[field] != "" || !unset && current[field] != value {
			changes[field] = value
		}
	}
	remove := unset && exists && (len(fields) == 0 || len(changes) > 0 && len(changes) == len(current))
	if !remove && len(changes) == 0 {
		return false, nil
	}
	if !m.prepareEdit() || m.aliasTargets[m.entries] {
		return false, sharedLabelEditError(key)
	}
	i := explicitLabelIndex(m.entries, key)
	if i < 0 {
		if exists {
			return false, sharedLabelEditError(key)
		}
		value := &yaml.Node{}
		m.values[key] = locationValue{}
		editLabelValue(value, m.values[key], changes, false)
		m.entries.Content = append(m.entries.Content, stringNode(key), value)
		return true, nil
	}

	entryKey, value := m.entries.Content[i], m.entries.Content[i+1]
	if value.Kind == yaml.AliasNode || m.aliasTargets[value] ||
		remove && (m.aliasTargets[entryKey] || m.containsAliasTarget(value) || mergeSuppliesLabel(m.entries, key)) {
		return false, sharedLabelEditError(key)
	}
	if value.Kind == yaml.MappingNode {
		check := changes
		if remove {
			check = current
		}
		for field := range check {
			j := explicitLabelIndex(value, field)
			if j < 0 {
				if current[field] != "" {
					return false, sharedLabelEditError(key)
				}
				continue
			}
			fieldKey, fieldValue := value.Content[j], value.Content[j+1]
			if fieldValue.Kind == yaml.AliasNode || m.aliasTargets[fieldValue] ||
				unset && (m.aliasTargets[fieldKey] || !remove && mergeSuppliesLabel(value, field)) {
				return false, sharedLabelEditError(key)
			}
		}
	}
	if remove {
		delete(m.values, key)
		m.entries.Content = slices.Delete(m.entries.Content, i, i+2)
	} else {
		editLabelValue(value, current, changes, unset)
	}
	return true, nil
}

func sharedLabelEditError(key string) error {
	return fmt.Errorf("label map entry %q is shared through a YAML alias or merge key. Please expand that entry by hand and retry", key)
}

func explicitLabelIndex(mapping *yaml.Node, key string) int {
	for i := 0; i < len(mapping.Content); i += 2 {
		n := mapping.Content[i]
		if n.ShortTag() != "!!merge" && scalarLabel(n) == key {
			return i
		}
	}
	return -1
}

// Check whether deleting an explicit entry would expose a fallback from a
// merge. Use yaml.v3's decoding for the merge's aliases and precedence.
func mergeSuppliesLabel(mapping *yaml.Node, key string) bool {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].ShortTag() == "!!merge" {
			merge := yaml.Node{Kind: yaml.MappingNode, Content: mapping.Content[i : i+2]}
			var inherited map[string]yaml.Node
			err := merge.Decode(&inherited)
			_, exists := inherited[key]
			return err != nil || exists
		}
	}
	return false
}

func collectLabelAliases(node *yaml.Node, targets map[*yaml.Node]bool) {
	if node.Kind == yaml.AliasNode {
		targets[node.Alias] = true
	}
	for _, child := range node.Content {
		collectLabelAliases(child, targets)
	}
}

func (m *locationMap) containsAliasTarget(node *yaml.Node) bool {
	if m.aliasTargets[node] {
		return true
	}
	return slices.ContainsFunc(node.Content, m.containsAliasTarget)
}

func editLabelValue(node *yaml.Node, current, fields map[string]string, unset bool) {
	if unset {
		for i := len(node.Content) - 2; i >= 0; i -= 2 {
			field := scalarLabel(node.Content[i])
			if _, ok := fields[field]; ok {
				node.Content = slices.Delete(node.Content, i, i+2)
				delete(current, field)
			}
		}
		return
	}
	if location := fields[fieldLocation]; node.Kind != yaml.MappingNode && len(fields) == 1 && location != "" {
		node.Kind, node.Tag, node.Value = yaml.ScalarNode, "!!str", location
		current[fieldLocation] = location
		return
	}
	if node.Kind != yaml.MappingNode {
		var content []*yaml.Node
		if node.Kind == yaml.ScalarNode && current[fieldLocation] != "" {
			old := *node
			content = []*yaml.Node{stringNode(fieldLocation), &old}
		}
		*node = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: content}
	}
	for _, field := range labelFields {
		value, ok := fields[field]
		if !ok {
			continue
		}
		if i := explicitLabelIndex(node, field); i >= 0 {
			child := node.Content[i+1]
			child.Kind, child.Tag, child.Value = yaml.ScalarNode, "!!str", value
		} else {
			node.Content = append(node.Content, stringNode(field), stringNode(value))
		}
		current[field] = value
	}
}

// Resolve existing paths normally. On a missing leaf, follow the link
// itself or resolve its parent and keep the missing component.
func resolveLabelPath(file string, links int) (string, error) {
	resolved, err := filepath.EvalSymlinks(file)
	if !os.IsNotExist(err) {
		return resolved, err
	}
	info, statErr := os.Lstat(file)
	if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		if links == 0 {
			return "", unix.ELOOP
		}
		dest, err := os.Readlink(file)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(dest) {
			dest = filepath.Dir(file) + "/" + dest
		}
		// Resolve the raw parent before joining. Cleaning a link's text
		// first can skip missing components or change where ".." leads.
		sep := strings.LastIndexByte(dest, '/')
		dir, base := dest[:sep+1], dest[sep+1:]
		if base == "" || base == "." || base == ".." {
			return "", fmt.Errorf("label map target must name a file: %s. Point ai-locations.yaml at a regular file, then retry", dest)
		}
		parent, err := filepath.EvalSymlinks(dir)
		if err != nil {
			if os.IsNotExist(err) {
				err = fmt.Errorf("label map target directory %s does not exist; create it first, then retry: %w", dir, err)
			}
			return "", err
		}
		return resolveLabelPath(filepath.Join(parent, base), links-1)
	}
	if dir := filepath.Dir(file); os.IsNotExist(statErr) && dir != file {
		parent, err := resolveLabelPath(dir, links)
		return filepath.Join(parent, filepath.Base(file)), err
	}
	return "", errors.Join(err, statErr)
}

func labelTarget(file string) (string, error) {
	target, err := resolveLabelPath(file, 40)
	if err != nil {
		return "", fmt.Errorf("cannot resolve label map %s: %w. Check the symlink and its target, then retry", file, err)
	}
	if info, err := os.Stat(target); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0222 == 0 || unix.Access(target, unix.W_OK) != nil {
			return "", fmt.Errorf("label map target %s is not a writable regular file. Make it writable or point ai-locations.yaml at a writable file, then retry", target)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("cannot inspect label map target %s: %w. Check its path and permissions, then retry", target, err)
	}

	// Only a plain map path can reach a parent that still needs creation.
	for dir := filepath.Dir(target); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if os.IsNotExist(err) && filepath.Dir(dir) != dir {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("cannot inspect label map parent %s: %w. Check its path and permissions, then retry", dir, err)
		}
		if !info.IsDir() || info.Mode().Perm()&0222 == 0 || unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
			return "", fmt.Errorf("label map target %s has an unwritable parent %s. Make the directory writable or choose another target, then retry", target, dir)
		}
		return target, nil
	}
}

func (m *locationMap) encode(file string) ([]byte, error) {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := errors.Join(encoder.Encode(m.doc), encoder.Close()); err != nil || decodeLocations(buf.Bytes()) == nil {
		return nil, fmt.Errorf("edit would produce an invalid location map %s. Check the YAML anchors and aliases, then retry", file)
	}
	return buf.Bytes(), nil
}

func (m *locationMap) save(file, target string) error {
	data, err := m.encode(file)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".dot-labels-*")
	if err != nil {
		return labelWriteError(target, err)
	}
	defer os.Remove(tmp.Name())
	err = tmp.Chmod(0600)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return labelWriteError(target, err)
	}
	confirmed, err := labelTarget(file)
	if err != nil {
		return err
	}
	if confirmed != target {
		return fmt.Errorf("label map target changed at %s. Check where ai-locations.yaml points, then retry", file)
	}
	return labelWriteError(target, os.Rename(tmp.Name(), target))
}

func labelWriteError(target string, err error) error {
	if err != nil {
		return fmt.Errorf("cannot write label map %s: %w. Check file and directory permissions and available space, then retry", target, err)
	}
	return nil
}

// configDialect specifies the syntax accepted by the agent that owns a file.
type configDialect int

const (
	qwenJSON configDialect = iota
	piConfigJSON
	openCodeJSONC
	jcodeTOML
)

// configValueEdit addresses a field inside an existing object or table. Array
// indices are zero-based path segments. The edit can insert the field, but
// never creates the entry. The name command uses this for one string at a time.
type configValueEdit struct {
	entry []string
	field string
	value string
}

type configSpan struct {
	start, end int
}

type configPatch struct {
	configSpan
	text string
}

var (
	errConfigSyntax = errors.New("the config did not parse")
	errConfigEntry  = errors.New("the addressed entry or field is missing or ambiguous")
)

func patchConfigValues(data []byte, dialect configDialect, edits []configValueEdit) ([]byte, error) {
	var patches []configPatch
	var err error
	if dialect == jcodeTOML {
		patches, err = tomlConfigPatches(data, edits)
	} else {
		patches, err = jsonConfigPatches(data, dialect, edits)
	}
	if err != nil {
		return nil, err
	}
	return applyConfigPatches(data, patches)
}

func applyConfigPatches(data []byte, patches []configPatch) ([]byte, error) {
	slices.SortFunc(patches, func(a, b configPatch) int { return a.start - b.start })
	var out bytes.Buffer
	end := 0
	for i, patch := range patches {
		if patch.start < end || patch.end < patch.start || patch.end > len(data) || (i > 0 && patches[i-1].start == patch.start) {
			return nil, errConfigEntry
		}
		out.Write(data[end:patch.start])
		out.WriteString(patch.text)
		end = patch.end
	}
	out.Write(data[end:])
	return out.Bytes(), nil
}

// Make the agent's JSON dialect readable by encoding/json without shifting
// any byte offsets. The result is only used to read and locate values.
func configJSONDocument(data []byte, dialect configDialect) ([]byte, error) {
	prefix := 0
	if dialect != openCodeJSONC && bytes.HasPrefix(data, utf8BOM) {
		prefix = len(utf8BOM)
	}
	document, err := stripComments(data[prefix:], dialect != piConfigJSON, true)
	if err != nil {
		return nil, errConfigSyntax
	}
	if dialect != qwenJSON {
		document = stripConfigCommas(document, true)
	}
	if !json.Valid(document) {
		return nil, errConfigSyntax
	}
	return append(bytes.Repeat([]byte{' '}, prefix), document...), nil
}

type jsonConfigNode struct {
	configSpan
	keySpan   configSpan
	duplicate bool
	kind      json.Delim
	children  map[string]*jsonConfigNode
}

func parseConfigJSON(doc []byte) *jsonConfigNode {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	return jsonConfigTree(dec, doc)
}

func jsonTokenStart(document []byte, start int) int {
	for strings.ContainsRune(" \t\r\n,:", rune(document[start])) {
		start++
	}
	return start
}

// The offsets come from a validated document. Token reads never need to
// recover from malformed input, and quote escapes are interpreted by Go's
// JSON decoder before looking up a field.
func jsonConfigTree(dec *json.Decoder, document []byte) *jsonConfigNode {
	start := jsonTokenStart(document, int(dec.InputOffset()))
	token, _ := dec.Token()
	node := &jsonConfigNode{configSpan: configSpan{start, int(dec.InputOffset())}}
	node.kind, _ = token.(json.Delim)
	if node.kind != '{' && node.kind != '[' {
		return node
	}
	node.children = map[string]*jsonConfigNode{}
	for i := 0; dec.More(); i++ {
		key := strconv.Itoa(i)
		var span configSpan
		if node.kind == '{' {
			span.start = jsonTokenStart(document, int(dec.InputOffset()))
			field, _ := dec.Token()
			key = field.(string)
			span.end = int(dec.InputOffset())
		}
		// JavaScript object parsing takes the last occurrence of a key.
		child := jsonConfigTree(dec, document)
		child.keySpan = span
		child.duplicate = node.children[key] != nil
		node.children[key] = child
	}
	_, _ = dec.Token()
	node.end = int(dec.InputOffset())
	return node
}

func jsonConfigPatches(data []byte, dialect configDialect, edits []configValueEdit) ([]configPatch, error) {
	doc, err := configJSONDocument(data, dialect)
	if err != nil {
		return nil, err
	}
	tree := parseConfigJSON(doc)
	patches := make([]configPatch, 0, len(edits))
	for _, edit := range edits {
		entry := tree
		for _, segment := range edit.entry {
			entry = entry.children[segment]
			if entry == nil {
				return nil, errConfigEntry
			}
		}
		if entry.kind != '{' {
			return nil, errConfigEntry
		}
		patches = append(patches, jsonFieldPatch(entry, edit.field, edit.value))
	}
	return patches, nil
}

func jsonFieldPatch(entry *jsonConfigNode, key, value string) configPatch {
	encoded := jsonConfigString(value)
	if field := entry.children[key]; field != nil {
		return configPatch{field.configSpan, encoded}
	}
	text := jsonConfigString(key) + ": " + encoded
	if len(entry.children) > 0 {
		text += ","
	}
	// Insert before leading trivia to keep comments with the existing field.
	pos := entry.start + 1
	return configPatch{configSpan{pos, pos}, text}
}

func jsonConfigString(value string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	return strings.TrimSuffix(b.String(), "\n")
}

func tomlConfigPatches(data []byte, edits []configValueEdit) ([]configPatch, error) {
	// The decoder validates the whole file (including duplicate definitions
	// and the parts we do not edit). The expression parser supplies offsets.
	var document map[string]any
	if toml.Unmarshal(data, &document) != nil {
		return nil, errConfigSyntax
	}
	var parser unstable.Parser
	parser.Reset(data)
	var table []string
	var offset int
	counts := map[string]int{}
	patches := make([]configPatch, len(edits))
	found := make([]bool, len(edits))
	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.ArrayTable, unstable.Table:
			table = nil
			key := node.Key()
			for key.Next() {
				component := key.Node()
				table = append(table, string(component.Data))
				offset = int(component.Raw.Offset + component.Raw.Length)
			}
			if node.Kind == unstable.ArrayTable {
				id := configPointer(table)
				index := counts[id]
				counts[id]++
				table = append(table, strconv.Itoa(index))
			}
			// Insert after the header's line, including its trailing comment.
			// Preserve CRLF and handle a header at EOF without a newline.
			end := bytes.IndexByte(data[offset:], '\n')
			newline := "\n"
			if end == -1 {
				offset = len(data)
			} else {
				offset += end + 1
				if offset >= 2 && data[offset-2] == '\r' {
					newline = "\r\n"
				}
			}
			for i, edit := range edits {
				if !slices.Equal(table, edit.entry) {
					continue
				}
				text := edit.field + " = " + tomlConfigString(edit.value) + newline
				if end == -1 {
					text = newline + text
				}
				patches[i] = configPatch{configSpan{offset, offset}, text}
				found[i] = true
			}
		case unstable.KeyValue:
			key := node.Key()
			key.Next()
			field := string(key.Node().Data)
			if key.Next() {
				continue
			}
			for i, edit := range edits {
				if field != edit.field || !slices.Equal(table, edit.entry) {
					continue
				}
				value := node.Value()
				if value.Kind != unstable.String {
					return nil, errConfigEntry
				}
				span := configSpan{int(value.Raw.Offset), int(value.Raw.Offset + value.Raw.Length)}
				patches[i] = configPatch{span, tomlConfigString(edit.value)}
			}
		}
	}
	if parser.Error() != nil {
		return nil, errConfigSyntax
	}
	if slices.Contains(found, false) {
		return nil, errConfigEntry
	}
	return patches, nil
}

// TOML basic strings use the same escapes as JSON strings and also
// disallow a literal ASCII DEL.
func tomlConfigString(value string) string {
	return strings.ReplaceAll(jsonConfigString(value), string(rune(127)), `\u007F`)
}

// configPointer encodes an unambiguous entry or field address in the receipt.
func configPointer(path []string) string {
	var b strings.Builder
	for _, part := range path {
		b.WriteByte('/')
		b.WriteString(strings.NewReplacer("~", "~0", "/", "~1").Replace(part))
	}
	return b.String()
}

func configWriteTarget(path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("cannot resolve config %s. Restore the file or its symlink target and retry", path)
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0222 == 0 || unix.Access(target, unix.W_OK) != nil {
		return "", fmt.Errorf("config target %s is not a writable regular file. Restore write access and retry", target)
	}
	dir := filepath.Dir(target)
	parent, err := os.Stat(dir)
	if err != nil || parent.Mode().Perm()&0222 == 0 || unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
		return "", fmt.Errorf("config target %s has an unwritable parent %s. Restore directory write access and retry", target, dir)
	}
	return target, nil
}

// WriteConfigRestore writes new only while the file still holds old,
// backing up old beside the file first. Rollback uses it to write back
// a backup whose bytes were found by digest.
func WriteConfigRestore(ctx context.Context, path, target string, old, new []byte) (string, error) {
	return writeConfigPatch(ctx, path, target, old, new)
}

func writeConfigPatch(ctx context.Context, path, target string, old, new []byte) (string, error) {
	release, err := lockModelDirectory(ctx, target, "agent config")
	if err != nil {
		return "", err
	}
	defer release()
	resolved, err := configWriteTarget(path)
	if err != nil {
		return "", err
	}
	current, present, err := readAgentFile(target)
	if err != nil || !present || resolved != target || !bytes.Equal(current, old) {
		return "", fmt.Errorf("config %s changed since discovery. Review the new file and retry", path)
	}
	backup, err := backupConfig(target, old)
	if err != nil {
		return "", err
	}
	runner := dotexec.NewRunner(false, slog.New(slog.DiscardHandler))
	if err := runner.WriteFileAtomic(target, new, 0600); err != nil {
		_ = os.Remove(backup)
		return "", configSaveError(target, err)
	}
	return backup, nil
}

func backupConfig(target string, data []byte) (string, error) {
	backup := target + ".bak-" + time.Now().UTC().Format("20060102T150405.000000000Z")
	f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", configSaveError(target, err)
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(backup)
		return "", configSaveError(target, err)
	}
	return backup, nil
}

func configSaveError(path string, err error) error {
	return fmt.Errorf("cannot back up or replace config %s: %w. Check file permissions and disk space, then retry", path, err)
}

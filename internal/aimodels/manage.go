package aimodels

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
	if !m.prepareEdit() {
		return result, fmt.Errorf("cannot find an explicit locations mapping in %s. Define locations directly before editing, then retry", file)
	}
	before := m.matches(agents)
	var changed bool
	switch edit.Action {
	case "set", "unset":
		changed = m.edit(edit.Key, edit.Fields, edit.Action == "unset")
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
				m.edit(last.Provider, map[string]string{fieldLocation: m.values[last.Endpoint][fieldLocation]}, false)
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

func (m *locationMap) edit(key string, fields map[string]string, unset bool) bool {
	for i := 0; i < len(m.entries.Content); i += 2 {
		if scalarLabel(m.entries.Content[i]) != key {
			continue
		}
		if unset && len(fields) == 0 {
			m.removeKey(i, key)
			return true
		}
		original := m.entries.Content[i+1]
		value := detachedLabelValue(original)
		if !editLabelValue(value, m.values[key], fields, unset) {
			return false
		}
		if len(m.values[key]) == 0 {
			m.removeKey(i, key)
		} else {
			if original.Kind == yaml.AliasNode && value.Kind == yaml.MappingNode && value.Style&yaml.FlowStyle == 0 && value.LineComment != "" {
				// Keep the alias's inline comment with the entry key when
				// expanding it into a block mapping.
				keyNode := m.entries.Content[i]
				keyNode.HeadComment = strings.TrimSpace(keyNode.HeadComment + "\n" + value.LineComment)
				value.LineComment = ""
			}
			m.entries.Content[i+1] = value
		}
		return true
	}
	if unset {
		return false
	}
	value := &yaml.Node{}
	m.values[key] = map[string]string{}
	editLabelValue(value, m.values[key], fields, false)
	m.entries.Content = append(m.entries.Content, stringNode(key), value)
	return true
}

func (m *locationMap) removeKey(i int, key string) {
	delete(m.values, key)
	m.entries.Content = slices.Delete(m.entries.Content, i, i+2)
}

// Editing an alias copies its value into the edited entry. Preserve the
// original anchors and keep the alias site's comments on the replacement.
func detachedLabelValue(node *yaml.Node) *yaml.Node {
	if node.Kind != yaml.AliasNode {
		return node
	}
	value := *labelNode(node)
	value.Anchor = ""
	value.HeadComment, value.LineComment, value.FootComment = node.HeadComment, node.LineComment, node.FootComment
	value.Content = slices.Clone(value.Content)
	for i, child := range value.Content {
		copy := *child
		copy.Anchor = ""
		value.Content[i] = &copy
	}
	return &value
}

func editLabelValue(node *yaml.Node, current, fields map[string]string, unset bool) bool {
	if unset {
		if node.Kind != yaml.MappingNode {
			if _, ok := fields[fieldLocation]; ok {
				delete(current, fieldLocation)
				return true
			}
			return false
		}
		changed := false
		for i := len(node.Content) - 2; i >= 0; i -= 2 {
			field := scalarLabel(node.Content[i])
			if _, ok := fields[field]; ok {
				node.Content = slices.Delete(node.Content, i, i+2)
				delete(current, field)
				changed = true
			}
		}
		return changed
	}
	if location := fields[fieldLocation]; node.Kind != yaml.MappingNode && len(fields) == 1 && location != "" {
		if current[fieldLocation] == location {
			return false
		}
		node.Kind, node.Tag, node.Value = yaml.ScalarNode, "!!str", location
		current[fieldLocation] = location
		return true
	}
	if node.Kind != yaml.MappingNode {
		var content []*yaml.Node
		if node.Kind == yaml.ScalarNode {
			old := *node
			content = []*yaml.Node{stringNode(fieldLocation), &old}
		}
		*node = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: content}
	}
	changed := false
	for _, field := range labelFields {
		value, ok := fields[field]
		if !ok || current[field] == value {
			continue
		}
		found := false
		for i := 0; i < len(node.Content); i += 2 {
			if scalarLabel(node.Content[i]) == field {
				child := detachedLabelValue(node.Content[i+1])
				child.Kind, child.Tag, child.Value = yaml.ScalarNode, "!!str", value
				node.Content[i+1] = child
				found = true
				break
			}
		}
		if !found {
			node.Content = append(node.Content, stringNode(field), stringNode(value))
		}
		current[field] = value
		changed = true
	}
	return changed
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

func (m *locationMap) save(file, target string) error {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := errors.Join(encoder.Encode(m.doc), encoder.Close()); err != nil || decodeLocations(buf.Bytes()) == nil {
		return fmt.Errorf("edit would produce an invalid location map %s. Check the YAML anchors and aliases, then retry", file)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".dot-labels-*")
	if err != nil {
		return labelWriteError(target, err)
	}
	defer os.Remove(tmp.Name())
	err = tmp.Chmod(0600)
	if err == nil {
		_, err = tmp.Write(buf.Bytes())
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

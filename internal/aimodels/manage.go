package aimodels

import (
	"bytes"
	"context"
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
	values       map[string]map[string]string
}

func readLocations(file string) (*locationMap, string) {
	info, err := os.Stat(file)
	if os.IsNotExist(err) {
		return nil, ""
	}
	unreadable := fmt.Sprintf("cannot read %s. Check read permissions to show locations", file)
	if err != nil || !info.Mode().IsRegular() {
		return nil, unreadable
	}
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil, ""
	}
	if err != nil {
		return nil, unreadable
	}
	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if decoder.Decode(&doc) == nil && decoder.Decode(new(yaml.Node)) == io.EOF {
		if m := parseLocations(&doc); m != nil {
			return m, ""
		}
	}
	return nil, fmt.Sprintf("invalid location map %s. Set locations to a mapping of provider IDs, model IDs or servers to labels", file)
}

func parseLocations(doc *yaml.Node) *locationMap {
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	root := doc.Content[0].Content
	if len(root) != 2 || !labelScalar(root[0]) || root[0].Value != "locations" || root[1].Kind != yaml.MappingNode {
		return nil
	}
	m := &locationMap{doc: doc, entries: root[1], values: map[string]map[string]string{}}
	for i := 0; i < len(m.entries.Content); i += 2 {
		key, value := m.entries.Content[i], m.entries.Content[i+1]
		if !labelScalar(key) || m.values[key.Value] != nil {
			return nil
		}
		fields := map[string]string{}
		switch {
		case labelScalar(value):
			fields[fieldLocation] = value.Value
		case value.Kind == yaml.MappingNode && len(value.Content) > 0:
			for j := 0; j < len(value.Content); j += 2 {
				field, v := value.Content[j], value.Content[j+1]
				if !labelScalar(field) || !slices.Contains(labelFields[:], field.Value) ||
					!labelScalar(v) || fields[field.Value] != "" {
					return nil
				}
				fields[field.Value] = v.Value
			}
		default:
			return nil
		}
		m.values[key.Value] = fields
	}
	return m
}

func labelScalar(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!str" && n.Value != ""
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
		if value := m.values[k][field]; value != "" {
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
			return result, fmt.Errorf("label key must be nonempty")
		}
		for field, value := range edit.Fields {
			if !slices.Contains(labelFields[:], field) || (edit.Action == "set" && value == "") {
				return result, fmt.Errorf("label fields must have valid names and nonempty values when set")
			}
		}
		if edit.Action == "set" && len(edit.Fields) == 0 {
			return result, fmt.Errorf("set requires at least one label field")
		}
	}
	file := opts.LocationFile
	target := file
	m, warning := readLocations(file)
	if warning != "" {
		return result, fmt.Errorf("%s", warning)
	}
	if edit.Action != "list" && !edit.DryRun {
		var err error
		target, err = labelTarget(file)
		if err != nil {
			return result, err
		}
		if m != nil || edit.Action == "set" {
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
		m = &locationMap{doc: &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}, entries: entries, values: map[string]map[string]string{}}
	}

	if edit.Action == "list" {
		return m.list(agents), nil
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
		return result, fmt.Errorf("unknown label operation")
	}
	if changed && !edit.DryRun {
		if err := m.save(file, target); err != nil {
			return result, err
		}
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
	for i := 0; i < len(m.entries.Content); i += 2 {
		key := m.entries.Content[i].Value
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
		if m.entries.Content[i].Value != key {
			continue
		}
		if unset && len(fields) == 0 {
			m.removeKey(i, key)
			return true
		}
		value := m.entries.Content[i+1]
		if !editLabelValue(value, m.values[key], fields, unset) {
			return false
		}
		if len(m.values[key]) == 0 {
			m.removeKey(i, key)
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
			field := node.Content[i].Value
			if _, ok := fields[field]; ok {
				node.Content = slices.Delete(node.Content, i, i+2)
				delete(current, field)
				changed = true
			}
		}
		return changed
	}
	if location := fields[fieldLocation]; node.Kind != yaml.MappingNode && len(fields) == 1 && location != "" {
		if node.Value == location {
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
			if node.Content[i].Value == field {
				node.Content[i+1].Value = value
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
	if os.IsNotExist(statErr) {
		dir := filepath.Dir(file)
		if dir == file {
			return "", statErr
		}
		parent, err := resolveLabelPath(dir, links)
		if err != nil {
			return "", err
		}
		return filepath.Join(parent, filepath.Base(file)), nil
	}
	if statErr != nil {
		return "", statErr
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", err
	}
	if links == 0 {
		return "", unix.ELOOP
	}
	dest, err := os.Readlink(file)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(filepath.Dir(file), dest)
	}
	return resolveLabelPath(dest, links-1)
}

func labelTarget(file string) (string, error) {
	target, err := resolveLabelPath(file, 40)
	if err != nil {
		return "", fmt.Errorf("cannot resolve label map %s: %w", file, err)
	}
	if info, err := os.Stat(target); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0222 == 0 || unix.Access(target, unix.W_OK) != nil {
			return "", fmt.Errorf("label map target %s is not a writable regular file", target)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("cannot inspect label map target %s: %w", target, err)
	}

	// Missing directories will be created under the nearest existing parent.
	for dir := filepath.Dir(target); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if os.IsNotExist(err) && filepath.Dir(dir) != dir {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("cannot inspect label map parent %s: %w", dir, err)
		}
		if !info.IsDir() || info.Mode().Perm()&0222 == 0 || unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
			return "", fmt.Errorf("label map target %s has an unwritable parent %s", target, dir)
		}
		return target, nil
	}
}

func (m *locationMap) save(file, target string) error {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(m.doc); err != nil {
		return fmt.Errorf("cannot encode label map %s", target)
	}
	if err := encoder.Close(); err != nil {
		return fmt.Errorf("cannot encode label map %s", target)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".dot-labels-*")
	if err != nil {
		return fmt.Errorf("cannot create replacement for label map %s: %w", target, err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot set permissions for label map %s: %w", target, err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot write label map %s: %w", target, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot close replacement for label map %s: %w", target, err)
	}
	confirmed, err := labelTarget(file)
	if err != nil {
		return err
	}
	if confirmed != target {
		return fmt.Errorf("label map target changed at %s", file)
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return fmt.Errorf("cannot replace label map %s: %w", target, err)
	}
	return nil
}

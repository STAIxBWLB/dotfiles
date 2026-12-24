package aimodels

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// KeySource is where an agent's config says its API key lives.
type KeySource struct {
	File    string // OpenCode whole-file reference, read only for a probe
	Env     string // env var the agent config names; empty if none
	Literal string // key written in the config; never printed or stored
	DotEnv  string // absolute fallback file for Env: Qwen's .env or a valid jcode filename under JCODE_HOME/config/jcode or the platform config directory
}

// Target is the endpoint and model one agent is configured to use.
type Target struct {
	Agent   string // "qwen", "pi", "jcode", "opencode"
	BaseURL string // as configured, e.g. http://host:port/v1
	Model   string // model id sent to the endpoint
	Label   string // display name from the agent config, may be empty
	Key     KeySource
	Source  string // config file the target came from
	// A non-nil command records pi's `!` even when no text follows it.
	// Only a probe runs it. Its text must stay out of reports and state.
	keyCommand *string
	// headers are opencode provider headers, resolved only by a probe.
	headers []providerHeader
}

// providerHeader is one opencode provider header. The value is kept in its
// unresolved form ({env:NAME}, {file:path} or a literal) and is never printed.
type providerHeader struct {
	Name   string
	Value  KeySource
	Source string // config file that set this header
	broken bool   // a form discovery cannot resolve, such as a mixed substitution
}

// DiscoveryError identifies the agent without exposing any extra config text.
type DiscoveryError struct {
	Agent string
	Err   error
}

func (e *DiscoveryError) Error() string { return e.Err.Error() }
func (e *DiscoveryError) Unwrap() error { return e.Err }

// Discover reads each agent's config under home, honoring the home override
// each agent itself honors (QWEN_HOME, PI_CODING_AGENT_DIR, JCODE_HOME,
// OPENCODE_CONFIG_DIR) and XDG_CONFIG_HOME. A missing config yields no target;
// an unreadable or malformed one yields an error naming the file, and the
// other agents are still read.
func Discover(home string, getenv func(string) string) ([]Target, []error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var targets []Target
	var errs []error
	add := func(agent string, found []Target, err error) {
		targets = append(targets, found...)
		if err != nil {
			errs = append(errs, &DiscoveryError{agent, err})
		}
	}
	agents := []struct {
		name     string
		variable string
		fallback string
		read     func(string) ([]Target, error)
	}{
		{"qwen", "QWEN_HOME", filepath.Join(home, ".qwen"), discoverQwen},
		{"pi", "PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"), discoverPi},
	}
	for _, agent := range agents {
		dir, err := agentHome(getenv(agent.variable), agent.variable, home, agent.fallback)
		if err != nil {
			add(agent.name, nil, err)
			continue
		}
		found, err := agent.read(dir)
		add(agent.name, found, err)
	}
	// Even an explicit JCODE_HOME of ~/.jcode changes the env file root.
	override := getenv("JCODE_HOME")
	dir, err := agentHome(override, "JCODE_HOME", home, filepath.Join(home, ".jcode"))
	if err != nil {
		add("jcode", nil, err)
	} else {
		found, err := discoverJcode(dir, jcodeEnvDir(home, override, getenv("XDG_CONFIG_HOME"), runtime.GOOS))
		add("jcode", found, err)
	}
	found, err := discoverOpencode(home, getenv)
	add("opencode", found, err)
	return targets, errs
}

// utf8BOM is the byte order mark pi strips from the files it parses.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// tildeExpanded are the overrides whose agent expands a leading `~` itself, so
// the value does name a directory that agent reads: `dot ai suite doctor`
// expands QWEN_HOME, and pi's getAgentDir runs PI_CODING_AGENT_DIR through its
// expandTildePath. JCODE_HOME is taken as written, by jcode and by that
// command alike.
var tildeExpanded = map[string]bool{
	"QWEN_HOME":           true,
	"PI_CODING_AGENT_DIR": true,
}

// agentHome is the directory an agent keeps its config in. An unset override
// leaves the home-relative default. A leading `~` is expanded for the overrides
// whose agent expands it (see tildeExpanded), and taken as written for the rest.
// An override that is set but not absolute names no directory discovery can
// read, so it is reported rather than answered with the default one, which is
// not the directory the agent reads.
//
// getenv answers the empty string for an unset variable and for one set to the
// empty string alike, so an empty override is resolved as unset.
func agentHome(override, variable, home, fallback string) (string, error) {
	if override == "" {
		return fallback, nil
	}
	if tildeExpanded[variable] {
		if override == "~" {
			return home, nil
		}
		if rel, ok := strings.CutPrefix(override, "~/"); ok {
			return filepath.Join(home, rel), nil
		}
	}
	if !filepath.IsAbs(override) {
		return "", fmt.Errorf("%s is relative (%q); set it to an absolute directory or unset it so discovery reads %s", variable, override, fallback)
	}
	return filepath.Clean(override), nil
}

type qwenSettings struct {
	Model struct {
		Name string `json:"name"`
		// BaseURL is a pointer because qwen-code tells an absent key from an
		// empty one: it narrows the candidate pool whenever the key is set,
		// and persists an empty string rather than dropping the key.
		BaseURL *string `json:"baseUrl"`
	} `json:"model"`
	Security struct {
		Auth struct {
			SelectedType string `json:"selectedType"`
			BaseURL      string `json:"baseUrl"`
		} `json:"auth"`
	} `json:"security"`
	ModelProviders   qwenProviders     `json:"modelProviders"`
	ProviderProtocol map[string]string `json:"providerProtocol"`
}

// endpoint applies Qwen's fallback for a model entry without a base URL.
func (s qwenSettings) endpoint(entryBaseURL string) string {
	if entryBaseURL != "" {
		return entryBaseURL
	}
	if s.Model.BaseURL != nil && *s.Model.BaseURL != "" {
		return *s.Model.BaseURL
	}
	return s.Security.Auth.BaseURL
}

// qwenProviders is modelProviders kept in the order the file lists it.
// qwen-code walks Object.entries(modelProviders), so file order is what picks
// the family a model id resolves to and what breaks a tie between families; a
// Go map would answer alphabetically and report another family's endpoint and
// key whenever two families name the same model.
type qwenProviders struct {
	families []string
	raw      map[string]json.RawMessage
}

// UnmarshalJSON reads the object's keys in file order. A repeated family keeps
// the place it first appeared in and the value written last, the object
// JSON.parse builds for qwen-code to read.
func (p *qwenProviders) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if token == nil {
		*p = qwenProviders{}
		return nil
	}
	if token != json.Delim('{') {
		// Report the JSON type without echoing a potentially sensitive value.
		kind := "array"
		switch token.(type) {
		case string:
			kind = "string"
		case json.Number:
			kind = "number"
		case bool:
			kind = "boolean"
		}
		return fmt.Errorf("modelProviders has JSON type %s. Use an object of family lists or null", kind)
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		family := key.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		if p.raw == nil {
			p.raw = make(map[string]json.RawMessage)
		}
		if _, seen := p.raw[family]; !seen {
			p.families = append(p.families, family)
		}
		p.raw[family] = raw
	}
	return nil
}

type qwenProvider struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	BaseURL string `json:"baseUrl"`
	EnvKey  string `json:"envKey"`
	APIKey  string `json:"apiKey"`
	WireAPI string `json:"wireApi"`
}

// qwenAuthTypes are the provider family names qwen-code accepts; a family
// outside them configures nothing qwen-code can reach.
var qwenAuthTypes = map[string]bool{
	"openai":            true,
	"openai-responses":  true,
	"qwen-oauth":        true,
	"qwen-subscription": true,
	"gemini":            true,
	"vertex-ai":         true,
	"anthropic":         true,
}

// qwenFamilyProtocol is the protocol a provider family resolves to: its
// providerProtocol override, validated against the auth types qwen-code knows.
func qwenFamilyProtocol(family string, protocols map[string]string) string {
	protocol, ok := protocols[family]
	if !ok {
		protocol = family
	}
	if !qwenAuthTypes[protocol] {
		return ""
	}
	return protocol
}

// qwenModelProtocol applies the entry's wireApi the way qwen-code applies it:
// only an OpenAI-compatible family is reinterpreted, and a pairing qwen-code
// rejects resolves to no protocol rather than a guess.
func qwenModelProtocol(protocol string, entry qwenProvider) string {
	if protocol == "" || entry.WireAPI == "" {
		return protocol
	}
	if !qwenOpenAIProtocol(protocol) {
		return ""
	}
	switch entry.WireAPI {
	case "responses":
		return "openai-responses"
	case "chat-completions":
		return "openai"
	}
	return ""
}

func qwenOpenAIProtocol(protocol string) bool {
	return protocol == "openai" || protocol == "openai-responses"
}

type qwenCandidate struct {
	family   string
	entry    qwenProvider
	protocol string
}

// qwenSelection is the entry qwen-code resolves the persisted selection to,
// and the auth type it resolves that selection as; the index is -1 when no
// entry speaks that type. Under an OpenAI-compatible selection every
// OpenAI-compatible entry the model id names joins one pool, and inside it the
// selected type outranks the first entry. The pool picks the entry itself:
// reporting only its auth type would let the first entry of that type answer
// for a later one of the same type, with the wrong endpoint and key.
func qwenSelection(settings qwenSettings, candidates []qwenCandidate) (int, string) {
	selected := settings.Security.Auth.SelectedType
	if !qwenOpenAIProtocol(selected) {
		if selected == "" {
			return -1, ""
		}
		for i, c := range candidates {
			if c.protocol == selected {
				return i, selected
			}
		}
		return -1, selected
	}
	var pool []int
	for i, c := range candidates {
		// An entry joins when it already speaks the selected protocol, or when
		// it says so with its own wireApi or its family's responses protocol.
		if c.protocol == selected ||
			(qwenOpenAIProtocol(c.protocol) &&
				(c.entry.WireAPI != "" || qwenFamilyProtocol(c.family, settings.ProviderProtocol) == "openai-responses")) {
			pool = append(pool, i)
		}
	}
	for _, i := range pool {
		if candidates[i].protocol == selected {
			return i, selected
		}
	}
	if len(pool) > 0 {
		return pool[0], candidates[pool[0]].protocol
	}
	return -1, selected
}

func discoverQwen(dir string) ([]Target, error) {
	path := filepath.Join(dir, "settings.json")
	data, present, err := readAgentFile(path)
	if err != nil || !present {
		return nil, err
	}
	var settings qwenSettings
	// qwen-code loads settings.json with JSON.parse(stripJsonComments(
	// stripUtf8Bom(raw))), so a comment or a byte order mark it accepts cannot
	// be a file discovery calls malformed.
	document, err := stripJSONComments(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if err != nil {
		return nil, unreadableConfig(path, err)
	}
	if err := json.Unmarshal(document, &settings); err != nil {
		return nil, unreadableConfig(path, err)
	}
	if settings.Model.Name == "" {
		return nil, nil
	}
	entry := qwenSelectedEntry(settings)
	target := Target{
		Agent: "qwen", Model: settings.Model.Name, Source: path,
		BaseURL: settings.endpoint(entry.BaseURL), Label: entry.Name,
		Key: KeySource{Env: entry.EnvKey, Literal: entry.APIKey},
	}
	if target.Key.Env != "" {
		target.Key.DotEnv = filepath.Join(dir, ".env")
	}
	if target.BaseURL == "" {
		return nil, nil
	}
	return []Target{target}, nil
}

func qwenSelectedEntry(settings qwenSettings) qwenProvider {
	// The entry is the one qwen-code picks: the model id and the persisted
	// endpoint name it, and the selected auth type chooses between entries of
	// the same id. Both walks are in file order, the order qwen-code's
	// Object.entries answers in.
	var candidates []qwenCandidate
	for _, family := range settings.ModelProviders.families {
		protocol := qwenFamilyProtocol(family, settings.ProviderProtocol)
		var entries []qwenProvider
		// A family whose value is not an array configures nothing qwen-code can
		// read, and skipping it keeps one unknown family from failing the file
		// and hiding the families that are readable.
		if err := json.Unmarshal(settings.ModelProviders.raw[family], &entries); err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.ID != settings.Model.Name {
				continue
			}
			// qwen-code reads the entry by model id plus endpoint — the
			// endpoint is part of its registry key — so an entry naming
			// another endpoint is not this model's entry, and a configured
			// endpoint no entry names leaves none of them.
			if settings.Model.BaseURL != nil && entry.BaseURL != *settings.Model.BaseURL {
				continue
			}
			candidates = append(candidates, qwenCandidate{family: family, entry: entry, protocol: qwenModelProtocol(protocol, entry)})
		}
	}
	chosen, authType := qwenSelection(settings, candidates)
	if chosen < 0 && authType == "" && len(candidates) > 0 {
		// Without a selected type qwen-code starts from the environment; one
		// family leaves nothing to choose between, so its entry stands in for
		// it.
		authType = candidates[0].protocol
		for _, c := range candidates[1:] {
			if c.protocol != authType {
				authType = ""
				break
			}
		}
		if authType != "" {
			chosen = 0
		}
	}
	if chosen >= 0 {
		return candidates[chosen].entry
	}
	return qwenProvider{}
}

type piSettings struct {
	DefaultProvider string `json:"defaultProvider"`
	DefaultModel    string `json:"defaultModel"`
}

type piModels struct {
	Providers map[string]piProvider `json:"providers"`
}

type piProvider struct {
	Name    *string   `json:"name"`
	BaseURL string    `json:"baseUrl"`
	APIKey  string    `json:"apiKey"`
	Models  []piModel `json:"models"`
}

type piModel struct {
	ID      string  `json:"id"`
	Name    *string `json:"name"`
	BaseURL string  `json:"baseUrl"`
}

func discoverPi(dir string) ([]Target, error) {
	settingsPath := filepath.Join(dir, "settings.json")
	data, present, err := readAgentFile(settingsPath)
	if err != nil || !present {
		return nil, err
	}
	var settings piSettings
	if err := json.Unmarshal(bytes.TrimPrefix(data, utf8BOM), &settings); err != nil {
		return nil, unreadableConfig(settingsPath, err)
	}
	if settings.DefaultProvider == "" || settings.DefaultModel == "" {
		return nil, nil
	}
	modelsPath := filepath.Join(dir, "models.json")
	data, present, err = readAgentFile(modelsPath)
	if err != nil || !present {
		return nil, err
	}
	var models piModels
	if err := json.Unmarshal(piJSON(data), &models); err != nil {
		return nil, unreadableConfig(modelsPath, err)
	}
	provider, ok := models.Providers[settings.DefaultProvider]
	if !ok {
		return nil, nil
	}
	target := Target{Agent: "pi", BaseURL: provider.BaseURL, Model: settings.DefaultModel, Source: modelsPath}
	if command, ok := strings.CutPrefix(provider.APIKey, "!"); ok {
		target.keyCommand = &command
	}
	target.Key = piKey(provider.APIKey)
	for _, model := range provider.Models {
		if model.ID != settings.DefaultModel {
			continue
		}
		target.Label = nameValue(model.Name)
		// pi resolves the endpoint as the model entry's baseUrl, else the
		// provider's, so a model entry naming one is the endpoint pi calls.
		if model.BaseURL != "" {
			target.BaseURL = model.BaseURL
		}
		break
	}
	if target.BaseURL == "" {
		return nil, nil
	}
	return []Target{target}, nil
}

// piKey recognizes pi's `$NAME` and `${NAME}` environment references and
// undoes the `$$` and `$!` escapes in literal keys. For a leading `!`,
// discoverPi keeps the full command text after `!` in Target.keyCommand
// for probing and leaves KeySource empty. Never persist, report or log
// the command text.
func piKey(value string) KeySource {
	if value == "" || strings.HasPrefix(value, "!") {
		return KeySource{}
	}
	if name, ok := piEnvReference(value); ok {
		return KeySource{Env: name}
	}
	literal, expands := piLiteral(value)
	if expands {
		return KeySource{}
	}
	return KeySource{Literal: literal}
}

// piEnvReference reads a value that is exactly one reference, the only shape
// KeySource can name: pi interpolates every other mixture into the key it sends.
func piEnvReference(value string) (string, bool) {
	name, width, ok := piReferencePrefix(value)
	if !ok || width != len(value) {
		return "", false
	}
	return name, true
}

// piReferencePrefix reads one `$NAME` or `${NAME}` reference at the start of s
// and reports how many bytes it spans.
func piReferencePrefix(s string) (name string, width int, ok bool) {
	if !strings.HasPrefix(s, "$") {
		return "", 0, false
	}
	if inner, wrapped := strings.CutPrefix(s[1:], "{"); wrapped {
		closed := strings.IndexByte(inner, '}')
		if closed < 0 || !piEnvName(inner[:closed]) {
			return "", 0, false
		}
		return inner[:closed], closed + 3, true
	}
	end := 1
	for end < len(s) && piEnvChar(s[end]) {
		end++
	}
	if !piEnvName(s[1:end]) {
		return "", 0, false
	}
	return s[1:end], end, true
}

// piLiteral undoes pi's `$$` and `$!` escapes. expands reports that the value
// also holds a reference, so the key pi sends is not the text in the file.
func piLiteral(value string) (literal string, expands bool) {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '$' {
			out.WriteByte(value[i])
			continue
		}
		if i+1 < len(value) && (value[i+1] == '$' || value[i+1] == '!') {
			out.WriteByte(value[i+1])
			i++
			continue
		}
		if _, _, ok := piReferencePrefix(value[i:]); ok {
			return "", true
		}
		out.WriteByte('$')
	}
	return out.String(), false
}

// piEnvName reports whether pi accepts name as an environment variable name.
func piEnvName(name string) bool {
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !piEnvChar(name[i]) {
			return false
		}
	}
	return true
}

func piEnvChar(char byte) bool {
	return char == '_' || char >= '0' && char <= '9' || char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z'
}

// envReference reads the `{env:NAME}` form opencode accepts.
func envReference(value string) (string, bool) {
	const prefix = "{env:"
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, "}") {
		return "", false
	}
	name := strings.TrimSpace(value[len(prefix) : len(value)-1])
	// A name that holds `}` means two references were written back to back, so
	// this value is not one reference and holds no key.
	if name == "" || strings.ContainsRune(name, '}') {
		return "", false
	}
	return name, true
}

func jcodeEnvDir(home, override, xdg, goos string) string {
	if override != "" {
		return filepath.Join(override, "config", "jcode")
	}
	if goos == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "jcode")
	}
	if !filepath.IsAbs(xdg) {
		xdg = filepath.Join(home, ".config")
	}
	return filepath.Join(xdg, "jcode")
}

var jcodeEnvFilename = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func discoverJcode(dir, envDir string) ([]Target, error) {
	path := filepath.Join(dir, "config.toml")
	data, present, err := readAgentFile(path)
	if err != nil || !present {
		return nil, err
	}
	config, err := jcodeTables(data)
	if err != nil {
		return nil, unreadableConfig(path, err)
	}
	provider := config.scalars["provider"]["default_provider"]
	if provider == "" {
		return nil, nil
	}
	table := config.scalars["providers."+provider]
	model := config.scalars["provider"]["default_model"]
	if model == "" {
		model = table["default_model"]
	}
	baseURL := table["base_url"]
	if baseURL == "" || model == "" {
		return nil, nil
	}
	target := Target{Agent: "jcode", BaseURL: baseURL, Model: model, Source: path}
	for _, entry := range config.models["providers."+provider+".models"] {
		if entry["id"] == model {
			target.Label = entry["name"]
			break
		}
	}
	target.Key = KeySource{Env: table["api_key_env"], Literal: table["api_key"]}
	// Validate before joining: cleaning a path could hide a rejected slash.
	if name := table["env_file"]; jcodeEnvFilename.MatchString(name) {
		target.Key.DotEnv = filepath.Join(envDir, name)
	}
	return []Target{target}, nil
}

type opencodeSettings struct {
	Model    string                      `json:"model"`
	Provider map[string]opencodeProvider `json:"provider"`
}

type opencodeProvider struct {
	Name    *string `json:"name"`
	Options struct {
		BaseURL string            `json:"baseURL"`
		APIKey  string            `json:"apiKey"`
		Headers map[string]string `json:"headers"`
	} `json:"options"`
	Models map[string]opencodeModel `json:"models"`
}

type opencodeModel struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

func opencodeConfigDir(home string, getenv func(string) string) (string, error) {
	// The XDG base directory specification treats a relative value as invalid,
	// so home's .config answers in its place. OPENCODE_CONFIG_DIR replaces that
	// global directory outright rather than layering over it (#626), and a
	// relative one names nothing opencode reads.
	configHome := getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(configHome) {
		configHome = filepath.Join(home, ".config")
	}
	dir := filepath.Join(configHome, "opencode")
	if override := getenv("OPENCODE_CONFIG_DIR"); override != "" {
		if !filepath.IsAbs(override) {
			return "", fmt.Errorf("OPENCODE_CONFIG_DIR is relative (%q); set it to an absolute directory or unset it so discovery reads %s", override, dir)
		}
		dir = filepath.Clean(override)
	}
	return dir, nil
}

var opencodeConfigFiles = [...]string{"config.json", "opencode.json", "opencode.jsonc"}

func discoverOpencode(home string, getenv func(string) string) ([]Target, error) {
	dir, err := opencodeConfigDir(home, getenv)
	if err != nil {
		return nil, err
	}
	// opencode merges config.json, then opencode.json, then opencode.jsonc, so a
	// key set in a later file wins. Discovery reads them in that order and keeps
	// the file each provider's endpoint came from, which is the file a person
	// edits when the reported endpoint is wrong.
	settings := opencodeSettings{Provider: map[string]opencodeProvider{}}
	endpointSource := map[string]string{}
	headerSource := map[string]map[string]string{}
	for _, name := range opencodeConfigFiles {
		path := filepath.Join(dir, name)
		data, present, err := readAgentFile(path)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		var layer opencodeSettings
		document, err := jsoncDocument(data)
		if err != nil {
			return nil, unreadableConfig(path, err)
		}
		if err := json.Unmarshal(document, &layer); err != nil {
			return nil, unreadableConfig(path, err)
		}
		mergeOpencode(&settings, layer, path, endpointSource, headerSource)
	}
	return opencodeTarget(settings, endpointSource, headerSource, home), nil
}

// mergeOpencode layers one opencode config file over what the earlier files
// set. Only the keys discovery reports are merged: the selected model, and each
// provider's endpoint, key, headers (per header name) and model labels.
// headerSource records the file each provider header came from.
func mergeOpencode(into *opencodeSettings, layer opencodeSettings, path string, endpointSource map[string]string, headerSource map[string]map[string]string) {
	if layer.Model != "" {
		into.Model = layer.Model
	}
	for providerName, provider := range layer.Provider {
		current := into.Provider[providerName]
		if provider.Name != nil {
			current.Name = provider.Name
		}
		if provider.Options.BaseURL != "" {
			current.Options.BaseURL = provider.Options.BaseURL
			endpointSource[providerName] = path
		}
		if provider.Options.APIKey != "" {
			current.Options.APIKey = provider.Options.APIKey
		}
		// HTTP field names are case-insensitive, so a later layer that
		// spells a header differently still replaces the earlier one. Within
		// one file, spellings apply in sorted order so the result is stable.
		spellings := make([]string, 0, len(provider.Options.Headers))
		for name := range provider.Options.Headers {
			spellings = append(spellings, name)
		}
		sort.Strings(spellings)
		for _, spelling := range spellings {
			value := provider.Options.Headers[spelling]
			name := http.CanonicalHeaderKey(spelling)
			if current.Options.Headers == nil {
				current.Options.Headers = map[string]string{}
			}
			if headerSource[providerName] == nil {
				headerSource[providerName] = map[string]string{}
			}
			current.Options.Headers[name] = value
			headerSource[providerName][name] = path
		}
		for modelKey, model := range provider.Models {
			merged := current.Models[modelKey]
			if model.ID != "" {
				merged.ID = model.ID
			}
			if model.Name != nil && *model.Name != "" {
				merged.Name = model.Name
			}
			if current.Models == nil {
				current.Models = map[string]opencodeModel{}
			}
			current.Models[modelKey] = merged
		}
		into.Provider[providerName] = current
	}
}

func opencodeTarget(settings opencodeSettings, endpointSource map[string]string, headerSource map[string]map[string]string, home string) []Target {
	providerName, modelKey, ok := strings.Cut(settings.Model, "/")
	if !ok || providerName == "" || modelKey == "" {
		return nil
	}
	provider, ok := settings.Provider[providerName]
	// A catalog provider configures no endpoint, so there is nothing to report.
	if !ok || provider.Options.BaseURL == "" {
		return nil
	}
	target := Target{Agent: "opencode", BaseURL: provider.Options.BaseURL, Model: modelKey, Source: endpointSource[providerName]}
	if model, ok := provider.Models[modelKey]; ok {
		if model.ID != "" {
			target.Model = model.ID
		}
		target.Label = nameValue(model.Name)
	}
	// All merged layers live in the same config directory. Keep only the
	// path until a probe is requested. Mixed substitutions stay unsupported.
	target.Key, _ = opencodeValue(provider.Options.APIKey, target.Source, home)
	names := make([]string, 0, len(provider.Options.Headers))
	for name := range provider.Options.Headers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		source := headerSource[providerName][name]
		value, ok := opencodeValue(provider.Options.Headers[name], source, home)
		target.headers = append(target.headers, providerHeader{Name: name, Value: value, Source: source, broken: !ok})
	}
	return []Target{target}
}

// opencodeValue reads the value forms opencode accepts for a key or header:
// exactly one {env:NAME}, exactly one {file:path} (~/, absolute or relative to
// the config file that set it), or a literal without `{`. ok is false for any
// other nonempty form.
func opencodeValue(value, configFile, home string) (KeySource, bool) {
	if name, ok := envReference(value); ok {
		return KeySource{Env: name}, true
	}
	if ref, ok := strings.CutPrefix(value, "{file:"); ok {
		if path, whole := strings.CutSuffix(ref, "}"); whole && !strings.ContainsRune(path, '}') {
			switch {
			case strings.HasPrefix(path, "~/"):
				return KeySource{File: filepath.Join(home, path[2:])}, true
			case filepath.IsAbs(path):
				return KeySource{File: path}, true
			case path != "":
				return KeySource{File: filepath.Join(filepath.Dir(configFile), path)}, true
			}
		}
		return KeySource{}, false
	}
	if !strings.Contains(value, "{") {
		return KeySource{Literal: value}, true
	}
	return KeySource{}, false
}

var errAgentFileTooLarge = errors.New("file larger than 4 MiB. To retry, trim the file or move it aside")

// readAgentFile reads bounded regular files. Open nonblocking so a FIFO
// cannot stall discovery or key lookup before the probe timeout starts.
func readAgentFile(path string) (data []byte, present bool, err error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		// The os error starts with the path, so only the next step is added
		// here; repeating the path would print it twice.
		return nil, false, fmt.Errorf("%w; check that the file is readable so discovery includes this agent", err)
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("cannot read %s as a regular file. Choose a regular file and check that the file is readable", path)
	}
	data, err = io.ReadAll(io.LimitReader(file, (4<<20)+1))
	if err != nil {
		return nil, false, fmt.Errorf("%w; check that the file is readable so discovery includes this agent", err)
	}
	if len(data) > 4<<20 {
		return nil, false, fmt.Errorf("%s: %w", path, errAgentFileTooLarge)
	}
	return data, true, nil
}

// unreadableConfig names the file and the next step: discovery leaves this
// agent out until the file parses.
func unreadableConfig(path string, err error) error {
	return fmt.Errorf("%s: %w; fix the file so discovery reads this agent again", path, err)
}

// jsoncDocument strips the comments and trailing commas opencode accepts
// (JSONC), leaving everything else byte for byte so json errors still point at
// the original text.
func jsoncDocument(data []byte) ([]byte, error) {
	stripped, err := stripJSONComments(data)
	if err != nil {
		return nil, err
	}
	return stripTrailingCommas(stripped), nil
}

// piJSON reads a pi file the way pi does: the byte order mark and `//` line
// comments go, and so does a comma before a closing bracket. pi leaves a block
// comment where it is, so one still fails to parse here exactly where pi's own
// parse fails.
func piJSON(data []byte) []byte {
	return stripTrailingCommas(stripLineComments(bytes.TrimPrefix(data, utf8BOM)))
}

// stripTrailingCommas drops a comma that sits just before a closing bracket,
// the trailing commas pi and opencode accept and strict JSON does not.
func stripTrailingCommas(data []byte) []byte {
	return stripConfigCommas(data, false)
}

func stripConfigCommas(data []byte, preserveOffsets bool) []byte {
	out := make([]byte, 0, len(data))
	inString, escaped := false, false
	for i := 0; i < len(data); i++ {
		char := data[i]
		if inString {
			out = append(out, char)
			switch {
			case escaped:
				escaped = false
			case char == '\\':
				escaped = true
			case char == '"':
				inString = false
			}
			continue
		}
		if char == '"' {
			inString = true
			out = append(out, char)
			continue
		}
		if char == ',' {
			next := i + 1
			for next < len(data) && strings.ContainsRune(" \t\r\n", rune(data[next])) {
				next++
			}
			if next < len(data) && (data[next] == '}' || data[next] == ']') {
				if preserveOffsets {
					out = append(out, ' ')
				}
				continue
			}
		}
		out = append(out, char)
	}
	return out
}

// stripJSONComments removes the comments a JSONC document may carry, leaving
// everything else byte for byte so json errors still point at the original
// text. Trailing commas are left in place: only opencode accepts those.
func stripJSONComments(data []byte) ([]byte, error) {
	return stripComments(data, true, false)
}

// stripLineComments removes `//` comments only, the comment form pi's loader
// accepts, and leaves a block comment for the decoder to refuse.
func stripLineComments(data []byte) []byte {
	stripped, _ := stripComments(data, false, false)
	return stripped
}

func stripComments(data []byte, blocks, preserveOffsets bool) ([]byte, error) {
	stripped := make([]byte, 0, len(data))
	inString, escaped := false, false
	for i := 0; i < len(data); i++ {
		char := data[i]
		if inString {
			stripped = append(stripped, char)
			switch {
			case escaped:
				escaped = false
			case char == '\\':
				escaped = true
			case char == '"':
				inString = false
			}
			continue
		}
		switch {
		case char == '"':
			inString = true
			stripped = append(stripped, char)
		case char == '/' && i+1 < len(data) && data[i+1] == '/':
			for i < len(data) && data[i] != '\n' {
				if preserveOffsets {
					stripped = append(stripped, ' ')
				}
				i++
			}
			if i < len(data) {
				stripped = append(stripped, '\n')
			}
		case blocks && char == '/' && i+1 < len(data) && data[i+1] == '*':
			end := bytes.Index(data[i+2:], []byte("*/"))
			if end < 0 {
				return nil, errors.New("unterminated block comment; close it with */")
			}
			if preserveOffsets {
				for _, b := range data[i : i+end+4] {
					if b != '\n' && b != '\r' {
						b = ' '
					}
					stripped = append(stripped, b)
				}
			}
			i += end + 3
		default:
			stripped = append(stripped, char)
		}
	}
	return stripped, nil
}

// jcodeConfig is the part of jcode's config.toml discovery reads: scalar keys
// by table path, and the models array of each provider.
type jcodeConfig struct {
	scalars map[string]map[string]string
	models  map[string][]map[string]string
}

// jcodeTables scans config.toml line by line. jcode's file holds plain tables,
// scalar values and arrays of tables; discovery reads scalars and the
// `[[providers.<name>.models]]` arrays, skips every other table and array of
// tables, and inside the tables it reads refuses a value it cannot read rather
// than guessing at it.
func jcodeTables(data []byte) (jcodeConfig, error) {
	config := jcodeConfig{scalars: map[string]map[string]string{}, models: map[string][]map[string]string{}}
	table := ""
	skipped := false
	depth := 0
	multiline := ""
	for number, raw := range strings.Split(string(data), "\n") {
		if multiline != "" {
			// Inside a multiline string of a table discovery skips: its body is
			// not TOML the scanner reads, so only the terminator ends it.
			if strings.Contains(raw, multiline) {
				multiline = ""
			}
			continue
		}
		// The comment goes first, so a `#` after a table header, a key or an
		// array element cannot hide a bracket or look like part of the header.
		line := strings.TrimSpace(stripTomlComment(raw))
		if terminator, multilineStart := jcodeMultiline(line); multilineStart {
			// The root is not a table discovery reads either, so a multiline
			// string there is skipped like one in [launch_hotkeys].
			if !skipped && table != "" {
				return config, fmt.Errorf("line %d: multiline strings are not supported", number+1)
			}
			// A table discovery does not read keeps its value whole; only an odd
			// number of terminators means it runs onto the following lines.
			if strings.Count(line, terminator)%2 == 1 {
				multiline = terminator
			}
			continue
		}
		if depth > 0 {
			depth += bracketDepth(line)
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[[") {
			if !strings.HasSuffix(line, "]]") {
				return config, fmt.Errorf("line %d: unterminated array table", number+1)
			}
			path := jcodeTablePath(line[2 : len(line)-2])
			if quotedProviderTable(path) {
				return config, fmt.Errorf("line %d: quoted array table names are not supported. Use bare provider and model table names", number+1)
			}
			segments := strings.Split(path, ".")
			if path == "providers" {
				return config, fmt.Errorf("line %d: providers written as an array of tables is not supported; spell each provider as a [providers.<name>] table", number+1)
			}
			if len(segments) != 3 || segments[0] != "providers" || segments[1] == "" || segments[2] != "models" {
				table, skipped = "", true
				continue
			}
			table, skipped = "providers."+segments[1]+".models", false
			config.models[table] = append(config.models[table], map[string]string{})
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return config, fmt.Errorf("line %d: unterminated table header", number+1)
			}
			table = jcodeTablePath(line[1 : len(line)-1])
			if table == "" {
				return config, fmt.Errorf("line %d: empty table header", number+1)
			}
			if table == "providers" {
				// An empty [providers] section is legal beside the
				// [providers.<name>] tables; a key inside it is refused below.
				skipped = false
				continue
			}
			if quotedProviderTable(table) {
				return config, fmt.Errorf("line %d: quoted table names are not supported. Use bare provider table names", number+1)
			}
			skipped = !jcodeTableRead(table)
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return config, fmt.Errorf("line %d: expected key = value", number+1)
		}
		if skipped {
			depth = bracketDepth(value)
			continue
		}
		if table == "" {
			// Discovery reads no root key, so a root key is skipped the way a
			// table it does not read is. The root-level provider tables are the
			// exception: written inline or as a dotted key they populate
			// nothing discovery reads, and dropping them would hide the
			// provider default_provider names.
			rootKey := strings.TrimSpace(key)
			inline := strings.HasPrefix(stripTomlComment(value), "{")
			switch {
			case rootKey == "provider" && inline:
				return config, fmt.Errorf("line %d: provider written as an inline table is not supported; spell it as a [provider] table", number+1)
			case rootKey == "providers" && inline:
				return config, fmt.Errorf("line %d: providers written as an inline table is not supported; spell each provider as a [providers.<name>] table", number+1)
			case rootKey == "provider" || strings.HasPrefix(rootKey, "provider."):
				return config, fmt.Errorf("line %d: root-level provider keys are not supported; spell the provider block as a [provider] table", number+1)
			case rootKey == "providers" || strings.HasPrefix(rootKey, "providers."):
				return config, fmt.Errorf("line %d: root-level provider keys are not supported; spell each provider as a [providers.<name>] table", number+1)
			}
			depth = bracketDepth(value)
			continue
		}
		if table == "providers" {
			// jcode reads [providers] as the map of its provider tables. An
			// entry written inline or as a dotted key is a shape discovery
			// cannot read, and dropping it would hide the provider that
			// default_provider names.
			return config, fmt.Errorf("line %d: provider entries under [providers] are not supported; spell each provider as a [providers.<name>] table", number+1)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return config, fmt.Errorf("line %d: empty key", number+1)
		}
		// A quoted or dotted key is stored under a path discovery never looks
		// up, so in a table it reads it is refused instead of dropped.
		if strings.ContainsAny(key, `"'`) {
			return config, fmt.Errorf("line %d: quoted keys are not supported", number+1)
		}
		if strings.Contains(key, ".") {
			return config, fmt.Errorf("line %d: dotted keys are not supported", number+1)
		}
		value = stripTomlComment(value)
		if jcodeScalarKey(key) && (strings.HasPrefix(value, "{") || strings.HasPrefix(value, "[")) {
			// Discovery reports this key as one string, so a table or an array
			// in its place is refused rather than reported as the value.
			return config, fmt.Errorf("line %d: %s holds an inline table or an array; discovery reads this key as one string", number+1, key)
		}
		parsed, err := jcodeValue(value)
		if err != nil {
			return config, fmt.Errorf("line %d: %w", number+1, err)
		}
		depth = bracketDepth(value)
		if strings.HasSuffix(table, ".models") && len(config.models[table]) > 0 {
			entries := config.models[table]
			entries[len(entries)-1][key] = parsed
			continue
		}
		if config.scalars[table] == nil {
			config.scalars[table] = map[string]string{}
		}
		config.scalars[table][key] = parsed
	}
	return config, nil
}

// jcodeTablePath normalizes a table path: TOML allows spaces around the dots
// of a header, and discovery matches the segments rather than the spacing.
func jcodeTablePath(path string) string {
	segments := strings.Split(path, ".")
	for index, segment := range segments {
		segments[index] = strings.TrimSpace(segment)
	}
	return strings.Join(segments, ".")
}

// Decide from the first segment before counting dots inside quoted names.
func quotedProviderTable(table string) bool {
	root, _, _ := strings.Cut(table, ".")
	root = strings.Trim(root, `"'`)
	return (root == "provider" || root == "providers") && strings.ContainsAny(table, `"'`)
}

// jcodeTableRead reports whether discovery looks keys up in table: the provider
// block or one provider's own table. Every other table jcode keeps for its own
// purposes is skipped whole, so a key shape or a value it allows there cannot
// fail a file discovery could otherwise read.
func jcodeTableRead(table string) bool {
	if table == "provider" {
		return true
	}
	segments := strings.Split(table, ".")
	return len(segments) == 2 && segments[0] == "providers" && segments[1] != ""
}

// jcodeScalarKey reports whether discovery reads this key as one string: the
// provider selection, a provider's own keys, and the id and name of one model.
// An array under any other key is jcode's own business and stays readable.
func jcodeScalarKey(key string) bool {
	switch key {
	case "default_provider", "default_model", "base_url", "api_key", "api_key_env", "env_file", "id", "name":
		return true
	}
	return false
}

// jcodeMultiline reports the terminator of a multiline string on line.
func jcodeMultiline(line string) (terminator string, found bool) {
	for _, candidate := range []string{`"""`, "'''"} {
		if strings.Contains(line, candidate) {
			return candidate, true
		}
	}
	return "", false
}

// jcodeValue unquotes one TOML scalar. A value the scanner cannot read is an
// error, never a guess.
func jcodeValue(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("empty value")
	}
	switch value[0] {
	case '"':
		unquoted, err := strconv.Unquote(value)
		if err != nil {
			return "", errors.New("invalid quoted string")
		}
		return unquoted, nil
	case '\'':
		if len(value) < 2 || value[len(value)-1] != '\'' {
			return "", errors.New("invalid literal string")
		}
		return value[1 : len(value)-1], nil
	}
	return value, nil
}

// stripTomlComment cuts a trailing `#` comment that sits outside a string, so a
// `#` inside a value, escaped or not, stays part of it.
func stripTomlComment(value string) string {
	quote := byte(0)
	escaped := false
	for i := 0; i < len(value); i++ {
		char := value[i]
		if quote != 0 {
			switch {
			case escaped:
				escaped = false
			case quote == '"' && char == '\\':
				escaped = true
			case char == quote:
				quote = 0
			}
			continue
		}
		switch char {
		case '"', '\'':
			quote = char
		case '#':
			return strings.TrimSpace(value[:i])
		}
	}
	return strings.TrimSpace(value)
}

// bracketDepth counts the brackets a value leaves open, so a multi-line array
// is skipped instead of read as unsupported lines.
func bracketDepth(value string) int {
	quote := byte(0)
	escaped := false
	depth := 0
	for i := 0; i < len(value); i++ {
		char := value[i]
		if quote != 0 {
			switch {
			case escaped:
				escaped = false
			case quote == '"' && char == '\\':
				escaped = true
			case char == quote:
				quote = 0
			}
			continue
		}
		switch char {
		case '"', '\'':
			quote = char
		case '[':
			depth++
		case ']':
			depth--
		}
	}
	return depth
}

// openCodeLayer retains the original document and the origin of each
// provider key and reference. Keeping layers separate lets rename detect
// duplicate definitions and edit references that a later layer overrides.
type openCodeLayer struct {
	path       string
	data       []byte
	tree       *jsonConfigNode
	model      string
	providers  map[string]opencodeProvider
	references []openCodeReference
}

type openCodeReference struct {
	path  []string
	node  *jsonConfigNode
	value string
	model bool
}

func readOpenCodeLayer(path string, data []byte) (openCodeLayer, error) {
	layer := openCodeLayer{path: path, data: data}
	doc, err := configJSONDocument(data, openCodeJSONC)
	if err != nil {
		return layer, configNameError(path, errConfigSyntax)
	}
	tree := parseConfigJSON(doc)
	if tree.kind != '{' {
		return layer, configNameError(path, errConfigSyntax)
	}
	layer.tree = tree
	for _, field := range []string{"providers", "agents", "commands"} {
		if tree.children[field] != nil {
			return layer, openCodeV1Only(path, field)
		}
	}
	if experimental := tree.children["experimental"]; experimental != nil {
		for _, name := range []string{"image_generate", "video_generate"} {
			if feature := experimental.children[name]; feature != nil {
				if model := feature.children["model"]; model != nil && model.kind == '{' {
					return layer, openCodeV1Only(path, "experimental."+name+".model")
				}
			}
		}
	}
	add := func(node *jsonConfigNode, field []string, model bool) error {
		if node == nil {
			return nil
		}
		if model && node.kind == '{' {
			return openCodeV1Only(path, strings.Join(field, "."))
		}
		if node.duplicate || data[node.start] != '"' {
			return invalidOpenCodeField(path, field)
		}
		var value string
		_ = json.Unmarshal(data[node.start:node.end], &value)
		if len(field) == 1 && field[0] == "model" {
			layer.model = value
		}
		layer.references = append(layer.references, openCodeReference{field, node, value, model})
		return nil
	}
	for _, key := range []string{"model", "small_model"} {
		if err := add(tree.children[key], []string{key}, true); err != nil {
			return layer, err
		}
	}
	for _, key := range []string{"agent", "mode", "command", "provider"} {
		if entry := tree.children[key]; entry != nil && (entry.kind != '{' || entry.duplicate) {
			return layer, invalidOpenCodeField(path, []string{key})
		}
	}
	for _, key := range []string{"agent", "mode", "command"} {
		block := tree.children[key]
		if block == nil {
			continue
		}
		for _, id := range slices.Sorted(maps.Keys(block.children)) {
			entry := block.children[id]
			if entry.kind != '{' || entry.duplicate {
				return layer, invalidOpenCodeField(path, []string{key, id})
			}
			if err := add(entry.children["model"], []string{key, id, "model"}, true); err != nil {
				return layer, err
			}
		}
	}
	for _, key := range []string{"enabled_providers", "disabled_providers"} {
		block := tree.children[key]
		if block == nil {
			continue
		}
		if block.kind != '[' || block.duplicate {
			return layer, invalidOpenCodeField(path, []string{key})
		}
		for i := range len(block.children) {
			index := strconv.Itoa(i)
			if err := add(block.children[index], []string{key, index}, false); err != nil {
				return layer, err
			}
		}
	}
	if block := tree.children["provider"]; block != nil {
		for _, id := range slices.Sorted(maps.Keys(block.children)) {
			entry := block.children[id]
			if entry.kind != '{' || entry.duplicate {
				return layer, invalidOpenCodeField(path, []string{"provider", id})
			}
		}
		if err := json.Unmarshal(doc[block.start:block.end], &layer.providers); err != nil {
			return layer, invalidOpenCodeField(path, []string{"provider"})
		}
	}
	return layer, nil
}

func openCodeV1Only(path, field string) error {
	return fmt.Errorf("%s uses OpenCode V2 configuration at %s. This command supports only V1. Use a V1 config and retry", path, field)
}

func invalidOpenCodeField(path string, field []string) error {
	return fmt.Errorf("%s has an invalid or repeated OpenCode field %s. Check the V1 config shape and retry", path, configPointer(field))
}

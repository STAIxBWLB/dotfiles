package aimodels

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixturePath names a fixture by an absolute path: an override that points at
// a fixture directory has to be absolute, because a relative one is reported
// rather than followed, the way an agent's own relative override is.
func fixturePath(parts ...string) string {
	root, err := filepath.Abs("testdata")
	if err != nil {
		panic(err)
	}
	return filepath.Join(append([]string{root}, parts...)...)
}

func noEnv(string) string { return "" }

func TestDiscoverReadsEveryAgent(t *testing.T) {
	home := fixturePath("home")
	jcodeEnv := filepath.Join(home, ".config", "jcode", "lab.env")
	if runtime.GOOS == "darwin" {
		jcodeEnv = filepath.Join(home, "Library", "Application Support", "jcode", "lab.env")
	}
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{
		{
			Agent:   "qwen",
			BaseURL: "http://qwen.gateway.test:8443/v1",
			Model:   "coding",
			Label:   "Test Coding Combo (Alpha > Beta)",
			Key:     KeySource{Env: "QWEN_TEST_KEY", DotEnv: filepath.Join(home, ".qwen", ".env")},
			Source:  filepath.Join(home, ".qwen", "settings.json"),
		},
		{
			Agent:   "pi",
			BaseURL: "http://pi.gateway.test:8443/v1",
			Model:   "coding",
			Label:   "Test Coding Combo (Alpha > Beta)",
			Key:     KeySource{Env: "PI_TEST_KEY"},
			Source:  filepath.Join(home, ".pi", "agent", "models.json"),
		},
		{
			Agent:   "jcode",
			BaseURL: "http://jcode.gateway.test:8443/v1",
			Model:   "coding",
			Label:   "Test Coding Combo (Alpha > Beta)",
			Key:     KeySource{Env: "JCODE_TEST_KEY", DotEnv: jcodeEnv},
			Source:  filepath.Join(home, ".jcode", "config.toml"),
		},
		{
			Agent:   "opencode",
			BaseURL: "http://opencode.gateway.test:8443/v1",
			Model:   "vendor/coding-x",
			Label:   "Test Coding Combo (Alpha > Beta)",
			Key:     KeySource{Env: "OPENCODE_TEST_KEY"},
			Source:  filepath.Join(home, ".config", "opencode", "opencode.json"),
		},
	}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverMissingConfigYieldsNoTarget(t *testing.T) {
	targets, errs := Discover(t.TempDir(), noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("empty home yielded targets %#v, errors %v", targets, errs)
	}
}

func TestDiscoverMalformedConfigKeepsReading(t *testing.T) {
	home := fixturePath("malformed")
	targets, errs := Discover(home, noEnv)
	qwenFile := filepath.Join(home, ".qwen", "settings.json")
	jcodeFile := filepath.Join(home, ".jcode", "config.toml")
	for _, path := range []string{qwenFile, jcodeFile} {
		found := false
		for _, err := range errs {
			found = found || strings.Contains(err.Error(), path)
		}
		if !found {
			t.Errorf("no error names %s; got %v", path, errs)
		}
	}
	if len(errs) != 2 {
		t.Fatalf("want one error per malformed config, got %v", errs)
	}
	for _, err := range errs {
		if strings.Contains(err.Error(), "MALFORMED_TEST_TOKEN") {
			t.Errorf("error leaks the key value: %v", err)
		}
		if !strings.Contains(err.Error(), "fix the file so discovery reads this agent again") {
			t.Errorf("error names no next step: %v", err)
		}
	}
	want := []Target{
		{
			Agent:      "pi",
			BaseURL:    "http://malformed.gateway.test:8443/v1",
			Model:      "coding",
			Label:      "Malformed Neighbor Combo",
			Key:        KeySource{},
			Source:     filepath.Join(home, ".pi", "agent", "models.json"),
			keyCommand: new("security find-generic-password -s test-fixture -w"),
		},
		{
			Agent:   "opencode",
			BaseURL: "http://malformed.gateway.test:8443/v1",
			Model:   "vendor/coding-malformed",
			Label:   "Malformed Neighbor Combo",
			Key:     KeySource{Env: "MALFORMED_NEIGHBOR_KEY"},
			Source:  filepath.Join(home, ".config", "opencode", "opencode.json"),
		},
	}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverNilGetenvReadsProcessEnv(t *testing.T) {
	for _, name := range []string{"QWEN_HOME", "PI_CODING_AGENT_DIR", "JCODE_HOME", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	targets, errs := Discover(fixturePath("home"), nil)
	if len(errs) != 0 || len(targets) != 4 {
		t.Fatalf("nil getenv yielded %d targets, errors %v", len(targets), errs)
	}
}

func TestDiscoverOpencodeOverrides(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		host  string
		model string
		label string
		key   KeySource
		file  string
	}{
		{
			name: "OPENCODE_CONFIG_DIR wins over XDG_CONFIG_HOME",
			env: map[string]string{
				"OPENCODE_CONFIG_DIR": fixturePath("opencode-jsonc"),
				"XDG_CONFIG_HOME":     fixturePath("xdg"),
			},
			host:  "http://jsonc.gateway.test:8443/v1",
			model: "vendor/coding-jsonc",
			label: "JSONC Combo",
			key:   KeySource{Literal: "jsonc-literal-key"},
			file:  fixturePath("opencode-jsonc", "opencode.jsonc"),
		},
		{
			name:  "XDG_CONFIG_HOME relocates the config dir",
			env:   map[string]string{"XDG_CONFIG_HOME": fixturePath("xdg")},
			host:  "http://xdg.gateway.test:8443/v1",
			model: "vendor/coding-xdg",
			label: "XDG Combo",
			key:   KeySource{Env: "XDG_TEST_KEY"},
			file:  fixturePath("xdg", "opencode", "opencode.json"),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			getenv := func(name string) string { return c.env[name] }
			targets, errs := Discover(t.TempDir(), getenv)
			if len(errs) != 0 {
				t.Fatalf("Discover returned errors: %v", errs)
			}
			want := []Target{{Agent: "opencode", BaseURL: c.host, Model: c.model, Label: c.label, Key: c.key, Source: c.file}}
			if !reflect.DeepEqual(targets, want) {
				t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
			}
		})
	}
}

// TestDiscoverAgentHomeOverrides pins the agent-home overrides discovery
// resolves the way the agents themselves do: the variable moves where the agent
// keeps its config, and `~` means home for QWEN_HOME, which `dot ai suite
// doctor` expands, and for PI_CODING_AGENT_DIR, which pi's getAgentDir runs
// through its own expandTildePath. JCODE_HOME and OPENCODE_CONFIG_DIR are taken
// as written, so `~` there is the relative path it is.
func TestDiscoverAgentHomeOverrides(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, home string) (env map[string]string, want Target)
	}{
		{
			name: "QWEN_HOME relocates qwen settings",
			setup: func(t *testing.T, home string) (map[string]string, Target) {
				dir := filepath.Join(home, "qwen-alt")
				writeFixture(t, filepath.Join(dir, "settings.json"),
					`{"model": {"name": "coding", "baseUrl": "http://qwen-home.gateway.test:8443/v1"}}`)
				return map[string]string{"QWEN_HOME": dir}, Target{
					Agent: "qwen", BaseURL: "http://qwen-home.gateway.test:8443/v1", Model: "coding",
					Source: filepath.Join(dir, "settings.json"),
				}
			},
		},
		{
			name: "QWEN_HOME of ~ is home itself",
			setup: func(t *testing.T, home string) (map[string]string, Target) {
				writeFixture(t, filepath.Join(home, "settings.json"),
					`{"model": {"name": "coding", "baseUrl": "http://qwen-tilde.gateway.test:8443/v1"}}`)
				return map[string]string{"QWEN_HOME": "~"}, Target{
					Agent: "qwen", BaseURL: "http://qwen-tilde.gateway.test:8443/v1", Model: "coding",
					Source: filepath.Join(home, "settings.json"),
				}
			},
		},
		{
			name: "QWEN_HOME under ~ resolves below home",
			setup: func(t *testing.T, home string) (map[string]string, Target) {
				dir := filepath.Join(home, "qwen-tilde")
				writeFixture(t, filepath.Join(dir, "settings.json"),
					`{"model": {"name": "coding", "baseUrl": "http://qwen-slash.gateway.test:8443/v1"}}`)
				return map[string]string{"QWEN_HOME": "~/qwen-tilde"}, Target{
					Agent: "qwen", BaseURL: "http://qwen-slash.gateway.test:8443/v1", Model: "coding",
					Source: filepath.Join(dir, "settings.json"),
				}
			},
		},
		{
			name: "PI_CODING_AGENT_DIR relocates pi's settings",
			setup: func(t *testing.T, home string) (map[string]string, Target) {
				dir := filepath.Join(home, "pi-alt")
				writeFixture(t, filepath.Join(dir, "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
				writeFixture(t, filepath.Join(dir, "models.json"),
					`{"providers": {"lab": {"baseUrl": "http://pi-home.gateway.test:8443/v1"}}}`)
				return map[string]string{"PI_CODING_AGENT_DIR": dir}, Target{
					Agent: "pi", BaseURL: "http://pi-home.gateway.test:8443/v1", Model: "coding",
					Source: filepath.Join(dir, "models.json"),
				}
			},
		},
		{
			// pi expands this override itself rather than reading it raw, so a
			// profile under ~ is one pi reads.
			name: "PI_CODING_AGENT_DIR under ~ resolves below home",
			setup: func(t *testing.T, home string) (map[string]string, Target) {
				dir := filepath.Join(home, "pi-tilde")
				writeFixture(t, filepath.Join(dir, "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
				writeFixture(t, filepath.Join(dir, "models.json"),
					`{"providers": {"lab": {"baseUrl": "http://pi-tilde.gateway.test:8443/v1"}}}`)
				return map[string]string{"PI_CODING_AGENT_DIR": "~/pi-tilde"}, Target{
					Agent: "pi", BaseURL: "http://pi-tilde.gateway.test:8443/v1", Model: "coding",
					Source: filepath.Join(dir, "models.json"),
				}
			},
		},
		{
			name: "JCODE_HOME relocates jcode's config",
			setup: func(t *testing.T, home string) (map[string]string, Target) {
				dir := filepath.Join(home, "jcode-alt")
				writeFixture(t, filepath.Join(dir, "config.toml"),
					"[provider]\ndefault_provider = \"lab\"\n\n[providers.lab]\nbase_url = \"http://jcode-home.gateway.test:8443/v1\"\ndefault_model = \"lab/coding\"\n")
				return map[string]string{"JCODE_HOME": dir}, Target{
					Agent: "jcode", BaseURL: "http://jcode-home.gateway.test:8443/v1", Model: "lab/coding",
					Source: filepath.Join(dir, "config.toml"),
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			env, want := c.setup(t, home)
			getenv := func(name string) string { return env[name] }
			targets, errs := Discover(home, getenv)
			if len(errs) != 0 {
				t.Fatalf("Discover returned errors: %v", errs)
			}
			if !reflect.DeepEqual(targets, []Target{want}) {
				t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, []Target{want})
			}
		})
	}
}

// TestDiscoverRelativeOverrideNamesTheVariable pins that an override naming no
// directory is reported instead of answered with the default one: the agent
// reads neither, so discovery leaves it out and the error names the variable,
// the value and the directory it would have read.
func TestDiscoverRelativeOverrideNamesTheVariable(t *testing.T) {
	cases := []struct {
		name     string
		variable string
		value    string
		fallback string
		write    func(t *testing.T, home string)
	}{
		{
			name:     "QWEN_HOME",
			variable: "QWEN_HOME",
			value:    "qwen-relative",
			fallback: filepath.Join(".qwen"),
			write: func(t *testing.T, home string) {
				writeFixture(t, filepath.Join(home, ".qwen", "settings.json"),
					`{"model": {"name": "coding", "baseUrl": "http://qwen-default.gateway.test:8443/v1"}}`)
			},
		},
		{
			name:     "PI_CODING_AGENT_DIR",
			variable: "PI_CODING_AGENT_DIR",
			value:    "pi-relative",
			fallback: filepath.Join(".pi", "agent"),
			write: func(t *testing.T, home string) {
				writeFixture(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
				writeFixture(t, filepath.Join(home, ".pi", "agent", "models.json"),
					`{"providers": {"lab": {"baseUrl": "http://pi-default.gateway.test:8443/v1"}}}`)
			},
		},
		{
			name:     "JCODE_HOME",
			variable: "JCODE_HOME",
			value:    "jcode-relative",
			fallback: filepath.Join(".jcode"),
			write: func(t *testing.T, home string) {
				writeFixture(t, filepath.Join(home, ".jcode", "config.toml"),
					"[provider]\ndefault_provider = \"lab\"\n\n[providers.lab]\nbase_url = \"http://jcode-default.gateway.test:8443/v1\"\ndefault_model = \"coding\"\n")
			},
		},
		{
			name:     "OPENCODE_CONFIG_DIR",
			variable: "OPENCODE_CONFIG_DIR",
			value:    "opencode-relative",
			fallback: filepath.Join(".config", "opencode"),
			write: func(t *testing.T, home string) {
				writeFixture(t, filepath.Join(home, ".config", "opencode", "opencode.json"),
					`{"model": "lab/coding", "provider": {"lab": {"options": {"baseURL": "http://opencode-default.gateway.test:8443/v1"}}}}`)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			c.write(t, home)
			getenv := func(name string) string {
				if name == c.variable {
					return c.value
				}
				return ""
			}
			targets, errs := Discover(home, getenv)
			if len(targets) != 0 {
				t.Fatalf("a relative override still reported targets: %#v", targets)
			}
			if len(errs) != 1 {
				t.Fatalf("want one error naming %s, got %v", c.variable, errs)
			}
			message := errs[0].Error()
			for _, want := range []string{c.variable, c.value, "is relative", filepath.Join(home, c.fallback)} {
				if !strings.Contains(message, want) {
					t.Fatalf("error %q does not name %q", message, want)
				}
			}
		})
	}
}

// TestDiscoverOpencodeRelativeXDGIgnored pins the rule discovery follows for
// XDG_CONFIG_HOME: the base directory specification treats a relative value as
// invalid, so home's .config answers in its place rather than the working
// directory the file would be found in.
func TestDiscoverOpencodeRelativeXDGIgnored(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "opencode", "opencode.json")
	writeFixture(t, path, `{"model": "lab/coding", "provider": {"lab": {"options": {"baseURL": "http://relative-xdg.gateway.test:8443/v1"}}}}`)
	getenv := func(name string) string {
		if name == "XDG_CONFIG_HOME" {
			return "relative-config-home"
		}
		return ""
	}
	targets, errs := Discover(home, getenv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	if len(targets) != 1 || targets[0].BaseURL != "http://relative-xdg.gateway.test:8443/v1" || targets[0].Source != path {
		t.Fatalf("targets = %#v, want the config under home", targets)
	}
}

// TestDiscoverOpencodeReadsConfigJSON pins the first file opencode's global
// loader merges: a provider endpoint or model selection kept in config.json is
// read, and the later opencode.json still wins for the key it sets.
func TestDiscoverOpencodeReadsConfigJSON(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "config.json"), `{
  "model": "lab/legacy",
  "provider": {"lab": {"options": {"baseURL": "http://legacy.gateway.test:8443/v1"}}}
}`)
	writeFixture(t, filepath.Join(dir, "opencode.json"), `{
  "provider": {"lab": {"options": {"baseURL": "http://current.gateway.test:8443/v1"}}}
}`)
	getenv := func(name string) string {
		if name == "OPENCODE_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	targets, errs := Discover(t.TempDir(), getenv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "opencode",
		BaseURL: "http://current.gateway.test:8443/v1",
		Model:   "legacy",
		Source:  filepath.Join(dir, "opencode.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverOpencodeMergesJSONThenJSONC pins opencode's own precedence: the
// json file is read and then the jsonc file is layered over it, so a key set in
// both takes the jsonc value while a key only the json file sets survives.
func TestDiscoverOpencodeMergesJSONThenJSONC(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "opencode.json"), `{
  "model": "lab/renamed",
  "provider": {"lab": {"options": {"baseURL": "http://first.gateway.test:8443/v1", "apiKey": "literal-test-key"}}}
}`)
	writeFixture(t, filepath.Join(dir, "opencode.jsonc"), `{
  // opencode layers this file over opencode.json
  "model": "lab/renamed",
  "provider": {"lab": {"options": {"baseURL": "http://second.gateway.test:8443/v1"}}}
}`)
	getenv := func(name string) string {
		if name == "OPENCODE_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	targets, errs := Discover(t.TempDir(), getenv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "opencode",
		BaseURL: "http://second.gateway.test:8443/v1",
		Model:   "renamed",
		Key:     KeySource{Literal: "literal-test-key"},
		Source:  filepath.Join(dir, "opencode.jsonc"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverOpencodeJSONCCompletesJSON pins the other direction of the merge:
// the json file can set the endpoint alone, and the jsonc file then supplies the
// model selection the json file leaves out.
func TestDiscoverOpencodeJSONCCompletesJSON(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "opencode.json"), `{
  "provider": {"lab": {"options": {"baseURL": "http://first.gateway.test:8443/v1", "apiKey": "{env:OPENCODE_TEST_KEY}"}}}
}`)
	writeFixture(t, filepath.Join(dir, "opencode.jsonc"), `{
  "model": "lab/coding"
}`)
	getenv := func(name string) string {
		if name == "OPENCODE_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	targets, errs := Discover(t.TempDir(), getenv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "opencode",
		BaseURL: "http://first.gateway.test:8443/v1",
		Model:   "coding",
		Key:     KeySource{Env: "OPENCODE_TEST_KEY"},
		Source:  filepath.Join(dir, "opencode.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverQwenProviderFallback(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"},
  "modelProviders": {"openai": [
    {"id": "coding", "name": "Only Provider", "baseUrl": "http://qwen-fallback.gateway.test:8443/v1", "apiKey": "qwen-literal-key"}
  ]}
}`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "qwen",
		BaseURL: "http://qwen-fallback.gateway.test:8443/v1",
		Model:   "coding",
		Label:   "Only Provider",
		Key:     KeySource{Literal: "qwen-literal-key"},
		Source:  filepath.Join(home, ".qwen", "settings.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverQwenUnknownFamilyYieldsNoTarget(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"},
  "modelProviders": {"custom": [
    {"id": "coding", "name": "Custom Combo", "baseUrl": "http://custom.gateway.test:8443/v1", "envKey": "CUSTOM_TEST_KEY"}
  ]}
}`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("family outside the auth types yielded targets %#v, errors %v", targets, errs)
	}
}

func TestDiscoverQwenProtocolMappingNamesTheFamily(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"},
  "security": {"auth": {"selectedType": "openai"}},
  "providerProtocol": {"lab": "openai"},
  "modelProviders": {"lab": [
    {"id": "coding", "name": "Lab Combo", "baseUrl": "http://lab.gateway.test:8443/v1", "envKey": "LAB_TEST_KEY"}
  ]}
}`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "qwen",
		BaseURL: "http://lab.gateway.test:8443/v1",
		Model:   "coding",
		Label:   "Lab Combo",
		Key:     KeySource{Env: "LAB_TEST_KEY", DotEnv: filepath.Join(home, ".qwen", ".env")},
		Source:  filepath.Join(home, ".qwen", "settings.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverQwenLegacyAuthBaseURL(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"},
  "security": {"auth": {"selectedType": "qwen-oauth", "baseUrl": "http://legacy.gateway.test:8443/v1"}}
}`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "qwen",
		BaseURL: "http://legacy.gateway.test:8443/v1",
		Model:   "coding",
		Source:  filepath.Join(home, ".qwen", "settings.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverQwenReadsCommentsAndBOM pins the loader qwen-code uses,
// JSON.parse(stripJsonComments(stripUtf8Bom(raw))): a file that loader reads
// cannot be one discovery calls malformed.
func TestDiscoverQwenReadsCommentsAndBOM(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), "\xef\xbb\xbf"+`{
  // qwen-code strips this comment before parsing
  "model": {"name": "coding"},
  "security": {"auth": {"selectedType": "qwen-oauth", "baseUrl": "http://commented.gateway.test:8443/v1"}}
}`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("comment and BOM failed the file: %v", errs)
	}
	want := []Target{{
		Agent:   "qwen",
		BaseURL: "http://commented.gateway.test:8443/v1",
		Model:   "coding",
		Source:  filepath.Join(home, ".qwen", "settings.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverQwenUnterminatedCommentNamesFile pins that the comment stripping
// qwen-code does before parsing fails on that input too, naming the file rather
// than leaving the agent out silently.
func TestDiscoverQwenUnterminatedCommentNamesFile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".qwen", "settings.json")
	writeFixture(t, path, `{"model": {"name": "coding"}} /* unterminated`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), path) {
		t.Fatalf("want one error naming %s, got targets %#v, errors %v", path, targets, errs)
	}
	if !strings.Contains(errs[0].Error(), "close it with */") {
		t.Fatalf("error names no next step: %v", errs[0])
	}
}

func TestDiscoverQwenWithoutEndpointYieldsNoTarget(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{"model": {"name": "coding"}}`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("endpointless config yielded targets %#v, errors %v", targets, errs)
	}
}

// TestDiscoverQwenNonArrayFamilyIsSkipped pins that a family whose value is not
// an array does not fail the file: the readable families are still read.
func TestDiscoverQwenNonArrayFamilyIsSkipped(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"},
  "modelProviders": {
    "openai": [
      {"id": "coding", "name": "Readable Family", "baseUrl": "http://qwen.gateway.test:8443/v1", "apiKey": "qwen-literal-key"}
    ],
    "weird": {"id": "coding", "baseUrl": "http://weird.gateway.test:8443/v1"}
  }
}`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("non-array family failed the file: %v", errs)
	}
	want := []Target{{
		Agent:   "qwen",
		BaseURL: "http://qwen.gateway.test:8443/v1",
		Model:   "coding",
		Label:   "Readable Family",
		Key:     KeySource{Literal: "qwen-literal-key"},
		Source:  filepath.Join(home, ".qwen", "settings.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverQwenFamilyOrder pins the order families are read in: the order
// the file lists them, which is the order qwen-code's Object.entries answers
// in. Two families that resolve to one protocol and name the same model must
// answer for the family the file lists first, not the one that sorts first.
func TestDiscoverQwenFamilyOrder(t *testing.T) {
	cases := []struct {
		name      string
		providers string
		wantLabel string
		wantURL   string
		wantEnv   string
	}{
		{
			// "zeta" sorts after "openai", so an alphabetical walk would report
			// the chat entry the file lists second.
			name: "the family listed first answers",
			providers: `{
    "zeta": [{"id": "coding", "name": "Zeta Combo", "baseUrl": "http://zeta.gateway.test:8443/v1", "envKey": "ZETA_TEST_KEY"}],
    "openai": [{"id": "coding", "name": "Chat Combo", "baseUrl": "http://chat.gateway.test:8443/v1", "envKey": "CHAT_TEST_KEY"}]
  }`,
			wantLabel: "Zeta Combo",
			wantURL:   "http://zeta.gateway.test:8443/v1",
			wantEnv:   "ZETA_TEST_KEY",
		},
		{
			// JSON.parse keeps the place a repeated key first appeared in and
			// the value written last, so the second list answers from the first
			// family's place in the file.
			name: "a repeated family keeps its place and its last value",
			providers: `{
    "zeta": [{"id": "coding", "name": "Zeta First Combo", "baseUrl": "http://zeta-first.gateway.test:8443/v1", "envKey": "ZETA_FIRST_KEY"}],
    "openai": [{"id": "coding", "name": "Chat Combo", "baseUrl": "http://chat.gateway.test:8443/v1", "envKey": "CHAT_TEST_KEY"}],
    "zeta": [{"id": "coding", "name": "Zeta Last Combo", "baseUrl": "http://zeta-last.gateway.test:8443/v1", "envKey": "ZETA_LAST_KEY"}]
  }`,
			wantLabel: "Zeta Last Combo",
			wantURL:   "http://zeta-last.gateway.test:8443/v1",
			wantEnv:   "ZETA_LAST_KEY",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"},
  "security": {"auth": {"selectedType": "openai"}},
  "providerProtocol": {"zeta": "openai"},
  "modelProviders": `+c.providers+`
}`)
			targets, errs := Discover(home, noEnv)
			if len(errs) != 0 {
				t.Fatalf("Discover returned errors: %v", errs)
			}
			want := []Target{{
				Agent:   "qwen",
				BaseURL: c.wantURL,
				Model:   "coding",
				Label:   c.wantLabel,
				Key:     KeySource{Env: c.wantEnv, DotEnv: filepath.Join(home, ".qwen", ".env")},
				Source:  filepath.Join(home, ".qwen", "settings.json"),
			}}
			if !reflect.DeepEqual(targets, want) {
				t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
			}
		})
	}
}

// TestDiscoverQwenUnmatchedModelBaseURLYieldsNoEntry pins that a configured
// model.baseUrl no entry names selects no entry: qwen-code reads the entry by
// model id plus endpoint, so the endpoint the settings name stays and no
// other entry answers for it.
func TestDiscoverQwenUnmatchedModelBaseURLYieldsNoEntry(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding", "baseUrl": "http://qwen-model.gateway.test:8443/v1"},
  "modelProviders": {"openai": [
    {"id": "coding", "name": "No Endpoint", "apiKey": "qwen-literal-key"}
  ]}
}`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "qwen",
		BaseURL: "http://qwen-model.gateway.test:8443/v1",
		Model:   "coding",
		Source:  filepath.Join(home, ".qwen", "settings.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverQwenEmptyModelBaseURLNarrows pins the other half of the narrowing
// rule: qwen-code persists model.baseUrl as an empty string, and a key that is
// set narrows the pool even when it is empty, so the entries with no endpoint
// answer for the selection rather than the ones naming another endpoint.
func TestDiscoverQwenEmptyModelBaseURLNarrows(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding", "baseUrl": ""},
  "security": {"auth": {"selectedType": "openai", "baseUrl": "http://qwen-auth.gateway.test:8443/v1"}},
  "modelProviders": {
    "openai": [{"id": "coding", "name": "Chat Entry", "baseUrl": "http://qwen-chat.gateway.test:8443/v1", "envKey": "CHAT_KEY"}],
    "lab": [{"id": "coding", "name": "Responses Entry", "envKey": "RESPONSES_KEY"}]
  },
  "providerProtocol": {"lab": "openai-responses"}
}`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "qwen",
		BaseURL: "http://qwen-auth.gateway.test:8443/v1",
		Model:   "coding",
		Label:   "Responses Entry",
		Key:     KeySource{Env: "RESPONSES_KEY", DotEnv: filepath.Join(home, ".qwen", ".env")},
		Source:  filepath.Join(home, ".qwen", "settings.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverQwenWithoutModelNameYieldsNoTarget(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{"model": {"baseUrl": "http://qwen.gateway.test:8443/v1"}}`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("nameless model yielded targets %#v, errors %v", targets, errs)
	}
}

// TestDiscoverQwenSelection pins qwen-code's own resolution: the selected auth
// type picks the family, the persisted endpoint narrows a tie between
// OpenAI-compatible entries, and one entry answers for endpoint, label and key
// alike. A pointer that stopped at the first family for the endpoint but kept
// scanning for the rest reported one family's URL with another's key.
func TestDiscoverQwenSelection(t *testing.T) {
	cases := []struct {
		name        string
		selected    string
		modelURL    string
		wantBaseURL string
		wantLabel   string
		wantEnv     string
	}{
		{
			name:        "selected type picks the family",
			selected:    "openai-responses",
			wantBaseURL: "http://responses.gateway.test:8443/v1",
			wantLabel:   "Responses Combo",
			wantEnv:     "RESPONSES_TEST_KEY",
		},
		{
			name:        "persisted endpoint outranks the selected type",
			selected:    "openai",
			modelURL:    `, "baseUrl": "http://responses.gateway.test:8443/v1"`,
			wantBaseURL: "http://responses.gateway.test:8443/v1",
			wantLabel:   "Responses Combo",
			wantEnv:     "RESPONSES_TEST_KEY",
		},
		{
			name:        "no tie leaves the selected type in charge",
			selected:    "openai",
			modelURL:    `, "baseUrl": "http://chat.gateway.test:8443/v1"`,
			wantBaseURL: "http://chat.gateway.test:8443/v1",
			wantLabel:   "Chat Combo",
			wantEnv:     "CHAT_TEST_KEY",
		},
		{
			// The endpoint narrows between entries of one protocol, so the
			// entry it names answers for the endpoint, label and key.
			name:        "endpoint breaks a tie inside one protocol",
			selected:    "openai",
			modelURL:    `, "baseUrl": "http://second.gateway.test:8443/v1"`,
			wantBaseURL: "http://second.gateway.test:8443/v1",
			wantLabel:   "Second Combo",
			wantEnv:     "SECOND_TEST_KEY",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"`+c.modelURL+`},
  "security": {"auth": {"selectedType": "`+c.selected+`"}},
  "modelProviders": {
    "openai": [{"id": "coding", "name": "Chat Combo", "baseUrl": "http://chat.gateway.test:8443/v1", "envKey": "CHAT_TEST_KEY"},
               {"id": "coding", "name": "Second Combo", "baseUrl": "http://second.gateway.test:8443/v1", "envKey": "SECOND_TEST_KEY"}],
    "openai-responses": [{"id": "coding", "name": "Responses Combo", "baseUrl": "http://responses.gateway.test:8443/v1", "envKey": "RESPONSES_TEST_KEY"}]
  }
}`)
			targets, errs := Discover(home, noEnv)
			if len(errs) != 0 {
				t.Fatalf("Discover returned errors: %v", errs)
			}
			want := Target{
				Agent:   "qwen",
				BaseURL: c.wantBaseURL,
				Model:   "coding",
				Label:   c.wantLabel,
				Key:     KeySource{Env: c.wantEnv, DotEnv: filepath.Join(home, ".qwen", ".env")},
				Source:  filepath.Join(home, ".qwen", "settings.json"),
			}
			if len(targets) != 1 || !reflect.DeepEqual(targets[0], want) {
				t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, []Target{want})
			}
		})
	}
}

// TestDiscoverQwenAmbiguousFamiliesYieldNoTarget pins that without a selected
// type, two families that disagree about the model's protocol leave discovery
// no basis to pick one.
func TestDiscoverQwenAmbiguousFamiliesYieldNoTarget(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"},
  "modelProviders": {
    "openai": [{"id": "coding", "name": "Chat Combo", "baseUrl": "http://chat.gateway.test:8443/v1", "envKey": "CHAT_TEST_KEY"}],
    "openai-responses": [{"id": "coding", "name": "Responses Combo", "baseUrl": "http://responses.gateway.test:8443/v1", "envKey": "RESPONSES_TEST_KEY"}]
  }
}`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("ambiguous families yielded targets %#v, errors %v", targets, errs)
	}
}

func TestDiscoverJcodeProviderModelFallback(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".jcode", "config.toml"), `[provider]
default_provider = "lab"

[providers.lab]
base_url = "http://jcode-fallback.gateway.test:8443/v1"
default_model = "coding"
api_key = "jcode-literal-key"
`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "jcode",
		BaseURL: "http://jcode-fallback.gateway.test:8443/v1",
		Model:   "coding",
		Key:     KeySource{Literal: "jcode-literal-key"},
		Source:  filepath.Join(home, ".jcode", "config.toml"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverPiWithoutDefaults(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultProvider": "lab"}`)
	writeFixture(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"providers": {"lab": {"baseUrl": "http://pi.gateway.test:8443/v1"}}}`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("incomplete defaults yielded targets %#v, errors %v", targets, errs)
	}
}

func TestDiscoverPiWithoutModelsConfigYieldsNoTarget(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("missing models.json yielded targets %#v, errors %v", targets, errs)
	}
}

func TestDiscoverOpencodeEmptyEnvReferenceNamesNoKey(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "opencode.json"), `{
  "model": "lab/coding",
  "provider": {"lab": {"options": {"baseURL": "http://opencode.gateway.test:8443/v1", "apiKey": "{env: }"}}}
}`)
	getenv := func(name string) string {
		if name == "OPENCODE_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	targets, errs := Discover(t.TempDir(), getenv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "opencode",
		BaseURL: "http://opencode.gateway.test:8443/v1",
		Model:   "coding",
		Key:     KeySource{},
		Source:  filepath.Join(dir, "opencode.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverOpencodeEmbeddedEnvReferenceNamesNoKey(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "opencode.json"), `{
  "model": "lab/coding",
  "provider": {"lab": {"options": {"baseURL": "http://opencode.gateway.test:8443/v1", "apiKey": "Bearer {env:OPENCODE_TEST_KEY}"}}}
}`)
	getenv := func(name string) string {
		if name == "OPENCODE_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	targets, errs := Discover(t.TempDir(), getenv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "opencode",
		BaseURL: "http://opencode.gateway.test:8443/v1",
		Model:   "coding",
		Key:     KeySource{},
		Source:  filepath.Join(dir, "opencode.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverOpencodeTwoEnvReferencesNameNoKey pins that two references
// written back to back are not one reference: the name between them would carry
// a `}`, so discovery reports no key instead of a malformed name.
func TestDiscoverOpencodeTwoEnvReferencesNameNoKey(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "opencode.json"), `{
  "model": "lab/coding",
  "provider": {"lab": {"options": {"baseURL": "http://opencode.gateway.test:8443/v1", "apiKey": "{env:OPENCODE_TEST_KEY}{env:OTHER_TEST_KEY}"}}}
}`)
	getenv := func(name string) string {
		if name == "OPENCODE_CONFIG_DIR" {
			return dir
		}
		return ""
	}
	targets, errs := Discover(t.TempDir(), getenv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "opencode",
		BaseURL: "http://opencode.gateway.test:8443/v1",
		Model:   "coding",
		Key:     KeySource{},
		Source:  filepath.Join(dir, "opencode.json"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverPermissionDeniedNamesFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based failure injection is ineffective as root")
	}
	home := t.TempDir()
	path := filepath.Join(home, ".qwen", "settings.json")
	writeFixture(t, path, `{"model": {"name": "coding"}}`)
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), path) ||
		!strings.Contains(errs[0].Error(), "check that the file is readable") {
		t.Fatalf("want one error naming %s and the next step, got targets %#v, errors %v", path, targets, errs)
	}
}

func TestDiscoverUnreadableConfigNamesFile(t *testing.T) {
	cases := []struct {
		name string
		dir  string
	}{
		{"qwen settings", filepath.Join(".qwen", "settings.json")},
		{"opencode config", filepath.Join(".config", "opencode", "opencode.json")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, c.dir)
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			_, errs := Discover(home, noEnv)
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), path) ||
				!strings.Contains(errs[0].Error(), "check that the file is readable") {
				t.Fatalf("want one error naming %s and the next step, got %v", path, errs)
			}
		})
	}
}

func TestDiscoverOversizedConfig(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".qwen", "settings.json")
	writeFixture(t, path, strings.Repeat(" ", (4<<20)+1))
	_, errs := Discover(home, noEnv)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "larger than 4 MiB") {
		t.Fatalf("want the size refusal, got %v", errs)
	}
}

func TestPiKey(t *testing.T) {
	cases := []struct {
		value string
		want  KeySource
	}{
		{"", KeySource{}},
		{"sk-test-literal", KeySource{Literal: "sk-test-literal"}},
		// pi's `$NAME` and `${NAME}` environment references.
		{"$PI_TEST_KEY", KeySource{Env: "PI_TEST_KEY"}},
		{"${PI_TEST_KEY}", KeySource{Env: "PI_TEST_KEY"}},
		{"${PI_9}", KeySource{Env: "PI_9"}},
		// A reference mixed into other text is expanded by pi, and KeySource
		// carries one name, so there is no key to report.
		{"$PI_TEST_KEY-suffix", KeySource{}},
		{"pre-$PI_TEST_KEY", KeySource{}},
		// Not references: pi leaves these as they are.
		{"${9PI}", KeySource{Literal: "${9PI}"}},
		{"$9FOO", KeySource{Literal: "$9FOO"}},
		{"${PI_TEST_KEY", KeySource{Literal: "${PI_TEST_KEY"}},
		{"${FOO-BAR}", KeySource{Literal: "${FOO-BAR}"}},
		{"${}", KeySource{Literal: "${}"}},
		{"$", KeySource{Literal: "$"}},
		{"abc$", KeySource{Literal: "abc$"}},
		// `{env:NAME}` is opencode's form; pi sends it literally.
		{"{env:PI_TEST_KEY}", KeySource{Literal: "{env:PI_TEST_KEY}"}},
		// pi's escapes for the two characters it treats specially.
		{"$$PI_TEST_KEY", KeySource{Literal: "$PI_TEST_KEY"}},
		{"$$", KeySource{Literal: "$"}},
		{"$!literal", KeySource{Literal: "!literal"}},
		// A leading `!` is a command pi runs; discovery never runs it.
		{"!security find-generic-password -w", KeySource{}},
	}
	for _, c := range cases {
		if got := piKey(c.value); !reflect.DeepEqual(got, c.want) {
			t.Errorf("piKey(%q) = %#v, want %#v", c.value, got, c.want)
		}
	}
}

func TestQwenFamilyProtocol(t *testing.T) {
	cases := []struct {
		name      string
		family    string
		protocols map[string]string
		want      string
	}{
		{name: "family name is the protocol", family: "openai", want: "openai"},
		{name: "mapping overrides the family", family: "lab", protocols: map[string]string{"lab": "anthropic"}, want: "anthropic"},
		{name: "mapping qwen-code rejects resolves to nothing", family: "custom", protocols: map[string]string{"custom": "nonsense"}},
		{name: "unknown family resolves to nothing", family: "custom"},
	}
	for _, c := range cases {
		if got := qwenFamilyProtocol(c.family, c.protocols); got != c.want {
			t.Errorf("%s: qwenFamilyProtocol(%q) = %q, want %q", c.name, c.family, got, c.want)
		}
	}
}

func TestQwenModelProtocol(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		wireAPI  string
		want     string
	}{
		{name: "no family protocol stays empty", wireAPI: "responses"},
		{name: "no wireApi keeps the family protocol", protocol: "openai", want: "openai"},
		{name: "responses wireApi", protocol: "openai", wireAPI: "responses", want: "openai-responses"},
		{name: "chat-completions wireApi", protocol: "openai-responses", wireAPI: "chat-completions", want: "openai"},
		{name: "wireApi on a native family resolves to nothing", protocol: "gemini", wireAPI: "responses"},
		{name: "unreadable wireApi resolves to nothing", protocol: "openai", wireAPI: "streaming"},
	}
	for _, c := range cases {
		entry := qwenProvider{WireAPI: c.wireAPI}
		if got := qwenModelProtocol(c.protocol, entry); got != c.want {
			t.Errorf("%s: qwenModelProtocol(%q, %q) = %q, want %q", c.name, c.protocol, c.wireAPI, got, c.want)
		}
	}
}

func TestQwenSelection(t *testing.T) {
	chat := qwenCandidate{family: "openai", entry: qwenProvider{BaseURL: "http://chat.test/v1"}, protocol: "openai"}
	second := qwenCandidate{family: "openai", entry: qwenProvider{BaseURL: "http://second.test/v1"}, protocol: "openai"}
	responses := qwenCandidate{family: "openai-responses", entry: qwenProvider{BaseURL: "http://responses.test/v1"}, protocol: "openai-responses"}
	wireAPI := qwenCandidate{family: "lab", entry: qwenProvider{WireAPI: "responses"}, protocol: "openai-responses"}
	oauth := qwenCandidate{family: "qwen-oauth", protocol: "qwen-oauth"}
	cases := []struct {
		name       string
		selected   string
		candidates []qwenCandidate
		want       int
		wantProto  string
	}{
		{name: "selected type wins inside the pool", selected: "openai", candidates: []qwenCandidate{chat, responses}, want: 0, wantProto: "openai"},
		{name: "pool follows the selection", selected: "openai-responses", candidates: []qwenCandidate{chat, responses}, want: 1, wantProto: "openai-responses"},
		// Two entries of one protocol differ only in endpoint, so a selection
		// that reported the protocol alone would pick the first of them.
		{name: "a pool of one entry picks that entry", selected: "openai", candidates: []qwenCandidate{second}, want: 0, wantProto: "openai"},
		{name: "a pool of one wireApi entry answers with its own type", selected: "openai", candidates: []qwenCandidate{wireAPI}, want: 0, wantProto: "openai-responses"},
		{name: "no OpenAI-compatible entry keeps the selection", selected: "openai-responses", candidates: []qwenCandidate{chat}, want: -1, wantProto: "openai-responses"},
		{name: "wireApi joins the pool under the selection", selected: "openai", candidates: []qwenCandidate{wireAPI}, want: 0, wantProto: "openai-responses"},
		{name: "a native selection is used as it is", selected: "qwen-oauth", candidates: []qwenCandidate{chat}, want: -1, wantProto: "qwen-oauth"},
		{name: "a native selection picks the entry that speaks it", selected: "qwen-oauth", candidates: []qwenCandidate{chat, oauth}, want: 1, wantProto: "qwen-oauth"},
		{name: "no selection leaves the entry open", candidates: []qwenCandidate{chat}, want: -1},
	}
	for _, c := range cases {
		settings := qwenSettings{}
		settings.Security.Auth.SelectedType = c.selected
		chosen, protocol := qwenSelection(settings, c.candidates)
		if chosen != c.want || protocol != c.wantProto {
			t.Errorf("%s: qwenSelection = (%d, %q), want (%d, %q)", c.name, chosen, protocol, c.want, c.wantProto)
		}
	}
}

// TestQwenProvidersUnmarshalJSON checks that the ordered decoder rejects
// malformed objects and values other than objects or null.
func TestQwenProvidersUnmarshalJSON(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{name: "empty input", input: ``},
		{name: "not an object", input: `["openai"]`},
		{name: "family name is not a string", input: `{"openai": [], x}`},
		{name: "family value does not decode", input: `{"openai": }`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var providers qwenProviders
			if err := providers.UnmarshalJSON([]byte(c.input)); err == nil {
				t.Fatalf("decode of %q returned no error", c.input)
			}
		})
	}
}

func TestJsoncDocument(t *testing.T) {
	document, err := jsoncDocument([]byte(`{
  // line comment
  "url": "http://jsonc.gateway.test:8443/v1", /* block */
  "escaped": "a\"b // not a comment /* neither */",
  "list": [1, 2,],
}`))
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(document, &parsed); err != nil {
		t.Fatalf("stripped document is not JSON: %v\n%s", err, document)
	}
	if parsed["url"] != "http://jsonc.gateway.test:8443/v1" {
		t.Fatalf("string was altered: %v", parsed["url"])
	}
	if parsed["escaped"] != `a"b // not a comment /* neither */` {
		t.Fatalf("escaped string was altered: %v", parsed["escaped"])
	}
	if _, err := jsoncDocument([]byte(`{"a": 1 /* unterminated`)); err == nil {
		t.Fatal("unterminated block comment was accepted")
	}
}

func TestJcodeTables(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		scalar  string
		want    string
		wantErr string
	}{
		{name: "quoted", text: "[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "literal", text: "[providers.lab]\nbase_url = 'http://host.test/v1'\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "comment", text: "[providers.lab]\nbase_url = \"http://host.test/v1\" # made up\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "hash inside quoted value", text: "[providers.lab]\nbase_url = \"http://host.test/v1#frag\" # made up\n", scalar: "base_url", want: "http://host.test/v1#frag"},
		{name: "hash inside literal value", text: "[providers.lab]\nbase_url = 'http://host.test/v1#frag' # made up\n", scalar: "base_url", want: "http://host.test/v1#frag"},
		{name: "escaped quote before hash", text: "[providers.lab]\nname = \"a\\\"#b\" # made up\n", scalar: "name", want: `a"#b`},
		{name: "dotted key refused", text: "[providers.lab]\nprovider.default_model = \"coding\"\n", wantErr: "dotted keys are not supported"},
		{name: "quoted key refused", text: "[providers.lab]\n\"base_url\" = \"http://host.test/v1\"\n", wantErr: "quoted keys are not supported"},
		{name: "quoted table header refused", text: "[\"providers.lab\"]\nbase_url = \"http://host.test/v1\"\n", wantErr: "quoted table names are not supported"},
		{name: "quoted array table refused", text: "[[providers.\"lab\".models]]\n", wantErr: "quoted array table names are not supported"},
		{name: "multiline array", text: "[providers.lab]\ntools = [\n  \"shell\",\n]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "bracketed comment inside multiline array", text: "[providers.lab]\ntools = [\n  \"shell\", # see [notes\n]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "bracketed comment in skipped array table", text: "[[launch_hotkeys.entries]]\nchord = \"ctrl+;\" # see [notes\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "table header with trailing comment", text: "[providers.lab] # main\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "array table with trailing comment", text: "[[providers.lab.models]] # fast\nid = \"coding\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "dotted key in unread table skipped", text: "[display]\ncolors.bg = \"#101010\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "quoted key in unread table skipped", text: "[hooks]\n\"on-save\" = \"fmt\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "quoted name of an unread table skipped", text: "[display.\"colors\"]\nbg = \"#101010\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "quoted name of an unread array table skipped", text: "[[\"launch_hotkeys\".\"entries\"]]\nchord = \"ctrl+;\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "multiline string in a comment is legal", text: "[providers.lab]\nbase_url = \"http://host.test/v1\" # see \"\"\" above\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "multiline string in unread table skipped", text: "[display]\nnote = \"\"\"\nsee [here]\n\"\"\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "single-line multiline string in unread table skipped", text: "[display]\nnote = \"\"\"see [here]\"\"\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "multiline string refused", text: "[providers.lab]\nbase_url = \"\"\"x\"\"\"\n", wantErr: "multiline strings are not supported"},
		{name: "unterminated array table", text: "[[providers.lab.models]\n", wantErr: "unterminated array table"},
		{name: "unterminated table header", text: "[providers.lab\n", wantErr: "unterminated table header"},
		{name: "empty table header", text: "[]\n", wantErr: "empty table header"},
		{name: "unsupported array table skipped", text: "[[launch_hotkeys.entries]]\nchord = \"ctrl+;\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "skipped array table still refuses a bare line", text: "[[launch_hotkeys.entries]]\nbare word\n", wantErr: "expected key = value"},
		{name: "missing equals", text: "[providers.lab]\nbase_url\n", wantErr: "expected key = value"},
		{name: "empty key", text: "[providers.lab]\n = \"x\"\n", wantErr: "empty key"},
		{name: "empty value", text: "[providers.lab]\nbase_url = \n", wantErr: "empty value"},
		{name: "invalid quoted string", text: "[providers.lab]\nbase_url = \"x\n", wantErr: "invalid quoted string"},
		{name: "invalid literal string", text: "[providers.lab]\nbase_url = 'x\n", wantErr: "invalid literal string"},
		{name: "inline provider table at the root refused", text: "provider = { default_provider = \"lab\" }\n", wantErr: "provider written as an inline table is not supported"},
		{name: "inline providers table at the root refused", text: "providers = { lab = {} }\n", wantErr: "providers written as an inline table is not supported"},
		{name: "inline table for a key discovery reads refused", text: "[providers.lab]\nbase_url = { x = 1 }\n", wantErr: "base_url holds an inline table or an array"},
		{name: "array for a key discovery reads refused", text: "[providers.lab]\nbase_url = [\"http://host.test/v1\"]\n", wantErr: "base_url holds an inline table or an array"},
		{name: "array under a key discovery does not read", text: "[provider]\nallowed_tools = [\n  \"shell\",\n]\ndefault_provider = \"lab\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "root dotted key skipped", text: "notes.title = \"made up\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "root quoted key skipped", text: "\"notes\" = \"made up\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "root multiline string skipped", text: "system_prompt = \"\"\"\nsee [here]\n\"\"\"\n\n[providers.lab]\nbase_url = \"http://host.test/v1\"\n", scalar: "base_url", want: "http://host.test/v1"},
		{name: "root provider dotted key refused", text: "provider.default_model = \"coding\"\n", wantErr: "root-level provider keys are not supported; spell the provider block as a [provider] table"},
		{name: "root providers dotted key refused", text: "providers.lab.base_url = \"http://host.test/v1\"\n", wantErr: "root-level provider keys are not supported; spell each provider as a [providers.<name>] table"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			config, err := jcodeTables([]byte(c.text))
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("want error %q, got %v", c.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := config.scalars["providers.lab"][c.scalar]; got != c.want {
				t.Fatalf("%s = %q, want %q", c.scalar, got, c.want)
			}
		})
	}
}

// TestJcodeTablesSkipsTablesItDoesNotRead pins that jcode's own launch hotkeys
// tables do not blind discovery: only the provider block, provider tables and
// providers.<name>.models are read, and the keys of every other table are
// dropped rather than stored under the header that preceded them. The bracketed
// comments are there because an unbalanced '[' inside a comment used to keep the
// array depth above zero and swallow the rest of the file.
func TestJcodeTablesSkipsTablesItDoesNotRead(t *testing.T) {
	config, err := jcodeTables([]byte(`[launch_hotkeys]
enabled = true

[[launch_hotkeys.entries]]
chord = "ctrl+;" # see [notes
dir = "/srv/test-workspace"
tags = [
  "alpha",
  "beta", # see [notes
]

[[providers.lab.models]]
id = "coding"
name = "Coding"

[[launch_hotkeys.entries]]
chord = "ctrl+'"
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := config.scalars["launch_hotkeys"]; ok {
		t.Fatalf("a table discovery does not read leaked into scalars: %#v", config.scalars["launch_hotkeys"])
	}
	models := config.models["providers.lab.models"]
	if len(models) != 1 || models[0]["id"] != "coding" || models[0]["name"] != "Coding" {
		t.Fatalf("models = %#v, want one coding entry", models)
	}
}

func TestDiscoverPiMalformedConfigNamesFile(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		content string
	}{
		{
			name:    "settings",
			file:    "settings.json",
			content: `{"defaultProvider": "lab"`,
		},
		{
			name:    "models",
			file:    "models.json",
			content: `{"providers": {`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
			path := filepath.Join(home, ".pi", "agent", c.file)
			writeFixture(t, path, c.content)
			targets, errs := Discover(home, noEnv)
			if len(targets) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), path) {
				t.Fatalf("want one error naming %s, got targets %#v, errors %v", path, targets, errs)
			}
		})
	}
}

func TestDiscoverPiUnknownProviderYieldsNoTarget(t *testing.T) {
	cases := []struct {
		name  string
		model string
	}{
		{name: "provider absent", model: `{"providers": {"other": {"baseUrl": "http://pi.gateway.test:8443/v1"}}}`},
		{name: "provider without endpoint", model: `{"providers": {"lab": {"apiKey": "pi-literal-key"}}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
			writeFixture(t, filepath.Join(home, ".pi", "agent", "models.json"), c.model)
			targets, errs := Discover(home, noEnv)
			if len(targets) != 0 || len(errs) != 0 {
				t.Fatalf("yielded targets %#v, errors %v", targets, errs)
			}
		})
	}
}

// TestDiscoverPiModelEndpointWins pins pi's endpoint resolution,
// definition.baseUrl ?? providerConfig.baseUrl: the default model's own
// endpoint is the one pi calls, a model entry that names none leaves the
// provider's endpoint in place, and a provider that sets the endpoint only on
// its model still yields a target.
func TestDiscoverPiModelEndpointWins(t *testing.T) {
	cases := []struct {
		name    string
		models  string
		wantURL string
	}{
		{
			name: "the model entry's endpoint answers",
			models: `{"providers": {"lab": {"baseUrl": "http://provider.gateway.test:8443/v1",
  "models": [{"id": "coding", "baseUrl": "http://model.gateway.test:8443/v1"}]}}}`,
			wantURL: "http://model.gateway.test:8443/v1",
		},
		{
			name: "a model entry without an endpoint leaves the provider's",
			models: `{"providers": {"lab": {"baseUrl": "http://provider.gateway.test:8443/v1",
  "models": [{"id": "coding"}]}}}`,
			wantURL: "http://provider.gateway.test:8443/v1",
		},
		{
			name: "a provider that sets the endpoint only on its model",
			models: `{"providers": {"lab": {
  "models": [{"id": "coding", "baseUrl": "http://model.gateway.test:8443/v1"}]}}}`,
			wantURL: "http://model.gateway.test:8443/v1",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
			writeFixture(t, filepath.Join(home, ".pi", "agent", "models.json"), c.models)
			targets, errs := Discover(home, noEnv)
			if len(errs) != 0 {
				t.Fatalf("Discover returned errors: %v", errs)
			}
			want := []Target{{
				Agent:   "pi",
				BaseURL: c.wantURL,
				Model:   "coding",
				Source:  filepath.Join(home, ".pi", "agent", "models.json"),
			}}
			if !reflect.DeepEqual(targets, want) {
				t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
			}
		})
	}
}

// TestDiscoverPiReadsTheFormsPiParses pins the loader pi uses on each file.
// models.json goes through stripJsonComments(stripBom(...)) with pi's comment
// rule, so a byte order mark, a `//` line comment and a trailing comma are all
// read, while a block comment fails to parse in pi and here alike.
// settings.json takes the byte order mark only, so a comment there still fails.
func TestDiscoverPiReadsTheFormsPiParses(t *testing.T) {
	t.Run("models.json keeps a byte order mark, a line comment and a trailing comma", func(t *testing.T) {
		home := t.TempDir()
		dir := filepath.Join(home, ".pi", "agent")
		writeFixture(t, filepath.Join(dir, "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
		writeFixture(t, filepath.Join(dir, "models.json"), "\ufeff"+`{
  // the lab gateway, comment and comma as pi writes them
  "providers": {
    "lab": {"baseUrl": "http://pi.gateway.test:8443/v1", "models": [{"id": "coding", "name": "Coding"},]},
  },
}`)
		targets, errs := Discover(home, noEnv)
		if len(errs) != 0 {
			t.Fatalf("Discover returned errors: %v", errs)
		}
		want := []Target{{
			Agent:   "pi",
			BaseURL: "http://pi.gateway.test:8443/v1",
			Model:   "coding",
			Label:   "Coding",
			Source:  filepath.Join(dir, "models.json"),
		}}
		if !reflect.DeepEqual(targets, want) {
			t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
		}
	})
	t.Run("settings.json keeps a byte order mark", func(t *testing.T) {
		home := t.TempDir()
		dir := filepath.Join(home, ".pi", "agent")
		writeFixture(t, filepath.Join(dir, "settings.json"), "\ufeff"+`{"defaultProvider": "lab", "defaultModel": "coding"}`)
		writeFixture(t, filepath.Join(dir, "models.json"), `{"providers": {"lab": {"baseUrl": "http://pi.gateway.test:8443/v1"}}}`)
		targets, errs := Discover(home, noEnv)
		if len(errs) != 0 || len(targets) != 1 || targets[0].Agent != "pi" {
			t.Fatalf("got targets %#v, errors %v", targets, errs)
		}
	})
	t.Run("a block comment fails as it does in pi", func(t *testing.T) {
		home := t.TempDir()
		dir := filepath.Join(home, ".pi", "agent")
		writeFixture(t, filepath.Join(dir, "settings.json"), `{"defaultProvider": "lab", "defaultModel": "coding"}`)
		path := filepath.Join(dir, "models.json")
		writeFixture(t, path, `{ /* pi does not strip this */
  "providers": {"lab": {"baseUrl": "http://pi.gateway.test:8443/v1"}}
}`)
		targets, errs := Discover(home, noEnv)
		if len(targets) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), path) {
			t.Fatalf("want one error naming %s, got targets %#v, errors %v", path, targets, errs)
		}
	})
}

// TestDiscoverJcodeSpacedTableHeader pins the TOML spelling `[providers . lab]`
// and `[[providers . lab . models]]`: only the spacing around the dots differs
// from the tables discovery reads.
func TestDiscoverJcodeSpacedTableHeader(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".jcode", "config.toml")
	writeFixture(t, path, "[provider]\ndefault_provider = \"lab\"\n\n[[providers . lab . models]]\nid = \"coding\"\nname = \"Spaced Combo\"\n\n[providers . lab]\nbase_url = \"http://spaced.gateway.test:8443/v1\"\ndefault_model = \"coding\"\n")
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "jcode",
		BaseURL: "http://spaced.gateway.test:8443/v1",
		Model:   "coding",
		Label:   "Spaced Combo",
		Source:  path,
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

// TestDiscoverJcodeProvidersTable pins what a [providers] table may hold: an
// empty section beside the per-provider tables is read, while an entry written
// inside it is refused by file instead of dropped, because dropping it would
// hide the provider default_provider names.
func TestDiscoverJcodeProvidersTable(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		want    Target
		wantErr string
	}{
		{
			name: "empty section beside provider tables",
			text: "[providers]\n\n[provider]\ndefault_provider = \"lab\"\n\n[providers.lab]\nbase_url = \"http://inline.gateway.test:8443/v1\"\ndefault_model = \"coding\"\n",
			want: Target{Agent: "jcode", BaseURL: "http://inline.gateway.test:8443/v1", Model: "coding"},
		},
		{
			name:    "inline table entry",
			text:    "[provider]\ndefault_provider = \"lab\"\n\n[providers]\nlab = { base_url = \"http://inline.gateway.test:8443/v1\", default_model = \"coding\" }\n",
			wantErr: "provider entries under [providers] are not supported",
		},
		{
			name:    "dotted key entry",
			text:    "[provider]\ndefault_provider = \"lab\"\n\n[providers]\nlab.base_url = \"http://inline.gateway.test:8443/v1\"\n",
			wantErr: "provider entries under [providers] are not supported",
		},
		{
			name:    "array of tables",
			text:    "[provider]\ndefault_provider = \"lab\"\n\n[[providers]]\nbase_url = \"http://inline.gateway.test:8443/v1\"\n",
			wantErr: "providers written as an array of tables is not supported",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".jcode", "config.toml")
			writeFixture(t, path, c.text)
			targets, errs := Discover(home, noEnv)
			if c.wantErr != "" {
				if len(targets) != 0 || len(errs) != 1 {
					t.Fatalf("yielded targets %#v, errors %v", targets, errs)
				}
				for _, fragment := range []string{path, c.wantErr, "fix the file so discovery reads this agent again"} {
					if !strings.Contains(errs[0].Error(), fragment) {
						t.Fatalf("error %q does not name %q", errs[0], fragment)
					}
				}
				return
			}
			if len(errs) != 0 {
				t.Fatalf("Discover returned errors: %v", errs)
			}
			want := c.want
			want.Source = path
			if !reflect.DeepEqual(targets, []Target{want}) {
				t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, []Target{want})
			}
		})
	}
}

func TestDiscoverJcodeIncompleteProviderYieldsNoTarget(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{name: "no default provider", text: "[providers.lab]\nbase_url = \"http://jcode.gateway.test:8443/v1\"\ndefault_model = \"coding\"\n"},
		{name: "no base url", text: "[provider]\ndefault_provider = \"lab\"\n\n[providers.lab]\ndefault_model = \"coding\"\n"},
		{name: "no model", text: "[provider]\ndefault_provider = \"lab\"\n\n[providers.lab]\nbase_url = \"http://jcode.gateway.test:8443/v1\"\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".jcode", "config.toml"), c.text)
			targets, errs := Discover(home, noEnv)
			if len(targets) != 0 || len(errs) != 0 {
				t.Fatalf("yielded targets %#v, errors %v", targets, errs)
			}
		})
	}
}

func TestJcodeEnvDirPlatforms(t *testing.T) {
	for _, tc := range []struct{ goos, override, xdg, want string }{
		{"linux", "", "", "/home/demo/.config/jcode"},
		{"linux", "", "relative", "/home/demo/.config/jcode"},
		{"linux", "", "/xdg", "/xdg/jcode"},
		{"darwin", "", "/xdg", "/home/demo/Library/Application Support/jcode"},
		{"darwin", "", "", "/home/demo/Library/Application Support/jcode"},
		{"linux", "/override", "/xdg", "/override/config/jcode"},
		{"darwin", "/override", "/xdg", "/override/config/jcode"},
	} {
		if got := jcodeEnvDir("/home/demo", tc.override, tc.xdg, tc.goos); got != tc.want {
			t.Errorf("%s config dir = %q, want %q", tc.goos, got, tc.want)
		}
	}
}

func TestDiscoverJcodeEnvDirectory(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg")
	override := filepath.Join(home, "other")
	dir := filepath.Join(home, ".jcode")
	config := "[provider]\ndefault_provider = 'lab'\n[providers.lab]\nbase_url = 'https://example.test'\ndefault_model = 'demo'\nenv_file = 'Lab_2-key.env'\n"
	for _, root := range []string{dir, override} {
		writeFixture(t, filepath.Join(root, "config.toml"), config)
	}
	platform := filepath.Join(home, ".config", "jcode")
	withXDG := filepath.Join(xdg, "jcode")
	if runtime.GOOS == "darwin" {
		platform = filepath.Join(home, "Library", "Application Support", "jcode")
		withXDG = platform
	}
	for _, tc := range []struct{ name, jcode, xdg, config, keys string }{
		{"default", "", "", dir, platform},
		{"absolute XDG", "", xdg, dir, withXDG},
		{"relative XDG", "", "relative", dir, platform},
		{"override", override, xdg, override, filepath.Join(override, "config", "jcode")},
		{"explicit default", dir, xdg, dir, filepath.Join(dir, "config", "jcode")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"JCODE_HOME": tc.jcode, "XDG_CONFIG_HOME": tc.xdg}
			found, errs := Discover(home, func(key string) string { return env[key] })
			if len(errs) != 0 || len(found) != 1 || found[0].Source != filepath.Join(tc.config, "config.toml") ||
				found[0].Key.DotEnv != filepath.Join(tc.keys, "Lab_2-key.env") {
				t.Fatalf("unexpected jcode config or key directory for %s", tc.name)
			}
		})
	}
}

func TestDiscoverJcodeInvalidEnvFile(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"sub/key.env", "../other.env", "sub\\key.env", "lab key.env", "lab~.env", "café.env"} {
		writeFixture(t, filepath.Join(home, ".jcode", "config.toml"),
			"[provider]\ndefault_provider='lab'\n[providers.lab]\nbase_url='https://example.test'\ndefault_model='demo'\napi_key_env='DEMO'\nenv_file='"+name+"'\n")
		found, errs := Discover(home, noEnv)
		if len(errs) != 0 || len(found) != 1 || found[0].Key != (KeySource{Env: "DEMO"}) {
			t.Errorf("expected only the configured environment name for invalid filename %q", name)
		}
	}
}

func TestDiscoverQwenProviderTypes(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, ".qwen", "settings.json")
	for _, tc := range []struct{ value, kind string }{
		{"null", ""}, {"[]", "array"}, {"false", "boolean"}, {"123", "number"}, {`"private-marker"`, "string"},
	} {
		writeFixture(t, file, `{"model":{"name":"demo","baseUrl":"https://example.test"},"modelProviders":`+tc.value+"}")
		got, errs := Discover(home, noEnv)
		if tc.kind == "" {
			if len(errs) != 0 || len(got) != 1 || got[0].Agent != "qwen" || got[0].Model != "demo" || got[0].BaseURL != "https://example.test" {
				t.Error("null modelProviders must leave the model-level route intact")
			}
			continue
		}
		if len(got) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), file) ||
			!strings.Contains(errs[0].Error(), tc.kind) || strings.Contains(errs[0].Error(), "private-marker") {
			t.Errorf("expected a file error naming only the JSON type %s", tc.kind)
		}
	}
}

func TestDiscoverJcodeQuotedProviderHeaders(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, ".jcode", "config.toml")
	for _, header := range []string{`[providers."lab.v2"]`, `[[providers."lab.v2".models]]`, `["provider"]`, `[[ "providers" . lab . models ]]`, `[provider.'lab.v2']`} {
		writeFixture(t, file, "[provider]\ndefault_provider='lab.v2'\n"+header+"\n")
		got, errs := Discover(home, noEnv)
		if len(got) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), file) ||
			!strings.Contains(errs[0].Error(), "quoted") || !strings.Contains(errs[0].Error(), "line 3") {
			t.Errorf("expected a quoted provider error for %s", header)
		}
	}
}

func TestDiscoverJcodeAbsoluteEnvFile(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".jcode", "config.toml"), `[provider]
default_provider = "lab"

[providers.lab]
base_url = "http://jcode.gateway.test:8443/v1"
default_model = "coding"
api_key_env = "JCODE_TEST_KEY"
env_file = "/srv/lab/keys.env"
`)
	targets, errs := Discover(home, noEnv)
	if len(errs) != 0 {
		t.Fatalf("Discover returned errors: %v", errs)
	}
	want := []Target{{
		Agent:   "jcode",
		BaseURL: "http://jcode.gateway.test:8443/v1",
		Model:   "coding",
		Key:     KeySource{Env: "JCODE_TEST_KEY", DotEnv: ""},
		Source:  filepath.Join(home, ".jcode", "config.toml"),
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, want)
	}
}

func TestDiscoverOpencodeCatalogProviderYieldsNoTarget(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{name: "provider absent", text: `{"model": "vendor/coding"}`},
		{name: "provider without endpoint", text: `{"model": "vendor/coding", "provider": {"vendor": {"models": {"coding": {"name": "Catalog"}}}}}`},
		{name: "model without provider", text: `{"model": "coding", "provider": {"vendor": {"options": {"baseURL": "http://opencode.gateway.test:8443/v1"}}}}`},
		{name: "model with empty key", text: `{"model": "vendor/", "provider": {"vendor": {"options": {"baseURL": "http://opencode.gateway.test:8443/v1"}}}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".config", "opencode", "opencode.json"), c.text)
			targets, errs := Discover(home, noEnv)
			if len(targets) != 0 || len(errs) != 0 {
				t.Fatalf("yielded targets %#v, errors %v", targets, errs)
			}
		})
	}
}

func TestDiscoverOpencodeMalformedConfigNamesFile(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		content string
	}{
		{name: "invalid json", file: "opencode.json", content: `{"model": }`},
		{name: "unterminated block comment", file: "opencode.jsonc", content: "{\"model\": \"vendor/coding\", \"provider\": {} /* unterminated"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".config", "opencode", c.file)
			writeFixture(t, path, c.content)
			targets, errs := Discover(home, noEnv)
			if len(targets) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), path) {
				t.Fatalf("want one error naming %s, got targets %#v, errors %v", path, targets, errs)
			}
		})
	}
}

func TestDiscoveryAttribution(t *testing.T) {
	home := t.TempDir()
	shared := t.TempDir()
	writeFixture(t, filepath.Join(shared, "settings.json"), "{")
	writeFixture(t, filepath.Join(shared, "config.toml"), "[")
	writeFixture(t, filepath.Join(shared, "opencode.json"), "{")
	vars := []string{"QWEN_HOME", "PI_CODING_AGENT_DIR", "JCODE_HOME", "OPENCODE_CONFIG_DIR"}
	for _, dir := range []string{shared, "relative"} {
		_, errs := Discover(home, func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return ""
			}
			return dir
		})
		if len(errs) != 4 {
			t.Fatalf("expected four errors, got %v", errs)
		}
		for i, name := range []string{"qwen", "pi", "jcode", "opencode"} {
			err := errs[i]
			cause := errors.Unwrap(err)
			if cause == nil || cause.Error() != err.Error() {
				t.Errorf("%s: message or cause lost", name)
			}
			if dir == "relative" && !strings.Contains(err.Error(), vars[i]) {
				t.Errorf("missing override for %s", name)
			}
			if got := reflect.ValueOf(err); got.Kind() != reflect.Pointer || got.Elem().Type().Name() != "DiscoveryError" || got.Elem().FieldByName("Agent").String() != name {
				t.Errorf("missing attribution for %s", name)
			}
		}
	}
}

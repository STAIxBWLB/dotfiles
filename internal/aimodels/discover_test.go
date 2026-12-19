package aimodels

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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

func fixturePath(parts ...string) string {
	return filepath.Join(append([]string{"testdata"}, parts...)...)
}

func noEnv(string) string { return "" }

func TestDiscoverReadsEveryAgent(t *testing.T) {
	home := fixturePath("home")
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
			Key:     KeySource{Env: "JCODE_TEST_KEY", DotEnv: filepath.Join(home, ".jcode", "config", "jcode", "lab.env")},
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
	}
	want := []Target{
		{
			Agent:   "pi",
			BaseURL: "http://malformed.gateway.test:8443/v1",
			Model:   "coding",
			Label:   "Malformed Neighbor Combo",
			Key:     KeySource{},
			Source:  filepath.Join(home, ".pi", "agent", "models.json"),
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
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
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

func TestDiscoverOpencodePrefersJSONAndAcceptsUnlistedModel(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "opencode.json"), `{
  "model": "lab/renamed",
  "provider": {"lab": {"options": {"baseURL": "http://first.gateway.test:8443/v1", "apiKey": "literal-test-key"}}}
}`)
	writeFixture(t, filepath.Join(dir, "opencode.jsonc"), `{
  // opencode.json is present, so this file is not read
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
		BaseURL: "http://first.gateway.test:8443/v1",
		Model:   "renamed",
		Key:     KeySource{Literal: "literal-test-key"},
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
  "modelProviders": {"custom": [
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

func TestDiscoverQwenWithoutEndpointYieldsNoTarget(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{"model": {"name": "coding"}}`)
	targets, errs := Discover(home, noEnv)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("endpointless config yielded targets %#v, errors %v", targets, errs)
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

// TestDiscoverQwenFirstFamilyWins pins that when two provider families hold the
// configured model id, one entry answers for endpoint, label and key alike. A
// pointer that stopped at the first family for the endpoint but kept scanning
// for the rest reported one family's URL with another family's env var.
func TestDiscoverQwenFirstFamilyWins(t *testing.T) {
	cases := []struct {
		name     string
		modelURL string
		want     Target
	}{
		{
			name:     "model-level endpoint",
			modelURL: `, "baseUrl": "http://model-level.gateway.test:8443/v1"`,
			want: Target{
				BaseURL: "http://model-level.gateway.test:8443/v1",
				Label:   "Alpha Combo",
				Key:     KeySource{Env: "ALPHA_TEST_KEY"},
			},
		},
		{
			name: "endpoint from the winning provider entry",
			want: Target{
				BaseURL: "http://alpha.gateway.test:8443/v1",
				Label:   "Alpha Combo",
				Key:     KeySource{Env: "ALPHA_TEST_KEY"},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, ".qwen", "settings.json"), `{
  "model": {"name": "coding"`+c.modelURL+`},
  "modelProviders": {
    "alpha": [{"id": "coding", "name": "Alpha Combo", "baseUrl": "http://alpha.gateway.test:8443/v1", "envKey": "ALPHA_TEST_KEY"}],
    "zeta": [{"id": "coding", "name": "Zeta Combo", "baseUrl": "http://zeta.gateway.test:8443/v1", "envKey": "ZETA_TEST_KEY"}]
  }
}`)
			targets, errs := Discover(home, noEnv)
			if len(errs) != 0 {
				t.Fatalf("Discover returned errors: %v", errs)
			}
			want := c.want
			want.Agent = "qwen"
			want.Model = "coding"
			want.Source = filepath.Join(home, ".qwen", "settings.json")
			want.Key.DotEnv = filepath.Join(home, ".qwen", ".env")
			if len(targets) != 1 || !reflect.DeepEqual(targets[0], want) {
				t.Fatalf("targets mismatch\n got: %#v\nwant: %#v", targets, []Target{want})
			}
		})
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
	if len(targets) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), path) {
		t.Fatalf("want one error naming %s, got targets %#v, errors %v", path, targets, errs)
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
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), path) {
				t.Fatalf("want one error naming %s, got %v", path, errs)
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
		{name: "multiline string refused", text: "[providers.lab]\nbase_url = \"\"\"x\"\"\"\n", wantErr: "multiline strings are not supported"},
		{name: "unterminated array table", text: "[[providers.lab.models]\n", wantErr: "unterminated array table"},
		{name: "unterminated table header", text: "[providers.lab\n", wantErr: "unterminated table header"},
		{name: "empty table header", text: "[]\n", wantErr: "empty table header"},
		{name: "unsupported array table", text: "[[providers.lab.extra]]\n", wantErr: "unsupported array table"},
		{name: "missing equals", text: "[providers.lab]\nbase_url\n", wantErr: "expected key = value"},
		{name: "empty key", text: "[providers.lab]\n = \"x\"\n", wantErr: "empty key"},
		{name: "empty value", text: "[providers.lab]\nbase_url = \n", wantErr: "empty value"},
		{name: "invalid quoted string", text: "[providers.lab]\nbase_url = \"x\n", wantErr: "invalid quoted string"},
		{name: "invalid literal string", text: "[providers.lab]\nbase_url = 'x\n", wantErr: "invalid literal string"},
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
		Key:     KeySource{Env: "JCODE_TEST_KEY", DotEnv: "/srv/lab/keys.env"},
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

package aimodels

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQwenFileKeys(t *testing.T) {
	// The fixtures contain actual non-breaking and em spaces.
	for _, tc := range []struct{ scenario, file, want string }{
		{"leading NBSP", " TOKEN=current", "current"},
		{"around equals", "TOKEN=old\nTOKEN = current#comment", "current"},
		{"export and quotes", "export TOKEN = 'kept #inside' #outside", "kept #inside"},
		{"multiline", "OTHER='first\n TOKEN=inside\nlast'", ""},
		{"cleared", "TOKEN=old\n TOKEN = #cleared", ""},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			if qwenFileKey(tc.file, "TOKEN") != tc.want {
				t.Fatal("wrong dotenv assignment")
			}
		})
	}
}

func TestJcodeFileKeys(t *testing.T) {
	const primary, legacy = "ZHIPU_API_KEY", "ZAI_API_KEY"
	for _, name := range []string{primary, legacy} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	src := KeySource{Env: primary, DotEnv: filepath.Join(t.TempDir(), "provider.env")}
	modelFile(t, src.DotEnv, "ZAI_API_KEY='first#literal'\nZAI_API_KEY=second\n")
	if resolveKey("jcode", src) != "first#literal" {
		t.Error("legacy-only file must supply the first usable value")
	}
	if resolveKey("qwen", src) != "" {
		t.Error("jcode fallback leaked to another agent")
	}

	t.Setenv(legacy, " 'legacy-env' ")
	if resolveKey("jcode", src) != "legacy-env" {
		t.Error("legacy environment must precede the legacy file entry")
	}
	modelFile(t, src.DotEnv, "ZAI_API_KEY=old\nZHIPU_API_KEY=primary\n")
	if resolveKey("jcode", src) != "primary" {
		t.Error("a primary file entry must beat both legacy sources")
	}
	t.Setenv(primary, "primary-env")
	if resolveKey("jcode", src) != "primary-env" {
		t.Error("primary environment must win")
	}
	if err := os.Unsetenv(primary); err != nil {
		t.Fatal(err)
	}
	src.DotEnv = filepath.Join(t.TempDir(), "absent.env")
	if resolveKey("jcode", src) != "" {
		t.Error("a missing provider file must prevent legacy fallback")
	}
	if jcodeFileKey("ZHIPU_API_KEY=other", legacy) != "" {
		t.Error("the alias must not work in reverse")
	}
	if jcodeFileKey("ZAI_API_KEY=other", "UNRELATED_KEY") != "" {
		t.Error("unrelated key must not use the legacy alias")
	}
}

package aigateway

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

const providerSecret = "sk-provider-secret-SHOULD-NOT-LEAK"

func TestKeySourceFile(t *testing.T) {
	home := t.TempDir()
	m := New(home, "linux", true)
	read := func(name string) (string, error) {
		return m.providerKey(t.Context(), config.GatewayProvider{Provider: "openai", KeyFile: "~/" + name})
	}
	put(t, filepath.Join(home, "good"), providerSecret+"\n", 0600)
	if got, err := read("good"); err != nil || got != providerSecret {
		t.Fatalf("a 0600 file must be read without its line break: %v", err)
	}
	put(t, filepath.Join(home, "group"), providerSecret, 0600)
	if err := os.Chmod(filepath.Join(home, "group"), 0640); err != nil {
		t.Fatal(err)
	}
	// The owner cannot read this one, so the open already fails.
	put(t, filepath.Join(home, "unreadable"), providerSecret, 0600)
	if err := os.Chmod(filepath.Join(home, "unreadable"), 0044); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("good", filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(home, "two"), providerSecret+"\n"+providerSecret+"\n", 0600)
	put(t, filepath.Join(home, "empty"), "\n", 0600)
	put(t, filepath.Join(home, "bom"), "\ufeff"+providerSecret, 0600)
	put(t, filepath.Join(home, "masked"), providerSecret[:8]+"****"+providerSecret[len(providerSecret)-4:], 0600)
	put(t, filepath.Join(home, "letter"), providerSecret+"\u00e9", 0600)
	put(t, filepath.Join(home, "bytes"), providerSecret+"\xff", 0600)
	for name, want := range map[string]string{"group": "-rw-r-----", "unreadable": "mode ----r--r--", "link": "mode L", "dir": "mode d", "two": "line breaks", "empty": "empty", "bytes": "printable ASCII", "bom": "byte order mark", "letter": "printable ASCII", "masked": "masked key", "absent": "cannot open"} {
		_, err := read(name)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), providerSecret) {
			t.Errorf("%s: want a refusal with %q: %v", name, want, err)
		}
	}
	keyOwner = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { keyOwner = os.Geteuid })
	if _, err := read("good"); err == nil || !strings.Contains(err.Error(), "another user") {
		t.Errorf("a file of another user must be refused: %v", err)
	}
}

// A path through a symlinked directory names the file the system finds there,
// not the one left after "dir/.." is removed as text.
func TestKeySourceFileKeepsThePathAsWritten(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "project", "live"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(data, "project", "live"), filepath.Join(home, "current")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(data, "project", "key"), providerSecret, 0600)
	put(t, filepath.Join(home, "key"), "another-private-file", 0600)
	m := New(home, "linux", true)
	for _, path := range []string{"~/current/../key", home + "/current/../key"} {
		got, err := m.providerKey(t.Context(), config.GatewayProvider{Provider: "openai", KeyFile: path})
		if err != nil || got != providerSecret {
			t.Errorf("%s must read the file behind the link: wrong file %v, error %v", path, got == "another-private-file", err)
		}
	}
}

// security prints a password with a non-printable byte as hex digits, which
// would otherwise pass as a key.
func TestKeySourceKeychainRefusesHexOutput(t *testing.T) {
	m := New(t.TempDir(), "darwin", false)
	m.serviceHome = func() (string, error) { return m.home, nil }
	p := config.GatewayProvider{Provider: "openai", KeyKeychain: "svc"}
	for name, stored := range map[string]string{"line break": providerSecret + "\n", "letter": providerSecret + "\u00e9", "tab": "\t" + providerSecret, "byte": providerSecret + "\xff"} {
		printed := hex.EncodeToString([]byte(stored))
		m.run = func(context.Context, []string, string, ...string) (string, error) { return printed + "\n", nil }
		got, err := m.providerKey(t.Context(), p)
		if got != "" || err == nil || !strings.Contains(err.Error(), "hex digits") || strings.Contains(err.Error(), printed) || strings.Contains(err.Error(), providerSecret) {
			t.Errorf("%s: want a refusal without the key: %v", name, err)
		}
	}
	m.run = func(context.Context, []string, string, ...string) (string, error) { return providerSecret + "\n", nil }
	if got, err := m.providerKey(t.Context(), p); err != nil || got != providerSecret {
		t.Errorf("a plain key must still be read: %v", err)
	}
}

func TestKeySourceKeychain(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	t.Setenv("OMNIROUTE_LAB_TOKEN", routeSecret)
	put(t, filepath.Join(bin, "security"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$(dirname \"$0\")/argv\"\nenv > \"$(dirname \"$0\")/env\"\n[ \"$4\" = svc ] || { echo "+providerSecret+" ; exit 44; }\necho "+providerSecret+"\n", 0700)
	p := config.GatewayProvider{Provider: "openai", KeyKeychain: "svc"}
	// A home that is not the account's own never reaches security.
	if _, err := New(t.TempDir(), "darwin", true).providerKey(t.Context(), p); err == nil || !strings.Contains(err.Error(), "key_file") {
		t.Fatalf("a separate home must not read the login keychain: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bin, "argv")); !os.IsNotExist(err) {
		t.Fatal("security ran for a separate home")
	}
	own := New(t.TempDir(), "darwin", false)
	own.serviceHome = func() (string, error) { return own.home, nil }
	if got, err := own.providerKey(t.Context(), p); err != nil || got != providerSecret {
		t.Fatalf("the keychain key must be read: %v", err)
	}
	if argv := strings.Fields(load(t, filepath.Join(bin, "argv"))); !slices.Equal(argv, []string{"find-generic-password", "-w", "-s", "svc"}) {
		t.Fatalf("security gets the service name only: %v", argv)
	}
	if strings.Contains(load(t, filepath.Join(bin, "env")), routeSecret) {
		t.Fatal("security must not receive the management token")
	}
	p.KeyKeychain = "other"
	if _, err := own.providerKey(t.Context(), p); err == nil || !strings.Contains(err.Error(), "Keychain item") || strings.Contains(err.Error(), providerSecret) {
		t.Fatalf("a failed read must not print the output: %v", err)
	}
	if _, err := New(t.TempDir(), "linux", true).providerKey(t.Context(), p); err == nil || !strings.Contains(err.Error(), "only on macOS") {
		t.Fatalf("key_keychain is macOS only: %v", err)
	}
}

package aigateway

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// keyOwner is the user a key file must belong to.
var keyOwner = os.Geteuid

const maxKeyBytes = 32 << 10

// providerKey reads a provider key from its configured source. The key stays
// in memory; no error carries it.
func (m *Manager) providerKey(ctx context.Context, p config.GatewayProvider) (string, error) {
	var key string
	var err error
	if p.KeyFile != "" {
		key, err = m.keyFromFile(p.KeyFile)
	} else {
		key, err = m.keyFromKeychain(ctx, p.KeyKeychain)
	}
	if err != nil {
		return "", err
	}
	// One line break ends a file and the security output.
	key = strings.TrimSuffix(strings.TrimSuffix(key, "\n"), "\r")
	// A key travels in an HTTP header, so only printable ASCII can work. This
	// also refuses a byte order mark, which the gateway would trim, and invalid
	// UTF-8, which JSON would replace. An asterisk means a masked key.
	notKey := func(r rune) bool { return r <= ' ' || r > '~' || r == '*' }
	if key == "" || len(key) > maxKeyBytes || strings.ContainsFunc(key, notKey) {
		return "", errors.New("the provider key source is empty, too large, or holds characters a key cannot have. Allowed are printable ASCII characters without spaces and asterisks, so no line breaks, no byte order mark and no masked key. Store only the API key in it and retry")
	}
	return key, nil
}

func (m *Manager) keyFromFile(path string) (string, error) {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		// Not filepath.Join: it removes "dir/.." as text, which names another
		// file when dir is a symlink. The system must resolve the path as written.
		path = m.home + "/" + rest
	}
	// The open file is checked and read, so a swap of the path cannot pass a
	// different file. O_NONBLOCK keeps a FIFO from hanging the open.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if info, statErr := os.Lstat(path); statErr == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0) {
			return "", keyFileRefusal(path, info.Mode())
		}
		return "", fmt.Errorf("cannot open key_file %s. Check that it exists and that you can read it", path)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("cannot inspect key_file %s. Check its permissions and retry", path)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", keyFileRefusal(path, info.Mode())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != keyOwner() {
		return "", fmt.Errorf("key_file %s (mode %s) belongs to another user. Use a file you own with mode 0600", path, info.Mode())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyBytes+3))
	if err != nil {
		return "", fmt.Errorf("cannot read key_file %s. Check the file and retry", path)
	}
	return string(data), nil
}

func keyFileRefusal(path string, mode os.FileMode) error {
	return fmt.Errorf("key_file %s has mode %s. dot reads only a regular file, not a symlink, with no group or other permission. Use such a file and set it to mode 0600", path, mode)
}

func (m *Manager) keyFromKeychain(ctx context.Context, service string) (string, error) {
	if m.platform != "darwin" {
		return "", errors.New("key_keychain works only on macOS. Set key_file for this provider or run the command on a Mac")
	}
	// security searches the keychains of the account that runs dot, whatever
	// home is selected, so a separate home must not use it.
	if err := m.checkServiceHome(); err != nil {
		return "", errors.New("key_keychain reads the Keychain of the logged-in user, so it works only with that user's home. Set key_file for this provider, or run the command without --home and DOTFILES_HOME")
	}
	// The child gets no management token. Its output is the key, so neither
	// the output nor the error is passed on.
	env := []string{"HOME=" + m.home, "USER=" + os.Getenv("USER"), "PATH=" + os.Getenv("PATH")}
	out, err := m.run(ctx, env, "security", "find-generic-password", "-w", "-s", service)
	if err != nil {
		return "", errors.New("cannot read the Keychain item named by key_keychain. Check that a generic password with that service name exists, unlock the login keychain, approve the prompt and retry")
	}
	// security prints a password that holds a non-printable byte as hex digits
	// (SecurityTool/macOS/keychain_find.c), which would pass as another key.
	// No Anthropic or OpenAI key is hex only.
	raw, err := hex.DecodeString(strings.TrimSuffix(out, "\n"))
	if err == nil && bytes.ContainsFunc(raw, func(r rune) bool { return r < ' ' || r > '~' }) {
		return "", errors.New("the Keychain item named by key_keychain seems to hold a line break or another character a key cannot have, because security printed it as hex digits. Store only the API key in it and retry")
	}
	return out, nil
}

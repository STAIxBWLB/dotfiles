package aigateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const storageDatabase = "storage.sqlite"

// backup checks metadata only. OmniRoute owns the contents of its database and
// recovery artifacts. A unique name ensures an older backup cannot satisfy the check.
func (m *Manager) backup(ctx context.Context, bin string, state hostState) (string, error) {
	dataDir := state.DataDir
	if dataDir == "" {
		dataDir = filepath.Join(m.home, ".omniroute")
	}
	info, err := os.Stat(filepath.Join(dataDir, storageDatabase))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Sprintf("No OmniRoute database in DATA_DIR %s. Nothing to back up.", dataDir), nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("cannot verify the OmniRoute database in DATA_DIR %s. Check the data directory and permissions before retrying", dataDir)
	}
	name := "dot-upgrade-" + rand.Text()
	path := filepath.Join(dataDir, "backups", "omniroute-backup-"+name)
	if _, err := m.run(ctx, m.backupEnv(state), bin, "backup", "create", "--name", name); err != nil {
		return "", fmt.Errorf("OmniRoute backup failed in DATA_DIR %s. Check the backup destination and retry before changing versions", dataDir)
	}
	info, err = os.Stat(filepath.Join(path, storageDatabase))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("OmniRoute did not create a database backup in DATA_DIR %s. Check the backup destination and retry before changing versions", dataDir)
	}
	return "OmniRoute backup completed in " + path, nil
}

func (m *Manager) backupEnv(state hostState) []string {
	env := []string{"HOME=" + m.home, "PATH=" + os.Getenv("PATH"), "OMNIROUTE_NO_UPDATE_NOTIFIER=1"}
	if state.RunsHere {
		for _, key := range []string{"OMNIROUTE_CLI_TOKEN", "OMNIROUTE_API_KEY"} {
			if value, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+value)
			}
		}
	}
	if state.DataDir != "" {
		env = append(env, "DATA_DIR="+state.DataDir, "OMNIROUTE_CLI_SKIP_DEFAULT_DATA_ENV=1")
	}
	return env
}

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
	dataDir, err := m.backupDataDir(state)
	if err != nil {
		return "", err
	}
	hasDatabase, err := databaseExists(dataDir)
	if err != nil {
		return "", err
	}
	if !hasDatabase {
		return fmt.Sprintf("No OmniRoute database in DATA_DIR %s. Nothing to back up.", dataDir), nil
	}
	name := "dot-upgrade-" + rand.Text()
	path := filepath.Join(dataDir, "backups", "omniroute-backup-"+name)
	if _, err := m.run(ctx, m.backupEnv(state, dataDir), bin, "backup", "create", "--name", name); err != nil {
		return "", fmt.Errorf("OmniRoute backup failed in DATA_DIR %s. Check the backup destination and retry before changing versions", dataDir)
	}
	info, err := os.Stat(filepath.Join(path, storageDatabase))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("OmniRoute did not create a database backup in DATA_DIR %s. Check the backup destination and retry before changing versions", dataDir)
	}
	return "OmniRoute backup completed in " + path, nil
}

func (m *Manager) backupDataDir(state hostState) (string, error) {
	if state.DataDir != "" {
		return state.DataDir, nil
	}
	if state.XDGConfigHome == nil {
		return "", errors.New("the enrolled gateway's XDG_CONFIG_HOME is unknown. Rerun setup at the installed version with the service's XDG_CONFIG_HOME, or configure its existing data_dir, before upgrading")
	}
	legacy := filepath.Join(m.home, ".omniroute")
	if *state.XDGConfigHome == "" {
		return legacy, nil
	}
	xdg := filepath.Join(*state.XDGConfigHome, "omniroute")
	info, err := os.Stat(legacy)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return xdg, nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot inspect legacy OmniRoute directory %s. Check permissions before retrying", legacy)
	}
	// OmniRoute prefers an existing legacy directory unless only XDG has the database.
	legacyDB, err := databaseExists(legacy)
	if err != nil || legacyDB {
		return legacy, err
	}
	xdgDB, err := databaseExists(xdg)
	if err != nil || xdgDB {
		return xdg, err
	}
	return legacy, nil
}

func databaseExists(dir string) (bool, error) {
	info, err := os.Stat(filepath.Join(dir, storageDatabase))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return false, fmt.Errorf("cannot verify the OmniRoute database in DATA_DIR %s. Check the data directory and permissions before retrying", dir)
	}
	return true, nil
}

func (m *Manager) backupEnv(state hostState, dataDir string) []string {
	env := []string{"HOME=" + m.home, "PATH=" + os.Getenv("PATH"), "OMNIROUTE_NO_UPDATE_NOTIFIER=1"}
	if state.RunsHere {
		for _, key := range []string{"OMNIROUTE_CLI_TOKEN", "OMNIROUTE_API_KEY"} {
			if value, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+value)
			}
		}
	}
	if state.XDGConfigHome != nil {
		env = append(env, "XDG_CONFIG_HOME="+*state.XDGConfigHome)
	}
	return append(env, "DATA_DIR="+dataDir, "OMNIROUTE_CLI_SKIP_DEFAULT_DATA_ENV=1")
}

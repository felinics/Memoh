package quarantine

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
)

func TestOfflineCommandsRefuseExtendedACLs(t *testing.T) {
	for _, name := range []string{".", daemon.StateFile, statelock.FileName, daemon.StateFile + "-wal", daemon.StateFile + "-shm", daemon.StateFile + "-journal"} {
		t.Run(name, func(t *testing.T) {
			dir, id := privateStateDir(t), "evt_"+rand.Text()
			seedQuarantinedEvent(t, dir, id)
			path := filepath.Join(dir, name)
			access := "everyone allow read"
			if name == "." {
				access = "everyone allow list,search"
			} else if name != daemon.StateFile {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			changeACL(t, "+a", access, path)
			if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("mode changed: %v %v", info, err)
			}
			quarantineCommand(t, clikit.ExitConfig, "list", "--state-dir", dir)
			quarantineCommand(t, clikit.ExitConfig, "requeue", "--state-dir", dir, id)
			changeACL(t, "-N", path)
			if name != "." && name != daemon.StateFile && name != statelock.FileName {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			quarantineCommand(t, clikit.ExitOK, "requeue", "--state-dir", dir, id)
		})
	}
}

func changeACL(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/chmod", args...) //nolint:gosec // G204: fixed ACL operations on files in a private test directory.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("change ACL: %s: %v", out, err)
	}
}

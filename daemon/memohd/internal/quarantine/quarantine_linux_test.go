package quarantine

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
)

func TestOfflineRequeueRefusesReplaceableParent(t *testing.T) {
	dir, id := privateStateDir(t), "evt_"+rand.Text()
	seedQuarantinedEvent(t, dir, id)
	parent := filepath.Dir(dir)
	if err := os.Chmod(parent, 0o770); err != nil { //nolint:gosec // G302: the test requires a group-writable parent inside t.TempDir().
		t.Fatal(err)
	}
	quarantineCommand(t, clikit.ExitConfig, "requeue", "--state-dir", dir, id)
	if err := os.Chmod(parent, 0o700); err != nil { //nolint:gosec // G302: restore owner-only traversal of the test directory.
		t.Fatal(err)
	}
	quarantineCommand(t, clikit.ExitOK, "requeue", "--state-dir", dir, id)
}

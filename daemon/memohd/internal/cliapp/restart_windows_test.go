package cliapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
)

func TestWindowsRequiresManualUpdateWithoutPinnedLauncher(t *testing.T) {
	launcher := filepath.Join(t.TempDir(), "bin", "memoh-client.exe")
	cfg := config{token: machineCredential(t)}
	var diag strings.Builder
	code := restart(launcher, service.PinLauncher(launcher), release.Number()+1, nil, cfg, &diag)
	if code != clikit.ExitConfig || !strings.Contains(diag.String(), "update manually") || strings.Contains(diag.String(), cfg.token) {
		t.Fatal("expected manual update without disclosing the credential")
	}
}

func TestWindowsPinnedLauncherCannotBeReplaced(t *testing.T) {
	launcher := filepath.Join(t.TempDir(), "bin", "memoh-client.exe")
	if err := os.Mkdir(filepath.Dir(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("private launcher"), 0o600); err != nil {
		t.Fatal(err)
	}
	pinned := service.PinLauncher(launcher)
	if pinned == nil {
		t.Fatal("failed to pin launcher")
	}
	defer pinned.Close()
	if os.Rename(launcher, launcher+".old") == nil || os.WriteFile(launcher, nil, 0o600) == nil {
		t.Fatal("pinned launcher was mutable")
	}
}

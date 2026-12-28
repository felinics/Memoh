package cliapp

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
)

func TestWindowsRequiresManualUpdate(t *testing.T) {
	launcher := filepath.Join(t.TempDir(), "bin", "memoh-client.exe")
	cfg := config{token: machineCredential(t)}
	var diag strings.Builder
	code := restart(launcher, service.PinLauncher(launcher), release.Number()+1, nil, cfg, &diag)
	if code != clikit.ExitConfig || !strings.Contains(diag.String(), "update manually") || strings.Contains(diag.String(), cfg.token) {
		t.Fatal("expected manual update without disclosing the credential")
	}
}

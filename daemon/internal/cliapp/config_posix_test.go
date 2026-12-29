//go:build !windows

package cliapp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
)

func TestFileRootExcludesProfilesStoredApartFromState(t *testing.T) {
	t.Parallel()
	home, state, project := t.TempDir(), t.TempDir(), t.TempDir()
	writeProfile(t, home, "")
	env := configEnv{"XDG_CONFIG_HOME": home, serverEnv: "https://example.com"}
	check := func(root string, want error) {
		t.Helper()
		cfg, err := env.load(t, machineCredential(t), "--file-root", root, "--state-dir", state)
		if err != nil {
			t.Fatal(err)
		}
		f, err := filesystem.Open(cfg.fileRoot, cfg.stateDir, cfg.workdir, cfg.profilePath)
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, want) {
			t.Errorf("file root %s: got %v, want %v", root, err, want)
		}
	}
	check(project, nil)
	check(home, os.ErrPermission)
	path := filepath.Join(home, appName, "config.json")
	target := filepath.Join(project, "profile")
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	check(project, os.ErrPermission)
	check(home, os.ErrPermission)
}

func TestReadableCredentialFileIsRefused(t *testing.T) {
	home := t.TempDir()
	writeProfile(t, home, privateDetail)
	if err := os.Chmod(filepath.Join(home, appName, "config.json"), 0o644); err != nil { //nolint:gosec // G302: verify rejection of an exposed dummy profile in a private test directory.
		t.Fatal(err)
	}
	env := configEnv{"XDG_CONFIG_HOME": home}
	_, err := env.load(t, machineCredential(t))
	if clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "stored credentials") || strings.Contains(err.Error(), privateDetail) {
		t.Fatal("expected the readable credential file to be refused without disclosing it")
	}
}

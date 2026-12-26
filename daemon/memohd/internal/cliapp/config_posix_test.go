//go:build !windows

package cliapp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
)

func TestFileRootExcludesProfilesStoredApartFromState(t *testing.T) {
	t.Parallel()
	home, state, project := t.TempDir(), t.TempDir(), t.TempDir()
	writeProfile(t, home, 0o600)
	getenv := func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return home
		}
		return ""
	}
	check := func(root string, want error) {
		t.Helper()
		cfg, err := loadConfig([]string{"--file-root", root, "--state-dir", state}, io.Discard, getenv)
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
	writeProfile(t, home, 0o644)
	_, err := loadConfig(nil, io.Discard, func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return home
		}
		return ""
	})
	if clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "accessible to other users") {
		t.Fatalf("loadConfig = %v, want the file refused", err)
	}
}

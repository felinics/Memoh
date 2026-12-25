//go:build !windows

package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/cli/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/cli/memohd/internal/store"
	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream/upstreamtest"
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

func TestOfflineInspectionRefusesSharedState(t *testing.T) {
	dir := privateStateDir(t)
	st := openEventStore(t, dir)
	if err := st.Bind(t.Context(), upstreamtest.DefaultIdentity, store.CredentialFingerprint{}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	quarantineCommand(t, 0, "list", "--state-dir", dir)
	db := filepath.Join(dir, daemon.StateFile)
	alias := filepath.Join(privateStateDir(t), daemon.StateFile)
	if err := os.Link(db, alias); err != nil {
		t.Fatal(err)
	}
	quarantineCommand(t, clikit.ExitConfig, "list", "--state-dir", filepath.Dir(alias))
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: exercise rejection of a directory readable by other users.
		t.Fatal(err)
	}
	quarantineCommand(t, clikit.ExitConfig, "list", "--state-dir", dir)
}

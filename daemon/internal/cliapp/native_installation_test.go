package cliapp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
)

func TestOpenDaemonUpdaterVersionAndChannelPolicy(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("HOME", base)
	t.Setenv("AppData", base)

	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{serviceDir, binDir} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	platform, binName, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	native := filepath.Join(binDir, binName)
	binRoot, err := os.OpenRoot(binDir)
	if err != nil {
		t.Fatal(err)
	}
	binFile, err := binRoot.OpenFile(binName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = binRoot.Close()
		t.Fatal(err)
	}
	if _, err = binFile.WriteString("bin"); err == nil {
		err = binFile.Chmod(0o700)
	}
	if closeErr := binFile.Close(); err == nil {
		err = closeErr
	}
	if closeErr := binRoot.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	prevBuild := clientversion.Build
	t.Cleanup(func() { clientversion.Build = prevBuild })

	saveInst := func(channel string, autoUpdate bool) {
		t.Helper()
		inst := selfupdate.Installation{
			Schema:     1,
			Source:     selfupdate.SourceOSSHTTPS,
			BaseURL:    "https://cdn.example.com/cli",
			Channel:    channel,
			Platform:   platform,
			Native:     native,
			AutoUpdate: autoUpdate,
		}
		if saveErr := selfupdate.Save(root, inst); saveErr != nil {
			t.Fatal(saveErr)
		}
	}

	saveInst(clientdist.ChannelSnapshot, true)
	clientversion.Build = "0.0.1-SNAPSHOT.1"
	if u := openDaemonUpdater(native, true, nil); u != nil {
		u.close()
		t.Fatal("openDaemonUpdater must return nil for pipe launch")
	}
	if u := openDaemonUpdater("", false, nil); u != nil {
		u.close()
		t.Fatal("openDaemonUpdater must return nil for empty native path")
	}
	for _, bad := range []string{"dev", "0.0.0"} {
		clientversion.Build = bad
		if u := openDaemonUpdater(native, false, nil); u != nil {
			u.close()
			t.Fatalf("openDaemonUpdater must return nil for invalid build %q", bad)
		}
	}

	clientversion.Build = "0.0.1-SNAPSHOT.1"
	for _, ch := range []string{clientdist.ChannelSnapshot, clientdist.ChannelStable} {
		saveInst(ch, true)
		u := openDaemonUpdater(native, false, nil)
		if u == nil || !u.enabled {
			if u != nil {
				u.close()
			}
			t.Fatalf("expected enabled updater for valid snapshot with historical channel %q", ch)
		}
		u.close()
	}

	disabled := openDaemonUpdater(native, false, func(k string) (string, bool) {
		return "1", k == selfupdate.NoAutoUpdateEnv
	})
	if disabled == nil || disabled.enabled {
		if disabled != nil {
			disabled.close()
		}
		t.Fatal("expected disabled updater when MEMOH_NO_AUTO_UPDATE=1")
	}
	disabled.close()

	saveInst(clientdist.ChannelSnapshot, false)
	optOut := openDaemonUpdater(native, false, nil)
	if optOut == nil || optOut.enabled {
		if optOut != nil {
			optOut.close()
		}
		t.Fatal("expected disabled updater when persisted auto_update=false")
	}
	optOut.close()
}

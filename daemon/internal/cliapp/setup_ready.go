package cliapp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The service manager starts a separate process. Give that process a
// one-time rendezvous inside the private registration directory (which may
// reside beneath the home directory), separate from the daemon's state
// directory and non-home projects. Only a directory created by this setup
// can confirm this installation.
func setupNotice(server, workspace string) string {
	return fmt.Sprintf(".setup-%x", sha256.Sum256([]byte(server+"\x00"+workspace)))
}

func (i *installation) startAndConfirm(ctx context.Context, r registration, start func() error) (bool, error) {
	dir := setupNotice(r.Connector, r.Workspace)
	if err := i.root.Mkdir(dir, 0o700); err != nil {
		// A missing or stale notice must not block the service or imply success.
		return false, start()
	}
	ready := filepath.Join(dir, "online")
	defer func() {
		_ = i.root.Remove(ready)
		_ = i.root.Remove(dir)
	}()
	if err := start(); err != nil {
		return false, err
	}
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if info, err := i.root.Lstat(ready); err == nil && info.IsDir() {
			return true, nil
		}
		select {
		case <-wait.Done():
			return false, nil
		case <-tick.C:
		}
	}
}

func setupConfirmation(cfg config) func() {
	if filepath.Base(cfg.stateDir) != cfg.workspaceID {
		return nil
	}
	path := filepath.Join(filepath.Dir(cfg.stateDir), setupNotice(cfg.server, cfg.workspaceID))
	if !verifyExclusivePrivateDir(path) {
		return nil
	}
	original, err := os.Lstat(path)
	if err != nil || !original.IsDir() {
		return nil
	}
	return sync.OnceFunc(func() {
		root, err := os.OpenRoot(path)
		if err != nil {
			return
		}
		defer func() { _ = root.Close() }()
		if info, err := root.Stat("."); err == nil && os.SameFile(original, info) {
			_ = root.Mkdir("online", 0o700)
		}
	})
}

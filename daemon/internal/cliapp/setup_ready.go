package cliapp

import (
	"context"
	"crypto/sha256"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	nativeAckSchema       = 1
	nativeAckFileName     = "ack.json"
	maxNativeAckScanItems = 256
	nativeAckPollInterval = 50 * time.Millisecond
)

type nativeLinkAckRecord struct {
	Schema       int       `json:"schema"`
	CredentialID string    `json:"credential_id"`
	WorkspaceID  string    `json:"workspace_id"`
	ConfirmedAt  time.Time `json:"confirmed_at"`
}

// The service manager starts a separate process. Give that process a
// one-time rendezvous inside the private registration directory (which may
// reside beneath the home directory), separate from the daemon's state
// directory and non-home projects. Only a directory created by this setup
// can confirm this installation.
func setupNotice(server, workspace string) string {
	return fmt.Sprintf(".setup-%x", sha256.Sum256([]byte(server+"\x00"+workspace)))
}

func nativeAckNoticePrefix(connector, workspace string) string {
	sum := sha256.Sum256([]byte(connector + "\x00" + workspace))
	return fmt.Sprintf(".native-ack-%x-", sum[:8])
}

func (i *installation) startAndConfirm(ctx context.Context, r registration, start func() error) (bool, error) {
	return i.startAndConfirmWithRequirement(ctx, r, false, start)
}

func (i *installation) startAndConfirmWithRequirement(ctx context.Context, r registration, requireReady bool, start func() error) (bool, error) {
	if err := start(); err != nil {
		return false, err
	}
	serviceDir := ""
	if i != nil && i.root != nil {
		serviceDir = i.root.Name()
	}
	if serviceDir == "" {
		if requireReady {
			return false, clikit.Configf("cannot verify local workspace daemon takeover without a service directory")
		}
		return false, nil
	}
	timeout := 3 * time.Second
	if requireReady {
		timeout = 5 * time.Second
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if probeLocalDaemonReady(wait, serviceDir, r) {
			return true, nil
		}
		select {
		case <-wait.Done():
			if requireReady {
				return false, clikit.ConfigWithHint(
					fmt.Sprintf("workspace daemon did not take over local IPC for %s before timeout", r.Workspace),
					fmt.Sprintf("Inspect '%s daemon status' and retry '%s setup --resume-enrollment'.", i.launcherCommand(), i.launcherCommand()),
				)
			}
			return false, nil
		case <-tick.C:
		}
	}
}

func probeLocalDaemonReady(ctx context.Context, serviceDir string, r registration) bool {
	ws, err := localWorkspaceStatus(ctx, serviceDir)
	return err == nil && ws.RegistrationState == owneripc.RegistrationStateRegistered &&
		strings.TrimSpace(ws.WorkspaceID) == strings.TrimSpace(r.Workspace) &&
		sameNormalizedOrigin(ws.ServerOrigin, r.Server) &&
		sameNormalizedOrigin(ws.ConnectorOrigin, r.Connector)
}

func localWorkspaceStatus(ctx context.Context, serviceDir string) (owneripc.WorkspaceStatusResponse, error) {
	rec, err := owneripc.ReadEndpointRecord(serviceDir)
	if err != nil {
		return owneripc.WorkspaceStatusResponse{}, err
	}
	client, err := owneripc.NewClientForRecord(rec, owneripc.ClientConfig{
		ServiceDir:     serviceDir,
		RequestTimeout: 500 * time.Millisecond,
	})
	if err != nil {
		return owneripc.WorkspaceStatusResponse{}, err
	}
	return client.WorkspaceStatus(ctx)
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

func nativeLinkAckCallback(cfg config, credentialID string) func() {
	serviceDir := resolveAckServiceDir(cfg)
	credID := strings.TrimSpace(credentialID)
	if serviceDir == "" || cfg.server == "" || cfg.workspaceID == "" || credID == "" || containsConfirmationSecret(credID) {
		return nil
	}
	return sync.OnceFunc(func() {
		writeNativeLinkAck(serviceDir, cfg.server, cfg.workspaceID, credID)
	})
}

func resolveAckServiceDir(cfg config) string {
	if strings.TrimSpace(cfg.serviceDir) != "" {
		return cfg.serviceDir
	}
	if cfg.workspaceID != "" && filepath.Base(cfg.stateDir) == cfg.workspaceID {
		return filepath.Dir(cfg.stateDir)
	}
	return ""
}

func writeNativeLinkAck(serviceDir, connector, workspaceID, credentialID string) {
	root, err := openVerifiedPrivateServiceRoot(serviceDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()

	dir, err := root.Open(".")
	if err != nil {
		return
	}
	entries, readErr := dir.ReadDir(maxNativeAckScanItems)
	_ = dir.Close()
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) && len(entries) == 0 {
		return
	}
	prefix := nativeAckNoticePrefix(connector, workspaceID)
	payload, err := json.Marshal(nativeLinkAckRecord{
		Schema:       nativeAckSchema,
		CredentialID: credentialID,
		WorkspaceID:  workspaceID,
		ConfirmedAt:  time.Now().UTC(),
	})
	if err != nil || containsConfirmationSecret(string(payload)) {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		writeNativeAckToEntry(root, serviceDir, entry.Name(), payload)
	}
}

func writeNativeAckToEntry(serviceRoot *os.Root, serviceDir, entryName string, payload []byte) {
	dirPath := filepath.Join(serviceDir, entryName)
	if !verifyExclusivePrivateDir(dirPath) {
		return
	}
	lstatInfo, err := serviceRoot.Lstat(entryName)
	if err != nil || !lstatInfo.IsDir() || lstatInfo.Mode()&os.ModeSymlink != 0 {
		return
	}
	ackRoot, err := serviceRoot.OpenRoot(entryName)
	if err != nil {
		return
	}
	defer func() { _ = ackRoot.Close() }()
	if opened, statErr := ackRoot.Stat("."); statErr != nil || !os.SameFile(lstatInfo, opened) {
		return
	}
	_ = store.WriteAtomicPrivateDurable(ackRoot, nativeAckFileName, payload)
}

func openVerifiedPrivateServiceRoot(serviceDir string) (*os.Root, error) {
	if !verifyExclusivePrivateDir(serviceDir) {
		return nil, errors.New("unsafe service directory")
	}
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		return nil, err
	}
	opened, statErr := root.Stat(".")
	current, lstatErr := os.Lstat(serviceDir)
	if statErr != nil || lstatErr != nil || !os.SameFile(opened, current) || !verifyExclusivePrivateDir(serviceDir) {
		_ = root.Close()
		return nil, errors.New("unsafe service directory")
	}
	return root, nil
}

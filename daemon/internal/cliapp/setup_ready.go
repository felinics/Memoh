package cliapp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
)

const (
	nativeAckSchema       = 1
	nativeAckFileName     = "ack.json"
	maxNativeAckBytes     = 4096
	maxNativeAckScanItems = 256
	nativeAckPollInterval = 50 * time.Millisecond
)

type nativeLinkAckRecord struct {
	Schema       int       `json:"schema"`
	CredentialID string    `json:"credential_id"`
	WorkspaceID  string    `json:"workspace_id"`
	ConfirmedAt  time.Time `json:"confirmed_at"`
}

// nativeLinkAckWatcher owns one private per-setup rendezvous directory beneath
// serviceDir used to confirm that the daemon's new native LINK connection
// received its first heartbeat ACK for the newly bound credential_id.
type nativeLinkAckWatcher struct {
	serviceDir   string
	workspaceID  string
	dirName      string
	originalInfo os.FileInfo
}

func newNativeLinkAckWatcher(serviceDir, connector, workspaceID string) (*nativeLinkAckWatcher, error) {
	if strings.TrimSpace(serviceDir) == "" || strings.TrimSpace(connector) == "" || strings.TrimSpace(workspaceID) == "" {
		return nil, errors.New("invalid native link ack target")
	}
	root, err := openVerifiedPrivateServiceRoot(serviceDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	var nonce [16]byte
	if _, randErr := rand.Read(nonce[:]); randErr != nil {
		return nil, randErr
	}
	dirName := nativeAckNoticePrefix(connector, workspaceID) + hex.EncodeToString(nonce[:])
	if mkErr := root.Mkdir(dirName, 0o700); mkErr != nil {
		return nil, mkErr
	}
	info, statErr := root.Lstat(dirName)
	dirPath := filepath.Join(serviceDir, dirName)
	if statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !verifyExclusivePrivateDir(dirPath) {
		_ = root.Remove(dirName)
		return nil, errors.New("cannot verify native link ack directory")
	}
	return &nativeLinkAckWatcher{
		serviceDir:   serviceDir,
		workspaceID:  workspaceID,
		dirName:      dirName,
		originalInfo: info,
	}, nil
}

func (w *nativeLinkAckWatcher) wait(ctx context.Context, credentialID string, timeout time.Duration) (bool, error) {
	if w == nil || strings.TrimSpace(credentialID) == "" {
		return false, nil
	}
	if w.checkAck(credentialID) {
		return true, nil
	}
	if timeout <= 0 {
		return false, ctx.Err()
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(nativeAckPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-waitCtx.Done():
			return w.checkAck(credentialID), nil
		case <-ticker.C:
			if w.checkAck(credentialID) {
				return true, nil
			}
		}
	}
}

func (w *nativeLinkAckWatcher) checkAck(credentialID string) bool {
	root, err := openVerifiedPrivateServiceRoot(w.serviceDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()

	ackRoot, ok := w.openOwnedAckDir(root)
	if !ok {
		return false
	}
	defer func() { _ = ackRoot.Close() }()

	info, err := ackRoot.Lstat(nativeAckFileName)
	fullPath := filepath.Join(w.serviceDir, w.dirName, nativeAckFileName)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxNativeAckBytes ||
		!statelock.PrivateToUser(fullPath, info) {
		return false
	}
	raw, err := ackRoot.ReadFile(nativeAckFileName)
	if err != nil || containsConfirmationSecret(string(raw)) {
		return false
	}
	var rec nativeLinkAckRecord
	if unmarshalErr := json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return false
	}
	return rec.Schema == nativeAckSchema &&
		rec.CredentialID == credentialID &&
		rec.WorkspaceID == w.workspaceID &&
		!rec.ConfirmedAt.IsZero()
}

func (w *nativeLinkAckWatcher) close() {
	if w == nil || w.originalInfo == nil {
		return
	}
	root, err := openVerifiedPrivateServiceRoot(w.serviceDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()

	if ackRoot, ok := w.openOwnedAckDir(root); ok {
		_ = ackRoot.Remove(nativeAckFileName)
		_ = ackRoot.Close()
	}
	info, statErr := root.Lstat(w.dirName)
	if statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(w.originalInfo, info) {
		return
	}
	_ = root.Remove(w.dirName)
}

func (w *nativeLinkAckWatcher) openOwnedAckDir(serviceRoot *os.Root) (*os.Root, bool) {
	info, err := serviceRoot.Lstat(w.dirName)
	dirPath := filepath.Join(w.serviceDir, w.dirName)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
		!os.SameFile(w.originalInfo, info) || !verifyExclusivePrivateDir(dirPath) {
		return nil, false
	}
	ackRoot, err := serviceRoot.OpenRoot(w.dirName)
	if err != nil {
		return nil, false
	}
	opened, statErr := ackRoot.Stat(".")
	if statErr != nil || !os.SameFile(w.originalInfo, opened) {
		_ = ackRoot.Close()
		return nil, false
	}
	return ackRoot, true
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

// Package store binds a daemon state directory to one installation, tenant and workspace.
package store

import (
	"bytes"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
)

const (
	// IdentityFile names the private atomic binding file inside the state directory.
	IdentityFile = "identity.json"

	identityVersion  = 1
	maxIdentityBytes = 4 << 10
)

var (
	// ErrIdentityMismatch reports that the state directory is bound to another
	// server installation, tenant, or Workspace.
	ErrIdentityMismatch = errors.New("store: state directory belongs to another Workspace or server")
	// ErrNotEmpty prevents adopting an unrelated directory on first use.
	ErrNotEmpty = errors.New("store: unbound state directory contains other data")
)

// Identity names what a state directory belongs to. Replacing the machine
// credential does not change it.
type Identity struct {
	InstallationID string
	TenantID       string
	WorkspaceID    string
}

type identityRecord struct {
	Version        int    `json:"version"`
	InstallationID string `json:"installation_id"`
	TenantID       string `json:"tenant_id"`
	WorkspaceID    string `json:"workspace_id"`
}

// Store pins an opened state directory and holds its verified identity binding.
type Store struct {
	root        *os.Root
	profilePath string

	mu       sync.Mutex
	identity Identity
	bound    bool
}

// Open loads the existing binding or checks that the directory is new.
// The caller must hold the state directory lock.
func Open(dir, profilePath string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("store: resolve state directory: %w", err)
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("store: open state directory: %w", err)
	}
	s := &Store{root: root, profilePath: profilePath}
	s.identity, s.bound, err = readIdentity(root, abs)
	if err == nil && !s.bound {
		err = s.checkFreshDirectory()
	}
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return s, nil
}

// Close releases the pinned state directory handle.
func (s *Store) Close() error {
	return s.root.Close()
}

// Identity returns the directory's bound identity and whether one exists.
func (s *Store) Identity() (Identity, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identity, s.bound
}

// Bind records id if the directory is unbound, or verifies an exact match if
// it is already bound.
func (s *Store) Bind(id Identity) error {
	if !validIdentity(id) {
		return errors.New("store: incomplete identity")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bound {
		if s.identity != id {
			return fmt.Errorf("%w: bound to %s/%s/%s, got %s/%s/%s",
				ErrIdentityMismatch,
				s.identity.InstallationID, s.identity.TenantID, s.identity.WorkspaceID,
				id.InstallationID, id.TenantID, id.WorkspaceID)
		}
		return nil
	}
	// The directory may have changed while the server verified the credential.
	if err := s.checkFreshDirectory(); err != nil {
		return err
	}
	raw, err := json.Marshal(identityRecord{
		Version:        identityVersion,
		InstallationID: id.InstallationID,
		TenantID:       id.TenantID,
		WorkspaceID:    id.WorkspaceID,
	})
	if err != nil {
		return fmt.Errorf("store: encode identity: %w", err)
	}
	if err := WriteAtomicPrivate(s.root, IdentityFile, raw); err != nil {
		return fmt.Errorf("store: write identity: %w", err)
	}
	s.identity = id
	s.bound = true
	return nil
}

// The default state directory can also contain the daemon's configuration.
// Check only a fresh directory; a restart verifies the stored identity instead.
func (s *Store) checkFreshDirectory() error {
	dir, err := s.root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	// At most two entries are expected. Do not walk an arbitrary project tree.
	entries, err := dir.ReadDir(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || (entry.Name() != statelock.FileName && filepath.Join(s.root.Name(), entry.Name()) != s.profilePath) {
			return ErrNotEmpty
		}
	}
	return nil
}

func readIdentity(root *os.Root, dir string) (Identity, bool, error) {
	info, err := root.Lstat(IdentityFile)
	if errors.Is(err, os.ErrNotExist) {
		return Identity{}, false, nil
	}
	if err != nil {
		return Identity{}, false, fmt.Errorf("store: inspect %s: %w", IdentityFile, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxIdentityBytes || !statelock.PrivateToUser(filepath.Join(dir, IdentityFile), info) {
		return Identity{}, false, fmt.Errorf("store: invalid or non-private %s", IdentityFile)
	}
	raw, err := root.ReadFile(IdentityFile)
	if err != nil {
		return Identity{}, false, fmt.Errorf("store: read %s: %w", IdentityFile, err)
	}
	var rec identityRecord
	if unmarshalErr := json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return Identity{}, false, fmt.Errorf("store: decode %s: %w", IdentityFile, unmarshalErr)
	}
	canonical, err := json.Marshal(rec)
	id := Identity{
		InstallationID: rec.InstallationID,
		TenantID:       rec.TenantID,
		WorkspaceID:    rec.WorkspaceID,
	}
	if err != nil || !bytes.Equal(raw, canonical) || rec.Version != identityVersion || !validIdentity(id) {
		return Identity{}, false, fmt.Errorf("store: corrupted %s", IdentityFile)
	}
	return id, true, nil
}

func validIdentity(id Identity) bool {
	return validField(id.InstallationID) && validField(id.TenantID) && validField(id.WorkspaceID)
}

func validField(v string) bool {
	return v != "" && len(v) <= 256 && !strings.ContainsRune(v, 0)
}

// WriteAtomicPrivate publishes a complete record in a locked private directory.
func WriteAtomicPrivate(root *os.Root, name string, data []byte) error {
	if err := writeAtomicPrivateFile(root, name, data); err != nil {
		return err
	}
	syncDir(root)
	return nil
}

// WriteAtomicPrivateDurable publishes a complete private record and checks that
// the parent directory entry sync succeeds on POSIX filesystems that support it.
func WriteAtomicPrivateDurable(root *os.Root, name string, data []byte) error {
	if err := writeAtomicPrivateFile(root, name, data); err != nil {
		return err
	}
	return syncDirChecked(root)
}

func writeAtomicPrivateFile(root *os.Root, name string, data []byte) error {
	tmp := ".memoh.tmp." + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func syncDir(root *os.Root) {
	if d, err := root.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func syncDirChecked(root *os.Root) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("store: open directory for sync: %w", err)
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil && !ignorableDirSyncError(syncErr) {
		return fmt.Errorf("store: sync directory: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("store: close directory after sync: %w", closeErr)
	}
	return nil
}

func ignorableDirSyncError(err error) bool {
	return errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.EROFS) ||
		errors.Is(err, syscall.EBADF)
}

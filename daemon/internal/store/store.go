// Package store keeps the daemon's minimal directory identity binding in an
// atomic private file and refuses legacy SQLite execution ledger directories
// without modifying or deleting existing data.
package store

import (
	"bytes"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
)

const (
	// IdentityFile names the private atomic binding file inside the state directory.
	IdentityFile = "identity.json"
	// LegacyDBFile names the retired SQLite execution ledger file.
	LegacyDBFile = "memohd.db"
	// LegacyOutputDir names the retired on-disk output directory.
	LegacyOutputDir = "output"

	identityVersion  = 1
	maxIdentityBytes = 4 << 10
)

var legacyLedgerFiles = [...]string{
	LegacyDBFile,
	LegacyDBFile + "-wal",
	LegacyDBFile + "-shm",
	LegacyDBFile + "-journal",
}

var (
	// ErrIdentityMismatch reports that the state directory is bound to another
	// server installation, tenant, or Workspace.
	ErrIdentityMismatch = errors.New("store: state directory belongs to another Workspace or server")
	// ErrLegacyState reports that a retired execution ledger or output
	// directory is present and must be backed up and moved aside manually.
	ErrLegacyState = errors.New("store: legacy execution ledger detected; back up and move the old state directory before starting")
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
	root *os.Root

	mu       sync.Mutex
	identity Identity
	bound    bool
}

// Open validates dir for legacy state and loads any existing identity binding.
// The caller must hold the state directory lock.
func Open(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("store: resolve state directory: %w", err)
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("store: open state directory: %w", err)
	}
	if checkErr := checkNoLegacyState(root); checkErr != nil {
		return nil, errors.Join(checkErr, root.Close())
	}
	id, bound, err := readIdentity(root, abs)
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return &Store{root: root, identity: id, bound: bound}, nil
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

func checkNoLegacyState(root *os.Root) error {
	for _, name := range legacyLedgerFiles {
		_, err := root.Lstat(name)
		if err == nil {
			return fmt.Errorf("%w: found %s", ErrLegacyState, name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: inspect %s: %w", name, err)
		}
	}
	info, err := root.Lstat(LegacyOutputDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: inspect %s: %w", LegacyOutputDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: found %s", ErrLegacyState, LegacyOutputDir)
	}
	dir, err := root.Open(LegacyOutputDir)
	if err != nil {
		return fmt.Errorf("store: open %s: %w", LegacyOutputDir, err)
	}
	entries, readErr := dir.ReadDir(1)
	closeErr := dir.Close()
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) && !errors.Is(readErr, io.EOF) {
		return errors.Join(fmt.Errorf("store: read %s: %w", LegacyOutputDir, readErr), closeErr)
	}
	if len(entries) > 0 {
		return errors.Join(fmt.Errorf("%w: found non-empty %s directory", ErrLegacyState, LegacyOutputDir), closeErr)
	}
	return closeErr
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
	syncDir(root)
	return nil
}

func syncDir(root *os.Root) {
	if d, err := root.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

package owneripc

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
)

const (
	// EndpointRecordSchema is the current JSON schema version for owner-endpoint.json.
	EndpointRecordSchema = 1
	// RuntimeDirName is the private runtime subdirectory under the daemon service directory.
	RuntimeDirName = ownercontract.RuntimeDirName
	// EndpointFileName is the non-secret discovery record filename inside RuntimeDirName.
	EndpointFileName = ownercontract.EndpointFileName

	// TransportUnix identifies a POSIX Unix domain socket endpoint.
	TransportUnix = "unix"
	// TransportNamedPipe identifies a Windows local named pipe endpoint.
	TransportNamedPipe = "named_pipe"

	// WindowsPipePrefix is the mandatory prefix for local owner IPC named pipes on Windows.
	WindowsPipePrefix = `\\.\pipe\memoh-owner-`

	maxEndpointRecordBytes = 8 << 10
	maxInstanceIDBytes     = 128
	maxAddressBytes        = 512
)

// EndpointRecord is the non-secret local discovery record written to
// <serviceDir>/runtime/owner-endpoint.json by the running daemon.
type EndpointRecord struct {
	Schema     int       `json:"schema"`
	Transport  string    `json:"transport"`
	Address    string    `json:"address"`
	PID        int       `json:"pid"`
	InstanceID string    `json:"instance_id"`
	StartedAt  time.Time `json:"started_at"`
}

// Validate checks that r carries a well-formed, non-empty, local endpoint description.
func (r EndpointRecord) Validate() error {
	if r.Schema != EndpointRecordSchema || r.PID <= 0 || r.StartedAt.IsZero() {
		return ErrPeerRejected
	}
	if !validInstanceID(r.InstanceID) || !validAddress(r.Transport, r.Address) {
		return ErrPeerRejected
	}
	return nil
}

// EndpointRecordPath returns the expected path to owner-endpoint.json under serviceDir.
func EndpointRecordPath(serviceDir string) string {
	return ownercontract.EndpointRecordPath(serviceDir)
}

// DefaultWindowsPipeName builds the canonical per-user Windows named pipe path for sid.
func DefaultWindowsPipeName(sid string) string {
	return WindowsPipePrefix + sid + "-v1"
}

// WriteEndpointRecord atomically publishes rec to <serviceDir>/runtime/owner-endpoint.json
// with user-private permissions and directory durability.
func WriteEndpointRecord(serviceDir string, rec EndpointRecord) error {
	if err := rec.Validate(); err != nil {
		return fmt.Errorf("invalid endpoint record: %w", err)
	}
	runtimeDir, err := ensureRuntimeDir(serviceDir)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal endpoint record: %w", err)
	}
	root, err := os.OpenRoot(runtimeDir)
	if err != nil {
		return fmt.Errorf("open runtime directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if writeErr := store.WriteAtomicPrivateDurable(root, EndpointFileName, raw); writeErr != nil {
		return fmt.Errorf("write endpoint record: %w", writeErr)
	}
	return nil
}

// ReadEndpointRecord verifies private directory and file permissions without following
// symlinks and decodes <serviceDir>/runtime/owner-endpoint.json.
func ReadEndpointRecord(serviceDir string) (EndpointRecord, error) {
	if serviceDir == "" {
		return EndpointRecord{}, ErrDaemonUnavailable
	}
	runtimeDir := filepath.Join(serviceDir, RuntimeDirName)
	if err := verifyPrivateDir(serviceDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return EndpointRecord{}, ErrDaemonUnavailable
		}
		return EndpointRecord{}, err
	}
	if err := verifyPrivateDir(runtimeDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return EndpointRecord{}, ErrDaemonUnavailable
		}
		return EndpointRecord{}, err
	}
	return readEndpointRecordInDir(runtimeDir)
}

// RemoveEndpointRecordIfMatch deletes owner-endpoint.json only when its instance_id
// and pid still match the caller, preventing a shutting-down daemon from clobbering
// a newer instance.
func RemoveEndpointRecordIfMatch(serviceDir, instanceID string, pid int) error {
	if serviceDir == "" || !validInstanceID(instanceID) || pid <= 0 {
		return nil
	}
	runtimeDir := filepath.Join(serviceDir, RuntimeDirName)
	if err := verifyPrivateDir(runtimeDir); err != nil {
		return nil
	}
	rec, err := readEndpointRecordInDir(runtimeDir)
	if err != nil || rec.InstanceID != instanceID || rec.PID != pid {
		return nil
	}
	root, err := os.OpenRoot(runtimeDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if rmErr := root.Remove(EndpointFileName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return rmErr
	}
	return nil
}

func readEndpointRecordInDir(runtimeDir string) (EndpointRecord, error) {
	root, err := os.OpenRoot(runtimeDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return EndpointRecord{}, ErrDaemonUnavailable
		}
		return EndpointRecord{}, ErrPeerRejected
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(EndpointFileName)
	if errors.Is(err, os.ErrNotExist) {
		return EndpointRecord{}, ErrDaemonUnavailable
	}
	if err != nil {
		return EndpointRecord{}, ErrPeerRejected
	}
	fullPath := filepath.Join(runtimeDir, EndpointFileName)
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxEndpointRecordBytes || !statelock.PrivateToUser(fullPath, info) {
		return EndpointRecord{}, ErrPeerRejected
	}
	raw, err := root.ReadFile(EndpointFileName)
	if err != nil {
		return EndpointRecord{}, ErrPeerRejected
	}
	var rec EndpointRecord
	if unmarshalErr := json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return EndpointRecord{}, ErrPeerRejected
	}
	if validateErr := rec.Validate(); validateErr != nil {
		return EndpointRecord{}, validateErr
	}
	return rec, nil
}

func ensureRuntimeDir(serviceDir string) (string, error) {
	if err := ensurePrivateDir(serviceDir); err != nil {
		return "", err
	}
	runtimeDir := filepath.Join(serviceDir, RuntimeDirName)
	if err := ensurePrivateDir(runtimeDir); err != nil {
		return "", err
	}
	return runtimeDir, nil
}

func validInstanceID(id string) bool {
	if id == "" || len(id) > maxInstanceIDBytes {
		return false
	}
	for i := range len(id) {
		b := id[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}

func validAddress(transport, address string) bool {
	if address == "" || len(address) > maxAddressBytes || !validOptionalString(address) {
		return false
	}
	switch transport {
	case TransportUnix:
		return strings.HasPrefix(address, "/") && !strings.Contains(address, "..")
	case TransportNamedPipe:
		return strings.HasPrefix(address, WindowsPipePrefix) && !strings.Contains(address, "..")
	default:
		return false
	}
}

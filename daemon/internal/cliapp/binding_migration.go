package cliapp

import (
	json "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	pendingBindingMigrationFile     = "pending_binding_migration.json"
	pendingBindingMigrationSchema   = 1
	maxPendingBindingMigrationBytes = 8 << 10
)

// pendingBindingMigrationRecord stores non-secret CAS identifiers from a prior
// native workspace link binding cleared during setup replacement so later
// bind-session or config login --bind-workspace can confirm and migrate the
// same native session without losing the replace_session_* CAS tuple.
type pendingBindingMigrationRecord struct {
	Schema                  int    `json:"schema"`
	TargetWorkspaceID       string `json:"target_workspace_id"`
	TargetServerOrigin      string `json:"target_server_origin"`
	TargetConnectorOrigin   string `json:"target_connector_origin"`
	PreviousWorkspaceID     string `json:"previous_workspace_id"`
	PreviousCredentialID    string `json:"previous_credential_id"`
	PreviousLinkTenantID    string `json:"previous_link_tenant_id,omitempty"`
	PreviousSessionID       string `json:"previous_session_id,omitempty"`
	PreviousServerOrigin    string `json:"previous_server_origin"`
	PreviousConnectorOrigin string `json:"previous_connector_origin"`
}

func (r pendingBindingMigrationRecord) valid() bool {
	if r.Schema != pendingBindingMigrationSchema {
		return false
	}
	if !validReplacementOrigins(r.TargetServerOrigin, r.TargetConnectorOrigin) ||
		!validReplacementOrigins(r.PreviousServerOrigin, r.PreviousConnectorOrigin) ||
		!sameNormalizedOrigin(r.TargetServerOrigin, r.PreviousServerOrigin) {
		return false
	}
	if !validDistinctWorkspacePair(r.TargetWorkspaceID, r.PreviousWorkspaceID) {
		return false
	}
	return validMigrationIdentifier(r.PreviousCredentialID, true) &&
		validMigrationIdentifier(r.PreviousLinkTenantID, false) &&
		validMigrationIdentifier(r.PreviousSessionID, false)
}

func validDistinctWorkspacePair(targetID, prevID string) bool {
	targetWS, err := wspub.ParseWorkspaceID(targetID)
	if err != nil || targetWS.String() != targetID {
		return false
	}
	prevWS, err := wspub.ParseWorkspaceID(prevID)
	return err == nil && prevWS.String() == prevID && prevWS != targetWS
}

func validMigrationIdentifier(raw string, required bool) bool {
	if raw == "" {
		return !required
	}
	if strings.TrimSpace(raw) == "" {
		return false
	}
	return displayValue(raw) == raw && !containsConfirmationSecret(raw)
}

func writePendingBindingMigration(root *os.Root, rec pendingBindingMigrationRecord) error {
	if root == nil || !rec.valid() {
		return errors.New("invalid pending binding migration record")
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if len(raw) > maxPendingBindingMigrationBytes || containsConfirmationSecret(string(raw)) {
		return errors.New("unsafe pending binding migration record")
	}
	return store.WriteAtomicPrivateDurable(root, pendingBindingMigrationFile, raw)
}

func removePendingBindingMigrationInRoot(root *os.Root) {
	if root == nil {
		return
	}
	_ = root.Remove(pendingBindingMigrationFile)
}

func removePendingBindingMigration(serviceDir string) {
	if strings.TrimSpace(serviceDir) == "" {
		return
	}
	root, err := openVerifiedPrivateServiceRoot(serviceDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = root.Remove(pendingBindingMigrationFile)
}

func readPendingBindingMigration(serviceDir string) (pendingBindingMigrationRecord, bool, error) {
	if strings.TrimSpace(serviceDir) == "" {
		return pendingBindingMigrationRecord{}, false, nil
	}
	root, err := openVerifiedPrivateServiceRoot(serviceDir)
	if err != nil {
		return pendingBindingMigrationRecord{}, false, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(pendingBindingMigrationFile)
	if errors.Is(err, os.ErrNotExist) {
		return pendingBindingMigrationRecord{}, false, nil
	}
	if err != nil {
		return pendingBindingMigrationRecord{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxPendingBindingMigrationBytes {
		return pendingBindingMigrationRecord{}, false, errors.New("invalid pending binding migration file")
	}
	if !statelock.PrivateToUser(filepath.Join(serviceDir, pendingBindingMigrationFile), info) {
		return pendingBindingMigrationRecord{}, false, errors.New("unsafe pending binding migration permissions")
	}
	raw, err := root.ReadFile(pendingBindingMigrationFile)
	if err != nil {
		return pendingBindingMigrationRecord{}, false, err
	}
	var rec pendingBindingMigrationRecord
	if err := json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); err != nil {
		return pendingBindingMigrationRecord{}, false, err
	}
	if !rec.valid() {
		return pendingBindingMigrationRecord{}, false, errors.New("invalid pending binding migration record")
	}
	return rec, true, nil
}

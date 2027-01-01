package ownerauth

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	// StateSchema is the current JSON schema version for <serviceDir>/owner/state.json.
	StateSchema = 1

	maxStateFileBytes = 64 << 10
)

// LinkBinding records the explicit target binding between this daemon's owner
// session and a paired workspace link credential.
type LinkBinding struct {
	WorkspaceID    string `json:"workspace_id"`
	CredentialID   string `json:"credential_id"`
	APIBase        string `json:"api_base"`
	ConnectorBase  string `json:"connector_base"`
	LinkTenantID   string `json:"link_tenant_id,omitempty"`
	BindingVersion uint64 `json:"binding_version"`
}

// PersistedState is the single durable auth record and logout tombstone stored
// at <serviceDir>/owner/state.json.
type PersistedState struct {
	Schema            int           `json:"schema"`
	Mode              owneripc.Mode `json:"mode"`
	Revision          uint64        `json:"revision"`
	Server            string        `json:"server,omitzero"`
	Connector         string        `json:"connector,omitzero"`
	SessionID         string        `json:"session_id,omitzero"`
	UserID            string        `json:"user_id,omitzero"`
	TeamID            string        `json:"team_id,omitzero"`
	ContextGeneration uint64        `json:"context_generation,omitzero"`
	Grant             string        `json:"grant,omitzero"`
	ExpiresAt         *time.Time    `json:"expires_at,omitzero"`
	LinkBinding       *LinkBinding  `json:"link_binding,omitzero"`
	LinkMigrated      bool          `json:"link_migrated,omitzero"`
}

// PersistedStateSummary holds non-secret metadata loaded read-only from
// <serviceDir>/owner/state.json. It never contains the root grant token.
type PersistedStateSummary struct {
	Mode              owneripc.Mode
	LinkMigrated      bool
	LinkBinding       *LinkBinding
	Server            string
	Connector         string
	UserID            string
	SessionID         string
	TeamID            string
	ContextGeneration uint64
}

// Validate checks that all LinkBinding fields are well-formed and non-empty.
func (b LinkBinding) Validate() error {
	_, err := b.normalized()
	return err
}

func (b LinkBinding) normalized() (LinkBinding, error) {
	wsID := strings.TrimSpace(b.WorkspaceID)
	credID := strings.TrimSpace(b.CredentialID)
	if wsID == "" || credID == "" || hasControlChars(wsID) || hasControlChars(credID) {
		return LinkBinding{}, fmt.Errorf("%w: incomplete link binding identifiers", ErrInvalidState)
	}
	apiBase, err := normalizeBaseURL(b.APIBase)
	if err != nil {
		return LinkBinding{}, fmt.Errorf("%w: invalid link binding api_base", ErrInvalidState)
	}
	connBase, err := normalizeBaseURL(b.ConnectorBase)
	if err != nil {
		return LinkBinding{}, fmt.Errorf("%w: invalid link binding connector_base", ErrInvalidState)
	}
	linkTenantID := strings.TrimSpace(b.LinkTenantID)
	if hasControlChars(linkTenantID) {
		return LinkBinding{}, fmt.Errorf("%w: invalid link binding tenant_id", ErrInvalidState)
	}
	ver := b.BindingVersion
	if ver == 0 {
		ver = 1
	}
	return LinkBinding{
		WorkspaceID:    wsID,
		CredentialID:   credID,
		APIBase:        apiBase,
		ConnectorBase:  connBase,
		LinkTenantID:   linkTenantID,
		BindingVersion: ver,
	}, nil
}

// Validate enforces schema version, steady-state mode restrictions, grant
// presence invariants, and optional link binding validity.
func (st PersistedState) Validate() error {
	if st.Schema != StateSchema {
		return fmt.Errorf("%w: unsupported schema %d", ErrInvalidState, st.Schema)
	}
	switch st.Mode {
	case owneripc.ModeActive:
		if err := st.validateActiveFields(); err != nil {
			return err
		}
	case owneripc.ModeSignedOut, owneripc.ModeExpired, owneripc.ModeRevoked:
		if st.Grant != "" {
			return fmt.Errorf("%w: non-active state must not store a grant", ErrInvalidState)
		}
	default:
		return fmt.Errorf("%w: unsupported persisted mode %q", ErrInvalidState, st.Mode)
	}
	if st.LinkBinding != nil {
		if err := st.LinkBinding.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// String returns a redacted summary that never includes the root grant.
func (st PersistedState) String() string {
	return fmt.Sprintf("PersistedState{schema=%d mode=%s revision=%d session_id=%q user_id=%q team_id=%q link_bound=%t link_migrated=%t}",
		st.Schema, st.Mode, st.Revision, st.SessionID, st.UserID, st.TeamID, st.LinkBinding != nil, st.LinkMigrated)
}

// ReadStateSummary reads non-secret metadata from <serviceDir>/owner/state.json
// without creating directories or modifying files. It never returns the root grant.
func ReadStateSummary(serviceDir string) (PersistedStateSummary, bool, error) {
	if strings.TrimSpace(serviceDir) == "" {
		return PersistedStateSummary{}, false, fmt.Errorf("%w: empty service directory", ErrPrivatePath)
	}
	absServiceDir, err := filepath.Abs(serviceDir)
	if err != nil {
		return PersistedStateSummary{}, false, fmt.Errorf("ownerauth: resolve service directory: %w", err)
	}
	ownerDir := filepath.Join(absServiceDir, OwnerDirName)
	if _, statErr := os.Lstat(ownerDir); errors.Is(statErr, os.ErrNotExist) {
		return PersistedStateSummary{}, false, nil
	} else if statErr != nil {
		return PersistedStateSummary{}, false, fmt.Errorf("ownerauth: inspect owner directory: %w", statErr)
	}
	if privErr := verifyPrivateDir(ownerDir); privErr != nil {
		return PersistedStateSummary{}, false, privErr
	}
	root, err := os.OpenRoot(ownerDir)
	if err != nil {
		return PersistedStateSummary{}, false, fmt.Errorf("ownerauth: open owner directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	st, found, err := readPersistedState(root, ownerDir)
	if err != nil || !found {
		return PersistedStateSummary{}, false, err
	}
	st.Mode = st.effectiveMode()
	var bindingCopy *LinkBinding
	if st.LinkBinding != nil {
		cp := *st.LinkBinding
		bindingCopy = &cp
	}
	return PersistedStateSummary{
		Mode:              st.Mode,
		LinkMigrated:      st.LinkMigrated,
		LinkBinding:       bindingCopy,
		Server:            st.Server,
		Connector:         st.Connector,
		UserID:            st.UserID,
		SessionID:         st.SessionID,
		TeamID:            st.TeamID,
		ContextGeneration: st.ContextGeneration,
	}, true, nil
}

func (st PersistedState) effectiveMode() owneripc.Mode {
	if st.Mode == owneripc.ModeActive && st.ExpiresAt != nil && !time.Now().Before(*st.ExpiresAt) {
		return owneripc.ModeExpired
	}
	return st.Mode
}

func (st PersistedState) validateActiveFields() error {
	if st.Grant == "" || st.Server == "" || st.SessionID == "" || st.UserID == "" || st.TeamID == "" {
		return fmt.Errorf("%w: active state missing required fields", ErrInvalidState)
	}
	if _, err := normalizeBaseURL(st.Server); err != nil {
		return fmt.Errorf("%w: invalid server URL", ErrInvalidState)
	}
	if st.Connector != "" {
		if _, err := normalizeBaseURL(st.Connector); err != nil {
			return fmt.Errorf("%w: invalid connector URL", ErrInvalidState)
		}
	}
	return nil
}

func readPersistedState(root *os.Root, ownerDir string) (PersistedState, bool, error) {
	info, err := root.Lstat(StateFileName)
	if errors.Is(err, os.ErrNotExist) {
		return PersistedState{
			Schema: StateSchema,
			Mode:   owneripc.ModeSignedOut,
		}, false, nil
	}
	if err != nil {
		return PersistedState{}, false, fmt.Errorf("ownerauth: inspect state file: %w", err)
	}
	if info.Size() == 0 || info.Size() > maxStateFileBytes {
		return PersistedState{}, false, fmt.Errorf("%w: unexpected state file size", ErrInvalidState)
	}
	if privErr := verifyPrivateFile(filepath.Join(ownerDir, StateFileName), info); privErr != nil {
		return PersistedState{}, false, privErr
	}
	raw, err := root.ReadFile(StateFileName)
	if err != nil {
		return PersistedState{}, false, fmt.Errorf("ownerauth: read state file: %w", err)
	}
	var st PersistedState
	if unmarshalErr := json.Unmarshal(raw, &st, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return PersistedState{}, false, fmt.Errorf("%w: decode state file: %w", ErrInvalidState, unmarshalErr)
	}
	if validateErr := st.Validate(); validateErr != nil {
		return PersistedState{}, false, validateErr
	}
	return st, true, nil
}

func writePersistedState(root *os.Root, st PersistedState) error {
	if err := st.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("ownerauth: encode state file: %w", err)
	}
	if len(raw) > maxStateFileBytes {
		return ErrInvalidState
	}
	if writeErr := store.WriteAtomicPrivateDurable(root, StateFileName, raw); writeErr != nil {
		return fmt.Errorf("ownerauth: persist state file: %w", writeErr)
	}
	return nil
}

func normalizeBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasControlChars(trimmed) {
		return "", owneripc.ErrInvalidRequest
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", owneripc.ErrInvalidRequest
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", owneripc.ErrInvalidRequest
	}
	parsed.Scheme = scheme
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed.String(), nil
}

func hasControlChars(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	cp := t.UTC()
	return &cp
}

func timePtrIfNonZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	cp := t.UTC()
	return &cp
}

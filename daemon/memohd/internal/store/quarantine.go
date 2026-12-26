package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

var (
	// ErrIdentityMismatch reports that the state directory belongs to
	// another server installation, tenant, or Workspace.
	ErrIdentityMismatch = errors.New("store: the state directory belongs to another server installation, tenant, or Workspace; use the matching configuration or another state directory")
	// ErrUnboundHistory reports records of an unknown owner.
	ErrUnboundHistory = errors.New("store: the state directory has records but does not say which Workspace they belong to; use an empty state directory")
)

// QuarantinedEvent is a final event that is kept but not sent.
type QuarantinedEvent struct {
	Event
	// Reason says why the event is not sent.
	Reason string
}

// CredentialFingerprint identifies a credential and the server that verified it.
// A zero value means that no verification is available.
type CredentialFingerprint [sha256.Size]byte

// Identity returns what the state directory is bound to, and false if it is
// not bound yet.
func (s *Store) Identity(ctx context.Context) (upstream.Identity, bool, error) {
	id, bound, err := readIdentity(ctx, s.db)
	if err != nil {
		return upstream.Identity{}, false, fmt.Errorf("store: read identity: %w", err)
	}
	return id, bound, nil
}

// VerifiedCredential reports whether the most recently verified credential
// matches fp. Older stores have only the directory identity.
func (s *Store) VerifiedCredential(ctx context.Context, fp CredentialFingerprint) (bool, error) {
	if fp == (CredentialFingerprint{}) {
		return false, nil
	}
	var matched bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM verified_credential WHERE fingerprint = ?)`, fp[:]).Scan(&matched)
	if err != nil {
		return false, fmt.Errorf("store: check verified credential: %w", err)
	}
	return matched, nil
}

// Bind records the credential only after checking the directory identity.
// A rotation may change the credential but never the directory owner.
func (s *Store) Bind(ctx context.Context, id upstream.Identity, fp CredentialFingerprint) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		current, bound, err := readIdentity(ctx, tx)
		if err != nil {
			return err
		}
		if bound && current != id {
			return ErrIdentityMismatch
		}
		if !bound {
			var history bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM verified_credential) OR EXISTS (SELECT 1 FROM terminals)
				OR EXISTS (SELECT 1 FROM tombstones) OR EXISTS (SELECT 1 FROM events) OR EXISTS (SELECT 1 FROM output_receipts)`).Scan(&history); err != nil {
				return err
			}
			if history {
				return ErrUnboundHistory
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO directory_identity (id, installation_id, tenant_id, workspace_id) VALUES (1, ?, ?, ?)`,
				id.InstallationID, id.TenantID, id.WorkspaceID); err != nil {
				return err
			}
		}
		if fp == (CredentialFingerprint{}) {
			_, err = tx.ExecContext(ctx, `DELETE FROM verified_credential WHERE id = 1`)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO verified_credential (id, fingerprint) VALUES (1, ?)
				ON CONFLICT (id) DO UPDATE SET fingerprint = excluded.fingerprint`, fp[:])
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("store: bind state directory: %w", err)
	}
	return nil
}

// Quarantine keeps an event from being sent again. The event stays as it is.
func (s *Store) Quarantine(ctx context.Context, eventID, reason string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO quarantined_events (event_id, reason) VALUES (?, ?) ON CONFLICT DO NOTHING`, eventID, reason)
	if err != nil {
		return fmt.Errorf("store: quarantine event %s: %w", eventID, err)
	}
	return nil
}

// QuarantinedEvents returns the quarantined events in the order they were
// queued.
func (s *Store) QuarantinedEvents(ctx context.Context) ([]QuarantinedEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.event_id, e.terminal_id, e.payload, q.reason
		FROM events e JOIN quarantined_events q USING (event_id) ORDER BY e.seq`)
	if err != nil {
		return nil, fmt.Errorf("store: list quarantined events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []QuarantinedEvent
	for rows.Next() {
		var ev QuarantinedEvent
		if err := rows.Scan(&ev.EventID, &ev.TerminalID, &ev.Payload, &ev.Reason); err != nil {
			return nil, fmt.Errorf("store: list quarantined events: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list quarantined events: %w", err)
	}
	return out, nil
}

func readIdentity(ctx context.Context, q queryRower) (upstream.Identity, bool, error) {
	var id upstream.Identity
	err := q.QueryRowContext(ctx, `SELECT installation_id, tenant_id, workspace_id FROM directory_identity`).
		Scan(&id.InstallationID, &id.TenantID, &id.WorkspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return upstream.Identity{}, false, nil
	}
	return id, err == nil, err
}

// OpenExisting opens a bound state file without creating a database, upgrading
// the schema, changing its permissions or replacing the verified credential.
// The caller holds the state directory lock until Close returns.
func OpenExisting(ctx context.Context, path string, readOnly bool) (*Store, error) {
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	// A drive letter belongs in the URI path, not the host.
	if filepath.VolumeName(path) != "" {
		path = "/" + path
	}
	file := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=" + mode + "&_pragma=busy_timeout(5000)&_pragma=trusted_schema(OFF)"}
	db, err := sql.Open("sqlite", file.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	st := &Store{db: db}
	id, bound, err := st.Identity(ctx)
	if err != nil || !bound || id.InstallationID == "" || id.TenantID == "" || id.WorkspaceID == "" {
		return nil, errors.Join(ErrUnboundHistory, err, st.Close())
	}
	return st, nil
}

// Requeue validates the original bytes under the same transaction that
// removes the quarantine marker. Only the normal sender may delete an event.
func (s *Store) Requeue(ctx context.Context, eventID string, check func(Event) error) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var ev Event
		err := tx.QueryRowContext(ctx, `SELECT e.event_id, e.terminal_id, e.payload FROM events e
			JOIN quarantined_events q USING (event_id) WHERE e.event_id = ?`, eventID).Scan(&ev.EventID, &ev.TerminalID, &ev.Payload)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err = check(ev); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM quarantined_events WHERE event_id = ?`, eventID)
		if err != nil {
			return err
		}
		return requireOneRow(res)
	})
}

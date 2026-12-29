package store

import (
	"bytes"
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	// PairingStatusPending indicates an active pairing awaiting completion or expiry.
	PairingStatusPending = "pending"
	// PairingStatusApproved indicates a pairing consumed to register a workspace.
	PairingStatusApproved = "approved"
	// PairingStatusDenied indicates a pairing rejected by a tenant member.
	PairingStatusDenied = "denied"
	// PairingStatusCancelled indicates a pairing cancelled by the requesting device.
	PairingStatusCancelled = "cancelled"
	// PairingStatusExpired is computed on read from the database clock without updating the row.
	PairingStatusExpired = "expired"

	pairingTTL             = 10 * time.Minute
	pairingReceiptWindow   = 24 * time.Hour
	maxActivePairings      = 100
	pairingPruneBatchLimit = 50
)

// Pairing represents a single device-pairing record and its derived status.
type Pairing struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	WorkspaceID uuid.UUID
	ProofSHA256 []byte
	CodeSHA256  []byte
	TokenSHA256 []byte
	TokenPrefix string
	Environment string
	Status      string
	OwnerScope  domain.OwnerScope
	ExpiresAt   time.Time
}

// CreatePairing serializes creation per tenant, prunes a bounded batch of
// expired receipts, enforces the in-flight cap, and inserts a pending pairing
// whose expiration is derived from the database clock after acquiring the lock.
func (s *Store) CreatePairing(ctx context.Context, tx db.Tx, p Pairing) (Pairing, error) {
	conn := raw.UnwrapTx(tx)
	if err := s.q.LockPairingTenant(ctx, conn, p.TenantID.String()); err != nil {
		return Pairing{}, translatePairingError(err)
	}
	dbNow, err := s.q.GetPairingDBClock(ctx, conn)
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	if _, err = s.q.PruneExpiredPairings(ctx, conn, sqlcgen.PruneExpiredPairingsParams{
		TenantID:   p.TenantID,
		Before:     dbNow.Add(-pairingReceiptWindow),
		BatchLimit: pairingPruneBatchLimit,
	}); err != nil {
		return Pairing{}, translatePairingError(err)
	}
	active, err := s.q.CountActivePairings(ctx, conn, sqlcgen.CountActivePairingsParams{
		TenantID: p.TenantID,
		DbNow:    dbNow,
	})
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	if active >= maxActivePairings {
		return Pairing{}, apperr.New(apperr.KindResourceExhausted, "", "too many pending workspace pairings")
	}
	if p.OwnerScope == "" {
		p.OwnerScope = domain.OwnerScopeUser
	}
	row, err := s.q.InsertPairing(ctx, conn, sqlcgen.InsertPairingParams{
		ID:          p.ID,
		TenantID:    p.TenantID,
		ProofSha256: bytes.Clone(p.ProofSHA256),
		CodeSha256:  bytes.Clone(p.CodeSHA256),
		Environment: p.Environment,
		ExpiresAt:   dbNow.Add(pairingTTL), OwnerScope: string(p.OwnerScope),
	})
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	return toPairing(row), nil
}

// LockPairing locks the pairing row by tenant and ID, then reads the database
// clock in a new statement to compute expiration without writing to storage.
// Rows past the 24-hour receipt window are returned as not found.
func (s *Store) LockPairing(ctx context.Context, tx db.Tx, tenant, id uuid.UUID) (Pairing, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.LockPairing(ctx, conn, sqlcgen.LockPairingParams{
		TenantID: tenant,
		ID:       id,
	})
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	dbNow, err := s.q.GetPairingDBClock(ctx, conn)
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	return materializeLockedPairing(row, dbNow)
}

// LockPairingByCode locks the pairing row by tenant and normalized code digest,
// then reads the database clock in a new statement to compute expiration
// without writing to storage. Rows past the 24-hour receipt window are returned
// as not found.
func (s *Store) LockPairingByCode(ctx context.Context, tx db.Tx, tenant uuid.UUID, code []byte) (Pairing, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.LockPairingByCode(ctx, conn, sqlcgen.LockPairingByCodeParams{
		TenantID:   tenant,
		CodeSha256: code,
	})
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	dbNow, err := s.q.GetPairingDBClock(ctx, conn)
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	return materializeLockedPairing(row, dbNow)
}

// BindPairing atomically sets token_sha256 and token_prefix once on a valid,
// unexpired, unbound pending pairing. It fails so the caller rolls back if the
// row is no longer eligible.
func (s *Store) BindPairing(ctx context.Context, tx db.Tx, p Pairing) (Pairing, error) {
	row, err := s.q.BindPairing(ctx, raw.UnwrapTx(tx), sqlcgen.BindPairingParams{
		TenantID:    p.TenantID,
		ID:          p.ID,
		TokenSha256: bytes.Clone(p.TokenSHA256),
		TokenPrefix: &p.TokenPrefix,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Pairing{}, apperr.New(apperr.KindConflict, public.CodeConflict, "workspace pairing is no longer eligible to bind")
	}
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	return toPairing(row), nil
}

// ResolvePairing atomically transitions a valid, unexpired pending pairing to
// approved (requiring workspace_id and a bound token), denied, or cancelled.
// It fails so the caller rolls back if the row is no longer eligible.
func (s *Store) ResolvePairing(ctx context.Context, tx db.Tx, p Pairing) (Pairing, error) {
	conn := raw.UnwrapTx(tx)
	var row sqlcgen.WsWorkspacePairing
	var err error
	switch p.Status {
	case PairingStatusApproved:
		workspaceID := p.WorkspaceID
		row, err = s.q.ApprovePairing(ctx, conn, sqlcgen.ApprovePairingParams{
			TenantID:    p.TenantID,
			ID:          p.ID,
			WorkspaceID: &workspaceID,
		})
	case PairingStatusDenied, PairingStatusCancelled:
		row, err = s.q.FinishPairing(ctx, conn, sqlcgen.FinishPairingParams{
			TenantID: p.TenantID,
			ID:       p.ID,
			Status:   p.Status,
		})
	default:
		return Pairing{}, apperr.FieldError(public.CodeInvalidInput, "invalid pairing status", "status", apperr.ViolationInvalidEnum, "status must be approved, denied, or cancelled")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Pairing{}, apperr.New(apperr.KindConflict, public.CodeConflict, "workspace pairing is no longer eligible to resolve")
	}
	if err != nil {
		return Pairing{}, translatePairingError(err)
	}
	return toPairing(row), nil
}

func materializeLockedPairing(row sqlcgen.WsWorkspacePairing, dbNow time.Time) (Pairing, error) {
	if row.Status == PairingStatusPending {
		if !dbNow.Before(row.ExpiresAt.Add(pairingReceiptWindow)) {
			return Pairing{}, public.ErrNotFound()
		}
		p := toPairing(row)
		if !dbNow.Before(row.ExpiresAt) {
			p.Status = PairingStatusExpired
		}
		return p, nil
	}
	if row.ResolvedAt == nil {
		return Pairing{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "resolved workspace pairing is missing resolution timestamp")
	}
	if !dbNow.Before(row.ResolvedAt.Add(pairingReceiptWindow)) {
		return Pairing{}, public.ErrNotFound()
	}
	return toPairing(row), nil
}

func toPairing(row sqlcgen.WsWorkspacePairing) Pairing {
	p := Pairing{
		ID:          row.ID,
		TenantID:    row.TenantID,
		ProofSHA256: bytes.Clone(row.ProofSha256),
		CodeSHA256:  bytes.Clone(row.CodeSha256),
		TokenSHA256: bytes.Clone(row.TokenSha256),
		Environment: row.Environment,
		Status:      row.Status,
		OwnerScope:  domain.OwnerScope(row.OwnerScope),
		ExpiresAt:   row.ExpiresAt,
	}
	if row.WorkspaceID != nil {
		p.WorkspaceID = *row.WorkspaceID
	}
	if row.TokenPrefix != nil {
		p.TokenPrefix = *row.TokenPrefix
	}
	return p
}

func translatePairingError(err error) error {
	if err == nil {
		return nil
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case pgerrcode.CheckViolation:
			if field, code, desc, matched := pairingCheckViolation(pgErr.ConstraintName); matched {
				return apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid workspace pairing fields", field, code, desc)
			}
		case pgerrcode.ForeignKeyViolation:
			return apperr.Wrap(err, apperr.KindNotFound, public.CodeNotFound, "workspace not found for pairing")
		}
	}
	return translateError(err)
}

func pairingCheckViolation(constraint string) (string, string, string, bool) {
	switch constraint {
	case "chk_ws_workspace_pairings_id":
		return "pairing_id", apperr.ViolationInvalidFormat, "pairing ID must not be nil", true
	case "chk_ws_workspace_pairings_workspace_id":
		return "workspace_id", apperr.ViolationInvalidFormat, "workspace ID must not be nil", true
	case "ws_workspace_pairings_proof_sha256_check":
		return "proof_sha256", apperr.ViolationInvalidFormat, "proof digest must be 32 bytes", true
	case "ws_workspace_pairings_code_sha256_check":
		return "code_sha256", apperr.ViolationInvalidFormat, "pairing code digest must be 32 bytes", true
	case "ws_workspace_pairings_environment_check":
		return "environment", apperr.ViolationInvalidFormat, "environment format is invalid", true
	case "ws_workspace_pairings_token_sha256_check":
		return "token_sha256", apperr.ViolationInvalidFormat, "token digest must be 32 bytes", true
	case "chk_ws_workspace_pairings_token_pair":
		return "token_prefix", apperr.ViolationConflict, "token digest and prefix must be set together", true
	case "chk_ws_workspace_pairings_token_prefix":
		return "token_prefix", apperr.ViolationInvalidFormat, "token prefix format is invalid", true
	case "chk_ws_workspace_pairings_status":
		return "status", apperr.ViolationInvalidEnum, "pairing status is invalid", true
	case "chk_ws_workspace_pairings_owner_scope":
		return "owner_scope", apperr.ViolationInvalidEnum, "pairing owner scope is invalid", true
	case "chk_ws_workspace_pairings_resolution":
		return "status", apperr.ViolationConflict, "pairing resolution fields are inconsistent", true
	default:
		return "", "", "", false
	}
}

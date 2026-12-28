package process

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	// TerminalRegistered marks a fresh, unclaimed execution attempt.
	TerminalRegistered TerminalState = "registered"
	// TerminalDispatched marks an attempt whose single spawn claim was consumed.
	TerminalDispatched TerminalState = "dispatched"
	// TerminalRunning marks a dispatched attempt confirmed live by daemon renewal.
	TerminalRunning TerminalState = "running"
	// TerminalFinished marks a confirmed outcome (exit, kill, timeout, died, or start_failed).
	TerminalFinished TerminalState = "finished"
	// TerminalLost marks an attempt whose liveness deadline elapsed without confirmation.
	TerminalLost TerminalState = "lost"
	// TerminalCanceled marks an unclaimed attempt canceled by Stop before dispatch.
	TerminalCanceled TerminalState = "canceled"
)

const (
	// FinishRecorded wrote the first outcome and queued one stable notification.
	FinishRecorded TerminalFinishOutcome = iota + 1
	// FinishCorrectedLoss replaced a retained loss without re-notifying.
	FinishCorrectedLoss
	// FinishDuplicate matched an already stored final event.
	FinishDuplicate
	// FinishAlreadyFinished left an earlier confirmed outcome intact.
	FinishAlreadyFinished
)

const (
	// StopCanceled canceled an unclaimed attempt before dispatch.
	StopCanceled TerminalStopOutcome = iota + 1
	// StopDispatched consumed the stop ID for a live attempt and revoked tool access.
	StopDispatched
	// StopDuplicate skipped a previously consumed stop ID.
	StopDuplicate
	// StopAlreadyTerminal observed an attempt that already ended or turned lost.
	StopAlreadyTerminal
)

var (
	// ErrTerminalNotConfigured indicates Redis terminal storage is not enabled.
	ErrTerminalNotConfigured = errors.New("workspace: terminal store is not configured")
	// ErrTerminalNotFound indicates a missing or expired terminal record.
	ErrTerminalNotFound = errors.New("workspace: terminal record not found")
	// ErrTerminalCollision indicates an execution ID collision in Redis.
	ErrTerminalCollision = errors.New("workspace: execution id already registered")
	// ErrTerminalBindingMismatch indicates a mismatched credential, boot, epoch, or revision.
	ErrTerminalBindingMismatch = errors.New("workspace: terminal binding mismatch")
	// ErrTerminalAlreadyClaimed indicates the single spawn claim was already consumed.
	ErrTerminalAlreadyClaimed = errors.New("workspace: spawn already claimed")
	// ErrTerminalExpired indicates the claim window expired.
	ErrTerminalExpired = errors.New("workspace: terminal claim window expired")
	// ErrTerminalState reports that the execution already reached a terminal state.
	ErrTerminalState = errors.New("workspace: terminal already finished or lost")
	// ErrTerminalUnavailable reports a Redis failure; callers fail closed.
	ErrTerminalUnavailable = errors.New("workspace: terminal store unavailable")
)

// TerminalState mirrors the lifecycle state persisted in Redis.
type TerminalState string

// TerminalFinishOutcome classifies the effect of recording a terminal outcome.
type TerminalFinishOutcome uint8

// TerminalStopOutcome classifies the effect of consuming a stop request ID.
type TerminalStopOutcome uint8

// TerminalRecord pairs domain execution evidence with Redis-only lifecycle state.
type TerminalRecord struct {
	domain.Execution
	State           TerminalState
	ConnectionEpoch uint64
	LastEpoch       uint64
	AccessRevision  int64
	ClaimExpiresAt  time.Time
	StartConfirmed  bool
	StartedAt       time.Time
	DueAt           time.Time
	NotifyEventID   uuid.UUID
	NotifyAcked     bool
	RetainUntil     time.Time
}

// TerminalNotification identifies one unacknowledged result or loss event awaiting PG PublishTx.
type TerminalNotification struct {
	TenantID    uuid.UUID
	WorkspaceID public.WorkspaceID
	ExecutionID domain.ExecutionID
	EventID     uuid.UUID
	RecordedAt  time.Time
	Attempts    int64
}

// RenewedTool identifies an active, non-revoked renewed execution whose tool index entry
// should be refreshed or restored without issuing per-record reads.
type RenewedTool struct {
	ExecutionID domain.ExecutionID
	ProofHash   [sha256.Size]byte
}

type toolBatchRenewer interface {
	RenewWithTools(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, cred domain.CredentialID, boot, epoch uint64, liveIDs []domain.ExecutionID) (renewed, missed []domain.ExecutionID, tools []RenewedTool, err error)
}

// TerminalStore is the Redis-backed short-lived execution store used by the process service.
type TerminalStore interface {
	Enabled() bool
	Register(ctx context.Context, execution domain.Execution, connEpoch uint64, accessRev int64, expiresAt time.Time) (TerminalRecord, error)
	Claim(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, cred domain.CredentialID, boot, epoch uint64, accessRev int64) (TerminalRecord, error)
	Get(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (TerminalRecord, bool, error)
	Renew(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, cred domain.CredentialID, boot, epoch uint64, liveIDs []domain.ExecutionID) (renewed, missed []domain.ExecutionID, err error)
	Finish(ctx context.Context, in RecordExitInput, onlyUnclaimed bool) (TerminalRecord, TerminalFinishOutcome, *TerminalNotification, error)
	Stop(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, stopID string) (TerminalRecord, TerminalStopOutcome, bool, *TerminalNotification, error)
	Ack(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, eventID uuid.UUID) (bool, error)
}

// IsActive reports whether the execution is dispatched or running without a terminal outcome.
func (r TerminalRecord) IsActive() bool {
	return (r.State == TerminalDispatched || r.State == TerminalRunning) &&
		r.Result == nil && r.AccessRevokedAt == nil
}

// CanInput reports whether the given principal may send stdin to this terminal right now.
func (r TerminalRecord) CanInput(principal uuid.UUID, actorType string) bool {
	return r.IsActive() && principal != uuid.Nil() &&
		r.Initiator == principal && r.InitiatorType == actorType
}

// Evidence projects a Redis terminal record into domain execution evidence.
func (r TerminalRecord) Evidence() domain.ExecutionEvidence {
	e := r.Execution
	ev := domain.ExecutionEvidence{
		ID:             e.ID,
		WorkspaceID:    e.WorkspaceID,
		CreatedAt:      e.CreatedAt,
		DisplayName:    e.DisplayName,
		Initiator:      e.Initiator,
		InitiatorType:  e.InitiatorType,
		MayHaveSent:    e.SpawnMayHaveBeenSent,
		StartConfirmed: r.StartConfirmed,
		AccessRevoked:  e.AccessRevokedAt != nil,
	}
	if res := e.Result; res != nil {
		ev.Result = res.Result
		ev.ExitCode = res.ExitCode
		ev.Signal = res.Signal
		if !res.FinishedAt.IsZero() {
			finished := res.FinishedAt
			ev.FinishedAt = &finished
		}
		if !res.LostAt.IsZero() {
			lost := res.LostAt
			ev.LostAt = &lost
		}
	}
	return ev
}

// Summary projects a Redis terminal record into a public execution summary.
func (r TerminalRecord) Summary() domain.ExecutionSummary {
	return r.Evidence().Summary()
}

// PublishAndAck publishes notif via PG PublishTx using its stable EventID and
// acknowledges Redis only after the transaction commits.
func (s *Service) PublishAndAck(ctx context.Context, notif TerminalNotification) error {
	if s.terminals == nil || !s.terminals.Enabled() || s.events == nil || notif.EventID == uuid.Nil() {
		return nil
	}
	pubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := s.WriteTx(pubCtx, notif.TenantID, func(txCtx context.Context, tx db.Tx) error {
		return shared.PublishResultEvent(txCtx, tx, s.events, notif.EventID, notif.TenantID, notif.WorkspaceID, notif.ExecutionID, notif.RecordedAt)
	})
	if err != nil {
		s.Logger.WarnContext(pubCtx, "workspace_terminal_notification_publish_failed",
			slog.String("execution_id", notif.ExecutionID.String()), slog.Any("error", err))
		return err
	}
	if _, ackErr := s.terminals.Ack(pubCtx, notif.TenantID, notif.WorkspaceID, notif.ExecutionID, notif.EventID); ackErr != nil {
		s.Logger.WarnContext(pubCtx, "workspace_terminal_notification_ack_failed",
			slog.String("execution_id", notif.ExecutionID.String()), slog.Any("error", ackErr))
		return ackErr
	}
	return nil
}

func (s *Service) requireTerminals() error {
	if s.terminals == nil || !s.terminals.Enabled() {
		return public.ErrUnsupported
	}
	return nil
}

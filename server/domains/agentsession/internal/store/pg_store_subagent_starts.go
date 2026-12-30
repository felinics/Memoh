package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	// SubagentStartStatePending marks an obligation awaiting confirmed opening input on the child.
	SubagentStartStatePending SubagentStartState = "pending"
	// SubagentStartStateStarted marks an obligation whose opening input was committed on the child.
	SubagentStartStateStarted SubagentStartState = "started"
	// SubagentStartStateFailed marks an obligation terminated before starting due to cancellation or rejection.
	SubagentStartStateFailed SubagentStartState = "failed"
)

// SubagentStartState describes the durable lifecycle state of a child subagent opening obligation.
type SubagentStartState string

// SubagentStart is one durable row in public.agent_session_subagent_starts.
type SubagentStart struct {
	TenantID            uuid.UUID
	ParentSessionID     public.SessionID
	RequestID           uuid.UUID
	ChildSessionID      public.SessionID
	ChildConversationID uuid.UUID
	IntentDigest        []byte
	OpeningText         string
	State               SubagentStartState
	FailureCode         string
	CreatedAt           time.Time
	SettledAt           *time.Time
}

// CreateSubagentStartParams carries the idempotency identity and full opening task persisted
// atomically alongside a new child subagent session.
type CreateSubagentStartParams struct {
	RequestID    uuid.UUID
	IntentDigest []byte
	OpeningText  string
}

// LockSessionForSubagentSpawn locks parentSessionID FOR UPDATE and returns its post-lock state
// and owner without requiring turn clocks to remain static across concurrent turns.
func (s *Store) LockSessionForSubagentSpawn(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	parentSessionID public.SessionID,
) (LockedSession, error) {
	if err := validateTenantAndSession(tenantID, parentSessionID); err != nil {
		return LockedSession{}, err
	}
	return s.lockSessionForWrite(ctx, raw.UnwrapTx(tx), tenantID, parentSessionID)
}

// GetSubagentStartByRequest loads one tenant-scoped subagent start obligation by parent and request ID.
func (s *Store) GetSubagentStartByRequest(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	parentSessionID public.SessionID,
	requestID uuid.UUID,
) (SubagentStart, bool, error) {
	if err := validateTenantAndSession(tenantID, parentSessionID); err != nil {
		return SubagentStart{}, false, err
	}
	if requestID == uuid.Nil() {
		return SubagentStart{}, false, invalidField("message_id", apperr.ViolationRequired, "request_id must not be nil")
	}
	row, err := s.q.GetSubagentStartByRequest(ctx, raw.UnwrapReader(r), sqlcgen.GetSubagentStartByRequestParams{
		TenantID:        tenantID,
		ParentSessionID: parentSessionID.UUID(),
		RequestID:       requestID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SubagentStart{}, false, nil
	}
	if err != nil {
		return SubagentStart{}, false, wrapStoreErr(ctx, err, "failed to load subagent start obligation")
	}
	return subagentStartFromModel(row), true, nil
}

// GetSubagentStartByChild loads one tenant-scoped subagent start obligation by child session ID.
func (s *Store) GetSubagentStartByChild(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	childSessionID public.SessionID,
) (SubagentStart, bool, error) {
	if err := validateTenantAndSession(tenantID, childSessionID); err != nil {
		return SubagentStart{}, false, err
	}
	row, err := s.q.GetSubagentStartByChild(ctx, raw.UnwrapReader(r), sqlcgen.GetSubagentStartByChildParams{
		TenantID:       tenantID,
		ChildSessionID: childSessionID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SubagentStart{}, false, nil
	}
	if err != nil {
		return SubagentStart{}, false, wrapStoreErr(ctx, err, "failed to load subagent start obligation")
	}
	return subagentStartFromModel(row), true, nil
}

// GetSubagentStartByChildForUpdate loads and row-locks a child's start obligation for worker settlement.
// Callers must run under a role authorized for UPDATE on public.agent_session_subagent_starts.
func (s *Store) GetSubagentStartByChildForUpdate(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	childSessionID public.SessionID,
) (SubagentStart, bool, error) {
	if err := validateTenantAndSession(tenantID, childSessionID); err != nil {
		return SubagentStart{}, false, err
	}
	row, err := s.q.GetSubagentStartByChildForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetSubagentStartByChildForUpdateParams{
		TenantID:       tenantID,
		ChildSessionID: childSessionID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SubagentStart{}, false, nil
	}
	if err != nil {
		return SubagentStart{}, false, wrapStoreErr(ctx, err, "failed to lock subagent start obligation")
	}
	return subagentStartFromModel(row), true, nil
}

// SettleSubagentStartStartedLocked transitions a pending start obligation to started and clears
// opening_text inside the same transaction that commits the child's opening user message.
func (s *Store) SettleSubagentStartStartedLocked(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	childSessionID public.SessionID,
	requestID uuid.UUID,
	now time.Time,
) error {
	if err := validateTenantAndSession(tenantID, childSessionID); err != nil {
		return err
	}
	if requestID == uuid.Nil() {
		return invalidField("request_id", apperr.ViolationRequired, "request_id must not be nil")
	}
	rows, err := s.q.SettleSubagentStartStarted(ctx, raw.UnwrapTx(tx), sqlcgen.SettleSubagentStartStartedParams{
		SettledAt:      resolveTimestamp(now),
		TenantID:       tenantID,
		ChildSessionID: childSessionID.UUID(),
		RequestID:      requestID,
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to settle subagent start obligation")
	}
	if rows != 1 {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "subagent start obligation is no longer pending")
	}
	return nil
}

// SettleSubagentStartFailedLocked transitions a pending start obligation to failed with a stable
// error code and clears opening_text inside the locked worker transaction.
func (s *Store) SettleSubagentStartFailedLocked(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	childSessionID public.SessionID,
	failureCode string,
	now time.Time,
) error {
	if err := validateTenantAndSession(tenantID, childSessionID); err != nil {
		return err
	}
	code := strings.TrimSpace(failureCode)
	if code == "" || strings.ContainsRune(code, 0) {
		return invalidField("failure_code", apperr.ViolationRequired, "failure_code must be nonblank")
	}
	rows, err := s.q.SettleSubagentStartFailed(ctx, raw.UnwrapTx(tx), sqlcgen.SettleSubagentStartFailedParams{
		FailureCode:    code,
		SettledAt:      resolveTimestamp(now),
		TenantID:       tenantID,
		ChildSessionID: childSessionID.UUID(),
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to fail subagent start obligation")
	}
	if rows != 1 {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "subagent start obligation is no longer pending")
	}
	return nil
}

// HasPendingSubagentStart reports whether session is a child subagent whose opening start
// obligation is still pending confirmation.
func (s *Store) HasPendingSubagentStart(ctx context.Context, r db.Reader, session domain.Session) (bool, error) {
	if session.SessionType != domain.SessionTypeSubagent || session.ParentSessionID == nil || session.ParentSessionID.IsZero() {
		return false, nil
	}
	start, found, err := s.GetSubagentStartByChild(ctx, r, session.TenantID, session.ID)
	if err != nil {
		return false, err
	}
	return found && start.State == SubagentStartStatePending, nil
}

func (s *Store) ensureSubagentStartSettled(ctx context.Context, r db.Reader, session domain.Session, action string) error {
	pending, err := s.HasPendingSubagentStart(ctx, r, session)
	if err != nil {
		return err
	}
	if pending {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "cannot "+action+" a subagent before its opening task starts")
	}
	return nil
}

func validateCreateSubagentStartParams(params CreateSubagentStartParams) error {
	if params.RequestID == uuid.Nil() {
		return invalidField("message_id", apperr.ViolationRequired, "request_id must not be nil")
	}
	if len(params.IntentDigest) != sha256.Size {
		return invalidField("intent_digest", apperr.ViolationInvalidFormat, "intent_digest must be a 32-byte SHA-256 digest")
	}
	if strings.TrimSpace(params.OpeningText) == "" || !utf8.ValidString(params.OpeningText) || strings.ContainsRune(params.OpeningText, 0) {
		return invalidField("text", apperr.ViolationRequired, "opening_text must be nonblank valid UTF-8 without NUL")
	}
	return nil
}

func (s *Store) insertSubagentStartTx(
	ctx context.Context,
	tx db.Tx,
	params CreateSubagentSessionParams,
	start CreateSubagentStartParams,
	now time.Time,
) error {
	if err := validateCreateSubagentStartParams(start); err != nil {
		return err
	}
	digest := make([]byte, len(start.IntentDigest))
	copy(digest, start.IntentDigest)
	rows, err := s.q.InsertSubagentStart(ctx, raw.UnwrapTx(tx), sqlcgen.InsertSubagentStartParams{
		TenantID:            params.TenantID,
		ParentSessionID:     params.ParentSessionID.UUID(),
		RequestID:           start.RequestID,
		ChildSessionID:      params.ChildSessionID.UUID(),
		ChildConversationID: params.ChildConversation,
		IntentDigest:        digest,
		OpeningText:         start.OpeningText,
		Now:                 now,
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to insert subagent start obligation")
	}
	if rows != 1 {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "subagent start request already exists")
	}
	return nil
}

func subagentStartFromModel(row sqlcgen.AgentSessionSubagentStart) SubagentStart {
	var openingText, failureCode string
	if row.OpeningText != nil {
		openingText = *row.OpeningText
	}
	if row.FailureCode != nil {
		failureCode = *row.FailureCode
	}
	var settledAt *time.Time
	if row.SettledAt != nil {
		t := row.SettledAt.UTC()
		settledAt = &t
	}
	digest := make([]byte, len(row.IntentDigest))
	copy(digest, row.IntentDigest)
	return SubagentStart{
		TenantID:            row.TenantID,
		ParentSessionID:     public.SessionIDFromUUID(row.ParentSessionID),
		RequestID:           row.RequestID,
		ChildSessionID:      public.SessionIDFromUUID(row.ChildSessionID),
		ChildConversationID: row.ChildConversationID,
		IntentDigest:        digest,
		OpeningText:         openingText,
		State:               SubagentStartState(row.State),
		FailureCode:         failureCode,
		CreatedAt:           row.CreatedAt.UTC(),
		SettledAt:           settledAt,
	}
}

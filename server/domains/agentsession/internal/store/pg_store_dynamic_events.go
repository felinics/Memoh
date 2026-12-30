package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// DynamicEventRelayTrigger enqueues a transactional relay job inside the committing primary PG
// transaction whenever a durable dynamic event intent is recorded.
type DynamicEventRelayTrigger func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, eventID string) error

// DynamicEventIntentCursor identifies a keyset position on idx_agent_session_dynamic_event_intents_created.
type DynamicEventIntentCursor struct {
	CreatedAt time.Time
	TenantID  uuid.UUID
	EventID   string
}

// PendingDynamicEventIntentRef holds metadata-only identity of an unacknowledged dynamic event
// intent discovered under role_system_ro (never reading payload).
type PendingDynamicEventIntentRef struct {
	TenantID       uuid.UUID
	EventID        string
	EventKind      eventbuspub.Kind
	OwnerSessionID *public.SessionID
	NotifyOwner    bool
	EventPublished bool
	CreatedAt      time.Time
}

// ScanPendingDynamicEventIntentsParams configures a bounded cross-tenant sweep under role_system_ro.
type ScanPendingDynamicEventIntentsParams struct {
	Cutoff time.Time
	After  *DynamicEventIntentCursor
	Limit  int32
}

// InsertDynamicEventIntent durably records a dynamic event occurrence intent idempotently
// inside the caller's tenant transaction.
func (s *Store) InsertDynamicEventIntent(ctx context.Context, tx db.Tx, intent domain.DynamicEventIntent) (bool, error) {
	if intent.TenantID == uuid.Nil() {
		return false, invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	ev, err := eventbuspub.ParseDynamicEventID(intent.EventID)
	if err != nil || ev.IsCompletion() {
		return false, invalidField("event_id", apperr.ViolationInvalidFormat, "event_id must be a canonical external dynamic event id")
	}
	payload, err := domain.NormalizeEventPayload(intent.Payload)
	if err != nil {
		return false, invalidField("payload", apperr.ViolationInvalidFormat, "payload must be valid non-null JSON")
	}
	now := resolveTimestamp(intent.CreatedAt)
	params := sqlcgen.InsertDynamicEventIntentParams{
		TenantID:       intent.TenantID,
		EventID:        ev.String(),
		EventKind:      string(ev.Kind()),
		NotifyOwner:    intent.NotifyOwner,
		EventPublished: intent.EventPublished,
		Payload:        payload,
		Now:            now,
	}
	if intent.OwnerSessionID != nil && !intent.OwnerSessionID.IsZero() {
		params.OwnerSessionID = new(intent.OwnerSessionID.UUID())
	}
	if intent.WorkspaceID != "" {
		params.WorkspaceID = new(intent.WorkspaceID)
	}
	if intent.ExecutionID != "" {
		params.ExecutionID = new(intent.ExecutionID)
	}
	rows, err := s.q.InsertDynamicEventIntent(ctx, raw.UnwrapTx(tx), params)
	if err != nil {
		return false, wrapStoreErr(ctx, err, "failed to insert dynamic event intent")
	}
	return rows > 0, nil
}

// GetDynamicEventIntent loads one tenant-scoped dynamic event intent.
func (s *Store) GetDynamicEventIntent(ctx context.Context, r db.Reader, tenantID uuid.UUID, eventID string) (domain.DynamicEventIntent, bool, error) {
	if tenantID == uuid.Nil() {
		return domain.DynamicEventIntent{}, false, invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	row, err := s.q.GetDynamicEventIntent(ctx, raw.UnwrapReader(r), sqlcgen.GetDynamicEventIntentParams{
		TenantID: tenantID,
		EventID:  eventID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.DynamicEventIntent{}, false, nil
	}
	if err != nil {
		return domain.DynamicEventIntent{}, false, wrapStoreErr(ctx, err, "failed to load dynamic event intent")
	}
	return dynamicEventIntentFromModel(row), true, nil
}

// MarkDynamicEventIntentPublished marks an intent's EventBus publication completed and deletes
// the row immediately when no owner notification remains.
func (s *Store) MarkDynamicEventIntentPublished(ctx context.Context, tx db.Tx, tenantID uuid.UUID, eventID string, now time.Time) error {
	conn := raw.UnwrapTx(tx)
	ts := resolveTimestamp(now)
	if _, err := s.q.MarkDynamicEventIntentPublished(ctx, conn, sqlcgen.MarkDynamicEventIntentPublishedParams{
		Now:      ts,
		TenantID: tenantID,
		EventID:  eventID,
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to mark dynamic event intent published")
	}
	if _, err := s.q.DeleteSettledDynamicEventIntent(ctx, conn, sqlcgen.DeleteSettledDynamicEventIntentParams{
		TenantID:            tenantID,
		EventID:             eventID,
		RequireEventPublish: true,
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to delete settled dynamic event intent")
	}
	return nil
}

// ClearDynamicEventIntentOwnerNotify marks owner delivery completed or unnecessary and deletes
// the intent row if EventBus publication is already done or not required.
func (s *Store) ClearDynamicEventIntentOwnerNotify(ctx context.Context, tx db.Tx, tenantID uuid.UUID, eventID string, requireEventPublish bool, now time.Time) error {
	conn := raw.UnwrapTx(tx)
	ts := resolveTimestamp(now)
	if _, err := s.q.ClearDynamicEventIntentOwnerNotify(ctx, conn, sqlcgen.ClearDynamicEventIntentOwnerNotifyParams{
		Now:      ts,
		TenantID: tenantID,
		EventID:  eventID,
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to clear dynamic event intent owner notify")
	}
	if _, err := s.q.DeleteSettledDynamicEventIntent(ctx, conn, sqlcgen.DeleteSettledDynamicEventIntentParams{
		TenantID:            tenantID,
		EventID:             eventID,
		RequireEventPublish: requireEventPublish,
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to delete settled dynamic event intent")
	}
	return nil
}

// DeleteDynamicEventIntent deletes one dynamic event intent unconditionally.
func (s *Store) DeleteDynamicEventIntent(ctx context.Context, tx db.Tx, tenantID uuid.UUID, eventID string) error {
	if _, err := s.q.DeleteDynamicEventIntent(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteDynamicEventIntentParams{
		TenantID: tenantID,
		EventID:  eventID,
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to delete dynamic event intent")
	}
	return nil
}

// ScanPendingDynamicEventIntents reads one bounded keyset page of pending dynamic event intent
// references under role_system_ro without reading payload.
func (s *Store) ScanPendingDynamicEventIntents(
	ctx context.Context,
	r db.GlobalReader,
	params ScanPendingDynamicEventIntentsParams,
) ([]PendingDynamicEventIntentRef, *DynamicEventIntentCursor, error) {
	limit, err := normalizeAwaitScanLimit(params.Limit)
	if err != nil {
		return nil, nil, err
	}
	cutoff := resolveTimestamp(params.Cutoff)
	conn := raw.UnwrapActiveGlobalTx(r)
	after := params.After
	if after == nil {
		rows, queryErr := s.q.ListPendingDynamicEventIntentsFirst(ctx, conn, sqlcgen.ListPendingDynamicEventIntentsFirstParams{
			Cutoff:    cutoff,
			PageLimit: limit + 1,
		})
		return pendingDynamicIntentPage(ctx, rows, limit, queryErr)
	}
	if after.CreatedAt.IsZero() || after.TenantID == uuid.Nil() || after.EventID == "" {
		return nil, nil, invalidField("after", apperr.ViolationInvalidFormat, "dynamic event intent cursor requires created_at, tenant_id, and event_id")
	}
	rows, err := s.q.ListPendingDynamicEventIntentsAfter(ctx, conn, sqlcgen.ListPendingDynamicEventIntentsAfterParams{
		Cutoff:         cutoff,
		AfterCreatedAt: after.CreatedAt.UTC(),
		AfterTenantID:  after.TenantID,
		AfterEventID:   after.EventID,
		PageLimit:      limit + 1,
	})
	return pendingDynamicIntentPage(ctx, rows, limit, err)
}

// CountPendingDynamicEventIntents returns the total number of pending dynamic event intents under role_system_ro.
func (s *Store) CountPendingDynamicEventIntents(ctx context.Context, r db.GlobalReader) (int64, error) {
	count, err := s.q.CountPendingDynamicEventIntents(ctx, raw.UnwrapActiveGlobalTx(r))
	if err != nil {
		return 0, wrapStoreErr(ctx, err, "failed to count pending dynamic event intents")
	}
	return count, nil
}

// GetSessionActor returns the owning actor_id for a session in tenant scope, or (uuid.Nil(), false, nil) if absent.
func (s *Store) GetSessionActor(ctx context.Context, r db.Reader, tenantID uuid.UUID, sessionID public.SessionID) (uuid.UUID, bool, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return uuid.Nil(), false, err
	}
	actor, err := s.q.GetSessionActor(ctx, raw.UnwrapReader(r), sqlcgen.GetSessionActorParams{
		TenantID: tenantID,
		ID:       sessionID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil(), false, nil
	}
	if err != nil {
		return uuid.Nil(), false, wrapStoreErr(ctx, err, "failed to load session actor")
	}
	if actor == nil || *actor == uuid.Nil() {
		return uuid.Nil(), false, nil
	}
	return *actor, true, nil
}

func (s *Store) triggerDynamicEventRelayTx(ctx context.Context, tx db.Tx, tenantID uuid.UUID, eventID string) error {
	if s == nil || s.dynamicEventRelayTrigger == nil {
		return nil
	}
	return s.dynamicEventRelayTrigger(ctx, tx, tenantID, eventID)
}

func (s *Store) finalizeBatchIntentsTx(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	revertClock int64,
	res AppendCommitGroupResult,
	commits []CommitInput,
	now time.Time,
) error {
	if len(res.CompletionIntents) > 0 {
		if err := s.triggerCompletionRelayTx(ctx, tx, tenantID, sessionID); err != nil {
			return err
		}
	}
	if !res.AlreadyCommitted && len(commits) > 0 {
		return s.recordAskAnsweredIntentsTx(ctx, tx, tenantID, sessionID, revertClock, commits, now)
	}
	return nil
}

func (s *Store) recordAskAnsweredIntentsTx(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	revertClock int64,
	commits []CommitInput,
	now time.Time,
) error {
	if !s.completionIntentsEnabled {
		return nil
	}
	ts := resolveTimestamp(now)
	for _, item := range commits {
		answered, ok := item.Payload.(domain.AskUserAnsweredPayload)
		if !ok {
			continue
		}
		evID, err := eventbuspub.AskAnsweredAt(sessionID, revertClock, answered.AskID)
		if err != nil {
			return err
		}
		answeredAt := askAnsweredTimestamp(commits, revertClock, answered.AskID, ts)
		payloadJSON, err := domain.BuildAskAnsweredEventPayload(sessionID, revertClock, answeredAt, answered)
		if err != nil {
			return wrapStoreErr(ctx, err, "failed to encode ask_answered dynamic event payload")
		}
		sid := sessionID
		inserted, err := s.InsertDynamicEventIntent(ctx, tx, domain.DynamicEventIntent{
			TenantID:       tenantID,
			EventID:        evID.String(),
			EventKind:      eventbuspub.KindAskAnswered,
			OwnerSessionID: &sid,
			NotifyOwner:    false,
			EventPublished: false,
			Payload:        payloadJSON,
			CreatedAt:      ts,
		})
		if err != nil {
			return err
		}
		if inserted {
			if err := s.triggerDynamicEventRelayTx(ctx, tx, tenantID, evID.String()); err != nil {
				return err
			}
		}
	}
	return nil
}

func askAnsweredTimestamp(commits []CommitInput, revertClock, askID int64, fallback time.Time) time.Time {
	for _, item := range commits {
		snap, ok := item.Payload.(domain.AskUserSnapshotPayload)
		if !ok {
			continue
		}
		for _, entry := range snap.Entries {
			if entry.AskID == askID && entry.Status == domain.AskUserStatusAnswered &&
				entry.Answer != nil && entry.Answer.ResolvedEpoch == revertClock && !entry.Answer.AnsweredAt.IsZero() {
				return entry.Answer.AnsweredAt.UTC()
			}
		}
	}
	return fallback
}

func pendingDynamicIntentPage[R sqlcgen.ListPendingDynamicEventIntentsFirstRow | sqlcgen.ListPendingDynamicEventIntentsAfterRow](
	ctx context.Context, rows []R, limit int32, err error,
) ([]PendingDynamicEventIntentRef, *DynamicEventIntentCursor, error) {
	if err != nil {
		return nil, nil, wrapStoreErr(ctx, err, "failed to scan pending dynamic event intents")
	}
	out := make([]PendingDynamicEventIntentRef, min(len(rows), int(limit)))
	for i := range out {
		row := sqlcgen.ListPendingDynamicEventIntentsFirstRow(rows[i])
		var owner *public.SessionID
		if row.OwnerSessionID != nil && *row.OwnerSessionID != uuid.Nil() {
			sid := public.SessionIDFromUUID(*row.OwnerSessionID)
			owner = &sid
		}
		out[i] = PendingDynamicEventIntentRef{
			TenantID:       row.TenantID,
			EventID:        row.EventID,
			EventKind:      eventbuspub.Kind(row.EventKind),
			OwnerSessionID: owner,
			NotifyOwner:    row.NotifyOwner,
			EventPublished: row.EventPublished,
			CreatedAt:      row.CreatedAt.UTC(),
		}
	}
	var next *DynamicEventIntentCursor
	if len(rows) > len(out) {
		last := out[len(out)-1]
		next = &DynamicEventIntentCursor{CreatedAt: last.CreatedAt, TenantID: last.TenantID, EventID: last.EventID}
	}
	return out, next, nil
}

func dynamicEventIntentFromModel(row sqlcgen.AgentSessionDynamicEventIntent) domain.DynamicEventIntent {
	intent := domain.DynamicEventIntent{
		TenantID:       row.TenantID,
		EventID:        row.EventID,
		EventKind:      eventbuspub.Kind(row.EventKind),
		NotifyOwner:    row.NotifyOwner,
		EventPublished: row.EventPublished,
		Payload:        row.Payload,
		CreatedAt:      row.CreatedAt.UTC(),
		UpdatedAt:      row.UpdatedAt.UTC(),
	}
	if row.OwnerSessionID != nil && *row.OwnerSessionID != uuid.Nil() {
		sid := public.SessionIDFromUUID(*row.OwnerSessionID)
		intent.OwnerSessionID = &sid
	}
	if row.WorkspaceID != nil {
		intent.WorkspaceID = *row.WorkspaceID
	}
	if row.ExecutionID != nil {
		intent.ExecutionID = *row.ExecutionID
	}
	return intent
}

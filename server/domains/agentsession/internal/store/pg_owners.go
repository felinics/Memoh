package store

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// OwnedConversation is a directory entry, not a grant to read the session.
type OwnedConversation struct {
	ID             public.SessionID
	ConversationID uuid.UUID
	CreatedAt      time.Time
	UpdatedAt      time.Time
	TurnClock      int64
	TurnOpen       bool
	Waiting        bool
}

// ConversationUsage counts reported tokens without exposing provider logs.
type ConversationUsage struct {
	RequestCount, InputTokens, OutputTokens, CachedTokens int64
	CacheCreationTokens, ReasoningTokens, TotalTokens     int64
}

// SetConversationOwner records the reversible listing key in the creation
// transaction. It cannot transfer a conversation or replace its client UUID.
func (s *Store) SetConversationOwner(ctx context.Context, tx db.Tx, tenant, actor, conversation uuid.UUID, id public.SessionID) error {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return err
	}
	if actor == uuid.Nil() || conversation == uuid.Nil() {
		return invalidField("conversation_id", apperr.ViolationRequired, "conversation and owner are required")
	}
	n, err := s.q.SetConversationOwner(ctx, raw.UnwrapTx(tx), sqlcgen.SetConversationOwnerParams{
		TenantID: tenant, ID: id.UUID(), OwnerID: actor, ConversationID: conversation,
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to assign conversation owner")
	}
	if n != 1 {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "conversation ownership changed")
	}
	return nil
}

// ListOwnedConversations reads one bounded keyset window in traversal order.
func (s *Store) ListOwnedConversations(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, cursor *SessionCursor, backward bool, limit int32) ([]OwnedConversation, error) {
	if actor == uuid.Nil() || tenant == uuid.Nil() || limit < 1 || limit > s.maxPageSize+1 {
		return nil, invalidField("conversation", apperr.ViolationInvalidFormat, "invalid conversation list scope or size")
	}
	if cursor == nil {
		rows, err := s.q.ListOwnedConversationsFirst(ctx, raw.UnwrapReader(r), sqlcgen.ListOwnedConversationsFirstParams{
			TenantID: tenant, OwnerID: actor, RowLimit: limit,
		})
		return ownedConversations(ctx, actor, rows, err)
	}
	if err := validateSessionCursor(*cursor); err != nil {
		return nil, err
	}
	conn := raw.UnwrapReader(r)
	seek := sqlcgen.ListOwnedConversationsOlderParams{
		TenantID: tenant, OwnerID: actor, CursorTime: cursor.UpdatedAt, CursorID: cursor.ID.UUID(), RowLimit: limit,
	}
	if backward {
		rows, err := s.q.ListOwnedConversationsNewer(ctx, conn, sqlcgen.ListOwnedConversationsNewerParams(seek))
		return ownedConversations(ctx, actor, rows, err)
	}
	rows, err := s.q.ListOwnedConversationsOlder(ctx, conn, seek)
	return ownedConversations(ctx, actor, rows, err)
}

func ownedConversations[T sqlcgen.ListOwnedConversationsFirstRow | sqlcgen.ListOwnedConversationsOlderRow | sqlcgen.ListOwnedConversationsNewerRow](
	ctx context.Context, actor uuid.UUID, rows []T, err error,
) ([]OwnedConversation, error) {
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to list conversations")
	}
	items := make([]OwnedConversation, 0, len(rows))
	for _, rawRow := range rows {
		row := sqlcgen.ListOwnedConversationsFirstRow(rawRow)
		if row.ActorID == nil || *row.ActorID != actor || row.ConversationID == nil {
			return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid conversation owner")
		}
		items = append(items, OwnedConversation{
			ID: public.SessionIDFromUUID(row.ID), ConversationID: *row.ConversationID,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, TurnClock: row.TurnClock,
			TurnOpen: row.TurnOpen, Waiting: !row.TurnOpen && row.NextAwaitTimeoutAt != nil,
		})
	}
	return items, nil
}

// ConversationPreviews loads preview text for verified session IDs in one batch.
func (s *Store) ConversationPreviews(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]string{}, nil
	}
	rows, err := s.q.GetConversationPreviews(ctx, raw.UnwrapReader(r), sqlcgen.GetConversationPreviewsParams{
		TenantID: tenant, OwnerID: actor, SessionIds: ids,
	})
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to load conversation previews")
	}
	out := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		out[row.ID] = row.Preview
	}
	return out, nil
}

// SumConversationUsage aggregates a fixed, revision-checked session range.
func (s *Store) SumConversationUsage(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.SessionID, after, upTo int64) (ConversationUsage, error) {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return ConversationUsage{}, err
	}
	row, err := s.q.SumConversationUsage(ctx, raw.UnwrapReader(r), sqlcgen.SumConversationUsageParams{
		TenantID: tenant, AgentSessionID: id.UUID(), AfterCommitIndex: after, UpToCommitIndex: upTo,
	})
	if err != nil {
		return ConversationUsage{}, wrapStoreErr(ctx, err, "failed to read conversation usage")
	}
	return ConversationUsage{
		RequestCount: row.RequestCount, InputTokens: row.InputTokens, OutputTokens: row.OutputTokens,
		CachedTokens: row.CachedTokens, CacheCreationTokens: row.CacheCreationTokens,
		ReasoningTokens: row.ReasoningTokens, TotalTokens: row.TotalTokens,
	}, nil
}

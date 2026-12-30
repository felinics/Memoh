package store

import (
	"context"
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

const forkInterruptedToolNotice = "Interrupted by history fork; the forked session does not continue this call, and any external side effects were not undone and may have unknown outcome."

// OwnedConversation is a directory entry, not a grant to read the session.
type OwnedConversation struct {
	ID                   public.SessionID
	ConversationID       uuid.UUID
	CreatedAt            time.Time
	UpdatedAt            time.Time
	TurnClock            int64
	TurnOpen             bool
	Waiting              bool
	Title                string
	ArchivedAt           *time.Time
	SessionType          domain.SessionType
	ParentConversationID *uuid.UUID
	RootConversationID   *uuid.UUID
}

// SessionHierarchy captures parent/root linkage and customer-facing conversation UUIDs.
type SessionHierarchy struct {
	ID                   public.SessionID
	ActorID              *uuid.UUID
	ConversationID       *uuid.UUID
	SessionType          domain.SessionType
	Title                string
	ParentSessionID      *public.SessionID
	RootSessionID        *public.SessionID
	ParentConversationID *uuid.UUID
	RootConversationID   *uuid.UUID
}

// SessionChildCounts summarizes direct child counts for one parent session.
type SessionChildCounts struct {
	ChildCount       int32
	ActiveChildCount int32
}

// ConversationStatusSummary summarizes latest terminal outcome and pending ask status.
type ConversationStatusSummary struct {
	LatestOutcome string
	HasPendingAsk bool
}

// CreateSubagentSessionParams specifies inputs for atomically creating a direct child subagent
// session with its initial Snapshot.LlmSettings and SubagentCreated parent notification.
type CreateSubagentSessionParams struct {
	TenantID          uuid.UUID
	ActorID           uuid.UUID
	ParentSessionID   public.SessionID
	RootSessionID     public.SessionID
	ChildSessionID    public.SessionID
	ChildConversation uuid.UUID
	ChildName         string
	Role              string
	Prompt            string
	Settings          domain.LlmSettingsSnapshotPayload
	SourceEventID     string
	Start             *CreateSubagentStartParams
	Now               time.Time
}

// DirectChildSession summarizes one direct child session owned by a parent.
type DirectChildSession struct {
	ID             public.SessionID
	ConversationID uuid.UUID
	RevertClock    int64
	Asks           []domain.AskUserEntry
	Title          string
}

// ForkConversationParams specifies a tenant-scoped history fork into a new conversation.
type ForkConversationParams struct {
	TenantID             uuid.UUID
	ActorID              uuid.UUID
	SourceConversationID uuid.UUID
	SourceSessionID      public.SessionID
	TargetConversationID uuid.UUID
	TargetSessionID      public.SessionID
	ExpectedRevertClock  int64
	TargetCommitIndex    *int64
	Now                  time.Time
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

// GetSessionOwner loads the authenticated actor_id owning session id, or uuid.Nil() when unassigned.
func (s *Store) GetSessionOwner(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.SessionID) (uuid.UUID, error) {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return uuid.Nil(), err
	}
	owner, err := s.q.GetSessionOwner(ctx, raw.UnwrapReader(r), sqlcgen.GetSessionOwnerParams{
		TenantID: tenant, ID: id.UUID(),
	})
	if err != nil {
		return uuid.Nil(), wrapStoreErr(ctx, err, "failed to load conversation owner")
	}
	if owner == nil {
		return uuid.Nil(), nil
	}
	return *owner, nil
}

// ListOwnedConversations reads one bounded keyset window in traversal order.
func (s *Store) ListOwnedConversations(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, cursor *SessionCursor, backward bool, limit int32) ([]OwnedConversation, error) {
	return s.ListOwnedConversationsFiltered(ctx, r, tenant, actor, cursor, backward, limit, false)
}

// ListOwnedConversationsFiltered reads one bounded keyset window, optionally including archived conversations.
func (s *Store) ListOwnedConversationsFiltered(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, cursor *SessionCursor, backward bool, limit int32, includeArchived bool) ([]OwnedConversation, error) {
	return s.ListOwnedConversationsByParent(ctx, r, tenant, actor, nil, cursor, backward, limit, includeArchived)
}

// ListOwnedConversationsByParent reads one bounded keyset window of either top-level root conversations
// (when parentSessionID is nil) or direct child subagents of parentSessionID.
func (s *Store) ListOwnedConversationsByParent(
	ctx context.Context,
	r db.Reader,
	tenant, actor uuid.UUID,
	parentSessionID *public.SessionID,
	cursor *SessionCursor,
	backward bool,
	limit int32,
	includeArchived bool,
) ([]OwnedConversation, error) {
	if actor == uuid.Nil() || tenant == uuid.Nil() || limit < 1 || limit > s.maxPageSize+1 {
		return nil, invalidField("conversation", apperr.ViolationInvalidFormat, "invalid conversation list scope or size")
	}
	var parentUUID *uuid.UUID
	if parentSessionID != nil && !parentSessionID.IsZero() {
		u := parentSessionID.UUID()
		parentUUID = &u
	}
	if cursor == nil {
		rows, err := s.q.ListOwnedConversationsFirst(ctx, raw.UnwrapReader(r), sqlcgen.ListOwnedConversationsFirstParams{
			TenantID: tenant, OwnerID: actor, IncludeArchived: includeArchived, ParentSessionID: parentUUID, RowLimit: limit,
		})
		return ownedConversations(ctx, actor, rows, err)
	}
	if err := validateSessionCursor(*cursor); err != nil {
		return nil, err
	}
	conn := raw.UnwrapReader(r)
	seek := sqlcgen.ListOwnedConversationsOlderParams{
		TenantID: tenant, OwnerID: actor, IncludeArchived: includeArchived, ParentSessionID: parentUUID, CursorTime: cursor.UpdatedAt, CursorID: cursor.ID.UUID(), RowLimit: limit,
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
		st := domain.SessionType(row.SessionType)
		if st == "" {
			st = domain.SessionTypeRoot
		}
		items = append(items, OwnedConversation{
			ID: public.SessionIDFromUUID(row.ID), ConversationID: *row.ConversationID,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, TurnClock: row.TurnClock,
			TurnOpen: row.TurnOpen, Waiting: !row.TurnOpen && row.NextAwaitTimeoutAt != nil,
			Title: row.Title, ArchivedAt: row.ArchivedAt,
			SessionType:          st,
			ParentConversationID: cloneUUIDPtr(row.ParentConversationID),
			RootConversationID:   cloneUUIDPtr(row.RootConversationID),
		})
	}
	return items, nil
}

// GetSessionHierarchy loads parent/root linkage for one tenant-scoped session.
func (s *Store) GetSessionHierarchy(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.SessionID) (SessionHierarchy, error) {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return SessionHierarchy{}, err
	}
	row, err := s.q.GetSessionHierarchy(ctx, raw.UnwrapReader(r), sqlcgen.GetSessionHierarchyParams{
		TenantID: tenant,
		ID:       id.UUID(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SessionHierarchy{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
		}
		return SessionHierarchy{}, wrapStoreErr(ctx, err, "failed to load session hierarchy")
	}
	st := domain.SessionType(row.SessionType)
	if st == "" {
		st = domain.SessionTypeRoot
	}
	return SessionHierarchy{
		ID:                   public.SessionIDFromUUID(row.ID),
		ActorID:              cloneUUIDPtr(row.ActorID),
		ConversationID:       cloneUUIDPtr(row.ConversationID),
		SessionType:          st,
		Title:                row.Title,
		ParentSessionID:      sessionIDPtrFromUUIDPtr(row.ParentSessionID),
		RootSessionID:        sessionIDPtrFromUUIDPtr(row.RootSessionID),
		ParentConversationID: cloneUUIDPtr(row.ParentConversationID),
		RootConversationID:   cloneUUIDPtr(row.RootConversationID),
	}, nil
}

// GetSessionChildCounts loads direct child counts for a page of parent session IDs.
func (s *Store) GetSessionChildCounts(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, parentIDs []uuid.UUID, includeArchived bool) (map[uuid.UUID]SessionChildCounts, error) {
	if len(parentIDs) == 0 {
		return map[uuid.UUID]SessionChildCounts{}, nil
	}
	rows, err := s.q.GetSessionChildCounts(ctx, raw.UnwrapReader(r), sqlcgen.GetSessionChildCountsParams{
		TenantID:         tenant,
		OwnerID:          actor,
		ParentSessionIds: parentIDs,
		IncludeArchived:  includeArchived,
	})
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to load child counts")
	}
	out := make(map[uuid.UUID]SessionChildCounts, len(rows))
	for _, row := range rows {
		out[row.ParentSessionID] = SessionChildCounts{
			ChildCount:       row.ChildCount,
			ActiveChildCount: row.ActiveChildCount,
		}
	}
	return out, nil
}

// GetConversationStatusSummaries loads latest terminal outcome and pending ask presence for a page of sessions.
func (s *Store) GetConversationStatusSummaries(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]ConversationStatusSummary, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]ConversationStatusSummary{}, nil
	}
	rows, err := s.q.GetConversationStatusSummaries(ctx, raw.UnwrapReader(r), sqlcgen.GetConversationStatusSummariesParams{
		TenantID:   tenant,
		OwnerID:    actor,
		SessionIds: ids,
	})
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to load conversation status summaries")
	}
	out := make(map[uuid.UUID]ConversationStatusSummary, len(rows))
	for _, row := range rows {
		out[row.ID] = ConversationStatusSummary{
			LatestOutcome: row.LatestOutcome,
			HasPendingAsk: row.HasPendingAsk,
		}
	}
	return out, nil
}

// LockManagedDirectory holds the authorized sessions through the directory write.
// Lock in ID order so two sessions can update each other without a lock cycle.
func (s *Store) LockManagedDirectory(ctx context.Context, tx db.Tx, origin, target domain.Session) error {
	sessions := []*domain.Session{&origin}
	if origin.ID != target.ID {
		sessions = append(sessions, &target)
		if origin.ID.UUID().Compare(target.ID.UUID()) > 0 {
			sessions[0], sessions[1] = sessions[1], sessions[0]
		}
	}
	for _, session := range sessions {
		row, err := s.q.LockSessionForWrite(ctx, raw.UnwrapTx(tx), sqlcgen.LockSessionForWriteParams{
			TenantID: session.TenantID, ID: session.ID.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTurnConflict
		}
		if err != nil {
			return wrapStoreErr(ctx, err, "failed to lock session for directory update")
		}
		// A deleted conversation can be recreated with the same derived ID.
		if !row.CreatedAt.Equal(session.CreatedAt) || row.RevertClock != session.RevertClock {
			return ErrTurnConflict
		}
	}
	return nil
}

// IsSessionAncestor reports whether candidateAncestor is a direct parent or higher ancestor of descendant.
// A missing descendant invalidates the caller's authorization.
func (s *Store) IsSessionAncestor(ctx context.Context, r db.Reader, tenant uuid.UUID, descendant, candidateAncestor public.SessionID) (bool, error) {
	if err := validateTenantAndSession(tenant, descendant); err != nil {
		return false, err
	}
	if candidateAncestor.IsZero() {
		return false, nil
	}
	if descendant == candidateAncestor {
		return false, nil
	}
	isAnc, err := s.q.IsSessionAncestor(ctx, raw.UnwrapReader(r), sqlcgen.IsSessionAncestorParams{
		TenantID:            tenant,
		DescendantID:        descendant.UUID(),
		CandidateAncestorID: candidateAncestor.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrTurnConflict
	}
	if err != nil {
		return false, wrapStoreErr(ctx, err, "failed to check session ancestry")
	}
	return isAnc, nil
}

// ListDirectChildSessions returns owned direct children with pending questions and their latest snapshots.
func (s *Store) ListDirectChildSessions(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, parentSessionID public.SessionID, limit int32) ([]DirectChildSession, error) {
	if err := validateTenantAndSession(tenant, parentSessionID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	rows, err := s.q.ListDirectChildSessions(ctx, raw.UnwrapReader(r), sqlcgen.ListDirectChildSessionsParams{
		TenantID:        tenant,
		OwnerID:         actor,
		ParentSessionID: parentSessionID.UUID(),
		RowLimit:        limit,
	})
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to list direct child sessions")
	}
	out := make([]DirectChildSession, 0, len(rows))
	for _, row := range rows {
		if row.ConversationID == nil {
			continue
		}
		payload, decodeErr := domain.UnmarshalCommitPayload(domain.CommitTypeSnapshotAskUser, row.AskSnapshot)
		if decodeErr != nil {
			return nil, apperr.Wrap(decodeErr, apperr.KindInternal, public.CodeInvalidPayload, "invalid child ask snapshot")
		}
		snapshot, ok := payload.(domain.AskUserSnapshotPayload)
		if !ok {
			return nil, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected child ask snapshot")
		}
		out = append(out, DirectChildSession{
			ID:             public.SessionIDFromUUID(row.ID),
			ConversationID: *row.ConversationID,
			RevertClock:    row.RevertClock,
			Asks:           snapshot.Entries,
			Title:          row.Title,
		})
	}
	return out, nil
}

// CreateSubagentSession atomically creates a child subagent row linked to parent/root with its
// initial Snapshot.LlmSettings commit (commit_index=1) and enqueues a durable SubagentCreated
// parent notification in the same transaction.
func (s *Store) CreateSubagentSession(ctx context.Context, tx db.Tx, params CreateSubagentSessionParams) (domain.Session, error) {
	title, rootID, err := validateCreateSubagentParams(params)
	if err != nil {
		return domain.Session{}, err
	}
	_, rawSettings, err := domain.MarshalCommitPayload(params.Settings)
	if err != nil {
		return domain.Session{}, invalidField("settings", apperr.ViolationInvalidFormat, "invalid initial subagent settings")
	}
	now := resolveTimestamp(params.Now)
	conn := raw.UnwrapTx(tx)
	if err = s.ConfirmSessionAbsent(ctx, tx, params.TenantID, params.ChildSessionID); err != nil {
		return domain.Session{}, err
	}
	row, err := s.q.CreateSubagentSessionWithSettings(ctx, conn, sqlcgen.CreateSubagentSessionWithSettingsParams{
		ID:              params.ChildSessionID.UUID(),
		TenantID:        params.TenantID,
		ActorID:         params.ActorID,
		ConversationID:  params.ChildConversation,
		Title:           title,
		ParentSessionID: params.ParentSessionID.UUID(),
		RootSessionID:   rootID.UUID(),
		Now:             now,
		CommitID:        uuid.NewV7(),
		SettingsPayload: string(rawSettings),
		SourceEventID:   params.SourceEventID,
	})
	if err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to create subagent session")
	}
	if params.Start != nil {
		if err = s.insertSubagentStartTx(ctx, tx, params, *params.Start, now); err != nil {
			return domain.Session{}, err
		}
	}
	createdPayload := domain.SubagentCreatedPayload{
		SubagentID:          params.ChildSessionID,
		ChildConversationID: params.ChildConversation.String(),
		Role:                strings.TrimSpace(params.Role),
		ChildName:           title,
		Prompt:              truncateSubagentSummary(strings.TrimSpace(params.Prompt)),
	}
	_, rawCreated, err := domain.MarshalCommitPayload(createdPayload)
	if err != nil {
		return domain.Session{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "marshal subagent created notification")
	}
	_, err = s.InsertSubagentNotification(ctx, tx, domain.SubagentNotification{
		TenantID:        params.TenantID,
		ParentSessionID: params.ParentSessionID,
		ChildSessionID:  params.ChildSessionID,
		SourceEventID:   "subagent_created:" + params.ChildSessionID.String(),
		Kind:            domain.SubagentNotificationKindCreated,
		Payload:         rawCreated,
		CreatedAt:       now,
	})
	if err != nil {
		return domain.Session{}, err
	}
	return sessionFromModel(sqlcgen.AgentSession(row), 1, 0), nil
}

func validateCreateSubagentParams(params CreateSubagentSessionParams) (string, public.SessionID, error) {
	if err := validateTenantAndSession(params.TenantID, params.ChildSessionID); err != nil {
		return "", public.SessionID{}, err
	}
	if err := validateTenantAndSession(params.TenantID, params.ParentSessionID); err != nil {
		return "", public.SessionID{}, err
	}
	if params.ActorID == uuid.Nil() || params.ChildConversation == uuid.Nil() {
		return "", public.SessionID{}, invalidField("conversation_id", apperr.ViolationRequired, "conversation and actor are required")
	}
	if params.ParentSessionID == params.ChildSessionID {
		return "", public.SessionID{}, invalidField("conversation_id", apperr.ViolationConflict, "subagent must differ from parent")
	}
	title, err := domain.NormalizeSubagentName(params.ChildName)
	if err != nil {
		return "", public.SessionID{}, err
	}
	rootID := params.RootSessionID
	if rootID.IsZero() {
		rootID = params.ParentSessionID
	}
	return title, rootID, nil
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

func normalizeConversationTitle(kind domain.SessionType, title string) (string, error) {
	if kind == domain.SessionTypeSubagent {
		return domain.NormalizeSubagentName(title)
	}
	normalized := strings.TrimSpace(title)
	if !utf8.ValidString(normalized) || strings.ContainsRune(normalized, 0) {
		return "", invalidField("title", apperr.ViolationInvalidFormat, "title must be valid UTF-8 without NUL")
	}
	if utf8.RuneCountInString(normalized) > domain.MaxConversationTitleRunes {
		return "", invalidField("title", apperr.ViolationMaxLength, "title must not exceed 200 characters")
	}
	return normalized, nil
}

// RenameOwnedConversation returns the title saved on the owned conversation.
func (s *Store) RenameOwnedConversation(ctx context.Context, tx db.Tx, tenant, actor, conversation uuid.UUID, id public.SessionID, title string, now time.Time) (string, error) {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return "", err
	}
	if actor == uuid.Nil() || conversation == uuid.Nil() {
		return "", invalidField("conversation_id", apperr.ViolationRequired, "conversation and owner are required")
	}
	kind, err := s.lockConversationType(ctx, raw.UnwrapTx(tx), tenant, actor, conversation, id)
	if err != nil {
		return "", err
	}
	normalized, err := normalizeConversationTitle(kind, title)
	if err != nil {
		return "", err
	}
	n, err := s.q.RenameOwnedConversation(ctx, raw.UnwrapTx(tx), sqlcgen.RenameOwnedConversationParams{
		TenantID: tenant, ID: id.UUID(), OwnerID: actor, ConversationID: conversation,
		Title: normalized, Now: resolveTimestamp(now),
	})
	if err != nil {
		return "", wrapStoreErr(ctx, err, "failed to rename conversation")
	}
	if n == 0 {
		return "", apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "conversation not found")
	}
	return normalized, nil
}

// SetConversationArchived archives or unarchives an owned conversation.
func (s *Store) SetConversationArchived(ctx context.Context, tx db.Tx, tenant, actor, conversation uuid.UUID, id public.SessionID, archived bool, now time.Time) error {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return err
	}
	if actor == uuid.Nil() || conversation == uuid.Nil() {
		return invalidField("conversation_id", apperr.ViolationRequired, "conversation and owner are required")
	}
	conn := raw.UnwrapTx(tx)
	if archived {
		if err := s.ensureConversationArchivable(ctx, conn, tenant, actor, conversation, id); err != nil {
			return err
		}
	}
	n, err := s.q.SetConversationArchived(ctx, conn, sqlcgen.SetConversationArchivedParams{
		TenantID: tenant, ID: id.UUID(), OwnerID: actor, ConversationID: conversation,
		Archived: archived, Now: resolveTimestamp(now),
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to update conversation archive status")
	}
	if n == 0 {
		return apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "conversation not found")
	}
	return nil
}

func (s *Store) lockConversationType(ctx context.Context, conn pgx.Tx, tenant, actor, conversation uuid.UUID, id public.SessionID) (domain.SessionType, error) {
	target, err := s.q.LockScheduleTarget(ctx, conn, sqlcgen.LockScheduleTargetParams{
		TenantID: tenant, AgentSessionID: id.UUID(), OwnerID: actor, Conversation: conversation,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "conversation not found")
		}
		return "", wrapStoreErr(ctx, err, "failed to lock conversation")
	}
	return domain.SessionType(target.SessionType), nil
}

func (s *Store) ensureConversationArchivable(ctx context.Context, conn pgx.Tx, tenant, actor, conversation uuid.UUID, id public.SessionID) error {
	kind, err := s.lockConversationType(ctx, conn, tenant, actor, conversation, id)
	if err != nil {
		return err
	}
	if kind == domain.SessionTypeSubagent {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "only a root conversation can be archived")
	}
	hasSchedules, err := s.q.HasSessionSchedules(ctx, conn, sqlcgen.HasSessionSchedulesParams{
		TenantID: tenant, AgentSessionID: id.UUID(),
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to check conversation schedules")
	}
	if hasSchedules {
		return apperr.New(
			apperr.KindPrecondition,
			public.CodeScheduleArchiveConflict,
			"cannot archive a conversation while it has schedules; delete all schedules first",
		)
	}
	return nil
}

// DeleteIdleOwnedConversation permanently deletes an idle owned conversation.
func (s *Store) DeleteIdleOwnedConversation(ctx context.Context, tx db.Tx, tenant, actor, conversation uuid.UUID, id public.SessionID) error {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return err
	}
	if actor == uuid.Nil() || conversation == uuid.Nil() {
		return invalidField("conversation_id", apperr.ViolationRequired, "conversation and owner are required")
	}
	conn := raw.UnwrapTx(tx)
	n, err := s.q.DeleteIdleOwnedConversation(ctx, conn, sqlcgen.DeleteIdleOwnedConversationParams{
		TenantID: tenant, ID: id.UUID(), OwnerID: actor, ConversationID: conversation,
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to delete conversation")
	}
	if n == 1 {
		return nil
	}
	if _, getErr := s.q.GetSessionRevertClock(ctx, conn, sqlcgen.GetSessionRevertClockParams{
		TenantID: tenant, ID: id.UUID(),
	}); getErr != nil {
		if errors.Is(getErr, pgx.ErrNoRows) {
			return apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "conversation not found")
		}
		return wrapStoreErr(ctx, getErr, "failed to check conversation")
	}
	return apperr.New(apperr.KindConflict, public.CodeClockConflict, "cannot delete an active conversation")
}

// ForkConversation atomically clones committed history through TargetCommitIndex into a new idle session.
func (s *Store) ForkConversation(ctx context.Context, tx db.Tx, params ForkConversationParams) (domain.Session, error) {
	if err := validateForkParams(params); err != nil {
		return domain.Session{}, err
	}
	conn := raw.UnwrapTx(tx)
	srcRow, targetIdx, err := s.lockAndResolveForkSource(ctx, tx, conn, params)
	if err != nil {
		return domain.Session{}, err
	}
	survivingPending, err := s.loadSurvivingPendingTools(ctx, conn, params.TenantID, params.SourceSessionID, targetIdx)
	if err != nil {
		return domain.Session{}, err
	}
	forkTitle := s.resolveForkTitle(ctx, tx, params, srcRow.Title)
	now := resolveTimestamp(params.Now)
	if err = s.ConfirmSessionAbsent(ctx, tx, params.TenantID, params.TargetSessionID); err != nil {
		return domain.Session{}, err
	}
	finalSeq := targetIdx
	if len(survivingPending) > 0 {
		finalSeq++
	}
	if err = s.q.CreateForkedSession(ctx, conn, sqlcgen.CreateForkedSessionParams{
		ID:             params.TargetSessionID.UUID(),
		TenantID:       params.TenantID,
		OwnerID:        params.ActorID,
		ConversationID: params.TargetConversationID,
		Title:          forkTitle,
		AskClock:       srcRow.AskClock,
		CommitSeq:      finalSeq,
		Now:            now,
	}); err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to create forked session")
	}
	copied, err := s.q.CopyCommitsPrefixForFork(ctx, conn, sqlcgen.CopyCommitsPrefixForForkParams{
		TargetSessionID:   params.TargetSessionID.UUID(),
		TenantID:          params.TenantID,
		SourceSessionID:   params.SourceSessionID.UUID(),
		TargetCommitIndex: targetIdx,
	})
	if err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to copy commits for fork")
	}
	if copied == 0 {
		return domain.Session{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "cannot fork an empty conversation")
	}
	if len(survivingPending) > 0 {
		if insErr := s.appendForkInterruptedTools(ctx, conn, params, targetIdx, survivingPending, now); insErr != nil {
			return domain.Session{}, insErr
		}
	}
	return s.GetSession(ctx, tx, params.TenantID, params.TargetSessionID)
}

func (s *Store) appendForkInterruptedTools(
	ctx context.Context,
	conn sqlcgen.DBTX,
	params ForkConversationParams,
	targetIdx int64,
	survivingPending []domain.PendingToolCall,
	now time.Time,
) error {
	norm := make([]CommitInput, 0, len(survivingPending)+2)
	for _, call := range survivingPending {
		norm = append(norm, CommitInput{
			Payload: domain.CompletedToolPayload{
				Call: call.ToolCall(),
				Result: domain.ToolResult{
					Output:  []byte(`"` + forkInterruptedToolNotice + `"`),
					IsError: true,
				},
			},
		})
	}
	norm = append(norm,
		CommitInput{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{}}},
		CommitInput{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, AbortReason: domain.AbortReasonCancelled}},
	)
	targetLocked := domain.Session{
		ID:              params.TargetSessionID,
		TenantID:        params.TenantID,
		TurnClock:       1,
		HeadCommitIndex: targetIdx,
	}
	_, err := s.insertTrustedGroupLocked(ctx, conn, targetLocked, targetIdx+1, norm, now, false)
	return err
}

func (s *Store) lockAndResolveForkSource(ctx context.Context, tx db.Tx, conn sqlcgen.DBTX, params ForkConversationParams) (sqlcgen.GetOwnedConversationForForkRow, int64, error) {
	srcRow, err := s.q.GetOwnedConversationForFork(ctx, conn, sqlcgen.GetOwnedConversationForForkParams{
		TenantID: params.TenantID, ID: params.SourceSessionID.UUID(),
		OwnerID: params.ActorID, ConversationID: params.SourceConversationID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlcgen.GetOwnedConversationForForkRow{}, 0, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "conversation not found")
		}
		return sqlcgen.GetOwnedConversationForForkRow{}, 0, wrapStoreErr(ctx, err, "failed to lock source conversation")
	}
	if srcRow.TurnOpen {
		return sqlcgen.GetOwnedConversationForForkRow{}, 0, apperr.New(apperr.KindConflict, public.CodeClockConflict, "cannot fork an active conversation")
	}
	if srcRow.RevertClock != params.ExpectedRevertClock {
		return sqlcgen.GetOwnedConversationForForkRow{}, 0, apperr.New(apperr.KindConflict, public.CodeClockConflict, "conversation history changed")
	}
	srcSession, err := s.GetSession(ctx, tx, params.TenantID, params.SourceSessionID)
	if err != nil {
		return sqlcgen.GetOwnedConversationForForkRow{}, 0, err
	}
	if err = s.ensureSubagentStartSettled(ctx, tx, srcSession, "fork"); err != nil {
		return sqlcgen.GetOwnedConversationForForkRow{}, 0, err
	}
	if srcSession.HeadCommitIndex <= 0 {
		return sqlcgen.GetOwnedConversationForForkRow{}, 0, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "cannot fork an empty conversation")
	}
	targetIdx := srcSession.HeadCommitIndex
	if params.TargetCommitIndex != nil {
		if *params.TargetCommitIndex > srcSession.HeadCommitIndex {
			return sqlcgen.GetOwnedConversationForForkRow{}, 0, apperr.FieldError(
				public.CodeInvalidCommitIndex,
				"target commit index exceeds session head",
				"target_commit_index",
				apperr.ViolationMaxValue,
				"target_commit_index must not exceed current head_commit_index",
			)
		}
		targetIdx = *params.TargetCommitIndex
	}
	if err = s.validateRevertRetainedSettings(ctx, conn, params.TenantID, params.SourceSessionID, targetIdx); err != nil {
		return sqlcgen.GetOwnedConversationForForkRow{}, 0, err
	}
	return srcRow, targetIdx, nil
}

func (s *Store) resolveForkTitle(ctx context.Context, tx db.Tx, params ForkConversationParams, savedTitle string) string {
	if title := buildForkTitle(savedTitle); title != "" {
		return title
	}
	previews, err := s.ConversationPreviews(ctx, tx, params.TenantID, params.ActorID, []uuid.UUID{params.SourceSessionID.UUID()})
	if err != nil {
		return ""
	}
	return buildForkTitle(previews[params.SourceSessionID.UUID()])
}

func validateForkParams(params ForkConversationParams) error {
	if err := validateTenantAndSession(params.TenantID, params.SourceSessionID); err != nil {
		return err
	}
	if err := validateTenantAndSession(params.TenantID, params.TargetSessionID); err != nil {
		return err
	}
	if params.ActorID == uuid.Nil() || params.SourceConversationID == uuid.Nil() || params.TargetConversationID == uuid.Nil() {
		return invalidField("conversation_id", apperr.ViolationRequired, "conversation and owner are required")
	}
	if params.SourceSessionID == params.TargetSessionID {
		return invalidField("target_conversation_id", apperr.ViolationConflict, "target conversation must differ from source")
	}
	if params.ExpectedRevertClock < 0 {
		return invalidField("expected_revert_clock", apperr.ViolationMinValue, "revert clock must be non-negative")
	}
	if params.TargetCommitIndex != nil && *params.TargetCommitIndex <= 0 {
		return invalidField("target_commit_index", apperr.ViolationMinValue, "target_commit_index must be positive")
	}
	return nil
}

func buildForkTitle(source string) string {
	trimmed := strings.TrimSpace(source)
	if trimmed == "" {
		return ""
	}
	const prefix = "[fork] "
	if strings.HasPrefix(trimmed, prefix) {
		return truncateRunes(trimmed, domain.MaxConversationTitleRunes)
	}
	return truncateRunes(prefix+trimmed, domain.MaxConversationTitleRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

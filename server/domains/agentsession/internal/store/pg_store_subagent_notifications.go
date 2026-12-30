package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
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

const maxSubagentSummaryBytes = 2000

// SubagentNotificationRelayTrigger enqueues a transactional relay job inside the committing primary PG
// transaction whenever a durable child-to-parent notification is recorded.
type SubagentNotificationRelayTrigger func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, parentSessionID public.SessionID, sourceEventID string) error

// SubagentNotificationCursor identifies a keyset position on idx_agent_session_subagent_notifications_created.
type SubagentNotificationCursor struct {
	CreatedAt       time.Time
	TenantID        uuid.UUID
	ParentSessionID public.SessionID
	SourceEventID   string
}

// PendingSubagentNotificationRef holds metadata-only identity of an undelivered notification
// discovered under role_system_ro (never reading payload).
type PendingSubagentNotificationRef struct {
	TenantID        uuid.UUID
	ParentSessionID public.SessionID
	ChildSessionID  public.SessionID
	SourceEventID   string
	Kind            domain.SubagentNotificationKind
	CreatedAt       time.Time
}

// ScanPendingSubagentNotificationsParams configures a bounded cross-tenant sweep under role_system_ro.
type ScanPendingSubagentNotificationsParams struct {
	Cutoff time.Time
	After  *SubagentNotificationCursor
	Limit  int32
}

// InsertSubagentNotification durably records one child-to-parent notification idempotently inside tx
// and invokes the configured transactional relay trigger when a new row is inserted.
func (s *Store) InsertSubagentNotification(ctx context.Context, tx db.Tx, notif domain.SubagentNotification) (bool, error) {
	if notif.TenantID == uuid.Nil() {
		return false, invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	if notif.ParentSessionID.IsZero() || notif.ChildSessionID.IsZero() {
		return false, invalidField("parent_session_id", apperr.ViolationRequired, "parent and child session IDs are required")
	}
	if notif.ParentSessionID == notif.ChildSessionID {
		return false, invalidField("parent_session_id", apperr.ViolationConflict, "parent and child session IDs must differ")
	}
	if !notif.Kind.IsValid() {
		return false, invalidField("kind", apperr.ViolationInvalidEnum, "invalid subagent notification kind")
	}
	if strings.TrimSpace(notif.SourceEventID) == "" || len(notif.SourceEventID) > 256 || strings.ContainsRune(notif.SourceEventID, 0) {
		return false, invalidField("source_event_id", apperr.ViolationInvalidFormat, "invalid subagent notification source_event_id")
	}
	payload, err := domain.NormalizeEventPayload(notif.Payload)
	if err != nil {
		return false, invalidField("payload", apperr.ViolationInvalidFormat, "payload must be valid JSON object")
	}
	now := resolveTimestamp(notif.CreatedAt)
	rows, err := s.q.InsertSubagentNotification(ctx, raw.UnwrapTx(tx), sqlcgen.InsertSubagentNotificationParams{
		TenantID:        notif.TenantID,
		ParentSessionID: notif.ParentSessionID.UUID(),
		ChildSessionID:  notif.ChildSessionID.UUID(),
		SourceEventID:   notif.SourceEventID,
		Kind:            string(notif.Kind),
		Payload:         payload,
		Now:             now,
	})
	if err != nil {
		return false, wrapStoreErr(ctx, err, "failed to insert subagent notification")
	}
	if rows > 0 {
		if err := s.triggerSubagentNotificationTx(ctx, tx, notif.TenantID, notif.ParentSessionID, notif.SourceEventID); err != nil {
			return false, err
		}
	}
	return rows > 0, nil
}

// GetSubagentNotification loads one tenant-scoped subagent notification.
func (s *Store) GetSubagentNotification(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	parentSessionID public.SessionID,
	sourceEventID string,
) (domain.SubagentNotification, bool, error) {
	if err := validateTenantAndSession(tenantID, parentSessionID); err != nil {
		return domain.SubagentNotification{}, false, err
	}
	row, err := s.q.GetSubagentNotification(ctx, raw.UnwrapReader(r), sqlcgen.GetSubagentNotificationParams{
		TenantID:        tenantID,
		ParentSessionID: parentSessionID.UUID(),
		SourceEventID:   sourceEventID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.SubagentNotification{}, false, nil
	}
	if err != nil {
		return domain.SubagentNotification{}, false, wrapStoreErr(ctx, err, "failed to load subagent notification")
	}
	return subagentNotificationFromModel(row), true, nil
}

// DeleteSubagentNotification removes one delivered or obsolete subagent notification inside tx.
func (s *Store) DeleteSubagentNotification(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	parentSessionID public.SessionID,
	sourceEventID string,
) error {
	if err := validateTenantAndSession(tenantID, parentSessionID); err != nil {
		return err
	}
	_, err := s.q.DeleteSubagentNotification(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteSubagentNotificationParams{
		TenantID:        tenantID,
		ParentSessionID: parentSessionID.UUID(),
		SourceEventID:   sourceEventID,
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to delete subagent notification")
	}
	return nil
}

// ScanPendingSubagentNotifications reads one bounded keyset page of pending notification refs
// via WithinSystemRead under role_system_ro without touching payload.
func (s *Store) ScanPendingSubagentNotifications(
	ctx context.Context,
	r db.GlobalReader,
	params ScanPendingSubagentNotificationsParams,
) ([]PendingSubagentNotificationRef, *SubagentNotificationCursor, error) {
	limit, err := normalizeAwaitScanLimit(params.Limit)
	if err != nil {
		return nil, nil, err
	}
	cutoff := resolveTimestamp(params.Cutoff)
	conn := raw.UnwrapActiveGlobalTx(r)
	if params.After == nil {
		rows, queryErr := s.q.ListPendingSubagentNotificationsFirst(ctx, conn, sqlcgen.ListPendingSubagentNotificationsFirstParams{
			Cutoff:    cutoff,
			PageLimit: limit + 1,
		})
		return pendingSubagentNotificationPage(ctx, rows, limit, queryErr)
	}
	after := params.After
	if after.CreatedAt.IsZero() || after.TenantID == uuid.Nil() || after.ParentSessionID.IsZero() || after.SourceEventID == "" {
		return nil, nil, invalidField("after", apperr.ViolationInvalidFormat, "subagent notification cursor requires created_at, tenant_id, parent_session_id, and source_event_id")
	}
	rows, err := s.q.ListPendingSubagentNotificationsAfter(ctx, conn, sqlcgen.ListPendingSubagentNotificationsAfterParams{
		Cutoff:               cutoff,
		AfterCreatedAt:       after.CreatedAt.UTC(),
		AfterTenantID:        after.TenantID,
		AfterParentSessionID: after.ParentSessionID.UUID(),
		AfterSourceEventID:   after.SourceEventID,
		PageLimit:            limit + 1,
	})
	return pendingSubagentNotificationPage(ctx, rows, limit, err)
}

// HasPendingSubagentNotifications reports whether any undelivered subagent notifications exist.
func (s *Store) HasPendingSubagentNotifications(ctx context.Context, r db.GlobalReader) (bool, error) {
	has, err := s.q.HasPendingSubagentNotifications(ctx, raw.UnwrapActiveGlobalTx(r))
	if err != nil {
		return false, wrapStoreErr(ctx, err, "failed to check pending subagent notifications")
	}
	return has, nil
}

func (s *Store) triggerSubagentNotificationTx(ctx context.Context, tx db.Tx, tenantID uuid.UUID, parentSessionID public.SessionID, sourceEventID string) error {
	if s == nil || s.subagentNotificationTrigger == nil {
		return nil
	}
	return s.subagentNotificationTrigger(ctx, tx, tenantID, parentSessionID, sourceEventID)
}

func (s *Store) finalizeClosedCompletionTx(
	ctx context.Context,
	tx db.Tx,
	session domain.Session,
	terminal domain.CommitRecord,
	batchRecords []domain.CommitRecord,
	loadedHierarchy bool,
	now time.Time,
) error {
	if loadedHierarchy && (session.ParentSessionID == nil || session.ParentSessionID.IsZero()) {
		return nil
	}
	if !loadedHierarchy {
		var err error
		session, err = s.GetSession(ctx, tx, session.TenantID, session.ID)
		if err != nil || session.ParentSessionID == nil || session.ParentSessionID.IsZero() {
			return err
		}
	}
	records := batchRecords
	if len(records) == 0 {
		var err error
		records, err = s.GetCommitExact(ctx, tx, GetCommitExactParams{
			TenantID:    session.TenantID,
			SessionID:   session.ID,
			CommitIndex: terminal.CommitIndex,
		})
		if err != nil {
			return err
		}
	}
	notif, ok, err := buildSubagentCompletedNotification(session, terminal, records, now)
	if err != nil || !ok {
		return err
	}
	_, err = s.InsertSubagentNotification(ctx, tx, notif)
	return err
}

func buildSubagentCompletedNotification(
	session domain.Session,
	terminal domain.CommitRecord,
	records []domain.CommitRecord,
	now time.Time,
) (domain.SubagentNotification, bool, error) {
	outcome, failureMsg, ok := classifySubagentTerminalOutcome(terminal.Payload)
	if !ok {
		return domain.SubagentNotification{}, false, nil
	}
	var completionEventID string
	if ev, evErr := eventbuspub.SessionCompleted(session.ID); evErr == nil {
		completionEventID = ev.String()
	}
	completionSourceID := formatCompletionSourceID(session.ID, session.RevertClock, terminal.ID)
	notifSourceID, ok := SubagentNotificationSourceIDFromCompletion(completionSourceID)
	if !ok {
		return domain.SubagentNotification{}, false, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid completion source identity")
	}
	meta, err := domain.MarshalCompletionOccurrenceMeta(domain.CompletionOccurrenceMeta{
		CompletionSourceID:  completionSourceID,
		RevertClock:         session.RevertClock,
		TerminalCommitIndex: terminal.CommitIndex,
	})
	if err != nil {
		return domain.SubagentNotification{}, false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "marshal subagent completion metadata")
	}
	payload := domain.SubagentCompletedPayload{
		SubagentID:          session.ID,
		ChildConversationID: sessionConversationString(session),
		ChildName:           session.Title,
		Outcome:             outcome,
		CompletionEventID:   completionEventID,
		Summary:             extractSubagentCompletionSummary(records, outcome, failureMsg),
		Metadata:            meta,
	}
	_, rawPayload, err := domain.MarshalCommitPayload(payload)
	if err != nil {
		return domain.SubagentNotification{}, false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "marshal subagent completed notification")
	}
	return domain.SubagentNotification{
		TenantID:        session.TenantID,
		ParentSessionID: *session.ParentSessionID,
		ChildSessionID:  session.ID,
		SourceEventID:   notifSourceID,
		Kind:            domain.SubagentNotificationKindCompleted,
		Payload:         rawPayload,
		CreatedAt:       now,
	}, true, nil
}

func (s *Store) recordSubagentAskTx(
	ctx context.Context,
	tx db.Tx,
	session domain.Session,
	askID int64,
	rawForm jsontext.Value,
	now time.Time,
) error {
	if session.ParentSessionID == nil || session.ParentSessionID.IsZero() || askID <= 0 {
		return nil
	}
	payload := domain.SubagentAskPayload{
		SubagentID:          session.ID,
		ChildConversationID: sessionConversationString(session),
		ChildName:           session.Title,
		AskID:               askID,
		ExpectedEpoch:       session.RevertClock,
		Questions:           rawForm,
	}
	_, rawPayload, err := domain.MarshalCommitPayload(payload)
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "marshal subagent ask notification")
	}
	sourceID := fmt.Sprintf("subagent_ask:%s:%d:%d", session.ID.String(), session.RevertClock, askID)
	_, err = s.InsertSubagentNotification(ctx, tx, domain.SubagentNotification{
		TenantID:        session.TenantID,
		ParentSessionID: *session.ParentSessionID,
		ChildSessionID:  session.ID,
		SourceEventID:   sourceID,
		Kind:            domain.SubagentNotificationKindAsk,
		Payload:         rawPayload,
		CreatedAt:       now,
	})
	return err
}

// requeuePendingSubagentAsksTx re-emits parent ask notifications bound to the
// post-revert revision for surviving pending built-in steer-turn asks.
func (s *Store) requeuePendingSubagentAsksTx(ctx context.Context, tx db.Tx, session domain.Session, now time.Time) error {
	if session.ParentSessionID == nil || session.ParentSessionID.IsZero() {
		return nil
	}
	snap, err := s.AskSnapshot(ctx, tx, session)
	if err != nil {
		return err
	}
	for _, entry := range snap.Entries {
		if entry.Status != domain.AskUserStatusPending ||
			entry.Source != domain.AskUserSourceBuiltin ||
			entry.DeliveryMode != domain.AskUserDeliverySteerTurn {
			continue
		}
		if err := s.recordSubagentAskTx(ctx, tx, session, entry.AskID, entry.Questions, now); err != nil {
			return err
		}
	}
	return nil
}

func classifySubagentTerminalOutcome(payload domain.CommitPayload) (domain.CompletionOutcome, string, bool) {
	switch p := payload.(type) {
	case domain.CompletedSuccessPayload:
		return domain.CompletionOutcomeSuccess, "", true
	case domain.CompletedFailurePayload:
		msg := strings.TrimSpace(p.Message)
		if msg == "" {
			msg = string(p.AbortReason)
		}
		if msg == "" {
			msg = string(p.Kind)
		}
		return domain.CompletionOutcomeFailure, msg, true
	default:
		return "", "", false
	}
}

func sessionConversationString(session domain.Session) string {
	if session.ConversationID == uuid.Nil() {
		return ""
	}
	return session.ConversationID.String()
}

func extractSubagentCompletionSummary(records []domain.CommitRecord, outcome domain.CompletionOutcome, fallbackFailure string) string {
	if outcome == domain.CompletionOutcomeSuccess {
		var parts []string
		for _, rec := range records {
			if final, ok := rec.Payload.(domain.AssistantFinalPayload); ok {
				for _, part := range final.Parts {
					if part.Type == domain.MessagePartTypeText && strings.TrimSpace(part.Text) != "" {
						parts = append(parts, strings.TrimSpace(part.Text))
					}
				}
			}
		}
		return truncateSubagentSummary(strings.Join(parts, "\n"))
	}
	for _, rec := range records {
		if notice, ok := rec.Payload.(domain.FailureNoticePayload); ok && strings.TrimSpace(notice.Message) != "" {
			return truncateSubagentSummary(strings.TrimSpace(notice.Message))
		}
	}
	return truncateSubagentSummary(fallbackFailure)
}

func truncateSubagentSummary(s string) string {
	if len(s) <= maxSubagentSummaryBytes {
		return s
	}
	n := maxSubagentSummaryBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n]) + "…"
}

func subagentNotificationFromModel(row sqlcgen.AgentSessionSubagentNotification) domain.SubagentNotification {
	return domain.SubagentNotification{
		TenantID:        row.TenantID,
		ParentSessionID: public.SessionIDFromUUID(row.ParentSessionID),
		ChildSessionID:  public.SessionIDFromUUID(row.ChildSessionID),
		SourceEventID:   row.SourceEventID,
		Kind:            domain.SubagentNotificationKind(row.Kind),
		Payload:         jsontext.Value(slices.Clone(row.Payload)),
		CreatedAt:       row.CreatedAt.UTC(),
	}
}

func pendingSubagentNotificationPage[R sqlcgen.ListPendingSubagentNotificationsFirstRow | sqlcgen.ListPendingSubagentNotificationsAfterRow](
	ctx context.Context, rows []R, limit int32, err error,
) ([]PendingSubagentNotificationRef, *SubagentNotificationCursor, error) {
	if err != nil {
		return nil, nil, wrapStoreErr(ctx, err, "failed to scan pending subagent notifications")
	}
	out := make([]PendingSubagentNotificationRef, min(len(rows), int(limit)))
	for i := range out {
		row := sqlcgen.ListPendingSubagentNotificationsFirstRow(rows[i])
		out[i] = PendingSubagentNotificationRef{
			TenantID:        row.TenantID,
			ParentSessionID: public.SessionIDFromUUID(row.ParentSessionID),
			ChildSessionID:  public.SessionIDFromUUID(row.ChildSessionID),
			SourceEventID:   row.SourceEventID,
			Kind:            domain.SubagentNotificationKind(row.Kind),
			CreatedAt:       row.CreatedAt.UTC(),
		}
	}
	var next *SubagentNotificationCursor
	if len(rows) > len(out) {
		last := out[len(out)-1]
		next = &SubagentNotificationCursor{
			CreatedAt:       last.CreatedAt,
			TenantID:        last.TenantID,
			ParentSessionID: last.ParentSessionID,
			SourceEventID:   last.SourceEventID,
		}
	}
	return out, next, nil
}

package sessionoperator

import (
	"context"
	"slices"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	historyPageSize = 32
	phaseFailed     = "failed"
)

// GetConversation reads only the authenticated customer's derived session.
func (s *Operator) GetConversation(ctx context.Context, tenantID, actorID uuid.UUID, req op.ConversationRequest) (op.Conversation, error) {
	id, err := authorizedSessionID(ctx, tenantID, actorID, req.ConversationID)
	if err != nil {
		return op.Conversation{}, err
	}
	if err = validate(req); err != nil {
		return op.Conversation{}, err
	}
	if err = s.requireStorage(); err != nil {
		return op.Conversation{}, err
	}

	o := observer{svc: s, tenant: tenantID, actor: actorID}
	return o.conversation(ctx, store.TurnKey{TenantID: tenantID, SessionID: id}, req, true)
}

func validate(req op.ConversationRequest) error {
	// Only user inputs have bare UUID source keys. Controls and internal
	// deliveries use separate, prefixed namespaces.
	for _, id := range req.CheckMessageIDs {
		if id == "" || turnview.CustomerMessageID(id) != id {
			return turncontrol.Invalid("check_message_ids", apperr.ViolationInvalidFormat, "expected canonical message UUIDs")
		}
	}
	switch {
	case req.ExpectedRevertClock == nil && (req.Before != nil || req.KnownHeadCommitIndex != nil):
		return turncontrol.Invalid("expected_revert_clock", apperr.ViolationRequired, "paging and conditional refresh require a history revision")
	case req.ExpectedRevertClock != nil && *req.ExpectedRevertClock < 0:
		return turncontrol.Invalid("expected_revert_clock", apperr.ViolationMinValue, "revert clock must be non-negative")
	case req.KnownHeadCommitIndex != nil && req.Before != nil:
		return turncontrol.Invalid("known_head_commit_index", apperr.ViolationConflict, "only the latest window supports conditional refresh")
	case req.KnownHeadCommitIndex != nil && *req.KnownHeadCommitIndex < 0:
		return turncontrol.Invalid("known_head_commit_index", apperr.ViolationMinValue, "head must be non-negative")
	default:
		return nil
	}
}

func (s *Operator) pendingAsks(ctx context.Context, r db.Reader, session domain.Session) ([]op.PendingAsk, error) {
	snapshot, err := s.store.AskSnapshot(ctx, r, session)
	if err != nil {
		return nil, err
	}
	var forms []op.PendingAsk
	for i := range snapshot.Entries {
		if form, formErr := snapshot.Entries[i].PendingForm(); formErr == nil {
			forms = append(forms, form)
		}
	}
	return forms, nil
}

func (s *Operator) readPage(ctx context.Context, r db.Reader, session domain.Session, req op.ConversationRequest, calls []domain.PendingToolCall) (op.Conversation, error) {
	recorded, err := s.store.RecordedSourceIDs(ctx, r, session.TenantID, session.ID, req.CheckMessageIDs)
	if err != nil {
		return op.Conversation{}, err
	}
	page := op.Conversation{RecordedMessageIDs: recorded}
	if req.Before == nil {
		page.PendingAsks, err = s.pendingAsks(ctx, r, session)
		if err != nil {
			return op.Conversation{}, err
		}
	}
	if req.KnownHeadCommitIndex != nil && *req.KnownHeadCommitIndex == session.HeadCommitIndex {
		page.Unchanged = true
		return page, nil
	}

	index, err := s.store.ListTopLevelIndex(ctx, r, store.ListTopLevelIndexParams{
		TenantID: session.TenantID, SessionID: session.ID, Before: req.Before,
		ChatHistory: true, Limit: historyPageSize,
	})
	if err != nil {
		return op.Conversation{}, err
	}
	addAnchors(&page, index)
	if req.Before != nil {
		return page, nil
	}
	if tail := index.TrailingWork; tail.FirstPos != nil && tail.LastPos != nil {
		group := workGroup(tail)
		if req.IncludeOpenWork {
			// The open page and its summary must describe the same snapshot.
			open, readErr := s.readSegments(ctx, r, store.ListCommitsInPosSpanParams{
				TenantID: session.TenantID, SessionID: session.ID,
				FromPos: group.First, ToPos: group.Last, Limit: historyPageSize + 1,
			}, nil)
			if readErr != nil {
				return op.Conversation{}, readErr
			}
			group.OpenPage = &open
		}
		page.Items = append(page.Items, op.Item{Pos: group.First, Content: group})
	}
	if session.TurnOpen || len(calls) > 0 {
		for _, call := range calls {
			page.Items = append(page.Items, op.Item{Content: turnview.VisibleCall(call)})
		}
	}
	return page, nil
}

// GetChatWork reads only visible work categories and fences the span against reverts.
func (s *Operator) GetChatWork(ctx context.Context, tenantID, actorID uuid.UUID, req op.WorkRequest) (op.WorkPage, error) {
	id, err := authorizedSessionID(ctx, tenantID, actorID, req.ConversationID)
	if err != nil {
		return op.WorkPage{}, err
	}
	if req.First == nil {
		return op.WorkPage{}, turncontrol.Invalid("first", apperr.ViolationRequired, "first position is required")
	}
	if req.Last == nil {
		return op.WorkPage{}, turncontrol.Invalid("last", apperr.ViolationRequired, "last position is required")
	}
	if err = s.requireStorage(); err != nil {
		return op.WorkPage{}, err
	}
	if req.Before != nil && !req.Segmented {
		return op.WorkPage{}, turncontrol.Invalid("before", apperr.ViolationConflict, "before requires segmented work")
	}
	params := store.ListCommitsInPosSpanParams{
		TenantID: tenantID, SessionID: id, ExpectedRevertClock: &req.ExpectedRevertClock,
		FromPos: req.First, ToPos: req.Last, Limit: historyPageSize + 1,
	}
	var page op.WorkPage
	var records []domain.CommitRecord
	err = s.pool.WithinTenantRead(ctx, tenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		if req.Segmented {
			page, readErr = s.readSegments(ctx, r, params, req.Before)
		} else {
			records, readErr = s.store.ListChatWorkInPosSpan(ctx, r, params)
		}
		return readErr
	})
	if err != nil {
		return op.WorkPage{}, err
	}
	if len(records) > historyPageSize {
		page.NextFirst = new(records[historyPageSize].Pos())
		records = records[:historyPageSize]
	}
	for _, record := range records {
		content := workItemContent(record.Payload)
		if content == nil {
			continue
		}
		page.Items = append(page.Items, op.Item{Pos: new(record.Pos()), Content: content})
	}
	return page, nil
}

func (s *Operator) readSegments(ctx context.Context, r db.Reader, params store.ListCommitsInPosSpanParams, before *public.CommitPos) (op.WorkPage, error) {
	rows, err := s.store.ListChatWorkSegments(ctx, r, params, before)
	if err != nil {
		return op.WorkPage{}, err
	}
	page := op.WorkPage{Segmented: true}
	if len(rows) > historyPageSize {
		rows = rows[:historyPageSize]
		page.NextBefore = new(rows[len(rows)-1].Record.Pos())
	}
	for _, row := range slices.Backward(rows) {
		content := workItemContent(row.Record.Payload)
		if content == nil {
			continue
		}
		item := op.Item{Pos: new(row.Record.Pos()), Content: content}
		if row.PrecedingWork.FirstPos != nil {
			item.ProgressWork = new(workGroup(row.PrecedingWork))
		}
		page.Items = append(page.Items, item)
	}
	return page, nil
}

func workItemContent(payload domain.CommitPayload) op.ItemContent {
	switch p := payload.(type) {
	case domain.CompletedToolPayload:
		return op.Tool{
			InstanceID: p.Call.InstanceID, Name: p.Call.Name, ArgumentsJSON: string(p.Call.Arguments),
			ResultJSON: string(p.Result.Output), IsError: p.Result.IsError,
		}
	case domain.ProgressNotePayload:
		if p.SystemNotice == domain.NoticeSystem {
			return nil
		}
		return op.Progress(p.Message)
	case domain.ReasoningPayload:
		if strings.TrimSpace(p.VisibleText) == "" {
			return nil
		}
		return op.ReasoningText(p.VisibleText)
	case domain.ExecutionUpdatedPayload, domain.DynamicEventObservedPayload, domain.AwaitTimedOutPayload:
		return turnview.WorkEventContent(payload)
	default:
		return nil
	}
}

func workGroup(work store.WorkIntervalSummary) op.WorkGroup {
	return op.WorkGroup{
		First: work.FirstPos, Last: work.LastPos,
		ToolCount: work.WorkCount, ProgressCount: work.ProgressNoteCount,
		ReasoningCount: work.ReasoningCount, EventCount: work.EventCount,
	}
}

func addWork(c *op.Conversation, work store.WorkIntervalSummary) {
	if work.FirstPos != nil && work.LastPos != nil {
		c.Items = append(c.Items, op.Item{Pos: work.FirstPos, Content: workGroup(work)})
	}
}

func addAnchors(c *op.Conversation, index store.TopLevelIndexPage) {
	if index.HasMore {
		// The cursor belongs to the raw anchor, not its preceding work or visible text.
		c.NextBefore = new(index.Entries[0].Record.Pos())
	}
	for _, entry := range index.Entries {
		addWork(c, entry.PrecedingWork)
		record := entry.Record
		if content := turnview.AnchorContent(record); content != nil {
			c.Items = append(c.Items, op.Item{Pos: new(record.Pos()), Content: content})
		}
	}
}

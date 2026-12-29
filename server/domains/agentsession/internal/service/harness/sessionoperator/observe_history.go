package sessionoperator

import (
	"context"
	"maps"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func observedSettings(p domain.LlmSettingsSnapshotPayload) op.ObservedSettings {
	out := op.ObservedSettings{
		ProviderID: p.ProviderID, Protocol: p.Protocol, Model: p.Model,
		ReasoningEffort: p.ReasoningEffort, ThinkingBudgetTokens: p.ThinkingBudgetTokens, ServiceTier: p.ServiceTier,
	}
	if p.Cwd != nil {
		out.WorkspaceID = p.Cwd.EnvironmentID
		out.WorkingDirectory = p.Cwd.Path
	}
	if p.Protocol == llm.ProtocolACP && len(p.ACPConfigOverrides) > 0 {
		out.ACPConfigOverrides = maps.Clone(p.ACPConfigOverrides)
	}
	return out
}

func observedUsage(p domain.ProviderRequestLogPayload) *op.ObservedUsage {
	return &op.ObservedUsage{
		ProviderID: p.ProviderID, Protocol: p.Protocol, Model: p.Model,
		InputTokens: p.InputTokens, OutputTokens: p.OutputTokens, CachedTokens: p.CachedTokens,
		CacheCreationTokens: p.CacheCreationTokens, ReasoningTokens: p.ReasoningTokens,
		TotalTokens: p.TotalTokens, ContextWindowTokens: p.ContextWindowTokens,
		DurationMS: p.DurationMS, TTFTMS: p.TTFTMS, Retries: p.Retries,
	}
}

func observedTools(calls []domain.PendingToolCall) []op.ObservedTool {
	tools := make([]op.ObservedTool, 0, len(calls))
	for _, call := range calls {
		tools = append(tools, op.ObservedTool{
			InstanceID: call.InstanceID,
			Name:       call.Name,
			Title:      domain.ToolTitleFromArguments(call.Name, call.Arguments),
		})
	}
	return tools
}

func observeRecord(record domain.CommitRecord) *op.ObservedRecord {
	out := &op.ObservedRecord{Pos: record.Pos(), CommitType: op.HistoryKind(record.CommitType), CreatedAt: record.CreatedAt}
	content := turnview.AnchorContent(record)
	switch p := record.Payload.(type) {
	case domain.AssistantCommentaryPayload, domain.AssistantFinalPayload:
		if content == nil {
			// A provider signature alone is not an assistant message.
			return nil
		}
	case domain.UserMessagePayload:
		if message, ok := content.(op.UserMessage); ok {
			message.MessageID = turnview.CustomerMessageID(message.MessageID)
			content = message
		}
	case domain.LlmSettingsSnapshotPayload:
		out.Settings = new(observedSettings(p))
	case domain.ProviderRequestLogPayload:
		out.Usage = observedUsage(p)
	case domain.PendingToolsSnapshotPayload:
		out.Tools = observedTools(p.Calls)
	case domain.CompletedToolPayload:
		out.Tools = []op.ObservedTool{{
			InstanceID: p.Call.InstanceID,
			Name:       p.Call.Name,
			Title:      domain.ToolTitleFromArguments(p.Call.Name, p.Call.Arguments),
			IsError:    p.Result.IsError,
		}}
	case domain.ResumePayload:
		out.ResumeReason = op.ResumeReason(p.Reason)
	}
	if content != nil {
		out.Message = &op.Item{Pos: &out.Pos, Content: content}
	}
	return out
}

// History advances by stored groups, including groups with no visible records.
func (o *observer) History(ctx context.Context, q op.HistoryRange, fromEnd bool, pageSize int32) (op.HistoryPage, error) {
	id, err := authorizedSessionID(ctx, o.tenant, o.actor, q.ConversationID)
	if err != nil {
		return op.HistoryPage{}, err
	}
	return o.history(ctx, id, q, fromEnd, pageSize)
}

func (o *observer) history(ctx context.Context, id public.SessionID, q op.HistoryRange, fromEnd bool, pageSize int32) (op.HistoryPage, error) {
	size, err := pagination.ValidatePageSize(pageSize, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return op.HistoryPage{}, err
	}
	var page op.HistoryPage
	err = o.readRange(ctx, id, q, func(ctx context.Context, r db.Reader, session domain.Session, span store.CommitRange) error {
		records, next, readErr := o.svc.store.ListCommitPage(ctx, r, store.ListCommitsRangeParams{
			TenantID: o.tenant, SessionID: session.ID, Range: span, GroupLimit: size, FromEnd: fromEnd,
		})
		if readErr != nil {
			return readErr
		}
		page = op.HistoryPage{HistoryHead: historyHead(session)}
		if next != nil {
			page.Next = &op.HistoryRange{
				ConversationID: q.ConversationID, RevertClock: &session.RevertClock,
				After: next.AfterCommitIndex, UpTo: next.UpToCommitIndex, CommitTypes: slices.Clone(q.CommitTypes),
			}
		}
		for _, record := range records {
			if item := observeRecord(record); item != nil {
				page.Items = append(page.Items, *item)
			}
		}
		return nil
	})
	return page, err
}

// Count counts stored matching parts, without loading or disclosing payloads.
func (o *observer) Count(ctx context.Context, q op.HistoryRange) (op.HistoryHead, int64, error) {
	id, err := authorizedSessionID(ctx, o.tenant, o.actor, q.ConversationID)
	if err != nil {
		return op.HistoryHead{}, 0, err
	}
	return o.count(ctx, id, q)
}

func (o *observer) count(ctx context.Context, id public.SessionID, q op.HistoryRange) (op.HistoryHead, int64, error) {
	var head op.HistoryHead
	var count int64
	err := o.readRange(ctx, id, q, func(ctx context.Context, r db.Reader, session domain.Session, span store.CommitRange) error {
		head = historyHead(session)
		var readErr error
		count, readErr = o.svc.store.CountCommitsInRange(ctx, r, store.CountCommitsParams{
			TenantID: o.tenant, SessionID: session.ID, Range: span,
		})
		return readErr
	})
	return head, count, err
}

// Usage counts only the provider requests actually recorded in this range.
func (o *observer) Usage(ctx context.Context, q op.HistoryRange) (op.HistoryHead, op.ConversationUsage, error) {
	id, err := authorizedSessionID(ctx, o.tenant, o.actor, q.ConversationID)
	if err != nil {
		return op.HistoryHead{}, op.ConversationUsage{}, err
	}
	return o.usage(ctx, id, q)
}

func (o *observer) usage(ctx context.Context, id public.SessionID, q op.HistoryRange) (op.HistoryHead, op.ConversationUsage, error) {
	var head op.HistoryHead
	var usage store.ConversationUsage
	err := o.readRange(ctx, id, q, func(ctx context.Context, r db.Reader, session domain.Session, span store.CommitRange) error {
		head = historyHead(session)
		var readErr error
		usage, readErr = o.svc.store.SumConversationUsage(ctx, r, o.tenant, session.ID, span.AfterCommitIndex, *span.UpToCommitIndex)
		return readErr
	})
	return head, op.ConversationUsage(usage), err
}

// Index reads work bounds and counts without fetching intermediate payloads.
func (o *observer) Index(ctx context.Context, conversation string, expected *int64, before *public.CommitPos, pageSize int32) (op.IndexPage, error) {
	id, err := authorizedSessionID(ctx, o.tenant, o.actor, conversation)
	if err != nil {
		return op.IndexPage{}, err
	}
	return o.index(ctx, id, expected, before, pageSize)
}

func (o *observer) index(ctx context.Context, id public.SessionID, expected *int64, before *public.CommitPos, pageSize int32) (op.IndexPage, error) {
	if before != nil && expected == nil {
		return op.IndexPage{}, turncontrol.Invalid("expected_revert_clock", apperr.ViolationRequired, "paging requires a history revision")
	}
	size, err := pagination.ValidatePageSize(pageSize, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return op.IndexPage{}, err
	}
	var page op.IndexPage
	err = o.read(ctx, id, expected, func(ctx context.Context, r db.Reader, session domain.Session) error {
		if before != nil && before.CommitIndex > session.HeadCommitIndex {
			return turncontrol.Invalid("before", apperr.ViolationOutOfRange, "position outside conversation")
		}
		index, readErr := o.svc.store.ListTopLevelIndex(ctx, r, store.ListTopLevelIndexParams{
			TenantID: o.tenant, SessionID: id, Limit: size, Before: before,
		})
		if readErr != nil {
			return readErr
		}
		page = op.IndexPage{HistoryHead: historyHead(session), OpenPendingCount: index.OpenPendingCount}
		if index.HasMore {
			page.NextBefore = new(index.Entries[0].Record.Pos())
		}
		for _, entry := range index.Entries {
			addSpan(&page, entry.PrecedingWork)
			if anchor := observeRecord(entry.Record); anchor != nil {
				page.Items = append(page.Items, op.IndexItem{Anchor: anchor})
			}
		}
		addSpan(&page, index.TrailingWork)
		return nil
	})
	return page, err
}

func (o *observer) readRange(ctx context.Context, id public.SessionID, q op.HistoryRange, load func(context.Context, db.Reader, domain.Session, store.CommitRange) error) error {
	if q.After < 0 || q.UpTo != nil && *q.UpTo < q.After {
		return turncontrol.Invalid("range", apperr.ViolationOutOfRange, "expected 0 <= after_commit_index <= up_to_commit_index")
	}
	kinds := make([]domain.CommitType, len(q.CommitTypes))
	for i, kind := range q.CommitTypes {
		kinds[i] = domain.CommitType(kind)
		if !kinds[i].IsValid() {
			return turncontrol.Invalid("range.commit_types", apperr.ViolationInvalidEnum, "unrecognized commit type")
		}
	}
	return o.read(ctx, id, q.RevertClock, func(ctx context.Context, r db.Reader, session domain.Session) error {
		end := session.HeadCommitIndex
		if q.UpTo != nil {
			end = *q.UpTo
		}
		if q.After > end || end > session.HeadCommitIndex {
			return turncontrol.Invalid("range", apperr.ViolationOutOfRange, "range outside conversation")
		}
		return load(ctx, r, session, store.CommitRange{
			AfterCommitIndex: q.After, UpToCommitIndex: &end, CommitTypes: kinds,
		})
	})
}

func addSpan(page *op.IndexPage, work store.WorkIntervalSummary) {
	if work.FirstPos != nil && work.LastPos != nil {
		page.Items = append(page.Items, op.IndexItem{Work: &op.WorkSpan{
			First: work.FirstPos, Last: work.LastPos, WorkCount: work.WorkCount, ProgressCount: work.ProgressNoteCount,
		}})
	}
}

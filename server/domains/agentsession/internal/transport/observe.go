package transport

import (
	"context"
	"maps"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func (h *ChatHandler) registerObservation(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	sd := v1.File_memoh_agentsession_v1_observe_proto.Services().ByName("AgentObservationService")
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		agentsessionv1connect.RegisterAgentObservationServiceHandler(srv, h)
	})
}

func (h *ChatHandler) observer(ctx context.Context) (sessionoperator.Observer, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return h.svc.Observer(ctx, ac.TenantID, ac.ActorID)
}

// QuerySessionSQL never accepts a principal or a storage session ID.
func (h *ChatHandler) QuerySessionSQL(ctx context.Context, req *v1.QuerySessionSQLRequest) (*v1.QuerySessionSQLResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	data, err := o.SessionSQL(ctx, req.GetSchema(), req.GetQuery())
	if err != nil {
		return nil, err
	}
	return &v1.QuerySessionSQLResponse{ResultJson: data}, nil
}

// ListConversations returns only the current customer's directory entries.
func (h *ChatHandler) ListConversations(ctx context.Context, req *v1.ListConversationsRequest) (*v1.ListConversationsResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	page, err := o.ListConversationsByParent(ctx, req.GetPageSize(), req.GetPageToken(), req.GetIncludeArchived(), req.GetParentConversationId())
	if err != nil {
		return nil, err
	}
	resp := &v1.ListConversationsResponse{NextPageToken: page.NextPageToken, PrevPageToken: page.PrevPageToken}
	for _, row := range page.Items {
		summary := &v1.ConversationSummary{
			ConversationId: row.ConversationID, Preview: row.Preview,
			CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt),
			TurnClock: row.TurnClock, TurnOpen: row.TurnOpen, Waiting: row.Waiting,
			Title:                row.Title,
			SessionType:          row.SessionType,
			ParentConversationId: row.ParentConversationID,
			RootConversationId:   row.RootConversationID,
			ChildCount:           row.ChildCount,
			ActiveChildCount:     row.ActiveChildCount,
			LatestOutcome:        toChatOutcome(row.LatestOutcome),
			HasPendingAsk:        row.HasPendingAsk,
		}
		if row.ArchivedAt != nil {
			summary.ArchivedAt = timestamppb.New(*row.ArchivedAt)
		}
		resp.Items = append(resp.Items, summary)
	}
	return resp, nil
}

// GetConversationState reads the same view as the initial Observe frame.
func (h *ChatHandler) GetConversationState(ctx context.Context, req *v1.GetConversationStateRequest) (*v1.GetConversationStateResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetCommandKind() != "" || req.GetCommandId() != "" || req.CommandRevertClock != nil {
		receipt, readErr := o.ControlResult(ctx, req.GetConversationId(), req.GetCommandKind(), req.GetCommandId(), req.CommandRevertClock)
		if readErr != nil {
			return nil, readErr
		}
		return &v1.GetConversationStateResponse{Receipt: toControlReceipt(&receipt)}, nil
	}
	view, err := o.State(ctx, req.GetConversationId())
	if err != nil {
		return nil, err
	}
	return &v1.GetConversationStateResponse{State: toConversationState(view)}, nil
}

// GetConversationIndex interleaves folded work with chronological anchors.
func (h *ChatHandler) GetConversationIndex(ctx context.Context, req *v1.GetConversationIndexRequest) (*v1.GetConversationIndexResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	page, err := o.Index(ctx, req.GetConversationId(), req.ExpectedRevertClock, fromChatPosition(req.GetBefore()), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	resp := &v1.GetConversationIndexResponse{
		RevertClock: page.RevertClock, HeadCommitIndex: page.HeadCommitIndex,
		NextBefore: toChatPosition(page.NextBefore), OpenPendingCount: page.OpenPendingCount,
	}
	for _, item := range page.Items {
		row := &v1.ConversationIndexItem{}
		if work := item.Work; work != nil {
			row.Item = &v1.ConversationIndexItem_Work{Work: &v1.ConversationWorkSpan{
				First: toChatPosition(work.First), Last: toChatPosition(work.Last),
				WorkCount: work.WorkCount, ProgressCount: work.ProgressCount,
			}}
		} else {
			anchor, err := toObservedRecord(*item.Anchor)
			if err != nil {
				return nil, err
			}
			row.Item = &v1.ConversationIndexItem_Anchor{Anchor: anchor}
		}
		resp.Items = append(resp.Items, row)
	}
	return resp, nil
}

// GetConversationHistory returns whole matching commit groups in either direction.
func (h *ChatHandler) GetConversationHistory(ctx context.Context, req *v1.GetConversationHistoryRequest) (*v1.GetConversationHistoryResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	page, err := o.History(ctx, fromConversationRange(req.GetRange()), req.GetFromEnd(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	resp := &v1.GetConversationHistoryResponse{RevertClock: page.RevertClock, HeadCommitIndex: page.HeadCommitIndex}
	for _, item := range page.Items {
		record, err := toObservedRecord(item)
		if err != nil {
			return nil, err
		}
		resp.Items = append(resp.Items, record)
	}
	if next := page.Next; next != nil {
		resp.Next = &v1.ConversationRange{
			ConversationId: next.ConversationID, ExpectedRevertClock: next.RevertClock,
			AfterCommitIndex: next.After, UpToCommitIndex: next.UpTo, CommitTypes: req.GetRange().GetCommitTypes(),
		}
	}
	return resp, nil
}

func fromConversationRange(span *v1.ConversationRange) sessionoperator.HistoryRange {
	if span == nil {
		return sessionoperator.HistoryRange{}
	}
	q := sessionoperator.HistoryRange{
		ConversationID: span.GetConversationId(), RevertClock: span.ExpectedRevertClock,
		After: span.GetAfterCommitIndex(), UpTo: span.UpToCommitIndex,
	}
	for _, kind := range span.GetCommitTypes() {
		q.CommitTypes = append(q.CommitTypes, sessionoperator.HistoryKind(kind))
	}
	return q
}

// CountConversationHistory counts matching persisted parts, not rendered messages.
func (h *ChatHandler) CountConversationHistory(ctx context.Context, req *v1.CountConversationHistoryRequest) (*v1.CountConversationHistoryResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	head, count, err := o.Count(ctx, fromConversationRange(req.GetRange()))
	if err != nil {
		return nil, err
	}
	return &v1.CountConversationHistoryResponse{
		RevertClock: head.RevertClock, HeadCommitIndex: head.HeadCommitIndex, Count: count,
	}, nil
}

// GetConversationUsage sums the reported counters at the requested revision.
func (h *ChatHandler) GetConversationUsage(ctx context.Context, req *v1.GetConversationUsageRequest) (*v1.GetConversationUsageResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	head, usage, err := o.Usage(ctx, sessionoperator.HistoryRange{
		ConversationID: req.GetConversationId(), RevertClock: req.ExpectedRevertClock,
		After: req.GetAfterCommitIndex(), UpTo: req.UpToCommitIndex,
	})
	if err != nil {
		return nil, err
	}
	return &v1.GetConversationUsageResponse{
		RevertClock: head.RevertClock, HeadCommitIndex: head.HeadCommitIndex,
		RequestCount: usage.RequestCount, InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
		CachedTokens: usage.CachedTokens, CacheCreationTokens: usage.CacheCreationTokens,
		ReasoningTokens: usage.ReasoningTokens, TotalTokens: usage.TotalTokens,
	}, nil
}

func toControlReceipt(r *sessionoperator.ControlReceipt) *v1.ControlReceipt {
	if r == nil {
		return nil
	}
	return &v1.ControlReceipt{
		CommandId: r.CommandID, Kind: r.Kind, Status: r.Status, RevertClock: r.RevertClock,
		CommitIndex: r.CommitIndex, Compacted: r.Compacted, Blocked: r.Blocked, RejectionCode: r.RejectionCode,
		ProviderId: r.ProviderID, Model: r.Model, Protocol: r.Protocol, ReasoningEffort: r.ReasoningEffort, ServiceTier: r.ServiceTier,
		ResultingRevertClock: r.ResultingRevertClock, ResumeCommandId: r.ResumeCommandID, ResumeStatus: r.ResumeStatus, ResumeErrorCode: r.ResumeErrorCode,
	}
}

// AwaitEvent never takes a tenant, actor or execution credential from the request.
func (h *ChatHandler) AwaitEvent(ctx context.Context, req *v1.AwaitEventRequest) (*v1.AwaitEventResponse, error) {
	o, err := h.observer(ctx)
	if err != nil {
		return nil, err
	}
	result, err := o.AwaitEvent(ctx, req.GetConversationId(), req.GetEvents(), req.TimeoutSeconds)
	if err != nil {
		return nil, err
	}
	response := &v1.AwaitEventResponse{Status: result.Status, EventId: result.EventID}
	if result.OccurredAt != nil {
		response.OccurredAt = timestamppb.New(*result.OccurredAt)
	}
	return response, nil
}

func toConversationState(view sessionoperator.Observation) *v1.ConversationState {
	out := &v1.ConversationState{
		ConversationId: view.ConversationID, Initialized: view.Initialized,
		RevertClock: view.RevertClock, HeadCommitIndex: view.HeadCommitIndex,
		TurnClock: view.TurnClock, TurnOpen: view.TurnOpen, CanAppend: view.CanAppend,
		CurrentTurnStoppedEventId: view.TurnEvents.Current,
		LastTurnStoppedEventId:    view.TurnEvents.Last,
		NextTurnStoppedEventId:    view.TurnEvents.Next,
		CompletionEventId:         view.TurnEvents.Completion,
		Stage:                     string(view.Stage), Phase: view.Phase, ActiveMessageId: view.ActiveMessageID,
		ErrorCode: view.ErrorCode, FailureNotice: view.FailureNotice,
		Outcome: toChatOutcome(view.Outcome), PendingTools: toObservedTools(view.Tools),
		ResumeReason: string(view.ResumeReason), LatestUsage: toObservedUsage(view.LatestUsage),
		SessionType:          view.SessionType,
		ParentConversationId: view.ParentConversationID,
		RootConversationId:   view.RootConversationID,
		Title:                view.Title,
	}
	if !view.Settings.IsZero() {
		out.Settings = toObservedSettings(view.Settings)
	}
	for _, message := range view.Pending {
		out.Pending = append(out.Pending, toChatUserMessage(message))
	}
	return out
}

func toObservedRecord(item sessionoperator.ObservedRecord) (*v1.ConversationRecord, error) {
	out := &v1.ConversationRecord{
		Pos: toChatPosition(&item.Pos), CommitType: string(item.CommitType), CreatedAt: timestamppb.New(item.CreatedAt),
		Usage: toObservedUsage(item.Usage), Tools: toObservedTools(item.Tools),
		ResumeReason: string(item.ResumeReason),
	}
	if item.Message != nil {
		rows, err := toChatItems([]sessionoperator.Item{*item.Message})
		if err != nil {
			return nil, err
		}
		out.Message = rows[0]
	}
	if item.Settings != nil {
		out.Settings = toObservedSettings(*item.Settings)
	}
	return out, nil
}

func toObservedTools(tools []sessionoperator.ObservedTool) []*v1.ObservedTool {
	items := make([]*v1.ObservedTool, 0, len(tools))
	for _, tool := range tools {
		items = append(items, &v1.ObservedTool{
			InstanceId: tool.InstanceID,
			Name:       tool.Name,
			Title:      tool.Title,
			IsError:    tool.IsError,
		})
	}
	return items
}

func toObservedSettings(p sessionoperator.ObservedSettings) *v1.ObservedSettings {
	out := &v1.ObservedSettings{
		Protocol: string(p.Protocol), Model: p.Model,
		ReasoningEffort: string(p.ReasoningEffort), ThinkingBudgetTokens: int64(p.ThinkingBudgetTokens),
		ServiceTier: string(p.ServiceTier),
		WorkspaceId: p.WorkspaceID, WorkingDirectory: p.WorkingDirectory,
		AcpConfigOverrides: maps.Clone(p.ACPConfigOverrides),
	}
	if !p.ProviderID.IsZero() {
		out.ProviderId = p.ProviderID.String()
	}
	return out
}

func toObservedUsage(p *sessionoperator.ObservedUsage) *v1.ObservedUsage {
	if p == nil {
		return nil
	}
	out := &v1.ObservedUsage{
		Protocol: string(p.Protocol), Model: p.Model,
		InputTokens: p.InputTokens, OutputTokens: p.OutputTokens, CachedTokens: p.CachedTokens,
		CacheCreationTokens: p.CacheCreationTokens, ReasoningTokens: p.ReasoningTokens,
		TotalTokens: p.TotalTokens, ContextWindowTokens: p.ContextWindowTokens,
		DurationMs: p.DurationMS, TtftMs: p.TTFTMS, Retries: p.Retries,
	}
	if !p.ProviderID.IsZero() {
		out.ProviderId = p.ProviderID.String()
	}
	return out
}

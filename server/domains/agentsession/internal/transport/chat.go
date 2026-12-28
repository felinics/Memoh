package transport

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// ChatHandler serves the current customer's conversations.
type ChatHandler struct {
	svc sessionoperator.Service
}

// NewChatHandler binds chat RPCs to the tenant-scoped service.
func NewChatHandler(svc sessionoperator.Service) *ChatHandler {
	return &ChatHandler{svc: svc}
}

// RegisterPublic mounts AgentChatService with the customer authorization and error interceptors.
func (h *ChatHandler) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	sd := agentsessionv1.File_memoh_agentsession_v1_chat_proto.Services().ByName("AgentChatService")
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		agentsessionv1connect.RegisterAgentChatServiceHandler(srv, h)
	})
	h.registerObservation(reg, router)
}

func chatActor(ctx context.Context) (authctx.AuthContext, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return authctx.AuthContext{}, err
	}
	if ac.Plane != authctx.PlaneCustomer || !ac.IsCustomerActor() {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "customer session required")
	}
	if err := authctx.AuthorizeTenant(ctx, false, public.PermChatUse); err != nil {
		return authctx.AuthContext{}, err
	}
	return ac, nil
}

// WatchTurn observes the original submission without resubmitting it.
func (h *ChatHandler) WatchTurn(
	ctx context.Context,
	req *agentsessionv1.WatchTurnRequest,
	stream agentsessionv1connect.AgentChatServiceWatchTurnServerStream,
) error {
	ac, err := chatActor(ctx)
	if err != nil {
		return err
	}
	setNoStore(ctx)
	emit := func(event sessionoperator.Event) error {
		resp, convErr := toWatchTurnEvent(event)
		if convErr != nil {
			return convErr
		}
		return stream.Send(resp)
	}
	result, err := h.svc.WatchTurn(ctx, ac.TenantID, ac.ActorID, req.GetConversationId(), req.GetMessageId(), req.GetAfterOffset(), emit)
	if err != nil {
		return err
	}
	clock := result.CompletedTurnClock
	if clock == nil {
		return stream.Send(&agentsessionv1.WatchTurnResponse{
			Event: &agentsessionv1.WatchTurnResponse_ControlApplied{ControlApplied: &agentsessionv1.ControlApplied{}},
		})
	}
	if *clock <= 0 {
		return apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "invalid completed turn clock")
	}
	return stream.Send(&agentsessionv1.WatchTurnResponse{
		Event: &agentsessionv1.WatchTurnResponse_CompletedTurnClock{CompletedTurnClock: *clock},
	})
}

func toWatchTurnEvent(event sessionoperator.Event) (*agentsessionv1.WatchTurnResponse, error) {
	resp := &agentsessionv1.WatchTurnResponse{RequestIndex: event.RequestIndex, Offset: event.Offset}
	switch content := event.Content.(type) {
	case sessionoperator.FailureNotice:
		resp.Event = &agentsessionv1.WatchTurnResponse_FailureNotice{FailureNotice: string(content)}
	case sessionoperator.TextDelta:
		resp.RequestBaseCommitIndex = content.RequestBaseCommitIndex
		resp.OutputIndex = int64(content.OutputIndex)
		resp.Event = &agentsessionv1.WatchTurnResponse_TextDelta{TextDelta: content.Text}
	case sessionoperator.ReasoningDelta:
		resp.RequestBaseCommitIndex = content.RequestBaseCommitIndex
		resp.OutputIndex = int64(content.OutputIndex)
		resp.Event = &agentsessionv1.WatchTurnResponse_ReasoningDelta{ReasoningDelta: content.Text}
	case sessionoperator.RequestCommitted:
		resp.Event = &agentsessionv1.WatchTurnResponse_RequestCommitIndex{RequestCommitIndex: event.CommitIndex}
	case sessionoperator.Tool:
		resp.ToolCommitIndex = event.CommitIndex
		resp.Event = &agentsessionv1.WatchTurnResponse_Tool{Tool: toChatTool(content)}
	default:
		return nil, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected chat stream content")
	}
	return resp, nil
}

// StopTurn accepts a stop reason, not a completion acknowledgement.
func (h *ChatHandler) StopTurn(
	ctx context.Context,
	req *agentsessionv1.StopTurnRequest,
) (*agentsessionv1.StopTurnResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	hasMessage := req.GetMessageId() != ""
	hasTarget := req.GetTargetTurn() != nil
	if hasMessage && hasTarget {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid stop request", "target_turn", apperr.ViolationConflict, "specify either message_id or target_turn, not both")
	}
	if !hasMessage && !hasTarget {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid stop request", "message_id", apperr.ViolationRequired, "specify either message_id or target_turn")
	}
	if hasTarget {
		target := sessionoperator.TurnTarget{
			RevertClock: req.GetTargetTurn().GetRevertClock(),
			TurnClock:   req.GetTargetTurn().GetTurnClock(),
		}
		if err := h.svc.StopTurnTarget(ctx, ac.TenantID, ac.ActorID, req.GetConversationId(), target, req.FailureMessage); err != nil {
			return nil, err
		}
		return &agentsessionv1.StopTurnResponse{}, nil
	}
	if err := h.svc.StopTurn(ctx, ac.TenantID, ac.ActorID, req.GetConversationId(), req.GetMessageId(), req.FailureMessage); err != nil {
		return nil, err
	}
	return &agentsessionv1.StopTurnResponse{}, nil
}

// SubmitControl acknowledges admission, not execution.
func (h *ChatHandler) SubmitControl(
	ctx context.Context,
	req *agentsessionv1.SubmitControlRequest,
) (*agentsessionv1.SubmitControlResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	cmd, err := chatCommand(req)
	if err != nil {
		return nil, err
	}
	admission, err := h.svc.SubmitControl(ctx, sessionoperator.Submission{
		TenantID: ac.TenantID, ActorID: ac.ActorID,
		ConversationID: req.GetConversationId(), MessageID: req.GetMessageId(),
		ExpectedTurnClock: req.GetExpectedTurnClock(), Action: cmd,
	})
	if err == nil {
		return &agentsessionv1.SubmitControlResponse{
			ConversationId: admission.ConversationID, MessageId: admission.MessageID,
		}, nil
	}
	if admission.MessageID == "" || admission.ConversationID == "" {
		return nil, err
	}
	// A unary error has no response body. Keep the admission on the error
	// without presenting a failed dispatch as successful execution.
	failure, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		kind := apperr.KindInternal
		if errors.Is(err, context.DeadlineExceeded) {
			kind = apperr.KindTimeout
		}
		failure = apperr.Wrap(err, kind, public.CodeWakeupEnqueueFailed, "failed to schedule admitted command")
	}
	return nil, failure.WithField("admitted_conversation_id", admission.ConversationID).WithField("admitted_message_id", admission.MessageID)
}

func chatProviderID(raw string) (llm.ProviderID, error) {
	if raw == "" {
		return llm.ProviderID{}, nil
	}
	id, err := llm.ParseProviderID(raw)
	if err != nil {
		return llm.ProviderID{}, apperr.FieldError(public.CodeInvalidInput, "invalid chat request", fieldProviderID, apperr.ViolationInvalidFormat, "invalid provider identifier")
	}
	return id, nil
}

func chatCommand(req *agentsessionv1.SubmitControlRequest) (sessionoperator.Command, error) {
	switch action := req.GetAction().(type) {
	case *agentsessionv1.SubmitControlRequest_Input:
		if action != nil && action.Input != nil {
			return chatInputCommand(action.Input)
		}
	case *agentsessionv1.SubmitControlRequest_Resume:
		if action != nil {
			return &sessionoperator.ResumeCommand{}, nil
		}
	case *agentsessionv1.SubmitControlRequest_Config:
		if action != nil {
			return chatConfigCommand(action.Config)
		}
	case *agentsessionv1.SubmitControlRequest_Compact:
		if action == nil || action.Compact == nil || action.Compact.Resume == nil {
			return nil, apperr.FieldError(public.CodeInvalidInput, "resume is required", "compact.resume", apperr.ViolationRequired, "specify whether to resume")
		}
		return &sessionoperator.CompactCommand{Resume: action.Compact.GetResume()}, nil
	case *agentsessionv1.SubmitControlRequest_Progress:
		if action != nil {
			return &sessionoperator.ProgressCommand{Text: action.Progress.GetText()}, nil
		}
	}
	return nil, apperr.FieldError(public.CodeInvalidInput, "action is required", "action", apperr.ViolationRequired, "select an action")
}

func chatInputCommand(input *agentsessionv1.ChatInput) (sessionoperator.Command, error) {
	id, err := chatProviderID(input.GetProviderId())
	if err != nil {
		return nil, err
	}
	cmd := &sessionoperator.InputCommand{Text: input.GetText(), ProviderID: id, Model: input.GetModel()}
	if input.ReasoningEffort != nil {
		cmd.ReasoningEffort = new(llm.ReasoningEffort(input.GetReasoningEffort()))
	}
	if input.ServiceTier != nil {
		cmd.ServiceTier = new(llm.ServiceTier(input.GetServiceTier()))
	}
	return cmd, nil
}

func chatConfigCommand(cfg *agentsessionv1.ChatConfig) (sessionoperator.Command, error) {
	if cfg == nil || cfg.Resume == nil {
		return nil, apperr.FieldError(public.CodeInvalidInput, "resume is required", "config.resume", apperr.ViolationRequired, "specify whether to resume")
	}
	id, err := chatProviderID(cfg.GetProviderId())
	if err != nil {
		return nil, err
	}
	cmd := &sessionoperator.ConfigCommand{
		ProviderID: id, Model: cfg.GetModel(), ReasoningEffort: llm.ReasoningEffort(cfg.GetReasoningEffort()),
		Resume: cfg.GetResume(),
	}
	if cfg.ServiceTier != nil {
		cmd.ServiceTier = new(llm.ServiceTier(cfg.GetServiceTier()))
	}
	if cfg.ThinkingBudgetTokens != nil {
		cmd.ThinkingBudgetTokens = new(int(cfg.GetThinkingBudgetTokens()))
	}
	return cmd, nil
}

// GetConversation returns the visible history in committed order.
func (h *ChatHandler) GetConversation(
	ctx context.Context,
	req *agentsessionv1.GetConversationRequest,
) (*agentsessionv1.GetConversationResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	page, err := h.svc.GetConversation(ctx, ac.TenantID, ac.ActorID, sessionoperator.ConversationRequest{
		ConversationID:       req.GetConversationId(),
		CheckMessageIDs:      req.GetCheckMessageIds(),
		Before:               fromChatPosition(req.GetBefore()),
		ExpectedRevertClock:  req.ExpectedRevertClock,
		KnownHeadCommitIndex: req.KnownHeadCommitIndex,
	})
	if err != nil {
		return nil, err
	}
	items, err := toChatItems(page.Items)
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.GetConversationResponse{
		State:              toConversationState(page.State),
		Items:              items,
		NextBefore:         toChatPosition(page.NextBefore),
		Unchanged:          page.Unchanged,
		RecordedMessageIds: page.RecordedMessageIDs,
	}, nil
}

// GetChatWork expands a previously returned group in the same customer's history.
func (h *ChatHandler) GetChatWork(
	ctx context.Context,
	req *agentsessionv1.GetChatWorkRequest,
) (*agentsessionv1.GetChatWorkResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	page, err := h.svc.GetChatWork(ctx, ac.TenantID, ac.ActorID, sessionoperator.WorkRequest{
		ConversationID:      req.GetConversationId(),
		ExpectedRevertClock: req.GetExpectedRevertClock(),
		First:               fromChatPosition(req.GetFirst()),
		Last:                fromChatPosition(req.GetLast()),
	})
	if err != nil {
		return nil, err
	}
	items, err := toChatItems(page.Items)
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.GetChatWorkResponse{
		Items:     items,
		NextFirst: toChatPosition(page.NextFirst),
	}, nil
}

func fromChatPosition(pos *agentsessionv1.ChatPosition) *public.CommitPos {
	if pos == nil {
		return nil
	}
	return &public.CommitPos{CommitIndex: pos.GetCommitIndex(), PartIndex: pos.GetPartIndex()}
}

func toChatPosition(pos *public.CommitPos) *agentsessionv1.ChatPosition {
	if pos == nil {
		return nil
	}
	return &agentsessionv1.ChatPosition{CommitIndex: pos.CommitIndex, PartIndex: pos.PartIndex}
}

func toChatUserMessage(message sessionoperator.UserMessage) *agentsessionv1.ChatUserMessage {
	return &agentsessionv1.ChatUserMessage{MessageId: message.MessageID, Text: message.Text}
}

func toChatItems(items []sessionoperator.Item) ([]*agentsessionv1.ChatItem, error) {
	rows := make([]*agentsessionv1.ChatItem, 0, len(items))
	for _, item := range items {
		out := &agentsessionv1.ChatItem{Pos: toChatPosition(item.Pos)}
		switch content := item.Content.(type) {
		case sessionoperator.UserMessage:
			out.Content = &agentsessionv1.ChatItem_User{User: toChatUserMessage(content)}
		case sessionoperator.Commentary:
			out.Content = &agentsessionv1.ChatItem_Commentary{Commentary: string(content)}
		case sessionoperator.FinalText:
			out.Content = &agentsessionv1.ChatItem_FinalText{FinalText: string(content)}
		case sessionoperator.Tool:
			out.Content = &agentsessionv1.ChatItem_Tool{Tool: toChatTool(content)}
		case sessionoperator.Progress:
			out.Content = &agentsessionv1.ChatItem_Progress{Progress: string(content)}
		case sessionoperator.ReasoningText:
			out.Content = &agentsessionv1.ChatItem_ReasoningText{ReasoningText: string(content)}
		case sessionoperator.FailureNotice:
			out.Content = &agentsessionv1.ChatItem_FailureNotice{FailureNotice: string(content)}
		case sessionoperator.Outcome:
			out.Content = &agentsessionv1.ChatItem_Outcome{Outcome: toChatOutcome(content)}
		case sessionoperator.WorkGroup:
			out.Content = &agentsessionv1.ChatItem_Work{Work: &agentsessionv1.ChatWorkGroup{
				First: toChatPosition(content.First), Last: toChatPosition(content.Last),
				ToolCount: content.ToolCount, ProgressCount: content.ProgressCount,
				ReasoningCount: content.ReasoningCount,
			}}
		default:
			return nil, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected chat history content")
		}
		rows = append(rows, out)
	}
	return rows, nil
}

func toChatOutcome(outcome sessionoperator.Outcome) agentsessionv1.ChatOutcome {
	switch outcome {
	case sessionoperator.OutcomeSuccess:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_SUCCESS
	case sessionoperator.OutcomeFailed:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_FAILED
	case sessionoperator.OutcomeCancelled:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_CANCELLED
	case sessionoperator.OutcomeInterrupted:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_INTERRUPTED
	case sessionoperator.OutcomeMaxTokens:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_MAX_TOKENS
	case sessionoperator.OutcomeContentFilter:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_CONTENT_FILTER
	case sessionoperator.OutcomeIncomplete:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_INCOMPLETE
	case sessionoperator.OutcomeDeadlineExceeded:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_DEADLINE_EXCEEDED
	case sessionoperator.OutcomeUpstreamFailed:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_UPSTREAM_FAILED
	case sessionoperator.OutcomeRequestLimit:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_REQUEST_LIMIT
	case sessionoperator.OutcomeToolLimit:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_TOOL_LIMIT
	default:
		return agentsessionv1.ChatOutcome_CHAT_OUTCOME_UNSPECIFIED
	}
}

func toChatTool(call sessionoperator.Tool) *agentsessionv1.ChatTool {
	out := &agentsessionv1.ChatTool{
		InstanceId:    call.InstanceID,
		Name:          call.Name,
		ArgumentsJson: call.ArgumentsJSON,
		ResultJson:    call.ResultJSON,
		IsError:       call.IsError,
	}
	if call.TimeoutAt != nil && !call.TimeoutAt.IsZero() {
		out.TimeoutAt = timestamppb.New(call.TimeoutAt.UTC())
	}
	return out
}

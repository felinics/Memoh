package transport

import (
	"context"
	"errors"
	"maps"
	"uuid"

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

// RegisterBusiness mounts the unary chat and conversation services.
func (h *ChatHandler) RegisterBusiness(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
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
	if !isChatPrincipal(ac) {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "customer actor or tenant key required")
	}
	if err := authctx.AuthorizeTenant(ctx, true, public.PermChatUse); err != nil {
		return authctx.AuthContext{}, err
	}
	return ac, nil
}

func isChatPrincipal(ac authctx.AuthContext) bool {
	if ac.IsCustomerActor() {
		return true
	}
	return ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialTenantAPIKey && ac.ActorID != uuid.Nil()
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
			SessionId:      admission.SessionID,
			ConversationId: admission.ConversationID, MessageId: admission.MessageID,
			Receipt: toControlReceipt(admission.Receipt),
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
	case *agentsessionv1.SubmitControlRequest_Resume:
		if action != nil {
			return &sessionoperator.ResumeCommand{}, nil
		}
	case *agentsessionv1.SubmitControlRequest_Config:
		if action != nil && action.Config != nil {
			return chatConfigCommand(action.Config)
		}
	case *agentsessionv1.SubmitControlRequest_Compact:
		if action != nil && action.Compact != nil {
			return &sessionoperator.CompactCommand{Resume: action.Compact.Resume}, nil
		}
	case *agentsessionv1.SubmitControlRequest_Progress:
		if action != nil {
			return &sessionoperator.ProgressCommand{Text: action.Progress.GetText()}, nil
		}
	}
	return chatUserInput(req)
}

func chatUserInput(req *agentsessionv1.SubmitControlRequest) (sessionoperator.Command, error) {
	switch action := req.GetAction().(type) {
	case *agentsessionv1.SubmitControlRequest_SubmitAskResponse:
		if action != nil {
			return answerCommand(action.SubmitAskResponse)
		}
	case *agentsessionv1.SubmitControlRequest_Input:
		if action != nil && action.Input != nil {
			return chatInputCommand(action.Input)
		}
	}
	return nil, apperr.FieldError(public.CodeInvalidInput, "action is required", "action", apperr.ViolationRequired, "select an action")
}

func chatInputCommand(input *agentsessionv1.ChatInput) (sessionoperator.Command, error) {
	id, err := chatProviderID(input.GetProviderId())
	if err != nil {
		return nil, err
	}
	cmd := &sessionoperator.InputCommand{
		Text: input.GetText(), Attachments: fromChatAttachments(input.GetAttachments()),
		ProviderID: id, RequireACP: input.GetRequireAcp(), Model: input.GetModel(),
		WorkspaceID: input.WorkspaceId, WorkingDirectory: input.WorkingDirectory,
		ACPConfigOverrides: maps.Clone(input.GetAcpConfigOverrides()),
	}
	if input.ReasoningEffort != nil {
		cmd.ReasoningEffort = new(llm.ReasoningEffort(input.GetReasoningEffort()))
	}
	if input.ServiceTier != nil {
		cmd.ServiceTier = new(llm.ServiceTier(input.GetServiceTier()))
	}
	return cmd, nil
}

func chatConfigCommand(cfg *agentsessionv1.ChatConfig) (sessionoperator.Command, error) {
	id, err := chatProviderID(cfg.GetProviderId())
	if err != nil {
		return nil, err
	}
	cmd := &sessionoperator.ConfigCommand{
		ProviderID: id, Model: cfg.GetModel(), ReasoningEffort: llm.ReasoningEffort(cfg.GetReasoningEffort()),
		Resume:      cfg.Resume,
		WorkspaceID: cfg.WorkspaceId, WorkingDirectory: cfg.WorkingDirectory, ClearWorkspace: cfg.GetClearWorkspace(),
		ACPConfigOverrides:        maps.Clone(cfg.GetAcpConfigOverrides()),
		ReplaceACPConfigOverrides: cfg.GetReplaceAcpConfigOverrides(),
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
		IncludeOpenWork:      req.GetIncludeOpenWork(),
	})
	if err != nil {
		return nil, err
	}
	items, err := toChatItems(page.Items)
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.GetConversationResponse{
		PendingAsks:        toPendingAsks(page.PendingAsks),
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
		Segmented:           req.GetSegmented(),
		Before:              fromChatPosition(req.GetBefore()),
	})
	if err != nil {
		return nil, err
	}
	return toChatWorkPage(page)
}

// RevertConversation truncates committed history after target_commit_index.
func (h *ChatHandler) RevertConversation(
	ctx context.Context,
	req *agentsessionv1.RevertConversationRequest,
) (*agentsessionv1.RevertConversationResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	state, err := h.svc.RevertConversation(ctx, ac.TenantID, ac.ActorID, sessionoperator.RevertRequest{
		CommandID:           req.GetCommandId(),
		ConversationID:      req.GetConversationId(),
		ExpectedRevertClock: req.GetExpectedRevertClock(),
		TargetCommitIndex:   req.GetTargetCommitIndex(),
		Resume:              req.GetResume(),
	})
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.RevertConversationResponse{State: toConversationState(state), Receipt: toControlReceipt(state.Receipt)}, nil
}

// ForkConversation clones committed history through target_commit_index into a new conversation.
func (h *ChatHandler) ForkConversation(
	ctx context.Context,
	req *agentsessionv1.ForkConversationRequest,
) (*agentsessionv1.ForkConversationResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	res, err := h.svc.ForkConversation(ctx, ac.TenantID, ac.ActorID, sessionoperator.ForkRequest{
		ConversationID:       req.GetConversationId(),
		TargetConversationID: req.GetTargetConversationId(),
		ExpectedRevertClock:  req.GetExpectedRevertClock(),
		TargetCommitIndex:    req.TargetCommitIndex,
	})
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.ForkConversationResponse{
		ConversationId: res.ConversationID,
		State:          toConversationState(res.State),
	}, nil
}

// CancelPendingInput withdraws one unconsumed queued user message.
func (h *ChatHandler) CancelPendingInput(
	ctx context.Context,
	req *agentsessionv1.CancelPendingInputRequest,
) (*agentsessionv1.CancelPendingInputResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	removed, err := h.svc.CancelPendingInput(ctx, ac.TenantID, ac.ActorID, req.GetConversationId(), req.GetMessageId())
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.CancelPendingInputResponse{Removed: removed}, nil
}

// RenameConversation updates the custom display title of an owned conversation.
func (h *ChatHandler) RenameConversation(
	ctx context.Context,
	req *agentsessionv1.RenameConversationRequest,
) (*agentsessionv1.RenameConversationResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	if err := h.svc.RenameConversation(ctx, ac.TenantID, ac.ActorID, req.GetConversationId(), req.GetTitle()); err != nil {
		return nil, err
	}
	return &agentsessionv1.RenameConversationResponse{}, nil
}

// SetConversationArchived archives or unarchives an owned conversation.
func (h *ChatHandler) SetConversationArchived(
	ctx context.Context,
	req *agentsessionv1.SetConversationArchivedRequest,
) (*agentsessionv1.SetConversationArchivedResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	if err := h.svc.SetConversationArchived(ctx, ac.TenantID, ac.ActorID, req.GetConversationId(), req.GetArchived()); err != nil {
		return nil, err
	}
	return &agentsessionv1.SetConversationArchivedResponse{}, nil
}

// DeleteConversation permanently removes an idle owned conversation.
func (h *ChatHandler) DeleteConversation(
	ctx context.Context,
	req *agentsessionv1.DeleteConversationRequest,
) (*agentsessionv1.DeleteConversationResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	if err := h.svc.DeleteConversation(ctx, ac.TenantID, ac.ActorID, req.GetConversationId()); err != nil {
		return nil, err
	}
	return &agentsessionv1.DeleteConversationResponse{}, nil
}

// SpawnSubagent delegates a task to a new direct child subagent under an owned parent conversation.
func (h *ChatHandler) SpawnSubagent(
	ctx context.Context,
	req *agentsessionv1.SpawnSubagentRequest,
) (*agentsessionv1.SpawnSubagentResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	var provID llm.ProviderID
	if rawProv := req.GetProviderId(); rawProv != "" {
		parsed, parseErr := llm.ParseProviderID(rawProv)
		if parseErr != nil {
			return nil, apperr.FieldError(public.CodeInvalidInput, "invalid subagent spawn request", fieldProviderID, apperr.ViolationInvalidFormat, "invalid provider identifier")
		}
		provID = parsed
	}
	var effort *llm.ReasoningEffort
	if req.ReasoningEffort != nil {
		v := llm.ReasoningEffort(req.GetReasoningEffort())
		effort = &v
	}
	var tier *llm.ServiceTier
	if req.ServiceTier != nil {
		v := llm.ServiceTier(req.GetServiceTier())
		tier = &v
	}
	resp, err := h.svc.SpawnSubagent(ctx, ac.TenantID, ac.ActorID, sessionoperator.SpawnSubagentRequest{
		ParentConversationID: req.GetParentConversationId(),
		ConversationID:       req.GetConversationId(),
		MessageID:            req.GetMessageId(),
		Name:                 req.GetName(),
		Role:                 req.GetRole(),
		Text:                 req.GetText(),
		ProviderID:           provID,
		RequireACP:           req.GetRequireAcp(),
		Model:                req.GetModel(),
		ReasoningEffort:      effort,
		ServiceTier:          tier,
		WorkspaceID:          req.WorkspaceId,
		WorkingDirectory:     req.WorkingDirectory,
		ACPConfigOverrides:   maps.Clone(req.GetAcpConfigOverrides()),
	})
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.SpawnSubagentResponse{
		ConversationId:       resp.ConversationID,
		SessionId:            resp.SessionID,
		ParentConversationId: resp.ParentConversationID,
		RootConversationId:   resp.RootConversationID,
		MessageId:            resp.MessageID,
		CompletionEventId:    resp.CompletionEventID,
	}, nil
}

// UploadAttachment validates and stores one attachment in the active tenant scope.
func (h *ChatHandler) UploadAttachment(
	ctx context.Context,
	req *agentsessionv1.UploadAttachmentRequest,
) (*agentsessionv1.UploadAttachmentResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	att, err := h.svc.UploadAttachment(ctx, sessionoperator.UploadAttachmentInput{
		TenantID:    ac.TenantID,
		ActorID:     ac.ActorID,
		Filename:    req.GetFilename(),
		ContentType: req.GetContentType(),
		Data:        req.GetData(),
	})
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.UploadAttachmentResponse{Attachment: toChatAttachment(att)}, nil
}

// GetAttachment returns a tenant-owned attachment or workspace media payload by storage key.
func (h *ChatHandler) GetAttachment(
	ctx context.Context,
	req *agentsessionv1.GetAttachmentRequest,
) (*agentsessionv1.GetAttachmentResponse, error) {
	ac, err := chatActor(ctx)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	data, err := h.svc.GetAttachment(ctx, ac.TenantID, ac.ActorID, req.GetStorageKey())
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.GetAttachmentResponse{
		Data:     data.Data,
		MimeType: data.MIMEType,
		Name:     data.Name,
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
	return &agentsessionv1.ChatUserMessage{
		MessageId:   message.MessageID,
		Text:        message.Text,
		Attachments: toChatAttachments(message.Attachments),
	}
}

func fromChatAttachments(items []*agentsessionv1.ChatAttachment) []sessionoperator.Attachment {
	if len(items) == 0 {
		return nil
	}
	out := make([]sessionoperator.Attachment, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		out = append(out, sessionoperator.Attachment{
			Kind:       item.GetKind(),
			MIMEType:   item.GetMimeType(),
			Name:       item.GetName(),
			URL:        item.GetUrl(),
			SizeBytes:  item.GetSizeBytes(),
			StorageKey: item.GetStorageKey(),
		})
	}
	return out
}

func toChatAttachment(att sessionoperator.Attachment) *agentsessionv1.ChatAttachment {
	return &agentsessionv1.ChatAttachment{
		Kind:       att.Kind,
		MimeType:   att.MIMEType,
		Name:       att.Name,
		Url:        att.URL,
		SizeBytes:  att.SizeBytes,
		StorageKey: att.StorageKey,
	}
}

func toChatAttachments(items []sessionoperator.Attachment) []*agentsessionv1.ChatAttachment {
	if len(items) == 0 {
		return nil
	}
	out := make([]*agentsessionv1.ChatAttachment, len(items))
	for i, item := range items {
		out[i] = toChatAttachment(item)
	}
	return out
}

func toChatWorkPage(page sessionoperator.WorkPage) (*agentsessionv1.GetChatWorkResponse, error) {
	items, err := toChatItems(page.Items)
	if err != nil {
		return nil, err
	}
	return &agentsessionv1.GetChatWorkResponse{
		Items:      items,
		NextFirst:  toChatPosition(page.NextFirst),
		Segmented:  page.Segmented,
		NextBefore: toChatPosition(page.NextBefore),
	}, nil
}

func toChatWorkGroup(group sessionoperator.WorkGroup) (*agentsessionv1.ChatWorkGroup, error) {
	var openPage *agentsessionv1.GetChatWorkResponse
	if group.OpenPage != nil {
		page, err := toChatWorkPage(*group.OpenPage)
		if err != nil {
			return nil, err
		}
		openPage = page
	}
	return &agentsessionv1.ChatWorkGroup{
		First:          toChatPosition(group.First),
		Last:           toChatPosition(group.Last),
		ToolCount:      group.ToolCount,
		ProgressCount:  group.ProgressCount,
		ReasoningCount: group.ReasoningCount,
		EventCount:     group.EventCount,
		OpenPage:       openPage,
	}, nil
}

func toChatItems(items []sessionoperator.Item) ([]*agentsessionv1.ChatItem, error) {
	rows := make([]*agentsessionv1.ChatItem, 0, len(items))
	for _, item := range items {
		out, err := toChatItem(item)
		if err != nil {
			return nil, err
		}
		if item.ProgressWork != nil {
			out.ProgressWork, err = toChatWorkGroup(*item.ProgressWork)
			if err != nil {
				return nil, err
			}
		}
		rows = append(rows, out)
	}
	return rows, nil
}

func toChatItem(item sessionoperator.Item) (*agentsessionv1.ChatItem, error) {
	out := &agentsessionv1.ChatItem{Pos: toChatPosition(item.Pos)}
	if setChatEventContent(out, item.Content) {
		return out, nil
	}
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
		work, err := toChatWorkGroup(content)
		if err != nil {
			return nil, err
		}
		out.Content = &agentsessionv1.ChatItem_Work{Work: work}
	default:
		return nil, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected chat history content")
	}
	return out, nil
}

func setChatEventContent(out *agentsessionv1.ChatItem, content sessionoperator.ItemContent) bool {
	switch ev := content.(type) {
	case sessionoperator.AnsweredAsk:
		out.Content = &agentsessionv1.ChatItem_AnsweredAsk{AnsweredAsk: toAnsweredAsk(ev)}
	case sessionoperator.ScheduleEvent:
		out.Content = &agentsessionv1.ChatItem_Schedule{Schedule: toChatScheduleEvent(ev)}
	case sessionoperator.ExternalEvent:
		out.Content = &agentsessionv1.ChatItem_ExternalEvent{ExternalEvent: toChatExternalEvent(ev)}
	case sessionoperator.SubagentEvent:
		out.Content = &agentsessionv1.ChatItem_SubagentEvent{SubagentEvent: toChatSubagentEvent(ev)}
	case sessionoperator.CompactionRejected:
		out.Content = &agentsessionv1.ChatItem_CompactionRejected{
			CompactionRejected: &agentsessionv1.ChatCompactionRejected{Reason: ev.Reason},
		}
	case sessionoperator.WorkEvent:
		out.Content = &agentsessionv1.ChatItem_WorkEvent{WorkEvent: toChatWorkEvent(ev)}
	default:
		return false
	}
	return true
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
		Title:         call.Title,
		ArgumentsJson: call.ArgumentsJSON,
		ResultJson:    call.ResultJSON,
		IsError:       call.IsError,
	}
	if call.TimeoutAt != nil && !call.TimeoutAt.IsZero() {
		out.TimeoutAt = timestamppb.New(call.TimeoutAt.UTC())
	}
	return out
}

func toChatScheduleEvent(ev sessionoperator.ScheduleEvent) *agentsessionv1.ChatScheduleEvent {
	return &agentsessionv1.ChatScheduleEvent{
		ScheduleId:  ev.ScheduleID,
		Description: ev.Description,
		Message:     ev.Message,
	}
}

func toChatExternalEvent(ev sessionoperator.ExternalEvent) *agentsessionv1.ChatExternalEvent {
	return &agentsessionv1.ChatExternalEvent{
		Source:      ev.Source,
		EventId:     ev.EventID,
		Text:        ev.Text,
		Attachments: toChatAttachments(ev.Attachments),
	}
}

func toChatSubagentEvent(ev sessionoperator.SubagentEvent) *agentsessionv1.ChatSubagentEvent {
	var kind agentsessionv1.ChatSubagentEventKind
	switch ev.Kind {
	case sessionoperator.SubagentEventCreated:
		kind = agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_CREATED
	case sessionoperator.SubagentEventCompleted:
		kind = agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_COMPLETED
	case sessionoperator.SubagentEventFailed:
		kind = agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_FAILED
	case sessionoperator.SubagentEventAsk:
		kind = agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_ASK
	default:
		kind = agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_UNSPECIFIED
	}
	return &agentsessionv1.ChatSubagentEvent{
		Kind:                kind,
		SubagentId:          ev.SubagentID,
		ChildName:           ev.ChildName,
		Role:                ev.Role,
		AskId:               ev.AskID,
		Summary:             ev.Summary,
		ChildConversationId: ev.ChildConversationID,
	}
}

func toChatWorkEvent(ev sessionoperator.WorkEvent) *agentsessionv1.ChatWorkEvent {
	var kind agentsessionv1.ChatWorkEventKind
	switch ev.Kind {
	case sessionoperator.WorkEventExecutionUpdated:
		kind = agentsessionv1.ChatWorkEventKind_CHAT_WORK_EVENT_KIND_EXECUTION_UPDATED
	case sessionoperator.WorkEventDynamicEventObserved:
		kind = agentsessionv1.ChatWorkEventKind_CHAT_WORK_EVENT_KIND_DYNAMIC_EVENT_OBSERVED
	case sessionoperator.WorkEventAwaitTimedOut:
		kind = agentsessionv1.ChatWorkEventKind_CHAT_WORK_EVENT_KIND_AWAIT_TIMED_OUT
	default:
		kind = agentsessionv1.ChatWorkEventKind_CHAT_WORK_EVENT_KIND_UNSPECIFIED
	}
	out := &agentsessionv1.ChatWorkEvent{
		Kind:        kind,
		ExecutionId: ev.ExecutionID,
		Status:      ev.Status,
		EventId:     ev.EventID,
		EventIds:    ev.EventIDs,
		Message:     ev.Message,
	}
	if ev.ExitCode != nil {
		v := *ev.ExitCode
		out.ExitCode = &v
	}
	return out
}

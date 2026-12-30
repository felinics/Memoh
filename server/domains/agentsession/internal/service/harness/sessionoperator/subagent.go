package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const maxSubagentNameRunes = 200

// SpawnSubagent creates a direct child subagent under an owned parent conversation and admits its opening task.
func (s *Operator) SpawnSubagent(ctx context.Context, tenant, actor uuid.UUID, req op.SpawnSubagentRequest) (op.SpawnSubagentResponse, error) {
	parentID, err := authorizedSessionID(ctx, tenant, actor, req.ParentConversationID)
	if err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	if err = s.requireStorage(); err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	if s.turns == nil || s.enqueue == nil {
		return op.SpawnSubagentResponse{}, coordinationUnavailable()
	}
	parentConv, _ := uuid.Parse(req.ParentConversationID)
	var parent domain.Session
	err = db.SingleTenantRead(ctx, s.pool, tenant, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		parent, readErr = s.store.GetSession(rCtx, r, tenant, parentID)
		return readErr
	})
	if err != nil {
		return op.SpawnSubagentResponse{}, controlError(err)
	}
	return s.spawnSubagentCore(ctx, tenant, actor, parent, parentConv, req, true)
}

func (s *Operator) spawnSubagentCore(
	ctx context.Context,
	tenant, actor uuid.UUID,
	parent domain.Session,
	parentConv uuid.UUID,
	req op.SpawnSubagentRequest,
	customerPrincipal bool,
) (op.SpawnSubagentResponse, error) {
	if err := validateSubagentSpawnRequest(&req, parentConv); err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	childConv, _ := uuid.Parse(req.ConversationID)
	childSessionID, err := turncontrol.SessionID(tenant, actor, childConv.String())
	if err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	settings, wsID, err := s.resolveSubagentSettings(ctx, tenant, parent, req)
	if err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	if !wsID.IsZero() {
		if err = s.authorizeWorkspace(ctx, tenant, actor, wsID, customerPrincipal); err != nil {
			return op.SpawnSubagentResponse{}, err
		}
	}
	rootSessionID := parent.ID
	rootConvID := parentConv
	if parent.RootSessionID != nil && !parent.RootSessionID.IsZero() {
		rootSessionID = *parent.RootSessionID
		var h store.SessionHierarchy
		if hErr := db.SingleTenantRead(ctx, s.pool, tenant, func(rCtx context.Context, r db.Reader) error {
			var readErr error
			h, readErr = s.store.GetSessionHierarchy(rCtx, r, tenant, parent.ID)
			return readErr
		}); hErr == nil && h.RootConversationID != nil {
			rootConvID = *h.RootConversationID
		}
	}
	if err = s.createChild(ctx, tenant, actor, parent, childConv, childSessionID, rootSessionID, settings, req); err != nil {
		return op.SpawnSubagentResponse{}, controlError(err)
	}
	return s.admitChild(ctx, tenant, actor, parentConv, rootConvID, childConv, childSessionID, req)
}

func (s *Operator) admitChild(ctx context.Context, tenant, actor, parentConv, rootConvID, childConv uuid.UUID, childSessionID public.SessionID, req op.SpawnSubagentRequest) (op.SpawnSubagentResponse, error) {
	// Admit the child's opening task onto turn_clock=1 (initial settings committed at commit_index=1).
	cmd, err := newSubmission(req.MessageID, 1, &op.InputCommand{Text: req.Text})
	if err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	childKey := store.TurnKey{TenantID: tenant, SessionID: childSessionID}
	wake, err := s.admit(ctx, childKey, actor, childConv, cmd)
	if err != nil {
		return op.SpawnSubagentResponse{}, controlError(err)
	}
	if wake {
		if wakeErr := turncontrol.Wake(ctx, s.enqueue, childKey, cmd.reason); wakeErr != nil {
			return op.SpawnSubagentResponse{}, wakeErr
		}
	}
	var completionEventID string
	if ev, evErr := eventbuspub.SessionCompleted(childSessionID); evErr == nil {
		completionEventID = ev.String()
	}
	return op.SpawnSubagentResponse{
		ConversationID:       childConv.String(),
		SessionID:            childSessionID.String(),
		ParentConversationID: parentConv.String(),
		RootConversationID:   rootConvID.String(),
		MessageID:            req.MessageID,
		CompletionEventID:    completionEventID,
	}, nil
}

func validateSubagentSpawnRequest(req *op.SpawnSubagentRequest, parentConv uuid.UUID) error {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || !utf8.ValidString(req.Name) || strings.ContainsAny(req.Name, "\r\n\x00") {
		return turncontrol.Invalid("name", apperr.ViolationRequired, "subagent name must be nonblank single-line UTF-8")
	}
	if utf8.RuneCountInString(req.Name) > maxSubagentNameRunes {
		return turncontrol.Invalid("name", apperr.ViolationMaxLength, "subagent name exceeds 200 characters")
	}
	if strings.TrimSpace(req.Text) == "" || !utf8.ValidString(req.Text) || strings.ContainsRune(req.Text, 0) {
		return turncontrol.Invalid("text", apperr.ViolationRequired, "subagent task message is required")
	}
	return validateChildIDs(req, parentConv)
}

func validateChildIDs(req *op.SpawnSubagentRequest, parentConv uuid.UUID) error {
	if req.ConversationID == "" {
		req.ConversationID = uuid.NewV7().String()
	} else {
		parsed, err := uuid.Parse(req.ConversationID)
		if err != nil || parsed == uuid.Nil() || parsed.String() != req.ConversationID {
			return turncontrol.Invalid("conversation_id", apperr.ViolationInvalidFormat, "expected a canonical conversation UUID")
		}
		if parsed == parentConv {
			return turncontrol.Invalid("conversation_id", apperr.ViolationConflict, "subagent conversation_id must differ from parent")
		}
	}
	if req.MessageID == "" {
		req.MessageID = uuid.NewV7().String()
	} else if turnview.CustomerMessageID(req.MessageID) != req.MessageID {
		return turncontrol.Invalid("message_id", apperr.ViolationInvalidFormat, "expected a canonical message UUID")
	}
	return validateChildDirectory(req)
}

func validateChildDirectory(req *op.SpawnSubagentRequest) error {
	if req.WorkspaceID != nil {
		if _, err := workspace.ParseWorkspaceID(*req.WorkspaceID); err != nil {
			return turncontrol.Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace identifier")
		}
	}
	if req.WorkingDirectory != nil {
		dir := *req.WorkingDirectory
		if len(dir) > 4096 || !utf8.ValidString(dir) || strings.TrimSpace(dir) == "" || strings.ContainsRune(dir, 0) {
			return turncontrol.Invalid("working_directory", apperr.ViolationInvalidFormat, "expected a nonblank UTF-8 path without NUL")
		}
	}
	return nil
}

func (s *Operator) resolveSubagentSettings(
	ctx context.Context,
	tenant uuid.UUID,
	parent domain.Session,
	req op.SpawnSubagentRequest,
) (domain.LlmSettingsSnapshotPayload, workspace.WorkspaceID, error) {
	parentSettings, targetProvider, err := s.childProvider(ctx, tenant, parent, req)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	sameProvider := req.ProviderID.IsZero() || req.ProviderID == parentSettings.ProviderID
	model := req.Model
	if model == "" && sameProvider {
		model = parentSettings.Model
	}
	settings, spec, err := turncontrol.ResolveSettingsFromView(targetProvider, model)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	if req.ReasoningEffort != nil {
		settings.ReasoningEffort = *req.ReasoningEffort
	} else if sameProvider && settings.Model == parentSettings.Model {
		settings.ReasoningEffort = parentSettings.ReasoningEffort
		settings.ThinkingBudgetTokens = parentSettings.ThinkingBudgetTokens
	}
	if req.ServiceTier != nil {
		settings.ServiceTier = *req.ServiceTier
	} else if sameProvider && settings.Model == parentSettings.Model && settings.Protocol == parentSettings.Protocol {
		settings.ServiceTier = parentSettings.ServiceTier
	}

	wsID, err := bindChildDirectory(&settings, parentSettings, req)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	if err = turncontrol.ValidateModelSettings(settings, spec); err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	return settings, wsID, nil
}

// authorizeWorkspace checks the customer login behind a direct call, or the
// verified member behind a managed command, before a conversation binds a workspace.
func (s *Operator) authorizeWorkspace(ctx context.Context, tenant, actor uuid.UUID, wsID workspace.WorkspaceID, customerPrincipal bool) error {
	if customerPrincipal {
		if ac, ok := authctx.FromContext(ctx); !ok || !ac.IsCustomerActor() {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace binding requires a user principal")
		}
		if s.checkBinding == nil {
			return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "workspace binding is not configured")
		}
		return s.checkBinding(ctx, wsID)
	}
	if s.checkMemberBinding == nil {
		return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "workspace binding is not configured")
	}
	return s.checkMemberBinding(ctx, tenant, actor, wsID)
}

func requireACPClient(view store.ProviderView) error {
	if view.Protocol != llm.ProtocolACP {
		return turncontrol.Invalid("acp_client", apperr.ViolationInvalidFormat, "specified provider is not an ACP client")
	}
	return nil
}

func (s *Operator) managedAgentSpawn(ctx context.Context, caller op.ManagedAskCaller, origin managedAskView, req op.ManagedRequest) ([]byte, error) {
	if req.Root {
		return s.managedRootAgentSpawn(ctx, caller, origin, req)
	}
	if req.Provider != "" && req.ACPClient != "" {
		return nil, turncontrol.Invalid("provider_id", apperr.ViolationConflict, "specify at most one of --provider or --acp-client")
	}
	var provID llm.ProviderID
	requireACP := false
	rawProv := req.Provider
	if req.ACPClient != "" {
		rawProv = req.ACPClient
		requireACP = true
	}
	if rawProv != "" {
		parsed, err := llm.ParseProviderID(rawProv)
		if err != nil {
			return nil, turncontrol.Invalid("provider_id", apperr.ViolationInvalidFormat, "invalid provider identifier")
		}
		provID = parsed
	}
	spawnReq := op.SpawnSubagentRequest{
		ParentConversationID: origin.conversation.String(),
		ConversationID:       req.Target,
		MessageID:            req.MessageID,
		Name:                 req.Name,
		Role:                 req.Role,
		Text:                 req.Message,
		ProviderID:           provID,
		RequireACP:           requireACP,
		Model:                req.Model,
		ReasoningEffort:      (*llm.ReasoningEffort)(req.ReasoningEffort),
		ServiceTier:          (*llm.ServiceTier)(req.ServiceTier),
	}
	if req.WorkspaceID != "" {
		spawnReq.WorkspaceID = new(req.WorkspaceID)
	}
	if req.WorkingDirectory != "" {
		spawnReq.WorkingDirectory = new(req.WorkingDirectory)
	}
	resp, err := s.spawnSubagentCore(ctx, caller.TenantID, caller.ActorID, origin.session, origin.conversation, spawnReq, false)
	if err != nil {
		return nil, managedWriteError(err)
	}
	return marshalChildSpawn(req.Name, resp)
}

func marshalChildSpawn(name string, resp op.SpawnSubagentResponse) ([]byte, error) {
	return json.Marshal(struct {
		Status            string `json:"status"`
		MessageID         string `json:"message_id"`
		AgentID           string `json:"agent_id"`
		ConversationID    string `json:"conversation_id"`
		SessionID         string `json:"session_id"`
		ParentAgentID     string `json:"parent_agent_id"`
		RootAgentID       string `json:"root_agent_id"`
		Name              string `json:"name"`
		CompletionEventID string `json:"completion_event_id"`
	}{
		Status:            statusAdmitted,
		MessageID:         resp.MessageID,
		AgentID:           resp.ConversationID,
		ConversationID:    resp.ConversationID,
		SessionID:         resp.SessionID,
		ParentAgentID:     resp.ParentConversationID,
		RootAgentID:       resp.RootConversationID,
		Name:              strings.TrimSpace(name),
		CompletionEventID: resp.CompletionEventID,
	})
}

func (s *Operator) managedRootAgentSpawn(ctx context.Context, caller op.ManagedAskCaller, origin managedAskView, req op.ManagedRequest) ([]byte, error) {
	if req.Provider != "" && req.ACPClient != "" {
		return nil, turncontrol.Invalid("provider_id", apperr.ViolationConflict, "specify at most one of --provider or --acp-client")
	}
	if req.Target == "" {
		req.Target = uuid.NewV7().String()
	}
	if req.MessageID == "" {
		req.MessageID = uuid.NewV7().String()
	}
	if req.Provider == "" && req.ACPClient == "" {
		var parentSettings domain.LlmSettingsSnapshotPayload
		err := s.pool.WithinTenantRead(ctx, caller.TenantID, func(rCtx context.Context, r db.Reader) error {
			var readErr error
			parentSettings, readErr = turncontrol.SettingsAtHead(rCtx, s.store, r, origin.session)
			return readErr
		})
		if err != nil {
			return nil, managedWriteError(err)
		}
		req.Provider = parentSettings.ProviderID.String()
		if req.Model == "" {
			req.Model = parentSettings.Model
		}
	}
	req.Path = managedSpawn
	raw, err := s.managedWrite(ctx, caller, origin, req)
	if err != nil {
		return nil, err
	}
	var base struct {
		Status            string `json:"status"`
		MessageID         string `json:"message_id"`
		ConversationID    string `json:"conversation_id"`
		CompletionEventID string `json:"completion_event_id"`
	}
	if err = json.Unmarshal(raw, &base); err != nil {
		return nil, err
	}
	sid, _ := turncontrol.SessionID(caller.TenantID, caller.ActorID, base.ConversationID)
	return json.Marshal(struct {
		Status            string `json:"status"`
		MessageID         string `json:"message_id"`
		AgentID           string `json:"agent_id"`
		ConversationID    string `json:"conversation_id"`
		SessionID         string `json:"session_id,omitzero"`
		RootAgentID       string `json:"root_agent_id"`
		CompletionEventID string `json:"completion_event_id,omitzero"`
	}{
		Status:            base.Status,
		MessageID:         base.MessageID,
		AgentID:           base.ConversationID,
		ConversationID:    base.ConversationID,
		SessionID:         sid.String(),
		RootAgentID:       base.ConversationID,
		CompletionEventID: base.CompletionEventID,
	})
}

func (s *Operator) managedAgentThrow(ctx context.Context, caller op.ManagedAskCaller, origin managedAskView, req op.ManagedRequest) ([]byte, error) {
	if req.Target != "" && req.Target != origin.conversation.String() && req.Target != origin.session.ID.String() {
		return nil, managedAskDenied()
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" || !utf8.ValidString(msg) || strings.ContainsRune(msg, 0) {
		return nil, turncontrol.Invalid("message", apperr.ViolationRequired, "failure message must be nonblank valid UTF-8 without NUL")
	}
	reason := domain.CompletedFailurePayload{
		Kind:        domain.FailureKindFailed,
		AbortReason: domain.AbortReasonFailed,
		Message:     msg,
	}
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: origin.session.ID}
	live, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return nil, managedWriteError(err)
	}
	targetID := turnview.CustomerMessageID(activeTarget(live))
	if targetID != "" {
		fence := origin.session.Fence()
		if err = s.stopMessage(ctx, key, targetID, reason, &fence); err != nil {
			return nil, managedWriteError(err)
		}
	} else {
		if _, err = s.managedStopTurnTargetWithReason(ctx, key, origin, live, reason); err != nil {
			return nil, err
		}
	}
	return json.Marshal(struct {
		Status         string `json:"status"`
		ConversationID string `json:"conversation_id"`
		Message        string `json:"message"`
	}{"failure_requested", origin.conversation.String(), msg})
}

func (s *Operator) managedStopTurnTargetWithReason(
	ctx context.Context,
	key store.TurnKey,
	view managedAskView,
	live store.TurnSnapshot,
	reason domain.CompletedFailurePayload,
) ([]byte, error) {
	target := op.TurnTarget{RevertClock: view.session.RevertClock, TurnClock: view.session.TurnClock}
	if target.TurnClock < 1 {
		return nil, managedWriteError(turncontrol.Conflict())
	}
	var auth store.TurnCancelAuth
	err := db.WithinTenantReadOpts(ctx, s.pool, key.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		var checkErr error
		auth, checkErr = s.checkStopTurnTarget(ctx, r, key, target, live)
		return checkErr
	})
	if err != nil {
		return nil, managedWriteError(err)
	}
	stopID := "target:" + strconv.FormatInt(target.RevertClock, 10) + ":" + strconv.FormatInt(target.TurnClock, 10)
	if err = s.turns.CancelTurn(ctx, key, store.TurnTarget{
		RevertClock: target.RevertClock, TurnClock: target.TurnClock,
	}, auth, stopID, reason); err != nil {
		return nil, managedWriteError(err)
	}
	if err = turncontrol.Wake(ctx, s.enqueue, key, domain.WakeupReasonStop); err != nil {
		return nil, managedAskUnknown()
	}
	status := "cancel_requested"
	if reason.Kind == domain.FailureKindFailed {
		status = "failure_requested"
	}
	return json.Marshal(struct {
		Status      string `json:"status"`
		RevertClock int64  `json:"revert_clock"`
		TurnClock   int64  `json:"turn_clock"`
	}{status, target.RevertClock, target.TurnClock})
}

func (s *Operator) checkNotAncestorControl(ctx context.Context, caller op.ManagedAskCaller, origin, target managedAskView) error {
	if origin.session.ID == target.session.ID {
		return nil
	}
	if origin.session.ParentSessionID == nil && origin.session.SessionType != domain.SessionTypeSubagent {
		return nil
	}
	var isAnc bool
	err := db.SingleTenantRead(ctx, s.pool, caller.TenantID, func(rCtx context.Context, r db.Reader) error {
		var checkErr error
		isAnc, checkErr = s.store.IsSessionAncestor(rCtx, r, caller.TenantID, origin.session.ID, target.session.ID)
		return checkErr
	})
	if err != nil {
		return err
	}
	if isAnc {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "subagent cannot submit messages or control its parent or ancestor session")
	}
	return nil
}

func parseSummaryOutcome(raw string) op.Outcome {
	if raw == "" {
		return 0
	}
	if raw == "success" {
		return op.OutcomeSuccess
	}
	kind, reason, _ := strings.Cut(raw, ":")
	return turnview.FailureOutcome(domain.CompletedFailurePayload{
		Kind:        domain.FailureKind(kind),
		AbortReason: domain.AbortReason(reason),
	})
}

// resolveDirectChildSession verifies that target (conversation UUID or asess_... session ID)
// is a direct child subagent of parent in the same tenant and actor.
func (s *Operator) resolveDirectChildSession(
	ctx context.Context,
	r db.Reader,
	caller op.ManagedAskCaller,
	parent domain.Session,
	target string,
) (domain.Session, uuid.UUID, error) {
	var childID public.SessionID
	var expectedConv uuid.UUID
	if parsedSID, err := public.ParseSessionID(target); err == nil {
		childID = parsedSID
	} else {
		conv, id, parseErr := parseOwnedTarget(caller, target)
		if parseErr != nil {
			return domain.Session{}, uuid.Nil(), managedAskDenied()
		}
		childID, expectedConv = id, conv
	}
	child, err := s.store.GetSession(ctx, r, caller.TenantID, childID)
	if err != nil {
		if turncontrol.MissingSession(err) {
			return domain.Session{}, uuid.Nil(), managedAskDenied()
		}
		return domain.Session{}, uuid.Nil(), err
	}
	actor, conv, err := s.store.ManagedAskOwner(ctx, r, child)
	if err != nil {
		return domain.Session{}, uuid.Nil(), err
	}
	if actor != caller.ActorID || (expectedConv != uuid.Nil() && conv != expectedConv) {
		return domain.Session{}, uuid.Nil(), managedAskDenied()
	}
	if child.ParentSessionID == nil || *child.ParentSessionID != parent.ID {
		return domain.Session{}, uuid.Nil(), apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "only the direct parent agent may access or answer this child ask")
	}
	return child, conv, nil
}

func (s *Operator) answerChildAsk(
	ctx context.Context,
	caller op.ManagedAskCaller,
	parent managedAskView,
	req op.ManagedAskRequest,
) (op.ManagedAskResult, error) {
	if req.Target == "" || req.AskID <= 0 || req.Response == nil || len(req.Response.Answers) == 0 {
		return op.ManagedAskResult{}, turncontrol.Invalid("answers", apperr.ViolationInvalidFormat, "invalid child ask answer request")
	}
	var (
		child     domain.Session
		childConv uuid.UUID
	)
	err := db.WithinTenantReadOpts(ctx, s.pool, caller.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(rCtx context.Context, r db.Reader) error {
		var resErr error
		child, childConv, resErr = s.resolveDirectChildSession(rCtx, r, caller, parent.session, req.Target)
		return resErr
	})
	if err != nil {
		return op.ManagedAskResult{}, err
	}
	revertClock := child.RevertClock
	if req.ExpectedRevertClock != nil {
		if *req.ExpectedRevertClock != child.RevertClock {
			return op.ManagedAskResult{}, turncontrol.Conflict()
		}
		revertClock = *req.ExpectedRevertClock
	}
	msgID := req.MessageID
	if msgID == "" {
		msgID = uuid.NewV7().String()
	}
	answerCmd := &op.AnswerCommand{
		AskID:               req.AskID,
		ExpectedRevertClock: revertClock,
		Response:            *req.Response,
	}
	cmd, err := newSubmission(msgID, child.TurnClock, answerCmd)
	if err != nil {
		return op.ManagedAskResult{}, err
	}
	cmd.managedParentAnswer = true
	cmd.managedRevertClock = &revertClock
	cmd.managedImplicitClock = true
	childKey := store.TurnKey{TenantID: caller.TenantID, SessionID: child.ID}
	wake, err := s.admit(ctx, childKey, caller.ActorID, childConv, cmd)
	if err != nil {
		return op.ManagedAskResult{}, managedWriteError(err)
	}
	if wake {
		if wakeErr := turncontrol.Wake(ctx, s.enqueue, childKey, cmd.reason); wakeErr != nil {
			return op.ManagedAskResult{}, managedAskUnknown()
		}
	}
	return childAnswerReceipt(child, childConv, revertClock, msgID, req.AskID), nil
}

func (s *Operator) createChild(ctx context.Context, tenant, actor uuid.UUID, parent domain.Session, childConv uuid.UUID, childSessionID, rootSessionID public.SessionID, settings domain.LlmSettingsSnapshotPayload, req op.SpawnSubagentRequest) error {
	settingsSourceID := "subagent_settings:" + req.MessageID
	return s.pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		if lockErr := s.store.LockSessionCreation(txCtx, tx, childSessionID); lockErr != nil {
			return lockErr
		}
		existing, getErr := s.store.GetSession(txCtx, tx, tenant, childSessionID)
		if getErr == nil {
			if existing.ParentSessionID != nil && *existing.ParentSessionID == parent.ID {
				if _, found, findErr := s.store.FindInput(txCtx, tx, tenant, childSessionID, settingsSourceID); findErr == nil && found {
					return nil
				}
			}
			return apperr.New(apperr.KindConflict, public.CodeSessionAlreadyExists, "subagent conversation already exists")
		}
		if !turncontrol.MissingSession(getErr) {
			return getErr
		}
		_, createErr := s.store.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          tenant,
			ActorID:           actor,
			ParentSessionID:   parent.ID,
			RootSessionID:     rootSessionID,
			ChildSessionID:    childSessionID,
			ChildConversation: childConv,
			ChildName:         req.Name,
			Role:              req.Role,
			Prompt:            req.Text,
			Settings:          settings,
			SourceEventID:     settingsSourceID,
			Now:               time.Now().UTC(),
		})
		return createErr
	})
}

func bindChildDirectory(settings *domain.LlmSettingsSnapshotPayload, parentSettings domain.LlmSettingsSnapshotPayload, req op.SpawnSubagentRequest) (workspace.WorkspaceID, error) {
	var wsID workspace.WorkspaceID
	switch {
	case req.WorkspaceID != nil:
		parsedWS, _ := workspace.ParseWorkspaceID(*req.WorkspaceID)
		dir := "."
		if req.WorkingDirectory != nil {
			dir = strings.TrimSpace(*req.WorkingDirectory)
		}
		if settings.Protocol == llm.ProtocolACP && settings.Cwd != nil && settings.Cwd.EnvironmentID != parsedWS.String() {
			return workspace.WorkspaceID{}, turncontrol.Invalid("workspace_id", apperr.ViolationConflict, "workspace does not match the ACP provider's environment")
		}
		settings.Cwd = &domain.WorkspaceCwd{EnvironmentID: parsedWS.String(), Path: dir}
		wsID = parsedWS
	case settings.Protocol == llm.ProtocolACP && settings.Cwd != nil:
		if parsedWS, parseErr := workspace.ParseWorkspaceID(settings.Cwd.EnvironmentID); parseErr == nil {
			wsID = parsedWS
		}
		if req.WorkingDirectory != nil {
			settings.Cwd.Path = strings.TrimSpace(*req.WorkingDirectory)
		}
	case parentSettings.Cwd != nil && parentSettings.Cwd.Validate() == nil:
		inherited := *parentSettings.Cwd
		if req.WorkingDirectory != nil {
			inherited.Path = strings.TrimSpace(*req.WorkingDirectory)
		}
		settings.Cwd = &inherited
		if parsedWS, parseErr := workspace.ParseWorkspaceID(inherited.EnvironmentID); parseErr == nil {
			wsID = parsedWS
		}
	case req.WorkingDirectory != nil:
		return workspace.WorkspaceID{}, turncontrol.Invalid("workspace_id", apperr.ViolationRequired, "working_directory requires a workspace")
	}
	return wsID, nil
}

func (s *Operator) childProvider(ctx context.Context, tenant uuid.UUID, parent domain.Session, req op.SpawnSubagentRequest) (domain.LlmSettingsSnapshotPayload, store.ProviderView, error) {
	var (
		parentSettings domain.LlmSettingsSnapshotPayload
		targetProvider store.ProviderView
		hasProvider    bool
	)
	err := s.pool.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		parentSettings, readErr = turncontrol.SettingsAtHead(rCtx, s.store, r, parent)
		if readErr != nil {
			return readErr
		}
		provID := req.ProviderID
		if provID.IsZero() {
			provID = parentSettings.ProviderID
		}
		if !provID.IsZero() {
			view, pErr := s.store.GetProvider(rCtx, r, tenant, provID)
			if pErr != nil {
				return pErr
			}
			targetProvider = view
			hasProvider = true
		}
		return nil
	})
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, store.ProviderView{}, err
	}
	if !hasProvider {
		return domain.LlmSettingsSnapshotPayload{}, store.ProviderView{}, apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
	}
	if req.RequireACP {
		if err = requireACPClient(targetProvider); err != nil {
			return domain.LlmSettingsSnapshotPayload{}, store.ProviderView{}, err
		}
	}
	return parentSettings, targetProvider, nil
}

func childAnswerReceipt(child domain.Session, childConv uuid.UUID, revertClock int64, msgID string, askID int64) op.ManagedAskResult {
	var resolvedEventID string
	if ev, evErr := eventbuspub.AskAnsweredAt(child.ID, revertClock, askID); evErr == nil {
		resolvedEventID = ev.String()
	}
	return op.ManagedAskResult{
		RevertClock:       revertClock,
		ConversationID:    childConv.String(),
		AnsweredMessageID: msgID,
		Admission: &op.ManagedAskAdmission{
			MessageID:       msgID,
			ConversationID:  childConv.String(),
			AskID:           askID,
			RevertClock:     revertClock,
			ResolvedEventID: resolvedEventID,
		},
	}
}

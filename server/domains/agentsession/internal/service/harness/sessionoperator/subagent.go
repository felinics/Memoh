package sessionoperator

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"strconv"
	"strings"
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
	if err := validateSubagentSpawnInput(&req, parentConv); err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	requestID, _ := uuid.Parse(req.MessageID)
	intentDigest, err := computeSubagentStartIntentDigest(req, req.ACPConfigOverrides)
	if err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	existing, rootConvID, found, err := s.lookupExistingSubagentStart(ctx, tenant, parent, parentConv, requestID, intentDigest)
	if err != nil {
		return op.SpawnSubagentResponse{}, controlError(err)
	}
	if found {
		if existing.State == store.SubagentStartStatePending {
			s.admitChildFastPath(ctx, existing)
		}
		return subagentSpawnResponse(parentConv, rootConvID, existing), nil
	}
	return s.spawnNewSubagent(ctx, tenant, actor, parent, parentConv, req, requestID, intentDigest, customerPrincipal)
}

func (s *Operator) spawnNewSubagent(
	ctx context.Context,
	tenant, actor uuid.UUID,
	parent domain.Session,
	parentConv uuid.UUID,
	req op.SpawnSubagentRequest,
	requestID uuid.UUID,
	intentDigest [32]byte,
	customerPrincipal bool,
) (op.SpawnSubagentResponse, error) {
	if req.ConversationID == "" {
		req.ConversationID = uuid.NewV7().String()
	}
	childConv, _ := uuid.Parse(req.ConversationID)
	childSessionID, err := turncontrol.SessionID(tenant, actor, childConv.String())
	if err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	parentSettings, targetProvider, settings, wsID, err := s.resolveSubagentSettings(ctx, tenant, actor, parent, req)
	if err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	if err = turncontrol.CheckSubagentWorkspaceBinding(parentSettings.Cwd, settings.Cwd); err != nil {
		return op.SpawnSubagentResponse{}, err
	}
	if !wsID.IsZero() {
		if err = s.authorizeWorkspace(ctx, tenant, actor, wsID, customerPrincipal); err != nil {
			return op.SpawnSubagentResponse{}, err
		}
	}
	start, rootConvID, _, err := s.createChildWithStart(
		ctx, tenant, actor, parent, parentConv, childConv, childSessionID,
		settings, parentSettings, targetProvider, req, requestID, intentDigest,
	)
	if err != nil {
		return op.SpawnSubagentResponse{}, controlError(err)
	}
	if start.State == store.SubagentStartStatePending {
		s.admitChildFastPath(ctx, start)
	}
	return subagentSpawnResponse(parentConv, rootConvID, start), nil
}

func validateSubagentSpawnInput(req *op.SpawnSubagentRequest, parentConv uuid.UUID) error {
	name, err := domain.NormalizeSubagentName(req.Name)
	if err != nil {
		return err
	}
	req.Name = name
	if strings.TrimSpace(req.Text) == "" || !utf8.ValidString(req.Text) || strings.ContainsRune(req.Text, 0) {
		return turncontrol.Invalid("text", apperr.ViolationRequired, "subagent task message is required")
	}
	return validateChildIDs(req, parentConv)
}

func validateChildIDs(req *op.SpawnSubagentRequest, parentConv uuid.UUID) error {
	if req.ConversationID != "" {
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
	tenant, actor uuid.UUID,
	parent domain.Session,
	req op.SpawnSubagentRequest,
) (domain.LlmSettingsSnapshotPayload, store.ProviderView, domain.LlmSettingsSnapshotPayload, workspace.WorkspaceID, error) {
	parentSettings, targetProvider, err := s.childProvider(ctx, tenant, actor, parent, req)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, store.ProviderView{}, domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	settings, wsID, err := resolveSubagentSettingsFromView(parentSettings, targetProvider, req)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, store.ProviderView{}, domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	return parentSettings, targetProvider, settings, wsID, nil
}

func resolveSubagentSettingsFromView(
	parentSettings domain.LlmSettingsSnapshotPayload,
	targetProvider store.ProviderView,
	req op.SpawnSubagentRequest,
) (domain.LlmSettingsSnapshotPayload, workspace.WorkspaceID, error) {
	if targetProvider.Protocol != llm.ProtocolACP && len(req.ACPConfigOverrides) > 0 {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{},
			turncontrol.Invalid("acp_config_overrides", apperr.ViolationNotAllowed, "acp_config_overrides is only valid for ACP providers")
	}
	sameProvider := req.ProviderID.IsZero() || req.ProviderID == parentSettings.ProviderID
	model, err := selectSubagentModel(parentSettings, targetProvider, sameProvider, req)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	settings, spec, err := turncontrol.ResolveSettingsFromView(targetProvider, model)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	if err = mergeSpawnACPOverrides(&settings, &parentSettings, sameProvider, req.Model, req.ACPConfigOverrides); err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	applySubagentTuning(&settings, parentSettings, sameProvider, req)

	wsID, err := bindChildDirectory(&settings, parentSettings, req)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	if err = turncontrol.ValidateModelSettings(settings, spec); err != nil {
		return domain.LlmSettingsSnapshotPayload{}, workspace.WorkspaceID{}, err
	}
	return settings, wsID, nil
}

func selectSubagentModel(
	parentSettings domain.LlmSettingsSnapshotPayload,
	targetProvider store.ProviderView,
	sameProvider bool,
	req op.SpawnSubagentRequest,
) (string, error) {
	if req.Model != "" {
		return req.Model, nil
	}
	if targetProvider.Protocol == llm.ProtocolACP && len(req.ACPConfigOverrides) > 0 {
		overrideModel, hasModel, err := peekNormalizedModelOverride(req.ACPConfigOverrides)
		if err != nil {
			return "", err
		}
		if hasModel {
			return overrideModel, nil
		}
	}
	if sameProvider {
		return parentSettings.Model, nil
	}
	return "", nil
}

func applySubagentTuning(
	settings *domain.LlmSettingsSnapshotPayload,
	parentSettings domain.LlmSettingsSnapshotPayload,
	sameProvider bool,
	req op.SpawnSubagentRequest,
) {
	sameTarget := sameProvider && settings.Model == parentSettings.Model && settings.Protocol == parentSettings.Protocol
	if req.ReasoningEffort != nil {
		settings.ReasoningEffort = *req.ReasoningEffort
	} else if sameTarget {
		settings.ReasoningEffort = parentSettings.ReasoningEffort
		settings.ThinkingBudgetTokens = parentSettings.ThinkingBudgetTokens
	}
	if req.ServiceTier != nil {
		settings.ServiceTier = *req.ServiceTier
	} else if sameTarget {
		settings.ServiceTier = parentSettings.ServiceTier
	}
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
		ACPConfigOverrides:   maps.Clone(req.ACPConfigOverrides),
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
	if req.Clock != nil && *req.Clock != 0 {
		return nil, turncontrol.Conflict()
	}
	trimmedName, err := validateSpawnTitle(req.Name)
	if err != nil {
		return nil, err
	}
	targetConv, targetSessionID, messageID, err := validateRootSpawnIDs(caller, origin, req)
	if err != nil {
		return nil, err
	}
	cmd, err := s.buildRootSpawnSubmission(ctx, caller, origin, req, messageID, trimmedName)
	if err != nil {
		return nil, managedWriteError(err)
	}
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: targetSessionID}
	wake, err := s.admit(ctx, key, caller.ActorID, targetConv, cmd)
	if err != nil {
		return nil, managedWriteError(err)
	}
	if wake {
		if wakeErr := turncontrol.Wake(ctx, s.enqueue, key, cmd.reason); wakeErr != nil {
			return nil, managedAskUnknown()
		}
	}
	return marshalRootSpawnReceipt(messageID, targetConv, targetSessionID, trimmedName)
}

func (s *Operator) buildRootSpawnSubmission(
	ctx context.Context,
	caller op.ManagedAskCaller,
	origin managedAskView,
	req op.ManagedRequest,
	messageID, trimmedName string,
) (submission, error) {
	provID, model, requireACP, wsIDPtr, err := s.resolveRootSpawnTarget(ctx, caller, origin, req)
	if err != nil {
		return submission{}, err
	}
	var dirPtr *string
	if req.WorkingDirectory != "" {
		dirPtr = new(req.WorkingDirectory)
	}
	input := &op.InputCommand{
		Text:               req.Message,
		ProviderID:         provID,
		Model:              model,
		ReasoningEffort:    (*llm.ReasoningEffort)(req.ReasoningEffort),
		ServiceTier:        (*llm.ServiceTier)(req.ServiceTier),
		WorkspaceID:        wsIDPtr,
		WorkingDirectory:   dirPtr,
		ACPConfigOverrides: maps.Clone(req.ACPConfigOverrides),
	}
	cmd, err := newSubmission(messageID, 0, input)
	if err != nil {
		return submission{}, err
	}
	cmd.bindingAuthority = bindingAuthorityVerifiedManagedMember
	cmd.executionID = caller.ExecutionID
	cmd.initialTitle = trimmedName
	cmd.requireACP = requireACP
	intentBytes, err := json.Marshal(struct {
		ExecutionID string `json:"execution_id"`
		RevertClock int64  `json:"revert_clock"`
		Root        bool   `json:"root"`
		Title       string `json:"title,omitzero"`
		Input       string `json:"input"`
	}{
		ExecutionID: caller.ExecutionID,
		RevertClock: origin.session.RevertClock,
		Root:        true,
		Title:       trimmedName,
		Input:       cmp.Or(cmd.control.Intent, cmd.control.Payload),
	}, json.Deterministic(true))
	if err != nil {
		return submission{}, err
	}
	cmd.control.Intent = string(intentBytes)
	return cmd, nil
}

func marshalRootSpawnReceipt(messageID string, targetConv uuid.UUID, targetSessionID public.SessionID, name string) ([]byte, error) {
	var completionEventID string
	if ev, evErr := eventbuspub.SessionCompleted(targetSessionID); evErr == nil {
		completionEventID = ev.String()
	}
	return json.Marshal(struct {
		Status            string `json:"status"`
		MessageID         string `json:"message_id"`
		AgentID           string `json:"agent_id"`
		ConversationID    string `json:"conversation_id"`
		SessionID         string `json:"session_id,omitzero"`
		RootAgentID       string `json:"root_agent_id"`
		Name              string `json:"name,omitzero"`
		CompletionEventID string `json:"completion_event_id,omitzero"`
	}{
		Status:            "admitted",
		MessageID:         messageID,
		AgentID:           targetConv.String(),
		ConversationID:    targetConv.String(),
		SessionID:         targetSessionID.String(),
		RootAgentID:       targetConv.String(),
		Name:              name,
		CompletionEventID: completionEventID,
	})
}

func validateRootSpawnIDs(caller op.ManagedAskCaller, origin managedAskView, req op.ManagedRequest) (uuid.UUID, public.SessionID, string, error) {
	targetStr := req.Target
	if targetStr == "" {
		targetStr = uuid.NewV7().String()
	}
	targetConv, err := uuid.Parse(targetStr)
	if err != nil || targetConv == uuid.Nil() || targetConv.String() != targetStr || targetConv == origin.conversation {
		return uuid.Nil(), public.SessionID{}, "", managedAskDenied()
	}
	sid, err := turncontrol.SessionID(caller.TenantID, caller.ActorID, targetStr)
	if err != nil {
		return uuid.Nil(), public.SessionID{}, "", err
	}
	msgID := req.MessageID
	if msgID == "" {
		msgID = uuid.NewV7().String()
	} else if turnview.CustomerMessageID(msgID) != msgID {
		return uuid.Nil(), public.SessionID{}, "", turncontrol.Invalid("message_id", apperr.ViolationInvalidFormat, "expected a canonical message UUID")
	}
	return targetConv, sid, msgID, nil
}

func (s *Operator) resolveRootSpawnTarget(
	ctx context.Context,
	caller op.ManagedAskCaller,
	origin managedAskView,
	req op.ManagedRequest,
) (llm.ProviderID, string, bool, *string, error) {
	requireACP := req.ACPClient != ""
	rawProv := cmp.Or(req.ACPClient, req.Provider)
	provID, model, err := s.resolveRootSpawnProvider(ctx, caller, origin, rawProv, req)
	if err != nil {
		return llm.ProviderID{}, "", false, nil, err
	}
	var wsPtr *string
	if req.WorkspaceID != "" {
		wsPtr = new(req.WorkspaceID)
	} else if req.WorkingDirectory != "" {
		envID, envErr := s.resolveRootACPEnvironment(ctx, caller, provID, model)
		if envErr != nil {
			return llm.ProviderID{}, "", false, nil, envErr
		}
		if envID != "" {
			wsPtr = &envID
		}
	}
	return provID, model, requireACP, wsPtr, nil
}

func (s *Operator) resolveRootSpawnProvider(
	ctx context.Context,
	caller op.ManagedAskCaller,
	origin managedAskView,
	rawProv string,
	req op.ManagedRequest,
) (llm.ProviderID, string, error) {
	if rawProv != "" {
		parsed, err := llm.ParseProviderID(rawProv)
		if err != nil {
			return llm.ProviderID{}, "", turncontrol.Invalid("provider_id", apperr.ViolationInvalidFormat, "invalid provider identifier")
		}
		return parsed, req.Model, nil
	}
	var parentSettings domain.LlmSettingsSnapshotPayload
	err := db.WithinTenantActorRead(ctx, s.pool, caller.TenantID, caller.ActorID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		parentSettings, readErr = turncontrol.SettingsAtHead(rCtx, s.store, r, origin.session)
		return readErr
	})
	if err != nil {
		return llm.ProviderID{}, "", err
	}
	model := req.Model
	if model == "" {
		if _, hasOverride, ovErr := peekNormalizedModelOverride(req.ACPConfigOverrides); ovErr != nil {
			return llm.ProviderID{}, "", ovErr
		} else if !hasOverride {
			model = parentSettings.Model
		}
	}
	return parentSettings.ProviderID, model, nil
}

func (s *Operator) resolveRootACPEnvironment(
	ctx context.Context,
	caller op.ManagedAskCaller,
	provID llm.ProviderID,
	model string,
) (string, error) {
	var view store.ProviderView
	if err := db.SingleTenantActorRead(ctx, s.pool, caller.TenantID, caller.ActorID, func(rCtx context.Context, r db.Reader) error {
		var loadErr error
		view, loadErr = s.store.GetProvider(rCtx, r, caller.TenantID, provID)
		return loadErr
	}); err != nil {
		return "", err
	}
	if view.Protocol != llm.ProtocolACP {
		return "", nil
	}
	resolved, _, err := turncontrol.ResolveSettingsFromView(view, model)
	if err != nil {
		return "", err
	}
	if resolved.Cwd != nil {
		return resolved.Cwd.EnvironmentID, nil
	}
	return "", nil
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

func needsAncestorCheck(origin, target managedAskView) bool {
	return origin.session.ID != target.session.ID &&
		(origin.session.ParentSessionID != nil || origin.session.SessionType == domain.SessionTypeSubagent)
}

func (s *Operator) checkNotAncestorControl(ctx context.Context, caller op.ManagedAskCaller, origin, target managedAskView) error {
	if !needsAncestorCheck(origin, target) {
		return nil
	}
	return db.SingleTenantRead(ctx, s.pool, caller.TenantID, func(ctx context.Context, r db.Reader) error {
		return s.rejectAncestor(ctx, r, origin, target)
	})
}

func (s *Operator) rejectAncestor(ctx context.Context, r db.Reader, origin, target managedAskView) error {
	isAnc, err := s.store.IsSessionAncestor(ctx, r, origin.session.TenantID, origin.session.ID, target.session.ID)
	if errors.Is(err, store.ErrTurnConflict) {
		return managedAskDenied()
	}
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

func bindChildDirectory(settings *domain.LlmSettingsSnapshotPayload, parentSettings domain.LlmSettingsSnapshotPayload, req op.SpawnSubagentRequest) (workspace.WorkspaceID, error) {
	return bindSpawnWorkspace(settings, &parentSettings, req.WorkspaceID, req.WorkingDirectory)
}

func (s *Operator) childProvider(ctx context.Context, tenant, actor uuid.UUID, parent domain.Session, req op.SpawnSubagentRequest) (domain.LlmSettingsSnapshotPayload, store.ProviderView, error) {
	var (
		parentSettings domain.LlmSettingsSnapshotPayload
		targetProvider store.ProviderView
		hasProvider    bool
	)
	err := db.WithinTenantActorRead(ctx, s.pool, tenant, actor, func(rCtx context.Context, r db.Reader) error {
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

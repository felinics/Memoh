package sessionoperator

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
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

const (
	managedSpawn          = "session spawn"
	managedSessionSubmit  = "session submit"
	managedSessionCommit  = "session commit"
	managedAgentSpawn     = "agent spawn"
	managedAgentList      = "agent list"
	managedAgentThrow     = "agent throw"
	managedSubmit         = "agent submit"
	managedCommit         = "agent commit"
	managedResume         = "agent resume"
	managedConfigSet      = "agent config set"
	managedStop           = "agent stop"
	managedCompact        = "agent compact"
	managedRevert         = "agent revert"
	managedScheduleCreate = "schedule create"
	managedScheduleList   = "schedule list"
	managedScheduleUpdate = "schedule update"
	managedScheduleDelete = "schedule delete"
	managedEventAwait     = "event await"
)

var _ op.ManagedCommands = (*Operator)(nil)

type managedUploadError struct{ error }

func (e managedUploadError) Unwrap() error { return e.error }

// ManagedCommand accepts only the credential for the originating execution.
// ToolService checks the member's live permissions before use and delivery.
func (s *Operator) ManagedCommand(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedRequest) ([]byte, error) {
	timeout := managedAskTimeout
	switch req.Path {
	case managedEventAwait:
		if req.Target != "" {
			return nil, managedAskDenied()
		}
	case managedMCPAdd, managedMCPEnable, managedMCPReconnect, managedMCPToolCall:
		timeout = toolipc.MCPTimeout
	}
	if req.Path != managedEventAwait {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if !managedToolCredential(ctx, caller, req.Path) {
		return nil, managedAskDenied()
	}
	req.Path = managedQueryPath(req.Path)
	// A receipt selector pins the original command, not the live execution.
	live := req
	if usesControlRevision(req) {
		live.RevertClock = nil
	}
	originRevision := live.RevertClock
	if req.Target != "" && req.Path != managedSpawn && req.Path != managedAgentSpawn {
		originRevision = nil
	}
	origin, err := s.readManagedAsk(ctx, caller, nil, originRevision)
	if err != nil {
		return nil, err
	}
	view, err := s.resolveManagedView(ctx, caller, origin, live)
	if err != nil {
		return nil, err
	}
	return s.dispatchManaged(ctx, caller, origin, view, req)
}

// Resolve session queries before choosing the revision and authorized target.
func managedQueryPath(name string) string {
	switch name {
	case "session status":
		return managedStatus
	case "session history":
		return managedRead
	case "session config get":
		return managedConfigGet
	default:
		return name
	}
}

func usesControlRevision(req op.ManagedRequest) bool {
	switch req.Path {
	case managedConfigGet:
		return req.CommandID != ""
	case managedStatus:
		return req.RevertCommand != "" || req.CompactCommand != ""
	default:
		return req.Path == managedRevert
	}
}

func (s *Operator) dispatchManaged(ctx context.Context, caller op.ManagedAskCaller, origin, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	switch req.Path {
	case managedAgentSpawn:
		return s.managedAgentSpawn(ctx, caller, origin, req)
	case managedAgentThrow:
		return s.managedAgentThrow(ctx, caller, origin, req)
	case managedEventAwait:
		return s.managedEventAwait(ctx, caller, origin, req)
	case managedProviderList, managedProviderGet, managedProviderModels, managedProbe,
		managedACPEnvs, managedACPClientList, managedACPClientAdd, managedACPClientProbe,
		managedACPClientUsage, managedACPClientDelete, managedACPClientTransferScope:
		return s.managedProvider(ctx, caller, req)
	case managedMCPList, managedMCPStatus, managedMCPAdd, managedMCPRemove,
		managedMCPEnable, managedMCPDisable, managedMCPReconnect, managedMCPTransferScope,
		managedMCPToolHelp, managedMCPToolCall:
		return s.managedMCP(ctx, caller, req)
	case managedScheduleList:
		return s.managedSchedule(ctx, caller, view, req)
	case managedScheduleCreate, managedScheduleUpdate, managedScheduleDelete:
		if err := s.checkNotAncestorControl(ctx, caller, origin, view); err != nil {
			return nil, err
		}
		return s.managedSchedule(ctx, caller, view, req)
	case managedList, managedSQL, managedAgentList, managedRead, managedStatus, managedIndex, managedUsage, managedConfigGet:
		o := observer{svc: s, tenant: caller.TenantID, actor: caller.ActorID}
		return o.managedRead(ctx, view, req)
	case managedSpawn, managedSessionSubmit, managedSessionCommit, managedSubmit, managedCommit, managedResume, managedCompact, managedConfigSet, managedStop, managedRevert:
		if req.Path != managedSpawn {
			if err := s.checkNotAncestorControl(ctx, caller, origin, view); err != nil {
				return nil, err
			}
		}
		return s.managedWrite(ctx, caller, view, req)
	case managedRename, managedArchive, managedUnarchive:
		return s.managedDirectoryWrite(ctx, caller, origin, view, req)
	default:
		return nil, managedAskDenied()
	}
}

func (s *Operator) resolveManagedView(ctx context.Context, caller op.ManagedAskCaller, origin managedAskView, req op.ManagedRequest) (managedAskView, error) {
	if req.Path == managedSpawn || req.Path == managedAgentSpawn || req.Path == managedAgentThrow ||
		req.Target == "" || req.Target == origin.conversation.String() || req.Target == origin.session.ID.String() {
		if req.Path != managedSpawn && req.Path != managedAgentSpawn && req.RevertClock != nil && *req.RevertClock != origin.session.RevertClock {
			return managedAskView{}, turncontrol.Conflict()
		}
		return origin, nil
	}
	switch req.Path {
	case managedRead, managedStatus, managedIndex, managedUsage, managedConfigGet,
		managedSessionSubmit, managedSessionCommit, managedSubmit, managedCommit, managedResume, managedCompact, managedConfigSet, managedStop, managedRevert,
		managedScheduleCreate, managedScheduleList, managedScheduleUpdate, managedScheduleDelete,
		managedRename, managedArchive, managedUnarchive:
		return s.readOwnedManagedSession(ctx, caller, req.Target, req.RevertClock)
	default:
		return managedAskView{}, managedAskDenied()
	}
}

// readOwnedManagedSession resolves another conversation owned by the same tenant
// and actor (never across tenants or members) for read-only managed queries.
func (s *Operator) readOwnedManagedSession(ctx context.Context, caller op.ManagedAskCaller, target string, revision *int64) (managedAskView, error) {
	var conv uuid.UUID
	id, err := public.ParseSessionID(target)
	if err != nil {
		conv, id, err = parseOwnedTarget(caller, target)
		if err != nil {
			return managedAskView{}, managedAskDenied()
		}
	}
	var view managedAskView
	err = db.WithinTenantReadOpts(ctx, s.pool, caller.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		var readErr error
		view, readErr = s.loadOwnedSession(ctx, r, caller, id, conv, revision)
		return readErr
	})
	if turncontrol.MissingSession(err) || errors.Is(err, store.ErrTurnConflict) {
		return managedAskView{}, managedAskDenied()
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return managedAskView{}, err
	}
	return view, nil
}

func parseOwnedTarget(caller op.ManagedAskCaller, target string) (uuid.UUID, public.SessionID, error) {
	conv, err := uuid.Parse(target)
	if err != nil || conv == uuid.Nil() || conv.String() != target {
		return uuid.Nil(), public.SessionID{}, managedAskDenied()
	}
	id, err := turncontrol.SessionID(caller.TenantID, caller.ActorID, target)
	if err != nil {
		return uuid.Nil(), public.SessionID{}, managedAskDenied()
	}
	return conv, id, nil
}

func (s *Operator) loadOwnedSession(
	ctx context.Context, r db.Reader, caller op.ManagedAskCaller,
	id public.SessionID, conv uuid.UUID, revision *int64,
) (managedAskView, error) {
	session, err := s.store.GetSession(ctx, r, caller.TenantID, id)
	if err != nil {
		return managedAskView{}, err
	}
	actor, conversation, err := s.store.ManagedAskOwner(ctx, r, session)
	if err != nil {
		return managedAskView{}, err
	}
	derived, deriveErr := turncontrol.SessionID(caller.TenantID, caller.ActorID, conversation.String())
	if deriveErr != nil || derived != id || session.TenantID != caller.TenantID || actor != caller.ActorID || (conv != uuid.Nil() && conversation != conv) {
		return managedAskView{}, managedAskDenied()
	}
	if revision != nil && *revision != session.RevertClock {
		return managedAskView{}, turncontrol.Conflict()
	}
	return managedAskView{session: session, conversation: conversation}, nil
}

func managedToolCredential(ctx context.Context, caller op.ManagedAskCaller, path string) bool {
	ac, ok := authctx.FromContext(ctx)
	if !ok || ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine ||
		ac.TenantSuspended || ac.TenantID != caller.TenantID || len(ac.Permissions) != 1 {
		return false
	}
	permission := workspace.PermTool
	switch path {
	case managedProviderList, managedProviderGet, managedProviderModels, managedACPEnvs, managedACPClientList, managedACPClientUsage:
		permission = public.PermProvidersRead
	case managedProbe, managedACPClientAdd, managedACPClientProbe, managedACPClientDelete, managedACPClientTransferScope:
		permission = public.PermProvidersWrite
	}
	return ac.Permissions[0] == permission && ac.CredentialID == "tool:"+caller.ExecutionID &&
		workspace.ExecutionIDFromUUID(ac.ActorID).String() == caller.ExecutionID
}

func (s *Operator) managedWrite(ctx context.Context, caller op.ManagedAskCaller, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	if req.Path == managedStop && req.MessageID == "" {
		return s.managedStopActive(ctx, caller, view, req)
	}
	if req.MessageID == "" || turnview.CustomerMessageID(req.MessageID) != req.MessageID {
		return nil, turncontrol.Invalid("message_id", apperr.ViolationInvalidFormat, "expected a canonical message UUID")
	}
	switch req.Path {
	case managedRevert, managedCompact, managedConfigSet:
		return s.managedControl(ctx, caller, view, req)
	default:
		return s.managedMessage(ctx, caller, view, req)
	}
}

func (s *Operator) managedControl(ctx context.Context, caller op.ManagedAskCaller, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	if req.Path == managedRevert {
		if req.Resume == nil || req.UntilExclusive < 2 {
			return nil, turncontrol.Conflict()
		}
		revision := view.session.RevertClock
		if req.RevertClock != nil {
			revision = *req.RevertClock
		}
		result, err := s.rewind(ctx, store.TurnKey{TenantID: caller.TenantID, SessionID: view.session.ID}, caller.ActorID, op.RevertRequest{
			CommandID: req.MessageID, ConversationID: view.conversation.String(), ExpectedRevertClock: revision,
			TargetCommitIndex: req.UntilExclusive - 1, Resume: *req.Resume,
		}, caller.ExecutionID)
		if err != nil {
			return nil, managedWriteError(err)
		}
		return managedControlReceipt(result)
	}
	clock := view.session.TurnClock
	if req.Clock != nil {
		clock = *req.Clock
	}
	cmd, err := managedSubmission(caller, req, nil, clock, view.session.RevertClock)
	if err != nil {
		return nil, err
	}
	admission, err := s.submitModelControl(ctx, store.TurnKey{TenantID: caller.TenantID, SessionID: view.session.ID}, caller.ActorID, view.conversation, cmd)
	if err != nil {
		return nil, managedWriteError(err)
	}
	if admission.Receipt == nil {
		return managedReceipt("admitted", req, view.session.ID)
	}
	return managedControlReceipt(*admission.Receipt)
}

func (s *Operator) managedMessage(ctx context.Context, caller op.ManagedAskCaller, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	// A caller may have lost the admission response before the worker advanced
	// the turn. A stale explicit clock can recover a receipt, never enqueue.
	if req.Path != managedSpawn && req.Path != managedStop && req.Clock != nil && *req.Clock != view.session.TurnClock {
		return s.recoverManagedAdmission(ctx, caller, view, req)
	}
	key, conversation, clock, err := managedTarget(caller, view, req)
	if err != nil {
		return nil, err
	}
	if req.Path == managedStop {
		fence := view.session.Fence()
		err = s.stopMessage(ctx, key, req.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}, &fence)
		if err != nil {
			return nil, managedWriteError(err)
		}
		return managedReceipt("cancel_requested", req, public.SessionID{})
	}
	return s.managedSubmitWrite(ctx, caller, view, key, conversation, clock, req)
}

func (s *Operator) managedSubmitWrite(ctx context.Context, caller op.ManagedAskCaller, view managedAskView, key store.TurnKey, conversation uuid.UUID, clock int64, req op.ManagedRequest) ([]byte, error) {
	cmd, err := s.prepareManagedSubmit(caller, req, clock, view.session.RevertClock)
	if err != nil {
		return nil, err
	}
	wake, err := s.admit(ctx, key, caller.ActorID, conversation, cmd)
	if err != nil {
		return nil, managedWriteError(err)
	}
	return s.managedAdmission(ctx, key, cmd.reason, wake, req)
}

func (s *Operator) managedStopActive(ctx context.Context, caller op.ManagedAskCaller, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: view.session.ID}
	live, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return nil, managedWriteError(err)
	}
	targetID := turnview.CustomerMessageID(activeTarget(live))
	if targetID != "" {
		req.MessageID = targetID
		fence := view.session.Fence()
		if err = s.stopMessage(ctx, key, targetID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}, &fence); err != nil {
			return nil, managedWriteError(err)
		}
		return managedReceipt("cancel_requested", req, public.SessionID{})
	}
	return s.managedStopTurnTarget(ctx, key, view, live)
}

func (s *Operator) managedStopTurnTarget(ctx context.Context, key store.TurnKey, view managedAskView, live store.TurnSnapshot) ([]byte, error) {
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
	reason := domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}
	if err = s.turns.CancelTurn(ctx, key, store.TurnTarget{
		RevertClock: target.RevertClock, TurnClock: target.TurnClock,
	}, auth, stopID, reason); err != nil {
		return nil, managedWriteError(err)
	}
	if err = turncontrol.Wake(ctx, s.enqueue, key, domain.WakeupReasonStop); err != nil {
		return nil, managedAskUnknown()
	}
	return json.Marshal(struct {
		Status      string `json:"status"`
		RevertClock int64  `json:"revert_clock"`
		TurnClock   int64  `json:"turn_clock"`
	}{"cancel_requested", target.RevertClock, target.TurnClock})
}

func (s *Operator) recoverManagedAdmission(ctx context.Context, caller op.ManagedAskCaller, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: view.session.ID}
	cmd, err := s.prepareManagedSubmit(caller, req, *req.Clock, view.session.RevertClock)
	if err != nil {
		return nil, err
	}
	prior, err := s.checkAdmission(ctx, key, cmd)
	if err != nil {
		return nil, managedWriteError(err)
	}
	if !prior.Admitted {
		return nil, turncontrol.Conflict()
	}
	return s.managedAdmission(ctx, key, cmd.reason, !prior.Consumed, req)
}

func (s *Operator) managedAdmission(ctx context.Context, key store.TurnKey, reason domain.WakeupReason, wake bool, req op.ManagedRequest) ([]byte, error) {
	if wake {
		if err := turncontrol.Wake(ctx, s.enqueue, key, reason); err != nil {
			return nil, managedAskUnknown()
		}
	}
	return managedReceipt("admitted", req, key.SessionID)
}

func managedTarget(caller op.ManagedAskCaller, view managedAskView, req op.ManagedRequest) (store.TurnKey, uuid.UUID, int64, error) {
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: view.session.ID}
	conversation, clock := view.conversation, view.session.TurnClock
	if req.Path == managedSpawn {
		target, err := uuid.Parse(req.Target)
		if err != nil || target == uuid.Nil() || target.String() != req.Target || target == conversation {
			return store.TurnKey{}, uuid.Nil(), 0, managedAskDenied()
		}
		key.SessionID, err = turncontrol.SessionID(caller.TenantID, caller.ActorID, req.Target)
		if err != nil {
			return store.TurnKey{}, uuid.Nil(), 0, err
		}
		conversation, clock = target, 0
	}
	if req.Clock != nil && *req.Clock != clock {
		return store.TurnKey{}, uuid.Nil(), 0, turncontrol.Conflict()
	}
	return key, conversation, clock, nil
}

// The execution and revision participate in receipt identity, not the live owner.
// A spawn opens an ordinary new conversation with no inherited workspace or clocks.
// An ACP client still runs in its own workspace, which the member must be able to use.
func managedSubmission(caller op.ManagedAskCaller, req op.ManagedRequest, attachments []op.Attachment, clock, revision int64) (submission, error) {
	action, err := managedAction(req, attachments)
	if err != nil {
		return submission{}, err
	}
	cmd, err := newSubmission(req.MessageID, clock, action)
	if err != nil {
		return submission{}, err
	}
	if cmd.input != nil {
		cmd.executionID = caller.ExecutionID
	}
	cmd.control.Intent = "tool:" + caller.ExecutionID + ":" + strconv.FormatInt(revision, 10) + ":" +
		cmp.Or(cmd.control.Intent, cmd.control.Payload)
	if req.Path == managedSpawn {
		cmd.managedMember, cmd.requireACP = true, req.ACPClient != ""
		return cmd, nil
	}
	cmd.managedRevertClock = &revision
	if req.Clock == nil {
		cmd.managedImplicitClock = true
		cmd.control.Intent = "implicit:" + cmd.control.Intent
	}
	if cmd.command != nil {
		err = cmd.encodeInput(turncontrol.Input{Command: cmd.command})
	}
	return cmd, err
}

func managedAction(req op.ManagedRequest, attachments []op.Attachment) (op.Command, error) {
	switch req.Path {
	case managedSessionSubmit, managedSubmit:
		return &op.InputCommand{Text: req.Message, Attachments: attachments}, nil
	case managedCommit, managedSessionCommit:
		return &op.ProgressCommand{Text: req.Message}, nil
	case managedResume:
		return &op.ResumeCommand{}, nil
	case managedCompact:
		return &op.CompactCommand{Resume: req.Resume}, nil
	case managedConfigSet, managedSpawn:
		// Both can select a provider. A spawn requires one, but never a workspace.
	default:
		return nil, managedAskDenied()
	}
	var provider llm.ProviderID
	if raw := cmp.Or(req.Provider, req.ACPClient); raw != "" || req.Path == managedSpawn {
		id, err := llm.ParseProviderID(raw)
		if err != nil {
			return nil, turncontrol.Invalid("provider_id", apperr.ViolationInvalidFormat, "invalid provider identifier")
		}
		provider = id
	}
	tier := (*llm.ServiceTier)(req.ServiceTier)
	if req.Path == managedSpawn {
		return &op.InputCommand{
			Text: req.Message, ProviderID: provider, Model: req.Model,
			ReasoningEffort: (*llm.ReasoningEffort)(req.ReasoningEffort), ServiceTier: tier,
			ACPConfigOverrides: req.ACPConfigOverrides,
		}, nil
	}
	config := &op.ConfigCommand{
		ProviderID:                provider,
		Model:                     req.Model,
		ServiceTier:               tier,
		Resume:                    req.Resume,
		ACPConfigOverrides:        req.ACPConfigOverrides,
		ReplaceACPConfigOverrides: req.ReplaceACPConfigOverrides,
	}
	if req.ReasoningEffort != nil {
		config.ReasoningEffort = llm.ReasoningEffort(*req.ReasoningEffort)
	}
	if req.ThinkingBudget != nil {
		config.ThinkingBudgetTokens = new(int(*req.ThinkingBudget))
	}
	return config, nil
}

func managedWriteError(err error) error {
	// Uploads fail before enqueue. A coordination failure can follow acceptance.
	if upload, ok := errors.AsType[managedUploadError](err); ok {
		return upload.error
	}
	if failure, ok := errors.AsType[*apperr.Error](controlError(err)); ok {
		switch failure.Kind {
		case apperr.KindConflict, apperr.KindInvalidInput, apperr.KindPermissionDenied, apperr.KindPrecondition, apperr.KindResourceExhausted, apperr.KindNotFound:
			return apperr.New(failure.Kind, failure.Code, "managed command rejected")
		default:
			// Coordination failures may follow a committed write.
		}
	}
	return managedAskUnknown()
}

func managedControlReceipt(result op.ControlReceipt) ([]byte, error) {
	return json.Marshal(struct {
		op.ControlReceipt
		MessageID string `json:"message_id"`
	}{result, result.CommandID})
}

func managedReceipt(status string, req op.ManagedRequest, sessionID public.SessionID) ([]byte, error) {
	var conversation, completionEventID string
	if req.Path == managedSpawn {
		conversation = req.Target
		if ev, err := eventbuspub.SessionCompleted(sessionID); err == nil {
			completionEventID = ev.String()
		}
	}
	return json.Marshal(struct {
		Status            string `json:"status"`
		MessageID         string `json:"message_id"`
		ConversationID    string `json:"conversation_id,omitzero"`
		CompletionEventID string `json:"completion_event_id,omitzero"`
	}{status, req.MessageID, conversation, completionEventID})
}

func (s *Operator) prepareManagedSubmit(caller op.ManagedAskCaller, req op.ManagedRequest, clock, revision int64) (submission, error) {
	if (req.Path != managedSessionSubmit && req.Path != managedSubmit) || (req.File == "" && len(req.FileData) == 0) {
		return managedSubmission(caller, req, nil, clock, revision)
	}
	attachment, data, err := prepareManagedFile(&req)
	if err != nil {
		return submission{}, err
	}
	if len(data) == 0 {
		return managedSubmission(caller, req, nil, clock, revision)
	}
	if s.mediaStore == nil {
		if len(data) > media.MaxInlineDataURLBytes {
			return submission{}, apperr.FieldError("workspace.invalid_file", "media exceeds inline size limit", "file", apperr.ViolationMaxValue, "media exceeds inline size limit")
		}
		attachment.URL = media.FormatDataURL(attachment.MIMEType, data)
	}
	cmd, err := managedSubmission(caller, req, []op.Attachment{attachment}, clock, revision)
	if err == nil && s.mediaStore != nil {
		// The intent already includes the text and normalized metadata. Bind the
		// validated bytes now and allocate the random object key only on admission.
		digest := sha256.Sum256(data)
		cmd.control.Intent += ":sha256:" + hex.EncodeToString(digest[:])
		cmd.managedUpload = data
	}
	return cmd, err
}

// A short text file without a message supplies the message itself.
func prepareManagedFile(req *op.ManagedRequest) (op.Attachment, []byte, error) {
	if len(req.FileData) == 0 {
		return op.Attachment{}, nil, apperr.FieldError("workspace.invalid_file", "file payload is empty", "file", apperr.ViolationRequired, "file payload must not be empty")
	}
	name := media.SanitizeFilename(cmp.Or(req.FileName, path.Base(strings.ReplaceAll(req.File, "\\", "/"))))
	if media.DetectImageMIME(req.FileData) != "" {
		processed, err := media.ValidateAndProcessImage(req.FileData, req.Detail)
		if err != nil {
			return op.Attachment{}, nil, apperr.WrapFieldError(err, "workspace.invalid_file", "invalid image file", "file", apperr.ViolationInvalidFormat, "invalid image file")
		}
		return op.Attachment{
			Kind: media.KindImage, MIMEType: processed.MIMEType, Name: name, Detail: processed.Detail, SizeBytes: processed.SizeBytes,
		}, processed.Data, nil
	}
	if req.Detail != "" {
		return op.Attachment{}, nil, apperr.FieldError("workspace.invalid_file", "--detail is only supported for image files", "detail", apperr.ViolationNotAllowed, "detail is only supported for image files")
	}
	contentType := "text/plain"
	switch {
	case bytes.HasPrefix(req.FileData, []byte("%PDF-")):
		contentType = "application/pdf"
	case !utf8.Valid(req.FileData) || bytes.ContainsRune(req.FileData, 0):
		return op.Attachment{}, nil, apperr.FieldError("workspace.invalid_file", "unsupported file type", "file", apperr.ViolationNotAllowed, "unsupported file type")
	case req.Message == "" && len(req.FileData) <= toolipc.MaxStream && strings.TrimSpace(string(req.FileData)) != "":
		req.Message = string(req.FileData)
		return op.Attachment{}, nil, nil
	}
	validated, err := media.ValidateAttachmentBytes(name, contentType, req.FileData)
	if err != nil {
		return op.Attachment{}, nil, apperr.WrapFieldError(err, "workspace.invalid_file", "invalid attachment file", "file", apperr.ViolationInvalidFormat, "invalid attachment file")
	}
	return op.Attachment{
		Kind: validated.Kind, MIMEType: validated.MIMEType, Name: validated.Name, SizeBytes: validated.SizeBytes,
	}, validated.Data, nil
}

func (s *Operator) persistManagedAttachment(ctx context.Context, tenantID uuid.UUID, cmd *submission) error {
	attachment := &cmd.input.Attachments[0]
	key, err := s.mediaStore.Put(ctx, tenantID, media.ScopeMedia, attachment.MIMEType, cmd.managedUpload)
	if err != nil {
		return managedUploadError{err}
	}
	attachment.StorageKey = key
	return nil
}

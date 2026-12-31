package sessionoperator

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	bindingAuthorityCustomer bindingAuthority = iota
	bindingAuthorityVerifiedManagedMember
)

type bindingAuthority uint8

type submission struct {
	control store.TurnControl
	// legacyInputIntent preserves the pre-normalization opening JSON for
	// untagged receipt lookups without changing the normalized intent written
	// to new receipts or managed command wrappers.
	legacyInputIntent    string
	reason               domain.WakeupReason
	input                *op.InputCommand
	answer               *op.AnswerCommand
	workspaceID          workspace.WorkspaceID
	command              *turncontrol.Command
	executionID          string
	managedUpload        []byte
	managedRevertClock   *int64
	managedImplicitClock bool
	managedParentAnswer  bool
	bindingAuthority     bindingAuthority
	initialTitle         string
	// managedMember opens a conversation for the execution's verified member,
	// whose workspace access is checked in place of a customer login.
	managedMember bool
	requireACP    bool
	// openingActor is the verified member for provider reads, including
	// receipt lookups after a concurrent opening wins admission.
	openingActor uuid.UUID
	validatedACP bool
}

// SubmitControl acknowledges the queued intent, not the worker's result.
func (s *Operator) SubmitControl(ctx context.Context, req op.Submission) (op.Admission, error) {
	key, id, err := s.writeTarget(ctx, req.TenantID, req.ActorID, req.ConversationID, req.MessageID)
	if err != nil {
		return op.Admission{}, err
	}
	if input, ok := req.Action.(*op.InputCommand); ok && input != nil && len(input.Attachments) > 0 {
		validated, valErr := s.validateSubmittedAttachments(ctx, req.TenantID, input.Attachments)
		if valErr != nil {
			return op.Admission{}, valErr
		}
		copied := *input
		copied.Attachments = validated
		req.Action = &copied
	}
	cmd, err := newSubmission(id, req.ExpectedTurnClock, req.Action)
	if err != nil {
		return op.Admission{}, err
	}
	if err = setLegacyOpeningIntent(&cmd); err != nil {
		return op.Admission{}, err
	}
	conversation, _ := uuid.Parse(req.ConversationID)
	if cmd.tracked() {
		return s.submitModelControl(ctx, key, req.ActorID, conversation, cmd)
	}
	wake, err := s.admit(ctx, key, req.ActorID, conversation, cmd)
	if err != nil {
		return op.Admission{}, controlError(err)
	}
	// A failed wakeup cannot undo admission. An exact retry can repair the
	// signal without adding another entry or resolving a different target.
	admission := op.Admission{ConversationID: conversation.String(), MessageID: id}
	if cmd.input != nil && req.ExpectedTurnClock == 0 {
		admission.SessionID = key.SessionID.String()
	}
	if !wake {
		return admission, nil
	}
	return admission, turncontrol.Wake(ctx, s.enqueue, key, cmd.reason)
}

func newSubmission(id string, expected int64, action op.Command) (submission, error) {
	if expected < 0 {
		return submission{}, turncontrol.Invalid("expected_turn_clock", apperr.ViolationMinValue, "turn clock must be non-negative")
	}
	c := store.TurnControl{MessageID: id, ExpectedTurnClock: expected}
	if answer, ok := action.(*op.AnswerCommand); ok {
		if expected == 0 || !answer.ValidTarget() {
			return submission{}, turncontrol.Invalid("answers", apperr.ViolationInvalidFormat, "invalid form response")
		}
		// Redis checks the clock separately. Bind only the queued copy to the
		// submission's clock, never a value supplied inside the answer.
		bound := *answer
		bound.ExpectedTurnClock = 0
		intent, err := json.Marshal(bound, json.Deterministic(true))
		if err != nil {
			return submission{}, turncontrol.Invalid("answers", apperr.ViolationInvalidFormat, "invalid form response")
		}
		c.Intent = string(intent)
		bound.ExpectedTurnClock = expected
		return submission{control: c, answer: &bound, reason: domain.WakeupReasonSteer}, nil
	}
	if input, ok := action.(*op.InputCommand); ok && input != nil {
		cmd := submission{control: c, input: input, reason: domain.WakeupReasonSteer}
		if err := cmd.validateInput(); err != nil {
			return submission{}, err
		}
		intent, err := inputIntent(*input)
		if err != nil {
			return submission{}, err
		}
		cmd.control.Intent = intent
		return cmd, nil
	}
	return controlSubmission(c, action)
}

// Only the caller's selection is stable across retries. The worker receives
// the resolved model and predecessor of the first admission.
func inputIntent(input op.InputCommand) (string, error) {
	if len(input.ACPConfigOverrides) != 0 {
		normalized, err := normalizeSpawnACPOverrides(input.ACPConfigOverrides)
		if err != nil {
			return "", err
		}
		input.ACPConfigOverrides = normalized
	}
	intent, err := json.Marshal(input, json.Deterministic(true))
	return string(intent), err
}

func setLegacyOpeningIntent(cmd *submission) error {
	if cmd.input == nil || cmd.control.ExpectedTurnClock != 0 || len(cmd.input.ACPConfigOverrides) == 0 {
		return nil
	}
	legacy, err := json.Marshal(cmd.input)
	if err != nil {
		return err
	}
	cmd.legacyInputIntent = string(legacy)
	return nil
}

func controlSubmission(c store.TurnControl, action op.Command) (submission, error) {
	cmd, err := turncontrol.NewCommand(action)
	if err != nil {
		return submission{}, err
	}
	reason, err := turncontrol.WakeupReason(cmd)
	if err != nil {
		return submission{}, err
	}
	if cmd.Kind == turncontrol.CommandProgress {
		if _, err = turncontrol.ProgressNote(cmd.Text); err != nil {
			return submission{}, err
		}
	}
	payload, err := json.Marshal(turncontrol.Input{Command: &cmd}, json.Deterministic(true))
	if err != nil {
		return submission{}, err
	}
	c.Payload = string(payload)
	c.SessionScoped = cmd.Kind == turncontrol.CommandCreateAsk
	return submission{control: c, command: &cmd, reason: reason}, nil
}

func (cmd *submission) validateInput() error {
	input, expected := cmd.input, cmd.control.ExpectedTurnClock
	if strings.TrimSpace(input.Text) == "" && len(input.Attachments) == 0 {
		return turncontrol.Invalid("text", apperr.ViolationRequired, "message text is required")
	}
	if expected == 0 && input.ProviderID.IsZero() {
		return turncontrol.Invalid("provider_id", apperr.ViolationInvalidFormat, "invalid provider identifier")
	}
	if expected != 0 && (!input.ProviderID.IsZero() || input.RequireACP || input.Model != "" || input.ReasoningEffort != nil ||
		input.ServiceTier != nil || input.WorkspaceID != nil || input.WorkingDirectory != nil || len(input.ACPConfigOverrides) > 0) {
		return turncontrol.Invalid("expected_turn_clock", apperr.ViolationConflict, "initial settings are only accepted on the first input")
	}
	return cmd.validateWorkspace()
}

func (cmd *submission) validateWorkspace() error {
	input := cmd.input
	if input.WorkspaceID == nil {
		if input.WorkingDirectory != nil {
			return turncontrol.Invalid("workspace_id", apperr.ViolationRequired, "working_directory requires a workspace")
		}
		return nil
	}
	id, err := workspace.ParseWorkspaceID(*input.WorkspaceID)
	if err != nil {
		return turncontrol.Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace identifier")
	}
	if dir := input.WorkingDirectory; dir != nil {
		if len(*dir) > 4096 {
			return turncontrol.Invalid("working_directory", apperr.ViolationMaxLength, "working directory exceeds 4096 bytes")
		}
		if !utf8.ValidString(*dir) || strings.TrimSpace(*dir) == "" || strings.ContainsRune(*dir, 0) {
			return turncontrol.Invalid("working_directory", apperr.ViolationInvalidFormat, "expected a nonblank UTF-8 path without NUL")
		}
	}
	cmd.workspaceID = id
	return nil
}

// The receipt precedes any branch on mutable state. Finish each domain's
// PostgreSQL reads and release its connection before committing admission via
// Redis CAS. The worker reconciles any concurrent turn transition under its PG lock.
func (s *Operator) admit(ctx context.Context, key store.TurnKey, actor, conversation uuid.UUID, cmd submission) (bool, error) {
	if cmd.input != nil && cmd.control.ExpectedTurnClock == 0 {
		cmd.openingActor = actor
	}
	state, lookupErr := s.checkAdmission(ctx, key, cmd)
	if lookupErr != nil {
		return false, lookupErr
	}
	if state.Admitted {
		return !state.Consumed, nil
	}
	if cmd.input == nil || cmd.control.ExpectedTurnClock != 0 {
		return s.admitExisting(ctx, key, actor, state, cmd)
	}
	err := s.admitCreating(ctx, key, conversation, &cmd)
	return s.finishAdmission(ctx, key, state.Current, cmd, err)
}

func (s *Operator) admitExisting(ctx context.Context, key store.TurnKey, actor uuid.UUID, state store.AdmissionState, cmd submission) (bool, error) {
	adm, committed, err := s.readExistingAdmission(ctx, key, actor, &cmd)
	if err == nil && committed {
		return false, nil
	}
	if err == nil {
		err = s.prepareExistingFromAdmission(ctx, key.TenantID, actor, adm, state.Current, &cmd)
	}
	return s.finishAdmission(ctx, key, state.Current, cmd, err)
}

// Bind the verified protocol to the receipt without changing the queue payload
// or the caller's original intent used to reconcile a concurrent admission.
func acpOpeningControl(c store.TurnControl) store.TurnControl {
	c.Intent = "acp:" + c.Intent
	return c
}

// Only an exact match may resolve the original conflict. A receipt that
// expired between the two reads must not authorize a new admission.
func (s *Operator) checkACPOpening(ctx context.Context, key store.TurnKey, lookup store.TurnControl) (store.AdmissionState, error) {
	state, err := s.turns.CheckAdmission(ctx, key, acpOpeningControl(lookup))
	if err == nil && !state.Admitted {
		return store.AdmissionState{}, store.ErrTurnConflict
	}
	return state, err
}

func admissionLookup(cmd submission) store.TurnControl {
	lookup := cmd.control
	if cmd.legacyInputIntent != "" {
		lookup.Intent = cmd.legacyInputIntent
	}
	// Only the receipt lookup may ignore a server-resolved clock. Keep the
	// actual queue entry and its execution fences turn-scoped.
	if cmd.managedImplicitClock && cmd.managedRevertClock != nil {
		lookup.SessionScoped = true
	}
	return lookup
}

// An exact receipt can outlive a revert. Check the revision, not whether
// the form is still pending or the submitted turn is still current.
func (s *Operator) checkAdmission(ctx context.Context, key store.TurnKey, cmd submission) (store.AdmissionState, error) {
	lookup := admissionLookup(cmd)
	state, err := s.turns.CheckAdmission(ctx, key, lookup)
	if errors.Is(err, store.ErrTurnConflict) && cmd.input != nil && lookup.ExpectedTurnClock == 0 {
		return s.checkACPOpening(ctx, key, cmd.control)
	}
	if err != nil || !state.Admitted {
		return state, err
	}
	return state, s.verifyAdmittedReceipt(ctx, key, cmd)
}

func (s *Operator) verifyAdmittedReceipt(ctx context.Context, key store.TurnKey, cmd submission) error {
	// An untagged receipt does not prove ACP. Older admissions also used
	// this form for ACP providers, so check their immutable protocol.
	if cmd.input != nil && cmd.input.RequireACP {
		return db.SingleTenantActorRead(ctx, s.pool, key.TenantID, cmd.openingActor, func(ctx context.Context, r db.Reader) error {
			view, readErr := s.store.GetProvider(ctx, r, key.TenantID, cmd.input.ProviderID)
			if readErr != nil {
				return readErr
			}
			return requireACPClient(view)
		})
	}
	var revision int64
	switch {
	case cmd.managedRevertClock != nil:
		revision = *cmd.managedRevertClock
	case cmd.answer != nil:
		revision = cmd.answer.ExpectedRevertClock
	case cmd.control.SessionScoped:
		revision = cmd.command.CreateAsk.ExpectedRevertClock
	default:
		return nil
	}
	return db.SingleTenantRead(ctx, s.pool, key.TenantID, func(ctx context.Context, r db.Reader) error {
		return s.store.VerifyRevertClock(ctx, r, key.TenantID, key.SessionID, revision)
	})
}

func (s *Operator) finishAdmission(ctx context.Context, key store.TurnKey, owner string, cmd submission, readErr error) (bool, error) {
	if readErr == nil {
		control := cmd.control
		if cmd.validatedACP {
			control = acpOpeningControl(control)
		}
		wake, admitErr := s.turns.AdmitControl(ctx, key, owner, control)
		if admitErr == nil {
			return wake, nil
		}
		readErr = admitErr
	}
	// An exact retry may have been admitted or settled during either operation.
	prior, checkErr := s.checkAdmission(ctx, key, cmd)
	if checkErr != nil {
		return false, checkErr
	}
	if prior.Admitted {
		return !prior.Consumed, nil
	}
	return false, readErr
}

func (s *Operator) admitCreating(ctx context.Context, key store.TurnKey, conversation uuid.UUID, cmd *submission) error {
	actor := cmd.openingActor
	var adm store.SessionCreationAdmission
	if err := db.SingleTenantActorRead(ctx, s.pool, key.TenantID, actor, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		adm, readErr = s.store.GetSessionCreationAdmission(rCtx, r, key.TenantID, key.SessionID, cmd.input.ProviderID)
		return readErr
	}); err != nil {
		return err
	}
	if adm.SessionExists {
		return turncontrol.Conflict()
	}
	if !adm.HasProvider {
		return apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
	}
	if err := s.prepareFirstFromView(adm.Provider, actor, conversation, cmd); err != nil {
		return err
	}
	if cmd.workspaceID.IsZero() {
		return nil
	}
	if cmd.bindingAuthority == bindingAuthorityVerifiedManagedMember || cmd.managedMember {
		if actor == uuid.Nil() {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace binding requires a verified member")
		}
		return s.authorizeWorkspace(ctx, key.TenantID, actor, cmd.workspaceID, false)
	}
	return s.authorizeWorkspace(ctx, key.TenantID, actor, cmd.workspaceID, true)
}

func (s *Operator) prepareFirstFromView(view store.ProviderView, actor, conversation uuid.UUID, cmd *submission) error {
	input := cmd.input
	model, err := resolveFirstSpawnModel(view, input, input.RequireACP || cmd.requireACP)
	if err != nil {
		return err
	}
	settings, spec, err := turncontrol.ResolveSettingsFromView(view, model)
	if err != nil {
		return err
	}
	if input.ReasoningEffort != nil {
		settings.ReasoningEffort = *input.ReasoningEffort
	}
	if input.ServiceTier != nil {
		settings.ServiceTier = *input.ServiceTier
	}
	if err = mergeSpawnACPOverrides(&settings, nil, false, input.Model, input.ACPConfigOverrides); err != nil {
		return err
	}
	wsID, bindErr := bindSpawnWorkspace(&settings, nil, input.WorkspaceID, input.WorkingDirectory)
	if bindErr != nil {
		return bindErr
	}
	cmd.workspaceID = wsID
	if err = turncontrol.ValidateModelSettings(settings, spec); err != nil {
		return err
	}
	cmd.validatedACP = settings.Protocol == llm.ProtocolACP
	return cmd.encodeInput(turncontrol.Input{
		Text:         input.Text,
		Attachments:  input.Attachments,
		Actor:        actor,
		Conversation: conversation,
		Settings:     &settings,
		InitialTitle: cmd.initialTitle,
	})
}

func resolveFirstSpawnModel(view store.ProviderView, input *op.InputCommand, requireACP bool) (string, error) {
	if requireACP {
		if err := requireACPClient(view); err != nil {
			return "", err
		}
	}
	if view.Protocol != llm.ProtocolACP && len(input.ACPConfigOverrides) > 0 {
		return "", turncontrol.Invalid("acp_config_overrides", apperr.ViolationNotAllowed, "acp_config_overrides is only valid for ACP providers")
	}
	if input.Model != "" || view.Protocol != llm.ProtocolACP || len(input.ACPConfigOverrides) == 0 {
		return input.Model, nil
	}
	overrideModel, hasModel, err := peekNormalizedModelOverride(input.ACPConfigOverrides)
	if err != nil || !hasModel {
		return "", err
	}
	return overrideModel, nil
}

func (s *Operator) readExistingAdmission(ctx context.Context, key store.TurnKey, actor uuid.UUID, cmd *submission) (store.ExistingSessionAdmission, bool, error) {
	var overrideProvider llm.ProviderID
	if cmd.command != nil && cmd.command.Kind == turncontrol.CommandConfig {
		overrideProvider = cmd.command.ProviderID
	}
	var adm store.ExistingSessionAdmission
	read := func(rCtx context.Context, r db.Reader) error {
		var readErr error
		adm, readErr = s.store.GetExistingSessionAdmission(rCtx, r, store.ExistingSessionAdmissionParams{
			TenantID:           key.TenantID,
			SessionID:          key.SessionID,
			SourceEventIDs:     domain.AdmissionSourceIDs(cmd.control.MessageID),
			OverrideProviderID: overrideProvider,
		})
		if readErr != nil {
			return readErr
		}
		if adm.Session.TurnClock == 1 && !adm.Session.TurnOpen {
			start, found, startErr := s.store.GetSubagentStartByChild(rCtx, r, key.TenantID, key.SessionID)
			if startErr != nil {
				return startErr
			}
			if found && start.State == store.SubagentStartStatePending {
				return turncontrol.Conflict()
			}
		}
		return nil
	}
	if cmd.answer == nil && !cmd.control.SessionScoped {
		err := db.WithinTenantActorRead(ctx, s.pool, key.TenantID, actor, read)
		return adm, false, err
	}
	var committed bool
	err := db.WithinTenantReadOpts(ctx, s.pool, key.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		if err := read(ctx, r); err != nil {
			return err
		}
		var err error
		committed, err = s.checkAsk(ctx, r, adm.Session, cmd)
		return err
	})
	return adm, committed, err
}

// Resolve a durable retry before rejecting a used ID or checking whether
// a previously answered form is still pending.
func (s *Operator) checkAsk(ctx context.Context, r db.Reader, current domain.Session, cmd *submission) (bool, error) {
	if cmd.answer == nil {
		cmd.control.ExpectedTurnClock = current.TurnClock
		return s.store.CheckAskSource(ctx, r, current, cmd.control.MessageID, cmd.command.CreateAsk)
	}
	// The admission query has clocks, but neither the parent nor the snapshot head.
	head, err := s.store.GetSession(ctx, r, current.TenantID, current.ID)
	if err != nil {
		return false, err
	}
	if !cmd.managedParentAnswer && head.ParentSessionID != nil {
		return false, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "only the direct parent agent may answer a subagent ask")
	}
	var (
		done     bool
		checkErr error
	)
	if cmd.managedParentAnswer && cmd.managedImplicitClock {
		done, checkErr = s.store.CheckManagedAnswerSource(ctx, r, head, cmd.control.MessageID, cmd.answer)
	} else {
		done, checkErr = s.store.CheckAskSource(ctx, r, head, cmd.control.MessageID, cmd.answer)
	}
	if checkErr != nil || done {
		return done, checkErr
	}
	_, err = s.store.AnswerCommits(ctx, r, head, cmd.control.MessageID, cmd.answer)
	return false, err
}

func (s *Operator) prepareExistingFromAdmission(
	ctx context.Context,
	tenantID uuid.UUID,
	actor uuid.UUID,
	adm store.ExistingSessionAdmission,
	owner string,
	cmd *submission,
) error {
	if adm.Session.TurnClock != cmd.control.ExpectedTurnClock || adm.Session.TurnOpen != (owner != "") {
		return turncontrol.Conflict()
	}
	if cmd.managedRevertClock != nil && adm.Session.RevertClock != *cmd.managedRevertClock {
		return turncontrol.Conflict()
	}
	if adm.HasRecordedSourceID {
		return turncontrol.Conflict()
	}
	if cmd.command != nil {
		if cmd.command.Kind == turncontrol.CommandProgress && owner != "" {
			// The owner distinguishes an active-turn note from a standalone
			// write, but is not part of the caller's retry identity.
			cmd.control.Intent = cmp.Or(cmd.control.Intent, cmd.control.Payload)
			return cmd.encodeInput(turncontrol.Input{Command: cmd.command, Predecessor: owner})
		}
		return s.prepareExistingCommand(ctx, tenantID, actor, adm, *cmd.command)
	}
	view, err := s.resolveAdmissionProvider(ctx, tenantID, actor, adm, llm.ProviderID{})
	if err != nil {
		return err
	}
	if err = turncontrol.CheckTargetFromView(adm.Settings, view); err != nil {
		return err
	}
	if cmd.answer != nil {
		return cmd.encodeInput(turncontrol.Input{Answer: cmd.answer, Predecessor: owner})
	}
	if len(cmd.managedUpload) != 0 {
		if err = s.persistManagedAttachment(ctx, tenantID, cmd); err != nil {
			return err
		}
	}
	return cmd.encodeInput(turncontrol.Input{Text: cmd.input.Text, Attachments: cmd.input.Attachments, Predecessor: owner})
}

func (s *Operator) prepareExistingCommand(
	ctx context.Context,
	tenantID uuid.UUID,
	actor uuid.UUID,
	adm store.ExistingSessionAdmission,
	cmd turncontrol.Command,
) error {
	switch cmd.Kind {
	case turncontrol.CommandConfig:
		return s.prepareConfigCommand(ctx, tenantID, actor, adm, cmd)
	case turncontrol.CommandProgress, turncontrol.CommandCreateAsk:
		return nil
	default:
		view, err := s.resolveAdmissionProvider(ctx, tenantID, actor, adm, llm.ProviderID{})
		if err != nil {
			return err
		}
		return turncontrol.CheckTargetFromView(adm.Settings, view)
	}
}

func (s *Operator) prepareConfigCommand(
	ctx context.Context,
	tenantID, actor uuid.UUID,
	adm store.ExistingSessionAdmission,
	cmd turncontrol.Command,
) error {
	view, err := s.resolveAdmissionProvider(ctx, tenantID, actor, adm, cmd.ProviderID)
	if err != nil {
		return err
	}
	changes, err := turncontrol.ConfigChangesFromView(adm.Settings, view, cmd)
	if err != nil {
		return err
	}
	if changes.Cwd == nil || changes.Cwd.EnvironmentID == "" ||
		(cmd.WorkspaceID == nil && adm.Settings.Cwd != nil && adm.Settings.Cwd.EnvironmentID == changes.Cwd.EnvironmentID) {
		return nil
	}
	if err = s.checkSubagentParentWorkspace(ctx, tenantID, actor, adm.Session.ID, changes.Cwd); err != nil {
		return err
	}
	if operatorActorID(ctx) == uuid.Nil() {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace binding requires a user principal")
	}
	wsID, parseErr := workspace.ParseWorkspaceID(changes.Cwd.EnvironmentID)
	if parseErr != nil {
		return turncontrol.Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace identifier")
	}
	if s.checkBinding == nil {
		return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "workspace binding is not configured")
	}
	return s.checkBinding(ctx, wsID)
}

func (s *Operator) checkSubagentParentWorkspace(
	ctx context.Context,
	tenantID, actor uuid.UUID,
	sessionID public.SessionID,
	childCwd *domain.WorkspaceCwd,
) error {
	if s.pool == nil || s.store == nil || sessionID.IsZero() {
		return nil
	}
	return db.WithinTenantActorRead(ctx, s.pool, tenantID, actor, func(rCtx context.Context, r db.Reader) error {
		session, err := s.store.GetSession(rCtx, r, tenantID, sessionID)
		if err != nil {
			return err
		}
		if session.SessionType != domain.SessionTypeSubagent || session.ParentSessionID == nil || session.ParentSessionID.IsZero() {
			return nil
		}
		parent, err := s.store.GetSession(rCtx, r, tenantID, *session.ParentSessionID)
		if err != nil {
			return err
		}
		parentSettings, err := turncontrol.SettingsAtHeadLocked(rCtx, s.store, r, parent)
		if err != nil {
			return err
		}
		return turncontrol.CheckSubagentWorkspaceBinding(parentSettings.Cwd, childCwd)
	})
}

func (s *Operator) resolveAdmissionProvider(
	ctx context.Context,
	tenantID uuid.UUID,
	actor uuid.UUID,
	adm store.ExistingSessionAdmission,
	override llm.ProviderID,
) (store.ProviderView, error) {
	if !adm.HasSettings {
		return store.ProviderView{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "missing conversation settings")
	}
	if !override.IsZero() {
		if !adm.HasProvider {
			return store.ProviderView{}, apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
		}
		return adm.Provider, nil
	}
	if adm.HasProvider && adm.Provider.ID == adm.Settings.ProviderID {
		return adm.Provider, nil
	}
	var view store.ProviderView
	err := db.SingleTenantActorRead(ctx, s.pool, tenantID, actor, func(rCtx context.Context, r db.Reader) error {
		var loadErr error
		view, loadErr = s.store.GetProvider(rCtx, r, tenantID, adm.Settings.ProviderID)
		return loadErr
	})
	return view, err
}

func operatorActorID(ctx context.Context) uuid.UUID {
	ac, ok := authctx.FromContext(ctx)
	if !ok || !ac.IsCustomerActor() {
		return uuid.Nil()
	}
	return ac.ActorID
}

func (cmd *submission) encodeInput(in turncontrol.Input) error {
	if in.Text != "" || len(in.Attachments) != 0 {
		in.ExecutionID = cmd.executionID
	}
	in.ManagedRevertClock = cmd.managedRevertClock
	payload, err := json.Marshal(in)
	if err != nil {
		return err
	}
	cmd.control.Payload = string(payload)
	return nil
}

package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type submission struct {
	control     store.TurnControl
	reason      domain.WakeupReason
	input       *op.InputCommand
	workspaceID workspace.WorkspaceID
	command     *turncontrol.Command
}

// SubmitControl acknowledges the queued intent, not the worker's result.
func (s *Operator) SubmitControl(ctx context.Context, req op.Submission) (op.Admission, error) {
	key, id, err := s.writeTarget(ctx, req.TenantID, req.ActorID, req.ConversationID, req.MessageID)
	if err != nil {
		return op.Admission{}, err
	}
	cmd, err := newSubmission(id, req.ExpectedTurnClock, req.Action)
	if err != nil {
		return op.Admission{}, err
	}
	conversation, _ := uuid.Parse(req.ConversationID)
	wake, err := s.admit(ctx, key, req.ActorID, conversation, cmd)
	if err != nil {
		return op.Admission{}, controlError(err)
	}
	// A failed wakeup cannot undo admission. An exact retry can repair the
	// signal without adding another entry or resolving a different target.
	admission := op.Admission{ConversationID: conversation.String(), MessageID: id}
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
	if input, ok := action.(*op.InputCommand); ok && input != nil {
		cmd := submission{control: c, input: input, reason: domain.WakeupReasonSteer}
		if err := cmd.validateInput(); err != nil {
			return submission{}, err
		}
		// Only the caller's selection is stable across retries. The worker
		// receives the resolved model and predecessor of the first admission.
		intent, err := json.Marshal(input)
		if err != nil {
			return submission{}, err
		}
		cmd.control.Intent = string(intent)
		return cmd, nil
	}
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
	payload, err := json.Marshal(turncontrol.Input{Command: &cmd})
	if err != nil {
		return submission{}, err
	}
	c.Payload = string(payload)
	return submission{control: c, command: &cmd, reason: reason}, nil
}

func (cmd *submission) validateInput() error {
	input, expected := cmd.input, cmd.control.ExpectedTurnClock
	if strings.TrimSpace(input.Text) == "" {
		return turncontrol.Invalid("text", apperr.ViolationRequired, "message text is required")
	}
	if expected == 0 && input.ProviderID.IsZero() {
		return turncontrol.Invalid("provider_id", apperr.ViolationInvalidFormat, "invalid provider identifier")
	}
	if expected != 0 && (!input.ProviderID.IsZero() || input.Model != "" || input.ReasoningEffort != nil ||
		input.ServiceTier != nil || input.WorkspaceID != nil || input.WorkingDirectory != nil) {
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
	state, lookupErr := s.turns.CheckAdmission(ctx, key, cmd.control)
	if lookupErr != nil || state.Admitted {
		return !state.Consumed, lookupErr
	}
	creating := cmd.input != nil && cmd.control.ExpectedTurnClock == 0
	if err := s.checkPredecessor(ctx, key, state, cmd); err != nil {
		return false, err
	}
	var readErr error
	if creating {
		readErr = s.admitCreating(ctx, key, actor, conversation, &cmd)
	} else {
		readErr = s.admitExisting(ctx, key, state.Current, &cmd)
	}
	if readErr == nil {
		wake, admitErr := s.turns.AdmitControl(ctx, key, state.Current, cmd.control)
		if admitErr == nil {
			return wake, nil
		}
		readErr = admitErr
	}
	// An exact retry may have been admitted or settled during either operation.
	prior, checkErr := s.turns.CheckAdmission(ctx, key, cmd.control)
	if checkErr != nil || prior.Admitted {
		return !prior.Consumed, checkErr
	}
	return false, readErr
}

// An internal owner can have the same ID as a historical user message.
func (s *Operator) checkPredecessor(ctx context.Context, key store.TurnKey, state store.AdmissionState, cmd submission) error {
	if cmd.input == nil || state.Current == "" {
		return nil
	}
	live, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return err
	}
	if live.Scope == store.ScopeSystem || live.MessageID != state.Current {
		return turncontrol.Conflict()
	}
	return nil
}

func (s *Operator) admitCreating(ctx context.Context, key store.TurnKey, actor, conversation uuid.UUID, cmd *submission) error {
	var adm store.SessionCreationAdmission
	if err := db.SingleTenantRead(ctx, s.pool, key.TenantID, func(rCtx context.Context, r db.Reader) error {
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
	if s.checkBinding == nil {
		return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "workspace binding is not configured")
	}
	return s.checkBinding(ctx, cmd.workspaceID)
}

func (s *Operator) prepareFirstFromView(view store.ProviderView, actor, conversation uuid.UUID, cmd *submission) error {
	input := cmd.input
	settings, spec, err := turncontrol.ResolveSettingsFromView(view, input.Model)
	if err != nil {
		return err
	}
	if input.ReasoningEffort != nil {
		settings.ReasoningEffort = *input.ReasoningEffort
	}
	if input.ServiceTier != nil {
		settings.ServiceTier = *input.ServiceTier
	}
	if !cmd.workspaceID.IsZero() {
		dir := "."
		if input.WorkingDirectory != nil {
			dir = *input.WorkingDirectory
		}
		settings.Cwd = &domain.WorkspaceCwd{EnvironmentID: cmd.workspaceID.String(), Path: dir}
	}
	if err = turncontrol.ValidateModelSettings(settings, spec); err != nil {
		return err
	}
	return cmd.encodeInput(turncontrol.Input{Text: input.Text, Actor: actor, Conversation: conversation, Settings: &settings})
}

func (s *Operator) admitExisting(ctx context.Context, key store.TurnKey, owner string, cmd *submission) error {
	var overrideProvider llm.ProviderID
	if cmd.command != nil && cmd.command.Kind == turncontrol.CommandConfig {
		overrideProvider = cmd.command.ProviderID
	}
	openingID := ""
	if cmd.command == nil && owner != "" {
		openingID = turnview.CustomerMessageID(owner)
	}
	var adm store.ExistingSessionAdmission
	if err := db.SingleTenantRead(ctx, s.pool, key.TenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		adm, readErr = s.store.GetExistingSessionAdmission(rCtx, r, store.ExistingSessionAdmissionParams{
			TenantID:           key.TenantID,
			SessionID:          key.SessionID,
			SourceEventIDs:     domain.AdmissionSourceIDs(cmd.control.MessageID),
			OpeningMessageID:   openingID,
			OverrideProviderID: overrideProvider,
		})
		return readErr
	}); err != nil {
		return err
	}
	return s.prepareExistingFromAdmission(ctx, key.TenantID, adm, owner, cmd)
}

func (s *Operator) prepareExistingFromAdmission(
	ctx context.Context,
	tenantID uuid.UUID,
	adm store.ExistingSessionAdmission,
	owner string,
	cmd *submission,
) error {
	if adm.Session.TurnClock != cmd.control.ExpectedTurnClock || adm.Session.TurnOpen != (owner != "") {
		return turncontrol.Conflict()
	}
	if adm.HasRecordedSourceID {
		return turncontrol.Conflict()
	}
	if cmd.command != nil {
		return s.prepareExistingCommand(ctx, tenantID, adm, *cmd.command)
	}
	if adm.Session.TurnOpen && !adm.OpeningIsUserMessage {
		return turncontrol.Conflict()
	}
	view, err := s.resolveAdmissionProvider(ctx, tenantID, adm, llm.ProviderID{})
	if err != nil {
		return err
	}
	if err = turncontrol.CheckTargetFromView(adm.Settings, view); err != nil {
		return err
	}
	return cmd.encodeInput(turncontrol.Input{Text: cmd.input.Text, Predecessor: owner})
}

func (s *Operator) prepareExistingCommand(
	ctx context.Context,
	tenantID uuid.UUID,
	adm store.ExistingSessionAdmission,
	cmd turncontrol.Command,
) error {
	switch cmd.Kind {
	case turncontrol.CommandConfig:
		view, err := s.resolveAdmissionProvider(ctx, tenantID, adm, cmd.ProviderID)
		if err != nil {
			return err
		}
		_, err = turncontrol.ConfigChangesFromView(adm.Settings, view, cmd)
		return err
	case turncontrol.CommandProgress:
		return nil
	default:
		view, err := s.resolveAdmissionProvider(ctx, tenantID, adm, llm.ProviderID{})
		if err != nil {
			return err
		}
		return turncontrol.CheckTargetFromView(adm.Settings, view)
	}
}

func (s *Operator) resolveAdmissionProvider(
	ctx context.Context,
	tenantID uuid.UUID,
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
	var view store.ProviderView
	err := db.SingleTenantRead(ctx, s.pool, tenantID, func(rCtx context.Context, r db.Reader) error {
		var loadErr error
		view, loadErr = s.store.GetProvider(rCtx, r, tenantID, adm.Settings.ProviderID)
		return loadErr
	})
	return view, err
}

func (cmd *submission) encodeInput(in turncontrol.Input) error {
	payload, err := json.Marshal(in)
	if err != nil {
		return err
	}
	cmd.control.Payload = string(payload)
	return nil
}

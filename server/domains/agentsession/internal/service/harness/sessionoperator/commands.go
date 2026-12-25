package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type submission struct {
	control store.TurnControl
	reason  domain.WakeupReason
	input   *op.InputCommand
	command *turncontrol.Command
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
		if err := validateInput(input, expected); err != nil {
			return submission{}, err
		}
		// Only the caller's selection is stable across retries. The worker
		// receives the resolved model and predecessor of the first admission.
		intent, err := json.Marshal(input)
		if err != nil {
			return submission{}, err
		}
		c.Intent = string(intent)
		return submission{control: c, input: input, reason: domain.WakeupReasonSteer}, nil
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

func validateInput(input *op.InputCommand, expected int64) error {
	if strings.TrimSpace(input.Text) == "" {
		return turncontrol.Invalid("text", apperr.ViolationRequired, "message text is required")
	}
	if expected == 0 && input.ProviderID.IsZero() {
		return turncontrol.Invalid("provider_id", apperr.ViolationInvalidFormat, "invalid provider identifier")
	}
	if expected != 0 && (!input.ProviderID.IsZero() || input.Model != "" || input.ReasoningEffort != nil || input.ServiceTier != nil) {
		return turncontrol.Invalid("expected_turn_clock", apperr.ViolationConflict, "provider, model, reasoning effort and service tier are only accepted on the first turn")
	}
	return nil
}

// The receipt precedes any branch on mutable state. Validate against a read-only
// PostgreSQL snapshot first, release the DB connection, then commit admission via
// Redis CAS. The worker reconciles any concurrent turn transition under its PG lock.
func (s *Operator) admit(ctx context.Context, key store.TurnKey, actor, conversation uuid.UUID, cmd submission) (bool, error) {
	state, lookupErr := s.turns.CheckAdmission(ctx, key, cmd.control)
	if lookupErr != nil || state.Admitted {
		return !state.Consumed, lookupErr
	}
	creating := cmd.input != nil && cmd.control.ExpectedTurnClock == 0
	readErr := s.pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		current, err := s.store.GetSession(ctx, r, key.TenantID, key.SessionID)
		switch {
		case creating && turncontrol.MissingSession(err):
			return s.prepareFirst(ctx, r, key.TenantID, actor, conversation, &cmd)
		case err != nil:
			return err
		case creating:
			return turncontrol.Conflict()
		default:
			return s.prepareExisting(ctx, r, current, state.Current, &cmd)
		}
	})
	if readErr != nil {
		// Another concurrent retry with the same message ID may have been admitted while we read PG.
		prior, checkErr := s.turns.CheckAdmission(ctx, key, cmd.control)
		if checkErr != nil || prior.Admitted {
			return !prior.Consumed, checkErr
		}
		return false, readErr
	}
	wake, admitErr := s.turns.AdmitControl(ctx, key, state.Current, cmd.control)
	if admitErr != nil {
		// Another submission can reach Ack or Finish between CheckAdmission and AdmitControl.
		prior, checkErr := s.turns.CheckAdmission(ctx, key, cmd.control)
		if checkErr != nil || prior.Admitted {
			return !prior.Consumed, checkErr
		}
		return false, admitErr
	}
	return wake, nil
}

func (s *Operator) prepareFirst(ctx context.Context, r db.Reader, tenant, actor, conversation uuid.UUID, cmd *submission) error {
	input := cmd.input
	settings, spec, err := turncontrol.ResolveSettings(ctx, s.store, r, tenant, input.ProviderID, input.Model)
	if err != nil {
		return err
	}
	if input.ReasoningEffort != nil {
		settings.ReasoningEffort = *input.ReasoningEffort
	}
	if input.ServiceTier != nil {
		settings.ServiceTier = *input.ServiceTier
	}
	if err = turncontrol.ValidateModelSettings(settings, spec); err != nil {
		return err
	}
	return cmd.encodeInput(turncontrol.Input{Text: input.Text, Actor: actor, Conversation: conversation, Settings: &settings})
}

func (s *Operator) prepareExisting(ctx context.Context, r db.Reader, current domain.Session, owner string, cmd *submission) error {
	if current.TurnClock != cmd.control.ExpectedTurnClock || current.TurnOpen != (owner != "") {
		return turncontrol.Conflict()
	}
	// A durable effect outlives its Redis receipt. Without the original
	// digest we cannot certify an exact retry, even across command kinds.
	id := cmd.control.MessageID
	recorded, err := s.store.RecordedSourceIDs(ctx, r, current.TenantID, current.ID, []string{
		id, "control:" + id, "progress:" + id, "stop:" + string(domain.CommitTypeCompletedFailure) + ":control:" + id,
	})
	if err != nil {
		return err
	}
	if len(recorded) != 0 {
		return turncontrol.Conflict()
	}
	if cmd.command != nil {
		switch cmd.command.Kind {
		case turncontrol.CommandConfig:
			_, err = turncontrol.ConfigChanges(ctx, s.store, r, current, *cmd.command)
			return err
		case turncontrol.CommandProgress:
			return nil
		default:
			return turncontrol.CheckTarget(ctx, s.store, r, current)
		}
	}
	if current.TurnOpen {
		ok, checkErr := s.canAppend(ctx, r, current, store.TurnSnapshot{MessageID: owner})
		if checkErr != nil {
			return checkErr
		}
		if !ok {
			return turncontrol.Conflict()
		}
	}
	if err = turncontrol.CheckTarget(ctx, s.store, r, current); err != nil {
		return err
	}
	return cmd.encodeInput(turncontrol.Input{Text: cmd.input.Text, Predecessor: owner})
}

func (cmd *submission) encodeInput(in turncontrol.Input) error {
	payload, err := json.Marshal(in)
	if err != nil {
		return err
	}
	cmd.control.Payload = string(payload)
	return nil
}

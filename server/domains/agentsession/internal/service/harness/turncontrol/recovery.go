package turncontrol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const SystemKindRecoveryResume SystemControlKind = "recovery_resume"

type SystemControlKind string

type SystemControl struct {
	Kind           SystemControlKind      `json:"kind"`
	RecoveryResume *RecoveryResumeControl `json:"recovery_resume,omitzero"`
}

// RecoveryResumeControl identifies the durable frontier observed before takeover.
type RecoveryResumeControl struct {
	RevertClock          int64 `json:"revert_clock"`
	InterruptedTurnClock int64 `json:"interrupted_turn_clock"`
	MainTrackCommitIndex int64 `json:"main_track_commit_index"`
}

func NewRecoveryResumeControl(revertClock, interruptedTurnClock, mainTrackCommitIndex int64) (SystemControl, error) {
	ctrl := SystemControl{
		Kind: SystemKindRecoveryResume,
		RecoveryResume: &RecoveryResumeControl{
			RevertClock:          revertClock,
			InterruptedTurnClock: interruptedTurnClock,
			MainTrackCommitIndex: mainTrackCommitIndex,
		},
	}
	if err := ctrl.Validate(); err != nil {
		return SystemControl{}, err
	}
	return ctrl, nil
}

func (c SystemControl) Validate() error {
	if c.Kind != SystemKindRecoveryResume || c.RecoveryResume == nil {
		return Invalid("system", apperr.ViolationInvalidEnum, "expected a recovery resume control")
	}
	r := c.RecoveryResume
	if r.RevertClock < 0 || r.InterruptedTurnClock < 0 || r.MainTrackCommitIndex < 0 {
		return Invalid("recovery_resume", apperr.ViolationMinValue, "recovery clocks and index must be non-negative")
	}
	return nil
}

// EncodeSystemControl coalesces equal frontiers only within the system scope.
func EncodeSystemControl(ctrl SystemControl) (store.TurnControl, domain.WakeupReason, error) {
	if err := ctrl.Validate(); err != nil {
		return store.TurnControl{}, "", err
	}
	raw, err := json.Marshal(Input{System: &ctrl})
	if err != nil {
		return store.TurnControl{}, "", apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "encode system turn control")
	}
	digest := sha256.Sum256(raw)
	return store.TurnControl{
		Scope: store.ScopeSystem, MessageID: hex.EncodeToString(digest[:16]), Payload: string(raw),
	}, domain.WakeupReasonRecovery, nil
}

// DecodeTurnControl checks the business payload independently of the store's
// envelope. A payload cannot grant itself system scope.
func DecodeTurnControl(c store.TurnControl) (Input, bool, error) {
	system := c.Scope == store.ScopeSystem
	var in Input
	if c.Corrupted || c.ExpectedTurnClock < 0 {
		return Input{}, system, invalidControl()
	}
	if err := json.Unmarshal([]byte(c.Payload), &in, json.RejectUnknownMembers(true)); err != nil {
		return Input{}, system, invalidControl()
	}
	if err := in.validate(system); err != nil {
		return Input{}, system, err
	}
	return in, system, nil
}

func invalidControl() error {
	return apperr.FieldError(public.CodeInvalidPayload, "invalid turn control payload", "payload", apperr.ViolationInvalidFormat, "malformed control or mismatched scope")
}

func (in Input) validate(system bool) error {
	if system != (in.System != nil) {
		return invalidControl()
	}
	hasOwner := in.Actor != uuid.Nil() || in.Conversation != uuid.Nil()
	if !system && in.Command == nil {
		return in.validateMessage(hasOwner)
	}
	if in.Text != "" || in.Settings != nil || in.Predecessor != "" || hasOwner {
		return invalidControl()
	}
	if system {
		if in.Command != nil {
			return invalidControl()
		}
		return in.System.Validate()
	}
	return in.Command.validateQueued()
}

func (in Input) validateMessage(hasOwner bool) error {
	if strings.TrimSpace(in.Text) == "" {
		return invalidControl()
	}
	if !hasOwner && in.Settings == nil {
		return nil
	}
	if in.Settings == nil || in.Settings.Validate() != nil || in.Actor == uuid.Nil() || in.Conversation == uuid.Nil() || in.Predecessor != "" {
		return invalidControl()
	}
	return nil
}

func (cmd Command) validateQueued() error {
	if _, err := WakeupReason(cmd); err != nil {
		return err
	}
	if cmd.Kind == CommandProgress {
		_, err := ProgressNote(cmd.Text)
		return err
	}
	return nil
}

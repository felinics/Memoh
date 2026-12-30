package turncontrol

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const SystemKindRecoveryResume SystemControlKind = "recovery_resume"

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

func (r RecoveryResumeControl) validate() error {
	if r.RevertClock < 0 || r.InterruptedTurnClock < 0 || r.MainTrackCommitIndex < 0 {
		return Invalid("recovery_resume", apperr.ViolationMinValue, "recovery clocks and index must be non-negative")
	}
	return nil
}

// DecodeTurnControl checks the business payload independently of the store's
// envelope. A payload cannot grant itself system scope.
func DecodeTurnControl(c store.TurnControl) (Input, bool, error) {
	system := c.Scope == store.ScopeSystem
	if c.Corrupted || c.ExpectedTurnClock < 0 {
		return Input{}, system, invalidControl()
	}
	// Decode the optional revision separately: explicit null must not
	// silently turn a versioned delivery into an unversioned one.
	var wire struct {
		Input
		Revision jsontext.Value `json:"managed_revert_clock"`
	}
	if err := json.Unmarshal([]byte(c.Payload), &wire, json.RejectUnknownMembers(true)); err != nil {
		return Input{}, system, invalidControl()
	}
	in := wire.Input
	if err := decodeManagedRevision(&in, wire.Revision, system); err != nil {
		return Input{}, system, err
	}
	if in.Answer != nil && (c.ExpectedTurnClock == 0 || in.Answer.ExpectedTurnClock != c.ExpectedTurnClock) {
		return Input{}, system, invalidControl()
	}
	if err := in.validate(system); err != nil {
		return Input{}, system, err
	}
	// Attachments can arrive with blank text, which history cannot store.
	if len(in.Attachments) != 0 && strings.TrimSpace(in.Text) == "" {
		in.Text = ""
	}
	return in, system, nil
}

func decodeManagedRevision(in *Input, raw jsontext.Value, system bool) error {
	if len(raw) == 0 {
		return nil
	}
	clock, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || clock < 0 || system || in.Settings != nil || in.Answer != nil || in.Command != nil && in.Command.Kind == CommandCreateAsk {
		return invalidControl()
	}
	in.ManagedRevertClock = &clock
	return nil
}

func invalidControl() error {
	return apperr.FieldError(public.CodeInvalidPayload, "invalid turn control payload", "payload", apperr.ViolationInvalidFormat, "malformed control or mismatched scope")
}

func (in Input) validate(system bool) error {
	if system != (in.System != nil) {
		return invalidControl()
	}
	if err := in.validateExecutionOrigin(system); err != nil {
		return err
	}
	hasOwner := in.Actor != uuid.Nil() || in.Conversation != uuid.Nil()
	if !system && in.Command == nil {
		return in.validateMessage(hasOwner)
	}
	if in.IsInput() || in.Settings != nil || in.InitialTitle != "" || hasOwner {
		return invalidControl()
	}
	if system {
		if in.Command != nil || in.Predecessor != "" {
			return invalidControl()
		}
		return in.System.Validate()
	}
	if in.Predecessor != "" && in.Command.Kind != CommandProgress {
		return invalidControl()
	}
	return in.Command.validateQueued()
}

// validateExecutionOrigin accepts an execution ID only on a client message.
func (in Input) validateExecutionOrigin(system bool) error {
	if in.ExecutionID == "" {
		return nil
	}
	if system || in.Answer != nil || in.Command != nil {
		return invalidControl()
	}
	if _, err := workspace.ParseExecutionID(in.ExecutionID); err != nil {
		return invalidControl()
	}
	return nil
}

func (in Input) hasContent() bool {
	return strings.TrimSpace(in.Text) != "" || len(in.Attachments) != 0
}

func (in Input) validateMessage(hasOwner bool) error {
	if in.Answer != nil {
		return in.validateAnswerMessage(hasOwner)
	}
	if !in.hasContent() {
		return invalidControl()
	}
	if !hasOwner && in.Settings == nil {
		if in.InitialTitle != "" {
			return invalidControl()
		}
		return nil
	}
	return in.validateInitialMessage()
}

func (in Input) validateAnswerMessage(hasOwner bool) error {
	if hasOwner || in.Settings != nil || in.InitialTitle != "" || in.Text != "" || len(in.Attachments) != 0 || !in.Answer.ValidTarget() {
		return invalidControl()
	}
	return nil
}

func (in Input) validateInitialMessage() error {
	if in.Settings == nil || in.Settings.Validate() != nil || in.Actor == uuid.Nil() || in.Conversation == uuid.Nil() || in.Predecessor != "" {
		return invalidControl()
	}
	return validateInitialTitle(in.InitialTitle)
}

func validateInitialTitle(title string) error {
	if title == "" {
		return nil
	}
	trimmed := strings.TrimSpace(title)
	if trimmed == "" || !utf8.ValidString(title) || strings.ContainsAny(title, "\r\n\x00") || utf8.RuneCountInString(trimmed) > 200 {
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

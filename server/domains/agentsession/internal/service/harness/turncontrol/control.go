// Package turncontrol defines the shared admission and execution rules for queued inputs.
package turncontrol

import (
	"crypto/sha256"
	"errors"
	"maps"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	CommandCompact   = "compact"
	CommandRevert    = "revert"
	CommandConfig    = "config"
	CommandResume    = "resume"
	CommandProgress  = "progress"
	CommandCreateAsk = "create_ask"
)

// Input is the queued intent. After acknowledgment, the message ID alone
// identifies the committed group for recovery.
type Input struct {
	Answer       *op.AnswerCommand                  `json:"answer,omitzero"`
	Text         string                             `json:"text,omitzero"`
	Attachments  []op.Attachment                    `json:"attachments,omitzero"`
	ExecutionID  string                             `json:"execution_id,omitzero"`
	Command      *Command                           `json:"command,omitzero"`
	System       *SystemControl                     `json:"system,omitzero"`
	Actor        uuid.UUID                          `json:"actor,omitzero"`
	Conversation uuid.UUID                          `json:"conversation,omitzero"`
	Settings     *domain.LlmSettingsSnapshotPayload `json:"settings,omitzero"`
	// InitialTitle optionally sets the display title when creating a brand-new root session.
	InitialTitle string `json:"initial_title,omitzero"`
	Predecessor  string `json:"predecessor,omitzero"`
	// ManagedRevertClock binds an execution's authority, customer model controls,
	// and post-revert continuation to an existing session revision. Zero is the
	// initial revision, not an absent fence.
	ManagedRevertClock *int64 `json:"managed_revert_clock,omitzero"`
}

// Command is the Redis receipt format. Retries compare the encoded bytes,
// including field order. An absent, true and false resume are distinct intents.
type Command struct {
	CreateAsk                 *op.CreateAskCommand `json:"create_ask,omitzero"`
	Kind                      string               `json:"kind"`
	ProviderID                llm.ProviderID       `json:"provider_id,omitzero"`
	Model                     string               `json:"model,omitzero"`
	ReasoningEffort           llm.ReasoningEffort  `json:"reasoning_effort,omitzero"`
	ThinkingBudgetTokens      *int                 `json:"thinking_budget_tokens,omitzero"`
	ServiceTier               *llm.ServiceTier     `json:"service_tier,omitzero"`
	Resume                    *bool                `json:"resume,omitzero"`
	Text                      string               `json:"text,omitzero"`
	WorkspaceID               *string              `json:"workspace_id,omitzero"`
	WorkingDirectory          *string              `json:"working_directory,omitzero"`
	ClearWorkspace            bool                 `json:"clear_workspace,omitzero"`
	ACPConfigOverrides        map[string]string    `json:"acp_config_overrides,omitzero"`
	ReplaceACPConfigOverrides bool                 `json:"replace_acp_config_overrides,omitzero"`
}

// IsInput includes both kinds of user input, never a non-steering command.
func (in Input) IsInput() bool {
	return in.Text != "" || len(in.Attachments) > 0 || in.Answer != nil
}

// MatchesManagedRevision leaves customer and separately versioned Ask inputs unchanged.
func (in Input) MatchesManagedRevision(clock int64) bool {
	return in.ManagedRevertClock == nil || *in.ManagedRevertClock == clock
}

// IsFollowUp identifies user input admitted behind an acknowledged input.
func (in Input) IsFollowUp() bool {
	return in.System == nil && in.Command == nil && in.IsInput() && in.Predecessor != ""
}

// NewCommand converts a non-input action once, before admission and encoding.
func NewCommand(action op.Command) (Command, error) {
	switch c := action.(type) {
	case *op.CreateAskCommand:
		if c != nil {
			return Command{Kind: CommandCreateAsk, CreateAsk: c}, nil
		}
	case *op.ConfigCommand:
		if c != nil {
			return Command{
				Kind: CommandConfig, ProviderID: c.ProviderID, Model: c.Model,
				ReasoningEffort: c.ReasoningEffort, ThinkingBudgetTokens: c.ThinkingBudgetTokens,
				ServiceTier: c.ServiceTier, Resume: c.Resume,
				WorkspaceID: c.WorkspaceID, WorkingDirectory: c.WorkingDirectory, ClearWorkspace: c.ClearWorkspace,
				ACPConfigOverrides:        maps.Clone(c.ACPConfigOverrides),
				ReplaceACPConfigOverrides: c.ReplaceACPConfigOverrides,
			}, nil
		}
	case *op.CompactCommand:
		if c != nil {
			return Command{Kind: CommandCompact, Resume: c.Resume}, nil
		}
	case *op.ResumeCommand:
		if c != nil {
			return Command{Kind: CommandResume}, nil
		}
	case *op.ProgressCommand:
		if c != nil {
			return Command{Kind: CommandProgress, Text: c.Text}, nil
		}
	}
	return Command{}, Invalid("action", apperr.ViolationRequired, "select an action")
}

func hasSettings(cmd Command) bool {
	return !cmd.ProviderID.IsZero() || cmd.Model != "" || cmd.ReasoningEffort != "" ||
		cmd.ThinkingBudgetTokens != nil || cmd.ServiceTier != nil ||
		cmd.WorkspaceID != nil || cmd.WorkingDirectory != nil || cmd.ClearWorkspace ||
		len(cmd.ACPConfigOverrides) > 0 || cmd.ReplaceACPConfigOverrides
}

func validateFields(cmd Command) error {
	if (cmd.CreateAsk != nil) != (cmd.Kind == CommandCreateAsk) {
		return Invalid("action", apperr.ViolationConflict, "ask fields do not match the action")
	}
	if cmd.Resume != nil && cmd.Kind != CommandConfig && cmd.Kind != CommandCompact {
		return Invalid(CommandResume, apperr.ViolationNotAllowed, "only config and compact accept a resume flag")
	}
	if hasSettings(cmd) && cmd.Kind != CommandConfig || cmd.Text != "" && cmd.Kind != CommandProgress {
		return Invalid("action", apperr.ViolationConflict, "control fields do not match the action")
	}
	return nil
}

func WakeupReason(cmd Command) (domain.WakeupReason, error) {
	if err := validateFields(cmd); err != nil {
		return "", err
	}
	switch cmd.Kind {
	case CommandCreateAsk:
		if cmd.CreateAsk.ExpectedRevertClock < 0 || domain.ValidateAsk(cmd.CreateAsk.Form) != nil {
			return "", Invalid("questions", apperr.ViolationInvalidFormat, "invalid ask form or revision")
		}
		return domain.WakeupReasonSteer, nil
	case CommandResume:
		return domain.WakeupReasonResume, nil
	case CommandConfig:
		if !hasSettings(cmd) {
			return "", Invalid(CommandConfig, apperr.ViolationRequired, "specify at least one setting to change")
		}
		return domain.WakeupReasonSwitchLLM, nil
	case CommandCompact:
		return domain.WakeupReasonCompact, nil
	case CommandProgress:
		return domain.WakeupReasonSteer, nil
	default:
		return "", Invalid("action", apperr.ViolationInvalidEnum, "unknown chat control")
	}
}

func ProgressNote(text string) (domain.ProgressNotePayload, error) {
	note := domain.ProgressNotePayload{Message: text}
	if note.Message == domain.LegacyRevertNoticeText {
		note.SystemNotice = domain.NoticeNormal
	}
	if note.Validate() != nil {
		return note, Invalid("text", apperr.ViolationRequired, "progress text is required")
	}
	return note, nil
}

func MissingSession(err error) bool {
	e, ok := errors.AsType[*apperr.Error](err)
	return ok && e.Code == public.CodeSessionNotFound
}

func Conflict() error {
	return apperr.New(apperr.KindConflict, public.CodeClockConflict, "chat turn changed or message already submitted")
}

func SessionID(tenantID, actorID uuid.UUID, conversationID string) (public.SessionID, error) {
	if tenantID == uuid.Nil() || actorID == uuid.Nil() {
		return public.SessionID{}, apperr.New(apperr.KindUnauthenticated, public.CodeInvalidInput, "customer and tenant required")
	}
	clientID, err := uuid.Parse(conversationID)
	if err != nil || clientID == uuid.Nil() {
		return public.SessionID{}, Invalid("conversation_id", apperr.ViolationInvalidFormat, "expected a nonzero conversation UUID")
	}
	// Hash fixed-width UUIDs, then mark the custom derivation as UUIDv8.
	key := [3]uuid.UUID{tenantID, actorID, clientID}
	var data [48]byte
	for i, part := range key {
		copy(data[i*len(part):], part[:])
	}
	digest := sha256.Sum256(data[:])
	id := uuid.UUID(digest[:16])
	id[6] = id[6]&0x0f | 0x80
	id[8] = id[8]&0x3f | 0x80
	return public.SessionIDFromUUID(id), nil
}

func Invalid(field, violation, description string) error {
	return apperr.FieldError(public.CodeInvalidInput, "invalid chat request", field, violation, description)
}

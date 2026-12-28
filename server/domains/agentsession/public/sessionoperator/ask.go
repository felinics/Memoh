package sessionoperator

// AskForm is submitted as a unit. Question IDs are unique within a form.
type AskForm struct {
	// Questions appear in the order supplied by the asking agent.
	Questions []AskQuestion `json:"questions"`
}

// AskQuestion with no options accepts a free-form note. Secret answers are
// hidden in customer history, not from the model that requested them.
type AskQuestion struct {
	// ID is the stable response key within this form.
	ID string `json:"id"`
	// Header labels the question in a multi-question form.
	Header string `json:"header"`
	// Question is the full prompt shown to the user.
	Question string `json:"question"`
	// Options lists choices in their canonical response order.
	Options []AskOption `json:"options,omitzero"`
	// IsMultiSelect permits several labels and an optional note.
	IsMultiSelect bool `json:"isMultiSelect,omitzero"`
	// IsSecret masks free text and hides non-skipped responses in read-only views.
	IsSecret bool `json:"isSecret,omitzero"`
}

// AskOption identifies a choice by label, independently of its description.
type AskOption struct {
	// Label is unique within the question.
	Label string `json:"label"`
	// Description provides optional context for this choice.
	Description string `json:"description"`
}

// AskResponse associates exactly one answer with each question ID.
type AskResponse struct {
	// Answers is keyed by question ID, not by prompt text.
	Answers map[string]QuestionAnswer `json:"answers"`
}

// QuestionAnswer keeps selected labels separate from user-provided text.
type QuestionAnswer struct {
	// Answers contains distinct selected option labels in form order.
	Answers []string `json:"answers"`
	// UserNote contains free-form input, never a synthetic option label.
	UserNote *string `json:"user_note,omitzero"`
	// Skipped explicitly declines the question without any other answer.
	Skipped bool `json:"skipped,omitzero"`
}

// CreateAskCommand is an in-process, non-steering action. It is not exposed
// by customer RPC. The caller must bind the authenticated conversation owner.
type CreateAskCommand struct {
	// ExpectedRevertClock pins the revision in which the agent asked.
	ExpectedRevertClock int64 `json:"expected_revert_clock"`
	// Form is the immutable set of prompts and choices.
	Form AskForm `json:"form"`
}

// AnswerCommand is a customer input targeting a form in one history revision.
type AnswerCommand struct {
	// AskID identifies the pending form within the conversation.
	AskID int64 `json:"ask_id"`
	// ExpectedRevertClock pins the revision displayed to the user.
	ExpectedRevertClock int64 `json:"expected_revert_clock"`
	// ExpectedTurnClock is set by admission from the enclosing submission.
	// The worker may already have advanced the turn when it records the answer.
	ExpectedTurnClock int64 `json:"expected_turn_clock,omitzero"`
	// Response answers or skips every question.
	Response AskResponse `json:"response"`
}

// PendingAsk belongs to the history revision on the enclosing observation.
type PendingAsk struct {
	// AskID identifies this form across refreshes.
	AskID int64
	// Form contains only the questions, never a draft.
	Form AskForm
}

// AnsweredAsk is the read-only projection. Non-skipped secret answers are empty.
type AnsweredAsk struct {
	// AskID links the answer to the original form.
	AskID int64
	// MessageID identifies the accepted submission.
	MessageID string
	// Form contains the original questions.
	Form AskForm
	// Response hides the values of secret answers.
	Response AskResponse
}

// ValidTarget checks the required identity and answer envelope before the
// session owner validates it against the stored questions.
func (a *AnswerCommand) ValidTarget() bool {
	return a != nil && a.ExpectedRevertClock >= 0 && a.AskID > 0 && len(a.Response.Answers) > 0
}

func (*CreateAskCommand) command()  {}
func (*AnswerCommand) command()     {}
func (AnsweredAsk) historyContent() {}

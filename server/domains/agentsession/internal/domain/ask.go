package domain

import (
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

const maxAskResponseBytes = 64 << 10

var (
	ErrInvalidAsk          = errors.New("invalid ask form")
	ErrInvalidAnswer       = errors.New("invalid form response")
	ErrAskUnavailable      = errors.New("form is not pending")
	ErrAskResponseTooLarge = errors.New("form response size limit exceeded")
)

func formText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func requiredFormText(s string) bool {
	return formText(s) && strings.TrimSpace(s) != ""
}

func ValidateAsk(form op.AskForm) error {
	if len(form.Questions) == 0 {
		return ErrInvalidAsk
	}
	ids := make(map[string]bool, len(form.Questions))
	for _, q := range form.Questions {
		if !requiredFormText(q.ID) || ids[q.ID] || !formText(q.Header) || !requiredFormText(q.Question) {
			return ErrInvalidAsk
		}
		ids[q.ID] = true
		labels := make(map[string]bool, len(q.Options))
		for _, opt := range q.Options {
			if !requiredFormText(opt.Label) || labels[opt.Label] || !formText(opt.Description) {
				return ErrInvalidAsk
			}
			labels[opt.Label] = true
		}
	}
	return nil
}

// Choices are stored in form order, not in the order the user clicked them.
func validAnswer(q op.AskQuestion, a op.QuestionAnswer) bool {
	if a.Skipped {
		return len(a.Answers) == 0 && a.UserNote == nil
	}
	if a.UserNote != nil && !requiredFormText(*a.UserNote) {
		return false
	}
	if len(a.Answers) == 0 {
		return a.UserNote != nil
	}
	if !q.IsMultiSelect && (len(a.Answers) != 1 || a.UserNote != nil) {
		return false
	}
	next := 0
	for _, opt := range q.Options {
		if opt.Label == a.Answers[next] {
			next++
			if next == len(a.Answers) {
				return true
			}
		}
	}
	return false
}

func (entry AskUserEntry) PendingForm() (op.PendingAsk, error) {
	if entry.Status != AskUserStatusPending || entry.Source != AskUserSourceBuiltin ||
		entry.DeliveryMode != AskUserDeliverySteerTurn {
		return op.PendingAsk{}, ErrAskUnavailable
	}
	form := op.PendingAsk{AskID: entry.AskID}
	if err := json.Unmarshal(entry.Questions, &form.Form); err != nil || ValidateAsk(form.Form) != nil {
		return op.PendingAsk{}, ErrInvalidAsk
	}
	return form, nil
}

// Answer modifies only the transaction's freshly read snapshot. Both commits
// use the very same form and response, never caller-provided question text.
func (snap AskUserSnapshotPayload) Answer(cmd op.AnswerCommand, at time.Time) (AskUserAnsweredPayload, error) {
	i := slices.IndexFunc(snap.Entries, func(e AskUserEntry) bool { return e.AskID == cmd.AskID })
	if i < 0 {
		return AskUserAnsweredPayload{}, ErrAskUnavailable
	}
	entry := &snap.Entries[i]
	form, err := entry.PendingForm()
	if err != nil {
		return AskUserAnsweredPayload{}, err
	}
	if len(cmd.Response.Answers) != len(form.Form.Questions) {
		return AskUserAnsweredPayload{}, ErrInvalidAnswer
	}
	for _, q := range form.Form.Questions {
		a, ok := cmd.Response.Answers[q.ID]
		if !ok || !validAnswer(q, a) {
			return AskUserAnsweredPayload{}, ErrInvalidAnswer
		}
	}
	raw, err := json.Marshal(cmd.Response, json.Deterministic(true))
	if err != nil {
		return AskUserAnsweredPayload{}, ErrInvalidAnswer
	}
	if len(raw) > maxAskResponseBytes {
		return AskUserAnsweredPayload{}, ErrAskResponseTooLarge
	}
	entry.Status = AskUserStatusAnswered
	entry.Answer = &AskUserAnswer{
		Response: raw, AnsweredAt: at, ResolvedEpoch: cmd.ExpectedRevertClock, ExpectedTurnClock: cmd.ExpectedTurnClock,
	}
	return AskUserAnsweredPayload{AskID: entry.AskID, Questions: entry.Questions, Answer: raw}, nil
}

// HistoryAnswer projects only declared question IDs. Never fall back to the
// raw response when an older payload cannot be interpreted.
func (p AskUserAnsweredPayload) HistoryAnswer(messageID string) (op.AnsweredAsk, bool) {
	item := op.AnsweredAsk{AskID: p.AskID, MessageID: messageID}
	if json.Unmarshal(p.Questions, &item.Form) != nil || ValidateAsk(item.Form) != nil ||
		json.Unmarshal(p.Answer, &item.Response) != nil || len(item.Response.Answers) != len(item.Form.Questions) {
		return op.AnsweredAsk{}, false
	}
	for _, q := range item.Form.Questions {
		a, ok := item.Response.Answers[q.ID]
		if !ok || !validAnswer(q, a) {
			return op.AnsweredAsk{}, false
		}
		if q.IsSecret && !a.Skipped {
			item.Response.Answers[q.ID] = op.QuestionAnswer{}
		}
	}
	return item, true
}

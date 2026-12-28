package transport

import (
	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func answerCommand(in *v1.SubmitAskResponse) (*op.AnswerCommand, error) {
	if in == nil || in.ExpectedRevertClock == nil {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid form response",
			"expected_revert_clock", apperr.ViolationRequired, "history revision is required")
	}
	answers := make(map[string]op.QuestionAnswer, len(in.GetAnswers()))
	for id, a := range in.GetAnswers() {
		if a == nil {
			return nil, apperr.FieldError(public.CodeInvalidInput, "invalid form response",
				"answers", apperr.ViolationRequired, "answer is required")
		}
		answers[id] = op.QuestionAnswer{Answers: a.GetAnswers(), UserNote: a.UserNote, Skipped: a.GetSkipped()}
	}
	return &op.AnswerCommand{
		AskID: in.GetAskId(), ExpectedRevertClock: in.GetExpectedRevertClock(),
		Response: op.AskResponse{Answers: answers},
	}, nil
}

func toAskForm(id int64, form op.AskForm) *v1.PendingAsk {
	out := &v1.PendingAsk{AskId: id}
	for _, q := range form.Questions {
		question := &v1.AskQuestion{
			Id: q.ID, Header: q.Header, Question: q.Question,
			IsMultiSelect: q.IsMultiSelect, IsSecret: q.IsSecret,
		}
		for _, option := range q.Options {
			question.Options = append(question.Options, &v1.AskOption{Label: option.Label, Description: option.Description})
		}
		out.Questions = append(out.Questions, question)
	}
	return out
}

func toPendingAsks(forms []op.PendingAsk) []*v1.PendingAsk {
	out := make([]*v1.PendingAsk, 0, len(forms))
	for _, form := range forms {
		out = append(out, toAskForm(form.AskID, form.Form))
	}
	return out
}

func toAnsweredAsk(item op.AnsweredAsk) *v1.AnsweredAsk {
	out := &v1.AnsweredAsk{
		Form: toAskForm(item.AskID, item.Form), MessageId: item.MessageID,
		Answers: make(map[string]*v1.QuestionAnswer, len(item.Response.Answers)),
	}
	for id, a := range item.Response.Answers {
		out.Answers[id] = &v1.QuestionAnswer{Answers: a.Answers, UserNote: a.UserNote, Skipped: a.Skipped}
	}
	return out
}

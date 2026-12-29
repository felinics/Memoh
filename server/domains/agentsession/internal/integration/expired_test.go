package integration_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestAgentCoreRejectedEncryptedPrefix(t *testing.T) {
	ctx := t.Context()
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "gpt-5.4", "check status")
	commentary := func(id string) providerStubTurn {
		turn := assistantStopTurn("msg_"+id, llm.MessagePhaseCommentary, id, llm.Usage{})
		turn.events = append([]llm.StreamEvent{llm.OutputItemEvent{
			Item: llm.ReasoningItem{ID: "rs_" + id, EncryptedContent: id},
		}}, turn.events...)
		return turn
	}
	sess.cache = true
	models := sess.newModelStub(256000, commentary("old"), providerStubTurn{err: &llm.ProtocolError{
		Protocol: llm.ProtocolResponses, StatusCode: http.StatusBadRequest, EncryptedContentRejected: true,
	}}, commentary("fresh"), assistantStopTurn("done", llm.MessagePhaseFinal, "Done.", llm.Usage{}))
	turn := sess.openProvider(models, nil)
	sess.readGroup(turn.RequestLLM(ctx, nil))
	sess.readGroup(turn.Resume(ctx, domain.ResumeReasonUserRequest))
	sess.readGroup(turn.RequestLLM(ctx, nil))
	sess.readGroup(turn.Resume(ctx, domain.ResumeReasonUserRequest))
	sess.readGroup(sess.openProvider(models, nil).RequestLLM(ctx, nil))
	if len(models.streamReqs) != 4 {
		t.Fatalf("dispatches = %d, want one portable retry", len(models.streamReqs))
	}
	user := llm.MessageItem{Role: llm.RoleUser, Text: "check status"}
	resume := llm.MessageItem{Role: llm.RoleUser, Text: "Please continue the previous task."}
	old := llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseCommentary, Text: "old"}
	want := [][]llm.InputItem{
		{user, llm.ReasoningItem{ID: "rs_old", EncryptedContent: "old"}, llm.MessageItem{ID: "msg_old", Role: old.Role, Phase: old.Phase, Text: old.Text}, resume},
		{user, old, resume},
		{user, old, llm.ReasoningItem{ID: "rs_fresh", EncryptedContent: "fresh"}, llm.MessageItem{ID: "msg_fresh", Role: old.Role, Phase: old.Phase, Text: "fresh"}, resume},
	}
	for i, input := range want {
		req := models.streamReqs[i+1]
		if !req.IncludeEncryptedReasoning || !reflect.DeepEqual(req.Input, input) {
			t.Fatalf("dispatch %d: encrypted reasoning = %t, input = %#v, want %#v", i+2, req.IncludeEncryptedReasoning, req.Input, input)
		}
	}
}

func TestAgentCoreExpiredContinuationAfterFailedReplay(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ctx := t.Context()
			sess := seedProviderPGSession(t, llm.GeminiInteractionsConfig{}, "gemini-2.5-flash", "check status")
			first := assistantStopTurn("msg", llm.MessagePhaseCommentary, "Checking.", llm.Usage{})
			first.res.ContinuationID = "expired"
			failure := &llm.ProtocolError{Protocol: sess.settings.Protocol, StatusCode: status, Retryable: status == http.StatusServiceUnavailable}
			sess.cache = true
			turns := []providerStubTurn{
				first,
				{err: &llm.ProtocolError{Protocol: sess.settings.Protocol, StatusCode: http.StatusNotFound, ContinuationExpired: true}},
				{err: failure},
			}
			if failure.Retryable {
				for range 6 {
					turns = append(turns, providerStubTurn{err: failure})
				}
			}
			turns = append(turns, providerStubTurn{res: llm.StreamResult{ContinuationID: "fresh"}})
			models := sess.newModelStub(256000, turns...)
			turn := sess.openProvider(models, func(spec *domain.ProviderTurn) {
				spec.RetryDelay = func(context.Context, time.Duration) error { return nil }
			})
			sess.readGroup(turn.RequestLLM(ctx, nil))
			sess.readGroup(turn.Resume(ctx, domain.ResumeReasonUserRequest))
			idx, err := turn.RequestLLM(ctx, nil)
			if !errors.Is(err, failure) || (idx == 0) != failure.Retryable {
				t.Fatalf("failed replay = (%d, %v), want %v", idx, err, failure)
			}
			reopened := sess.openProvider(models, nil)
			if !failure.Retryable {
				sess.readGroup(reopened.Resume(ctx, domain.ResumeReasonUserRequest))
			}
			_, group := sess.readGroup(reopened.RequestLLM(ctx, nil))
			wantCalls := len(turns)
			if reqs := models.streamReqs; len(reqs) != wantCalls || reqs[1].ContinuationID != "expired" || reqs[2].ContinuationID != "" || reqs[wantCalls-1].ContinuationID != "" {
				t.Fatalf("expected exactly one use of the expired continuation: %+v", reqs)
			}
			if next, ok := group[domain.CommitTypeContinuation].(domain.ContinuationGeminiPayload); !ok || next.InteractionID != "fresh" {
				t.Fatalf("new chain not recorded: %+v", group)
			}
		})
	}
}

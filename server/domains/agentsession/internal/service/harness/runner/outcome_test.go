package runner

import (
	"context"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestFailureAnchor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		reason domain.AbortReason
		want   op.Outcome
		code   string
	}{
		{context.Canceled, "", op.OutcomeCancelled, apperr.CodeRPCCanceled},
		{&llm.ProtocolError{Err: context.DeadlineExceeded}, domain.AbortReasonDeadlineExceeded, op.OutcomeDeadlineExceeded, apperr.CodeRPCDeadlineExceeded},
		{&llm.ProtocolError{Code: "stream_idle_timeout", OutcomeUncertain: true}, domain.AbortReasonUpstreamFailed, op.OutcomeUpstreamFailed, llm.CodeUpstreamFailed},
		{apperr.New(apperr.KindResourceExhausted, public.CodeRequestLimit, ""), domain.AbortReasonRequestLimit, op.OutcomeRequestLimit, public.CodeRequestLimit},
		{apperr.New(apperr.KindResourceExhausted, public.CodeToolLimit, ""), domain.AbortReasonToolLimit, op.OutcomeToolLimit, public.CodeToolLimit},
	} {
		failure := stopRequest(1, tc.err).Failure
		got, ok := turnview.AnchorContent(domain.CommitRecord{Payload: failure}).(op.Outcome)
		if err := failure.Validate(); err != nil || failure.AbortReason != tc.reason || !ok || got != tc.want || turnview.ErrorCode(got) != tc.code {
			t.Errorf("failure for %v: %+v, %v, outcome %v (%s), want %s, %v (%s)", tc.err, failure, err, got, turnview.ErrorCode(got), tc.reason, tc.want, tc.code)
		}
	}
	// Existing history still renders the original interrupted outcome.
	legacy := domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonInterrupted}
	if got, ok := turnview.AnchorContent(domain.CommitRecord{Payload: legacy}).(op.Outcome); legacy.Validate() != nil || !ok || got != op.OutcomeInterrupted || turnview.ErrorCode(got) != "agentcore.interrupted" {
		t.Errorf("unexpected historical outcome: %v", got)
	}
	if got := turnview.AnchorContent(domain.CommitRecord{Payload: domain.CompactionSummaryPayload{Summary: "internal"}}); got != nil {
		t.Errorf("checkpoint leaked into chat: %+v", got)
	}
}

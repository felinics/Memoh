package domain_test

import (
	"encoding/json/jsontext"
	"errors"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestProjectStateFromGroup(t *testing.T) {
	awaitDeadline := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	normalCall := domain.PendingToolCall{InstanceID: "ti-1", CallID: "c1", Name: "run_cmd"}
	awaitCall := domain.PendingToolCall{InstanceID: "ti-2", CallID: "c2", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &awaitDeadline}

	rec := func(ci int64, part int32, p domain.CommitPayload) domain.CommitRecord {
		return domain.CommitRecord{
			CommitIndex: ci,
			PartIndex:   part,
			CommitType:  p.CommitType(),
			Payload:     p,
		}
	}

	cases := []struct {
		name          string
		pending       domain.PendingToolsSnapshotPayload
		pendingCI     int64
		group         []domain.CommitRecord
		wantStage     domain.StateStage
		wantReason    domain.ResumeReason
		wantCancelled bool
		wantFailMsg   string
	}{
		{
			name:      "empty history",
			wantStage: domain.StateStageEmpty,
		},
		{
			name:      "pending tool strictly overrides later resume",
			pending:   domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{normalCall, awaitCall}},
			pendingCI: 8,
			group:     []domain.CommitRecord{rec(10, 0, domain.ResumePayload{Reason: domain.ResumeReasonUserRequest})},
			wantStage: domain.StateStageToolPending,
		},
		{
			name:      "await-only pending strictly overrides later resume",
			pending:   domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{awaitCall}},
			pendingCI: 8,
			group:     []domain.CommitRecord{rec(10, 0, domain.ResumePayload{Reason: domain.ResumeReasonRecovery})},
			wantStage: domain.StateStageAwaitPending,
		},
		{
			name:          "terminal completion at or after pending seals stale pending calls",
			pending:       domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{normalCall}},
			pendingCI:     8,
			group:         []domain.CommitRecord{rec(10, 0, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, Message: "stopped"})},
			wantStage:     domain.StateStageCompletedFailure,
			wantCancelled: true,
			wantFailMsg:   "stopped",
		},
		{
			name:      "empty pending tools falls through to history group",
			pending:   domain.PendingToolsSnapshotPayload{Calls: nil},
			pendingCI: 9,
			group:     []domain.CommitRecord{rec(10, 0, domain.CompletedToolPayload{Call: domain.ToolCall{InstanceID: "ti-ls", CallID: "c1", Name: "ls"}})},
			wantStage: domain.StateStageToolCompleted,
		},
		{
			name: "lifecycle Completed.Failure wins over TurnAborted in same group",
			group: []domain.CommitRecord{
				rec(10, 0, domain.TurnAbortedPayload{Message: "stopped"}),
				rec(10, 1, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, Message: "user cancel"}),
			},
			wantStage:     domain.StateStageCompletedFailure,
			wantCancelled: true,
			wantFailMsg:   "user cancel",
		},
		{
			name: "lifecycle Resume wins over CompactionHandoff in same group",
			group: []domain.CommitRecord{
				rec(10, 0, domain.CompactionHandoffPayload{ThroughCommitIndex: 9}),
				rec(10, 1, domain.ResumePayload{Reason: domain.ResumeReasonHandoff}),
				rec(10, 2, domain.ContinuationInvalidPayload{Reason: "handoff"}),
			},
			wantStage:  domain.StateStageResuming,
			wantReason: domain.ResumeReasonHandoff,
		},
		{
			name: "transparent SwitchRepair alongside UserMessage does not mask UserMessage",
			group: []domain.CommitRecord{
				rec(10, 0, domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}),
				rec(10, 1, domain.CompactionSwitchRepairPayload{Items: []jsontext.Value{jsontext.Value(`{"x":1}`)}}),
			},
			wantStage: domain.StateStageUserMessage,
		},
		{
			name: "lifecycle Completed.Success wins over CompactionSummary in same group",
			group: []domain.CommitRecord{
				rec(10, 0, domain.CompactionSummaryPayload{Summary: "sum"}),
				rec(10, 1, domain.CompletedSuccessPayload{}),
			},
			wantStage: domain.StateStageCompletedSuccess,
		},
		{
			name:      "standalone CompactionSummary maps to Compacted",
			group:     []domain.CommitRecord{rec(10, 0, domain.CompactionSummaryPayload{Summary: "sum"})},
			wantStage: domain.StateStageCompacted,
		},
		{
			name: "non-state tail part does not mask AssistantFinal",
			group: []domain.CommitRecord{
				rec(10, 0, domain.ReasoningPayload{VisibleText: "plan"}),
				rec(10, 1, domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}}),
				rec(10, 2, domain.ProviderRequestLogPayload{Protocol: llm.ProtocolResponses, Model: "gpt-5"}),
			},
			wantStage: domain.StateStageAssistantFinal,
		},
		{
			name:      "Work.Event maps to UserMessage",
			group:     []domain.CommitRecord{rec(10, 0, domain.TerminalExitedPayload{TerminalID: "t1"})},
			wantStage: domain.StateStageUserMessage,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.ProjectStateFromGroup(tc.pending, tc.pendingCI, tc.group)
			if got.Stage != tc.wantStage {
				t.Fatalf("Stage = %q, want %q", got.Stage, tc.wantStage)
			}
			if got.ResumeReason != tc.wantReason {
				t.Fatalf("ResumeReason = %q, want %q", got.ResumeReason, tc.wantReason)
			}
			if got.FailureCancelled != tc.wantCancelled || got.FailureReason != tc.wantFailMsg {
				t.Fatalf("Failure = (cancelled=%v, reason=%q), want (%v, %q)", got.FailureCancelled, got.FailureReason, tc.wantCancelled, tc.wantFailMsg)
			}
		})
	}
}

func TestValidateAndNormalizeCommitBatch(t *testing.T) {
	awaitDeadline := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	normalPending := func() ([]domain.PendingToolCall, error) {
		return []domain.PendingToolCall{{InstanceID: "ti-c1", CallID: "c1", Name: "run"}}, nil
	}
	awaitPending := func() ([]domain.PendingToolCall, error) {
		return []domain.PendingToolCall{{InstanceID: "ti-a1", CallID: "a1", Name: "await", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &awaitDeadline}}, nil
	}

	// Completion with open pending calls requests an automatic empty Snapshot.PendingTools reset.
	needReset, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}, normalPending)
	if err != nil || !needReset {
		t.Fatalf("completion with open pending = (needReset=%v, err=%v), want (true, nil)", needReset, err)
	}

	// Completion with explicit non-empty pending tools is structurally invalid.
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{
		domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{InstanceID: "ti-c1", CallID: "c1", Name: "run"}}},
		domain.CompletedFailurePayload{Kind: domain.FailureKindFailed},
	}, nil); !errors.Is(err, domain.ErrBatchInvalid) {
		t.Fatalf("completion with explicit non-empty pending err = %v, want ErrBatchInvalid", err)
	}

	// Duplicate lifecycle decisions in one group must fail.
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{
		domain.CompletedSuccessPayload{},
		domain.ResumePayload{},
	}, nil); !errors.Is(err, domain.ErrBatchInvalid) {
		t.Fatalf("duplicate lifecycle decision err = %v, want ErrBatchInvalid", err)
	}

	// Duplicate singleton snapshot in one group must fail.
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{
		domain.PendingToolsSnapshotPayload{Calls: nil},
		domain.PendingToolsSnapshotPayload{Calls: nil},
	}, nil); !errors.Is(err, domain.ErrBatchInvalid) {
		t.Fatalf("duplicate singleton snapshot err = %v, want ErrBatchInvalid", err)
	}

	// AssistantFinal while pending tools remain open must fail with ErrPendingStateConflict.
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{
		domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}},
	}, normalPending); !errors.Is(err, domain.ErrPendingStateConflict) {
		t.Fatalf("AssistantFinal with open pending err = %v, want ErrPendingStateConflict", err)
	}

	// Resume while EITHER ordinary OR await pending tools remain open must fail with ErrPendingStateConflict.
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{domain.ResumePayload{}}, normalPending); !errors.Is(err, domain.ErrPendingStateConflict) {
		t.Fatalf("Resume with ordinary pending err = %v, want ErrPendingStateConflict", err)
	}
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{domain.ResumePayload{}}, awaitPending); !errors.Is(err, domain.ErrPendingStateConflict) {
		t.Fatalf("Resume with await pending err = %v, want ErrPendingStateConflict", err)
	}

	// Pointer-valued payloads must obey the exact same batch invariants, and typed-nil pointers must fail without panicking.
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{
		domain.CompletedSuccessPayload{},
		&domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{InstanceID: "ti-c1", CallID: "c1", Name: "run"}}},
	}, nil); !errors.Is(err, domain.ErrBatchInvalid) {
		t.Fatalf("pointer non-empty pending alongside completion err = %v, want ErrBatchInvalid", err)
	}
	var typedNilPending *domain.PendingToolsSnapshotPayload
	if _, err := domain.ValidateAndNormalizeCommitBatch([]domain.CommitPayload{typedNilPending}, nil); !errors.Is(err, domain.ErrBatchInvalid) {
		t.Fatalf("typed-nil pointer payload err = %v, want ErrBatchInvalid", err)
	}
	if !domain.IsTransparentSwitchCheckpoint(&domain.CompactionSwitchRepairPayload{Protocol: llm.ProtocolResponses}) {
		t.Fatal("pointer-valued CompactionSwitchRepairPayload must be recognized as transparent")
	}
}

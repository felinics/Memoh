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
	awaitCall := domain.PendingToolCall{
		InstanceID: "ti-2", CallID: "c2", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent,
		WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d2", TimeoutAt: &awaitDeadline,
	}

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
			group:     []domain.CommitRecord{rec(10, 0, domain.ExecutionUpdatedPayload{WorkspaceID: "ws_1", ExecutionID: "exec_1", Status: "outcome_unknown"})},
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

func TestExecutionWaitKeepsOriginalInvocation(t *testing.T) {
	deadline := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	start := domain.PendingToolCall{
		InstanceID: "i1", CallID: "c1", ItemID: "item", Name: "spawn_script", Kind: domain.PendingCallKindStartExecution,
		Signature: "sig", OutputIndex: new(0), Arguments: jsontext.Value(`{"script":"pwd"}`),
		Raw: jsontext.Value(`{"n":9007199254740993}`), Extra: jsontext.Value(`{"future":true}`),
	}
	bound := start
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = "ws_1", "exec_1", "d1"
	bound.TimeoutAt = &deadline
	wait := bound
	wait.Kind = domain.PendingCallKindAwaitExecution
	if !start.SameInvocation(bound) || !bound.SameInvocation(wait) || !start.SameInvocation(wait) || !domain.ToolCallMatchesPending(wait.ToolCall(), start) {
		t.Fatal("binding and waiting must retain the original tool descriptor")
	}
	if start.Equal(bound) || bound.Equal(wait) || wait.SameInvocation(bound) || bound.SameInvocation(start) {
		t.Fatal("a stale start cannot settle or replace a registered wait")
	}
	for _, change := range []func(*domain.PendingToolCall){
		func(c *domain.PendingToolCall) { c.WorkspaceID = "ws_2" },
		func(c *domain.PendingToolCall) { c.ExecutionID = "exec_2" },
		func(c *domain.PendingToolCall) { c.DispatchID = "d2" },
		func(c *domain.PendingToolCall) { c.TimeoutAt = new(deadline.Add(time.Second)) },
		func(c *domain.PendingToolCall) { c.InstanceID = "i2" },
		func(c *domain.PendingToolCall) { c.Arguments = jsontext.Value(`{"script":"ls"}`) },
		func(c *domain.PendingToolCall) { c.Raw = jsontext.Value(`{"n":9007199254740992}`) },
		func(c *domain.PendingToolCall) { c.Signature = "other" },
		func(c *domain.PendingToolCall) { c.OutputIndex = new(1) },
		func(c *domain.PendingToolCall) { c.Extra = nil },
	} {
		changed := wait
		change(&changed)
		if bound.SameInvocation(changed) || wait.Equal(changed) {
			t.Fatalf("accepted a changed execution or invocation: %+v", changed)
		}
	}
	event := domain.PendingToolCall{
		InstanceID: "i2", CallID: "c1", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent,
		WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d2", TimeoutAt: &deadline,
		Arguments: jsontext.Value(`{"execution_id":"exec_1","yield_time_ms":30000}`),
	}
	for _, c := range []domain.PendingToolCall{start, bound, wait, event} {
		if err := c.Validate(); err != nil {
			t.Fatalf("%s: %v", c.Kind, err)
		}
		wantWait := c.Kind != domain.PendingCallKindStartExecution
		if c.IsAwaitCall() != wantWait || c.MatchesExecution("ws_1", "exec_1") != wantWait ||
			c.MatchesExecution("ws_2", "exec_1") || c.MatchesExecution("ws_1", "exec_2") {
			t.Fatalf("unexpected execution match for %+v", c)
		}
	}
}

func TestReadOutputDispatchNeverParks(t *testing.T) {
	t.Parallel()
	checkNonWaitingDispatch(t, domain.PendingToolCall{
		InstanceID: "i1", CallID: "c1", Name: "read_output", Kind: domain.PendingCallKindReadOutput,
		Arguments: jsontext.Value(`{"execution_id":"exec_1","offset":9007199254740993}`),
	})
}

func TestWriteStdinDispatchNeverParksAndSharesSingleClaimSlot(t *testing.T) {
	t.Parallel()
	write := domain.PendingToolCall{
		InstanceID: "i1", CallID: "c1", Name: "write_stdin", Kind: domain.PendingCallKindWriteStdin,
		Arguments: jsontext.Value(`{"execution_id":"exec_1","data":"ok"}`),
	}
	checkNonWaitingDispatch(t, write)
	boundWrite := write
	boundWrite.WorkspaceID, boundWrite.ExecutionID, boundWrite.DispatchID = "ws_1", "exec_1", "d1"
	boundStart := domain.PendingToolCall{
		InstanceID: "i2", CallID: "c2", Name: "spawn_script", Kind: domain.PendingCallKindStartExecution,
		WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d2",
		Arguments: jsontext.Value(`{"script":"pwd"}`),
	}
	boundStop := domain.PendingToolCall{
		InstanceID: "i3", CallID: "c3", Name: "stop_execution", Kind: domain.PendingCallKindStopExecution,
		WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d3",
		Arguments: jsontext.Value(`{"execution_id":"exec_1"}`),
	}
	boundPatch := domain.PendingToolCall{
		InstanceID: "i4", CallID: "c4", Name: "apply_patch", Kind: domain.PendingCallKindApplyPatch,
		WorkspaceID: "ws_1", DispatchID: "d4",
		Arguments: jsontext.Value(`{"patch":"draft\n"}`),
	}
	boundCalls := []domain.PendingToolCall{boundWrite, boundStart, boundStop, boundPatch}
	for i := range boundCalls {
		for j := i + 1; j < len(boundCalls); j++ {
			if (domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{boundCalls[i], boundCalls[j]}}).Validate() == nil {
				t.Fatalf("allowed two bound mutating calls together: %s and %s", boundCalls[i].Kind, boundCalls[j].Kind)
			}
		}
	}
	unboundSibling := write
	unboundSibling.InstanceID, unboundSibling.CallID = "i5", "c5"
	if err := (domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{boundWrite, unboundSibling}}).Validate(); err != nil {
		t.Fatalf("bound write must preserve unbound sibling: %v", err)
	}
	readSibling := domain.PendingToolCall{
		InstanceID: "i6", CallID: "c6", Name: "read_output", Kind: domain.PendingCallKindReadOutput,
		WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d6",
		Arguments: jsontext.Value(`{"execution_id":"exec_1"}`),
	}
	if err := (domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{boundWrite, readSibling}}).Validate(); err != nil {
		t.Fatalf("read-only dispatch must not collide with claim slot: %v", err)
	}
}

func TestStopExecutionDispatchNeverParks(t *testing.T) {
	t.Parallel()
	checkNonWaitingDispatch(t, domain.PendingToolCall{
		InstanceID: "i1", CallID: "c1", Name: "stop_execution", Kind: domain.PendingCallKindStopExecution,
		Arguments: jsontext.Value(`{"execution_id":"exec_1"}`),
	})
}

func TestPatchRecoveryKeepsOneFileDispatch(t *testing.T) {
	t.Parallel()
	request := domain.PendingToolCall{
		InstanceID: "i1", CallID: "c1", Name: "apply_patch", Kind: domain.PendingCallKindApplyPatch,
		Arguments: jsontext.Value(`{"patch":"draft\n"}`),
	}
	bound := request
	bound.WorkspaceID, bound.DispatchID = "ws_1", "d1"
	if !request.SameInvocation(bound) || bound.SameInvocation(request) || !domain.ToolCallMatchesPending(bound.ToolCall(), request) {
		t.Fatal("a patch can acquire its binding once, never lose it")
	}
	sibling := request
	sibling.InstanceID, sibling.CallID = "i2", "c2"
	for _, call := range []domain.PendingToolCall{request, bound} {
		snapshot := domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call, sibling}}
		kind, raw, err := domain.MarshalCommitPayload(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := domain.UnmarshalCommitPayload(kind, raw)
		if err != nil {
			t.Fatal(err)
		}
		pending, ok := restored.(domain.PendingToolsSnapshotPayload)
		if !ok {
			t.Fatalf("expected pending tools snapshot, got %T", restored)
		}
		state := domain.ProjectStateFromGroup(pending, 1, nil)
		if state.Stage != domain.StateStageToolPending || state.CanPark(true) || len(state.PendingCalls) != 2 ||
			!call.Equal(state.PendingCalls[0]) || !sibling.Equal(state.PendingCalls[1]) || call.RequiresExecutionOrigin() || call.IsAwaitCall() {
			t.Fatal("recovery must preserve both patch instances without an execution wait")
		}
		for _, change := range []func(*domain.PendingToolCall){
			func(c *domain.PendingToolCall) { c.Kind = domain.PendingCallKindTool },
			func(c *domain.PendingToolCall) { c.Name = "spawn_script" },
			func(c *domain.PendingToolCall) { c.ExecutionID = "exec_1" },
			func(c *domain.PendingToolCall) { c.TimeoutAt = new(time.Unix(100, 0)) },
			func(c *domain.PendingToolCall) { c.AwaitMeta = jsontext.Value(`{}`) },
			func(c *domain.PendingToolCall) { c.ImmediateOutcome = jsontext.Value(`{}`) },
			func(c *domain.PendingToolCall) { c.WorkspaceID = " " },
			func(c *domain.PendingToolCall) { c.DispatchID = " " },
		} {
			invalid := call
			change(&invalid)
			if invalid.Validate() == nil {
				t.Fatal("accepted invalid patch binding")
			}
		}
	}
	for _, change := range []func(*domain.PendingToolCall){
		func(c *domain.PendingToolCall) { c.WorkspaceID = "ws_2" },
		func(c *domain.PendingToolCall) { c.DispatchID = "d2" },
		func(c *domain.PendingToolCall) { c.Arguments = jsontext.Value(`{"patch":"changed"}`) },
	} {
		changed := bound
		change(&changed)
		if bound.SameInvocation(changed) {
			t.Fatal("a bound patch cannot change its dispatch, workspace or text")
		}
	}
	sibling.WorkspaceID, sibling.DispatchID = "ws_1", "d2"
	if (domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{bound, sibling}}).Validate() == nil {
		t.Fatal("two patches cannot compete for the session's send receipt")
	}
}

func checkNonWaitingDispatch(t *testing.T, request domain.PendingToolCall) {
	t.Helper()
	bound := request
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = "ws_1", "exec_1", "d1"
	if !request.SameInvocation(bound) || bound.SameInvocation(request) || bound.Equal(request) || !domain.ToolCallMatchesPending(bound.ToolCall(), request) {
		t.Fatalf("%s may acquire its own dispatch once without changing the invocation", request.Name)
	}
	wait := domain.PendingToolCall{
		InstanceID: "i2", CallID: "c2", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent,
		WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d2", TimeoutAt: new(time.Unix(100, 0)),
	}
	for _, call := range []domain.PendingToolCall{request, bound} {
		snapshot := domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{wait, call}}
		if err := snapshot.Validate(); err != nil {
			t.Fatal(err)
		}
		state := domain.ProjectStateFromGroup(snapshot, 1, nil)
		if !call.RequiresExecutionOrigin() || call.IsAwaitCall() || call.MatchesExecution("ws_1", "exec_1") || state.Stage != domain.StateStageToolPending || state.CanPark(true) {
			t.Fatalf("%s must require a start and stay runnable beside a wait for the same execution", call.Name)
		}
		for _, change := range []func(*domain.PendingToolCall){
			func(c *domain.PendingToolCall) { c.Name = "spawn_script" },
			func(c *domain.PendingToolCall) { c.TimeoutAt = wait.TimeoutAt },
			func(c *domain.PendingToolCall) { c.AwaitMeta = jsontext.Value(`{}`) },
			func(c *domain.PendingToolCall) { c.ImmediateOutcome = jsontext.Value(`{}`) },
		} {
			invalid := call
			change(&invalid)
			if invalid.Validate() == nil {
				t.Fatalf("accepted invalid %s: %+v", call.Name, invalid)
			}
		}
		for _, kind := range []domain.PendingCallKind{
			"", domain.PendingCallKindTool, domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitExecution,
			domain.PendingCallKindAwaitEvent, domain.PendingCallKindReadOutput, domain.PendingCallKindStopExecution,
		} {
			if kind == call.Kind {
				continue
			}
			changed := call
			changed.Kind = kind
			if changed.Validate() == nil || call.SameInvocation(changed) || changed.SameInvocation(bound) {
				t.Fatalf("%s cannot be reclassified as %q", call.Name, kind)
			}
		}
	}
	changed := bound
	changed.DispatchID = wait.DispatchID
	if bound.SameInvocation(changed) {
		t.Fatalf("%s cannot adopt a sibling's dispatch", bound.Name)
	}
}

func TestExecutionWaitRejectsIncompleteBindings(t *testing.T) {
	deadline := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		call domain.PendingToolCall
	}{
		{"unregistered start wait", domain.PendingToolCall{Name: "spawn_script", Kind: domain.PendingCallKindAwaitExecution}},
		{"unregistered execution deadline", domain.PendingToolCall{Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &deadline, Arguments: jsontext.Value(`{"execution_id":"exec_1"}`)}},
		{"missing workspace", domain.PendingToolCall{Name: "spawn_script", Kind: domain.PendingCallKindAwaitExecution, ExecutionID: "exec_1", DispatchID: "d1"}},
		{"missing dispatch", domain.PendingToolCall{Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, WorkspaceID: "ws_1", ExecutionID: "exec_1", TimeoutAt: &deadline}},
		{"read without workspace", domain.PendingToolCall{Name: "read_output", Kind: domain.PendingCallKindReadOutput, ExecutionID: "exec_1", DispatchID: "d1"}},
		{"read without execution", domain.PendingToolCall{Name: "read_output", Kind: domain.PendingCallKindReadOutput, WorkspaceID: "ws_1", DispatchID: "d1"}},
		{"read without dispatch", domain.PendingToolCall{Name: "read_output", Kind: domain.PendingCallKindReadOutput, WorkspaceID: "ws_1", ExecutionID: "exec_1"}},
		{"stop without workspace", domain.PendingToolCall{Name: "stop_execution", Kind: domain.PendingCallKindStopExecution, ExecutionID: "exec_1", DispatchID: "d1"}},
		{"stop without execution", domain.PendingToolCall{Name: "stop_execution", Kind: domain.PendingCallKindStopExecution, WorkspaceID: "ws_1", DispatchID: "d1"}},
		{"stop without dispatch", domain.PendingToolCall{Name: "stop_execution", Kind: domain.PendingCallKindStopExecution, WorkspaceID: "ws_1", ExecutionID: "exec_1"}},
		{"ordinary tool with dispatch", domain.PendingToolCall{Name: "run", Kind: domain.PendingCallKindTool, WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d1"}},
		{"wrong descriptor", domain.PendingToolCall{Name: "await_event", Kind: domain.PendingCallKindAwaitExecution, WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d1"}},
	} {
		tc.call.InstanceID, tc.call.CallID = "i1", "c1"
		if err := tc.call.Validate(); err == nil {
			t.Errorf("%s: invalid pending call accepted", tc.name)
		}
	}
}

func TestValidateAndNormalizeCommitBatch(t *testing.T) {
	awaitDeadline := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	normalPending := func() ([]domain.PendingToolCall, error) {
		return []domain.PendingToolCall{{InstanceID: "ti-c1", CallID: "c1", Name: "run"}}, nil
	}
	awaitPending := func() ([]domain.PendingToolCall, error) {
		return []domain.PendingToolCall{{
			InstanceID: "ti-a1", CallID: "a1", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent,
			WorkspaceID: "ws_1", ExecutionID: "exec_1", DispatchID: "d1", TimeoutAt: &awaitDeadline,
		}}, nil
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

func TestPreserveIntentFollowsReadiness(t *testing.T) {
	t.Parallel()
	for stage, ready := range map[domain.StateStage]bool{
		domain.StateStageEmpty: false, domain.StateStageUserMessage: true, domain.StateStageAssistantCommentary: true, domain.StateStageAssistantFinal: false,
		domain.StateStageToolPending: false, domain.StateStageAwaitPending: false, domain.StateStageToolCompleted: true, domain.StateStageResuming: true,
		domain.StateStageCompacted: false, domain.StateStageCompletedSuccess: false, domain.StateStageCompletedFailure: false,
	} {
		state := domain.AgentState{Stage: stage}
		if state.ResumesAfter(nil) != ready || !state.ResumesAfter(new(true)) || state.ResumesAfter(new(false)) {
			t.Errorf("%s: preserve=%t, want %t without changing an explicit choice", stage, state.ResumesAfter(nil), ready)
		}
	}
}

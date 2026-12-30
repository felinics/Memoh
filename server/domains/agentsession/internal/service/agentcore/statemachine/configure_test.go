package statemachine

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

type switchModel llm.ModelProfile

func TestSwitchLifecycle(t *testing.T) {
	t.Parallel()
	for _, stage := range []domain.StateStage{domain.StateStageEmpty, domain.StateStageAssistantFinal, domain.StateStageCompacted, domain.StateStageCompletedSuccess, domain.StateStageCompletedFailure} {
		before := domain.AgentState{Stage: stage, FailureReason: "original failure"}
		state, decision, err := configurationDecision(before, new(false))
		if err != nil || decision != nil || !reflect.DeepEqual(before, state) {
			t.Fatalf("settings changed %s: %+v, %+v, %v", stage, state, decision, err)
		}
	}
	for _, stage := range []domain.StateStage{domain.StateStageUserMessage, domain.StateStageAssistantCommentary, domain.StateStageToolCompleted, domain.StateStageResuming} {
		state, decision, err := configurationDecision(domain.AgentState{Stage: stage}, new(false))
		if err != nil || decision == nil {
			t.Fatalf("missing stop for %s: %v", stage, err)
		}
		group := []domain.CommitRecord{{CommitIndex: 2, CommitType: decision.CommitType(), Payload: decision}}
		got := domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 0, group)
		if !got.CanPark(true) || !got.FailureCancelled || !reflect.DeepEqual(got, state) {
			t.Fatalf("explicit stop from %s projected %+v", stage, got)
		}
	}
	state, decision, err := configurationDecision(domain.AgentState{Stage: domain.StateStageCompletedFailure}, new(true))
	if err != nil || decision != (domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}) || !state.CanRequestLLM() {
		t.Fatalf("explicit retry: %+v, %v", decision, err)
	}
	pending := domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{{CallID: "pending"}}}
	for _, resume := range []*bool{new(false), new(true)} {
		got, action, pendingErr := configurationDecision(pending, resume)
		if ae, ok := errors.AsType[*apperr.Error](pendingErr); !ok || ae.Code != public.CodeInvalidInput || action != nil || !reflect.DeepEqual(got, pending) {
			t.Fatalf("switch with pending tools: %+v, %+v, %v", got, action, pendingErr)
		}
	}
}

func (m switchModel) BindModel(context.Context, uuid.UUID, llm.ProviderID, string) (llm.BoundModel, error) {
	return m, nil
}

func (m switchModel) Profile() llm.ModelProfile { return llm.ModelProfile(m) }

func (switchModel) Stream(context.Context, llm.StreamRequest, func(llm.StreamEvent) error) (llm.StreamResult, error) {
	panic("configuration must not dispatch a request")
}

func TestUnchangedConfigurationPreservesWork(t *testing.T) {
	t.Parallel()
	saved := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolGeminiInteractions, Model: "main",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: "dev", Path: "/work"},
	}
	model := switchModel{Protocol: saved.Protocol, Model: llm.ModelSpec{ID: saved.Model, ContextWindow: new(int64(256000))}}
	current := &agentcore.Snapshot{Owner: &agentcore.Turn{Models: model}, Settings: saved}
	same := domain.SettingsChanges{Model: &saved.Model, Cwd: new(*saved.Cwd)}
	other := domain.ProviderSelection{ID: llm.NewProviderID(), Protocol: saved.Protocol}
	stop := domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, AbortReason: domain.AbortReasonCancelled}
	for _, tc := range []struct {
		stage  domain.StateStage
		patch  domain.SettingsChanges
		resume bool
		want   domain.CommitPayload
	}{
		{domain.StateStageUserMessage, same, false, nil},
		{domain.StateStageToolCompleted, same, false, nil},
		{domain.StateStageUserMessage, domain.SettingsChanges{ReasoningEffort: new(llm.ReasoningEffortAuto)}, false, nil},
		{domain.StateStageUserMessage, domain.SettingsChanges{ReasoningEffort: new(llm.ReasoningEffortHigh)}, false, stop},
		{domain.StateStageToolCompleted, domain.SettingsChanges{Provider: &other}, false, stop},
		{domain.StateStageToolCompleted, same, true, domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}},
	} {
		current.State = domain.AgentState{Stage: tc.stage}
		state, decision, err := configurationDecision(current.State, new(tc.resume))
		if err != nil {
			t.Fatal(err)
		}
		c := configuration{current: current, next: MergeSettings(saved, tc.patch), decision: decision}
		if err := c.selectReplay(t.Context(), model, state); err != nil {
			t.Fatal(err)
		}
		group, through := c.group(3, store.CommitInput{})
		want := []store.CommitInput{{Payload: c.next}}
		if tc.want != nil {
			want = append(want, store.CommitInput{Payload: tc.want})
		}
		if !reflect.DeepEqual(group, want) || through != nil {
			t.Errorf("%s, resume=%v: got %+v, %v; want %+v", tc.stage, tc.resume, group, through, want)
		}
	}
	model.Model.ID = "other"
	current.Owner.Models = model
	c := configuration{current: current, next: saved, decision: stop}
	err := c.selectReplay(t.Context(), model, current.State)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeInvalidInput {
		t.Fatalf("unchanged settings must recheck the binding: %v", err)
	}
}

func TestSwitchChecksOnlyTargetWindow(t *testing.T) {
	t.Parallel()
	saved := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "old"}
	next := MergeSettings(saved, domain.SettingsChanges{Model: new("next")})
	for _, window := range []*int64{new(int64(-1)), new(int64(0)), nil, new(int64(128000)), new(int64(255999)), new(int64(256000))} {
		model := switchModel{Protocol: next.Protocol, Model: llm.ModelSpec{ID: next.Model, ContextWindow: window}}
		current := &agentcore.Snapshot{Owner: &agentcore.Turn{Models: model}, Settings: saved}
		c := configuration{current: current, next: next}
		err := c.selectReplay(t.Context(), model, current.State)
		if window != nil && *window <= 0 {
			if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput || c.replay != nil {
				t.Fatalf("ineligible target selected: %+v, %v", c.replay, err)
			}
		} else if err != nil || c.replay == nil {
			t.Fatalf("eligible replacement rejected: %v", err)
		}
		if !reflect.DeepEqual(current.Settings, saved) {
			t.Fatal("target validation mutated the saved settings")
		}
	}
}

func TestSwitchGroup(t *testing.T) {
	t.Parallel()
	c := configuration{current: &agentcore.Snapshot{}, next: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses, Model: "main"}}
	group, through := c.group(8, store.CommitInput{})
	if len(group) != 1 || !reflect.DeepEqual(group[0].Payload, c.next) || through != nil {
		t.Fatalf("settings-only change: %+v, %v", group, through)
	}
	point := store.CommitInput{ID: domain.NewCommitID(), Payload: domain.CompactionHandoffPayload{
		ThroughCommitIndex: 8,
		Prefix:             &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}},
		PendingSuffix:      domain.PendingSuffix{ReplayBoundary: &domain.ReplayBoundary{}},
	}}
	group, through = c.group(8, point)
	if len(group) != 2 || !reflect.DeepEqual(group[0].Payload, c.next) || !reflect.DeepEqual(group[1], point) || through == nil || *through != 8 {
		t.Fatalf("checkpoint group: %+v, %v", group, through)
	}
	c.current.Continuation = domain.CommitRecord{CommitIndex: 3, Payload: domain.ContinuationGeminiPayload{InteractionID: "previous"}}
	c.decision = domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	group, through = c.group(9, point)
	if len(group) != 4 || !reflect.DeepEqual(group[0].Payload, c.next) || group[1].Payload != (domain.ContinuationInvalidPayload{Reason: "configuration changed"}) ||
		!reflect.DeepEqual(group[2], point) || group[3].Payload != c.decision || through == nil || *through != 9 {
		t.Fatalf("invalidation, checkpoint and resume must stay ordered: %+v, %v", group, through)
	}
}

func TestDeviceToHTTPWithoutCheckpoint(t *testing.T) {
	t.Parallel()
	c := configuration{
		current:  &agentcore.Snapshot{Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolACP}},
		next:     domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses, Model: "main"},
		decision: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest},
	}
	want := []store.CommitInput{{Payload: c.next}, {Payload: c.decision}}
	for _, head := range []int64{1, 2, 4} {
		group, through := c.group(head, store.CommitInput{})
		if through == nil || *through != head || !reflect.DeepEqual(group, want) {
			t.Fatalf("unfenced or unexpected device replay at %d: %+v, %v", head, group, through)
		}
	}
	c.current.Continuation = domain.CommitRecord{CommitIndex: 3, Payload: domain.ContinuationACPPayload{}}
	group, through := c.group(5, store.CommitInput{})
	if through == nil || *through != 5 || len(group) != 3 || !reflect.DeepEqual(group[0].Payload, c.next) ||
		group[1].Payload != (domain.ContinuationInvalidPayload{Reason: "configuration changed"}) || group[2].Payload != c.decision {
		t.Fatalf("device continuation must be invalidated before resume: %+v, %v", group, through)
	}
}

func TestDeviceHandoffRetention(t *testing.T) {
	t.Parallel()
	c := configuration{
		current:  &agentcore.Snapshot{},
		next:     domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolACP},
		decision: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest},
	}
	for _, head := range []int64{12, 15} {
		group, through := c.group(head, store.CommitInput{})
		if len(group) != 3 || !reflect.DeepEqual(group[0].Payload, c.next) || group[2].Payload != (domain.ResumePayload{Reason: domain.ResumeReasonHandoff}) {
			t.Fatalf("missing handoff at %d: %+v", head, group)
		}
		invalid, ok := group[1].Payload.(domain.ContinuationInvalidPayload)
		if !ok || invalid.HistoryUpperBound == nil || *invalid.HistoryUpperBound != head || through == nil || *through != head {
			t.Fatalf("handoff and retention boundaries diverged: %+v, %v", invalid, through)
		}
	}
	c.reuse = true
	group, through := c.group(15, store.CommitInput{})
	if len(group) != 2 || through != nil || group[1].Payload != (domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}) {
		t.Fatalf("compatible device continuation changed the resume intent: %+v, %v", group, through)
	}
}

func TestConfigurePreservesIntent(t *testing.T) {
	t.Parallel()
	saved := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolGeminiInteractions, Model: "main"}
	model := switchModel{Protocol: saved.Protocol, Model: llm.ModelSpec{ID: saved.Model, ContextWindow: new(int64(256000))}}
	resumed := domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	for _, tc := range []struct {
		name  string
		state domain.AgentState
		want  domain.CommitPayload
	}{
		{"new input", domain.AgentState{Stage: domain.StateStageUserMessage}, resumed},
		{"between tool calls", domain.AgentState{Stage: domain.StateStageToolCompleted}, resumed},
		{"commentary", domain.AgentState{Stage: domain.StateStageAssistantCommentary}, resumed},
		{"already resuming", domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: domain.ResumeReasonRecovery}, resumed},
		{"completed", domain.AgentState{Stage: domain.StateStageCompletedSuccess}, nil},
		{"failed", domain.AgentState{Stage: domain.StateStageCompletedFailure, FailureReason: "original failure"}, nil},
		{"cancelled", domain.AgentState{Stage: domain.StateStageCompletedFailure, FailureCancelled: true}, nil},
	} {
		for _, patch := range []domain.SettingsChanges{
			{Model: &saved.Model},
			{ReasoningEffort: new(llm.ReasoningEffortHigh)},
		} {
			current := &agentcore.Snapshot{Owner: &agentcore.Turn{Models: model}, Settings: saved, State: tc.state}
			state, decision, err := configurationDecision(tc.state, nil)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			c := configuration{current: current, next: MergeSettings(saved, patch), decision: decision}
			if err = c.selectReplay(t.Context(), model, state); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			want := []store.CommitInput{{Payload: c.next}}
			if tc.want != nil {
				want = append(want, store.CommitInput{Payload: tc.want})
			}
			if group, _ := c.group(3, store.CommitInput{}); !reflect.DeepEqual(group, want) {
				t.Errorf("%s: got %+v, want %+v", tc.name, group, want)
			}
		}
	}
	for _, stage := range []domain.StateStage{domain.StateStageAwaitPending, domain.StateStageToolPending} {
		pending := domain.AgentState{Stage: stage, PendingCalls: []domain.PendingToolCall{{CallID: "pending"}}}
		state, decision, err := configurationDecision(pending, nil)
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeInvalidInput || decision != nil || !reflect.DeepEqual(state, pending) {
			t.Errorf("%s: %+v, %+v, %v", stage, state, decision, err)
		}
	}
}

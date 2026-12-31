package llmprovider

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/acp"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestACPCompactionPreservesClosedResult(t *testing.T) {
	t.Parallel()
	continuation := domain.ContinuationACPPayload{ProviderID: llm.NewProviderID(), ExternalSessionID: "remote"}
	resume := domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	done := domain.CompletedSuccessPayload{}
	for _, stage := range []domain.StateStage{domain.StateStageCompletedSuccess, domain.StateStageCompletedFailure} {
		state := domain.AgentState{Stage: stage}
		if got := compactionPayloads(state, continuation, done); len(got) != 1 || got[0] != continuation {
			t.Fatalf("maintenance from %s must preserve the previous result: %+v", stage, got)
		}
		if got := compactionPayloads(state, continuation, resume); len(got) != 2 || got[1] != resume {
			t.Fatalf("explicit resume from %s: %+v", stage, got)
		}
	}
	if got := compactionPayloads(domain.AgentState{Stage: domain.StateStageUserMessage}, continuation, done); len(got) != 2 || got[1] != done {
		t.Fatalf("stopping active work must still complete it: %+v", got)
	}
}

func TestACPBuildPayloadsTerminationSemantics(t *testing.T) {
	t.Parallel()
	snap := &agentcore.Snapshot{
		Session: domain.Session{HeadCommitIndex: 3},
		Settings: domain.LlmSettingsSnapshotPayload{
			ProviderID: llm.NewProviderID(),
			Protocol:   llm.ProtocolACP,
			Model:      "claude-sonnet-4-5",
		},
	}

	cases := []struct {
		name        string
		text        string
		toolNote    string
		stopReason  string
		wantSuccess bool
		wantKind    domain.FailureKind
	}{
		{"end_turn_with_text", "done", "", "end_turn", true, ""},
		{"end_turn_with_tool_note_only", "", "[read_file: completed]", "end_turn", true, ""},
		{"end_turn_empty_reply", "", "", "end_turn", false, domain.FailureKindFailed},
		{"cancelled", "partial", "", "cancelled", false, domain.FailureKindCancelled},
		{"refusal", "nope", "", "refusal", false, domain.FailureKindFailed},
		{"max_tokens", "cut off", "", "max_tokens", false, domain.FailureKindFailed},
		{"error_stop", "", "", "error", false, domain.FailureKindFailed},
		{"empty_stop_reason", "partial", "", "", false, domain.FailureKindFailed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			col := &acpStreamCollector{start: time.Now()}
			if tc.text != "" {
				col.textBuf.WriteString(tc.text)
			}
			if tc.toolNote != "" {
				col.toolNotes = append(col.toolNotes, tc.toolNote)
			}
			payloads, ok := col.buildPayloads(snap, "ext_1", acp.PromptResult{StopReason: tc.stopReason})
			if ok != tc.wantSuccess {
				t.Fatalf("terminalSuccess = %t, want %t", ok, tc.wantSuccess)
			}
			var sawSuccess bool
			var failPayload *domain.CompletedFailurePayload
			for _, p := range payloads {
				switch v := p.(type) {
				case domain.CompletedSuccessPayload:
					sawSuccess = true
				case domain.CompletedFailurePayload:
					cp := v
					failPayload = &cp
				}
			}
			if tc.wantSuccess {
				if !sawSuccess || failPayload != nil {
					t.Fatalf("expected CompletedSuccessPayload only, got %#v", payloads)
				}
				return
			}
			if sawSuccess || failPayload == nil || failPayload.Kind != tc.wantKind {
				t.Fatalf("expected CompletedFailurePayload{Kind:%q}, got %#v", tc.wantKind, payloads)
			}
		})
	}
}

func TestACPCompactionPreservesResult(t *testing.T) {
	t.Parallel()
	continuation := domain.ContinuationACPPayload{ProviderID: llm.NewProviderID(), ExternalSessionID: "external"}
	resumed := domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	done := domain.CompletedSuccessPayload{}
	settled := []domain.CommitPayload{
		done,
		domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "original failure"},
	}
	for _, tc := range []struct {
		name     string
		history  []domain.CommitPayload
		resume   *bool
		decision domain.CommitPayload
	}{
		{"idle, omitted", settled, nil, nil},
		{"idle, false", settled, new(false), nil},
		{"idle, true", settled, new(true), resumed},
		{"active, omitted", []domain.CommitPayload{domain.UserMessagePayload{}}, nil, resumed},
		{"active, false", []domain.CommitPayload{domain.UserMessagePayload{}}, new(false), done},
	} {
		for _, last := range tc.history {
			state := domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 0, []domain.CommitRecord{{CommitIndex: 3, CommitType: last.CommitType(), Payload: last}})
			decision, err := compactDecision(state, tc.resume)
			if err != nil {
				t.Fatalf("%s after %s: %v", tc.name, last.CommitType(), err)
			}
			want := []domain.CommitPayload{continuation}
			if tc.decision != nil {
				want = append(want, tc.decision)
			}
			if got := compactionPayloads(state, continuation, decision); !slices.Equal(got, want) {
				t.Errorf("%s after %s: got %+v, want %+v", tc.name, last.CommitType(), got, want)
			}
		}
	}
}

func TestACPHandoffPrefixProjectsTrimHistoryAndGuidance(t *testing.T) {
	t.Parallel()
	bound := int64(3)
	snap := &agentcore.Snapshot{
		Session: domain.Session{HeadCommitIndex: 4},
		Continuation: domain.CommitRecord{
			CommitIndex: 3,
			Payload: domain.ContinuationInvalidPayload{
				Reason:            "configuration changed",
				HistoryUpperBound: &bound,
			},
		},
	}
	rows := []domain.CommitRecord{
		{CommitIndex: 1, PartIndex: 0, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Fix bug"}}}},
		{CommitIndex: 2, PartIndex: 0, Payload: domain.ProgressNotePayload{Message: "Investigated auth handler"}},
		{CommitIndex: 2, PartIndex: 1, Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Root cause identified."}}}},
		{CommitIndex: 4, PartIndex: 0, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Now patch it."}}}},
	}
	prefix := projectACPHandoffPrefix(snap, rows)
	for _, want := range []string{"Fix bug", "Investigated auth handler", "Root cause identified.", "memoh agent read"} {
		if !strings.Contains(prefix, want) {
			t.Fatalf("handoff prefix missing %q:\n%s", want, prefix)
		}
	}
	for _, forbidden := range []string{
		"memoh session list --parent",
		"memoh session list [--parent",
		"memoh session status",
		"memoh session history",
		"memoh session config get",
	} {
		if strings.Contains(prefix, forbidden) {
			t.Fatalf("handoff prefix must not contain %q:\n%s", forbidden, prefix)
		}
	}
	if strings.Contains(prefix, "Now patch it.") {
		t.Fatalf("handoff prefix must exclude trailing steer after HistoryUpperBound:\n%s", prefix)
	}
	trailing := trailingACPSteerParts(snap, rows)
	if len(trailing) != 1 || trailing[0].Text != "Now patch it." {
		t.Fatalf("trailing steer parts = %+v, want [Now patch it.]", trailing)
	}
}

// Exact prompts also prove that no URL, storage key or media text reaches the agent.
func TestACPPromptNamesOmittedAttachments(t *testing.T) {
	t.Parallel()
	const (
		execution = "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV"
		header    = `IndexEvent.Steer.ImEvent source="execution" event_id="` + execution + "\"\n\n"
	)
	image := domain.MessagePart{Type: domain.MessagePartTypeImage, Name: "shot.png", MIMEType: "image/png", StorageKey: "chat/secret-key"}
	file := domain.MessagePart{Type: domain.MessagePartTypeFile, Name: "a \"b\"\nc.txt", URL: "https://files.example/secret?sig=1"}
	unnamed := domain.MessagePart{Type: domain.MessagePartTypeImage, Text: "the chart", URL: "data:image/png;base64,c2VjcmV0"}
	for _, tc := range []struct {
		name  string
		parts []domain.MessagePart
		want  string
	}{
		{"text", replayText("compare these"), "compare these"},
		{"attachments only", []domain.MessagePart{image, file}, `[Omitted unsupported attachment "shot.png"]` + "\n" + `[Omitted unsupported attachment "a \"b\"\nc.txt"]`},
		{"around text", append([]domain.MessagePart{file}, append(replayText("compare these"), image)...), `[Omitted unsupported attachment "a \"b\"\nc.txt"]` + "\ncompare these\n" + `[Omitted unsupported attachment "shot.png"]`},
		{"no name", []domain.MessagePart{unnamed}, `[Omitted unsupported attachment "image"]`},
	} {
		for _, resumed := range []bool{false, true} {
			if got, ok := promptTextForCommit(domain.UserMessagePayload{Parts: tc.parts}, resumed); !ok || got != tc.want {
				t.Errorf("%s, resumed=%t: prompt = %q, %t; want %q", tc.name, resumed, got, ok, tc.want)
			}
			event := domain.ImEventPayload{Source: "execution", EventID: execution, Parts: tc.parts}
			if got, ok := promptTextForCommit(event, resumed); !ok || got != header+tc.want {
				t.Errorf("%s, resumed=%t: process prompt = %q, %t; want %q", tc.name, resumed, got, ok, header+tc.want)
			}
		}
		// A new external session needs earlier replies; a resumed one has them.
		if got, ok := promptTextForCommit(domain.AssistantFinalPayload{Parts: tc.parts}, false); !ok || got != "[Previous assistant reply]\n"+tc.want {
			t.Errorf("%s: previous reply = %q, %t", tc.name, got, ok)
		}
		if got, ok := promptTextForCommit(domain.AssistantFinalPayload{Parts: tc.parts}, true); ok || got != "" {
			t.Errorf("%s: resumed session repeats its reply: %q", tc.name, got)
		}
	}
}

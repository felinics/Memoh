package turncontrol

import (
	"context"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type fakeStopReader struct {
	inputs map[string]domain.CommitRecord
	latest *domain.CommitRecord
}

func TestManagedRevertClockEnvelope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		clock *int64
		wire  string
	}{
		{nil, `{"text":"next"}`},
		{new(int64), `{"text":"next","managed_revert_clock":0}`},
		{new(int64(3)), `{"text":"next","managed_revert_clock":3}`},
	} {
		payload, err := json.Marshal(Input{Text: "next", ManagedRevertClock: tc.clock})
		if err != nil || string(payload) != tc.wire {
			t.Fatalf("encoded input = %s, %v; want %s", payload, err, tc.wire)
		}
		entry := store.TurnControl{ExpectedTurnClock: 4, Payload: tc.wire}
		in, system, err := DecodeTurnControl(entry)
		if err != nil || system || in.Text != "next" || (in.ManagedRevertClock == nil) != (tc.clock == nil) ||
			tc.clock != nil && *in.ManagedRevertClock != *tc.clock {
			t.Fatalf("decoded input = %+v, %v", in, err)
		}
		for _, rev := range []int64{0, 3} {
			session := domain.Session{TurnClock: 4, RevertClock: rev}
			if got := HasRunnableInput([]store.TurnControl{entry}, session); got != (tc.clock == nil || *tc.clock == rev) {
				t.Fatalf("runnable %s at revision %d = %t", tc.wire, rev, got)
			}
		}
	}
	for _, entry := range []store.TurnControl{
		{Payload: `{"text":"x","managed_revert_clock":-1}`},
		{Payload: `{"text":"x","managed_revert_clock":null}`},
		{Payload: `{"text":"x","managed_revert_clock":"0"}`},
		{Scope: store.ScopeSystem, Payload: `{"system":{"kind":"recovery_resume","recovery_resume":{}},"managed_revert_clock":0}`},
		{Payload: `{"command":{"kind":"create_ask","create_ask":{"form":{"questions":[{"id":"q","question":"Continue?"}]}}},"managed_revert_clock":0}`},
		{ExpectedTurnClock: 4, Payload: `{"answer":{"ask_id":1,"expected_turn_clock":4,"response":{"answers":{"q":{"skipped":true}}}},"managed_revert_clock":0}`},
	} {
		if _, _, err := DecodeTurnControl(entry); err == nil {
			t.Errorf("accepted invalid revision envelope: %s", entry.Payload)
		}
	}
}

func TestRecoveredAttachmentEnvelope(t *testing.T) {
	t.Parallel()
	files := []op.Attachment{
		{Kind: "image", MIMEType: "image/png", Name: "shot.png", StorageKey: "chat/shot"},
		{Kind: "file", MIMEType: "text/plain", Name: "note.txt", URL: "data:text/plain;base64,aGk="},
	}
	opening := Input{
		Attachments: files, Actor: uuid.NewV7(), Conversation: uuid.NewV7(),
		Settings: &domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "m"},
	}
	for _, tc := range []struct {
		name          string
		clock, atTurn int64
		in, want      Input
	}{
		{"opening", 0, 0, opening, opening},
		{"next turn", 4, 4, Input{Attachments: files}, Input{Attachments: files}},
		{"follow-up outlives its turn", 4, 5, Input{Attachments: files, Predecessor: "owner"}, Input{Attachments: files, Predecessor: "owner"}},
		{"blank text", 4, 4, Input{Text: " \n", Attachments: files}, Input{Attachments: files}},
		{"text kept verbatim", 4, 4, Input{Text: " look\n", Attachments: files}, Input{Text: " look\n", Attachments: files}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload, err := json.Marshal(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			entry := store.TurnControl{ExpectedTurnClock: tc.clock, Payload: string(payload)}
			got, system, err := DecodeTurnControl(entry)
			if err != nil || system || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decoded input = %+v, %t, %v; want %+v", got, system, err, tc.want)
			}
			if !HasRunnableInput([]store.TurnControl{entry}, domain.Session{TurnClock: tc.atTurn}) {
				t.Fatal("attachment input does not wake its session")
			}
		})
	}
	for _, payload := range []string{`{}`, `{"text":" \n"}`, `{"attachments":[]}`, `{"text":" ","predecessor":"owner"}`} {
		if _, _, err := DecodeTurnControl(store.TurnControl{ExpectedTurnClock: 4, Payload: payload}); err == nil {
			t.Errorf("accepted empty input: %s", payload)
		}
	}
}

func TestRecoveryResumeControlEncodeDecodeAndDeterminism(t *testing.T) {
	t.Parallel()

	ctrl, err := NewRecoveryResumeControl(2, 5, 19)
	if err != nil {
		t.Fatalf("NewRecoveryResumeControl: %v", err)
	}
	encoded, reason, err := EncodeSystemControl(ctrl)
	if err != nil {
		t.Fatalf("EncodeSystemControl: %v", err)
	}
	if reason != domain.WakeupReasonRecovery {
		t.Fatalf("EncodeSystemControl wakeup reason = %q, want %q", reason, domain.WakeupReasonRecovery)
	}
	if encoded.Scope != store.ScopeSystem || encoded.MessageID == "" {
		t.Fatalf("unexpected recovery control ID %q", encoded.MessageID)
	}
	if encoded.ExpectedTurnClock != 0 {
		t.Fatalf("unexpected encoded control: %+v", encoded)
	}

	// Same target produces the exact same deterministic ID for deduplication.
	ctrl2, err := NewRecoveryResumeControl(2, 5, 19)
	if err != nil {
		t.Fatal(err)
	}
	encoded2, _, err := EncodeSystemControl(ctrl2)
	if err != nil {
		t.Fatal(err)
	}
	if encoded != encoded2 {
		t.Fatalf("non-deterministic recovery control: %+v vs %+v", encoded, encoded2)
	}

	// Different frontiers must not suppress one another.
	advanced, err := NewRecoveryResumeControl(2, 5, 20)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := EncodeSystemControl(advanced)
	if err != nil {
		t.Fatal(err)
	}
	if other.MessageID == encoded.MessageID || other.Scope != store.ScopeSystem {
		t.Fatalf("recovery ID did not follow the durable frontier: %+v", other)
	}

	decodedInput, isSys, err := DecodeTurnControl(encoded)
	if err != nil || !isSys || decodedInput.System == nil || decodedInput.System.RecoveryResume == nil || *decodedInput.System.RecoveryResume != *ctrl.RecoveryResume {
		t.Fatalf("DecodeTurnControl = (%+v, %t, %v)", decodedInput, isSys, err)
	}
	if custIn, isCustSys, custErr := DecodeTurnControl(store.TurnControl{MessageID: encoded.MessageID, Payload: `{"text":"hello"}`}); custErr != nil || isCustSys || custIn.Text != "hello" {
		t.Fatalf("customer payload DecodeTurnControl = (%+v, %t, %v), want (text=hello, false, nil)", custIn, isCustSys, custErr)
	}
	// Reject mixed customer + system fields via shared DecodeTurnControl.
	if _, isMixedSys, mixedErr := DecodeTurnControl(store.TurnControl{
		Scope:     store.ScopeSystem,
		MessageID: encoded.MessageID,
		Payload:   `{"text":"hijack","system":{"kind":"recovery_resume","recovery_resume":{"revert_clock":0,"interrupted_turn_clock":1,"main_track_commit_index":1}}}`,
	}); mixedErr == nil || !isMixedSys {
		t.Fatalf("mixed system+text control must fail validation: isSys=%t err=%v", isMixedSys, mixedErr)
	}

	var decoded Input
	if err := json.Unmarshal([]byte(encoded.Payload), &decoded); err != nil {
		t.Fatalf("unmarshal recovery payload: %v", err)
	}
	if decoded.Text != "" || decoded.Command != nil || decoded.System == nil || decoded.System.RecoveryResume == nil {
		t.Fatalf("decoded recovery input mixed customer fields: %+v", decoded)
	}

	if _, err := NewRecoveryResumeControl(-1, 1, 0); err == nil {
		t.Fatal("expected error for negative revert clock")
	}
	if err := (SystemControl{Kind: "bogus"}).Validate(); err == nil {
		t.Fatal("expected error for unknown system control kind")
	}
	if err := (SystemControl{
		Kind:           SystemKindRecoveryResume,
		RecoveryResume: &RecoveryResumeControl{MainTrackCommitIndex: -1},
	}).Validate(); err == nil {
		t.Fatal("expected error for invalid frontier")
	}
	for _, bad := range []store.TurnControl{
		{Scope: store.ScopeSystem, ExpectedTurnClock: 4, Payload: `{"answer":{"ask_id":1,"expected_turn_clock":4,"response":{"answers":{"q":{"skipped":true}}}},"system":{"kind":"recovery_resume","recovery_resume":{"revert_clock":0,"interrupted_turn_clock":1,"main_track_commit_index":1}}}`},
		{Scope: store.ScopeClient, Payload: encoded.Payload},
		{Scope: store.ScopeSystem, Payload: `{"text":"client"}`},
		{Payload: `{"text":"client"}`, Corrupted: true},
		{Payload: `{"text":"mixed","command":{"kind":"resume"}}`},
		{Payload: `{"command":{"kind":"unknown"}}`},
		{Payload: `{"command":{"kind":"compact","resume":"later"}}`},
		{Payload: `{"command":{"kind":"progress"}}`},
		{Payload: `{"command":{"kind":"progress","text":" "},"predecessor":"owner"}`},
		{Payload: `{"command":{"kind":"resume"},"predecessor":"owner"}`},
		{Scope: store.ScopeSystem, Payload: `{"system":{"kind":"recovery_resume","recovery_resume":{}},"predecessor":"owner"}`},
		{Scope: store.ScopeSystem, Payload: `{"system":{"kind":"recovery_resume","recovery_resume":{}},"command":{"kind":"progress","text":"working"},"predecessor":"owner"}`},
		{Payload: `{}`},
	} {
		if _, system, decodeErr := DecodeTurnControl(bad); decodeErr == nil || system != (bad.Scope == store.ScopeSystem) {
			t.Errorf("invalid control %+v: system=%t err=%v", bad, system, decodeErr)
		}
	}
}

func TestProjectPhaseAndRunnableInput(t *testing.T) {
	t.Parallel()
	session := domain.Session{TurnClock: 4, TurnOpen: true}
	for _, tc := range []struct {
		stage domain.StateStage
		want  WatchdogAgentPhase
	}{
		{domain.StateStageEmpty, PhaseParked},
		{domain.StateStageAssistantFinal, PhaseParked},
		{domain.StateStageCompacted, PhaseParked},
		{domain.StateStageCompletedSuccess, PhaseParked},
		{domain.StateStageCompletedFailure, PhaseParked},
		{domain.StateStageAwaitPending, PhaseParked},
		{domain.StateStageToolPending, PhaseToolPending},
		{domain.StateStageUserMessage, PhaseNeedsResume},
		{domain.StateStageAssistantCommentary, PhaseNeedsResume},
		{domain.StateStageToolCompleted, PhaseNeedsResume},
		{domain.StateStageResuming, PhaseResuming},
	} {
		state := domain.AgentState{Stage: tc.stage}
		if got := ProjectPhase(state); got != tc.want {
			t.Errorf("stage=%s phase=%v want=%v", tc.stage, got, tc.want)
		}
	}
	await := domain.AgentState{Stage: domain.StateStageAwaitPending, PendingCalls: []domain.PendingToolCall{{ImmediateOutcome: []byte(`{}`)}}}
	if ProjectPhase(await) != PhaseNeedsResume {
		t.Fatal("an immediate outcome cannot be parked")
	}
	ignored := []store.TurnControl{
		{ExpectedTurnClock: 4, Payload: `{"command":{"kind":"progress","text":"working"}}`},
		{ExpectedTurnClock: 4, Payload: `{"command":{"kind":"progress","text":"working"},"predecessor":"owner"}`},
		{ExpectedTurnClock: 4, Payload: `{"command":{"kind":"create_ask","create_ask":{"form":{"questions":[{"id":"q","question":"Continue?"}]}}}}`},
		{ExpectedTurnClock: 4, Payload: `{"command":{"kind":"invalid"}}`},
		{ExpectedTurnClock: 4, Payload: `{"text":"damaged"}`, Corrupted: true},
		{ExpectedTurnClock: 3, Payload: `{"text":"stale"}`},
		{ExpectedTurnClock: 3, Payload: `{"command":{"kind":"resume"}}`},
	}
	if HasRunnableInput(ignored, session) {
		t.Fatal("notes, damaged controls and stale standalone commands must not suppress recovery")
	}
	for _, valid := range []store.TurnControl{
		{ExpectedTurnClock: 4, Payload: `{"answer":{"ask_id":1,"expected_turn_clock":4,"response":{"answers":{"q":{"skipped":true}}}}}`},
		{ExpectedTurnClock: 3, Payload: `{"answer":{"ask_id":1,"expected_turn_clock":3,"response":{"answers":{"q":{"skipped":true}}}},"predecessor":"earlier"}`},
		{ExpectedTurnClock: 4, Payload: `{"command":{"kind":"resume"}}`},
		{ExpectedTurnClock: 4, Payload: `{"text":"fresh"}`},
		{ExpectedTurnClock: 3, Payload: `{"text":"follow up","predecessor":"earlier"}`},
	} {
		if !HasRunnableInput([]store.TurnControl{ignored[0], valid}, session) {
			t.Errorf("missed runnable control %+v", valid)
		}
	}
}

func TestResolveStopIdentity(t *testing.T) {
	t.Parallel()

	session := domain.Session{
		TenantID:    uuid.NewV7(),
		ID:          public.NewSessionID(),
		RevertClock: 1,
		TurnClock:   4,
	}

	// Existing StopID wins over fallback derivation.
	withExplicit := store.TurnCancel{StopID: "stop-explicit", TargetMessageID: "msg-1"}
	if got := ResolveCancelStopID(withExplicit, session); got != "stop-explicit" {
		t.Fatalf("ResolveCancelStopID(explicit) = %q, want stop-explicit", got)
	}

	// Fallback uses StopCommandID when present, otherwise deterministic clock key.
	withReasonCmd := store.TurnCancel{Reason: domain.CompletedFailurePayload{StopCommandID: "cmd-stop"}}
	if got := ResolveCancelStopID(withReasonCmd, session); got != "cmd-stop" {
		t.Fatalf("ResolveCancelStopID(reason) = %q, want cmd-stop", got)
	}
	if got := ResolveCancelStopID(store.TurnCancel{}, session); got != "cancel:1:4" {
		t.Fatalf("ResolveCancelStopID(fallback) = %q, want cancel:1:4", got)
	}

	if got := ResolveCommitStopCommandID("control:compact-1", "owner-1", "owner-1", false, "stop-1"); got != "control:compact-1" {
		t.Fatalf("interrupted summary source = %q, want control:compact-1", got)
	}
	if got := ResolveCommitStopCommandID("", "owner-1", "owner-1", false, ""); got != "chat:owner-1" {
		t.Fatalf("ResolveCommitStopCommandID(fallback) = %q, want chat:owner-1", got)
	}
	if got := ResolveCommitStopCommandID("", "", "cmd-1", false, "stop-1"); got != "control:cmd-1" {
		t.Fatalf("ResolveCommitStopCommandID(unacked control) = %q, want control:cmd-1", got)
	}
	if got := ResolveCommitStopCommandID("", "owner-1", "owner-1", false, "stop-1"); got != "stop-1" {
		t.Fatalf("ResolveCommitStopCommandID(acked owner) = %q, want stop-1", got)
	}
	if got := ResolveCommitStopCommandID("", "", "cmd-1", true, "stop-1"); got != "stop-1" {
		t.Fatalf("ResolveCommitStopCommandID(internal) = %q, want stop-1", got)
	}
}

func (f *fakeStopReader) FindInput(_ context.Context, _ db.Reader, _ uuid.UUID, _ public.SessionID, sourceEventID string) (*domain.CommitRecord, bool, error) {
	rec, ok := f.inputs[sourceEventID]
	if !ok {
		return nil, false, nil
	}
	cp := rec
	return &cp, true, nil
}

func (f *fakeStopReader) GetLatestCommitByType(_ context.Context, _ db.Reader, _ store.GetLatestCommitByTypeParams) (domain.CommitRecord, bool, error) {
	if f.latest == nil {
		return domain.CommitRecord{}, false, nil
	}
	return *f.latest, true, nil
}

func TestCancelTargetsQueuedHead(t *testing.T) {
	t.Parallel()
	client := store.TurnControl{MessageID: "same"}
	system := store.TurnControl{MessageID: client.MessageID, Scope: store.ScopeSystem}
	cancel := &store.TurnCancel{TargetScope: store.ScopeClient, TargetMessageID: client.MessageID}
	if !CancelTargetsQueuedHead(cancel, []store.TurnControl{client, system}) {
		t.Fatal("zero scope must match a client stop")
	}
	if CancelTargetsQueuedHead(nil, []store.TurnControl{client}) || CancelTargetsQueuedHead(cancel, nil) ||
		CancelTargetsQueuedHead(cancel, []store.TurnControl{system, client}) ||
		CancelTargetsQueuedHead(cancel, []store.TurnControl{{MessageID: "other"}, client}) ||
		CancelTargetsQueuedHead(&store.TurnCancel{}, []store.TurnControl{{}}) {
		t.Fatal("only an exact client match at the head can inherit cancellation")
	}
	cancel.TargetScope = store.ScopeSystem
	if CancelTargetsQueuedHead(cancel, []store.TurnControl{client}) || CancelTargetsQueuedHead(cancel, []store.TurnControl{system}) {
		t.Fatal("system cancellation must not consume an unacknowledged client submission")
	}
}

func TestResolveStopRecordRejectsUnrelatedHistoricalFailure(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	session := domain.Session{
		TenantID:        uuid.NewV7(),
		ID:              public.NewSessionID(),
		RevertClock:     1,
		TurnClock:       3,
		HeadCommitIndex: 10,
		TurnOpen:        false,
	}
	completedFailure := domain.AgentState{Stage: domain.StateStageCompletedFailure}

	// Historical Completed.Failure from a previous stop must NOT satisfy a new stopID.
	historical := domain.CommitRecord{
		CommitIndex: 5,
		CommitType:  domain.CommitTypeCompletedFailure,
		Payload: domain.CompletedFailurePayload{
			Kind:          domain.FailureKindCancelled,
			StopCommandID: "old-stop-id",
			CancelID:      "old-stop-id",
		},
	}
	reader := &fakeStopReader{
		inputs: map[string]domain.CommitRecord{
			"old-msg": {CommitIndex: 4},
			"new-msg": {CommitIndex: 8},
		},
		latest: &historical,
	}

	cancelReq := &store.TurnCancel{
		StopID:          "new-stop-id",
		TargetMessageID: "new-msg",
		Reason:          domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled},
	}
	ev, found, err := ResolveStopRecordLocked(ctx, reader, nil, session, completedFailure, cancelReq)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Fatalf("historical Completed.Failure falsely marked new stop as persisted: %+v", ev)
	}

	// The same record can be matched both before and after sealing the fence.
	matchingRec := domain.CommitRecord{
		CommitIndex: 10,
		CommitType:  domain.CommitTypeCompletedFailure,
		Payload: domain.CompletedFailurePayload{
			Kind:          domain.FailureKindCancelled,
			StopCommandID: "control:compact-1",
			CancelID:      "new-stop-id",
		},
	}
	reader.latest = &matchingRec
	openSession := session
	openSession.TurnOpen = true
	ev, found, err = ResolveStopRecordLocked(ctx, reader, nil, openSession, completedFailure, cancelReq)
	if err != nil || !found || ev.CommitIndex != 10 {
		t.Fatalf("matching failure before sealing: %+v, %v", ev, err)
	}

	// The cancel ID still matches after closing a standalone command.
	ev, found, err = ResolveStopRecordLocked(ctx, reader, nil, session, completedFailure, cancelReq)
	if err != nil {
		t.Fatal(err)
	}
	if !found || ev.CommitIndex != 10 {
		t.Fatalf("matching closed failure should be persisted: %+v", ev)
	}

	// Once a summary is bound, neither the stop ID nor the command alone suffices.
	cancelReq.CommandID = "control:compact-1"
	for _, tc := range []struct {
		source, command, stop string
		want                  bool
	}{
		{"control:compact-1", "control:compact-1", "new-stop-id", true},
		{"control:other", "control:compact-1", "new-stop-id", false},
		{"control:compact-1", "control:other", "new-stop-id", false},
		{"control:compact-1", "control:compact-1", "old-stop-id", false},
	} {
		matchingRec.SourceEventID = "stop:Completed.Failure:" + tc.source
		matchingRec.Payload = domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, StopCommandID: tc.command, CancelID: tc.stop}
		ev, found, err = ResolveStopRecordLocked(ctx, reader, nil, session, completedFailure, cancelReq)
		if err != nil || found != tc.want {
			t.Fatalf("bound stop %+v: evidence=%+v err=%v", tc, ev, err)
		}
	}
}

func TestExecutionOriginEnvelope(t *testing.T) {
	t.Parallel()
	execution := workspace.NewExecutionID().String()
	origin := `"execution_id":"` + execution + `"`
	file := op.Attachment{Kind: "file", MIMEType: "text/plain", Name: "note.txt", StorageKey: "chat/note"}
	for _, tc := range []struct {
		wire string
		want Input
	}{
		{`{"text":"report",` + origin + `}`, Input{Text: "report", ExecutionID: execution}},
		{`{"text":"report",` + origin + `,"predecessor":"owner"}`, Input{Text: "report", ExecutionID: execution, Predecessor: "owner"}},
		{`{"text":"report"}`, Input{Text: "report"}},
	} {
		in, system, err := DecodeTurnControl(store.TurnControl{ExpectedTurnClock: 4, Payload: tc.wire})
		if err != nil || system || !reflect.DeepEqual(in, tc.want) {
			t.Fatalf("DecodeTurnControl(%s) = (%+v, %t, %v)", tc.wire, in, system, err)
		}
		if raw, err := json.Marshal(in); err != nil || strings.Contains(string(raw), "execution_id") != (tc.want.ExecutionID != "") {
			t.Fatalf("encoded origin = %s, %v", raw, err)
		}
	}
	want := Input{Attachments: []op.Attachment{file}, ExecutionID: execution}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if in, _, err := DecodeTurnControl(store.TurnControl{ExpectedTurnClock: 4, Payload: string(raw)}); err != nil || !reflect.DeepEqual(in, want) {
		t.Fatalf("attachment-only process input = %+v, %v", in, err)
	}
	for _, wire := range []string{
		`{` + origin + `}`,
		`{"text":"report","execution_id":"` + strings.ToUpper(execution) + `"}`,
		`{"text":"report","execution_id":"exec_123"}`,
		`{"answer":{"ask_id":1,"expected_turn_clock":4,"response":{"answers":{"q":{"skipped":true}}}},` + origin + `}`,
		`{"command":{"kind":"resume"},` + origin + `}`,
	} {
		if _, system, err := DecodeTurnControl(store.TurnControl{ExpectedTurnClock: 4, Payload: wire}); err == nil || system {
			t.Errorf("accepted invalid execution origin %s", wire)
		}
	}
	if _, system, err := DecodeTurnControl(store.TurnControl{
		Scope:   store.ScopeSystem,
		Payload: `{"system":{"kind":"recovery_resume","recovery_resume":{"revert_clock":0,"interrupted_turn_clock":1,"main_track_commit_index":1}},` + origin + `}`,
	}); err == nil || !system {
		t.Errorf("system control accepted an execution origin: %v", err)
	}
}

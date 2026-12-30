package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func managedInputBody(t *testing.T, req llm.StreamRequest) string {
	t.Helper()
	raw, err := json.Marshal(req.Input)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func recordModelInput(t *testing.T, seen chan<- string, reply string) scriptedModelStep {
	t.Helper()
	return func(ctx context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		seen <- managedInputBody(t, req)
		return stepFinalText(reply)(ctx, req, emit)
	}
}

func awaitModelInput(t *testing.T, seen <-chan string, desc string) string {
	t.Helper()
	select {
	case body := <-seen:
		return body
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never reached the model", desc)
		return ""
	}
}

func managedExecutionCaller(t *testing.T, h *testAwaitHarness, conv, execution, workspaceID string) (context.Context, op.ManagedAskCaller) {
	t.Helper()
	id, err := workspace.ParseExecutionID(execution)
	if err != nil {
		t.Fatal(err)
	}
	caller := op.ManagedAskCaller{
		TenantID: h.tenantID, ActorID: h.actorID, SessionID: h.sessionID(conv).String(),
		ExecutionID: execution, WorkspaceID: workspaceID,
	}
	ac := authctxtest.Machine(id.UUID(), h.tenantID, authctx.CredentialMachine, workspace.PermTool)
	ac.CredentialID = "tool:" + caller.ExecutionID
	return authctx.WithContext(t.Context(), ac), caller
}

func seedExecutionSession(t *testing.T, h *testAwaitHarness, conv, execution, workspaceID string) domain.Session {
	t.Helper()
	conversation, err := uuid.Parse(conv)
	if err != nil {
		t.Fatal(err)
	}
	opening := uuid.NewV7().String()
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: h.providerID, Protocol: llm.ProtocolResponses, Model: "mock-model",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: workspaceID, Path: "."},
	}
	start := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "start", Name: "spawn_script",
		Kind: domain.PendingCallKindStartExecution, Arguments: []byte(`{"script":"pwd","yield_time_ms":0}`),
	}
	var closed domain.Session
	err = h.env.PrimaryPools.Worker.WithinTenantTx(t.Context(), h.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		st := store.New().WithLease(uuid.NewV7().String())
		sid := h.sessionID(conv)
		current, _, createErr := st.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			ID: sid, TenantID: h.tenantID, ActorID: &h.actorID, ConversationID: &conversation,
		}, []store.CommitInput{
			{SourceEventID: "settings:" + opening, Payload: settings},
			{SourceEventID: opening, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "start"}}}},
		})
		if createErr != nil {
			return createErr
		}
		if _, createErr = st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: sid, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{start}}}},
		}); createErr != nil {
			return createErr
		}
		bound := start
		bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = workspaceID, execution, domain.NewToolInstanceID()
		if _, createErr = st.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: h.tenantID, SessionID: sid, Fence: current.Fence(), ExpectedCall: start, NewCall: bound,
		}); createErr != nil {
			return createErr
		}
		if _, createErr = st.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
			TenantID: h.tenantID, SessionID: sid, Fence: current.Fence(),
			Settlements: []store.PendingToolSettlement{{
				ExpectedCall: bound, SettlementKind: domain.SettlementExecuted,
				Result: domain.ToolResult{Output: []byte(`{"execution_id":"` + execution + `","phase":"running"}`)},
			}},
		}); createErr != nil {
			return createErr
		}
		if _, createErr = st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: sid, Fence: current.Fence(),
			Commits: []store.CommitInput{
				{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "started"}}}},
				{Payload: domain.CompletedSuccessPayload{}},
			},
		}); createErr != nil {
			return createErr
		}
		closed, createErr = st.StopTurn(ctx, tx, store.StopTurnParams{TenantID: h.tenantID, SessionID: sid, Fence: current.Fence()})
		return createErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return closed
}

func requireManagedInput(t *testing.T, h *testAwaitHarness, conv, msg, execution, text string) {
	t.Helper()
	var found *domain.CommitRecord
	for _, row := range h.recordsOfType(conv, domain.CommitTypeIndexEventSteer) {
		if row.SourceEventID == msg {
			found = &row
			break
		}
	}
	if found == nil {
		t.Fatalf("no input commit for message %s", msg)
	}
	payload, ok := found.Payload.(domain.ImEventPayload)
	if !ok || payload.Source != "execution" || payload.EventID != execution || len(payload.Parts) != 1 ||
		payload.Parts[0].Text != text {
		t.Fatalf("input %s recorded as %#v, want an execution event", msg, found.Payload)
	}
	if string(found.CommitType) != domain.PayloadTypeImEvent {
		t.Fatalf("input %s commit type = %s", msg, found.CommitType)
	}
	page, err := h.operator.GetConversation(h.customerCtx, h.tenantID, h.actorID, op.ConversationRequest{
		ConversationID: conv, CheckMessageIDs: []string{msg},
	})
	if err != nil || !slices.Equal(page.RecordedMessageIDs, []string{msg}) {
		t.Fatalf("receipt check for %s: %v, %v", msg, page.RecordedMessageIDs, err)
	}
	var external int
	for _, item := range page.Items {
		switch content := item.Content.(type) {
		case op.ExternalEvent:
			if content.Source == "execution" && content.EventID == execution && content.Text == text {
				if item.Pos == nil || *item.Pos != found.Pos() {
					t.Fatalf("input %s projected at %v, want %v", msg, item.Pos, found.Pos())
				}
				external++
			}
		case op.UserMessage:
			if strings.Contains(content.Text, text) {
				t.Fatalf("execution input %s shown as user message", msg)
			}
		}
	}
	if external != 1 {
		t.Fatalf("execution event rows for %s = %d, want 1", msg, external)
	}
}

func TestExecutionInputOnIdleSessionAndRetry(t *testing.T) {
	seen := make(chan string, 2)
	h := newTestAwaitHarness(t, newScriptedModelResolver(recordModelInput(t, seen, "handled")), nil)
	conv := uuid.NewV7().String()
	execution, workspaceID := workspace.NewExecutionID().String(), workspace.NewWorkspaceID().String()
	seedExecutionSession(t, h, conv, execution, workspaceID)
	ctx, caller := managedExecutionCaller(t, h, conv, execution, workspaceID)
	msg := uuid.NewV7().String()
	req := op.ManagedRequest{Path: "agent submit", MessageID: msg, Message: "PROCESS_REPORT"}
	receipt, err := h.operator.ManagedCommand(ctx, caller, req)
	if err != nil || !strings.Contains(string(receipt), `"status":"admitted"`) {
		t.Fatalf("managed submit: %s, %v", receipt, err)
	}
	body := awaitModelInput(t, seen, "submitted process report")
	if !strings.Contains(body, "PROCESS_REPORT") || !strings.Contains(body, execution) || !strings.Contains(body, `source=\"execution\"`) {
		t.Fatalf("model input lacks the execution origin: %s", body)
	}
	h.waitClosed(conv, "report turn", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(conv, "report turn")
	requireManagedInput(t, h, conv, msg, execution, "PROCESS_REPORT")
	wantEvent := `"event":{"kind":"im_event","event_id":"` + execution + `","source":"execution","message":"PROCESS_REPORT"}`
	for _, path := range []string{"agent read", "agent index"} {
		if out, readErr := h.operator.ManagedCommand(ctx, caller, op.ManagedRequest{Path: path}); readErr != nil || strings.Count(string(out), wantEvent) != 1 {
			t.Fatalf("%s lost the execution input: %s, %v", path, out, readErr)
		}
	}

	retry, err := h.operator.ManagedCommand(ctx, caller, req)
	if err != nil || string(retry) != string(receipt) {
		t.Fatalf("retry receipt = %s, %v; want %s", retry, err, receipt)
	}
	var matches int
	for _, row := range h.recordsOfType(conv, domain.CommitTypeIndexEventSteer) {
		if row.SourceEventID == msg {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("retry committed %d inputs for %s", matches, msg)
	}
	select {
	case extra := <-seen:
		t.Fatalf("retry replayed the report: %s", extra)
	default:
	}
}

func TestExecutionInputDuringOpenTurn(t *testing.T) {
	seen := make(chan string, 1)
	first, entered, release := pausedOutput(t, stepFinalText("first reply"))
	h := newTestAwaitHarness(t, newScriptedModelResolver(first, recordModelInput(t, seen, "second reply")), nil)
	conv := uuid.NewV7().String()
	execution, workspaceID := workspace.NewExecutionID().String(), workspace.NewWorkspaceID().String()
	seeded := seedExecutionSession(t, h, conv, execution, workspaceID)
	h.submitUser(conv, seeded.TurnClock, "open")
	awaitBarrier(t, entered)
	live, _ := h.waitState(conv, "open turn", func(s domain.Session, _ domain.AgentState) bool { return s.TurnOpen })
	ctx, caller := managedExecutionCaller(t, h, conv, execution, workspaceID)
	msg := uuid.NewV7().String()
	if _, err := h.operator.ManagedCommand(ctx, caller, op.ManagedRequest{
		Path: "agent submit", MessageID: msg, Message: "STEER_REPORT",
	}); err != nil {
		t.Fatal(err)
	}
	queued, err := h.operator.GetConversation(h.customerCtx, h.tenantID, h.actorID, op.ConversationRequest{
		ConversationID: conv, CheckMessageIDs: []string{msg},
	})
	if err != nil || len(queued.State.Pending) != 0 || len(queued.RecordedMessageIDs) != 0 {
		t.Fatalf("queued process report projected as user pending: %+v, %v", queued.State.Pending, err)
	}
	release()
	body := awaitModelInput(t, seen, "steering report")
	if !strings.Contains(body, "STEER_REPORT") || !strings.Contains(body, execution) {
		t.Fatalf("model input lacks the steering report: %s", body)
	}
	closed, _ := h.waitClosed(conv, "joined turn", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(conv, "joined turn")
	if closed.TurnClock != live.TurnClock {
		t.Fatalf("execution input opened turn %d instead of joining %d", closed.TurnClock, live.TurnClock)
	}
	requireManagedInput(t, h, conv, msg, execution, "STEER_REPORT")
	watchCtx, cancel := context.WithTimeout(h.customerCtx, 5*time.Second)
	defer cancel()
	if _, err := h.operator.WatchTurn(watchCtx, h.tenantID, h.actorID, conv, msg, "", func(op.Event) error { return nil }); err != nil {
		t.Fatalf("accepted execution input has no settled receipt: %v", err)
	}
}

func TestExecutionInputTargetsOwnedConversation(t *testing.T) {
	seen := make(chan string, 1)
	h := newTestAwaitHarness(t, newScriptedModelResolver(stepFinalText("sibling ready"), recordModelInput(t, seen, "sibling handled")), nil)
	origin, sibling := uuid.NewV7().String(), uuid.NewV7().String()
	execution, workspaceID := workspace.NewExecutionID().String(), workspace.NewWorkspaceID().String()
	seedExecutionSession(t, h, origin, execution, workspaceID)
	h.submitUser(sibling, 0, "start")
	h.waitClosed(sibling, "sibling seed", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(sibling, "sibling seed")
	ctx, caller := managedExecutionCaller(t, h, origin, execution, workspaceID)
	msg := uuid.NewV7().String()
	if _, err := h.operator.ManagedCommand(ctx, caller, op.ManagedRequest{
		Path: "agent submit", Target: sibling, MessageID: msg, Message: "SIBLING_REPORT",
	}); err != nil {
		t.Fatal(err)
	}
	body := awaitModelInput(t, seen, "targeted execution input")
	if !strings.Contains(body, "SIBLING_REPORT") || !strings.Contains(body, execution) {
		t.Fatalf("sibling input lacks execution origin: %s", body)
	}
	h.waitClosed(sibling, "sibling turn", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(sibling, "sibling turn")
	requireManagedInput(t, h, sibling, msg, execution, "SIBLING_REPORT")
	if rows := h.recordsOfType(origin, domain.CommitTypeIndexEventSteer); len(rows) != 1 {
		t.Fatalf("targeted input changed the originating conversation: %+v", rows)
	}
}

func TestExecutionInputSpawnsConversation(t *testing.T) {
	t.Run("session spawn", func(t *testing.T) {
		checkIndependentSpawn(t, op.ManagedRequest{Path: "session spawn"})
	})
	t.Run("agent spawn --root", func(t *testing.T) {
		checkIndependentSpawn(t, op.ManagedRequest{Path: "agent spawn", Root: true})
	})
}

func checkIndependentSpawn(t *testing.T, req op.ManagedRequest) {
	t.Helper()
	seen := make(chan string, 1)
	h := newTestAwaitHarness(t, newScriptedModelResolver(recordModelInput(t, seen, "spawned reply")), nil)
	origin := uuid.NewV7().String()
	execution, workspaceID := workspace.NewExecutionID().String(), workspace.NewWorkspaceID().String()
	seedExecutionSession(t, h, origin, execution, workspaceID)
	ctx, caller := managedExecutionCaller(t, h, origin, execution, workspaceID)
	spawned, msg := uuid.NewV7().String(), uuid.NewV7().String()
	req.Target, req.MessageID, req.Message = spawned, msg, "SPAWN_REPORT"
	if req.Path == "session spawn" {
		req.Provider, req.Model = h.providerID.String(), "mock-model"
	}
	receipt, err := h.operator.ManagedCommand(ctx, caller, req)
	if err != nil || !strings.Contains(string(receipt), spawned) || !strings.Contains(string(receipt), msg) {
		t.Fatalf("spawn receipt = %s, %v", receipt, err)
	}
	body := awaitModelInput(t, seen, "spawned input")
	if !strings.Contains(body, "SPAWN_REPORT") || !strings.Contains(body, execution) || !strings.Contains(body, `source=\"execution\"`) {
		t.Fatalf("spawned input lacks execution origin: %s", body)
	}
	root, _ := h.waitClosed(spawned, "spawned turn", domain.StateStageCompletedSuccess)
	if root.SessionType != domain.SessionTypeRoot || root.ParentSessionID != nil {
		t.Fatalf("expected an independent root, got type %q with parent %v", root.SessionType, root.ParentSessionID)
	}
	h.waitRedisIdle(spawned, "spawned turn")
	requireManagedInput(t, h, spawned, msg, execution, "SPAWN_REPORT")
	id := h.sessionID(spawned).UUID()
	var previews map[uuid.UUID]string
	if err = h.env.PrimaryPools.App.WithinTenantRead(h.customerCtx, h.tenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		previews, readErr = store.New().ConversationPreviews(ctx, r, h.tenantID, h.actorID, []uuid.UUID{id})
		return readErr
	}); err != nil || previews[id] != "SPAWN_REPORT" {
		t.Fatalf("spawned conversation preview = %q, %v", previews[id], err)
	}
}

func TestExecutionInputDelegatesChildTask(t *testing.T) {
	origin := uuid.NewV7().String()
	seen := make(chan string, 1)
	child := func(ctx context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		seen <- req.SystemPrompt
		return stepFinalText("child reply")(ctx, req, emit)
	}
	h := newTestAwaitHarness(t, newScriptedModelResolver(child, recordModelInput(t, seen, "follow-up reply")), nil)
	execution, workspaceID := workspace.NewExecutionID().String(), workspace.NewWorkspaceID().String()
	parent := seedExecutionSession(t, h, origin, execution, workspaceID)
	h.operator.WithMemberWorkspaceBindingCheck(func(_ context.Context, tenant, actor uuid.UUID, id workspace.WorkspaceID) error {
		if tenant != h.tenantID || actor != h.actorID || id.String() != workspaceID {
			t.Fatalf("unexpected child workspace binding: %s/%s/%s", tenant, actor, id)
		}
		return nil
	})
	ctx, caller := managedExecutionCaller(t, h, origin, execution, workspaceID)
	target, msg := uuid.NewV7().String(), uuid.NewV7().String()
	if _, err := h.operator.ManagedCommand(ctx, caller, op.ManagedRequest{
		Path: "agent spawn", Target: target, Name: "researcher", MessageID: msg, Message: "DELEGATED_TASK",
	}); err != nil {
		t.Fatal(err)
	}
	prompt := awaitModelInput(t, seen, "delegated task")
	if !strings.Contains(prompt, "<subagent_context>") || !strings.Contains(prompt, origin) {
		t.Fatalf("child prompt lacks its parent conversation %s", origin)
	}
	session, _ := h.waitClosed(target, "child task", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(target, "child task")
	if session.SessionType != domain.SessionTypeSubagent || session.ParentSessionID == nil || *session.ParentSessionID != parent.ID {
		t.Fatalf("expected a child of %s, got type %q with parent %v", parent.ID, session.SessionType, session.ParentSessionID)
	}
	// The shared child path stores the delegated task as ordinary input. The
	// parent link and model context distinguish it from a personal message.
	rows := h.recordsOfType(target, domain.CommitTypeIndexEventSteer)
	if len(rows) != 1 || rows[0].SourceEventID != msg {
		t.Fatalf("expected one opening task for %s, got %+v", msg, rows)
	}
	task, ok := rows[0].Payload.(domain.UserMessagePayload)
	if !ok || len(task.Parts) != 1 || task.Parts[0].Text != "DELEGATED_TASK" {
		t.Fatalf("unexpected child task: %#v", rows[0].Payload)
	}

	followUp := uuid.NewV7().String()
	if _, err := h.operator.ManagedCommand(ctx, caller, op.ManagedRequest{
		Path: "agent submit", Target: target, MessageID: followUp, Message: "PROCESS_UPDATE",
	}); err != nil {
		t.Fatal(err)
	}
	body := awaitModelInput(t, seen, "process update")
	if !strings.Contains(body, "PROCESS_UPDATE") || !strings.Contains(body, execution) {
		t.Fatalf("child follow-up lacks execution origin: %s", body)
	}
	h.waitClosed(target, "child follow-up", domain.StateStageCompletedSuccess)
	requireManagedInput(t, h, target, followUp, execution, "PROCESS_UPDATE")
}

func TestExecutionInputKeepsAttachmentWithoutText(t *testing.T) {
	seen := make(chan string, 1)
	h := newTestAwaitHarness(t, newScriptedModelResolver(recordModelInput(t, seen, "read")), nil)
	conv := uuid.NewV7().String()
	execution, workspaceID := workspace.NewExecutionID().String(), workspace.NewWorkspaceID().String()
	seedExecutionSession(t, h, conv, execution, workspaceID)
	ctx, caller := managedExecutionCaller(t, h, conv, execution, workspaceID)
	msg := uuid.NewV7().String()
	if _, err := h.operator.ManagedCommand(ctx, caller, op.ManagedRequest{
		Path: "session submit", MessageID: msg, File: "out/report.pdf", FileData: []byte("%PDF-1.7\n"),
	}); err != nil {
		t.Fatal(err)
	}
	body := awaitModelInput(t, seen, "submitted file")
	if !strings.Contains(body, execution) || !strings.Contains(body, "report.pdf") {
		t.Fatalf("model input lacks the file or its origin: %s", body)
	}
	h.waitClosed(conv, "file turn", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(conv, "file turn")
	page, err := h.operator.GetConversation(h.customerCtx, h.tenantID, h.actorID, op.ConversationRequest{
		ConversationID: conv, CheckMessageIDs: []string{msg},
	})
	if err != nil || !slices.Equal(page.RecordedMessageIDs, []string{msg}) {
		t.Fatalf("file receipt check: %v, %v", page.RecordedMessageIDs, err)
	}
	if !slices.ContainsFunc(page.Items, func(item op.Item) bool {
		event, ok := item.Content.(op.ExternalEvent)
		return ok && event.Source == "execution" && event.EventID == execution && event.Text == "" &&
			len(event.Attachments) == 1 && event.Attachments[0].Name == "report.pdf" && event.Attachments[0].MIMEType == "application/pdf"
	}) {
		t.Fatalf("submitted file lost its origin or attachment: %+v", page.Items)
	}
	for _, path := range []string{"agent read", "agent index"} {
		out, readErr := h.operator.ManagedCommand(ctx, caller, op.ManagedRequest{Path: path})
		if readErr != nil || !strings.Contains(string(out), `"event_id":"`+execution+`"`) ||
			strings.Contains(string(out), "report.pdf") || strings.Contains(string(out), `"attachments"`) {
			t.Fatalf("%s should show the execution without the attachment: %s, %v", path, out, readErr)
		}
	}
}

func executionInputStorage(t *testing.T, dir string, limit int64) *media.Store {
	t.Helper()
	objects, closeStore, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal, Local: storage.LocalConfig{Dir: dir}, MaxUploadBytes: limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeStore() })
	return media.NewStore(objects)
}

func TestExecutionInputStoredAttachmentRetry(t *testing.T) {
	shot := func(width int) []byte {
		t.Helper()
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, 8))); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	for _, tc := range []struct {
		path, file, message string
		data, changed       []byte
		explicit            bool
	}{
		{"session submit", "report.pdf", "", []byte("%PDF-1.7\n"), []byte("%PDF-1.6\n"), true},
		{"agent submit", "note.txt", "inspect", []byte("report A"), []byte("report B"), false},
		{"session submit", "screen.png", "inspect", shot(8), shot(9), false},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := t.TempDir()
			files := executionInputStorage(t, dir, 0)
			limited := executionInputStorage(t, dir, 1)
			seen := make(chan string, 1)
			h := newTestAwaitHarness(t, newScriptedModelResolver(recordModelInput(t, seen, "handled")), nil, runner.WithMediaStore(files))
			h.operator.WithMediaStore(files)
			conv := uuid.NewV7().String()
			execution, workspaceID := workspace.NewExecutionID().String(), workspace.NewWorkspaceID().String()
			seed := seedExecutionSession(t, h, conv, execution, workspaceID)
			ctx, caller := managedExecutionCaller(t, h, conv, execution, workspaceID)
			req := op.ManagedRequest{
				Path: tc.path, MessageID: uuid.NewV7().String(), Message: tc.message, File: tc.file, FileData: tc.data,
			}
			if tc.explicit {
				req.Clock = &seed.TurnClock
			}

			first := sessionoperator.New(h.env.PrimaryPools.App, h.env.Store, h.turns, func(context.Context, domain.WakeupRequest) error {
				return errors.New("wakeup unavailable")
			}, nil).WithMediaStore(limited)
			// A storage rejection precedes admission. The same message ID is still available.
			if _, err := first.ManagedCommand(ctx, caller, req); !hasErrCode(err, public.CodeStoreFailed) {
				t.Fatalf("upload rejection: %v", err)
			}
			// After admission, another host can repair a lost wakeup without uploading again.
			first.WithMediaStore(files)
			if _, err := first.ManagedCommand(ctx, caller, req); !hasErrCode(err, op.CodeManagedAskOutcomeUnknown) {
				t.Fatalf("failed wakeup: %v", err)
			}
			receipt, err := h.operator.ManagedCommand(ctx, caller, req)
			if err != nil || !bytes.Contains(receipt, []byte(req.MessageID)) {
				t.Fatalf("retry after lost wakeup: %s, %v", receipt, err)
			}
			body := awaitModelInput(t, seen, "stored attachment")
			if !strings.Contains(body, execution) || !strings.Contains(body, base64.StdEncoding.EncodeToString(req.FileData)) {
				t.Fatalf("missing stored attachment or origin: %s", body)
			}
			closed, _ := h.waitClosed(conv, "attachment", domain.StateStageCompletedSuccess)
			h.waitRedisIdle(conv, "attachment")
			if closed.TurnClock != seed.TurnClock+1 {
				t.Fatalf("attachment turn clock = %d, want %d", closed.TurnClock, seed.TurnClock+1)
			}
			first.WithMediaStore(limited)
			retry, err := first.ManagedCommand(ctx, caller, req)
			if err != nil || !bytes.Equal(retry, receipt) {
				t.Fatalf("consumed retry = %s, %v, want %s without another wakeup", retry, err, receipt)
			}
			changed := req
			changed.FileData = tc.changed
			if _, err = h.operator.ManagedCommand(ctx, caller, changed); !hasErrCode(err, public.CodeClockConflict) {
				t.Fatalf("same name with different content: %v", err)
			}
			rows := h.recordsOfType(conv, domain.CommitTypeIndexEventSteerImEvent)
			if len(rows) != 1 || rows[0].SourceEventID != req.MessageID {
				t.Fatalf("expected one stored attachment for %s, got %+v", req.MessageID, rows)
			}
			event := awaitCommitPayload[domain.ImEventPayload](t, rows[0])
			part := event.Parts[len(event.Parts)-1]
			data, _, err := files.Get(ctx, h.tenantID, part.StorageKey)
			if err != nil || !bytes.Equal(data, req.FileData) || part.Name != tc.file || event.EventID != execution {
				t.Fatalf("original stored input changed: %+v, %v", event, err)
			}
			entries, err := os.ReadDir(filepath.Join(dir, filepath.Dir(part.StorageKey)))
			if err != nil || len(entries) != 1 {
				t.Fatalf("stored objects = %v, %v, want one", entries, err)
			}
		})
	}
}

func TestExecutionInputLeavesCustomerMessages(t *testing.T) {
	seen := make(chan string, 1)
	h := newTestAwaitHarness(t, newScriptedModelResolver(recordModelInput(t, seen, "reply")), nil)
	conv := uuid.NewV7().String()
	msg := h.submitUser(conv, 0, "CUSTOMER_TEXT")
	body := awaitModelInput(t, seen, "customer input")
	if !strings.Contains(body, "CUSTOMER_TEXT") || strings.Contains(body, domain.PayloadTypeImEvent) {
		t.Fatalf("customer input was attributed as an external event: %s", body)
	}
	h.waitClosed(conv, "customer turn", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(conv, "customer turn")
	var found *domain.CommitRecord
	for _, row := range h.recordsOfType(conv, domain.CommitTypeIndexEventSteer) {
		if row.SourceEventID == msg {
			found = &row
			break
		}
	}
	if found == nil {
		t.Fatal("customer input is missing from history")
	}
	payload, ok := found.Payload.(domain.UserMessagePayload)
	if !ok || len(payload.Parts) != 1 || payload.Parts[0].Text != "CUSTOMER_TEXT" {
		t.Fatalf("customer input payload = %#v", found.Payload)
	}
	page, err := h.operator.GetConversation(h.customerCtx, h.tenantID, h.actorID, op.ConversationRequest{
		ConversationID: conv, CheckMessageIDs: []string{msg},
	})
	if err != nil || !slices.Equal(page.RecordedMessageIDs, []string{msg}) {
		t.Fatalf("customer receipt check: %v, %v", page.RecordedMessageIDs, err)
	}
	for _, item := range page.Items {
		if user, ok := item.Content.(op.UserMessage); ok && user.MessageID == msg && user.Text == "CUSTOMER_TEXT" {
			return
		}
	}
	t.Fatal("customer input was not projected as a user message")
}

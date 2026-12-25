package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/internal/accounts"
	"github.com/felinics/memoh/internal/agent/application"
	sessionruntime "github.com/felinics/memoh/internal/agent/runtime/session"
	"github.com/felinics/memoh/internal/agent/runtime/session/ledger"
	chatview "github.com/felinics/memoh/internal/agent/view"
	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/bots"
	"github.com/felinics/memoh/internal/channel"
	messagepkg "github.com/felinics/memoh/internal/chat/message"
	sessionpkg "github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	skillset "github.com/felinics/memoh/internal/skills"
	"github.com/felinics/memoh/internal/testutil/sessionledger"
)

func skillTurnHandler() (*LocalChannelHandler, *lockedBuffer, string, string, string) {
	const (
		botID       = "11111111-1111-1111-1111-111111111111"
		sessionID   = "22222222-2222-2222-2222-222222222222"
		currentUser = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	)
	queries := localChannelSessionAuthQueries{
		bot: testBotRow(botID, map[string]any{}),
		session: sqlc.BotSession{
			ID:              testUUID(sessionID),
			BotID:           testUUID(botID),
			Type:            sessionpkg.TypeChat,
			SessionMode:     sessionpkg.TypeChat,
			CreatedByUserID: testUUID(currentUser),
			Metadata:        []byte(`{}`),
		},
		grants: []sqlc.ListBotUserGrantsForUserRow{{
			ID:          testUUID("dddddddd-dddd-dddd-dddd-dddddddddddd"),
			BotID:       testUUID(botID),
			SubjectType: bots.GrantSubjectUser,
			UserID:      testUUID(currentUser),
			Permissions: []byte(`["chat","workspace_exec"]`),
		}},
	}
	var logs lockedBuffer
	handler := &LocalChannelHandler{
		channelType:    channel.ChannelTypeLocal,
		botService:     bots.NewService(nil, queries),
		accountService: accounts.NewService(nil, testAdminAccountStore{role: "user"}),
		sessionService: sessionpkg.NewService(nil, queries, nil),
		agentService:   &application.Service{},
		logger:         slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}

	return handler, &logs, botID, sessionID, currentUser
}

// A skill activation sent while another turn of the same session is still
// running is refused because the session is busy. The session supports skills,
// so the answer must not claim otherwise. The refusal ends with one result
// record.
func TestWSSkillActivationOnBusySessionAnswersSessionBusy(t *testing.T) {
	t.Parallel()

	handler, logs, botID, sessionID, currentUser := skillTurnHandler()
	// Another skill turn of the same session holds the reservation.
	release, reserved := handler.reserveWSRequestedSkillTurn(botID, sessionID, "invocation-running")
	if !reserved {
		t.Fatal("first reservation was refused")
	}
	defer release()

	client := openLocalChannelTestWS(t, handler, botID, currentUser)
	if err := client.WriteJSON(map[string]any{
		"type":             "message",
		"invocation_id":    "invocation-second",
		"session_id":       sessionID,
		"text":             "use the skill",
		"requested_skills": []map[string]any{{"name": "alpha"}},
	}); err != nil {
		t.Fatalf("write ws message: %v", err)
	}
	var frame map[string]any
	if err := client.ReadJSON(&frame); err != nil {
		t.Fatalf("read ws frame: %v", err)
	}
	if frame["type"] != "command_error" || frame["code"] != string(apperror.CodeSessionBusy) || frame["fault"] != "client" {
		t.Fatalf("frame = %#v, want command_error %s", frame, apperror.CodeSessionBusy)
	}

	var records []map[string]any
	waitFor(t, "ws request record", func() bool {
		records = records[:0]
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == "ws request" {
				records = append(records, record)
			}
		}
		return len(records) > 0
	})
	// A second record would have been written by now.
	time.Sleep(50 * time.Millisecond)
	records = records[:0]
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == "ws request" {
			records = append(records, record)
		}
	}
	if len(records) != 1 {
		t.Fatalf("ws request records = %v, want exactly one", records)
	}
	if records[0]["reason"] != string(apperror.CodeSessionBusy) || records[0]["fault"] != "client" || records[0]["invocation_id"] != "invocation-second" {
		t.Fatalf("record = %v, want a client record for %s", records[0], apperror.CodeSessionBusy)
	}
}

// The agent has no message store. A replay must reach the existing admission
// without attempting to persist another user turn.
func TestWSSkillReplaySkipsPersistence(t *testing.T) {
	t.Parallel()
	h, _, botID, sessionID, userID := skillTurnHandler()
	rt := newStubWSTurnAdmitter()
	rt.admission = startedWSAdmission()
	rt.admission.Started = false
	rt.admission.Replay = true
	h.sessionRuntime = rt
	h.skillResolver = testRuntimeSkillResolver{entries: []skillset.Entry{
		{Name: "alpha", Description: "Alpha", Content: "alpha context", State: skillset.StateEffective, SourceKind: skillset.SourceKindManaged},
	}}
	client := openLocalChannelTestWS(t, h, botID, userID)
	if err := client.WriteJSON(map[string]any{
		"type":             "message",
		"invocation_id":    "inv-1",
		"session_id":       sessionID,
		"text":             "help",
		"requested_skills": []webRequestedSkill{{Name: "alpha"}},
	}); err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err := client.ReadJSON(&frame); err != nil {
		t.Fatal(err)
	}
	if frame["type"] != "run_accepted" || frame["duplicate"] != true {
		t.Fatalf("want replay, got %v", frame)
	}
	submits := rt.submissions()
	if len(submits) != 1 {
		t.Fatalf("admissions = %d, want 1", len(submits))
	}
	var submission wsSubmission
	if err := json.Unmarshal(submits[0].Payload, &submission); err != nil {
		t.Fatal(err)
	}
	if submission.Text != "help" || len(submission.Skills) != 1 || submission.Skills[0] != "alpha" {
		t.Fatalf("fingerprint must distinguish skill activations with the same prompt: %+v", submission)
	}
}

type skillHistoryStore struct {
	messagepkg.Service
	writes []messagepkg.PersistInput
	err    error
}

func (s *skillHistoryStore) Persist(_ context.Context, in messagepkg.PersistInput) (messagepkg.Message, error) {
	s.writes = append(s.writes, in)
	return messagepkg.Message{ID: "user-message"}, s.err
}

func TestWSSkillHistoryUsesAdmittedTurn(t *testing.T) {
	t.Parallel()
	store := &skillHistoryStore{}
	svc := application.NewService(slog.Default(), nil, nil, store, nil, nil, nil, time.UTC, time.Second)
	a := wsMessageAdmission{
		handler: &LocalChannelHandler{agentService: svc},
		botID:   wsAdmissionBotID,
		chatRequest: application.ChatRequest{
			BotID: wsAdmissionBotID, ThreadID: "session", ExternalMessageID: "invocation",
			UserMessageKind: application.UserMessageKindSkillActivation, UserVisibleText: "help", Query: "help",
			SkillActivation: &application.SkillActivation{Skills: []application.SkillActivationSkill{{Name: "alpha"}}, Prompt: "help"},
			WorkspaceTarget: &application.WorkspaceTarget{},
		},
	}
	handle := sessionruntime.RunHandle{RunID: "run", TurnID: "turn", TurnPosition: 42}
	store.err = errors.New("write failed")
	if view, err := a.build(t.Context(), handle); !errors.Is(err, store.err) || view.RequestUserTurn != nil || a.chatRequest.UserMessagePersisted {
		t.Fatalf("failed write published a turn or lost its error: %+v, %v", view, err)
	}
	store.err = nil
	store.writes = nil
	view, err := a.build(t.Context(), handle)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.writes) != 1 || view.RequestUserTurn == nil {
		t.Fatalf("writes=%d view=%+v", len(store.writes), view)
	}
	got := store.writes[0]
	if got.TurnID != handle.TurnID || got.TurnID != view.RequestUserTurn.TurnID ||
		got.RunID != handle.RunID || got.ExternalMessageID != "invocation" ||
		got.TurnPosition == nil || *got.TurnPosition != handle.TurnPosition {
		t.Fatalf("skill history does not match admission: %+v", got)
	}
	if !a.chatRequest.UserMessagePersisted || a.chatRequest.PersistedUserMessageID != "user-message" {
		t.Fatal("execution must reuse the persisted message")
	}
}

// Even a failed history write consumes the invocation. Redelivery identifies
// that failed run, while a new send can use the same session immediately.
func TestWSSkillFailedAdmissionReplayAndFreshSend(t *testing.T) {
	t.Parallel()
	runs := sessionledger.New()
	manager := sessionruntime.NewManager(sessionruntime.NewMemoryBackend(), sessionruntime.Options{
		OwnerID: "owner-ws-skill", Ledger: runs, Fence: failureCharFence{},
	})
	t.Cleanup(func() { _ = manager.Close() })
	store := &skillHistoryStore{err: errors.New("write failed")}
	logger := slog.New(slog.DiscardHandler)
	h := &LocalChannelHandler{
		logger: logger, sessionRuntime: manager,
		agentService: application.NewService(logger, nil, nil, store, nil, nil, nil, time.UTC, time.Second),
	}
	submission := wsSubmission{Kind: "message", SessionID: wsAdmissionSessionID, Text: "help", Skills: []string{"alpha"}}
	admit := func(id string) (wsRunAdmission, bool, []map[string]any) {
		t.Helper()
		activation := &application.SkillActivation{Skills: []application.SkillActivationSkill{{Name: "alpha"}}, Prompt: submission.Text}
		a := wsMessageAdmission{
			handler: h, botID: wsAdmissionBotID,
			request: chatview.UITurn{Role: "user", Text: submission.Text, ExternalMessageID: id, SkillActivation: activation},
			chatRequest: application.ChatRequest{
				BotID: wsAdmissionBotID, ThreadID: submission.SessionID, ExternalMessageID: id,
				UserMessageKind: application.UserMessageKindSkillActivation, UserVisibleText: submission.Text, Query: submission.Text,
				SkillActivation: activation, WorkspaceTarget: &application.WorkspaceTarget{},
			},
		}
		return admitWSTestTurn(t, h, wsTurn(id, submission.SessionID), submission.encode(), a.build)
	}

	if _, ok, frames := admit("inv-1"); ok || len(frames) != 1 || frames[0]["type"] != "error" || len(store.writes) != 1 {
		t.Fatalf("failed send: ok=%v frames=%v write attempts=%d", ok, frames, len(store.writes))
	}
	failed, err := runs.GetByInvocation(t.Context(), submission.SessionID, "inv-1")
	if err != nil || failed.State != ledger.StateFailed || failed.RunID != store.writes[0].RunID {
		t.Fatalf("failed run: %+v, %v", failed, err)
	}

	store.err = nil
	replay, ok, frames := admit("inv-1")
	if !ok || replay.Execute || len(store.writes) != 1 || len(frames) != 1 ||
		frames[0]["type"] != "run_accepted" || frames[0]["duplicate"] != true ||
		frames[0]["run_id"] != failed.RunID || frames[0]["turn_id"] != failed.TurnID {
		t.Fatalf("replay: %+v frames=%v write attempts=%d", replay, frames, len(store.writes))
	}

	fresh, ok, frames := admit("inv-2")
	if !ok || !fresh.Execute || fresh.RunID == failed.RunID || fresh.TurnID == failed.TurnID || len(store.writes) != 2 {
		t.Fatalf("fresh send: %+v frames=%v write attempts=%d", fresh, frames, len(store.writes))
	}
	if got := store.writes[1]; got.ExternalMessageID != "inv-2" || got.RunID != fresh.RunID || got.TurnID != fresh.TurnID ||
		got.TurnPosition == nil || *got.TurnPosition != fresh.Accepted.TurnPosition || *got.TurnPosition <= failed.TurnPosition {
		t.Fatalf("fresh history write = %+v, want the new admission %+v", got, fresh.Accepted)
	}
}

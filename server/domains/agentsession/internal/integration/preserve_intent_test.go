package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// settledSession is what a command may change, without per-conversation IDs.
type settledSession struct {
	stage   op.Stage
	outcome op.Outcome
	code    string
	notice  string
	model   string
	open    bool
	head    int64
}

func answeredExchange() []store.CommitInput {
	return []store.CommitInput{
		{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "older answer"}}}},
		{Payload: domain.CompletedSuccessPayload{}},
	}
}

func nextQuestion() []store.CommitInput {
	return []store.CommitInput{{
		SourceEventID: "next-question",
		Payload:       domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "next question"}}},
	}}
}

func intentCommands() map[string]func(*bool) op.Command {
	return map[string]func(*bool) op.Command{
		"config":  func(resume *bool) op.Command { return &op.ConfigCommand{Model: "local-v2", Resume: resume} },
		"compact": func(resume *bool) op.Command { return &op.CompactCommand{Resume: resume} },
	}
}

func TestPreservesIntentInEverySessionState(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, false)
	stack.start()
	chat := stack.api.Operator()
	run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 45*time.Second)
	defer cancel()
	browser := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse)
	obs, err := chat.Observer(run, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	wait := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "wait", Name: domain.AwaitEventToolName, Kind: domain.PendingCallKindAwaitEvent,
		Arguments: []byte(`{"message":"waiting","timeout":3600}`), TimeoutAt: new(time.Now().UTC().Add(time.Hour)),
	}
	for _, tc := range []struct {
		name          string
		groups        [][]store.CommitInput
		ready, parked bool
	}{
		{name: "ready", groups: [][]store.CommitInput{answeredExchange(), nextQuestion()}, ready: true},
		{name: "completed", groups: [][]store.CommitInput{answeredExchange()}},
		{name: "failed", groups: [][]store.CommitInput{answeredExchange(), nextQuestion(), {{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "original failure"}}}}},
		{name: "parked", groups: [][]store.CommitInput{answeredExchange(), nextQuestion(), {{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{wait}}}}}, parked: true},
	} {
		for kind, command := range intentCommands() {
			apply := func(resume *bool) (settledSession, op.Observation, op.Observation, bool) {
				t.Helper()
				conversation, id := uuid.NewV7(), uuid.NewV7().String()
				seedClosedKodexSession(run, t, stack, tenant, actor, conversation, func(ctx context.Context, tx db.Tx, cur domain.Session) error {
					for _, group := range tc.groups {
						if _, appendErr := stack.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
							TenantID: tenant, SessionID: cur.ID, Fence: cur.Fence(), Commits: group,
						}); appendErr != nil {
							return appendErr
						}
					}
					return nil
				})
				before, stateErr := obs.State(run, conversation.String())
				if stateErr != nil {
					t.Fatal(stateErr)
				}
				if _, submitErr := chat.SubmitControl(run, op.Submission{
					TenantID: tenant, ActorID: actor, ConversationID: conversation.String(), MessageID: id,
					ExpectedTurnClock: before.TurnClock, Action: command(resume),
				}); submitErr != nil {
					t.Fatalf("%s %s: %v", tc.name, kind, submitErr)
				}
				settled, watchErr := chat.WatchTurn(browser, tenant, actor, conversation.String(), id, "", func(op.Event) error { return nil })
				if tc.parked && !hasErrCode(watchErr, public.CodeInvalidInput) || !tc.parked && watchErr != nil {
					t.Fatalf("%s %s: %+v, %v", tc.name, kind, settled, watchErr)
				}
				after, stateErr := obs.State(run, conversation.String())
				if stateErr != nil {
					t.Fatal(stateErr)
				}
				return settledSession{
					after.Stage, after.Outcome, after.ErrorCode, after.FailureNotice, after.Settings.Model, after.TurnOpen, after.HeadCommitIndex,
				}, before, after, settled.CompletedTurnClock != nil
			}
			hits := stack.upstreamHits.Load()
			got, before, after, joined := apply(nil)
			requests := stack.upstreamHits.Load() - hits
			if joined != tc.ready {
				t.Errorf("%s %s: joined a turn = %t, want %t", tc.name, kind, joined, tc.ready)
			}
			if tc.parked && (after.TurnOpen || requests != 0 || after.Stage != op.StageAwaitPending || !slices.Equal(after.Tools, before.Tools)) {
				t.Errorf("%s %s disturbed the wait: %+v -> %+v", tc.name, kind, before, after)
			}
			// Omission must match the explicit choice that suits this state.
			hits = stack.upstreamHits.Load()
			want, _, _, _ := apply(new(tc.ready))
			if got != want || requests != stack.upstreamHits.Load()-hits {
				t.Errorf("%s %s: got %+v after %d requests, want %+v", tc.name, kind, got, requests, want)
			}
			if kind == "config" && !tc.ready && (after.Stage != before.Stage || after.FailureNotice != before.FailureNotice || requests != 0) {
				t.Errorf("%s config replaced the previous outcome: %+v -> %+v", tc.name, before, after)
			}
		}
	}
}

func TestPreservesIntentAfterLostReceipt(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	for _, command := range []string{`{"kind":"config","service_tier":"default"}`, `{"kind":"compact"}`} {
		for _, ready := range []bool{true, false} {
			name := "idle"
			if ready {
				name = "ready"
			}
			t.Run(name+command, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				_, pools, st := openTestEnv(t)
				client := redistest.Connect(t).NewClient(t)
				turns := store.NewTurnStore(client)
				key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
				settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
				seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, settings.Protocol, settings.Model, `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
				groups := [][]store.CommitInput{
					{{Payload: settings}, {SourceEventID: "older-question", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "older question"}}}}},
					answeredExchange(),
				}
				if ready {
					groups = append(groups, nextQuestion())
				}
				seedSessionCommits(t, pools.Worker, st, key, false, groups...)
				control := store.TurnControl{MessageID: "control", ExpectedTurnClock: 1, Payload: `{"command":` + command + `}`}
				if queued, err := turns.AdmitControl(ctx, key, "", control); err != nil || !queued {
					t.Fatalf("admit: %t, %v", queued, err)
				}
				tx := &runnerTxProbe{TenantTransactor: pools.Worker}
				tx.onAfterTx = func() {
					// The first transaction opens the turn. Lose the lease once the
					// second commits the decision, before its receipt.
					if tx.attempts.Load() == 2 {
						deleteSessionLease(ctx, t, client, turns, key)
					}
				}
				model := &hookedModelResolver{
					profile: defaultTestProfile(),
					onCall: func(_ context.Context, _ int, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
						err := emit(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "continued"}})
						return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, err
					},
				}
				runRunnerToCompletion(t, tx, st, model, turns, key)
				_, receipt := readAllStreamEvents(t, turns, key, control.MessageID)
				if err := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
					session, err := st.GetSession(ctx, r, key.TenantID, key.SessionID)
					if err != nil {
						return err
					}
					var want store.TurnResult
					streams := 0
					if ready {
						want.Clock, streams = session.TurnClock, 1
					}
					if session.TurnOpen || receipt == nil || *receipt != want || model.streams != streams {
						t.Errorf("recovered receipt %+v after %d requests, want %+v after %d", receipt, model.streams, want, streams)
					}
					decision, found, err := st.FindInput(ctx, r, key.TenantID, key.SessionID, domain.ControlSourceID(control.MessageID))
					if err != nil || !found {
						t.Fatalf("missing decision: %v", err)
					}
					// Recovery reads the committed choice. It never adds its own Resume.
					resume, found, err := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
						TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeResume,
					})
					if err == nil && (found != ready || found && resume.CommitIndex != decision.CommitIndex) {
						t.Errorf("resume found=%t at %d, decision at %d", found, resume.CommitIndex, decision.CommitIndex)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// seedIdleACPChild closes a child session on result, with an external ACP
// session left to compact.
func seedIdleACPChild(t *testing.T, pools dbtest.RolePools, st *store.Store, tenant uuid.UUID, ws workspace.WorkspaceID, result domain.CommitPayload) domain.Session {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fake-acp.sh")
	if err := os.WriteFile(script, []byte(fakeACPShellScript), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	provider, actor := llm.NewProviderID(), uuid.NewV7()
	cwd := &domain.WorkspaceCwd{EnvironmentID: ws.String(), Path: "."}
	if err := pools.App.WithinTenantTx(t.Context(), tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := st.CreateProvider(ctx, tx, store.ProviderRecord{
			ID: provider, TenantID: tenant, DisplayName: "fake-acp", Protocol: llm.ProtocolACP,
			ConfigJSON: fmt.Appendf(nil, `{"environment_id":%q,"command":"/bin/sh","args":[%q]}`, ws.String(), script),
			ModelsJSON: []byte("null"), AuthMode: llm.AuthModeNone, Enabled: true, CreatedAt: now, UpdatedAt: now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	parent, child := public.NewSessionID(), public.NewSessionID()
	var closed domain.Session
	if err := pools.Worker.WithinTenantTx(t.Context(), tenant, nil, func(ctx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(ctx, tx, store.CreateSessionParams{ID: parent, TenantID: tenant, ActorID: &actor, ConversationID: new(uuid.NewV7())}); err != nil {
			return err
		}
		if _, err := st.CreateSubagentSession(ctx, tx, store.CreateSubagentSessionParams{
			TenantID: tenant, ActorID: actor, ParentSessionID: parent, ChildSessionID: child, ChildConversation: uuid.NewV7(),
			ChildName: "worker", Prompt: "question", SourceEventID: "settings:first",
			Settings: domain.LlmSettingsSnapshotPayload{ProviderID: provider, Protocol: llm.ProtocolACP, Model: "claude-sonnet-4-5", Cwd: cwd},
		}); err != nil {
			return err
		}
		open, err := st.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: child})
		if err != nil {
			return err
		}
		for _, group := range [][]store.CommitInput{
			nextQuestion(),
			{{Payload: domain.ContinuationACPPayload{ProviderID: provider, ExternalSessionID: "acp_ext_42", Cwd: cwd, LastDispatchedCommitIndex: new(int64(2))}}, {Payload: result}},
		} {
			if _, err = st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{TenantID: tenant, SessionID: child, Fence: open.Fence(), Commits: group}); err != nil {
				return err
			}
		}
		closed, err = st.StopTurn(ctx, tx, store.StopTurnParams{TenantID: tenant, SessionID: child, Fence: open.Fence()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return closed
}

// Compacting an idle ACP session is maintenance. It must not complete the
// session or notify its parent again, and a lost receipt must not repeat it.
func TestIdleACPCompactionPreservesResult(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	for _, result := range []domain.CommitPayload{
		domain.CompletedSuccessPayload{},
		domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "original failure"},
	} {
		for _, command := range []string{`{"kind":"compact"}`, `{"kind":"compact","resume":false}`} {
			t.Run(string(result.CommitType())+command, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				testDB, pools, plain := openTestEnv(t)
				st := plain.WithCompletionIntentsEnabled(true)
				client := redistest.Connect(t).NewClient(t)
				turns := store.NewTurnStore(client)
				tenant, ws := uuid.NewV7(), workspace.NewWorkspaceID()
				before := seedIdleACPChild(t, pools, st, tenant, ws, result)
				key := store.TurnKey{TenantID: tenant, SessionID: before.ID}
				state := func(session domain.Session) domain.AgentState {
					t.Helper()
					var got domain.AgentState
					if err := pools.Worker.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
						var err error
						got, err = st.GetStateAt(ctx, r, store.GetStateAtParams{TenantID: tenant, SessionID: key.SessionID, UpToCommitIndex: &session.HeadCommitIndex})
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return got
				}
				control := store.TurnControl{MessageID: "control", ExpectedTurnClock: before.TurnClock, Payload: `{"command":` + command + `}`}
				if queued, err := turns.AdmitControl(ctx, key, "", control); err != nil || !queued {
					t.Fatalf("admit: %t, %v", queued, err)
				}

				var compactions atomic.Int32
				var lost atomic.Bool
				bridge := &localStdioACPBridge{allowedTenant: tenant, allowedWS: ws, onResume: func() { compactions.Add(1) }}
				tx := &runnerTxProbe{TenantTransactor: pools.Worker}
				tx.onAfterTx = func() {
					// The first commit after the device compacts holds the decision.
					// Lose the lease there, before its receipt.
					if compactions.Load() == 1 && lost.CompareAndSwap(false, true) {
						deleteSessionLease(ctx, t, client, turns, key)
					}
				}
				runRunnerToCompletion(t, tx, st, &hookedModelResolver{profile: defaultTestProfile()}, turns, key, runner.WithACPBridge(bridge))

				_, receipt := readAllStreamEvents(t, turns, key, control.MessageID)
				if receipt == nil || *receipt != (store.TurnResult{}) || compactions.Load() != 1 || !lost.Load() {
					t.Errorf("recovered receipt %+v after %d compactions, want an empty receipt after one", receipt, compactions.Load())
				}
				var after domain.Session
				if err := pools.Worker.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
					var err error
					if after, err = st.GetSession(ctx, r, tenant, key.SessionID); err != nil {
						return err
					}
					decision, found, err := st.FindInput(ctx, r, tenant, key.SessionID, domain.ControlSourceID(control.MessageID))
					if err == nil && (!found || decision.CommitType != domain.CommitTypeContinuation || decision.CommitIndex != before.HeadCommitIndex+1) {
						t.Errorf("compaction committed %+v, want one continuation after %d", decision, before.HeadCommitIndex)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if after.TurnOpen || after.HeadCommitIndex != before.HeadCommitIndex+1 || after.CompletionSeq != 1 {
					t.Errorf("session after compaction: %+v, want one completion from %+v", after, before)
				}
				if was, now := state(before), state(after); now.Stage != was.Stage || now.FailureReason != was.FailureReason {
					t.Errorf("compaction replaced %+v with %+v", was, now)
				}
				var notified int
				if err := testDB.OpenSuperuser(t).QueryRow(ctx, `SELECT count(*) FROM public.agent_session_subagent_notifications
					WHERE tenant_id = $1 AND child_session_id = $2 AND kind = 'completed'`, tenant, key.SessionID.UUID()).Scan(&notified); err != nil || notified != 1 {
					t.Errorf("parent received %d completions, %v; want only the original", notified, err)
				}
			})
		}
	}
}

func TestRetryPreservesIntentAcrossAdmission(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7().String()
	sid, err := turncontrol.SessionID(tenant, actor, conversation)
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sid}
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead))
	chat := sessionoperator.New(pools.App, st, turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil)
	submit := func(id string, clock int64, action op.Command) error {
		_, submitErr := chat.SubmitControl(ctx, op.Submission{
			TenantID: tenant, ActorID: actor, ConversationID: conversation, MessageID: id, ExpectedTurnClock: clock, Action: action,
		})
		return submitErr
	}
	provider := llm.NewProviderID()
	seedEnabledProvider(t, pools.App, st, tenant, provider, llm.ProtocolResponses, "local-v2", `{"base_url":"https://example.invalid/v1","default_model":"local-v2"}`)
	if err = submit(uuid.NewV7().String(), 0, &op.InputCommand{Text: "hello", ProviderID: provider}); err != nil {
		t.Fatal(err)
	}
	profile := defaultTestProfile()
	profile.Model.ID = "local-v2"
	runRunnerToCompletion(t, pools.Worker, st, &hookedModelResolver{profile: profile}, turns, key)
	choices := []*bool{nil, new(true), new(false)}
	for kind, command := range intentCommands() {
		for i, original := range choices {
			id := uuid.NewV7().String()
			if err = submit(id, 1, command(original)); err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			retry := func(stage string) {
				t.Helper()
				for j, again := range choices {
					if retryErr := submit(id, 1, command(again)); (retryErr == nil) != (i == j) || i != j && !hasErrCode(retryErr, public.CodeClockConflict) {
						t.Errorf("%s %s: retry of choice %d as %d: %v", stage, kind, i, j, retryErr)
					}
				}
			}
			retry("queued")
			lease, acquired, acquireErr := turns.Acquire(ctx, key)
			if acquireErr != nil || !acquired {
				t.Fatalf("acquire: %t, %v", acquired, acquireErr)
			}
			view, inspectErr := turns.Inspect(ctx, key)
			if inspectErr != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != id {
				t.Fatalf("queue: %+v, %v", view, inspectErr)
			}
			if _, err = turns.Finish(ctx, lease, view.Pending[0], store.TurnResult{}); err != nil {
				t.Fatal(err)
			}
			retry("settled")
		}
	}
}

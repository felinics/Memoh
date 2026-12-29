package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestSubagentDelegationEndToEnd(t *testing.T) {
	testDB, pools, st := openTestEnv(t)
	ctx := t.Context()
	mig := db.DefaultMigrateConfig()
	mig.DSN = config.NewSecret(testDB.Migrator)
	wakeupCfg := agentsession.DefaultWakeupConfig()
	if err := kerneljobs.MigrateWithConfig(ctx, mig, wakeupCfg.RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatalf("migrate isolated wakeup river: %v", err)
	}

	redisClient := redistest.Connect(t).NewClient(t)
	enqueuer, err := kerneljobs.NewEnqueuer(pools.App, kerneljobs.WithSchema(wakeupCfg.WakeupRiverSchema))
	if err != nil {
		t.Fatalf("NewEnqueuer(app): %v", err)
	}
	workerEnqueuer, err := kerneljobs.NewEnqueuer(pools.Worker, kerneljobs.WithSchema(wakeupCfg.WakeupRiverSchema))
	if err != nil {
		t.Fatalf("NewEnqueuer(worker): %v", err)
	}

	mockLLM := newCapturedResponsesServer(t)
	modCfg := agentsession.DefaultConfig()
	modCfg.AllowInsecureCustomBaseURL = true

	apiMod := agentsession.New(modCfg, agentsession.Dependencies{
		Pool:           pools.App,
		CursorSealer:   paginationtest.NewSealer(),
		Redis:          redisClient,
		WakeupEnqueuer: enqueuer,
	})
	t.Cleanup(func() { _ = apiMod.Close() })

	workerMod := agentsession.New(modCfg, agentsession.Dependencies{
		Pool:           pools.Worker,
		Redis:          redisClient,
		Worker:         true,
		WakeupConfig:   wakeupCfg,
		WakeupEnqueuer: workerEnqueuer,
	})
	workerBase := kerneljobs.DefaultWorkerConfig()
	workerBase.FetchPollInterval = 50 * time.Millisecond
	workerBase.FetchCooldown = 5 * time.Millisecond
	drainStop, err := workerMod.StartWakeupWorker(ctx, workerBase)
	if err != nil {
		t.Fatalf("StartWakeupWorker: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = drainStop.Wait(stopCtx)
		_ = workerMod.CloseContext(stopCtx)
	})

	tenantID, actorID, parentConv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	parentSessionID, err := turncontrol.SessionID(tenantID, actorID, parentConv.String())
	if err != nil {
		t.Fatal(err)
	}
	memberCtx := authctxtest.WithCustomer(ctx, actorID, tenantID, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)

	prov, err := apiMod.Providers().CreateProvider(memberCtx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Subagent E2E Mock",
		AuthMode:    llm.AuthModeNone,
		Config: llm.ResponsesConfig{
			BaseURL:      mockLLM.srv.URL,
			DefaultModel: "gpt-test",
		},
		Models: []llm.ModelSpec{{
			ID:            "gpt-test",
			ContextWindow: new(int64(256000)),
		}},
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	// 1. Start parent root conversation and wait for initial completion.
	if _, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID:       tenantID,
		ActorID:        actorID,
		ConversationID: parentConv.String(),
		MessageID:      uuid.NewV7().String(),
		Action: &op.InputCommand{
			ProviderID: prov.ID,
			Model:      "gpt-test",
			Text:       "coordinate research task",
		},
	}); err != nil {
		t.Fatalf("parent SubmitControl: %v", err)
	}
	observer, err := apiMod.Operator().Observer(memberCtx, tenantID, actorID)
	if err != nil {
		t.Fatalf("Observer: %v", err)
	}
	waitForCondition(t, 15*time.Second, "parent initial completion", func() (bool, error) {
		state, stErr := observer.State(memberCtx, parentConv.String())
		if turncontrol.MissingSession(stErr) {
			return false, nil
		}
		if stErr != nil {
			return false, stErr
		}
		return state.Initialized && !state.TurnOpen && state.Outcome == op.OutcomeSuccess, nil
	})

	// 2. Spawn direct child subagent inheriting parent's provider/model.
	spawnResp, err := apiMod.Operator().SpawnSubagent(memberCtx, tenantID, actorID, op.SpawnSubagentRequest{
		ParentConversationID: parentConv.String(),
		Name:                 "audit-worker",
		Role:                 "reviewer",
		Text:                 "audit the schema migration",
	})
	if err != nil {
		t.Fatalf("SpawnSubagent: %v", err)
	}
	if spawnResp.ConversationID == "" || spawnResp.SessionID == "" || !strings.HasPrefix(spawnResp.CompletionEventID, "session:") {
		t.Fatalf("unexpected SpawnSubagentResponse: %+v", spawnResp)
	}
	if spawnResp.ParentConversationID != parentConv.String() || spawnResp.RootConversationID != parentConv.String() {
		t.Fatalf("unexpected parent/root links: %+v", spawnResp)
	}

	// 3. Wait for child completion AND automatic SubagentCompleted delivery waking the parent.
	waitForCondition(t, 15*time.Second, "child completion", func() (bool, error) {
		state, stErr := observer.State(memberCtx, spawnResp.ConversationID)
		if stErr != nil {
			return false, stErr
		}
		if state.SessionType != "subagent" || state.ParentConversationID != parentConv.String() || state.Title != "audit-worker" {
			t.Fatalf("unexpected child identity: type=%q parent=%q title=%q", state.SessionType, state.ParentConversationID, state.Title)
		}
		if state.Outcome != 0 && state.Outcome != op.OutcomeSuccess {
			t.Fatalf("child ended with outcome %v at stage %v", state.Outcome, state.Stage)
		}
		return state.Initialized && !state.TurnOpen && state.Outcome == op.OutcomeSuccess, nil
	})

	waitForCondition(t, 15*time.Second, "parent receives SubagentCreated and SubagentCompleted", func() (bool, error) {
		var sawCreated, sawCompleted bool
		readErr := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			recs, listErr := st.ListCommitsRange(rCtx, r, store.ListCommitsRangeParams{
				TenantID: tenantID, SessionID: parentSessionID,
			})
			if listErr != nil {
				return listErr
			}
			for _, rec := range recs {
				switch p := rec.Payload.(type) {
				case domain.SubagentCreatedPayload:
					if p.ChildConversationID == spawnResp.ConversationID && p.ChildName == "audit-worker" {
						sawCreated = true
					}
				case domain.SubagentCompletedPayload:
					if p.ChildConversationID == spawnResp.ConversationID && p.Outcome == domain.CompletionOutcomeSuccess {
						sawCompleted = true
					}
				}
			}
			return nil
		})
		return sawCreated && sawCompleted, readErr
	})

	// 4. Verify ListConversations separates root sessions from direct child subagents.
	rootPage, err := observer.ListConversationsByParent(memberCtx, 20, "", false, "")
	if err != nil {
		t.Fatalf("ListConversations root: %v", err)
	}
	if len(rootPage.Items) != 1 || rootPage.Items[0].ConversationID != parentConv.String() || rootPage.Items[0].ChildCount != 1 {
		t.Fatalf("unexpected root page: %+v", rootPage.Items)
	}
	childPage, err := observer.ListConversationsByParent(memberCtx, 20, "", false, parentConv.String())
	if err != nil {
		t.Fatalf("ListConversationsByParent: %v", err)
	}
	if len(childPage.Items) != 1 || childPage.Items[0].ConversationID != spawnResp.ConversationID ||
		childPage.Items[0].SessionType != "subagent" || childPage.Items[0].LatestOutcome != op.OutcomeSuccess {
		t.Fatalf("unexpected child page: %+v", childPage.Items)
	}

	// 5. Verify cross-member isolation: another actor cannot spawn under parentConv.
	otherActor := uuid.NewV7()
	otherCtx := authctxtest.WithCustomer(ctx, otherActor, tenantID, public.PermChatUse)
	if _, err = apiMod.Operator().SpawnSubagent(otherCtx, tenantID, otherActor, op.SpawnSubagentRequest{
		ParentConversationID: parentConv.String(),
		Name:                 "hijack",
		Text:                 "should fail",
	}); err == nil {
		t.Fatal("expected cross-member SpawnSubagent to fail")
	}

	// 6. Verify subagent ask cannot be answered directly by root customer (must be answered by parent).
	childSessionID, err := public.ParseSessionID(spawnResp.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	var childSess domain.Session
	if err = pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		childSess, readErr = st.GetSession(rCtx, r, tenantID, childSessionID)
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	askForm := op.AskForm{Questions: []op.AskQuestion{{ID: "q1", Question: "Approve migration?"}}}
	if _, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID: tenantID, ActorID: actorID,
		ConversationID:    spawnResp.ConversationID,
		MessageID:         uuid.NewV7().String(),
		ExpectedTurnClock: childSess.TurnClock,
		Action: &op.CreateAskCommand{
			ExpectedRevertClock: childSess.RevertClock,
			Form:                askForm,
		},
	}); err != nil {
		t.Fatalf("submit child ask: %v", err)
	}

	// Wait for SubagentAsk notification to arrive on parent.
	waitForCondition(t, 15*time.Second, "parent receives SubagentAsk", func() (bool, error) {
		var sawAsk bool
		readErr := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			recs, listErr := st.ListCommitsRange(rCtx, r, store.ListCommitsRangeParams{
				TenantID: tenantID, SessionID: parentSessionID,
			})
			if listErr != nil {
				return listErr
			}
			sawAsk = slices.ContainsFunc(recs, func(rec domain.CommitRecord) bool {
				p, ok := rec.Payload.(domain.SubagentAskPayload)
				return ok && p.SubagentID == childSessionID && p.AskID == 1
			})
			return nil
		})
		return sawAsk, readErr
	})

	// Direct customer SubmitControl(AnswerCommand) on subagent must be rejected.
	_, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID:          tenantID,
		ActorID:           actorID,
		ConversationID:    spawnResp.ConversationID,
		MessageID:         uuid.NewV7().String(),
		ExpectedTurnClock: childSess.TurnClock,
		Action: &op.AnswerCommand{
			AskID:               1,
			ExpectedRevertClock: childSess.RevertClock,
			Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
				"q1": {UserNote: new("yes")},
			}},
		},
	})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
}

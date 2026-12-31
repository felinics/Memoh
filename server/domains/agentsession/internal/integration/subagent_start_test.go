package integration_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestSubagentStartDurableRecoveryAndIdempotency(t *testing.T) {
	testDB, pools, st := openTestEnv(t)
	ctx := t.Context()
	mig := db.DefaultMigrateConfig()
	mig.DSN = config.NewSecret(testDB.Migrator)
	wakeupCfg := agentsession.DefaultWakeupConfig()
	if err := kerneljobs.MigrateWithConfig(ctx, mig, wakeupCfg.RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatalf("migrate isolated wakeup river: %v", err)
	}

	redisClient := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(redisClient)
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

	tenantID, actorID, parentConv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	parentSessionID, err := turncontrol.SessionID(tenantID, actorID, parentConv.String())
	if err != nil {
		t.Fatal(err)
	}
	memberCtx := authctxtest.WithCustomer(ctx, actorID, tenantID, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)

	provA, err := apiMod.Providers().CreateProvider(memberCtx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Start Durability Provider A",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: mockLLM.srv.URL, DefaultModel: "gpt-test"},
		Models:      []llm.ModelSpec{{ID: "gpt-test", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatalf("CreateProvider A: %v", err)
	}
	provB, err := apiMod.Providers().CreateProvider(memberCtx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Start Durability Provider B",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: mockLLM.srv.URL, DefaultModel: "gpt-alt"},
		Models:      []llm.ModelSpec{{ID: "gpt-alt", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatalf("CreateProvider B: %v", err)
	}

	// Start a worker module only after seeding a committed-but-unadmitted child below.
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

	// Seed parent conversation and wait for initial completion.
	if _, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID: tenantID, ActorID: actorID, ConversationID: parentConv.String(), MessageID: uuid.NewV7().String(),
		Action: &op.InputCommand{ProviderID: provA.ID, Model: "gpt-test", Text: "parent root"},
	}); err != nil {
		t.Fatalf("parent SubmitControl: %v", err)
	}
	observer, err := apiMod.Operator().Observer(memberCtx, tenantID, actorID)
	if err != nil {
		t.Fatalf("Observer: %v", err)
	}
	waitForCondition(t, 15*time.Second, "parent ready", func() (bool, error) {
		state, stErr := observer.State(memberCtx, parentConv.String())
		if turncontrol.MissingSession(stErr) {
			return false, nil
		}
		return stErr == nil && state.Initialized && !state.TurnOpen && state.Outcome == op.OutcomeSuccess, stErr
	})

	// 1. Creation transaction rollback leaves no child, settings, start obligation, or notification.
	rollbackChildConv := uuid.NewV7()
	rollbackChildID, err := turncontrol.SessionID(tenantID, actorID, rollbackChildConv.String())
	if err != nil {
		t.Fatal(err)
	}
	sentinelErr := errors.New("abort creation tx")
	if err = pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, createErr := st.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          tenantID,
			ActorID:           actorID,
			ParentSessionID:   parentSessionID,
			RootSessionID:     parentSessionID,
			ChildSessionID:    rollbackChildID,
			ChildConversation: rollbackChildConv,
			ChildName:         "rolled-back",
			Prompt:            "should not survive rollback",
			Settings:          domain.LlmSettingsSnapshotPayload{ProviderID: provA.ID, Protocol: llm.ProtocolResponses, Model: "gpt-test"},
			SourceEventID:     "subagent_settings:" + uuid.NewV7().String(),
			Start: &store.CreateSubagentStartParams{
				RequestID:    uuid.NewV7(),
				IntentDigest: make([]byte, 32),
				OpeningText:  "should not survive rollback",
			},
		}); createErr != nil {
			return createErr
		}
		return sentinelErr
	}); !errors.Is(err, sentinelErr) {
		t.Fatalf("expected rollback sentinel, got %v", err)
	}
	if err = pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		if _, getErr := st.GetSession(rCtx, r, tenantID, rollbackChildID); !turncontrol.MissingSession(getErr) {
			t.Fatalf("rolled-back child exists: %v", getErr)
		}
		if _, found, startErr := st.GetSubagentStartByChild(rCtx, r, tenantID, rollbackChildID); startErr != nil || found {
			t.Fatalf("rolled-back start exists: found=%t err=%v", found, startErr)
		}
		if _, found, notifErr := st.GetSubagentNotification(rCtx, r, tenantID, parentSessionID, "subagent_created:"+rollbackChildID.String()); notifErr != nil || found {
			t.Fatalf("rolled-back notification exists: found=%t err=%v", found, notifErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Spawn child durably, verify idempotent replay (even after parent switches provider) and conflict detection.
	reqID := uuid.NewV7().String()
	spawnReq := op.SpawnSubagentRequest{
		ParentConversationID: parentConv.String(),
		MessageID:            reqID,
		Name:                 "durable-child",
		Role:                 "reviewer",
		Text:                 "verify durable opening task",
	}
	firstResp, err := apiMod.Operator().SpawnSubagent(memberCtx, tenantID, actorID, spawnReq)
	if err != nil {
		t.Fatalf("SpawnSubagent: %v", err)
	}
	childID, err := public.ParseSessionID(firstResp.SessionID)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for child to settle opening start and clear opening_text.
	waitForCondition(t, 15*time.Second, "child start settled and opening_text cleared", func() (bool, error) {
		var ok bool
		readErr := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			start, found, sErr := st.GetSubagentStartByChild(rCtx, r, tenantID, childID)
			if sErr != nil || !found {
				return sErr
			}
			ok = start.State == store.SubagentStartStateStarted && start.OpeningText == "" && start.SettledAt != nil
			return nil
		})
		return ok, readErr
	})

	parentLifecycleSeen := func() (bool, error) {
		var sawCreated, sawCompleted bool
		readErr := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			recs, listErr := st.ListCommitsRange(rCtx, r, store.ListCommitsRangeParams{
				TenantID: tenantID, SessionID: parentSessionID,
			})
			if listErr != nil {
				return listErr
			}
			sawCreated = slices.ContainsFunc(recs, func(rec domain.CommitRecord) bool {
				p, ok := rec.Payload.(domain.SubagentCreatedPayload)
				return ok && p.SubagentID == childID
			})
			sawCompleted = slices.ContainsFunc(recs, func(rec domain.CommitRecord) bool {
				p, ok := rec.Payload.(domain.SubagentCompletedPayload)
				return ok && p.SubagentID == childID && p.Outcome == domain.CompletionOutcomeSuccess
			})
			return nil
		})
		return sawCreated && sawCompleted, readErr
	}

	// Wait for the child's created/completed notifications to finish on parent before
	// reading TurnClock so an in-flight system turn cannot race the config switch.
	// Switch parent to provB; identical retry with original reqID must still return original child ID.
	var parentState op.Observation
	waitForCondition(t, 15*time.Second, "parent lifecycle notifications settled", func() (bool, error) {
		seen, seenErr := parentLifecycleSeen()
		if seenErr != nil || !seen {
			return false, seenErr
		}
		live, inspErr := turns.Inspect(ctx, store.TurnKey{TenantID: tenantID, SessionID: parentSessionID})
		if inspErr != nil || live.Active() {
			return false, inspErr
		}
		state, stErr := observer.State(memberCtx, parentConv.String())
		if stErr != nil || state.TurnOpen {
			return false, stErr
		}
		parentState = state
		return true, nil
	})
	if _, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID: tenantID, ActorID: actorID, ConversationID: parentConv.String(),
		MessageID: uuid.NewV7().String(), ExpectedTurnClock: parentState.TurnClock,
		Action: &op.ConfigCommand{ProviderID: provB.ID, Model: "gpt-alt", Resume: new(false)},
	}); err != nil {
		t.Fatalf("switch parent provider: %v", err)
	}
	// Admission only queues the switch. Replay must run against the persisted new settings.
	waitForCondition(t, 15*time.Second, "parent provider switch applied", func() (bool, error) {
		state, readErr := observer.State(memberCtx, parentConv.String())
		return readErr == nil && !state.TurnOpen && state.Settings.ProviderID == provB.ID && state.Settings.Model == "gpt-alt", readErr
	})
	replayResp, err := apiMod.Operator().SpawnSubagent(memberCtx, tenantID, actorID, spawnReq)
	if err != nil {
		t.Fatalf("replay SpawnSubagent: %v", err)
	}
	if replayResp != firstResp {
		t.Fatalf("replay mismatch: got=%+v want=%+v", replayResp, firstResp)
	}
	conflictReq := spawnReq
	conflictReq.Text = "different task prompt"
	_, err = apiMod.Operator().SpawnSubagent(memberCtx, tenantID, actorID, conflictReq)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)

	// 3. Pending start blocks preemption, revert, and fork, while relay recovers missing Redis admission.
	pendingChildConv := uuid.NewV7()
	pendingChildID, err := turncontrol.SessionID(tenantID, actorID, pendingChildConv.String())
	if err != nil {
		t.Fatal(err)
	}
	pendingReqID := uuid.NewV7()
	if err = pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, createErr := st.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          tenantID,
			ActorID:           actorID,
			ParentSessionID:   parentSessionID,
			RootSessionID:     parentSessionID,
			ChildSessionID:    pendingChildID,
			ChildConversation: pendingChildConv,
			ChildName:         "pending-guard",
			Prompt:            "guard pending start",
			Settings:          domain.LlmSettingsSnapshotPayload{ProviderID: provA.ID, Protocol: llm.ProtocolResponses, Model: "gpt-test"},
			SourceEventID:     "subagent_settings:" + pendingReqID.String(),
			Start: &store.CreateSubagentStartParams{
				RequestID:    pendingReqID,
				IntentDigest: make([]byte, 32),
				OpeningText:  "guard pending start",
			},
		})
		return createErr
	}); err != nil {
		t.Fatalf("seed pending child: %v", err)
	}
	// Preemption attempts must fail with CodeClockConflict.
	_, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID: tenantID, ActorID: actorID, ConversationID: pendingChildConv.String(),
		MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1,
		Action: &op.InputCommand{Text: "preempt"},
	})
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	_, err = apiMod.Operator().RevertConversation(memberCtx, tenantID, actorID, op.RevertRequest{
		ConversationID: pendingChildConv.String(), ExpectedRevertClock: 0, TargetCommitIndex: 1,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	_, err = apiMod.Operator().ForkConversation(memberCtx, tenantID, actorID, op.ForkRequest{
		ConversationID: pendingChildConv.String(), ExpectedRevertClock: 0,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)

	// Explicit StopTurnTarget cancels pending child before opening runs and never resurrects it.
	if err = apiMod.Operator().StopTurnTarget(memberCtx, tenantID, actorID, pendingChildConv.String(), op.TurnTarget{
		RevertClock: 0, TurnClock: 1,
	}, nil); err != nil {
		t.Fatalf("StopTurnTarget pending child: %v", err)
	}
	waitForCondition(t, 15*time.Second, "cancelled pending child fails cleanly", func() (bool, error) {
		var ok bool
		readErr := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			start, found, sErr := st.GetSubagentStartByChild(rCtx, r, tenantID, pendingChildID)
			if sErr != nil || !found {
				return sErr
			}
			ok = start.State == store.SubagentStartStateFailed && start.OpeningText == "" && start.FailureCode == "cancelled"
			return nil
		})
		return ok, readErr
	})

	// 4. Relay refuses to deliver parent created notification while opening start is pending.
	relay := eventbus.NewSubagentNotificationRelay(pools.Worker, pools.Worker, st, turncontrol.NewSystemDeliverer(turns, func(context.Context, domain.WakeupRequest) error {
		return nil
	}), eventbus.SubagentRelayConfig{
		DeliverOpening: func(context.Context, store.SubagentStart) error { return nil },
	})
	unstartedConv := uuid.NewV7()
	unstartedID, err := turncontrol.SessionID(tenantID, actorID, unstartedConv.String())
	if err != nil {
		t.Fatal(err)
	}
	unstartedReqID := uuid.NewV7()
	if err = pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, createErr := st.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          tenantID,
			ActorID:           actorID,
			ParentSessionID:   parentSessionID,
			RootSessionID:     parentSessionID,
			ChildSessionID:    unstartedID,
			ChildConversation: unstartedConv,
			ChildName:         "relay-anchor",
			Prompt:            "keep anchor until settled",
			Settings:          domain.LlmSettingsSnapshotPayload{ProviderID: provA.ID, Protocol: llm.ProtocolResponses, Model: "gpt-test"},
			SourceEventID:     "subagent_settings:" + unstartedReqID.String(),
			Start: &store.CreateSubagentStartParams{
				RequestID:    unstartedReqID,
				IntentDigest: make([]byte, 32),
				OpeningText:  "keep anchor until settled",
			},
		})
		return createErr
	}); err != nil {
		t.Fatalf("seed unstarted child: %v", err)
	}
	if err = relay.RelayNotification(ctx, tenantID, parentSessionID, "subagent_created:"+unstartedID.String()); !errors.Is(err, eventbus.ErrSubagentStartPending) {
		t.Fatalf("expected ErrSubagentStartPending, got %v", err)
	}

	// Explicit deletion cascades start and notification without resurrection.
	if err = apiMod.Operator().DeleteConversation(memberCtx, tenantID, actorID, unstartedConv.String()); err != nil {
		t.Fatalf("DeleteConversation unstarted child: %v", err)
	}
	if err = pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		if _, found, sErr := st.GetSubagentStartByChild(rCtx, r, tenantID, unstartedID); sErr != nil || found {
			t.Fatalf("deleted child start still exists: found=%t err=%v", found, sErr)
		}
		if _, found, nErr := st.GetSubagentNotification(rCtx, r, tenantID, parentSessionID, "subagent_created:"+unstartedID.String()); nErr != nil || found {
			t.Fatalf("deleted child notification still exists: found=%t err=%v", found, nErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 5. Verify parent received SubagentCreated and SubagentCompleted from durable child.
	waitForCondition(t, 15*time.Second, "parent receives child lifecycle events", parentLifecycleSeen)
}

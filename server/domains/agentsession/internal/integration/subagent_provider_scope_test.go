package integration_test

import (
	"context"
	"encoding/json/v2"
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
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestSubagentProviderMemberScopeAndRootBinding(t *testing.T) {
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

	memberA := uuid.NewV7()
	memberB := uuid.NewV7()
	tenantID := uuid.NewV7()
	allowedWS := workspace.NewWorkspaceID()
	deniedWS := workspace.NewWorkspaceID()

	apiMod := agentsession.New(modCfg, agentsession.Dependencies{
		Pool:           pools.App,
		CursorSealer:   paginationtest.NewSealer(),
		Redis:          redisClient,
		WakeupEnqueuer: enqueuer,
		CheckWorkspaceBinding: func(_ context.Context, id workspace.WorkspaceID) error {
			if id == allowedWS {
				return nil
			}
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace denied")
		},
		CheckMemberWorkspaceBinding: func(_ context.Context, gotTenant, gotMember uuid.UUID, id workspace.WorkspaceID) error {
			if gotTenant == tenantID && gotMember == memberA && id == allowedWS {
				return nil
			}
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace denied")
		},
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

	ctxA := authctxtest.WithCustomer(ctx, memberA, tenantID, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)
	ctxB := authctxtest.WithCustomer(ctx, memberB, tenantID, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)

	personalA, err := apiMod.Providers().CreateProvider(ctxA, llm.CreateProviderInput{
		TenantID:    tenantID,
		OwnerScope:  llm.OwnerScopeUser,
		DisplayName: "Member A Personal",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: mockLLM.srv.URL, DefaultModel: "gpt-a"},
		Models:      []llm.ModelSpec{{ID: "gpt-a", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatalf("CreateProvider personalA: %v", err)
	}
	sharedProv, err := apiMod.Providers().CreateProvider(ctxA, llm.CreateProviderInput{
		TenantID:    tenantID,
		OwnerScope:  llm.OwnerScopeTenant,
		DisplayName: "Shared Tenant",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: mockLLM.srv.URL, DefaultModel: "gpt-shared"},
		Models:      []llm.ModelSpec{{ID: "gpt-shared", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatalf("CreateProvider sharedProv: %v", err)
	}
	personalB, err := apiMod.Providers().CreateProvider(ctxB, llm.CreateProviderInput{
		TenantID:    tenantID,
		OwnerScope:  llm.OwnerScopeUser,
		DisplayName: "Member B Personal",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: mockLLM.srv.URL, DefaultModel: "gpt-b"},
		Models:      []llm.ModelSpec{{ID: "gpt-b", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatalf("CreateProvider personalB: %v", err)
	}

	parentConv := uuid.NewV7()
	if _, err = apiMod.Operator().SubmitControl(ctxA, op.Submission{
		TenantID: tenantID, ActorID: memberA, ConversationID: parentConv.String(), MessageID: uuid.NewV7().String(),
		Action: &op.InputCommand{ProviderID: personalA.ID, Model: "gpt-a", Text: "text-only parent"},
	}); err != nil {
		t.Fatalf("parent SubmitControl: %v", err)
	}
	observerA, err := apiMod.Operator().Observer(ctxA, tenantID, memberA)
	if err != nil {
		t.Fatalf("Observer: %v", err)
	}
	waitForCondition(t, 15*time.Second, "parent ready", func() (bool, error) {
		state, stErr := observerA.State(ctxA, parentConv.String())
		if turncontrol.MissingSession(stErr) {
			return false, nil
		}
		return stErr == nil && state.Initialized && !state.TurnOpen && state.Outcome == op.OutcomeSuccess, stErr
	})

	// 1. Workspace-less parent cannot spawn a child that binds a workspace, but text-only succeeds.
	wsStr := allowedWS.String()
	_, err = apiMod.Operator().SpawnSubagent(ctxA, tenantID, memberA, op.SpawnSubagentRequest{
		ParentConversationID: parentConv.String(),
		Name:                 "invalid-ws-child",
		Text:                 "should fail",
		WorkspaceID:          &wsStr,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeInvalidInput)

	// Managed callers require a parent session bound to the caller's workspace and
	// carrying an original spawn_script execution reservation.
	managedParentConv := uuid.NewV7()
	managedParentID, err := turncontrol.SessionID(tenantID, memberA, managedParentConv.String())
	if err != nil {
		t.Fatal(err)
	}
	exec := workspace.NewExecutionID()
	if err = pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		leasedStore := st.WithLease(uuid.NewV7().String())
		settings := domain.LlmSettingsSnapshotPayload{
			ProviderID: personalA.ID,
			Protocol:   llm.ProtocolResponses,
			Model:      "gpt-a",
			Cwd:        &domain.WorkspaceCwd{EnvironmentID: allowedWS.String(), Path: "."},
		}
		start := domain.PendingToolCall{
			InstanceID: domain.NewToolInstanceID(),
			CallID:     "start",
			Name:       string(domain.PendingCallKindStartExecution),
			Kind:       domain.PendingCallKindStartExecution,
			Arguments:  []byte(`{"script":"pwd","yield_time_ms":0}`),
		}
		current, _, createErr := leasedStore.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
			ID: managedParentID, TenantID: tenantID, ActorID: &memberA, ConversationID: &managedParentConv,
		}, []store.CommitInput{
			{Payload: settings},
			{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{start}}},
		})
		if createErr != nil {
			return createErr
		}
		bound := start
		bound.WorkspaceID = allowedWS.String()
		bound.ExecutionID = exec.String()
		bound.DispatchID = domain.NewToolInstanceID()
		if _, repErr := leasedStore.ReplacePendingTool(txCtx, tx, store.ReplacePendingToolParams{
			TenantID:     tenantID,
			SessionID:    managedParentID,
			Fence:        current.Fence(),
			ExpectedCall: start,
			NewCall:      bound,
		}); repErr != nil {
			return repErr
		}
		_, stopErr := leasedStore.StopTurn(txCtx, tx, store.StopTurnParams{
			TenantID:  tenantID,
			SessionID: managedParentID,
			Fence:     current.Fence(),
		})
		return stopErr
	}); err != nil {
		t.Fatalf("seed managed parent execution: %v", err)
	}
	toolCtx := authctxtest.Machine(exec.UUID(), tenantID, authctx.CredentialMachine, workspace.PermTool)
	toolCtx.CredentialID = "tool:" + exec.String()
	managedCtx := authctx.WithContext(ctx, toolCtx)
	caller := op.ManagedAskCaller{
		TenantID:    tenantID,
		ActorID:     memberA,
		SessionID:   managedParentID.String(),
		WorkspaceID: allowedWS.String(),
		ExecutionID: exec.String(),
	}

	// 2. Managed child spawn succeeds with member A's personal provider and with the shared provider,
	// while member B's personal provider remains inaccessible.
	managedCmds, ok := apiMod.ManagedAsks().(op.ManagedCommands)
	if !ok {
		t.Fatal("module does not implement ManagedCommands")
	}
	for _, provID := range []llm.ProviderID{personalA.ID, sharedProv.ID} {
		raw, spawnErr := managedCmds.ManagedCommand(managedCtx, caller, op.ManagedRequest{
			Path:      "agent spawn",
			Name:      "scoped-child",
			Message:   "verify scope",
			MessageID: uuid.NewV7().String(),
			Provider:  provID.String(),
		})
		if spawnErr != nil {
			t.Fatalf("managed child spawn with %s failed: %v", provID, spawnErr)
		}
		var receipt struct {
			ConversationID string `json:"conversation_id"`
		}
		if err = json.Unmarshal(raw, &receipt); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 15*time.Second, "child completed", func() (bool, error) {
			state, stErr := observerA.State(ctxA, receipt.ConversationID)
			if turncontrol.MissingSession(stErr) {
				return false, nil
			}
			return stErr == nil && state.Initialized && !state.TurnOpen && state.Outcome == op.OutcomeSuccess, stErr
		})
	}
	if _, err = managedCmds.ManagedCommand(managedCtx, caller, op.ManagedRequest{
		Path:      "agent spawn",
		Name:      "forbidden-child",
		Message:   "should fail",
		MessageID: uuid.NewV7().String(),
		Provider:  personalB.ID.String(),
	}); err == nil {
		t.Fatal("managed child spawn accessed another member's personal provider")
	}

	// 3. Managed root spawn binds title and authorized workspace without creating a parent link,
	// and rejects unauthorized workspaces.
	rootConv := uuid.NewV7()
	rawRoot, err := managedCmds.ManagedCommand(managedCtx, caller, op.ManagedRequest{
		Path:             "agent spawn",
		Root:             true,
		Target:           rootConv.String(),
		Name:             "Ops Root",
		Message:          "start root",
		MessageID:        uuid.NewV7().String(),
		Provider:         personalA.ID.String(),
		WorkspaceID:      allowedWS.String(),
		WorkingDirectory: "apps/api",
	})
	if err != nil {
		t.Fatalf("managed root spawn failed: %v", err)
	}
	var rootReceipt struct {
		ConversationID string `json:"conversation_id"`
		ParentAgentID  string `json:"parent_agent_id"`
	}
	if err = json.Unmarshal(rawRoot, &rootReceipt); err != nil {
		t.Fatal(err)
	}
	if rootReceipt.ParentAgentID != "" || rootReceipt.ConversationID != rootConv.String() {
		t.Fatalf("unexpected root receipt: %+v", rootReceipt)
	}
	waitForCondition(t, 15*time.Second, "root completed", func() (bool, error) {
		state, stErr := observerA.State(ctxA, rootConv.String())
		if turncontrol.MissingSession(stErr) {
			return false, nil
		}
		return stErr == nil && state.Initialized && !state.TurnOpen && state.Outcome == op.OutcomeSuccess, stErr
	})
	rootState, err := observerA.State(ctxA, rootConv.String())
	if err != nil {
		t.Fatal(err)
	}
	if rootState.Title != "Ops Root" || rootState.SessionType != string(domain.SessionTypeRoot) || rootState.ParentConversationID != "" {
		t.Fatalf("unexpected root session metadata: %+v", rootState)
	}
	if rootState.Settings.WorkspaceID != allowedWS.String() || rootState.Settings.WorkingDirectory != "apps/api" {
		t.Fatalf("unexpected root workspace binding: %+v", rootState.Settings)
	}
	rootID, err := turncontrol.SessionID(tenantID, memberA, rootConv.String())
	if err != nil {
		t.Fatal(err)
	}
	if err = pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, tenantID, rootID)
		if getErr != nil {
			return getErr
		}
		if sess.ParentSessionID != nil {
			t.Fatalf("root session must have nil parent_session_id, got %v", sess.ParentSessionID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err = managedCmds.ManagedCommand(managedCtx, caller, op.ManagedRequest{
		Path:        "agent spawn",
		Root:        true,
		Name:        "Denied Root",
		Message:     "nope",
		MessageID:   uuid.NewV7().String(),
		Provider:    personalA.ID.String(),
		WorkspaceID: deniedWS.String(),
	}); err == nil {
		t.Fatal("managed root spawn bound an unauthorized workspace")
	}
}

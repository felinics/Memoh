package sessionoperator

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"reflect"
	"slices"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type fakeACPDispatchProviders struct {
	envsCalled     bool
	usageCalled    bool
	transferCalled bool
}

func checkManagedCommandScope(ctx context.Context, t *testing.T, svc *Operator, caller op.ManagedAskCaller, conversation uuid.UUID) {
	t.Helper()
	check := op.ManagedRequest{Path: "agent status", CheckMessageIDs: []string{uuid.NewV7().String()}}
	implicit, err := svc.ManagedCommand(ctx, caller, check)
	if err != nil || !bytes.Contains(implicit, []byte(`"turn_clock":1`)) || !bytes.Contains(implicit, []byte(`"now":`)) {
		t.Fatalf("bound status: %v", err)
	}
	check.Target = conversation.String()
	explicit, err := svc.ManagedCommand(ctx, caller, check)
	if err != nil || !bytes.Contains(explicit, []byte(`"turn_clock":1`)) || !bytes.Contains(explicit, []byte(`"conversation_id":"`+conversation.String()+`"`)) {
		t.Fatalf("explicit current target changed the scope: %v", err)
	}
	check.Target = uuid.NewV7().String()
	_, err = svc.ManagedCommand(ctx, caller, check)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	for _, req := range []op.ManagedRequest{
		{Path: managedConfigGet, CommandID: uuid.NewV7().String()},
		{Path: managedStatus, CompactCommand: uuid.NewV7().String()},
		{Path: managedStatus, RevertCommand: uuid.NewV7().String()},
		{Path: "session config get", CommandID: uuid.NewV7().String(), RevertClock: new(int64(7))},
		{Path: "session status", CompactCommand: uuid.NewV7().String(), RevertClock: new(int64(7))},
		{Path: "session status", RevertCommand: uuid.NewV7().String(), RevertClock: new(int64(7))},
	} {
		data, readErr := svc.ManagedCommand(ctx, caller, req)
		if readErr != nil || !bytes.Contains(data, []byte(`"status":"unknown"`)) || bytes.Contains(data, []byte(`"model"`)) {
			t.Fatalf("unknown command leaked current state: %s %v", data, readErr)
		}
		req.Target = check.Target
		_, readErr = svc.ManagedCommand(ctx, caller, req)
		_ = apperrtest.RequireCode(t, readErr, authctx.CodeForbidden)
	}
	// Same member's another owned conversation supports both reads and writes,
	// while another member's conversation remains strictly denied.
	siblingConv := uuid.NewV7()
	siblingID, err := turncontrol.SessionID(caller.TenantID, caller.ActorID, siblingConv.String())
	if err != nil {
		t.Fatal(err)
	}
	otherActor := uuid.NewV7()
	foreignConv := uuid.NewV7()
	foreignID, err := turncontrol.SessionID(caller.TenantID, otherActor, foreignConv.String())
	if err != nil {
		t.Fatal(err)
	}
	err = svc.pool.WithinTenantTx(ctx, caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		st := store.New().WithLease(uuid.NewV7().String())
		settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "sibling-model"}
		if _, _, createErr := st.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			ID: siblingID, TenantID: caller.TenantID, ActorID: &caller.ActorID, ConversationID: &siblingConv,
		}, []store.CommitInput{{Payload: settings}, {Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "sibling hello"}}}}}); createErr != nil {
			return createErr
		}
		_, _, createErr := st.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			ID: foreignID, TenantID: caller.TenantID, ActorID: &otherActor, ConversationID: &foreignConv,
		}, []store.CommitInput{{Payload: settings}})
		return createErr
	})
	if err != nil {
		t.Fatal(err)
	}
	siblingRead, err := svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: "agent read", Target: siblingConv.String()})
	if err != nil || !bytes.Contains(siblingRead, []byte(`"text":"sibling hello"`)) {
		t.Fatalf("same-member sibling read failed: %s, %v", siblingRead, err)
	}
	siblingStatus, err := svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: "agent status", Target: siblingConv.String()})
	if err != nil || !bytes.Contains(siblingStatus, []byte(`"model":"sibling-model"`)) {
		t.Fatalf("same-member sibling status failed: %s, %v", siblingStatus, err)
	}
	for path, want := range map[string]string{
		"session history":    `"text":"sibling hello"`,
		"session status":     `"model":"sibling-model"`,
		"session config get": `"model":"sibling-model"`,
	} {
		result, readErr := svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: path, Target: siblingID.String()})
		if readErr != nil || !bytes.Contains(result, []byte(want)) {
			t.Fatalf("%s on owned session: %s, %v", path, result, readErr)
		}
		_, readErr = svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: path, Target: foreignID.String()})
		_ = apperrtest.RequireCode(t, readErr, authctx.CodeForbidden)
	}
	children, err := svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: "session list", Parent: "self"})
	if err != nil || bytes.Contains(children, []byte(siblingConv.String())) || bytes.Contains(children, []byte(conversation.String())) {
		t.Fatalf("listing children returned roots or failed: %s, %v", children, err)
	}
	_, err = svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: "session list", Parent: foreignID.String()})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: "agent read", Target: foreignConv.String()})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: "agent commit", Target: foreignConv.String(), MessageID: uuid.NewV7().String(), Message: "nope"})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	check.Target, check.RevertClock = "", new(int64(1))
	_, err = svc.ManagedCommand(ctx, caller, check)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	for _, req := range []op.ManagedRequest{
		{Path: "agent commit", Clock: new(int64(2)), MessageID: uuid.NewV7().String(), Message: "stale"},
		{Path: managedStop, Clock: new(int64(2)), MessageID: uuid.NewV7().String()},
		{Path: managedSpawn, Target: conversation.String(), MessageID: uuid.NewV7().String(), Provider: llm.NewProviderID().String(), Message: "existing"},
	} {
		if out, writeErr := svc.ManagedCommand(ctx, caller, req); writeErr == nil || len(out) != 0 {
			t.Fatalf("accepted stale or aliased write %s", req.Path)
		}
	}
}

func TestManagedCredentialIsExecutionAndOperationSpecific(t *testing.T) {
	t.Parallel()
	exec := workspace.NewExecutionID()
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: exec.String()}
	tool := authctxtest.Machine(exec.UUID(), caller.TenantID, authctx.CredentialMachine, workspace.PermTool)
	tool.CredentialID = "tool:" + caller.ExecutionID
	for _, tc := range []struct {
		path  string
		grant authctx.Permission
	}{
		{"agent status", workspace.PermTool},
		{"schedule create", workspace.PermTool},
		{managedProviderGet, public.PermProvidersRead},
		{managedACPEnvs, public.PermProvidersRead},
		{managedACPClientUsage, public.PermProvidersRead},
		{managedProbe, public.PermProvidersWrite},
		{managedACPClientTransferScope, public.PermProvidersWrite},
	} {
		for _, grant := range []authctx.Permission{workspace.PermTool, public.PermProvidersRead, public.PermProvidersWrite, workspace.PermConnect} {
			ac := tool
			ac.Permissions = []authctx.Permission{grant}
			if managedToolCredential(authctx.WithContext(t.Context(), ac), caller, tc.path) != (grant == tc.grant) {
				t.Fatalf("incorrect grant for %s: %s", tc.path, grant)
			}
		}
	}
	for _, alter := range []func(*authctx.AuthContext){
		func(ac *authctx.AuthContext) { ac.ActorID = caller.ActorID },
		func(ac *authctx.AuthContext) { ac.CredentialID = "tool:" + workspace.NewExecutionID().String() },
		func(ac *authctx.AuthContext) { ac.TenantID = uuid.NewV7() },
		func(ac *authctx.AuthContext) { ac.CredentialKind = authctx.CredentialPAT },
		func(ac *authctx.AuthContext) {
			ac.Permissions = []authctx.Permission{workspace.PermTool, public.PermChatUse}
		},
	} {
		ac := tool
		alter(&ac)
		if managedToolCredential(authctx.WithContext(t.Context(), ac), caller, "agent submit") {
			t.Fatal("accepted a credential not restricted to the calling execution")
		}
	}
}

func TestManagedControlFencesAreNotCustomerOrSpawnSettings(t *testing.T) {
	t.Parallel()
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: workspace.NewExecutionID().String()}
	view := managedAskView{session: domain.Session{ID: public.NewSessionID(), TurnClock: 3}, conversation: uuid.NewV7()}
	owner := uuid.NewV7().String()
	for _, req := range []op.ManagedRequest{
		{Path: "agent submit", Message: "input"},
		{Path: "agent commit", Message: "note"},
		{Path: "agent resume"},
		{Path: "agent compact", Resume: new(false)},
		{Path: "agent config set", Model: "next", Resume: new(false)},
	} {
		req.MessageID = uuid.NewV7().String()
		cmd, err := managedSubmission(caller, req, nil, 3, 0)
		if err != nil {
			t.Fatal(err)
		}
		next, err := managedSubmission(caller, req, nil, 3, 1)
		if err != nil || next.control.Intent == cmd.control.Intent {
			t.Fatalf("%s reused a receipt across revisions: %v", req.Path, err)
		}
		if cmd.input != nil {
			if err = cmd.encodeInput(turncontrol.Input{Text: cmd.input.Text}); err != nil {
				t.Fatal(err)
			}
		}
		if req.Path == "agent commit" {
			original := cmd.control.Intent
			adm := store.ExistingSessionAdmission{Session: domain.Session{TurnClock: 3, TurnOpen: true}}
			if err = new(Operator).prepareExistingFromAdmission(t.Context(), caller.TenantID, caller.ActorID, adm, owner, &cmd); err != nil || cmd.control.Intent != original {
				t.Fatalf("binding a predecessor changed receipt identity: %v", err)
			}
		}
		in, system, err := turncontrol.DecodeTurnControl(cmd.control)
		if err != nil || system || in.ManagedRevertClock == nil || *in.ManagedRevertClock != 0 {
			t.Fatalf("%s lost its revision-zero fence: %v", req.Path, err)
		}
		if cmd.control.SessionScoped || req.Path == "agent commit" && (in.Predecessor != owner || in.IsFollowUp()) {
			t.Fatalf("%s changed execution scope or lost the user predecessor", req.Path)
		}
		_, _, _, err = managedTarget(caller, view, op.ManagedRequest{Path: req.Path, Clock: new(int64(2))})
		_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	}
	spawn := op.ManagedRequest{
		Path: managedSpawn, MessageID: uuid.NewV7().String(), Target: view.conversation.String(),
		Provider: llm.NewProviderID().String(), Message: "initial",
	}
	if _, _, _, err := managedTarget(caller, view, spawn); err == nil {
		t.Fatal("spawn targeted the bound conversation")
	}
	spawn.Target = uuid.NewV7().String()
	spawn.Clock = new(int64(1))
	if _, _, _, err := managedTarget(caller, view, spawn); err == nil {
		t.Fatal("spawn accepted a nonzero clock")
	}
	spawn.Clock = nil
	key, conversation, clock, err := managedTarget(caller, view, spawn)
	if err != nil || key.SessionID == view.session.ID || conversation.String() != spawn.Target || clock != 0 {
		t.Fatalf("wrong spawn target: %v", err)
	}
	cmd, err := managedSubmission(caller, spawn, nil, clock, 9)
	if err != nil || cmd.managedRevertClock != nil || cmd.input == nil || cmd.input.WorkspaceID != nil || cmd.input.WorkingDirectory != nil {
		t.Fatalf("spawn inherited parent authority: %v", err)
	}
	if cmd.executionID != caller.ExecutionID {
		t.Fatalf("spawn input lost its execution ID: %q", cmd.executionID)
	}
}

func TestManagedAdmissionRetryAfterTurnAdvance(t *testing.T) {
	t.Parallel()
	pool := conversationPool(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	wakes := 0
	svc := New(pool, store.New(), turns, func(context.Context, domain.WakeupRequest) error {
		wakes++
		return nil
	}, nil)
	exec := workspace.NewExecutionID()
	caller := op.ManagedAskCaller{
		TenantID: uuid.NewV7(), ActorID: uuid.NewV7(),
		ExecutionID: exec.String(), WorkspaceID: workspace.NewWorkspaceID().String(),
	}
	conversation := uuid.NewV7()
	id, err := turncontrol.SessionID(caller.TenantID, caller.ActorID, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	caller.SessionID = id.String()
	ac := authctxtest.Machine(exec.UUID(), caller.TenantID, authctx.CredentialMachine, workspace.PermTool)
	ac.CredentialID = "tool:" + caller.ExecutionID
	ctx := authctx.WithContext(t.Context(), ac)
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: id}
	err = pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return seedManagedAsks(ctx, tx, caller, id, conversation, op.ManagedAskRequest{
			MessageID: uuid.NewV7().String(), Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Continue?"}}},
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	requests := []op.ManagedRequest{
		{Path: "agent commit", MessageID: uuid.NewV7().String(), Message: "explicit", Clock: new(int64(1))},
		{Path: "agent commit", MessageID: uuid.NewV7().String(), Message: "implicit"},
	}
	receipts := make([][]byte, len(requests))
	for i, req := range requests {
		receipts[i], err = svc.ManagedCommand(ctx, caller, req)
		if err != nil || wakes != i+1 {
			t.Fatalf("admission %d: wakes=%d, %v", i, wakes, err)
		}
		lease, ok, acquireErr := turns.Acquire(ctx, key)
		if acquireErr != nil || !ok {
			t.Fatalf("acquire: %t, %v", ok, acquireErr)
		}
		head := queuedClient(t, turns, lease, req.MessageID)
		if head.ExpectedTurnClock != 1 || head.SessionScoped {
			t.Fatal("receipt lookup changed the actual queue fence")
		}
		if more, finishErr := turns.Finish(ctx, lease, head, store.TurnResult{}); finishErr != nil || more {
			t.Fatalf("settlement: more=%t, %v", more, finishErr)
		}
	}
	err = pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		current, beginErr := svc.store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: id, ExpectedTurnClock: new(int64(1))})
		if beginErr != nil {
			return beginErr
		}
		_, stopErr := svc.store.StopTurn(ctx, tx, store.StopTurnParams{TenantID: key.TenantID, SessionID: id, Fence: current.Fence()})
		return stopErr
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := svc.readManagedAsk(ctx, caller, nil, nil)
	if err != nil || view.session.TurnClock != 2 || view.session.RevertClock != 0 {
		t.Fatalf("expected a later turn in the same revision: %v", err)
	}
	for i, req := range requests {
		got, retryErr := svc.ManagedCommand(ctx, caller, req)
		if retryErr != nil || !bytes.Equal(got, receipts[i]) || wakes != len(requests) {
			t.Fatalf("retry %d: wakes=%d, %v", i, wakes, retryErr)
		}
		changed := req
		changed.Message = "different"
		_, err = svc.ManagedCommand(ctx, caller, changed)
		_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
		changed = req
		changed.Clock = requests[1-i].Clock
		_, err = svc.ManagedCommand(ctx, caller, changed)
		_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
		changed.Clock = new(view.session.TurnClock)
		_, err = svc.ManagedCommand(ctx, caller, changed)
		_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
		other := caller
		other.ExecutionID = workspace.NewExecutionID().String()
		foreign, buildErr := managedSubmission(other, req, nil, 1, 0)
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		_, err = svc.checkAdmission(ctx, key, foreign)
		_ = apperrtest.RequireCode(t, controlError(err), public.CodeClockConflict)
	}
	stale := requests[0]
	stale.MessageID = uuid.NewV7().String()
	_, err = svc.ManagedCommand(ctx, caller, stale)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	queue, err := turns.Inspect(ctx, key)
	if err != nil || queue.Active() || wakes != len(requests) {
		t.Fatalf("replay admitted new work: wakes=%d, %v", wakes, err)
	}
}

func TestManagedProjectionIncludesUsefulFieldsAndRedactsSecrets(t *testing.T) {
	t.Parallel()
	id := uuid.NewV7().String()
	head := op.HistoryHead{RevertClock: 2, HeadCommitIndex: 5}
	state := op.Observation{
		HistoryHead: head, ConversationID: uuid.NewV7().String(), Stage: op.StageUserMessage,
		Pending:  []op.UserMessage{{MessageID: id, Text: "hello world"}},
		Settings: op.ObservedSettings{Protocol: llm.ProtocolResponses, ProviderID: llm.NewProviderID(), Model: "gpt-5", ReasoningEffort: llm.ReasoningEffortHigh, ServiceTier: llm.ServiceTierPriority},
		Tools:    []op.ObservedTool{{InstanceID: "inst-1", Name: "spawn_script"}},
		LatestUsage: &op.ObservedUsage{
			TotalTokens:         new(int64(50000)),
			ContextWindowTokens: new(int64(256000)),
		},
	}
	sessionID := public.NewSessionID()
	status, err := managedStatusJSON(sessionID, state, []string{id}, nil)
	if err != nil || !bytes.Contains(status, []byte(id)) || !bytes.Contains(status, []byte(`"now":`)) ||
		!bytes.Contains(status, []byte(`"completion_event_id":"session:`+sessionID.String()+`:complete"`)) ||
		!bytes.Contains(status, []byte(`"model":"gpt-5"`)) || !bytes.Contains(status, []byte(`"context_window_tokens":256000`)) ||
		!bytes.Contains(status, []byte(`"remaining_tokens":206000`)) {
		t.Fatalf("status missing expected fields: %s, %v", status, err)
	}
	convID := uuid.NewV7().String()
	receipt, err := managedReceipt("admitted", op.ManagedRequest{Path: managedSpawn, MessageID: id, Target: convID}, sessionID)
	if err != nil || !bytes.Contains(receipt, []byte(`"conversation_id":"`+convID+`"`)) ||
		!bytes.Contains(receipt, []byte(`"completion_event_id":"session:`+sessionID.String()+`:complete"`)) {
		t.Fatalf("spawn receipt missing completion_event_id: %s, %v", receipt, err)
	}
	config, err := managedConfigJSON(state)
	if err != nil || !bytes.Contains(config, []byte(`"model":"gpt-5"`)) || !bytes.Contains(config, []byte(`"reasoning_effort":"high"`)) ||
		!bytes.Contains(config, []byte(`"service_tier":"priority"`)) {
		t.Fatalf("config missing expected fields: %s, %v", config, err)
	}
	history, err := managedHistoryJSON(op.HistoryPage{
		HistoryHead: state.HistoryHead,
		Items: []op.ObservedRecord{
			{Message: &op.Item{Content: state.Pending[0]}, Tools: state.Tools, Settings: &state.Settings},
			{Message: &op.Item{Content: op.AnsweredAsk{AskID: 9, MessageID: id, Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q1", Question: "Which?"}}}}}},
		},
	})
	if err != nil || !bytes.Contains(history, []byte(`"ask_id":"9"`)) || !bytes.Contains(history, []byte(`"text":"hello world"`)) {
		t.Fatalf("history missing expected content: %s, %v", history, err)
	}
	for _, data := range [][]byte{status, config, history} {
		var header struct {
			Revision int64 `json:"revert_clock"`
		}
		if json.Unmarshal(data, &header) != nil || header.Revision != 2 || bytes.ContainsRune(data, '\n') {
			t.Fatal("terminal result lost its revision or was not compact JSON")
		}
	}

	patchRec := managedCommitRecord(domain.CommitRecord{
		CommitIndex: 1, PartIndex: 0, CommitType: domain.CommitTypeWorkCompletedTool,
		Payload: domain.CompletedToolPayload{
			Call:   domain.ToolCall{InstanceID: "i1", Name: "apply_patch", Arguments: []byte(`{"patch":"secret-patch-body"}`)},
			Result: domain.ToolResult{Output: []byte(`{"changes":[]}`)},
		},
	})
	if patchRec == nil || patchRec.Tool == nil || patchRec.Tool.Arguments != `{"patch":"secret-patch-body"}` || patchRec.Tool.Result != `{"changes":[]}` {
		t.Fatalf("apply_patch managed projection = %+v, want arguments preserved for session owner", patchRec)
	}
	reasonRec := managedCommitRecord(domain.CommitRecord{
		CommitIndex: 2, PartIndex: 0, CommitType: domain.CommitTypeWorkReasoning,
		Payload: domain.ReasoningPayload{VisibleText: "thought summary", EncryptedContent: "opaque-encrypted"},
	})
	if reasonRec == nil || reasonRec.Reasoning != "thought summary" {
		t.Fatalf("reasoning projection failed: %+v", reasonRec)
	}
}

func (f *fakeACPDispatchProviders) ListProviders(context.Context, llm.ListProvidersParams) (llm.ProviderPage, error) {
	return llm.ProviderPage{}, nil
}

func (f *fakeACPDispatchProviders) GetProvider(context.Context, uuid.UUID, llm.ProviderID) (llm.Provider, error) {
	return llm.Provider{}, nil
}

func (f *fakeACPDispatchProviders) ListModels(context.Context, uuid.UUID, llm.ProviderID) (llm.ModelCatalog, error) {
	return llm.HTTPModelCatalog{}, nil
}

func (f *fakeACPDispatchProviders) ProbeProvider(context.Context, llm.ProbeProviderInput) (llm.ProbeResult, error) {
	return llm.ProbeResult{}, nil
}

func (f *fakeACPDispatchProviders) ListACPEnvironments(context.Context, uuid.UUID) ([]llm.ACPEnvironment, error) {
	f.envsCalled = true
	return []llm.ACPEnvironment{{WorkspaceID: workspace.NewWorkspaceID().String(), Name: "dev", Online: true, SupportsACP: true}}, nil
}

func (f *fakeACPDispatchProviders) TransferProviderScope(context.Context, llm.TransferProviderScopeInput) (llm.TransferProviderScopeResult, error) {
	f.transferCalled = true
	return llm.TransferProviderScopeResult{Provider: llm.Provider{ID: llm.NewProviderID(), OwnerScope: llm.OwnerScopeTenant}, Changed: true}, nil
}

func (f *fakeACPDispatchProviders) GetACPClientUsage(_ context.Context, in llm.GetACPClientUsageInput) (llm.ACPClientUsage, error) {
	f.usageCalled = true
	return llm.ACPClientUsage{ProviderID: in.ProviderID, Status: llm.ACPUsageStatusAvailable}, nil
}

func TestDispatchManagedReachesACPCommands(t *testing.T) {
	t.Parallel()
	fake := &fakeACPDispatchProviders{}
	svc := (&Operator{}).WithManagedProviders(fake)
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: workspace.NewExecutionID().String()}
	provID := llm.NewProviderID().String()
	view := managedAskView{session: domain.Session{ID: public.NewSessionID()}, conversation: uuid.NewV7()}

	for _, req := range []op.ManagedRequest{
		{Path: managedACPEnvs},
		{Path: managedACPClientUsage, Provider: provID},
		{Path: managedACPClientTransferScope, Provider: provID, TargetScope: "tenant"},
	} {
		if _, err := svc.dispatchManaged(t.Context(), caller, view, view, req); err != nil {
			t.Fatalf("%s failed: %v", req.Path, err)
		}
	}
	if !fake.envsCalled || !fake.usageCalled || !fake.transferCalled {
		t.Fatalf("expected all 3 ACP handlers called: envs=%t usage=%t transfer=%t", fake.envsCalled, fake.usageCalled, fake.transferCalled)
	}
}

func TestRetryPreservesIntentIdentity(t *testing.T) {
	t.Parallel()
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: workspace.NewExecutionID().String()}
	id := uuid.NewV7().String()
	for _, path := range []string{managedConfigSet, managedCompact} {
		customer, managed := make([]string, 0, 6), make([]string, 0, 6)
		for _, resume := range []*bool{nil, new(true), new(false)} {
			req := op.ManagedRequest{Path: path, MessageID: id, Resume: resume}
			if path == managedConfigSet {
				req.Model = "next"
			}
			action, err := managedAction(req, nil)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			for range 2 {
				direct, submitErr := newSubmission(id, 3, action)
				if submitErr != nil {
					t.Fatal(submitErr)
				}
				tool, submitErr := managedSubmission(caller, req, nil, 3, 0)
				if submitErr != nil {
					t.Fatal(submitErr)
				}
				if !reflect.DeepEqual(tool.command.Resume, resume) || !reflect.DeepEqual(direct.command.Resume, resume) {
					t.Fatalf("%s changed the caller's choice", path)
				}
				customer = append(customer, cmp.Or(direct.control.Intent, direct.control.Payload))
				managed = append(managed, cmp.Or(tool.control.Intent, tool.control.Payload))
			}
		}
		// Each pair is an exact retry. The three choices never share a receipt.
		for _, keys := range [][]string{customer, managed} {
			if distinct := slices.Compact(slices.Clone(keys)); len(distinct) != 3 || distinct[0] == distinct[2] {
				t.Fatalf("%s: got %d distinct intents, want 3: %q", path, len(distinct), keys)
			}
		}
	}
}

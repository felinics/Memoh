package sessionoperator

import (
	"bytes"
	"context"
	"encoding/json/v2"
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

func checkManagedCommandScope(ctx context.Context, t *testing.T, svc *Operator, caller op.ManagedAskCaller, conversation uuid.UUID) {
	t.Helper()
	check := op.ManagedRequest{Path: "agent status", CheckMessageIDs: []string{uuid.NewV7().String()}}
	implicit, err := svc.ManagedCommand(ctx, caller, check)
	if err != nil || !bytes.Contains(implicit, []byte(`"turn_clock":1`)) {
		t.Fatalf("bound status: %v", err)
	}
	check.Target = conversation.String()
	explicit, err := svc.ManagedCommand(ctx, caller, check)
	if err != nil || !bytes.Equal(explicit, implicit) {
		t.Fatalf("explicit current target changed the scope: %v", err)
	}
	check.Target = uuid.NewV7().String()
	_, err = svc.ManagedCommand(ctx, caller, check)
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
		{managedProbe, public.PermProvidersWrite},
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
		cmd, err := managedSubmission(caller, req, 3, 0)
		if err != nil {
			t.Fatal(err)
		}
		next, err := managedSubmission(caller, req, 3, 1)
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
			adm := store.ExistingSessionAdmission{Session: domain.Session{TurnClock: 3, TurnOpen: true}, OpeningIsUserMessage: true}
			if err = new(Operator).prepareExistingFromAdmission(t.Context(), caller.TenantID, adm, owner, &cmd); err != nil || cmd.control.Intent != original {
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
	cmd, err := managedSubmission(caller, spawn, clock, 9)
	if err != nil || cmd.managedRevertClock != nil || cmd.input == nil || cmd.input.WorkspaceID != nil || cmd.input.WorkingDirectory != nil {
		t.Fatalf("spawn inherited parent authority: %v", err)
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
		foreign, buildErr := managedSubmission(other, req, 1, 0)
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

func TestManagedProjectionOmitsPrivateContent(t *testing.T) {
	t.Parallel()
	const private = "private-content"
	id := uuid.NewV7().String()
	head := op.HistoryHead{RevertClock: 2, HeadCommitIndex: 5}
	state := op.Observation{
		HistoryHead: head, Stage: op.StageUserMessage,
		FailureNotice: private, ErrorCode: private, Pending: []op.UserMessage{{MessageID: id, Text: private}},
		Settings: op.ObservedSettings{Protocol: llm.ProtocolResponses, ProviderID: llm.NewProviderID(), Model: private},
		Tools:    []op.ObservedTool{{InstanceID: private, Name: private}},
	}
	status, err := managedStatusJSON(state, []string{id})
	if err != nil || !bytes.Contains(status, []byte(id)) {
		t.Fatalf("missing recorded receipt: %v", err)
	}
	config, err := managedConfigJSON(state)
	if err != nil {
		t.Fatal(err)
	}
	history, err := managedHistoryJSON(op.HistoryPage{
		HistoryHead: state.HistoryHead,
		Items: []op.ObservedRecord{
			{Message: &op.Item{Content: state.Pending[0]}, Tools: state.Tools, Settings: &state.Settings},
			{Message: &op.Item{Content: op.AnsweredAsk{AskID: 9, MessageID: id, Form: op.AskForm{Questions: []op.AskQuestion{{Question: private}}}}}},
		},
	})
	if err != nil || !bytes.Contains(history, []byte(`"ask_id":"9"`)) {
		t.Fatalf("missing answer identifier: %v", err)
	}
	for _, data := range [][]byte{status, config, history} {
		var header struct {
			Revision int64 `json:"revert_clock"`
		}
		if json.Unmarshal(data, &header) != nil || header.Revision != 2 || bytes.Contains(data, []byte(private)) || bytes.ContainsRune(data, '\n') {
			t.Fatal("terminal result leaked private data, lost its revision or was not compact JSON")
		}
	}
}

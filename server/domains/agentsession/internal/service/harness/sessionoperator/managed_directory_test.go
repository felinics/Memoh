package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type directoryFixture struct {
	svc                    *Operator
	turns                  *store.TurnStore
	ctx                    context.Context
	caller                 op.ManagedAskCaller
	self, sibling, foreign uuid.UUID
	foreignOwner           uuid.UUID
	wakes                  int
}

func TestSessionDirectoryReceiptDescribesResultingState(t *testing.T) {
	t.Parallel()
	id := uuid.NewV7()
	prefix := `{"conversation_id":"` + id.String() + `",`
	for path, want := range map[string]string{
		managedRename:    prefix + `"name":"Notes"}`,
		managedArchive:   prefix + `"archived":true}`,
		managedUnarchive: prefix + `"archived":false}`,
	} {
		got, err := managedDirectoryReceipt(id, path, "Notes")
		if err != nil || string(got) != want {
			t.Fatalf("%s receipt: %s, %v", path, got, err)
		}
	}
}

func TestManagedAgentListReportsArchiveTime(t *testing.T) {
	t.Parallel()
	archived := time.Date(2026, 12, 29, 10, 11, 12, 345000000, time.UTC)
	got, err := marshalManagedAgents(op.ConversationPage{Items: []op.ConversationSummary{
		{ConversationID: uuid.NewV7().String(), ArchivedAt: &archived},
		{ConversationID: uuid.NewV7().String()},
	}})
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err != nil || json.Unmarshal(got, &page) != nil || len(page.Items) != 2 {
		t.Fatalf("agent list: %s, %v", got, err)
	}
	if page.Items[0]["archived_at"] != archived.Format(time.RFC3339Nano) {
		t.Fatalf("missing archive time: %s", got)
	}
	if _, ok := page.Items[1]["archived_at"]; ok {
		t.Fatalf("active session has archive time: %s", got)
	}
}

func TestSessionDirectoryNeedsTheExecutionCredential(t *testing.T) {
	t.Parallel()
	exec := workspace.NewExecutionID()
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: exec.String()}
	tool := authctxtest.Machine(exec.UUID(), caller.TenantID, authctx.CredentialMachine, workspace.PermTool)
	tool.CredentialID = "tool:" + caller.ExecutionID
	provider, other := tool, tool
	provider.Permissions = []authctx.Permission{public.PermProvidersWrite}
	other.CredentialID = "tool:" + workspace.NewExecutionID().String()
	var svc *Operator
	for _, path := range []string{managedRename, managedArchive, managedUnarchive} {
		if !managedToolCredential(authctx.WithContext(t.Context(), tool), caller, path) {
			t.Fatalf("%s rejected the execution credential", path)
		}
		for name, ctx := range map[string]context.Context{
			"no credential":     t.Context(),
			"customer":          customerContext(t.Context(), caller.TenantID, caller.ActorID),
			"provider grant":    authctx.WithContext(t.Context(), provider),
			"another execution": authctx.WithContext(t.Context(), other),
		} {
			out, err := svc.ManagedCommand(ctx, caller, op.ManagedRequest{Path: path, Name: "Notes"})
			_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
			if len(out) != 0 {
				t.Fatalf("%s returned a receipt for %s", path, name)
			}
		}
	}
}

func newDirectoryFixture(t *testing.T) *directoryFixture {
	t.Helper()
	pool := conversationPool(t)
	exec := workspace.NewExecutionID()
	f := &directoryFixture{
		turns: store.NewTurnStore(redistest.Connect(t).NewClient(t)),
		caller: op.ManagedAskCaller{
			TenantID: uuid.NewV7(), ActorID: uuid.NewV7(),
			ExecutionID: exec.String(), WorkspaceID: workspace.NewWorkspaceID().String(),
		},
		self: uuid.NewV7(), sibling: uuid.NewV7(), foreign: uuid.NewV7(), foreignOwner: uuid.NewV7(),
	}
	f.svc = New(pool, store.New(), f.turns, func(context.Context, domain.WakeupRequest) error {
		f.wakes++
		return nil
	}, nil).WithCursorSealer(scheduleTestSealer(t))
	selfID := f.sessionID(t, f.caller.ActorID, f.self)
	f.caller.SessionID = selfID.String()
	tool := authctxtest.Machine(exec.UUID(), f.caller.TenantID, authctx.CredentialMachine, workspace.PermTool)
	tool.CredentialID = "tool:" + f.caller.ExecutionID
	f.ctx = authctx.WithContext(t.Context(), tool)
	err := pool.WithinTenantTx(f.ctx, f.caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		if err := seedManagedAsks(ctx, tx, f.caller, selfID, f.self, op.ManagedAskRequest{
			MessageID: uuid.NewV7().String(), Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Continue?"}}},
		}); err != nil {
			return err
		}
		settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "model"}
		for conversation, owner := range map[uuid.UUID]uuid.UUID{f.sibling: f.caller.ActorID, f.foreign: f.foreignOwner} {
			if _, _, err := store.New().WithLease(uuid.NewV7().String()).CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
				ID: f.sessionID(t, owner, conversation), TenantID: f.caller.TenantID, ActorID: &owner, ConversationID: &conversation,
			}, []store.CommitInput{{Payload: settings}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *directoryFixture) sessionID(t *testing.T, owner, conversation uuid.UUID) public.SessionID {
	t.Helper()
	id, err := turncontrol.SessionID(f.caller.TenantID, owner, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *directoryFixture) run(t *testing.T, req op.ManagedRequest, want string) {
	t.Helper()
	got, err := f.svc.ManagedCommand(f.ctx, f.caller, req)
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %s, %v; want %s", req.Path, got, err, want)
	}
}

func (f *directoryFixture) refuse(t *testing.T, req op.ManagedRequest) error {
	t.Helper()
	out, err := f.svc.ManagedCommand(f.ctx, f.caller, req)
	if err == nil || len(out) != 0 {
		t.Fatalf("%s returned %s", req.Path, out)
	}
	return err
}

func (f *directoryFixture) requireEntry(t *testing.T, owner, conversation uuid.UUID, title string, archived bool) store.OwnedConversation {
	t.Helper()
	var rows []store.OwnedConversation
	err := db.WithinTenantReadOpts(f.ctx, f.svc.pool, f.caller.TenantID, nil, func(ctx context.Context, r db.Reader) error {
		var readErr error
		rows, readErr = f.svc.store.ListOwnedConversationsFiltered(ctx, r, f.caller.TenantID, owner, nil, false, 10, true)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ConversationID == conversation {
			if row.Title != title || (row.ArchivedAt != nil) != archived {
				t.Fatalf("stored title %q, archived at %v; want %q, %t", row.Title, row.ArchivedAt, title, archived)
			}
			return row
		}
	}
	t.Fatal("conversation is missing from its owner's directory")
	return store.OwnedConversation{}
}

func (f *directoryFixture) session(t *testing.T, id public.SessionID) domain.Session {
	t.Helper()
	var session domain.Session
	err := db.WithinTenantReadOpts(f.ctx, f.svc.pool, f.caller.TenantID, nil, func(ctx context.Context, r db.Reader) error {
		var readErr error
		session, readErr = f.svc.store.GetSession(ctx, r, f.caller.TenantID, id)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func TestSessionDirectoryTargetsOwnedSessions(t *testing.T) {
	t.Parallel()
	f := newDirectoryFixture(t)
	target := f.sibling.String()
	receipt := func(state string) string { return `{"conversation_id":"` + target + `",` + state + `}` }

	// A repeat succeeds without moving the session in its owner's directory.
	for _, step := range []struct {
		req      op.ManagedRequest
		receipt  string
		archived bool
	}{
		{op.ManagedRequest{Path: managedRename, Target: target, Name: "  Release notes  "}, receipt(`"name":"Release notes"`), false},
		{op.ManagedRequest{Path: managedArchive, Target: target}, receipt(`"archived":true`), true},
		{op.ManagedRequest{Path: managedUnarchive, Target: target}, receipt(`"archived":false`), false},
	} {
		f.run(t, step.req, step.receipt)
		first := f.requireEntry(t, f.caller.ActorID, f.sibling, "Release notes", step.archived)
		f.run(t, step.req, step.receipt)
		if again := f.requireEntry(t, f.caller.ActorID, f.sibling, "Release notes", step.archived); !reflect.DeepEqual(again, first) {
			t.Fatalf("repeated %s changed the entry: %+v; want %+v", step.req.Path, again, first)
		}
	}
	err := f.refuse(t, op.ManagedRequest{Path: managedRename, Target: target, Name: strings.Repeat("x", 201)})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	f.requireEntry(t, f.caller.ActorID, f.sibling, "Release notes", false)

	for _, path := range []string{managedRename, managedArchive, managedUnarchive} {
		for _, id := range []uuid.UUID{f.foreign, uuid.NewV7()} {
			got := f.refuse(t, op.ManagedRequest{Path: path, Target: id.String(), Name: "taken"})
			_ = apperrtest.RequireError(t, got, apperr.KindPermissionDenied, authctx.CodeForbidden)
			if want := f.refuse(t, op.ManagedRequest{Path: managedRead, Target: id.String()}); got.Error() != want.Error() {
				t.Fatalf("%s distinguishes an inaccessible session: %v; want %v", path, got, want)
			}
		}
	}
	f.requireEntry(t, f.foreignOwner, f.foreign, "", false)
	if f.wakes != 0 {
		t.Fatalf("directory writes woke the worker %d times", f.wakes)
	}
}

func TestSessionDirectoryLeavesTheOpenTurnRunning(t *testing.T) {
	t.Parallel()
	f := newDirectoryFixture(t)
	id := f.sessionID(t, f.caller.ActorID, f.self)
	key := store.TurnKey{TenantID: f.caller.TenantID, SessionID: id}
	queued := op.ManagedRequest{Path: managedCommit, MessageID: uuid.NewV7().String(), Message: "queued"}
	if _, err := f.svc.ManagedCommand(f.ctx, f.caller, queued); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := f.turns.Acquire(f.ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	err = f.svc.pool.WithinTenantTx(f.ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, beginErr := store.New().WithLease(lease.Token).BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: id})
		return beginErr
	})
	if err != nil {
		t.Fatal(err)
	}
	before, wakes := f.session(t, id), f.wakes
	queue, err := f.turns.Inspect(f.ctx, key)
	if err != nil || !before.TurnOpen || len(queue.Pending) != 1 {
		t.Fatalf("expected an open turn with one queued control: open=%t, %+v, %v", before.TurnOpen, queue, err)
	}

	prefix := `{"conversation_id":"` + f.self.String() + `",`
	f.run(t, op.ManagedRequest{Path: managedRename, Name: "Current"}, prefix+`"name":"Current"}`)
	f.run(t, op.ManagedRequest{Path: managedArchive}, prefix+`"archived":true}`)
	f.requireEntry(t, f.caller.ActorID, f.self, "Current", true)
	f.run(t, op.ManagedRequest{Path: managedArchive, Target: f.self.String()}, prefix+`"archived":true}`)
	f.run(t, op.ManagedRequest{Path: managedUnarchive}, prefix+`"archived":false}`)
	f.requireEntry(t, f.caller.ActorID, f.self, "Current", false)

	after := f.session(t, id)
	before.Title, before.UpdatedAt = "Current", after.UpdatedAt
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("directory writes changed the session: %+v; want %+v", after, before)
	}
	if err = f.turns.Verify(f.ctx, lease); err != nil {
		t.Fatalf("directory writes disturbed the lease: %v", err)
	}
	current, err := f.turns.Inspect(f.ctx, key)
	if err != nil || !reflect.DeepEqual(current, queue) || f.wakes != wakes {
		t.Fatalf("directory writes changed the queue: %+v, %v, wakes=%d", current, err, f.wakes)
	}
}

func TestSessionDirectoryArchiveRequiresNoSchedules(t *testing.T) {
	t.Parallel()
	f := newDirectoryFixture(t)
	target := f.sibling.String()
	created, err := f.svc.ManagedCommand(f.ctx, f.caller, op.ManagedRequest{
		Path: managedScheduleCreate, Target: target, MessageID: uuid.NewV7().String(),
		Description: "reminder", Message: "check", DelaySeconds: new(int64(3600)),
	})
	var item managedScheduleItem
	if err != nil || json.Unmarshal(created, &item) != nil {
		t.Fatalf("create schedule: %s, %v", created, err)
	}
	err = f.refuse(t, op.ManagedRequest{Path: managedArchive, Target: target})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeScheduleArchiveConflict)
	f.requireEntry(t, f.caller.ActorID, f.sibling, "", false)
	if _, err = f.svc.ManagedCommand(f.ctx, f.caller, op.ManagedRequest{
		Path: managedScheduleDelete, Target: target, ScheduleID: item.ScheduleID, MessageID: uuid.NewV7().String(),
	}); err != nil {
		t.Fatal(err)
	}
	f.run(t, op.ManagedRequest{Path: managedArchive, Target: target}, `{"conversation_id":"`+target+`","archived":true}`)
	f.requireEntry(t, f.caller.ActorID, f.sibling, "", true)
}

func TestSessionDirectoryKeepsChildrenWithTheirParent(t *testing.T) {
	t.Parallel()
	f := newDirectoryFixture(t)
	conversation, exec := uuid.NewV7(), workspace.NewExecutionID()
	child := *f
	child.caller.ExecutionID = exec.String()
	child.caller.SessionID = f.sessionID(t, f.caller.ActorID, conversation).String()
	tool := authctxtest.Machine(exec.UUID(), f.caller.TenantID, authctx.CredentialMachine, workspace.PermTool)
	tool.CredentialID = "tool:" + exec.String()
	child.ctx = authctx.WithContext(t.Context(), tool)
	parentID, childID := f.sessionID(t, f.caller.ActorID, f.self), f.sessionID(t, f.caller.ActorID, conversation)
	st := store.New().WithLease(uuid.NewV7().String())
	err := f.svc.pool.WithinTenantTx(f.ctx, f.caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		if _, err := st.CreateSubagentSession(ctx, tx, store.CreateSubagentSessionParams{
			TenantID: f.caller.TenantID, ActorID: f.caller.ActorID, ParentSessionID: parentID, RootSessionID: parentID,
			ChildSessionID: childID, ChildConversation: conversation, ChildName: "worker", SourceEventID: "settings",
			Settings: domain.LlmSettingsSnapshotPayload{
				ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "model",
				Cwd: &domain.WorkspaceCwd{EnvironmentID: f.caller.WorkspaceID, Path: "."},
			},
		}); err != nil {
			return err
		}
		open, err := st.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: f.caller.TenantID, SessionID: childID})
		if err != nil {
			return err
		}
		start := domain.PendingToolCall{
			InstanceID: domain.NewToolInstanceID(), CallID: "start", Name: "spawn_script",
			Kind: domain.PendingCallKindStartExecution, Arguments: []byte(`{"script":"pwd","yield_time_ms":0}`),
		}
		if _, err = st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: f.caller.TenantID, SessionID: childID, Fence: open.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{start}}}},
		}); err != nil {
			return err
		}
		bound := start
		bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = f.caller.WorkspaceID, exec.String(), domain.NewToolInstanceID()
		_, err = st.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: f.caller.TenantID, SessionID: childID, Fence: open.Fence(), ExpectedCall: start, NewCall: bound,
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	target := conversation.String()
	f.run(t, op.ManagedRequest{Path: managedRename, Target: target, Name: "  Reviewer  "}, `{"conversation_id":"`+target+`","name":"Reviewer"}`)
	err = f.refuse(t, op.ManagedRequest{Path: managedRename, Target: target, Name: "two\nlines"})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	customer := customerContext(t.Context(), f.caller.TenantID, f.caller.ActorID)
	err = f.svc.RenameConversation(customer, f.caller.TenantID, f.caller.ActorID, target, "two\rlines")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	if got := f.session(t, childID).Title; got != "Reviewer" {
		t.Fatalf("child name = %q", got)
	}
	for _, caller := range []*directoryFixture{f, &child} {
		err = caller.refuse(t, op.ManagedRequest{Path: managedArchive, Target: target})
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeInvalidInput)
	}
	for _, path := range []string{managedRename, managedArchive, managedUnarchive} {
		err = child.refuse(t, op.ManagedRequest{Path: path, Target: f.self.String(), Name: "taken"})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	f.requireEntry(t, f.caller.ActorID, f.self, "", false)
	child.requireDeletedOriginDenied(t, st, f.self, managedRename, managedArchive, managedUnarchive, managedSubmit)
	f.requireEntry(t, f.caller.ActorID, f.self, "", false)
}

func TestSessionDirectoryRejectsDeletedRootOrigin(t *testing.T) {
	t.Parallel()
	f := newDirectoryFixture(t)
	f.requireDeletedOriginDenied(t, f.svc.store, f.sibling, managedRename, managedArchive, managedUnarchive)
	f.requireEntry(t, f.caller.ActorID, f.sibling, "", false)
}

func (f *directoryFixture) requireDeletedOriginDenied(t *testing.T, st *store.Store, targetID uuid.UUID, paths ...string) {
	t.Helper()
	origin, err := f.svc.readManagedAsk(f.ctx, f.caller, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	target, err := f.svc.readOwnedManagedSession(f.ctx, f.caller, targetID.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Commit a concurrent deletion between resolving the managed views and dispatch.
	tenant := f.caller.TenantID
	err = f.svc.pool.WithinTenantTx(f.ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		if origin.session.TurnOpen {
			if _, stopErr := st.StopTurn(ctx, tx, store.StopTurnParams{
				TenantID: tenant, SessionID: origin.session.ID, Fence: origin.session.Fence(),
			}); stopErr != nil {
				return stopErr
			}
		}
		return st.DeleteIdleOwnedConversation(ctx, tx, tenant, f.caller.ActorID, origin.conversation, origin.session.ID)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		req := op.ManagedRequest{Path: path, Target: targetID.String(), Name: "taken"}
		out, err := f.svc.dispatchManaged(f.ctx, f.caller, origin, target, req)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
		if len(out) != 0 {
			t.Fatalf("%s returned a receipt after the origin was deleted: %s", path, out)
		}
	}
}

package registry

import (
	"context"
	"strings"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
)

type fakeExecutionReader struct {
	calls  int
	cursor string
	items  []domain.ExecutionSummary
	next   string
}

type allowAccessTx struct {
	*dbtest.FakeTransactor
	calls int
}

func (a *allowAccessTx) WithinTenantTx(context.Context, uuid.UUID, *db.TxOptions, func(context.Context, db.Tx) error) error {
	a.calls++
	return nil
}

func (f *fakeExecutionReader) Enabled() bool { return true }

func (f *fakeExecutionReader) GetSummary(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID) (domain.ExecutionSummary, bool, error) {
	return domain.ExecutionSummary{}, false, nil
}

func (f *fakeExecutionReader) ListSummaries(_ context.Context, _ uuid.UUID, _ public.WorkspaceID, _ int, cursor string) ([]domain.ExecutionSummary, string, error) {
	f.calls++
	f.cursor = cursor
	return f.items, f.next, nil
}

func TestExecutionHistoryRequiresWorkspaceScopeBeforeLookup(t *testing.T) {
	t.Parallel()
	workspace, id := public.NewWorkspaceID(), domain.NewExecutionID().String()
	user, tenant := uuid.NewV7(), uuid.NewV7()
	reader := authctxtest.Customer(user, tenant, public.PermUse)
	suspended := reader
	suspended.TenantSuspended = true
	for _, tc := range []struct {
		ac      authctx.AuthContext
		enabled bool
		code    string
	}{
		{reader, false, public.CodeFeatureBlocked},
		{suspended, true, authctx.CodeForbidden},
		{authctxtest.Customer(user, tenant, public.PermConnect), true, authctx.CodeForbidden},
		{authctxtest.Machine(user, tenant, authctx.CredentialMachine, public.PermUse), true, authctx.CodeForbidden},
		{authctxtest.Machine(user, tenant, authctx.CredentialPAT, public.PermUse), true, authctx.CodeForbidden},
		{authctxtest.Machine(user, tenant, authctx.CredentialTenantAPIKey, public.PermUse), true, authctx.CodeForbidden},
	} {
		svc := executionReaderService(tc.enabled)
		ctx := authctx.WithContext(t.Context(), tc.ac)
		_, err := svc.GetExecution(ctx, workspace, id)
		_ = apperrtest.RequireCode(t, err, tc.code)
		_, err = svc.ListExecutions(ctx, workspace, 1, "invalid")
		_ = apperrtest.RequireCode(t, err, tc.code)
	}
	ctx := authctx.WithContext(t.Context(), reader)
	svc := executionReaderService(true)
	_, err := svc.GetExecution(ctx, workspace, strings.Replace(id, "exec", "trm", 1))
	_ = apperrtest.RequireViolation(t, err, "execution_id", apperr.ViolationInvalidSyntax)
	_, err = svc.ListExecutions(ctx, workspace, -1, "")
	_ = apperrtest.RequireCode(t, err, pagination.CodeInvalidPageSize)
}

func TestExecutionCursorIsScopedToCallerAndWorkspace(t *testing.T) {
	t.Parallel()
	sealer := paginationtest.NewSealer()
	workspace := public.NewWorkspaceID()
	tenant := uuid.NewV7()
	ac := authctxtest.Machine(uuid.NewV7(), tenant, authctx.CredentialPAT, public.PermUse)
	ac.CredentialID = iampub.NewPersonalAccessTokenID().String()
	actor := authctx.ResolveTenantAuditActor(authctx.WithContext(t.Context(), ac), ac.ActorID)
	raw := "00000000000001234567:" + domain.NewExecutionID().String()
	scope, err := executionListScope(tenant, actor, workspace)
	if err != nil {
		t.Fatalf("executionListScope: %v", err)
	}
	cur := pagination.StringKeyCursor(raw)
	cur.Dir = pagination.DirectionForward
	token, err := sealer.Seal(cur, scope)
	if err != nil || token == "" {
		t.Fatalf("Seal = (%q, %v)", token, err)
	}
	opened, err := sealer.Open(token, scope)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, err := pagination.ExtractStringKey(opened)
	if err != nil || got != raw {
		t.Fatalf("ExtractStringKey = (%q, %v), want %q", got, err, raw)
	}
	otherActor := actor
	otherActor.ActorID = uuid.NewV7()
	otherType := actor
	otherType.ActorType = string(authctx.PlaneCustomer)
	otherKind := actor
	otherKind.CredentialKind = authctx.CredentialSession
	for name, change := range map[string]func() (pagination.Scope, error){
		"different actor":           func() (pagination.Scope, error) { return executionListScope(tenant, otherActor, workspace) },
		"different actor type":      func() (pagination.Scope, error) { return executionListScope(tenant, otherType, workspace) },
		"different credential kind": func() (pagination.Scope, error) { return executionListScope(tenant, otherKind, workspace) },
		"different tenant":          func() (pagination.Scope, error) { return executionListScope(uuid.NewV7(), actor, workspace) },
		"different workspace":       func() (pagination.Scope, error) { return executionListScope(tenant, actor, public.NewWorkspaceID()) },
		"different sort direction": func() (pagination.Scope, error) {
			filter := pagination.NewFilterHasher().
				UUID("workspace", new(workspace.UUID())).
				UUID("actor", &actor.ActorID).
				String("actor_type", actor.ActorType).
				String("credential_kind", string(actor.CredentialKind)).
				Hex()
			return pagination.BindScope("/memoh.workspace.v1.ExecutionService/ListExecutions", pagination.PrincipalTenant(tenant), "created_at,id", pagination.SortAsc, filter)
		},
	} {
		otherScope, scopeErr := change()
		if scopeErr != nil {
			t.Fatalf("%s: scope error = %v", name, scopeErr)
		}
		if _, err = sealer.Open(token, otherScope); err == nil {
			t.Fatalf("%s: cursor crossed scope boundary", name)
		}
	}
}

func TestListExecutionsPaginationUsesSharedSealer(t *testing.T) {
	t.Parallel()
	workspace := public.NewWorkspaceID()
	tenant, user := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(user, tenant, public.PermUse)
	ctx := authctx.WithContext(t.Context(), ac)
	actor := authctx.ResolveTenantAuditActor(ctx, ac.ActorID)
	raw := "00000000000001234567:" + domain.NewExecutionID().String()
	reader := &fakeExecutionReader{
		items: []domain.ExecutionSummary{{ID: domain.NewExecutionID().String(), WorkspaceID: workspace}},
		next:  raw,
	}
	svc := executionReaderService(true)
	tx := &allowAccessTx{FakeTransactor: dbtest.NewFakeTransactor()}
	svc.Store, svc.Tx = store.New(), tx
	svc.executions = reader

	page1, err := svc.ListExecutions(ctx, workspace, 10, "")
	if err != nil || page1.NextPageToken == "" || reader.calls != 1 || reader.cursor != "" || tx.calls != 2 {
		t.Fatalf("page1 = (%+v, %v), calls=%d cursor=%q txCalls=%d", page1, err, reader.calls, reader.cursor, tx.calls)
	}
	reader.next = ""
	page2, err := svc.ListExecutions(ctx, workspace, 10, page1.NextPageToken)
	if err != nil || page2.NextPageToken != "" || reader.calls != 2 || reader.cursor != raw || tx.calls != 4 {
		t.Fatalf("page2 = (%+v, %v), calls=%d cursor=%q txCalls=%d, want %q", page2, err, reader.calls, reader.cursor, tx.calls, raw)
	}

	scope, err := executionListScope(tenant, actor, workspace)
	if err != nil {
		t.Fatalf("executionListScope: %v", err)
	}
	backward := pagination.StringKeyCursor(raw)
	backward.Dir = pagination.DirectionBackward
	badDirToken, err := svc.cursorSealer.Seal(backward, scope)
	if err != nil {
		t.Fatalf("Seal backward: %v", err)
	}
	withPrimary := pagination.Cursor{Dir: pagination.DirectionForward, Int: new(int64(1)), StringKey: raw}
	badShapeToken, err := svc.cursorSealer.Seal(withPrimary, scope)
	if err != nil {
		t.Fatalf("Seal primary+string: %v", err)
	}
	for name, bad := range map[string]string{
		"backward direction":     badDirToken,
		"unexpected primary key": badShapeToken,
		"malformed token":        "invalid",
	} {
		before, beforeTx := reader.calls, tx.calls
		_, err = svc.ListExecutions(ctx, workspace, 10, bad)
		_ = apperrtest.RequireCode(t, err, pagination.CodeInvalidPageToken)
		if reader.calls != before || tx.calls != beforeTx {
			t.Fatalf("%s: rejected token queried store (reader=%d->%d tx=%d->%d)", name, before, reader.calls, beforeTx, tx.calls)
		}
	}

	noSealer := executionReaderService(true)
	noSealerTx := &allowAccessTx{FakeTransactor: dbtest.NewFakeTransactor()}
	noSealer.Store, noSealer.Tx = store.New(), noSealerTx
	noSealer.executions = reader
	noSealer.cursorSealer = nil
	before := reader.calls
	if _, err = noSealer.ListExecutions(ctx, workspace, 10, ""); err == nil || reader.calls != before || noSealerTx.calls != 0 {
		t.Fatalf("nil sealer allowed listing: err=%v calls=%d->%d txCalls=%d", err, before, reader.calls, noSealerTx.calls)
	}
}

func executionReaderService(enabled bool) *Service {
	base := shared.New(shared.Deps{Flags: flags.NewStore(nil, []flags.ReleaseRule{{
		Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: enabled, RolloutBasisPt: flags.MaxRolloutBasisPoints,
	}})})
	return New(Dependencies{Base: base, CursorSealer: paginationtest.NewSealer()})
}

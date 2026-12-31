package integration_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestIssuedCredentialAuthenticatesAsItsWorkspaceCredential(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	if !f.devices.Matches(w.token) {
		t.Fatalf("token has an unexpected prefix")
	}
	ac, err := f.devices.Authenticate(t.Context(), w.token)
	if err != nil {
		t.Fatalf("authenticate LINK: %v", err)
	}
	if ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine || ac.IsUserPrincipal() || ac.TenantID != tenantID ||
		ac.ActorID != w.credentialID.UUID() || ac.CredentialID != w.credentialID.String() {
		t.Fatalf("unexpected principal: %+v", ac)
	}
	if len(ac.Permissions) != 1 || ac.Permissions[0] != public.PermConnect {
		t.Fatalf("permissions = %v, want only %s", ac.Permissions, public.PermConnect)
	}
	stored, err := f.svc.GetNativeBinding(w.device.ctx, tenantID, w.ID)
	if err != nil || stored.CredentialID != w.credentialID || !stored.BoundToCallerSession || ac.SessionID != w.device.input.NativeSessionID.String() {
		t.Fatalf("GetNativeBinding = (%+v, %v)", stored, err)
	}
}

func TestCredentialAuthenticationRejections(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	mint := func(prefix string) string {
		token, _, _, err := crypto.GenerateStructuredToken(prefix, 0)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	suspendedAt := time.Now()
	active := iampub.Tenant{Status: iampub.TenantActive}
	for _, tc := range []struct {
		name     string
		token    string
		tenant   iampub.Tenant
		readErr  error
		wantCode string
	}{
		{name: "unknown token", token: mint("mc_wk_test"), tenant: active, wantCode: authctx.CodeInvalidToken},
		{name: "another environment", token: mint("mc_wk_live"), tenant: active, wantCode: authctx.CodeInvalidToken},
		{name: "another credential type", token: mint("mc_tk_test"), tenant: active, wantCode: authctx.CodeInvalidToken},
		{name: "damaged checksum", token: w.token[:len(w.token)-1] + "!", tenant: active, wantCode: authctx.CodeInvalidToken},
		{name: "empty", tenant: active, wantCode: authctx.CodeInvalidToken},
		{name: "suspended tenant", token: w.token, tenant: iampub.Tenant{Status: iampub.TenantActive, SuspendedAt: &suspendedAt}, wantCode: authctx.CodeInvalidToken},
		{name: "tenant pending deletion", token: w.token, tenant: iampub.Tenant{Status: iampub.TenantPendingDeletion}, wantCode: authctx.CodeInvalidToken},
		{name: "tenant lookup failure", token: w.token, readErr: apperr.New(apperr.KindDependency, public.CodeStoreFailed, "unavailable"), wantCode: public.CodeStoreFailed},
	} {
		f.tenants.tenant, f.tenants.err = tc.tenant, tc.readErr
		ac, err := f.devices.Authenticate(t.Context(), tc.token)
		if err == nil || ac.TenantID != uuid.Nil() {
			t.Fatalf("%s: authenticate LINK = (%+v, %v)", tc.name, ac, err)
		}
		_ = apperrtest.RequireCode(t, err, tc.wantCode)
	}
}

func TestAWorkspaceHasOneActiveCredential(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	other := f.devices.approve(t, tenantID, uuid.NewV7())
	_, err := f.svc.BindNativeSession(other.ctx, other.target(w.ID, w.OwnerScope, 0))
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	f.revoke(t, tenantID, w)
	info, err := f.svc.GetNativeBinding(other.ctx, tenantID, w.ID)
	if err != nil || !info.CredentialID.IsZero() || info.AccessRevision != 0 || info.OwnerScope != w.OwnerScope {
		t.Fatal(info, err)
	}
	reissued := f.devices.bind(t, f.svc.credentialService, other, w.ID)
	if _, authErr := f.devices.Authenticate(t.Context(), reissued.token); authErr != nil {
		t.Fatalf("authenticate the new credential: %v", authErr)
	}
	_, err = f.devices.Authenticate(t.Context(), w.token)
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeCredentialRevoked)
}

func TestCredentialsAreIsolatedBetweenTenants(t *testing.T) {
	t.Parallel()
	f, tenantID, otherTenant := newFixture(t), uuid.NewV7(), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	other := f.devices.approve(t, otherTenant, uuid.NewV7())
	_, err := f.svc.BindNativeSession(other.ctx, other.target(w.ID, w.OwnerScope, 0))
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = f.svc.RevokeNativeBinding(other.ctx, otherTenant, w.ID, w.credentialID)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(f.closed.ids) != 0 {
		t.Fatalf("another tenant closed connections: %v", f.closed.ids)
	}
	if _, authErr := f.devices.Authenticate(t.Context(), w.token); authErr != nil {
		t.Fatalf("credential stopped working: %v", authErr)
	}
	err = f.pools.App.WithinTenantRead(t.Context(), otherTenant, func(ctx context.Context, r db.Reader) error {
		_, findErr := f.store.GetCredential(ctx, r, otherTenant, w.credentialID)
		return findErr
	})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

func TestRevocationClosesAccessWithoutManufacturingAnExit(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w, other := f.createWorkspace(t, tenantID), f.createWorkspace(t, tenantID)
	running := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	finished := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	unrelated := f.launchExecution(t, tenantID, other.ID, domain.NewExecutionID())
	exit := domain.ExecutionResult{Result: domain.ResultExit}
	if _, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: tenantID, CredentialID: w.credentialID, ExecutionID: finished.ID, BootSequence: finished.BootSequence,
		Result: exit,
	}); err != nil {
		t.Fatalf("RecordExit: %v", err)
	}

	first := f.revoke(t, tenantID, w)
	if first.RevokedAt == nil {
		t.Fatal("revoked credential has no revocation time")
	}
	_, stale := f.svc.RevokeNativeBinding(w.device.ctx, tenantID, w.ID, w.credentialID)
	_ = apperrtest.RequireCode(t, stale, public.CodeConflict)
	if again := f.bindingRow(t, tenantID, w.credentialID); !again.RevokedAt.Equal(*first.RevokedAt) {
		t.Fatalf("second revocation changed the time: %v, want %v", again.RevokedAt, first.RevokedAt)
	}
	if len(f.closed.ids) != 1 || f.closed.ids[0] != w.credentialID {
		t.Fatalf("closed credentials = %v, want %s once", f.closed.ids, w.credentialID)
	}

	for _, id := range []domain.ExecutionID{running.ID, finished.ID} {
		_, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{
			TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, ExecutionID: id, BootSequence: f.daemon.bootSequence,
			Result: exit,
		})
		_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	}
	if got := f.storedExecution(t, tenantID, w.ID, running.ID); got.Result != nil {
		t.Fatalf("execution = %+v, want no fabricated result after revocation", got)
	}
	if got := f.storedExecution(t, tenantID, w.ID, finished.ID).Result; got == nil || got.Result != domain.ResultExit {
		t.Fatalf("execution result = %+v, want exit", got)
	}
	if got := f.storedExecution(t, tenantID, other.ID, unrelated.ID).Result; got != nil {
		t.Fatalf("execution in another workspace acquired a result: %+v", got)
	}
	if got := f.resultNotices()[running.ID.String()]; got != 0 {
		t.Fatalf("revocation emitted exits: %v", got)
	}
	var notices int
	for _, event := range f.events.Events {
		if event.Type != public.EventAccessRevokedV1 {
			continue
		}
		notice, ok := event.Data.(public.AccessRevokedV1)
		if !ok || notice.TenantID != tenantID || notice.WorkspaceID != w.ID.UUID() || !notice.RevokedAt.Equal(*first.RevokedAt) || event.Subject != w.ID.String() {
			t.Fatalf("wrong access notice: %+v", event)
		}
		notices++
	}
	if notices != 1 {
		t.Fatalf("got %d revocation notices", notices)
	}

	_, err := f.svc.Launch(tenantMember(t.Context(), tenantID), process.LaunchInput{TenantID: tenantID, ExecutionID: domain.NewExecutionID(), WorkspaceID: w.ID, Script: "true"})
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRequired)
}

// TestAReissuedCredentialCannotReopenRevokedObservation covers a daemon that
// keeps its state directory and reports an old result with a new credential.
func TestAReissuedCredentialCannotReopenRevokedObservation(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	execution := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	f.revoke(t, tenantID, w)
	reissued := f.devices.bind(t, f.svc.credentialService, w.device, w.ID)
	_, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: tenantID, WorkspaceID: w.ID, CredentialID: reissued.credentialID, ExecutionID: execution.ID, BootSequence: execution.BootSequence, Result: domain.ExecutionResult{Result: domain.ResultExit},
	})
	if err == nil {
		t.Fatal("reissued credential recorded a result for an execution from the revoked credential")
	}
	stored := f.storedExecution(t, tenantID, w.ID, execution.ID)
	if stored.Result != nil || stored.CredentialID != w.credentialID {
		t.Fatalf("stored execution changed: %+v", stored)
	}
	if stored.Initiator != execution.Initiator || stored.InitiatorType != execution.InitiatorType {
		t.Fatal("a replacement daemon credential changed the original initiator")
	}
}

func TestRevocationRollsBackWhenAnEventCannotBePublished(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	execution := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	f.events.Err = errors.New("outbox unavailable")
	if _, err := f.svc.RevokeNativeBinding(w.device.ctx, tenantID, w.ID, w.credentialID); err == nil {
		t.Fatal("RevokeCredential succeeded with failed event publication")
	}
	if got := f.storedExecution(t, tenantID, w.ID, execution.ID); got.Result != nil {
		t.Fatalf("execution changed on rollback: %+v", got)
	}
	if _, err := f.devices.Authenticate(t.Context(), w.token); err != nil {
		t.Fatalf("credential revocation survived rollback: %v", err)
	}
}

func TestAllocateRequiresAnActiveCredentialBoundToTheWorkspace(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w, other := f.createWorkspace(t, tenantID), f.createWorkspace(t, tenantID)
	allocator := connection.New(f.svc.processService.Base, f.events)
	input := connection.AllocateInput{TenantID: tenantID, CredentialID: w.credentialID, WorkspaceID: other.ID, InstanceID: "instance"}
	_, err := allocator.Allocate(t.Context(), input)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeWorkspaceMismatch)
	f.revoke(t, tenantID, w)
	input.WorkspaceID = w.ID
	_, err = allocator.Allocate(t.Context(), input)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
}

// TestLaunchChecksTheCredentialOfTheRoute covers a route that still
// belongs to a revoked credential after another one was issued.
func TestLaunchChecksTheCredentialOfTheRoute(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	f.revoke(t, tenantID, w)
	f.devices.bind(t, f.svc.credentialService, w.device, w.ID)
	_, err := f.svc.Launch(tenantMember(t.Context(), tenantID), process.LaunchInput{TenantID: tenantID, ExecutionID: domain.NewExecutionID(), WorkspaceID: w.ID, Script: "true"})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeCredentialRequired)
	if len(f.daemon.spawns) != 0 {
		t.Fatalf("spawned over the connection of a revoked credential: %+v", f.daemon.spawns)
	}
}

// TestRevocationRacingWithResultsAndChecks verifies that racing revocation
// against RecordExit and LockCredential never produces duplicate exit notices
// or lets a revoked credential record a new result.
func TestRevocationRacingWithResultsAndChecks(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	ids := make([]domain.ExecutionID, 8)
	for i := range ids {
		ids[i] = f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID()).ID
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, id := range ids {
		wg.Go(func() {
			<-start
			_, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{
				TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, ExecutionID: id, BootSequence: f.daemon.bootSequence,
				Result: domain.ExecutionResult{Result: domain.ResultExit},
			})
			if err != nil {
				_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
			}
		})
		wg.Go(func() {
			<-start
			err := f.pools.App.WithinTenantTx(t.Context(), tenantID, nil, func(ctx context.Context, tx db.Tx) error {
				_, lockErr := f.store.LockCredential(ctx, tx, tenantID, w.credentialID)
				return lockErr
			})
			if err != nil {
				_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
			}
		})
	}
	wg.Go(func() {
		<-start
		if _, err := f.svc.RevokeNativeBinding(w.device.ctx, tenantID, w.ID, w.credentialID); err != nil {
			t.Errorf("RevokeCredential: %v", err)
		}
	})
	close(start)
	wg.Wait()

	published := f.resultNotices()
	for _, id := range ids {
		rec := f.storedExecution(t, tenantID, w.ID, id)
		exits := published[rec.ID.String()]
		if rec.Result == nil {
			if exits != 0 {
				t.Fatalf("unfinished process %s emitted %d exit notices", id, exits)
			}
			continue
		}
		if rec.Result.Result != domain.ResultExit || exits != 1 {
			t.Fatalf("process %s missing its unique exit: %+v %v", id, rec, exits)
		}
	}
	notices := 0
	for _, evt := range f.events.Events {
		if evt.Type == public.EventAccessRevokedV1 {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("access notices=%d, want 1", notices)
	}
}

// TestRevocationWaitsForTransactionsThatCheckedTheCredential pauses a
// transaction while it holds the credential lock.
func TestRevocationWaitsForTransactionsThatCheckedTheCredential(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	revoked := make(chan error, 1)
	revoke := func() {
		_, revokeErr := f.svc.RevokeNativeBinding(w.device.ctx, tenantID, w.ID, w.credentialID)
		revoked <- revokeErr
	}
	err := f.pools.App.WithinTenantTx(t.Context(), tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		if _, lockErr := f.store.LockCredential(ctx, tx, tenantID, w.credentialID); lockErr != nil {
			return lockErr
		}
		go revoke()
		select {
		case revokeErr := <-revoked:
			t.Errorf("revocation finished while the transaction was open: %v", revokeErr)
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transaction: %v", err)
	}
	if t.Failed() {
		return
	}
	if revokeErr := <-revoked; revokeErr != nil {
		t.Fatalf("RevokeCredential: %v", revokeErr)
	}
	_, err = f.devices.Authenticate(t.Context(), w.token)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
}

func (f fixture) revoke(t *testing.T, tenantID uuid.UUID, w workspaceFixture) domain.WorkspaceCredential {
	t.Helper()
	if _, err := f.svc.RevokeNativeBinding(w.device.ctx, tenantID, w.ID, w.credentialID); err != nil {
		t.Fatal(err)
	}
	return f.bindingRow(t, tenantID, w.credentialID)
}

func (f fixture) bindingRow(t *testing.T, tenant uuid.UUID, id domain.CredentialID) domain.WorkspaceCredential {
	t.Helper()
	var row domain.WorkspaceCredential
	if err := f.pools.App.WithinTenantRead(t.Context(), tenant, func(c context.Context, r db.Reader) error {
		var e error
		row, e = f.store.GetCredential(c, r, tenant, id)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	return row
}

func (f fixture) resultNotices() map[string]int {
	out := make(map[string]int)
	for _, evt := range f.events.Events {
		if payload, ok := evt.Data.(public.ProcessResultAvailableV1); ok {
			out[payload.ExecutionID]++
		}
	}
	return out
}

func TestMemberDeparturePreservesExecutionButRevokesBinding(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	current := p.bindingRow(t, p.tenantID, p.credentialID)
	issuer := p.device.ctx
	ws, err := p.svc.Open(issuer, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	proc, err := ws.Command("once").Spawn(issuer)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Detach()
	id := p.daemon.spawns[0].ExecutionID
	before := p.storedExecution(t, p.tenantID, id)
	p.events.Reset()
	p.tenants.removeMember(p.tenantID, current.CreatedBy)
	_, err = p.svc.GetNativeBinding(issuer, p.tenantID, p.ID)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = p.svc.RevokeNativeBinding(issuer, p.tenantID, p.ID, p.credentialID)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, proc.Kill(issuer), authctx.CodeForbidden)
	if got := p.storedExecution(t, p.tenantID, id); got != before || got.Initiator != current.CreatedBy || len(p.closed.ids) != 0 || p.events.Len() != 0 || len(p.daemon.kills) != 0 {
		t.Fatal("member departure interrupted the shared execution")
	}
	p.changeMembership(t, p.tenantID, current.CreatedBy, "")
	if got := p.storedExecution(t, p.tenantID, id); got.Result != nil || p.events.Len() != 1 || len(p.closed.ids) != 1 {
		t.Fatal("explicit revocation did not close access without fabricating an exit")
	}
	_, err = p.devices.Authenticate(t.Context(), p.token)
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
}

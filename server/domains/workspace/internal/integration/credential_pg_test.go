package integration_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

func TestIssuedCredentialAuthenticatesAsItsWorkspaceCredential(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	if !strings.HasPrefix(w.token, "mc_wk_test_") {
		t.Fatalf("token has an unexpected prefix")
	}
	ac, err := f.svc.AuthenticateCredential(t.Context(), w.token)
	if err != nil {
		t.Fatalf("AuthenticateCredential: %v", err)
	}
	if ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine || ac.IsUserPrincipal() || ac.TenantID != tenantID ||
		ac.ActorID != w.credentialID.UUID() || ac.CredentialID != w.credentialID.String() {
		t.Fatalf("unexpected principal: %+v", ac)
	}
	if len(ac.Permissions) != 1 || ac.Permissions[0] != public.PermConnect {
		t.Fatalf("permissions = %v, want only %s", ac.Permissions, public.PermConnect)
	}
	stored, err := f.svc.GetCredential(tenantMember(t.Context(), tenantID), credential.GetCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	if err != nil || stored.ID != w.credentialID || stored.TokenPrefix == w.token || !strings.HasPrefix(w.token, stored.TokenPrefix) {
		t.Fatalf("GetCredential = (%+v, %v)", stored, err)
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
		{name: "tenant lookup failure", token: w.token, readErr: errors.New("unavailable"), wantCode: public.CodeStoreFailed},
	} {
		f.tenants.tenant, f.tenants.err = tc.tenant, tc.readErr
		ac, err := f.svc.AuthenticateCredential(t.Context(), tc.token)
		if err == nil || ac.TenantID != uuid.Nil() {
			t.Fatalf("%s: AuthenticateCredential = (%+v, %v)", tc.name, ac, err)
		}
		_ = apperrtest.RequireCode(t, err, tc.wantCode)
	}
}

func TestAWorkspaceHasOneActiveCredential(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	issue := credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID}
	_, err := f.svc.IssueCredential(tenantMember(t.Context(), tenantID), issue)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	f.revoke(t, tenantID, w)
	_, err = f.svc.GetCredential(tenantMember(t.Context(), tenantID), credential.GetCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	reissued, err := f.svc.IssueCredential(tenantMember(t.Context(), tenantID), issue)
	if err != nil {
		t.Fatalf("IssueCredential after revocation: %v", err)
	}
	if _, authErr := f.svc.AuthenticateCredential(t.Context(), reissued.Token); authErr != nil {
		t.Fatalf("authenticate the new credential: %v", authErr)
	}
	_, err = f.svc.AuthenticateCredential(t.Context(), w.token)
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeCredentialRevoked)
}

func TestCredentialsAreIsolatedBetweenTenants(t *testing.T) {
	t.Parallel()
	f, tenantID, otherTenant := newFixture(t), uuid.NewV7(), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	_, err := f.svc.IssueCredential(tenantMember(t.Context(), otherTenant), credential.IssueCredentialInput{TenantID: otherTenant, WorkspaceID: w.ID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = f.svc.RevokeCredential(tenantMember(t.Context(), otherTenant), credential.RevokeCredentialInput{TenantID: otherTenant, CredentialID: w.credentialID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(f.closed.ids) != 0 {
		t.Fatalf("another tenant closed connections: %v", f.closed.ids)
	}
	if _, authErr := f.svc.AuthenticateCredential(t.Context(), w.token); authErr != nil {
		t.Fatalf("credential stopped working: %v", authErr)
	}
	digest := crypto.SHA256Sum(w.token)
	err = f.pools.App.WithinTenantRead(t.Context(), otherTenant, func(ctx context.Context, r db.Reader) error {
		_, findErr := f.store.FindCredential(ctx, r, digest[:])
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
	if again := f.revoke(t, tenantID, w); !again.RevokedAt.Equal(*first.RevokedAt) {
		t.Fatalf("second revocation changed the time: %v, want %v", again.RevokedAt, first.RevokedAt)
	}
	if len(f.closed.ids) != 2 || f.closed.ids[0] != w.credentialID {
		t.Fatalf("closed credentials = %v, want %s on each call", f.closed.ids, w.credentialID)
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
	reissued, err := f.svc.IssueCredential(tenantMember(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	if err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
	_, err = f.svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: tenantID, WorkspaceID: w.ID, CredentialID: reissued.Credential.ID, ExecutionID: execution.ID, BootSequence: execution.BootSequence, Result: domain.ExecutionResult{Result: domain.ResultExit},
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
	if _, err := f.svc.RevokeCredential(tenantMember(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID}); err == nil {
		t.Fatal("RevokeCredential succeeded with failed event publication")
	}
	if got := f.storedExecution(t, tenantID, w.ID, execution.ID); got.Result != nil {
		t.Fatalf("execution changed on rollback: %+v", got)
	}
	if _, err := f.svc.AuthenticateCredential(t.Context(), w.token); err != nil {
		t.Fatalf("credential revocation survived rollback: %v", err)
	}
}

func TestRevocationWorksWhileTheFeatureIsDisabled(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	disabled := f.withFlags(flags.NewStore(nil, nil))
	_, err := disabled.IssueCredential(tenantMember(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	_ = apperrtest.RequireCode(t, err, public.CodeFeatureBlocked)
	if _, err := disabled.RevokeCredential(tenantMember(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID}); err != nil {
		t.Fatalf("RevokeCredential: %v", err)
	}
}

func TestAllocateRequiresAnActiveCredentialBoundToTheWorkspace(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w, other := f.createWorkspace(t, tenantID), f.createWorkspace(t, tenantID)
	allocator := connection.New(shared.New(shared.Deps{TenantTx: f.pools.App, Store: f.store, Flags: enabledFlags()}), f.events)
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
	if _, err := f.svc.IssueCredential(tenantMember(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID}); err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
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
		if _, err := f.svc.RevokeCredential(tenantMember(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID}); err != nil {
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
		_, revokeErr := f.svc.RevokeCredential(tenantMember(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID})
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
	_, err = f.svc.AuthenticateCredential(t.Context(), w.token)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
}

func (f fixture) revoke(t *testing.T, tenantID uuid.UUID, w workspaceFixture) domain.WorkspaceCredential {
	t.Helper()
	revoked, err := f.svc.RevokeCredential(tenantMember(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID})
	if err != nil {
		t.Fatalf("RevokeCredential: %v", err)
	}
	return revoked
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

func TestMemberDeparturePreservesSharedMachine(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	member := tenantMember(t.Context(), p.tenantID)
	in := credential.GetCredentialInput{TenantID: p.tenantID, WorkspaceID: p.ID}
	current, err := p.svc.GetCredential(member, in)
	if err != nil || current.ID != p.credentialID || current.CreatedBy == uuid.Nil() {
		t.Fatal("missing issuer", err)
	}
	issuer := authctxtest.WithCustomer(t.Context(), current.CreatedBy, p.tenantID, public.PermUse)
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
	_, err = p.svc.GetCredential(issuer, in)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = p.svc.RevokeCredential(issuer, credential.RevokeCredentialInput{TenantID: p.tenantID, CredentialID: p.credentialID})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, proc.Kill(issuer), authctx.CodeForbidden)
	if _, err = p.svc.AuthenticateCredential(t.Context(), p.token); err != nil {
		t.Fatal("departure invalidated the machine", err)
	}
	if got, e := p.svc.GetCredential(member, in); e != nil || got != current {
		t.Fatal("shared credential changed", e)
	}
	if got := p.storedExecution(t, p.tenantID, id); got != before || got.Initiator != current.CreatedBy || len(p.closed.ids) != 0 || p.events.Len() != 0 || len(p.daemon.kills) != 0 {
		t.Fatal("member departure interrupted the shared execution")
	}
	if _, err = p.svc.RevokeCredential(member, credential.RevokeCredentialInput{TenantID: p.tenantID, CredentialID: p.credentialID}); err != nil {
		t.Fatal(err)
	}
	if got := p.storedExecution(t, p.tenantID, id); got.Result != nil || p.events.Len() != 1 || len(p.closed.ids) != 1 {
		t.Fatal("explicit revocation did not close access without fabricating an exit")
	}
	_, err = p.svc.AuthenticateCredential(t.Context(), p.token)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
}

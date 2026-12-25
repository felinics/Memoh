package integration_test

import (
	"context"
	"errors"
	"slices"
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
	if ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine || ac.TenantID != tenantID ||
		ac.ActorID != w.credentialID.UUID() || ac.CredentialID != w.credentialID.String() {
		t.Fatalf("unexpected principal: %+v", ac)
	}
	if len(ac.Permissions) != 1 || ac.Permissions[0] != public.PermConnect {
		t.Fatalf("permissions = %v, want only %s", ac.Permissions, public.PermConnect)
	}
	stored, err := f.svc.GetCredential(teamManager(t.Context(), tenantID), credential.GetCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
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
	_, err := f.svc.IssueCredential(teamManager(t.Context(), tenantID), issue)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	f.revoke(t, tenantID, w)
	_, err = f.svc.GetCredential(teamManager(t.Context(), tenantID), credential.GetCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	reissued, err := f.svc.IssueCredential(teamManager(t.Context(), tenantID), issue)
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
	_, err := f.svc.IssueCredential(teamManager(t.Context(), otherTenant), credential.IssueCredentialInput{TenantID: otherTenant, WorkspaceID: w.ID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = f.svc.RevokeCredential(teamManager(t.Context(), otherTenant), credential.RevokeCredentialInput{TenantID: otherTenant, CredentialID: w.credentialID})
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
	running := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	finished := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	unrelated := f.createTerminal(t, tenantID, other.ID, domain.NewTerminalID())
	exit := domain.TerminalResult{Result: domain.ResultExit}
	if _, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: finished.ID, Result: exit}); err != nil {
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

	for _, id := range []domain.TerminalID{running.ID, finished.ID} {
		_, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: id, Result: exit})
		_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	}
	if got := f.storedTerminal(t, tenantID, running.ID); got.Result != nil || got.AccessRevokedAt == nil || got.AccessRevokedAt.IsZero() || !got.KillRequested {
		t.Fatalf("unfinished terminal result = %+v, want revoked", got)
	}
	if got := f.storedTerminal(t, tenantID, finished.ID).Result; got == nil || got.Result != domain.ResultExit {
		t.Fatalf("finished terminal result = %+v, want exit", got)
	}
	if got := f.storedTerminal(t, tenantID, unrelated.ID).Result; got != nil {
		t.Fatalf("another Workspace's terminal was ended: %+v", got)
	}
	if got := f.resultNotices()[running.Ref]; got != 0 {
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
	var noExit bool
	if err := f.db.OpenSuperuser(t).QueryRow(t.Context(), `SELECT result IS NULL AND finished_at IS NULL AND exit_code IS NULL AND access_revoked_at IS NOT NULL FROM ws_terminals WHERE id=$1`, running.ID.UUID()).Scan(&noExit); err != nil || !noExit {
		t.Fatal(noExit, err)
	}

	_, err := f.svc.Launch(teamManager(t.Context(), tenantID), process.LaunchInput{TenantID: tenantID, TerminalID: domain.NewTerminalID(), WorkspaceID: w.ID, Argv: []string{"true"}})
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRequired)
}

// TestAReissuedCredentialCannotReopenRevokedObservation covers a daemon that
// keeps its state directory and reports an old result with a new credential.
func TestAReissuedCredentialCannotReopenRevokedObservation(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	f.revoke(t, tenantID, w)
	reissued, err := f.svc.IssueCredential(teamManager(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	if err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
	final, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: tenantID, CredentialID: reissued.Credential.ID, TerminalID: terminal.ID, Result: domain.TerminalResult{Result: domain.ResultExit},
	})
	if err != nil || final.Result != nil || final.AccessRevokedAt == nil || !final.KillRequested {
		t.Fatalf("RecordExit = (%+v, %v), want revoked access with no result", final.Result, err)
	}
}

func TestRevocationRollsBackWhenAnEventCannotBePublished(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	f.events.Err = errors.New("outbox unavailable")
	if _, err := f.svc.RevokeCredential(teamManager(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID}); err == nil {
		t.Fatal("RevokeCredential succeeded with failed event publication")
	}
	if got := f.storedTerminal(t, tenantID, terminal.ID); got.Result != nil || got.AccessRevokedAt != nil || got.KillRequested {
		t.Fatalf("stop request or observation survived rollback: %+v", got)
	}
	if _, err := f.svc.AuthenticateCredential(t.Context(), w.token); err != nil {
		t.Fatalf("credential was revoked without its terminals: %v", err)
	}
}

func TestRevocationWorksWhileTheFeatureIsDisabled(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	disabled := f.withFlags(flags.NewStore(nil, nil))
	_, err := disabled.IssueCredential(teamManager(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	_ = apperrtest.RequireCode(t, err, public.CodeFeatureBlocked)
	if _, err := disabled.RevokeCredential(teamManager(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID}); err != nil {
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

// TestCreateTerminalChecksTheCredentialOfTheRoute covers a route that still
// belongs to a revoked credential after another one was issued.
func TestCreateTerminalChecksTheCredentialOfTheRoute(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	f.revoke(t, tenantID, w)
	if _, err := f.svc.IssueCredential(teamManager(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID}); err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
	_, err := f.svc.Launch(teamManager(t.Context(), tenantID), process.LaunchInput{TenantID: tenantID, TerminalID: domain.NewTerminalID(), WorkspaceID: w.ID, Argv: []string{"true"}})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeCredentialRequired)
	if len(f.daemon.spawns) != 0 {
		t.Fatalf("spawned over the connection of a revoked credential: %+v", f.daemon.spawns)
	}
}

// TestRevocationRacingWithResultsAndCreations checks that whatever order the
// transactions take, each record has either a confirmed exit or a revoked observation.
func TestRevocationRacingWithResultsAndCreations(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	ids := make([]domain.TerminalID, 8)
	for i := range ids {
		ids[i] = f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID()).ID
	}
	added := make([]domain.TerminalID, len(ids))
	// The fake daemon is not safe for concurrent use, so creations insert directly.
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, id := range ids {
		wg.Go(func() {
			<-start
			_, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: id, Result: domain.TerminalResult{Result: domain.ResultExit}})
			if err != nil {
				_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
			}
		})
		wg.Go(func() {
			<-start
			candidate := domain.Terminal{CredentialID: w.credentialID, Ref: public.ProcessRef(uuid.NewV7().String()), ID: domain.NewTerminalID(), TenantID: tenantID, WorkspaceID: w.ID, BootSequence: 11, CreatedAt: time.Now()}
			err := f.pools.App.WithinTenantTx(t.Context(), tenantID, nil, func(ctx context.Context, tx db.Tx) error {
				if _, lockErr := f.store.LockCredential(ctx, tx, tenantID, w.credentialID); lockErr != nil {
					return lockErr
				}
				_, insertErr := f.store.InsertTerminal(ctx, tx, candidate)
				return insertErr
			})
			if err != nil {
				_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
				return
			}
			added[i] = candidate.ID
		})
	}
	wg.Go(func() {
		<-start
		if _, err := f.svc.RevokeCredential(teamManager(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID}); err != nil {
			t.Errorf("RevokeCredential: %v", err)
		}
	})
	close(start)
	wg.Wait()

	published := f.resultNotices()
	interrupted := false
	for _, id := range slices.Concat(ids, added) {
		if id.IsZero() {
			continue
		}
		rec := f.storedTerminal(t, tenantID, id)
		exits := published[rec.Ref]
		if rec.AccessRevokedAt != nil {
			if !rec.KillRequested || rec.Result != nil || exits != 0 {
				t.Fatalf("revoked process %s has conflicting evidence: %+v %v", id, rec, exits)
			}
			interrupted = true
			continue
		}
		if rec.Result == nil || rec.Result.Result != domain.ResultExit || exits != 1 {
			t.Fatalf("process %s missing its unique exit: %+v %v", id, rec, exits)
		}
	}
	notices := 0
	for _, evt := range f.events.Events {
		if evt.Type == public.EventAccessRevokedV1 {
			notices++
		}
	}
	if (interrupted && notices != 1) || (!interrupted && notices != 0) {
		t.Fatalf("interrupted=%v, access notices=%d", interrupted, notices)
	}
}

// TestRevocationWaitsForTransactionsThatCheckedTheCredential pauses a
// transaction between its credential check and its commit.
func TestRevocationWaitsForTransactionsThatCheckedTheCredential(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	terminal := domain.Terminal{CredentialID: w.credentialID, Ref: public.ProcessRef(uuid.NewV7().String()), ID: domain.NewTerminalID(), TenantID: tenantID, WorkspaceID: w.ID, BootSequence: 11, CreatedAt: time.Now()}
	revoked := make(chan error, 1)
	revoke := func() {
		_, revokeErr := f.svc.RevokeCredential(teamManager(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID})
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
		_, insertErr := f.store.InsertTerminal(ctx, tx, terminal)
		return insertErr
	})
	if err != nil {
		t.Fatalf("transaction: %v", err)
	}
	if t.Failed() {
		return
	}
	if err := <-revoked; err != nil {
		t.Fatalf("RevokeCredential: %v", err)
	}
	if got := f.storedTerminal(t, tenantID, terminal.ID); got.Result != nil || got.AccessRevokedAt == nil || got.AccessRevokedAt.IsZero() || !got.KillRequested {
		t.Fatalf("terminal added before the revocation has result %+v, want revoked", got)
	}
}

func (f fixture) revoke(t *testing.T, tenantID uuid.UUID, w workspaceFixture) domain.WorkspaceCredential {
	t.Helper()
	revoked, err := f.svc.RevokeCredential(teamManager(t.Context(), tenantID), credential.RevokeCredentialInput{TenantID: tenantID, CredentialID: w.credentialID})
	if err != nil {
		t.Fatalf("RevokeCredential: %v", err)
	}
	return revoked
}

func (f fixture) resultNotices() map[public.ProcessRef]int {
	out := make(map[public.ProcessRef]int)
	for _, evt := range f.events.Events {
		if payload, ok := evt.Data.(public.ProcessResultAvailableV1); ok {
			out[payload.Ref]++
		}
	}
	return out
}

func TestMemberCleanupRollsBackAccessAndRevocationTogether(t *testing.T) {
	t.Parallel()
	f, tenant, owner := newFixture(t), uuid.NewV7(), uuid.NewV7()
	device := f.createWorkspace(t, tenant)
	live := f.createTerminal(t, tenant, device.ID, domain.NewTerminalID())
	if _, err := f.db.OpenSuperuser(t).Exec(t.Context(), `UPDATE public.ws_workspaces SET owner_user_id=$1 WHERE id=$2`, owner, device.ID.UUID()); err != nil {
		t.Fatal(err)
	}
	remove := func() error {
		return f.pools.App.WithinTenantTx(t.Context(), tenant, nil, func(ctx context.Context, tx db.Tx) error {
			return f.svc.RemoveMemberTx(ctx, tx, iampub.TenantIDFromUUID(tenant), iampub.UserIDFromUUID(owner))
		})
	}
	f.events.Err = errors.New("outbox unavailable")
	if err := remove(); !errors.Is(err, f.events.Err) {
		t.Fatalf("cleanup after publication failure: %v", err)
	}
	if got := f.storedTerminal(t, tenant, live.ID); got.AccessRevokedAt != nil || got.KillRequested || got.Result != nil {
		t.Fatal("failed cleanup changed process")
	}
	if _, err := f.svc.AuthenticateCredential(t.Context(), device.token); err != nil {
		t.Fatal("rollback invalidated credential", err)
	}
	f.events.Err = nil
	for range 2 {
		if err := remove(); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.storedTerminal(t, tenant, live.ID); got.AccessRevokedAt == nil || !got.KillRequested || got.Result != nil {
		t.Fatal("missing interruption or fabricated exit")
	}
	if f.events.Len() != 1 {
		t.Fatal("expected exactly one revocation event")
	}
	_, err := f.svc.AuthenticateCredential(t.Context(), device.token)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
}

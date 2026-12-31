package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestCompetingNativeBindings(t *testing.T) {
	t.Parallel()
	for _, sameParent := range []bool{true, false} {
		label := "one workspace"
		if sameParent {
			label = "one parent"
		}
		t.Run(label, func(t *testing.T) {
			f, tenant := newFixture(t), uuid.NewV7()
			devices := [2]approvedDevice{f.devices.approve(t, tenant, uuid.NewV7()), f.devices.approve(t, tenant, uuid.NewV7())}
			var inputs [2]credential.BindNativeSessionInput
			for i := range inputs {
				ws, err := f.svc.RegisterMachine(devices[i].ctx, registry.RegisterMachineInput{TenantID: tenant, OwnerScope: domain.OwnerScopeTenant, Name: "target"})
				if err != nil {
					t.Fatal(err)
				}
				inputs[i] = devices[i].target(ws.ID, ws.OwnerScope, ws.AccessRevision)
			}
			if sameParent {
				devices[1] = devices[0]
				inputs[1].NativeSessionID = inputs[0].NativeSessionID
			} else {
				inputs[1].WorkspaceID = inputs[0].WorkspaceID
			}
			start := make(chan struct{})
			type result struct {
				index int
				row   domain.WorkspaceCredential
				err   error
			}
			results := make(chan result, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for i, in := range inputs {
				go func() {
					<-start
					row, err := f.svc.BindNativeSession(devices[i].caller(ctx), in)
					results <- result{i, row, err}
				}()
			}
			close(start)
			win, lose := <-results, <-results
			if win.err != nil {
				win, lose = lose, win
			}
			if win.err != nil || win.row.ID.IsZero() {
				t.Fatal("no binding won", win.err, lose.err)
			}
			_ = apperrtest.RequireCode(t, lose.err, public.CodeConflict)
			again, err := f.svc.BindNativeSession(devices[win.index].ctx, inputs[win.index])
			if err != nil || again.ID != win.row.ID {
				t.Fatal("lost reply changed binding", err)
			}
			move := inputs[lose.index]
			if sameParent {
				move.ReplaceSessionWorkspaceID = win.row.WorkspaceID
				move.ReplaceSessionCredentialID = domain.NewCredentialID()
			} else {
				move.ExpectedCredentialID = domain.NewCredentialID()
			}
			_, err = f.svc.BindNativeSession(devices[lose.index].ctx, move)
			_ = apperrtest.RequireCode(t, err, public.CodeConflict)
			if sameParent {
				move.ReplaceSessionCredentialID = win.row.ID
			} else {
				move.ExpectedCredentialID = win.row.ID
			}
			next, err := f.svc.BindNativeSession(devices[lose.index].ctx, move)
			if err != nil || next.ID == win.row.ID || f.bindingRow(t, tenant, win.row.ID).RevokedAt == nil {
				t.Fatal("exact CAS", err)
			}
			app := f.db.OpenConn(t, dbtest.RoleAppTenant)
			execPG(t, app, `SELECT set_config('app.tenant_id',$1,false)`, tenant.String())
			var active, total int
			err = app.QueryRow(ctx, `SELECT count(*) FILTER(WHERE revoked_at IS NULL),count(*) FROM public.ws_workspace_credentials`).Scan(&active, &total)
			if err != nil || active != 1 || total != 2 {
				t.Fatal(active, total, err)
			}
		})
	}
}

func TestNativeActiveSlotIndexes(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	other := p.devices.approve(t, p.tenantID, uuid.NewV7())
	ws, err := p.svc.RegisterMachine(other.ctx, registry.RegisterMachineInput{TenantID: p.tenantID, Name: "other", OwnerScope: domain.OwnerScopeTenant})
	if err != nil {
		t.Fatal(err)
	}
	app := p.db.OpenConn(t, dbtest.RoleAppTenant)
	execPG(t, app, `SELECT set_config('app.tenant_id',$1,false)`, p.tenantID.String())
	// Also prove the database fences writes outside the service's lock protocol.
	for _, tc := range []struct {
		workspace public.WorkspaceID
		device    approvedDevice
		index     string
	}{
		{p.ID, other, "uq_ws_workspace_credentials_active"},
		{ws.ID, p.device, "uq_ws_workspace_credentials_active_native_session"},
	} {
		_, err = app.Exec(t.Context(), `INSERT INTO public.ws_workspace_credentials(id,tenant_id,workspace_id,environment,created_by_actor_id,native_session_id)
			VALUES(uuidv7(),$1,$2,'test',$3,$4)`, p.tenantID, tc.workspace.UUID(), tc.device.user.UUID(), tc.device.input.NativeSessionID.UUID())
		pg, ok := errors.AsType[*pgconn.PgError](err)
		if !ok || pg.Code != pgerrcode.UniqueViolation || pg.ConstraintName != tc.index {
			t.Fatalf("expected %s: %v", tc.index, err)
		}
	}
}

func TestBindingRejectsMissingRevisionAndAnotherParent(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	other := p.devices.approve(t, p.tenantID, p.device.user.UUID())
	input := other.target(p.ID, p.OwnerScope, p.AccessRevision)
	input.ExpectedCredentialID = p.credentialID
	input.ExpectedAccessRevision = nil
	_, err := p.svc.BindNativeSession(other.ctx, input)
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	input.ExpectedAccessRevision = new(p.AccessRevision)
	_, err = p.svc.BindNativeSession(p.device.ctx, input)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	input.ExpectedContextGeneration++
	_, err = p.svc.BindNativeSession(other.ctx, input)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if _, err = p.devices.Authenticate(t.Context(), p.token); err != nil || len(p.closed.ids) != 0 {
		t.Fatal("failed replacement disturbed the incumbent", err)
	}
}

func TestExpiredOrMissingParentReleasesSlotOnNextBind(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"expired", "deleted", "revoked"} {
		t.Run(kind, func(t *testing.T) {
			p := newWorkspaceCase(t)
			other := p.createWorkspace(t, p.tenantID)
			expired := p.device.input.NativeSessionID.UUID()
			app := p.db.OpenConn(t, dbtest.RoleAppTenant)
			switch kind {
			case "expired":
				execPG(t, app, `UPDATE public.iam_sessions SET expires_at=now()-interval '1 minute' WHERE id=$1`, expired)
			case "deleted":
				execPG(t, p.db.OpenConn(t, dbtest.RoleWorker), `DELETE FROM public.iam_sessions WHERE id=$1`, expired)
			case "revoked":
				execPG(t, app, `UPDATE public.iam_sessions SET revoked_at=now() WHERE id=$1`, expired)
			}
			if _, err := p.devices.Authenticate(t.Context(), p.token); err == nil {
				t.Fatal("lost parent accepted")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			check := func(wantCandidates int) {
				t.Helper()
				err := p.pools.App.WithinTenantRead(ctx, p.tenantID, func(c context.Context, r db.Reader) error {
					ids := []uuid.UUID{p.ID.UUID(), other.ID.UUID()}
					rows, e := p.store.ListActiveSources(c, r, p.tenantID, ids)
					if e != nil || len(rows) != wantCandidates {
						t.Fatal("candidate routes", len(rows), e)
					}
					verified, e := p.svc.registryService.ActiveVerifiedRoutes(c, r, p.tenantID, ids)
					if len(verified) != 1 || verified[other.ID].CredentialID != other.credentialID {
						t.Fatal("wrong verified routes", verified, e)
					}
					return e
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			// Workspace SQL returns candidates only. IAM must remove the orphan
			// before any caller can use the route, even before lazy retirement.
			check(2)
			device := p.devices.approve(t, p.tenantID, uuid.NewV7())
			in := device.target(p.ID, p.OwnerScope, p.AccessRevision)
			next, err := p.svc.BindNativeSession(device.caller(ctx), in)
			if err != nil || next.ID == p.credentialID || p.bindingRow(t, p.tenantID, p.credentialID).RevokedAt == nil {
				t.Fatal("orphan recovery", err)
			}
			if _, err = p.svc.RevokeNativeBinding(device.ctx, p.tenantID, p.ID, next.ID); err != nil {
				t.Fatal(err)
			}
			check(1)
		})
	}
}

package integration_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type (
	nativeDevices struct {
		*sessionReader
		workspace.CredentialAuthenticator
		tickets sync.Map
	}
	sessionReader  struct{ pool *db.Pool }
	approvedDevice struct {
		ctx   context.Context
		input credential.BindNativeSessionInput
		user  iampub.UserID
	}
)

func newDevices(t *testing.T, database *dbtest.TestDatabase, pool *db.Pool, tenants *fakeTenants) *nativeDevices {
	t.Helper()
	// Only the IAM side is a test double. Workspace still checks the live
	// registration, parent, membership and exact credential on each request.
	d := &nativeDevices{sessionReader: &sessionReader{pool: database.OpenRolePool(t, dbtest.RoleAppTenant, 3)}}
	ws, err := workspace.New(workspace.Config{}, workspace.Dependencies{
		Pool: pool, Tenants: tenants, NativeSessions: d, CredentialEnvironment: iampub.EnvTest,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	ws.SetNativeLinkTicketResolver(d)
	d.CredentialAuthenticator = ws.NativeLinkCredentialAuthenticator()
	return d
}

// The domain cannot unwrap another service's db.Reader. Use an independent
// test-only app pool so even a single-connection Workspace pool cannot deadlock.
// Only the six non-secret session columns participate in the batch.
func (s *sessionReader) ListNativeSessionAuthSnapshots(ctx context.Context, _ db.Reader, tenant iampub.TenantID, ids []iampub.SessionID, now time.Time) (map[iampub.SessionID]spi.NativeSessionState, error) {
	return sessionSnapshots(ctx, s.pool, tenant, ids, now)
}

func sessionSnapshots(ctx context.Context, pool *db.Pool, tenant iampub.TenantID, ids []iampub.SessionID, now time.Time) (map[iampub.SessionID]spi.NativeSessionState, error) {
	keys := make([]uuid.UUID, len(ids))
	for i, id := range ids {
		keys[i] = id.UUID()
	}
	states := make(map[iampub.SessionID]spi.NativeSessionState, len(keys))
	err := pgx.BeginTxFunc(ctx, pool.RawPool(), pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, `SELECT set_config('app.tenant_id',$1,true)`, tenant.UUID().String()); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, `-- name: ListNativeSessionAuthSnapshots :many
SELECT s.id,s.user_id,s.link_tenant_id,s.expires_at,s.revoked_at IS NULL AND u.status='ACTIVE',m.role
FROM public.iam_sessions s
JOIN public.iam_users u ON u.id=s.user_id
JOIN public.iam_tenant_members m ON m.user_id=s.user_id AND m.tenant_id=$1
WHERE s.session_source='native' AND s.id=ANY($2::uuid[])
LIMIT cardinality($2::uuid[])`, tenant.UUID(), keys)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, user, team uuid.UUID
			var active bool
			var role string
			var expires time.Time
			if e = rows.Scan(&id, &user, &team, &expires, &active, &role); e != nil {
				return e
			}
			sid := iampub.SessionIDFromUUID(id)
			manage := role == "ADMIN" || role == "OWNER"
			states[sid] = spi.NativeSessionState{
				Found: true, SessionID: sid, UserID: iampub.UserIDFromUUID(user), Active: active && now.Before(expires),
				LinkTenantID: iampub.TenantIDFromUUID(team), ExpiresAt: expires, CanUse: manage || role == "MEMBER", CanManage: manage,
			}
		}
		return rows.Err()
	})
	return states, err
}

func (s *sessionReader) GetNativeSessionTx(ctx context.Context, _ db.GlobalReader, id iampub.SessionID, now time.Time) (spi.NativeSessionState, error) {
	var user, team uuid.UUID
	var expires time.Time
	var active bool
	err := s.pool.RawPool().QueryRow(ctx, `SELECT user_id,link_tenant_id,expires_at,revoked_at IS NULL FROM public.iam_sessions WHERE id=$1 AND session_source='native'`, id.UUID()).Scan(&user, &team, &expires, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return spi.NativeSessionState{}, nil
	}
	tenant := iampub.TenantIDFromUUID(team)
	return spi.NativeSessionState{
		Found: err == nil, SessionID: id, UserID: iampub.UserIDFromUUID(user), Active: active && now.Before(expires), ExpiresAt: expires,
		ActiveTenantID: tenant, LinkTenantID: tenant, PreviousLinkTenantID: tenant, ContextGeneration: 1,
	}, err
}

func (s *sessionReader) LockAndBindLinkTenantTx(ctx context.Context, tx db.GlobalTx, id iampub.SessionID, user iampub.UserID, tenant iampub.TenantID, now time.Time) (spi.NativeSessionState, error) {
	// Sessions in this fixture are pre-scoped to exactly one team.
	state, err := s.GetNativeSessionTx(ctx, tx, id, now)
	if state.UserID != user || state.LinkTenantID != tenant {
		state.Active = false
	}
	return state, err
}

func (*nativeDevices) MatchesNativeLinkTicket(token string) bool {
	return iampub.IsNativeLinkTicketToken(token)
}

func (d *nativeDevices) ResolveNativeLinkTicket(ctx context.Context, token string, expected uuid.UUID) (iampub.ResolvedNativeLinkTicket, error) {
	entry, ok := d.tickets.Load(token)
	invalid := apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid Link ticket")
	if !ok || !d.MatchesNativeLinkTicket(token) {
		return iampub.ResolvedNativeLinkTicket{}, invalid
	}
	ticket, ok := entry.(iampub.ResolvedNativeLinkTicket)
	if !ok || !time.Now().Before(ticket.ExpiresAt) || (expected != uuid.Nil() && ticket.WorkspaceCredentialID != expected) {
		return iampub.ResolvedNativeLinkTicket{}, invalid
	}
	rows, err := sessionSnapshots(ctx, d.pool, ticket.TenantID, []iampub.SessionID{ticket.SessionID}, time.Now())
	if err != nil {
		return iampub.ResolvedNativeLinkTicket{}, err
	}
	parent := rows[ticket.SessionID]
	if !parent.Active || !parent.CanUse || parent.LinkTenantID != ticket.TenantID || parent.UserID != ticket.UserID {
		return iampub.ResolvedNativeLinkTicket{}, invalid
	}
	return ticket, nil
}

func (d *nativeDevices) issueLink(ctx context.Context, svc *credential.Service, a approvedDevice, id domain.CredentialID) (string, error) {
	team := iampub.TenantIDFromUUID(a.input.TenantID)
	err := svc.Tx.WithinTenantRead(ctx, team.UUID(), func(c context.Context, r db.Reader) error {
		_, e := svc.VerifiedBindingTx(c, r, team.UUID(), id, a.input.NativeSessionID)
		return e
	})
	if err != nil {
		return "", err
	}
	token, _, _, err := crypto.GenerateStructuredToken(iampub.NativeLinkTicketTokenPrefix+iampub.EnvTest, 32)
	if err != nil {
		return "", err
	}
	d.tickets.Store(token, iampub.ResolvedNativeLinkTicket{UserID: a.user, SessionID: a.input.NativeSessionID, TenantID: team, WorkspaceCredentialID: id.UUID(), ContextGeneration: 1, ExpiresAt: time.Now().Add(time.Minute)})
	return token, nil
}

func (a approvedDevice) caller(ctx context.Context) context.Context {
	ac, _ := authctx.RequireTenant(a.ctx)
	return authctx.WithContext(ctx, ac)
}

func (d *nativeDevices) approve(t *testing.T, tenant, user uuid.UUID) approvedDevice {
	t.Helper()
	d.seedMember(t, tenant, user)
	id := iampub.NewSessionID()
	digest := sha256.Sum256([]byte(rand.Text()))
	if _, err := d.pool.RawPool().Exec(t.Context(), `INSERT INTO public.iam_sessions(id,user_id,token_sha256,session_source,active_tenant_id,link_tenant_id,expires_at,absolute_expires_at)
		VALUES($1,$2,$3,'native',$4,$4,now()+interval '1 hour',now()+interval '2 hours')`, id.UUID(), user, digest[:], tenant); err != nil {
		t.Fatal(err)
	}
	ac := authctxtest.Customer(user, tenant, public.PermUse, public.PermManage)
	ac.SessionID, ac.CredentialID = id.String(), id.String()
	return approvedDevice{ctx: authctx.WithContext(t.Context(), ac), user: iampub.UserIDFromUUID(user), input: credential.BindNativeSessionInput{
		TenantID: tenant, NativeSessionID: id, ExpectedContextGeneration: 1,
	}}
}

func (d *nativeDevices) seedMember(t *testing.T, tenant, user uuid.UUID) {
	t.Helper()
	c := t.Context()
	handle := strings.ReplaceAll(user.String(), "-", "")
	err := pgx.BeginFunc(c, d.pool.RawPool(), func(tx pgx.Tx) error {
		if _, e := tx.Exec(c, `SELECT set_config('app.tenant_id',$1,true)`, tenant.String()); e != nil {
			return e
		}
		if _, e := tx.Exec(c, `INSERT INTO public.iam_users(id,email,email_normalized,display_name,handle) VALUES($1,$2,$2,'Device owner',$3) ON CONFLICT(id) DO NOTHING`, user, handle+"@example.org", handle); e != nil {
			return e
		}
		if _, e := tx.Exec(c, `INSERT INTO public.iam_tenants(id,slug,display_name,created_by) VALUES($1,$2,'Device team',$3) ON CONFLICT(id) DO NOTHING`, tenant, tenant.String(), user); e != nil {
			return e
		}
		_, e := tx.Exec(c, `INSERT INTO public.iam_tenant_members(tenant_id,user_id,role) VALUES($1,$2,'ADMIN') ON CONFLICT DO NOTHING`, tenant, user)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (a approvedDevice) target(id public.WorkspaceID, scope domain.OwnerScope, revision int64) credential.BindNativeSessionInput {
	in := a.input
	in.WorkspaceID, in.ExpectedOwnerScope, in.ExpectedAccessRevision = id, scope, &revision
	return in
}

func (d *nativeDevices) bind(t *testing.T, svc *credential.Service, a approvedDevice, id public.WorkspaceID) workspaceFixture {
	t.Helper()
	tenant := a.input.TenantID
	info, err := svc.GetNativeBinding(a.ctx, tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := svc.BindNativeSession(a.ctx, a.target(id, info.OwnerScope, info.AccessRevision))
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := d.issueLink(a.ctx, svc, a, bound.ID)
	if err != nil {
		t.Fatal(err)
	}
	return workspaceFixture{credentialID: bound.ID, token: ticket, device: a}
}

func (f fixture) changeMembership(t *testing.T, tenant, user uuid.UUID, role iampub.Role) {
	t.Helper()
	app := f.db.OpenConn(t, dbtest.RoleAppTenant)
	execPG(t, app, `SELECT set_config('app.tenant_id',$1,false)`, tenant.String())
	if role == "" {
		execPG(t, app, `DELETE FROM public.iam_tenant_members WHERE tenant_id=$1 AND user_id=$2`, tenant, user)
	} else {
		execPG(t, app, `UPDATE public.iam_tenant_members SET role=$3 WHERE tenant_id=$1 AND user_id=$2`, tenant, user, string(role))
	}
	if role == iampub.RoleAdmin {
		return
	}
	var revoked []spi.RevokedNativeBinding
	err := f.pools.App.WithinTenantTx(t.Context(), tenant, nil, func(c context.Context, tx db.Tx) error {
		var e error
		revoked, e = f.svc.RevokeMemberBindingsTx(c, tx, iampub.TenantIDFromUUID(tenant), iampub.UserIDFromUUID(user), role == iampub.RoleMember)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range revoked {
		if err = f.svc.NotifyNativeBindingRevoked(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemberAccessChangesDoNotRestoreNativeBindings(t *testing.T) {
	t.Parallel()
	f, tenant := newFixture(t), uuid.NewV7()
	team := f.createWorkspace(t, tenant)
	user := team.device.user.UUID()
	other := f.devices.approve(t, tenant, user)
	ws, err := f.svc.RegisterMachine(other.ctx, registry.RegisterMachineInput{TenantID: tenant, Name: "personal", OwnerScope: domain.OwnerScopeUser})
	if err != nil {
		t.Fatal(err)
	}
	personal := f.devices.bind(t, f.svc.credentialService, other, ws.ID)
	f.changeMembership(t, tenant, user, iampub.RoleMember)
	if len(f.closed.ids) != 1 || f.closed.ids[0] != team.credentialID {
		t.Fatalf("demotion closed %v", f.closed.ids)
	}
	if _, err = f.devices.Authenticate(t.Context(), personal.token); err != nil {
		t.Fatal(err)
	}
	f.changeMembership(t, tenant, user, iampub.RoleAdmin)
	_, err = f.devices.Authenticate(t.Context(), team.token)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	f.changeMembership(t, tenant, user, "")
	f.devices.seedMember(t, tenant, user)
	if len(f.closed.ids) != 2 || f.closed.ids[1] != personal.credentialID {
		t.Fatalf("departure closed %v", f.closed.ids)
	}
	_, err = f.devices.Authenticate(t.Context(), personal.token)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
}

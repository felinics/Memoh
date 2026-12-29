package integration_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgerrcode"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

var _ flags.Evaluator = (*pairingFlagEvaluator)(nil)

type pairingTenantReader struct {
	mu      sync.RWMutex
	tenants map[iampub.TenantID]iampub.Tenant
	denied  map[iampub.TenantActor]struct{}
	err     error
}

type pairingFlagEvaluator struct {
	mu       sync.RWMutex
	disabled map[uuid.UUID]bool
}

type pairingEnv struct {
	fixture
	tenants  *pairingTenantReader
	flags    *pairingFlagEvaluator
	pairings *pairing.Service
	creds    *credential.Service
	registry *registry.Service
}

type pairingMaterial struct {
	proof    [32]byte
	proofSHA [32]byte
	token    string
	prefix   string
	tokenSHA [32]byte
}

func newPairingTenantReader(active ...uuid.UUID) *pairingTenantReader {
	r := &pairingTenantReader{
		tenants: make(map[iampub.TenantID]iampub.Tenant, len(active)),
		denied:  make(map[iampub.TenantActor]struct{}),
	}
	for _, id := range active {
		tid := iampub.TenantIDFromUUID(id)
		r.tenants[tid] = iampub.Tenant{ID: tid, Status: iampub.TenantActive}
	}
	return r
}

func (r *pairingTenantReader) GetTenantByIDGlobal(_ context.Context, id iampub.TenantID) (iampub.Tenant, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.err != nil {
		return iampub.Tenant{}, r.err
	}
	tenant, ok := r.tenants[id]
	if !ok {
		return iampub.Tenant{}, apperr.New(apperr.KindNotFound, "iam.tenant_not_found", "tenant not found")
	}
	return tenant, nil
}

func (r *pairingTenantReader) HasMemberPermissionTx(_ context.Context, _ db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.err != nil || actor.TenantID.IsZero() || actor.ActorID.IsZero() || required != public.PermUse {
		return false, r.err
	}
	tenant, ok := r.tenants[actor.TenantID]
	if !ok || tenant.Status != iampub.TenantActive || tenant.IsSuspended() {
		return false, nil
	}
	_, denied := r.denied[actor]
	return !denied, nil
}

func (r *pairingTenantReader) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	return r.HasMemberPermissionTx(ctx, tx, actor, required)
}

func (r *pairingTenantReader) setTenant(id uuid.UUID, tenant iampub.Tenant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tid := iampub.TenantIDFromUUID(id)
	tenant.ID = tid
	r.tenants[tid] = tenant
}

func (r *pairingTenantReader) removeMember(tenant, user uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.denied[tenantActor(tenant, user)] = struct{}{}
}

func (e *pairingFlagEvaluator) IsReleaseEnabled(_ context.Context, key string, tenantID uuid.UUID, fallback bool) bool {
	if key != shared.FlagEnabled {
		return fallback
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return !e.disabled[tenantID]
}

func (e *pairingFlagEvaluator) IsKillSwitchActive(context.Context, string, uuid.UUID) bool {
	return false
}

func (e *pairingFlagEvaluator) disable(tenantID uuid.UUID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.disabled == nil {
		e.disabled = make(map[uuid.UUID]bool)
	}
	e.disabled[tenantID] = true
}

func newPairingEnv(t *testing.T, activeTenants ...uuid.UUID) *pairingEnv {
	t.Helper()
	f := newFixture(t)
	tenants := newPairingTenantReader(activeTenants...)
	eval := &pairingFlagEvaluator{}
	base := shared.New(shared.Deps{
		Members:  tenants,
		TenantTx: f.pools.App,
		Store:    f.store,
		Flags:    eval,
		Now:      func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) },
	})
	creds := credential.New(credential.Dependencies{
		Base:        base,
		GlobalRead:  f.pools.App,
		Tenants:     tenants,
		Connections: f.closed,
		Events:      f.events,
		Environment: iampub.EnvTest,
	})
	reg := registry.New(registry.Dependencies{
		Base:        base,
		Credentials: creds,
		Executions:  f.termAdapter,
	})
	return &pairingEnv{
		fixture:  f,
		tenants:  tenants,
		flags:    eval,
		pairings: pairing.New(base, tenants, iampub.EnvTest, redis.NewMemoryRateLimiter()),
		creds:    creds,
		registry: reg,
	}
}

func newPairingMaterial(t *testing.T) pairingMaterial {
	t.Helper()
	var proof [32]byte
	if _, err := rand.Read(proof[:]); err != nil {
		t.Fatalf("read proof entropy: %v", err)
	}
	proofSHA := sha256.Sum256(proof[:])
	token, prefix, tokenSHA, err := crypto.GenerateStructuredToken("mc_wk_"+iampub.EnvTest, 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken: %v", err)
	}
	return pairingMaterial{
		proof:    proof,
		proofSHA: proofSHA,
		token:    token,
		prefix:   prefix,
		tokenSHA: tokenSHA,
	}
}

func pairingAnonCtx(ctx context.Context, ip string) context.Context {
	return authctx.WithClientMeta(ctx, authctx.ClientMeta{ClientIP: ip})
}

func formatUserCodeForOwner(code string) string {
	if len(code) != 12 {
		return code
	}
	return strings.ToLower(code[:4] + " - " + code[4:8] + " " + code[8:])
}

func (e *pairingEnv) startReady(t *testing.T, tenant uuid.UUID, ip string) (pairing.Started, pairingMaterial) {
	t.Helper()
	mat := newPairingMaterial(t)
	started, err := e.pairings.Start(pairingAnonCtx(t.Context(), ip), tenant, mat.proofSHA[:])
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	polled, err := e.pairings.Poll(pairingAnonCtx(t.Context(), ip), tenant, started.ID, mat.proof[:], mat.tokenSHA[:], mat.prefix)
	if err != nil || polled.Status != pairing.StatusPending {
		t.Fatalf("initial Poll = (%+v, %v), want pending", polled, err)
	}
	return started, mat
}

func (e *pairingEnv) countPairings(t *testing.T, tenant uuid.UUID) int {
	t.Helper()
	conn := e.db.OpenSuperuser(t)
	var count int
	mustPairingOK(t, conn.QueryRow(t.Context(), `SELECT count(*) FROM public.ws_workspace_pairings WHERE tenant_id = $1`, tenant).Scan(&count))
	return count
}

func (e *pairingEnv) countWorkspaces(t *testing.T, tenant uuid.UUID) int {
	t.Helper()
	conn := e.db.OpenSuperuser(t)
	var count int
	mustPairingOK(t, conn.QueryRow(t.Context(), `SELECT count(*) FROM public.ws_workspaces WHERE tenant_id = $1`, tenant).Scan(&count))
	return count
}

func (e *pairingEnv) countCredentials(t *testing.T, tenant uuid.UUID) int {
	t.Helper()
	conn := e.db.OpenSuperuser(t)
	var count int
	mustPairingOK(t, conn.QueryRow(t.Context(), `SELECT count(*) FROM public.ws_workspace_credentials WHERE tenant_id = $1`, tenant).Scan(&count))
	return count
}

func (e *pairingEnv) storedPairingStatus(t *testing.T, id uuid.UUID) string {
	t.Helper()
	conn := e.db.OpenSuperuser(t)
	var status string
	mustPairingOK(t, conn.QueryRow(t.Context(), `SELECT status FROM public.ws_workspace_pairings WHERE id = $1`, id).Scan(&status))
	return status
}

func (e *pairingEnv) shiftPairingExpiry(t *testing.T, id uuid.UUID, sqlInterval string) {
	t.Helper()
	conn := e.db.OpenSuperuser(t)
	_, err := conn.Exec(t.Context(), `UPDATE public.ws_workspace_pairings SET expires_at = clock_timestamp() + $2::interval WHERE id = $1`, id, sqlInterval)
	mustPairingOK(t, err)
}

func (e *pairingEnv) shiftPairingResolvedAt(t *testing.T, id uuid.UUID, sqlInterval string) {
	t.Helper()
	conn := e.db.OpenSuperuser(t)
	_, err := conn.Exec(t.Context(), `UPDATE public.ws_workspace_pairings SET resolved_at = clock_timestamp() + $2::interval WHERE id = $1`, id, sqlInterval)
	mustPairingOK(t, err)
}

func TestPairingLifecycleApprovalAndCredentialActivation(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	env := newPairingEnv(t, tenantID)
	ownerID, peerID := uuid.NewV7(), uuid.NewV7()
	ownerCtx := authctxtest.WithCustomer(t.Context(), ownerID, tenantID, public.PermUse)
	peerCtx := authctxtest.WithCustomer(t.Context(), peerID, tenantID, public.PermUse)
	deviceCtx := pairingAnonCtx(t.Context(), "198.51.100.10")

	mat := newPairingMaterial(t)
	started, err := env.pairings.Start(deviceCtx, tenantID, mat.proofSHA[:])
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if started.Status != pairing.StatusPending || started.Environment != iampub.EnvTest || len(started.UserCode) != 12 {
		t.Fatalf("unexpected Started result: %+v", started)
	}
	if !strings.HasPrefix(domain.PairingIDFromUUID(started.ID).String(), "wpr_") {
		t.Fatalf("pairing ID missing wpr_ prefix: %s", domain.PairingIDFromUUID(started.ID))
	}

	// Duplicate Start with the same proof digest is rejected.
	_, err = env.pairings.Start(deviceCtx, tenantID, mat.proofSHA[:])
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	// Before the first Poll binds a token, Inspect and Approve reject without creating a workspace.
	_, err = env.pairings.Inspect(ownerCtx, tenantID, started.UserCode)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeConflict)
	_, err = env.pairings.Approve(ownerCtx, tenantID, started.ID, started.UserCode, "Laptop")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeConflict)
	if env.countWorkspaces(t, tenantID) != 0 || env.countCredentials(t, tenantID) != 0 {
		t.Fatal("unbound pairing created workspace or credential")
	}

	// Poll with a wrong proof fails uniformly without binding.
	otherMat := newPairingMaterial(t)
	_, err = env.pairings.Poll(deviceCtx, tenantID, started.ID, otherMat.proof[:], mat.tokenSHA[:], mat.prefix)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)

	// First valid Poll binds the credential digest and prefix.
	bound, err := env.pairings.Poll(deviceCtx, tenantID, started.ID, mat.proof[:], mat.tokenSHA[:], mat.prefix)
	if err != nil || bound.ID != started.ID || bound.Status != pairing.StatusPending || bound.WorkspaceID != uuid.Nil() {
		t.Fatalf("first Poll = (%+v, %v), want pending without workspace", bound, err)
	}

	// Repeating Poll with the same binding succeeds read-only; mismatched digest or prefix fails.
	repolled, err := env.pairings.Poll(deviceCtx, tenantID, started.ID, mat.proof[:], mat.tokenSHA[:], mat.prefix)
	if err != nil || repolled.Status != pairing.StatusPending {
		t.Fatalf("repeat Poll = (%+v, %v), want pending", repolled, err)
	}
	_, err = env.pairings.Poll(deviceCtx, tenantID, started.ID, mat.proof[:], otherMat.tokenSHA[:], mat.prefix)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	_, err = env.pairings.Poll(deviceCtx, tenantID, started.ID, mat.proof[:], mat.tokenSHA[:], otherMat.prefix)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	// Formatted user code normalizes case, spaces, and hyphens on Inspect and Approve.
	formattedCode := formatUserCodeForOwner(started.UserCode)
	inspected, err := env.pairings.Inspect(ownerCtx, tenantID, formattedCode)
	if err != nil || inspected.ID != started.ID || inspected.Status != pairing.StatusPending || inspected.WorkspaceID != uuid.Nil() {
		t.Fatalf("Inspect = (%+v, %v), want pending", inspected, err)
	}

	// Mismatched pairing ID cannot be approved or denied with someone else's user code.
	_, err = env.pairings.Approve(ownerCtx, tenantID, uuid.NewV7(), formattedCode, "Wrong ID")
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = env.pairings.Deny(ownerCtx, tenantID, uuid.NewV7(), formattedCode)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)

	approved, err := env.pairings.Approve(ownerCtx, tenantID, started.ID, formattedCode, "  Owner laptop  ")
	if err != nil || approved.ID != started.ID || approved.Status != pairing.StatusApproved || approved.WorkspaceID == uuid.Nil() {
		t.Fatalf("Approve = (%+v, %v), want approved with workspace ID", approved, err)
	}
	wsID := public.WorkspaceIDFromUUID(approved.WorkspaceID)

	// Consumed pairing cannot be approved again, denied, or cancelled into another outcome.
	_, err = env.pairings.Approve(ownerCtx, tenantID, started.ID, started.UserCode, "Replay")
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	_, err = env.pairings.Deny(ownerCtx, tenantID, started.ID, started.UserCode)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	cancelledAfter, err := env.pairings.Cancel(deviceCtx, tenantID, started.ID, mat.proof[:])
	if err != nil || cancelledAfter.Status != pairing.StatusApproved || cancelledAfter.WorkspaceID != approved.WorkspaceID {
		t.Fatalf("Cancel after approval = (%+v, %v), want preserved approved receipt", cancelledAfter, err)
	}
	if env.countWorkspaces(t, tenantID) != 1 || env.countCredentials(t, tenantID) != 1 {
		t.Fatal("consumed pairing created extra workspaces or credentials")
	}

	// Lost-reply recovery works via both original user code and device proof.
	byCode, err := env.pairings.Inspect(peerCtx, tenantID, started.UserCode)
	if err != nil || byCode.Status != pairing.StatusApproved || byCode.WorkspaceID != approved.WorkspaceID {
		t.Fatalf("Inspect receipt = (%+v, %v), want approved %s", byCode, err, approved.WorkspaceID)
	}
	byProof, err := env.pairings.Poll(deviceCtx, tenantID, started.ID, mat.proof[:], mat.tokenSHA[:], mat.prefix)
	if err != nil || byProof.Status != pairing.StatusApproved || byProof.WorkspaceID != approved.WorkspaceID {
		t.Fatalf("Poll receipt = (%+v, %v), want approved %s", byProof, err, approved.WorkspaceID)
	}

	// Bound machine credential authenticates with workspace:connect only.
	ac, err := env.creds.AuthenticateCredential(t.Context(), mat.token)
	if err != nil {
		t.Fatalf("AuthenticateCredential: %v", err)
	}
	if ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine || ac.TenantID != tenantID ||
		len(ac.Permissions) != 1 || ac.Permissions[0] != public.PermConnect {
		t.Fatalf("unexpected machine auth context: %+v", ac)
	}

	// Shared tenant members see the registered workspace and masked credential prefix.
	ws, err := env.registry.GetWorkspace(peerCtx, registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: wsID})
	if err != nil || ws.Name != "Owner laptop" || ws.Lifecycle != domain.Registered {
		t.Fatalf("GetWorkspace = (%+v, %v), want registered Owner laptop", ws, err)
	}
	storedCred, err := env.creds.GetCredential(peerCtx, credential.GetCredentialInput{TenantID: tenantID, WorkspaceID: wsID})
	if err != nil || storedCred.TokenPrefix != mat.prefix {
		t.Fatalf("GetCredential = (%+v, %v), want prefix %s", storedCred, err, mat.prefix)
	}

	// A second pairing cannot bind the already-bound machine credential digest.
	secondMat := newPairingMaterial(t)
	secondStarted, err := env.pairings.Start(deviceCtx, tenantID, secondMat.proofSHA[:])
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	_, err = env.pairings.Poll(deviceCtx, tenantID, secondStarted.ID, secondMat.proof[:], mat.tokenSHA[:], mat.prefix)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
}

func TestPairingTenantIsolationAndUniformPublicFailures(t *testing.T) {
	t.Parallel()
	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	suspendedTenant, deletedTenant, flagOffTenant, unknownTenant := uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	env := newPairingEnv(t, tenantA, tenantB, suspendedTenant, deletedTenant, flagOffTenant)

	suspendedAt := time.Now().UTC()
	env.tenants.setTenant(suspendedTenant, iampub.Tenant{Status: iampub.TenantActive, SuspendedAt: &suspendedAt})
	env.tenants.setTenant(deletedTenant, iampub.Tenant{Status: iampub.TenantPendingDeletion})
	env.flags.disable(flagOffTenant)

	// Unknown, suspended, deleting, and disabled tenants fail uniformly without creating rows.
	var firstMsg string
	for i, tenant := range []uuid.UUID{unknownTenant, suspendedTenant, deletedTenant, flagOffTenant} {
		mat := newPairingMaterial(t)
		_, err := env.pairings.Start(pairingAnonCtx(t.Context(), "198.51.100.20"), tenant, mat.proofSHA[:])
		ae := apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeNotFound)
		if i == 0 {
			firstMsg = ae.Message
		} else if ae.Message != firstMsg {
			t.Fatalf("tenant %s error message = %q, want uniform %q", tenant, ae.Message, firstMsg)
		}
		if env.countPairings(t, tenant) != 0 {
			t.Fatalf("ineligible tenant %s created a pairing row", tenant)
		}
	}

	// Tenant B cannot inspect, poll, cancel, approve, or deny tenant A's pairing.
	started, mat := env.startReady(t, tenantA, "198.51.100.21")
	tenantBCtx := tenantMember(t.Context(), tenantB)
	anonB := pairingAnonCtx(t.Context(), "198.51.100.22")

	otherMat := newPairingMaterial(t)
	_, pollMissingErr := env.pairings.Poll(anonB, tenantA, uuid.NewV7(), mat.proof[:], mat.tokenSHA[:], mat.prefix)
	_, cancelMissingErr := env.pairings.Cancel(anonB, tenantA, uuid.NewV7(), mat.proof[:])
	_, pollWrongProofErr := env.pairings.Poll(anonB, tenantA, started.ID, otherMat.proof[:], mat.tokenSHA[:], mat.prefix)
	_, cancelWrongProofErr := env.pairings.Cancel(anonB, tenantA, started.ID, otherMat.proof[:])
	_, pollFlagOffErr := env.pairings.Poll(anonB, flagOffTenant, started.ID, mat.proof[:], mat.tokenSHA[:], mat.prefix)
	_, cancelFlagOffErr := env.pairings.Cancel(anonB, flagOffTenant, started.ID, mat.proof[:])
	_, pollCrossErr := env.pairings.Poll(anonB, tenantB, started.ID, mat.proof[:], mat.tokenSHA[:], mat.prefix)
	_, cancelCrossErr := env.pairings.Cancel(anonB, tenantB, started.ID, mat.proof[:])
	assertUniformDeviceUnavailable(t, pollMissingErr, cancelMissingErr, pollWrongProofErr, cancelWrongProofErr, pollFlagOffErr, cancelFlagOffErr, pollCrossErr, cancelCrossErr)
	_, err := env.pairings.Inspect(tenantBCtx, tenantB, started.UserCode)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = env.pairings.Approve(tenantBCtx, tenantB, started.ID, started.UserCode, "Cross tenant")
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = env.pairings.Deny(tenantBCtx, tenantB, started.ID, started.UserCode)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)

	if env.storedPairingStatus(t, started.ID) != pairing.StatusPending || env.countWorkspaces(t, tenantB) != 0 {
		t.Fatal("cross-tenant operation mutated tenant A pairing or created a tenant B workspace")
	}

	// Bare role_app_tenant sees no rows and cannot insert across tenants.
	appConn := env.db.OpenConn(t, dbtest.RoleAppTenant)
	var visible int
	mustPairingOK(t, appConn.QueryRow(t.Context(), `SELECT count(*) FROM public.ws_workspace_pairings`).Scan(&visible))
	if visible != 0 {
		t.Fatalf("bare role_app_tenant saw %d pairing rows, want 0", visible)
	}
	crossErr := env.pools.App.WithinTenantTx(t.Context(), tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
		foreignMat := newPairingMaterial(t)
		codeSum := sha256.Sum256([]byte("ABCDEFGHJKLM"))
		_, insErr := env.store.CreatePairing(txCtx, tx, pairingCandidate(tenantA, foreignMat.proofSHA[:], codeSum[:]))
		return insErr
	})
	dbtest.AssertSQLState(t, crossErr, pgerrcode.InsufficientPrivilege)
}

func TestPairingMemberRevocationBeforeAndAfterApproval(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	env := newPairingEnv(t, tenantID)
	removedUser, remainingUser := uuid.NewV7(), uuid.NewV7()
	removedCtx := authctxtest.WithCustomer(t.Context(), removedUser, tenantID, public.PermUse)
	remainingCtx := authctxtest.WithCustomer(t.Context(), remainingUser, tenantID, public.PermUse)

	started, mat := env.startReady(t, tenantID, "198.51.100.30")
	env.tenants.removeMember(tenantID, removedUser)

	_, err := env.pairings.Inspect(removedCtx, tenantID, started.UserCode)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = env.pairings.Approve(removedCtx, tenantID, started.ID, started.UserCode, "Unauthorized")
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = env.pairings.Deny(removedCtx, tenantID, started.ID, started.UserCode)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if env.storedPairingStatus(t, started.ID) != pairing.StatusPending || env.countWorkspaces(t, tenantID) != 0 {
		t.Fatal("removed member altered pairing or created workspace")
	}

	// Approve with an active member, then remove that approver after commit.
	approver := uuid.NewV7()
	approverCtx := authctxtest.WithCustomer(t.Context(), approver, tenantID, public.PermUse)
	approved, err := env.pairings.Approve(approverCtx, tenantID, started.ID, started.UserCode, "Shared host")
	if err != nil || approved.Status != pairing.StatusApproved {
		t.Fatalf("Approve = (%+v, %v), want approved", approved, err)
	}
	env.tenants.removeMember(tenantID, approver)

	wsID := public.WorkspaceIDFromUUID(approved.WorkspaceID)
	_, err = env.registry.GetWorkspace(approverCtx, registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: wsID})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = env.pairings.Inspect(approverCtx, tenantID, started.UserCode)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)

	// Leaving the tenant after commit must not revoke the shared machine credential.
	if _, authErr := env.creds.AuthenticateCredential(t.Context(), mat.token); authErr != nil {
		t.Fatalf("shared credential stopped authenticating after approver left: %v", authErr)
	}
	if ws, getErr := env.registry.GetWorkspace(remainingCtx, registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: wsID}); getErr != nil || ws.ID != wsID {
		t.Fatalf("remaining member lost workspace access: (%+v, %v)", ws, getErr)
	}
}

func TestPairingConcurrentApproveDenyCancelYieldsOneOutcome(t *testing.T) {
	t.Parallel()

	t.Run("approve_vs_approve", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.NewV7()
		env := newPairingEnv(t, tenantID)
		started, _ := env.startReady(t, tenantID, "198.51.100.40")

		const callers = 4
		start := make(chan struct{})
		type outcome struct {
			res pairing.Result
			err error
		}
		results := make(chan outcome, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				ctx := tenantMember(t.Context(), tenantID)
				res, err := env.pairings.Approve(ctx, tenantID, started.ID, started.UserCode, "Host-"+string(rune('A'+idx)))
				results <- outcome{res: res, err: err}
			}(i)
		}
		close(start)
		wg.Wait()
		close(results)

		var okCount int
		var conflictCount int
		for out := range results {
			if out.err == nil && out.res.Status == pairing.StatusApproved {
				okCount++
				continue
			}
			_ = apperrtest.RequireCode(t, out.err, public.CodeConflict)
			conflictCount++
		}
		if okCount != 1 || conflictCount != callers-1 {
			t.Fatalf("concurrent approvals = %d ok, %d conflict; want 1 ok, %d conflict", okCount, conflictCount, callers-1)
		}
		if env.countWorkspaces(t, tenantID) != 1 || env.countCredentials(t, tenantID) != 1 {
			t.Fatal("concurrent approval created multiple workspaces or credentials")
		}
	})

	t.Run("approve_vs_deny", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.NewV7()
		env := newPairingEnv(t, tenantID)
		started, _ := env.startReady(t, tenantID, "198.51.100.41")

		start := make(chan struct{})
		approveErr := make(chan error, 1)
		denyErr := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, err := env.pairings.Approve(tenantMember(t.Context(), tenantID), tenantID, started.ID, started.UserCode, "Race")
			approveErr <- err
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := env.pairings.Deny(tenantMember(t.Context(), tenantID), tenantID, started.ID, started.UserCode)
			denyErr <- err
		}()
		close(start)
		wg.Wait()

		aErr, dErr := <-approveErr, <-denyErr
		switch env.storedPairingStatus(t, started.ID) {
		case pairing.StatusApproved:
			if aErr != nil {
				t.Fatalf("approved pairing returned approve error: %v", aErr)
			}
			_ = apperrtest.RequireCode(t, dErr, public.CodeConflict)
			if env.countWorkspaces(t, tenantID) != 1 || env.countCredentials(t, tenantID) != 1 {
				t.Fatal("approved pairing missing workspace or credential")
			}
		case pairing.StatusDenied:
			if dErr != nil {
				t.Fatalf("denied pairing returned deny error: %v", dErr)
			}
			_ = apperrtest.RequireCode(t, aErr, public.CodeConflict)
			if env.countWorkspaces(t, tenantID) != 0 || env.countCredentials(t, tenantID) != 0 {
				t.Fatal("denied pairing created workspace or credential")
			}
		default:
			t.Fatalf("unexpected final status: %s", env.storedPairingStatus(t, started.ID))
		}
	})

	t.Run("approve_vs_cancel", func(t *testing.T) {
		t.Parallel()
		tenantID := uuid.NewV7()
		env := newPairingEnv(t, tenantID)
		started, mat := env.startReady(t, tenantID, "198.51.100.42")

		start := make(chan struct{})
		approveErr := make(chan error, 1)
		cancelCh := make(chan struct {
			res pairing.Result
			err error
		}, 1)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, err := env.pairings.Approve(tenantMember(t.Context(), tenantID), tenantID, started.ID, started.UserCode, "Race")
			approveErr <- err
		}()
		go func() {
			defer wg.Done()
			<-start
			res, err := env.pairings.Cancel(pairingAnonCtx(t.Context(), "198.51.100.42"), tenantID, started.ID, mat.proof[:])
			cancelCh <- struct {
				res pairing.Result
				err error
			}{res: res, err: err}
		}()
		close(start)
		wg.Wait()

		aErr, cOut := <-approveErr, <-cancelCh
		if cOut.err != nil {
			t.Fatalf("Cancel returned unexpected error: %v", cOut.err)
		}
		switch env.storedPairingStatus(t, started.ID) {
		case pairing.StatusApproved:
			if aErr != nil || cOut.res.Status != pairing.StatusApproved || cOut.res.WorkspaceID == uuid.Nil() {
				t.Fatalf("approved race state mismatch: approveErr=%v cancel=%+v", aErr, cOut.res)
			}
			if env.countWorkspaces(t, tenantID) != 1 || env.countCredentials(t, tenantID) != 1 {
				t.Fatal("approved pairing missing workspace or credential")
			}
		case pairing.StatusCancelled:
			if cOut.res.Status != pairing.StatusCancelled {
				t.Fatalf("cancelled race returned %+v", cOut.res)
			}
			_ = apperrtest.RequireCode(t, aErr, public.CodeConflict)
			if env.countWorkspaces(t, tenantID) != 0 || env.countCredentials(t, tenantID) != 0 {
				t.Fatal("cancelled pairing created workspace or credential")
			}
		default:
			t.Fatalf("unexpected final status: %s", env.storedPairingStatus(t, started.ID))
		}
	})
}

func TestPairingDeniedAndCancelledCannotCreateWorkspace(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	env := newPairingEnv(t, tenantID)
	ownerCtx := tenantMember(t.Context(), tenantID)
	deviceCtx := pairingAnonCtx(t.Context(), "198.51.100.50")

	deniedStart, deniedMat := env.startReady(t, tenantID, "198.51.100.50")
	denied, err := env.pairings.Deny(ownerCtx, tenantID, deniedStart.ID, deniedStart.UserCode)
	if err != nil || denied.Status != pairing.StatusDenied || denied.WorkspaceID != uuid.Nil() {
		t.Fatalf("Deny = (%+v, %v), want denied without workspace", denied, err)
	}
	_, err = env.pairings.Approve(ownerCtx, tenantID, deniedStart.ID, deniedStart.UserCode, "Revive")
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	polledDenied, err := env.pairings.Poll(deviceCtx, tenantID, deniedStart.ID, deniedMat.proof[:], deniedMat.tokenSHA[:], deniedMat.prefix)
	if err != nil || polledDenied.Status != pairing.StatusDenied || polledDenied.WorkspaceID != uuid.Nil() {
		t.Fatalf("Poll denied = (%+v, %v), want denied", polledDenied, err)
	}

	cancelledStart, cancelledMat := env.startReady(t, tenantID, "198.51.100.50")
	cancelled, err := env.pairings.Cancel(deviceCtx, tenantID, cancelledStart.ID, cancelledMat.proof[:])
	if err != nil || cancelled.Status != pairing.StatusCancelled || cancelled.WorkspaceID != uuid.Nil() {
		t.Fatalf("Cancel = (%+v, %v), want cancelled without workspace", cancelled, err)
	}
	_, err = env.pairings.Approve(ownerCtx, tenantID, cancelledStart.ID, cancelledStart.UserCode, "Revive")
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	_, err = env.pairings.Deny(ownerCtx, tenantID, cancelledStart.ID, cancelledStart.UserCode)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	if env.countWorkspaces(t, tenantID) != 0 || env.countCredentials(t, tenantID) != 0 {
		t.Fatal("denied or cancelled pairing created a workspace or credential")
	}
}

func TestPairingExpiryAndReceiptRetentionWindow(t *testing.T) {
	t.Parallel()
	tenantID, otherTenant := uuid.NewV7(), uuid.NewV7()
	env := newPairingEnv(t, tenantID, otherTenant)
	ownerCtx := tenantMember(t.Context(), tenantID)
	deviceCtx := pairingAnonCtx(t.Context(), "198.51.100.60")

	// Expired pending row computes status=expired from DB clock without updating storage.
	expiredStart, expiredMat := env.startReady(t, tenantID, "198.51.100.60")
	env.shiftPairingExpiry(t, expiredStart.ID, "-1 second")

	polled, err := env.pairings.Poll(deviceCtx, tenantID, expiredStart.ID, expiredMat.proof[:], expiredMat.tokenSHA[:], expiredMat.prefix)
	if err != nil || polled.Status != pairing.StatusExpired {
		t.Fatalf("Poll expired = (%+v, %v), want expired", polled, err)
	}
	inspected, err := env.pairings.Inspect(ownerCtx, tenantID, expiredStart.UserCode)
	if err != nil || inspected.Status != pairing.StatusExpired {
		t.Fatalf("Inspect expired = (%+v, %v), want expired", inspected, err)
	}
	cancelled, err := env.pairings.Cancel(deviceCtx, tenantID, expiredStart.ID, expiredMat.proof[:])
	if err != nil || cancelled.Status != pairing.StatusExpired {
		t.Fatalf("Cancel expired = (%+v, %v), want expired", cancelled, err)
	}
	_, err = env.pairings.Approve(ownerCtx, tenantID, expiredStart.ID, expiredStart.UserCode, "Late")
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	_, err = env.pairings.Deny(ownerCtx, tenantID, expiredStart.ID, expiredStart.UserCode)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if env.storedPairingStatus(t, expiredStart.ID) != pairing.StatusPending {
		t.Fatal("reading an expired pairing unexpectedly mutated stored status")
	}

	// Unbound expired pairing cannot be bound on Poll.
	unboundMat := newPairingMaterial(t)
	unboundStart, err := env.pairings.Start(deviceCtx, tenantID, unboundMat.proofSHA[:])
	if err != nil {
		t.Fatalf("Start unbound: %v", err)
	}
	env.shiftPairingExpiry(t, unboundStart.ID, "-1 second")
	unboundPolled, err := env.pairings.Poll(deviceCtx, tenantID, unboundStart.ID, unboundMat.proof[:], unboundMat.tokenSHA[:], unboundMat.prefix)
	if err != nil || unboundPolled.Status != pairing.StatusExpired {
		t.Fatalf("Poll expired unbound = (%+v, %v), want expired", unboundPolled, err)
	}

	// Completed receipt remains readable for 24 hours, then becomes not found.
	doneStart, doneMat := env.startReady(t, tenantID, "198.51.100.60")
	approved, err := env.pairings.Approve(ownerCtx, tenantID, doneStart.ID, doneStart.UserCode, "Retained")
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	env.shiftPairingResolvedAt(t, doneStart.ID, "-23 hours")
	receipt, err := env.pairings.Inspect(ownerCtx, tenantID, doneStart.UserCode)
	if err != nil || receipt.Status != pairing.StatusApproved || receipt.WorkspaceID != approved.WorkspaceID {
		t.Fatalf("Inspect within 24h = (%+v, %v), want approved receipt", receipt, err)
	}
	env.shiftPairingResolvedAt(t, doneStart.ID, "-25 hours")
	_, err = env.pairings.Inspect(ownerCtx, tenantID, doneStart.UserCode)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, pollAgedReceiptErr := env.pairings.Poll(deviceCtx, tenantID, doneStart.ID, doneMat.proof[:], doneMat.tokenSHA[:], doneMat.prefix)
	_, cancelAgedReceiptErr := env.pairings.Cancel(deviceCtx, tenantID, doneStart.ID, doneMat.proof[:])

	// Expired pending row past the 24-hour window is hidden and opportunistically pruned on tenant writes.
	otherStart, _ := env.startReady(t, otherTenant, "198.51.100.61")
	env.shiftPairingExpiry(t, expiredStart.ID, "-25 hours")
	_, err = env.pairings.Inspect(ownerCtx, tenantID, expiredStart.UserCode)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, pollAgedPendingErr := env.pairings.Poll(deviceCtx, tenantID, expiredStart.ID, expiredMat.proof[:], expiredMat.tokenSHA[:], expiredMat.prefix)
	_, cancelAgedPendingErr := env.pairings.Cancel(deviceCtx, tenantID, expiredStart.ID, expiredMat.proof[:])
	_, pollNoRowErr := env.pairings.Poll(deviceCtx, tenantID, uuid.NewV7(), expiredMat.proof[:], expiredMat.tokenSHA[:], expiredMat.prefix)
	_, cancelNoRowErr := env.pairings.Cancel(deviceCtx, tenantID, uuid.NewV7(), expiredMat.proof[:])
	assertUniformDeviceUnavailable(t, pollAgedReceiptErr, cancelAgedReceiptErr, pollAgedPendingErr, cancelAgedPendingErr, pollNoRowErr, cancelNoRowErr)
	freshMat := newPairingMaterial(t)
	if _, err = env.pairings.Start(deviceCtx, tenantID, freshMat.proofSHA[:]); err != nil {
		t.Fatalf("Start triggering prune: %v", err)
	}
	if env.storedPairingStatus(t, otherStart.ID) != pairing.StatusPending {
		t.Fatal("tenant A prune affected tenant B pairing")
	}
}

func assertUniformDeviceUnavailable(t *testing.T, errs ...error) {
	t.Helper()
	var ref *apperr.Error
	for i, err := range errs {
		ae := apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeNotFound)
		if i == 0 {
			ref = ae
			continue
		}
		if ae.Kind != ref.Kind || ae.Code != ref.Code || ae.Message != ref.Message {
			t.Fatalf("error[%d] = (%v,%q,%q), want uniform (%v,%q,%q)", i, ae.Kind, ae.Code, ae.Message, ref.Kind, ref.Code, ref.Message)
		}
	}
}

func TestPairingDatabasePrivilegesAndReadOnlyColumns(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	env := newPairingEnv(t, tenantID)
	started, _ := env.startReady(t, tenantID, "198.51.100.70")
	ctx := t.Context()

	// Table enforces forced RLS.
	su := env.db.OpenSuperuser(t)
	var rls, forced bool
	mustPairingOK(t, su.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = 'public.ws_workspace_pairings'::regclass`).Scan(&rls, &forced))
	if !rls || !forced {
		t.Fatalf("ws_workspace_pairings RLS=%t forced=%t, want true/true", rls, forced)
	}

	// role_worker and role_admin_rw hold zero privileges on ws_workspace_pairings.
	for _, role := range []string{dbtest.RoleWorker, dbtest.RoleAdminRW} {
		var allowed bool
		mustPairingOK(t, su.QueryRow(ctx, `SELECT
			has_any_column_privilege($1::name, 'public.ws_workspace_pairings', 'SELECT') OR
			has_any_column_privilege($1::name, 'public.ws_workspace_pairings', 'INSERT') OR
			has_any_column_privilege($1::name, 'public.ws_workspace_pairings', 'UPDATE') OR
			has_table_privilege($1::name, 'public.ws_workspace_pairings', 'DELETE')`, role).Scan(&allowed))
		if allowed {
			t.Fatalf("%s unexpectedly holds privileges on public.ws_workspace_pairings", role)
		}
	}

	// Read-only roles can read non-sensitive columns but cannot read digests or write.
	adminROConn := env.db.OpenConn(t, dbtest.RoleAdminRO)
	var adminCount int
	mustPairingOK(t, adminROConn.QueryRow(ctx, `SELECT count(id) FROM public.ws_workspace_pairings`).Scan(&adminCount))
	if adminCount < 1 {
		t.Fatalf("%s saw %d pairing rows, want >= 1", dbtest.RoleAdminRO, adminCount)
	}
	for _, secretCol := range []string{"proof_sha256", "code_sha256", "token_sha256"} {
		var dummy []byte
		err := adminROConn.QueryRow(ctx, `SELECT `+secretCol+` FROM public.ws_workspace_pairings LIMIT 1`).Scan(&dummy)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}

	// role_system_ro is NOLOGIN and assumed by role_worker inside a transaction.
	workerConn := env.db.OpenConn(t, dbtest.RoleWorker)
	tx, err := workerConn.Begin(ctx)
	mustPairingOK(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL ROLE `+dbtest.RoleSystemRO)
	mustPairingOK(t, err)
	var sysCount int
	mustPairingOK(t, tx.QueryRow(ctx, `SELECT count(id) FROM public.ws_workspace_pairings`).Scan(&sysCount))
	if sysCount < 1 {
		t.Fatalf("%s saw %d pairing rows, want >= 1", dbtest.RoleSystemRO, sysCount)
	}
	for _, role := range []string{dbtest.RoleAdminRO, dbtest.RoleSystemRO} {
		for _, secretCol := range []string{"proof_sha256", "code_sha256", "token_sha256"} {
			var canSelect bool
			mustPairingOK(t, su.QueryRow(ctx, `SELECT has_column_privilege($1::name, 'public.ws_workspace_pairings', $2, 'SELECT')`, role, secretCol).Scan(&canSelect))
			if canSelect {
				t.Fatalf("%s unexpectedly has SELECT privilege on %s", role, secretCol)
			}
		}
		var writable bool
		mustPairingOK(t, su.QueryRow(ctx, `SELECT
			has_any_column_privilege($1::name, 'public.ws_workspace_pairings', 'INSERT') OR
			has_any_column_privilege($1::name, 'public.ws_workspace_pairings', 'UPDATE') OR
			has_table_privilege($1::name, 'public.ws_workspace_pairings', 'DELETE')`, role).Scan(&writable))
		if writable {
			t.Fatalf("%s unexpectedly holds write privileges on public.ws_workspace_pairings", role)
		}
	}

	// role_app_tenant cannot update immutable pairing identity or digest columns.
	appConn := env.db.OpenConn(t, dbtest.RoleAppTenant)
	for _, stmt := range []string{
		`UPDATE public.ws_workspace_pairings SET proof_sha256 = sha256('x'::bytea) WHERE id = $1`,
		`UPDATE public.ws_workspace_pairings SET code_sha256 = sha256('x'::bytea) WHERE id = $1`,
		`UPDATE public.ws_workspace_pairings SET expires_at = clock_timestamp() WHERE id = $1`,
		`UPDATE public.ws_workspace_pairings SET environment = 'live' WHERE id = $1`,
	} {
		_, err := appConn.Exec(ctx, stmt, started.ID)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
}

func TestPairingTransportBoundariesAndSecretHygiene(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	env := newPairingEnv(t, tenantID)
	memberID := uuid.NewV7()
	member := authctxtest.Customer(memberID, tenantID, public.PermUse)
	pat := authctxtest.Machine(memberID, tenantID, authctx.CredentialPAT, public.PermUse)
	key := authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialIssuerID = memberID
	staff := authctxtest.Staff(uuid.NewV7(), "ADMIN", authctx.StaffWrite)
	machine := authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialMachine, public.PermConnect)

	principals := map[string]authctx.AuthContext{
		"Bearer member":  member,
		"Bearer pat":     pat,
		"Bearer key":     key,
		"Bearer staff":   staff,
		"Bearer machine": machine,
	}
	strictAuth := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		if r == nil {
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}
		raw := r.Header.Get(httpkit.HeaderAuthorization)
		if raw == "" {
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}
		if ac, ok := principals[raw]; ok {
			return ac, nil
		}
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid token")
	})
	edge := rpckittest.NewEdgeServer(t, transport.NewPairingHandler(env.pairings).RegisterBusiness, rpckittest.WithAuthenticator(strictAuth))
	anonClient := workspacev1connect.NewWorkspacePairingServiceClient(edge.ConnectClient())

	mat := newPairingMaterial(t)
	tenantTypeID := iampub.TenantIDFromUUID(tenantID).String()

	// Identified callers and arbitrary Authorization headers are rejected on public RPCs.
	for _, tc := range []struct {
		principal string
		wantCode  connect.Code
	}{
		{principal: "member", wantCode: connect.CodePermissionDenied},
		{principal: "pat", wantCode: connect.CodePermissionDenied},
		{principal: "key", wantCode: connect.CodePermissionDenied},
		{principal: "staff", wantCode: connect.CodePermissionDenied},
		{principal: "machine", wantCode: connect.CodePermissionDenied},
		{principal: "invalid-token", wantCode: connect.CodeUnauthenticated},
	} {
		client := workspacev1connect.NewWorkspacePairingServiceClient(terminalTestClient(edge, tc.principal))
		_, err := client.StartPairing(t.Context(), &workspacev1.StartPairingRequest{
			TenantId: tenantTypeID, ProofSha256: mat.proofSHA[:],
		})
		rpckittest.RequireCode(t, err, tc.wantCode, "")
	}

	// Anonymous StartPairing -> PollPairing works and sets Cache-Control: no-store.
	startReq := &workspacev1.StartPairingRequest{TenantId: tenantTypeID, ProofSha256: mat.proofSHA[:]}
	startResp, err := anonClient.StartPairing(t.Context(), startReq)
	if err != nil {
		t.Fatalf("StartPairing: %v", err)
	}
	if !strings.HasPrefix(startResp.GetPairingId(), "wpr_") || startResp.GetEnvironment() != iampub.EnvTest || len(startResp.GetUserCode()) != 12 {
		t.Fatalf("unexpected StartPairingResponse: %+v", startResp)
	}
	assertNoStoreHeader(t, edge.Client(), edge.URL()+workspacev1connect.WorkspacePairingServiceStartPairingProcedure)

	pollResp, err := anonClient.PollPairing(t.Context(), &workspacev1.PollPairingRequest{
		TenantId: tenantTypeID, PairingId: startResp.GetPairingId(),
		Proof: mat.proof[:], TokenSha256: mat.tokenSHA[:], TokenPrefix: mat.prefix,
	})
	if err != nil || pollResp.GetPairing().GetStatus() != workspacev1.PairingStatus_PAIRING_STATUS_PENDING || pollResp.GetPairing().GetWorkspaceId() != "" {
		t.Fatalf("PollPairing = (%+v, %v), want pending without workspace_id", pollResp, err)
	}

	// Non-session principals and anonymous callers cannot call Inspect/Approve/Deny.
	for _, principal := range []string{"", "pat", "key", "staff", "machine"} {
		client := anonClient
		wantCode := connect.CodePermissionDenied
		if principal != "" {
			client = workspacev1connect.NewWorkspacePairingServiceClient(terminalTestClient(edge, principal))
		} else {
			wantCode = connect.CodeUnauthenticated
		}
		_, err = client.InspectPairing(t.Context(), &workspacev1.InspectPairingRequest{UserCode: startResp.GetUserCode()})
		rpckittest.RequireCode(t, err, wantCode, "")
		_, err = client.ApprovePairing(t.Context(), &workspacev1.ApprovePairingRequest{
			UserCode: startResp.GetUserCode(), PairingId: startResp.GetPairingId(), Name: "Denied",
		})
		rpckittest.RequireCode(t, err, wantCode, "")
		_, err = client.DenyPairing(t.Context(), &workspacev1.DenyPairingRequest{
			UserCode: startResp.GetUserCode(), PairingId: startResp.GetPairingId(),
		})
		rpckittest.RequireCode(t, err, wantCode, "")
	}

	// Invalid input errors must not echo supplied codes or tokens.
	sessionClient := workspacev1connect.NewWorkspacePairingServiceClient(terminalTestClient(edge, "member"))
	const badCode = "SECRET-CODE-99999"
	_, err = sessionClient.InspectPairing(t.Context(), &workspacev1.InspectPairingRequest{UserCode: badCode})
	if err == nil || strings.Contains(err.Error(), badCode) {
		t.Fatalf("InspectPairing error leaked or missed invalid code: %v", err)
	}

	// Valid login session approves and receives wpr_ / wks_ TypeIDs.
	approveResp, err := sessionClient.ApprovePairing(t.Context(), &workspacev1.ApprovePairingRequest{
		UserCode: formatUserCodeForOwner(startResp.GetUserCode()), PairingId: startResp.GetPairingId(), Name: "RPC host",
	})
	if err != nil {
		t.Fatalf("ApprovePairing: %v", err)
	}
	if approveResp.GetPairing().GetStatus() != workspacev1.PairingStatus_PAIRING_STATUS_APPROVED ||
		!strings.HasPrefix(approveResp.GetPairing().GetWorkspaceId(), "wks_") {
		t.Fatalf("unexpected ApprovePairingResponse: %+v", approveResp)
	}
}

func pairingCandidate(tenant uuid.UUID, proofSHA, codeSHA []byte) store.Pairing {
	return store.Pairing{
		ID:          uuid.NewV7(),
		TenantID:    tenant,
		ProofSHA256: proofSHA,
		CodeSHA256:  codeSHA,
		Environment: iampub.EnvTest,
		Status:      pairing.StatusPending,
	}
}

func mustPairingOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func assertNoStoreHeader(t *testing.T, httpClient *http.Client, url string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got := resp.Header.Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("Cache-Control for %s = %q, want %q", url, got, httpkit.CacheControlNoStore)
	}
}

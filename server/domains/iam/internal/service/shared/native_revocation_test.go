package shared_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestNativeRevocationCoordinatorHooksOrderingRollbackAndIsolatedEviction(t *testing.T) {
	t.Parallel()

	var trace []string
	hook1 := func(_ context.Context, _ db.GlobalTx, target iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
		trace = append(trace, "tx1:"+target.SessionID.String())
		return func(context.Context) error {
			trace = append(trace, "post1:"+target.SessionID.String())
			return errors.New("best-effort listener failure")
		}, nil
	}
	hook2 := func(_ context.Context, _ db.GlobalTx, target iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
		trace = append(trace, "tx2:"+target.SessionID.String())
		return func(context.Context) error {
			trace = append(trace, "post2:"+target.SessionID.String())
			return nil
		}, nil
	}

	neg := store.NewLocalNegativeCache()
	coord := shared.NewNativeRevocationCoordinator(nil, []iamspi.NativeSessionRevocationHook{nil, hook1, hook2}, neg, nil)

	session1 := public.NewSessionID()
	session2 := public.NewSessionID()
	userID := public.NewUserID()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	cbs, err := coord.RunNativeRevocationHooksTx(t.Context(), dbtest.FakeGlobalTx(), []iamspi.NativeSessionRevocationTarget{
		{SessionID: session1, UserID: userID, LinkTenantID: public.NewTenantID(), RevokedAt: now},
	})
	if err != nil {
		t.Fatalf("RunNativeRevocationHooksTx: %v", err)
	}
	if len(cbs) != 2 {
		t.Fatalf("post-commit callback count = %d, want 2", len(cbs))
	}
	// Post-commit callbacks must NOT have executed before RunPostCommit.
	if !slices.Equal(trace, []string{"tx1:" + session1.String(), "tx2:" + session1.String()}) {
		t.Fatalf("pre-commit trace = %v", trace)
	}

	revokedDigest := []byte("0123456789abcdef0123456789abcdef")
	siblingDigest := []byte("fedcba9876543210fedcba9876543210")
	coord.RunPostCommit(t.Context(), []store.RevokedSessionInfo{
		{ID: session1.UUID(), UserID: userID, SessionSource: domain.SessionSourceNative, TokenSHA256: revokedDigest},
	}, cbs)

	// Post-commit callbacks run in order and a best-effort failure on hook1 must not skip hook2.
	wantTrace := []string{
		"tx1:" + session1.String(),
		"tx2:" + session1.String(),
		"post1:" + session1.String(),
		"post2:" + session1.String(),
	}
	if !slices.Equal(trace, wantTrace) {
		t.Fatalf("post-commit trace = %v, want %v", trace, wantTrace)
	}
	// Only the revoked native root grant digest is evicted; sibling device and browser cache keys remain clean.
	if !neg.IsMissing(t.Context(), shared.NativeRootGrantCacheKey(revokedDigest)) {
		t.Fatal("expected revoked native root grant digest to be marked missing")
	}
	if neg.IsMissing(t.Context(), shared.NativeRootGrantCacheKey(siblingDigest)) {
		t.Fatal("sibling native device digest must not be evicted")
	}
	if neg.IsMissing(t.Context(), shared.CredentialCacheKey(authctx.CredentialSession, revokedDigest)) {
		t.Fatal("browser session negative cache namespace must stay isolated from native root grants")
	}

	// A hook error aborts hook execution immediately and returns no post-commit callbacks.
	boom := errors.New("workspace link revoke failed")
	failing := shared.NewNativeRevocationCoordinator(nil, []iamspi.NativeSessionRevocationHook{
		func(context.Context, db.GlobalTx, iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
			return nil, boom
		},
		func(context.Context, db.GlobalTx, iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
			t.Fatal("subsequent hook must not run after earlier hook error")
			return nil, boom
		},
	}, neg, nil)
	gotCBs, hookErr := failing.RunNativeRevocationHooksTx(t.Context(), dbtest.FakeGlobalTx(), []iamspi.NativeSessionRevocationTarget{
		{SessionID: session2, UserID: userID, RevokedAt: now},
	})
	if !errors.Is(hookErr, boom) || len(gotCBs) != 0 {
		t.Fatalf("failing hook = (%d cbs, %v), want (0, boom)", len(gotCBs), hookErr)
	}
}

func TestPolicyNeverGrantsNativeSessionManageToAccountOrTenantRoles(t *testing.T) {
	t.Parallel()

	pol := shared.NewPolicy(nil, public.EnvLive)
	if slices.Contains(pol.AccountPerms(), public.PermNativeSessionManage) {
		t.Fatal("AccountPerms must never include exclusive native root permission")
	}
	for _, role := range []public.Role{public.RoleOwner, public.RoleAdmin, public.RoleMember} {
		if slices.Contains(pol.RolePermissions(role), public.PermNativeSessionManage) {
			t.Fatalf("RolePermissions(%s) must never include exclusive native root permission", role)
		}
	}
	_ = uuid.Nil()
}

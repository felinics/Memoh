package pairing

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type fakeTenants struct {
	tenants map[uuid.UUID]iampub.Tenant
}

type recordingLimiter struct {
	keys       []string
	allowed    bool
	retryAfter time.Duration
	err        error
}

func (f *fakeTenants) GetTenantByIDGlobal(_ context.Context, id iampub.TenantID) (iampub.Tenant, error) {
	t, ok := f.tenants[id.UUID()]
	if !ok {
		return iampub.Tenant{}, apperr.New(apperr.KindNotFound, "iam.not_found", "tenant not found")
	}
	return t, nil
}

func (f *fakeTenants) HasMemberPermissionTx(context.Context, db.Reader, iampub.TenantActor, authctx.Permission) (bool, error) {
	return false, errors.New("unexpected database member check")
}

func (f *fakeTenants) LockMemberForPermissionTx(context.Context, db.Tx, iampub.TenantActor, authctx.Permission) (bool, error) {
	return false, errors.New("unexpected database member lock")
}

func (l *recordingLimiter) Allow(_ context.Context, key string, limit int64, _ time.Duration) (redis.RateLimitResult, error) {
	l.keys = append(l.keys, key)
	if l.err != nil {
		return redis.RateLimitResult{}, l.err
	}
	if !l.allowed {
		return redis.RateLimitResult{Allowed: false, RetryAfter: l.retryAfter}, nil
	}
	return redis.RateLimitResult{Allowed: true, Remaining: limit}, nil
}

func newUnitService(enabled bool, tenants *fakeTenants, limiter redis.RateLimiter) *Service {
	var rules []flags.ReleaseRule
	if enabled {
		rules = append(rules, flags.ReleaseRule{
			Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints,
		})
	}
	base := shared.New(shared.Deps{
		Members: tenants,
		Store:   store.New(),
		Flags:   flags.NewStore(nil, rules),
		Now:     func() time.Time { return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC) },
	})
	return New(base, tenants, iampub.EnvTest, limiter)
}

func newProofAndToken(t *testing.T, env string) ([]byte, []byte, []byte, string) {
	t.Helper()
	proof := bytes.Repeat([]byte{0xAB}, proofLen)
	sum := sha256.Sum256(proof)
	_, prefix, tokSum, err := crypto.GenerateStructuredToken("mc_wk_"+env, 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken: %v", err)
	}
	return proof, sum[:], tokSum[:], prefix
}

func anonCtx(t *testing.T, ip string) context.Context {
	t.Helper()
	return authctx.WithClientMeta(t.Context(), authctx.ClientMeta{ClientIP: ip})
}

func sessionCtx(t *testing.T, user, tenant uuid.UUID, ip string) context.Context {
	t.Helper()
	return authctx.WithClientMeta(authctxtest.WithCustomer(t.Context(), user, tenant, public.PermUse), authctx.ClientMeta{ClientIP: ip})
}

func TestPublicEndpointsUniformTenantFailures(t *testing.T) {
	t.Parallel()
	proof, proofSHA, tokenSHA, prefix := newProofAndToken(t, iampub.EnvTest)
	suspendedAt := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	baseTenant := uuid.NewV7()

	cases := []struct {
		name    string
		tenant  uuid.UUID
		enabled bool
		record  *iampub.Tenant
	}{
		{name: "missing tenant", tenant: uuid.NewV7(), enabled: true},
		{
			name: "inactive tenant", tenant: baseTenant, enabled: true,
			record: &iampub.Tenant{ID: iampub.TenantIDFromUUID(baseTenant), Status: iampub.TenantPendingDeletion},
		},
		{
			name: "suspended tenant", tenant: baseTenant, enabled: true,
			record: &iampub.Tenant{ID: iampub.TenantIDFromUUID(baseTenant), Status: iampub.TenantActive, SuspendedAt: &suspendedAt},
		},
		{
			name: "flag disabled", tenant: baseTenant, enabled: false,
			record: &iampub.Tenant{ID: iampub.TenantIDFromUUID(baseTenant), Status: iampub.TenantActive},
		},
	}

	var refStart, refPoll, refCancel *apperr.Error
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenants := &fakeTenants{tenants: map[uuid.UUID]iampub.Tenant{}}
			if tc.record != nil {
				tenants.tenants[tc.tenant] = *tc.record
			}
			svc := newUnitService(tc.enabled, tenants, redistest.NewFakeRateLimiter(true))
			id := uuid.NewV7()
			_, sErr := svc.Start(anonCtx(t, "198.51.100.1"), tc.tenant, proofSHA)
			_, pErr := svc.Poll(anonCtx(t, "198.51.100.1"), tc.tenant, id, proof, tokenSHA, prefix)
			_, cErr := svc.Cancel(anonCtx(t, "198.51.100.1"), tc.tenant, id, proof)
			se := apperrtest.RequireError(t, sErr, apperr.KindNotFound, public.CodeNotFound)
			pe := apperrtest.RequireError(t, pErr, apperr.KindNotFound, public.CodeNotFound)
			ce := apperrtest.RequireError(t, cErr, apperr.KindNotFound, public.CodeNotFound)
			if i == 0 {
				refStart, refPoll, refCancel = se, pe, ce
				return
			}
			if se.Message != refStart.Message || pe.Message != refPoll.Message || ce.Message != refCancel.Message {
				t.Fatalf("failure messages diverged: %q/%q/%q", se.Message, pe.Message, ce.Message)
			}
		})
	}

	// Device lookup misses map to the exact same unavailable error without masking non-NotFound failures.
	miss := apperrtest.RequireError(t, normalizeDeviceLookupError(public.ErrNotFound()), apperr.KindNotFound, public.CodeNotFound)
	if miss.Kind != refPoll.Kind || miss.Code != refPoll.Code || miss.Message != refPoll.Message {
		t.Fatalf("lookup miss error = (%v,%q,%q), want (%v,%q,%q)", miss.Kind, miss.Code, miss.Message, refPoll.Kind, refPoll.Code, refPoll.Message)
	}
	for _, passErr := range []error{
		apperr.New(apperr.KindDependency, public.CodeStoreFailed, "db down"),
		apperr.New(apperr.KindInternal, public.CodeStoreFailed, "internal failure"),
		context.Canceled,
	} {
		if got := normalizeDeviceLookupError(passErr); !errors.Is(got, passErr) {
			t.Fatalf("normalizeDeviceLookupError(%v) = %v, want original error", passErr, got)
		}
	}
}

func TestPublicEndpointsRejectIdentifiedCallerAndBadInputs(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	tenants := &fakeTenants{tenants: map[uuid.UUID]iampub.Tenant{
		tenant: {ID: iampub.TenantIDFromUUID(tenant), Status: iampub.TenantActive},
	}}
	svc := newUnitService(true, tenants, redistest.NewFakeRateLimiter(true))
	proof, proofSHA, tokenSHA, prefix := newProofAndToken(t, iampub.EnvTest)
	idCtx := sessionCtx(t, member, tenant, "198.51.100.5")

	_, err := svc.Start(idCtx, tenant, proofSHA)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	_, err = svc.Poll(idCtx, tenant, uuid.NewV7(), proof, tokenSHA, prefix)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	_, err = svc.Cancel(idCtx, tenant, uuid.NewV7(), proof)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)

	ctx := anonCtx(t, "198.51.100.5")
	_, err = svc.Start(ctx, uuid.Nil(), proofSHA)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Start(ctx, tenant, proof[:16])
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Poll(ctx, tenant, uuid.Nil(), proof, tokenSHA, prefix)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Poll(ctx, tenant, uuid.NewV7(), proof[:16], tokenSHA, prefix)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Poll(ctx, tenant, uuid.NewV7(), proof, tokenSHA[:16], prefix)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Cancel(ctx, tenant, uuid.Nil(), proof)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Cancel(ctx, tenant, uuid.NewV7(), proof[:16])
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	for _, badPrefix := range []string{"", "ABCDEF", "mc_wk_live_ABCDEF", "mc_wk_test_abcdef", "mc_wk_test_ABCDE", "mc_wk_test_ABCDEFG", "mc_wk_test_ABCDE1", "mc_wk_test_ABCDE0"} {
		_, err = svc.Poll(ctx, tenant, uuid.NewV7(), proof, tokenSHA, badPrefix)
		ae := apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		if badPrefix != "" && strings.Contains(ae.Message, badPrefix) {
			t.Fatalf("error echoed bad token prefix %q", badPrefix)
		}
	}

	badEnvSvc := New(svc.Base, tenants, "", redistest.NewFakeRateLimiter(true))
	_, err = badEnvSvc.Start(ctx, tenant, proofSHA)
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
	_, err = badEnvSvc.Poll(ctx, tenant, uuid.NewV7(), proof, tokenSHA, prefix)
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
}

func TestOwnerMethodsRejectUnauthorizedAndInvalidInputsBeforeTx(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	code := rand.Text()[:userCodeLen]
	id := uuid.NewV7()
	svc := newUnitService(true, &fakeTenants{}, redistest.NewFakeRateLimiter(true))

	pat := authctxtest.Machine(member, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), member

	for name, ctx := range map[string]context.Context{
		"anonymous":    anonCtx(t, "198.51.100.2"),
		"pat":          authctx.WithContext(t.Context(), pat),
		"tenant key":   authctx.WithContext(t.Context(), key),
		"other tenant": sessionCtx(t, member, uuid.NewV7(), "198.51.100.2"),
		"no scope":     authctx.WithClientMeta(authctxtest.WithCustomer(t.Context(), member, tenant), authctx.ClientMeta{ClientIP: "198.51.100.2"}),
	} {
		t.Run(name, func(t *testing.T) {
			_, iErr := svc.Inspect(ctx, tenant, code)
			_, aErr := svc.Approve(ctx, tenant, id, code, "ws")
			_, dErr := svc.Deny(ctx, tenant, id, code)
			if iErr == nil || aErr == nil || dErr == nil {
				t.Fatalf("expected denial, got inspect=%v approve=%v deny=%v", iErr, aErr, dErr)
			}
		})
	}

	ownerCtx := sessionCtx(t, member, tenant, "198.51.100.2")
	disabledSvc := newUnitService(false, &fakeTenants{}, redistest.NewFakeRateLimiter(true))
	_, err := disabledSvc.Inspect(ownerCtx, tenant, code)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeFeatureBlocked)

	_, err = svc.Approve(ownerCtx, tenant, uuid.Nil(), code, "ws")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Deny(ownerCtx, tenant, uuid.Nil(), code)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Approve(ownerCtx, tenant, id, code, "   ")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.Inspect(ownerCtx, tenant, "bad-code-0189")
	ae := apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	if strings.Contains(ae.Message, "bad-code-0189") {
		t.Fatalf("error echoed bad user code: %q", ae.Message)
	}

	badEnvSvc := New(svc.Base, &fakeTenants{}, "", redistest.NewFakeRateLimiter(true))
	_, err = badEnvSvc.Approve(ownerCtx, tenant, id, code, "ws")
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
}

func TestRateLimitHashesKeysAndFailsClosed(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	code := rand.Text()[:userCodeLen]
	tenants := &fakeTenants{tenants: map[uuid.UUID]iampub.Tenant{
		tenant: {ID: iampub.TenantIDFromUUID(tenant), Status: iampub.TenantActive},
	}}
	proof, proofSHA, tokenSHA, prefix := newProofAndToken(t, iampub.EnvTest)

	rec := &recordingLimiter{allowed: false, retryAfter: 3 * time.Second}
	svc := newUnitService(true, tenants, rec)
	rawIP := "::ffff:198.51.100.99"
	anon := anonCtx(t, rawIP)
	owner := sessionCtx(t, member, tenant, rawIP)

	for _, call := range []func() error{
		func() error { _, err := svc.Start(anon, tenant, proofSHA); return err },
		func() error { _, err := svc.Poll(anon, tenant, uuid.NewV7(), proof, tokenSHA, prefix); return err },
		func() error { _, err := svc.Cancel(anon, tenant, uuid.NewV7(), proof); return err },
		func() error { _, err := svc.Inspect(owner, tenant, code); return err },
		func() error { _, err := svc.Approve(owner, tenant, uuid.NewV7(), code, "ws"); return err },
		func() error { _, err := svc.Deny(owner, tenant, uuid.NewV7(), code); return err },
	} {
		err := call()
		ae := apperrtest.RequireError(t, err, apperr.KindRateLimited, "")
		if ae.RetryAfter != 3*time.Second || strings.Contains(ae.Message, rawIP) || strings.Contains(ae.Message, tenant.String()) {
			t.Fatalf("unexpected rate limit error: %+v", ae)
		}
	}
	wantIPKey := ":" + crypto.SHA256Hex("198.51.100.99")
	for _, key := range rec.keys {
		if strings.Contains(key, "198.51.100.99") || strings.Contains(key, tenant.String()) || !strings.HasSuffix(key, wantIPKey) {
			t.Fatalf("rate limit key was not normalized and hashed: %q", key)
		}
	}

	rec.err = errors.New("redis down")
	_, err := svc.Start(anon, tenant, proofSHA)
	ae := apperrtest.RequireError(t, err, apperr.KindDependency, public.CodeStoreFailed)
	if !ae.Retryable {
		t.Fatalf("limiter outage should be retryable: %+v", ae)
	}

	nilLimiterSvc := newUnitService(true, tenants, nil)
	_, err = nilLimiterSvc.Start(anon, tenant, proofSHA)
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
}

func TestUserCodeNormalizationAndResultProjection(t *testing.T) {
	t.Parallel()
	code := rand.Text()[:userCodeLen]
	formatted := strings.ToLower(code[:4]) + " - " + code[4:8] + "\t" + strings.ToLower(code[8:])
	got, err := normalizeUserCode(formatted)
	if err != nil || got != code {
		t.Fatalf("normalizeUserCode(%q) = (%q, %v), want (%q, nil)", formatted, got, err, code)
	}
	for _, bad := range []string{"", "SHORT", strings.Repeat("A", maxRawUserCodeLen+1), "ABCD2345EFG0", "ABCD2345EFG1", "ABCD2345EFG8", "ABCD2345EFG9", "ABCD2345EFG!"} {
		if _, normErr := normalizeUserCode(bad); normErr == nil {
			t.Fatalf("normalizeUserCode(%q) succeeded, want error", bad)
		}
	}

	wsID := uuid.NewV7()
	for _, status := range []string{StatusPending, StatusDenied, StatusCancelled, StatusExpired} {
		if res := toResult(store.Pairing{ID: uuid.NewV7(), Status: status, WorkspaceID: wsID}); res.WorkspaceID != uuid.Nil() {
			t.Fatalf("status %s leaked workspace_id %s", status, res.WorkspaceID)
		}
	}
	if res := toResult(store.Pairing{ID: uuid.NewV7(), Status: StatusApproved, WorkspaceID: wsID}); res.WorkspaceID != wsID {
		t.Fatalf("approved result dropped workspace_id: got %s, want %s", res.WorkspaceID, wsID)
	}
}

package pairing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clientdist"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type recordingLimiter struct {
	keys       []string
	allowed    bool
	retryAfter time.Duration
	err        error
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

func TestStable002BlocksEnrollmentAndAgentGuide(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), member, tenant, public.PermUse)
	tx := dbtest.NewFakeTransactor()
	target := testInstallTarget()
	target.Version = "0.0.2"
	svc := New(Dependencies{
		Base: shared.New(shared.Deps{
			TenantTx: tx, Store: store.New(), Members: receiptMember{use: true},
		}),
		Environment: iampub.EnvTest, Limiter: &recordingLimiter{allowed: true},
		PublicBaseURL: "https://example.org",
		ReleaseResolver: func(context.Context) (clientdist.InstallTarget, error) {
			return target, nil
		},
	})
	issued, err := svc.CreateConnectToken(ctx, tenant, "", "", "", domain.OwnerScopeUser)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeClientUpgradeRequired)
	if issued != (IssuedConnectToken{}) || len(tx.WriteCalls) != 0 {
		t.Fatal("stable 0.0.2 must block issuance before the enrollment transaction")
	}
	guide, err := svc.BuildAgentConnectGuide(ctx, tenant, member, "", "")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeClientUpgradeRequired)
	if guide != (AgentConnectGuide{}) {
		t.Fatal("stable 0.0.2 must not produce an install command")
	}
}

func TestRateLimitHashesKeysAndFailsClosed(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	rec := &recordingLimiter{allowed: false, retryAfter: 3 * time.Second}
	service := func(limiter redis.RateLimiter) *Service {
		return New(Dependencies{Base: shared.New(shared.Deps{}), Environment: iampub.EnvTest, Limiter: limiter, PublicBaseURL: "https://example.org"})
	}
	svc := service(rec)
	rawIP := "::ffff:198.51.100.99"
	anon := authctx.WithClientMeta(t.Context(), authctx.ClientMeta{ClientIP: rawIP})
	owner := authctxtest.WithCustomer(anon, member, tenant, public.PermUse)
	for _, call := range []func() error{
		func() error {
			_, err := svc.RedeemWorkspaceEnrollment(anon, "invalid", "", domain.OwnerScopeUser, uuid.NewV7())
			return err
		},
		func() error { _, err := svc.CreateConnectToken(owner, tenant, "", "", "", ""); return err },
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
	_, err := svc.RedeemWorkspaceEnrollment(anon, "invalid", "", domain.OwnerScopeUser, uuid.NewV7())
	ae := apperrtest.RequireError(t, err, apperr.KindDependency, public.CodeStoreFailed)
	if !ae.Retryable {
		t.Fatalf("limiter outage should be retryable: %+v", ae)
	}

	nilLimiterSvc := service(nil)
	_, err = nilLimiterSvc.RedeemWorkspaceEnrollment(anon, "invalid", "", domain.OwnerScopeUser, uuid.NewV7())
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
}

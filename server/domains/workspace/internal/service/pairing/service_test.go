package pairing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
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
		func() error { _, err := svc.RedeemConnectToken(anon, "invalid", ""); return err },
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
	_, err := svc.RedeemConnectToken(anon, "invalid", "")
	ae := apperrtest.RequireError(t, err, apperr.KindDependency, public.CodeStoreFailed)
	if !ae.Retryable {
		t.Fatalf("limiter outage should be retryable: %+v", ae)
	}

	nilLimiterSvc := service(nil)
	_, err = nilLimiterSvc.RedeemConnectToken(anon, "invalid", "")
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
}

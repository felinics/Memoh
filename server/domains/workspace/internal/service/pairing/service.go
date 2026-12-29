// Package pairing coordinates one-time workspace enrollment.
package pairing

import (
	"context"
	"strings"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// Dependencies configures enrollment issuance, lookup, and redemption.
type Dependencies struct {
	*shared.Base
	Tenants       spi.TenantReader
	Environment   string
	Limiter       redis.RateLimiter
	GlobalRead    db.GlobalReadRunner
	PublicBaseURL string
}

// Service issues and redeems single-use workspace enrollment tokens.
type Service struct {
	*shared.Base
	tenants       spi.TenantReader
	environment   string
	limiter       redis.RateLimiter
	globalRead    db.GlobalReadRunner
	publicBaseURL string
}

// New creates the enrollment service. Only business hosts expose redemption.
func New(deps Dependencies) *Service {
	return &Service{
		Base: deps.Base, tenants: deps.Tenants, environment: deps.Environment,
		limiter: deps.Limiter, globalRead: deps.GlobalRead, publicBaseURL: strings.TrimSpace(deps.PublicBaseURL),
	}
}

// An anonymous caller must not learn whether the tenant exists or is suspended.
func (s *Service) activeTenant(ctx context.Context, tenant uuid.UUID) bool {
	if s.tenants == nil {
		return false
	}
	id := iampub.TenantIDFromUUID(tenant)
	record, err := s.tenants.GetTenantByIDGlobal(ctx, id)
	return err == nil && record.ID == id && record.Status == iampub.TenantActive && !record.IsSuspended()
}

func (s *Service) limitIssuance(ctx context.Context, tenant uuid.UUID) error {
	ip := iampub.RateIPKey(authctx.ClientMetaFromContext(ctx).ClientIP)
	if err := s.allowRate(ctx, bucketIssueConnectIP, ip, issueConnectIPLimit); err != nil {
		return err
	}
	return s.allowRate(ctx, bucketIssueConnectTenant, tenant.String(), issueConnectTenantLimit)
}

func (s *Service) allowRate(ctx context.Context, bucket, subject string, limit int64) error {
	if s.limiter == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "enrollment rate limiter is not configured")
	}
	res, err := s.limiter.Allow(ctx, bucket+":"+crypto.SHA256Hex(subject), limit, connectRateWindow)
	if err != nil {
		return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "enrollment rate limiter unavailable").WithRetryable(true)
	}
	if !res.Allowed {
		return apperr.New(apperr.KindRateLimited, "", "too many enrollment requests").WithRetryAfter(res.RetryAfter)
	}
	return nil
}

func rejectIdentified(ctx context.Context) error {
	if _, identified := authctx.FromContext(ctx); identified {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "anonymous access required")
	}
	return nil
}

func fieldInvalid(field, violation, message string) error {
	return apperr.FieldError(public.CodeInvalidInput, message, field, violation, message)
}

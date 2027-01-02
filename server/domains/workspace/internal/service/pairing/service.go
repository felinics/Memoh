// Package pairing coordinates one-time workspace enrollment.
package pairing

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clientdist"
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

const defaultReleaseCacheTTL = time.Minute

// ReleaseResolver returns a native client installer target for connect commands.
type ReleaseResolver func(ctx context.Context) (clientdist.InstallTarget, error)

// Dependencies configures enrollment issuance, lookup, and redemption.
type Dependencies struct {
	*shared.Base
	SystemReader                   db.SystemReadRunner
	GlobalReader                   db.GlobalReader
	PortalApprovalRolloutMode      string
	PortalApprovalMinClientVersion string
	Tenants                        spi.TenantReader
	Environment                    string
	Limiter                        redis.RateLimiter
	GlobalRead                     db.GlobalReadRunner
	PublicBaseURL                  string
	ClientDownloadBaseURL          string
	ReleaseResolver                ReleaseResolver
}

// Service issues and redeems single-use workspace enrollment tokens.
type Service struct {
	*shared.Base
	crossRead             db.CrossTenantReader
	portalMode            string
	portalMinVersion      string
	sessions              spi.EnrollmentSessionVerifier
	tenants               spi.TenantReader
	environment           string
	limiter               redis.RateLimiter
	globalRead            db.GlobalReadRunner
	publicBaseURL         string
	clientDownloadBaseURL string
	releaseResolver       ReleaseResolver
	httpClient            *http.Client

	releaseMu        sync.Mutex
	cachedTarget     clientdist.InstallTarget
	cachedTargetTime time.Time
}

// New creates the enrollment service. Only business hosts expose redemption.
func New(deps Dependencies) *Service {
	var crossRead db.CrossTenantReader
	if deps.SystemReader != nil {
		crossRead = db.SystemCrossTenantReader(deps.SystemReader)
	} else if deps.GlobalReader != nil {
		crossRead = db.DirectCrossTenantReader(deps.GlobalReader)
	}
	svc := &Service{
		crossRead:             crossRead,
		portalMode:            deps.PortalApprovalRolloutMode,
		portalMinVersion:      strings.TrimSpace(deps.PortalApprovalMinClientVersion),
		Base:                  deps.Base,
		tenants:               deps.Tenants,
		environment:           deps.Environment,
		limiter:               deps.Limiter,
		globalRead:            deps.GlobalRead,
		publicBaseURL:         strings.TrimSpace(deps.PublicBaseURL),
		clientDownloadBaseURL: strings.TrimSpace(deps.ClientDownloadBaseURL),
		releaseResolver:       deps.ReleaseResolver,
	}
	if svc.releaseResolver == nil {
		svc.httpClient = clientdist.NewHTTPClient()
		svc.releaseResolver = svc.fetchDefaultInstallTarget
	}
	return svc
}

func (s *Service) resolveInstallTarget(ctx context.Context) (clientdist.InstallTarget, error) {
	if s.releaseResolver == nil {
		return clientdist.InstallTarget{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "client release resolver is not configured")
	}
	target, err := s.releaseResolver(ctx)
	if err != nil {
		return clientdist.InstallTarget{}, err
	}
	normBase, normErr := clientdist.NormalizeBaseURL(target.BaseURL)
	if normErr != nil {
		return clientdist.InstallTarget{}, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "client release metadata is invalid").WithRetryable(true)
	}
	if _, _, verErr := clientdist.ValidateVersion(target.Version); verErr != nil ||
		!clientdist.ValidateSHA256Hex(target.POSIXScriptSHA) ||
		!clientdist.ValidateSHA256Hex(target.WindowsScriptSHA) {
		return clientdist.InstallTarget{}, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "client release metadata is invalid").WithRetryable(true)
	}
	if !clientdist.SupportsSessionOnlyEnrollment(target.Version) {
		return clientdist.InstallTarget{}, apperr.New(apperr.KindPrecondition, public.CodeClientUpgradeRequired,
			"publish a session-only Memoh CLI release (0.0.2-SNAPSHOT.11 or newer) before workspace enrollment")
	}
	target.BaseURL = normBase
	target.POSIXScriptSHA = strings.ToLower(target.POSIXScriptSHA)
	target.WindowsScriptSHA = strings.ToLower(target.WindowsScriptSHA)
	return target, nil
}

func (s *Service) fetchDefaultInstallTarget(ctx context.Context) (clientdist.InstallTarget, error) {
	baseURL, err := s.defaultClientDownloadBaseURL()
	if err != nil {
		return clientdist.InstallTarget{}, err
	}
	now := time.Now()
	if s.Base != nil && s.Now != nil {
		now = s.Now()
	}
	s.releaseMu.Lock()
	if s.cachedTarget.BaseURL == baseURL && s.cachedTarget.Version != "" && now.Before(s.cachedTargetTime.Add(defaultReleaseCacheTTL)) {
		cached := s.cachedTarget
		s.releaseMu.Unlock()
		return cached, nil
	}
	s.releaseMu.Unlock()

	var client *http.Client
	if strings.HasPrefix(baseURL, "https://") {
		client = s.httpClient
		if client == nil {
			client = clientdist.NewHTTPClient()
		}
	}
	resolved, err := clientdist.FetchRelease(ctx, client, baseURL)
	if err != nil {
		return clientdist.InstallTarget{}, apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "client release metadata unavailable").WithRetryable(true)
	}
	target := resolved.InstallTarget()
	s.releaseMu.Lock()
	s.cachedTarget = target
	s.cachedTargetTime = now
	s.releaseMu.Unlock()
	return target, nil
}

func (s *Service) defaultClientDownloadBaseURL() (string, error) {
	rawBase := s.clientDownloadBaseURL
	if rawBase == "" {
		rawBase = strings.TrimSpace(clientdist.DefaultPublicBaseURL)
	}
	if rawBase == "" {
		return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "client download base URL is not configured")
	}
	baseURL, err := clientdist.NormalizeBaseURL(rawBase)
	if err != nil {
		return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "client download base URL is invalid")
	}
	return baseURL, nil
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

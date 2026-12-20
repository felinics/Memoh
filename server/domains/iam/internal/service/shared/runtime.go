package shared

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	rateLimitKeyPrefix          = "iam:"
	rateLimitIPSuffix           = ":ip"
	rateLimitEmailSuffix        = ":email"
	publicRateLimitWindow       = 10 * time.Minute
	rateLimitOutcomeUnavailable = "unavailable"
	rateLimitOutcomeLimited     = "limited"
)

// Clock supplies injectable UTC timestamps across IAM services.
type Clock struct {
	nowFn func() time.Time
}

// RateGuard enforces Redis-backed fixed/sliding-window rate limits with OTel instrumentation.
type RateGuard struct {
	limiter  redis.RateLimiter
	metrics  *metrics.Recorder
	settings RateLimitSettings
}

// OutboundMailer prepares and enqueues IAM transactional emails atomically inside a PostgreSQL transaction
// through an injected iamspi.OutboundMailer adapter and kernel/jobs Enqueuer.
type OutboundMailer struct {
	mailer iamspi.OutboundMailer
	jobs   jobs.Enqueuer
	logger *slog.Logger
}

// NewClock builds a Clock defaulting to time.Now().UTC().
func NewClock(nowFn func() time.Time) Clock {
	return Clock{nowFn: nowFn}
}

// Now returns the current UTC instant.
func (c Clock) Now() time.Time {
	if c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

// NewRateGuard constructs a RateGuard.
func NewRateGuard(limiter redis.RateLimiter, rec *metrics.Recorder, settings RateLimitSettings) *RateGuard {
	return &RateGuard{limiter: limiter, metrics: rec, settings: settings}
}

// Configured reports whether a backing RateLimiter is wired.
func (g *RateGuard) Configured() bool {
	return g != nil && g.limiter != nil
}

// LimitPublicRequest enforces per-IP and optional per-email rate limits for unauthenticated endpoints.
func (g *RateGuard) LimitPublicRequest(ctx context.Context, operation, ip, email string) error {
	prefix := rateLimitKeyPrefix + operation
	if err := g.AllowBucket(ctx, prefix+rateLimitIPSuffix, domain.RateIPKey(ip), g.settings.PublicIPOrDefault()); err != nil {
		return err
	}
	if email != "" {
		return g.AllowBucket(ctx, prefix+rateLimitEmailSuffix, email, g.settings.PublicEmailOrDefault())
	}
	return nil
}

// LimitPublicIPScaled enforces a per-IP rate limit scaled from PublicPerIP within the default public window.
func (g *RateGuard) LimitPublicIPScaled(ctx context.Context, operation, ip string, multiplier int64) error {
	if multiplier <= 1 {
		return g.LimitPublicRequest(ctx, operation, ip, "")
	}
	return g.AllowBucket(ctx, rateLimitKeyPrefix+operation+rateLimitIPSuffix, domain.RateIPKey(ip), g.settings.PublicIPOrDefault()*multiplier)
}

// LimitPublicRequestWith enforces per-IP and optional per-email rate limits with an explicit limit and window.
func (g *RateGuard) LimitPublicRequestWith(ctx context.Context, operation, ip, email string, limit int64, window time.Duration) error {
	prefix := rateLimitKeyPrefix + operation
	if err := g.AllowRate(ctx, prefix+rateLimitIPSuffix, domain.RateIPKey(ip), limit, window); err != nil {
		return err
	}
	if email != "" {
		return g.AllowRate(ctx, prefix+rateLimitEmailSuffix, email, limit, window)
	}
	return nil
}

// AllowBucket enforces limit within the default 10-minute public window.
func (g *RateGuard) AllowBucket(ctx context.Context, prefix, subject string, limit int64) error {
	return g.AllowRate(ctx, prefix, subject, limit, publicRateLimitWindow)
}

// AllowRate checks limit within window, recording metric decisions on outage or rejection.
func (g *RateGuard) AllowRate(ctx context.Context, prefix, subject string, limit int64, window time.Duration) error {
	if g == nil || g.limiter == nil {
		return NotConfigured("public rate limiter")
	}
	result, err := g.limiter.Allow(ctx, prefix+":"+crypto.SHA256Hex(subject), limit, window)
	if err != nil {
		g.metrics.RecordRateLimit(ctx, prefix, rateLimitOutcomeUnavailable)
		return apperr.Wrap(err, apperr.KindDependency, public.CodeRateLimiterUnavailable, "rate limiter unavailable").WithRetryable(true)
	}
	if !result.Allowed {
		g.metrics.RecordRateLimit(ctx, prefix, rateLimitOutcomeLimited)
		return apperr.New(apperr.KindRateLimited, public.CodeRateLimited, "too many requests").WithRetryAfter(result.RetryAfter)
	}
	return nil
}

// PublicIPLimit returns the configured per-IP rate limit.
func (g *RateGuard) PublicIPLimit() int64 { return g.settings.PublicIPOrDefault() }

// PublicEmailLimit returns the configured per-email rate limit.
func (g *RateGuard) PublicEmailLimit() int64 { return g.settings.PublicEmailOrDefault() }

// AuthActionLimit returns the configured authenticated auth-action rate limit.
func (g *RateGuard) AuthActionLimit() int64 { return g.settings.AuthActionOrDefault() }

// InviteLimit returns the configured tenant invitation rate limit.
func (g *RateGuard) InviteLimit() int64 { return g.settings.InviteOrDefault() }

// NewOutboundMailer constructs an OutboundMailer from an optional SPI adapter, job enqueuer, and logger.
func NewOutboundMailer(mailer iamspi.OutboundMailer, enq jobs.Enqueuer, logger *slog.Logger) *OutboundMailer {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &OutboundMailer{mailer: mailer, jobs: enq, logger: logger}
}

// Configured reports whether an iamspi.OutboundMailer adapter is wired into IAM.
func (m *OutboundMailer) Configured() bool {
	return m != nil && m.mailer != nil
}

// CanEnqueue reports whether both an iamspi.OutboundMailer adapter and a jobs.Enqueuer are wired
// so outbound transactional mail can be atomically persisted inside IAM database transactions.
func (m *OutboundMailer) CanEnqueue() bool {
	return m != nil && m.mailer != nil && m.jobs != nil
}

// LogUnavailable emits a structured warning without PII when an email-dependent flow is invoked
// without a configured outbound mailer or job enqueuer.
func (m *OutboundMailer) LogUnavailable(ctx context.Context, operation string, extra ...slog.Attr) {
	if m == nil || m.logger == nil {
		return
	}
	attrs := make([]slog.Attr, 0, 3+len(extra))
	attrs = append(attrs,
		slog.String("operation", operation),
		slog.Bool("mailer_wired", m.mailer != nil),
		slog.Bool("jobs_wired", m.jobs != nil),
	)
	attrs = append(attrs, extra...)
	m.logger.LogAttrs(ctx, slog.LevelWarn, "outbound_mailer_unavailable", attrs...)
}

// EnqueueAuthOTPTx prepares and atomically enqueues an AuthOTPMail inside tx.
func (m *OutboundMailer) EnqueueAuthOTPTx(ctx context.Context, tx db.WriteTx, operation string, mail iamspi.AuthOTPMail) error {
	if err := m.requireReady(ctx, operation); err != nil {
		return err
	}
	item, err := m.mailer.PrepareAuthOTP(ctx, mail)
	if err != nil {
		m.logPrepareFailed(ctx, operation, mail.DedupKey, err)
		return err
	}
	return m.insertItemsTx(ctx, tx, operation, []jobs.BatchItem{item})
}

// EnqueueEmailChangeBundleTx prepares and atomically enqueues the new-mailbox verification email
// together with the old-mailbox security alert email inside tx.
func (m *OutboundMailer) EnqueueEmailChangeBundleTx(
	ctx context.Context,
	tx db.WriteTx,
	operation string,
	newConfirm iamspi.EmailChangeConfirmMail,
	oldAlert iamspi.SecurityAlertMail,
) error {
	if err := m.requireReady(ctx, operation); err != nil {
		return err
	}
	newItem, err := m.mailer.PrepareEmailChangeConfirm(ctx, newConfirm)
	if err != nil {
		m.logPrepareFailed(ctx, operation, newConfirm.DedupKey, err)
		return err
	}
	oldItem, err := m.mailer.PrepareSecurityAlert(ctx, oldAlert)
	if err != nil {
		m.logPrepareFailed(ctx, operation, oldAlert.DedupKey, err)
		return err
	}
	return m.insertItemsTx(ctx, tx, operation, []jobs.BatchItem{newItem, oldItem})
}

// EnqueueSecurityAlertTx prepares and atomically enqueues a direct SecurityAlertMail inside tx.
func (m *OutboundMailer) EnqueueSecurityAlertTx(ctx context.Context, tx db.WriteTx, operation string, mail iamspi.SecurityAlertMail) error {
	if err := m.requireReady(ctx, operation); err != nil {
		return err
	}
	item, err := m.mailer.PrepareSecurityAlert(ctx, mail)
	if err != nil {
		m.logPrepareFailed(ctx, operation, mail.DedupKey, err)
		return err
	}
	return m.insertItemsTx(ctx, tx, operation, []jobs.BatchItem{item})
}

// EnqueueTenantInvitationTx prepares and atomically enqueues a TenantInvitationMail inside tx.
func (m *OutboundMailer) EnqueueTenantInvitationTx(ctx context.Context, tx db.WriteTx, operation string, mail iamspi.TenantInvitationMail) error {
	if err := m.requireReady(ctx, operation); err != nil {
		return err
	}
	item, err := m.mailer.PrepareTenantInvitation(ctx, mail)
	if err != nil {
		m.logPrepareFailed(ctx, operation, mail.DedupKey, err)
		return err
	}
	return m.insertItemsTx(ctx, tx, operation, []jobs.BatchItem{item})
}

func (m *OutboundMailer) requireReady(ctx context.Context, operation string) error {
	if !m.CanEnqueue() {
		m.LogUnavailable(ctx, operation)
		return EmailDeliveryUnavailable(operation)
	}
	return nil
}

func (m *OutboundMailer) logPrepareFailed(ctx context.Context, operation, dedupKey string, err error) {
	if m == nil || m.logger == nil {
		return
	}
	m.logger.ErrorContext(ctx, "outbound_mail_prepare_failed",
		slog.String("operation", operation),
		slog.String("dedup_key", dedupKey),
		slog.String("error", err.Error()),
	)
}

func (m *OutboundMailer) insertItemsTx(ctx context.Context, tx db.WriteTx, operation string, items []jobs.BatchItem) error {
	for _, item := range items {
		if item.Args == nil {
			err := apperr.New(apperr.KindInternal, public.CodeStoreFailed, "outbound mailer prepared a nil job item")
			m.logger.ErrorContext(ctx, "outbound_mail_invalid_batch_item",
				slog.String("operation", operation),
				slog.String("error", err.Error()),
			)
			return err
		}
	}
	var err error
	if len(items) == 1 {
		_, err = m.jobs.InsertTx(ctx, tx, items[0].Args, items[0].Opts)
	} else {
		_, err = m.jobs.InsertManyTx(ctx, tx, items)
	}
	if err != nil {
		m.logger.ErrorContext(ctx, "outbound_mail_enqueue_failed",
			slog.String("operation", operation),
			slog.Int("item_count", len(items)),
			slog.String("error", err.Error()),
		)
		return err
	}
	m.logger.InfoContext(ctx, "outbound_mail_enqueued",
		slog.String("operation", operation),
		slog.Int("item_count", len(items)),
	)
	return nil
}

// HasCode reports whether err wraps an *apperr.Error with the given code.
func HasCode(err error, code string) bool {
	value, ok := errors.AsType[*apperr.Error](err)
	return ok && value.Code == code
}

// NewCrossTenantReader selects the preferred cross-tenant read handle,
// prioritizing least-privilege SystemReader (role_system_ro) over globalReader.
func NewCrossTenantReader(sysReader db.SystemReadRunner, globalReader db.GlobalReader) db.CrossTenantReader {
	switch {
	case sysReader != nil:
		return db.SystemCrossTenantReader(sysReader)
	case globalReader != nil:
		return db.DirectCrossTenantReader(globalReader)
	default:
		return nil
	}
}

// DedupeIDs returns ids with duplicate and zero values removed while preserving first-seen order.
func DedupeIDs[ID comparable](ids []ID, isZero func(ID) bool) []ID {
	if len(ids) == 0 {
		return nil
	}
	deduped := make([]ID, 0, len(ids))
	seen := make(map[ID]struct{}, len(ids))
	for _, id := range ids {
		if isZero != nil && isZero(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		deduped = append(deduped, id)
	}
	return deduped
}

// NotConfigured returns an internal configuration error for a missing port.
func NotConfigured(port string) error {
	return apperr.New(apperr.KindInternal, public.CodeStoreFailed, port+" is not configured")
}

// EmailDeliveryUnavailable returns a precondition domain error when an email-dependent flow
// cannot proceed because no outbound mailer is configured.
func EmailDeliveryUnavailable(feature string) error {
	return apperr.New(apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable, feature+" requires outbound email delivery")
}

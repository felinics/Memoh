package federation

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	deviceCodePrefix             = "mc_dev"
	deviceCodeRandomLen          = 32
	rateLimitDeviceStart         = "device.start"
	rateLimitDeviceInspect       = "iam:device.inspect"
	rateLimitDeviceApprove       = "iam:device.approve"
	rateLimitDeviceDeny          = "iam:device.deny"
	rateLimitDevicePollIP        = "iam:device.poll:ip"
	rateLimitDevicePollCode      = "iam:device.poll:code"
	devicePollRateWindow         = time.Minute
	maxDeviceCodeCollisionTrials = 5
	maxDevicePollLockAttempts    = 2
)

var errRetryDevicePoll = errors.New("retry device poll after concurrent approval")

// StartDeviceAuthorization allocates a pending RFC 8628 CLI device grant with validated non-staff scopes.
func (s *Service) StartDeviceAuthorization(ctx context.Context, in public.DeviceStartInput) (public.DeviceStart, error) {
	if err := s.rates.LimitPublicRequest(ctx, rateLimitDeviceStart, in.ClientIP, ""); err != nil {
		return public.DeviceStart{}, err
	}
	clientName := strings.TrimSpace(in.ClientName)
	if clientName == "" {
		clientName = s.settings.DefaultCLIClientNameOrDefault()
	}
	normalizedScopes, err := s.normalizeDeviceScopes(in.Scopes, in.ScopedTenantID != nil)
	if err != nil {
		return public.DeviceStart{}, err
	}
	deviceCode, _, codeDigest, err := crypto.GenerateStructuredToken(deviceCodePrefix, deviceCodeRandomLen)
	if err != nil {
		return public.DeviceStart{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate device code")
	}
	lifetime := s.settings.DeviceLifetimeOrDefault()
	interval := s.settings.DevicePollIntervalOrDefault()
	userCode, err := s.allocateDeviceUserCode(ctx, codeDigest[:], clientName, normalizedScopes, in.ScopedTenantID, interval, lifetime)
	if err != nil {
		return public.DeviceStart{}, err
	}
	return public.DeviceStart{
		DeviceCode: deviceCode,
		UserCode:   userCode,
		ExpiresIn:  clampSecondsInt32(lifetime),
		Interval:   interval,
	}, nil
}

// InspectDeviceAuthorization returns pending grant metadata for an authenticated browser confirmation screen.
func (s *Service) InspectDeviceAuthorization(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) (public.DeviceDetails, error) {
	if err := s.rates.AllowBucket(ctx, rateLimitDeviceInspect+":ip", public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return public.DeviceDetails{}, err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitDeviceInspect+":user", actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return public.DeviceDetails{}, err
	}
	code, err := domain.NormalizeUserCode(rawUserCode)
	if err != nil {
		return public.DeviceDetails{}, err
	}
	if s.deviceAuth == nil {
		return public.DeviceDetails{}, shared.NotConfigured("device auth repository")
	}
	var details public.DeviceDetails
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, _ public.User, _ public.Session) error {
		now := s.clock.Now()
		rec, getErr := s.deviceAuth.GetPendingDeviceAuthorization(txCtx, tx, code, false, now)
		if getErr != nil {
			return getErr
		}
		if inspectErr := domain.RehydrateDeviceAuthorization(rec).CanInspect(now); inspectErr != nil {
			return inspectErr
		}
		details = public.DeviceDetails{
			ClientName:      rec.ClientName,
			RequestedScopes: rec.Scopes,
			ScopedTenantID:  rec.ScopedTenantID,
			ExpiresAt:       rec.ExpiresAt,
		}
		return nil
	})
	return details, err
}

// ApproveDeviceAuthorization records authenticated customer approval on a pending CLI device grant.
func (s *Service) ApproveDeviceAuthorization(ctx context.Context, actor public.SessionActor, rawUserCode string, overrideTenant *public.TenantID, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitDeviceApprove+":ip", public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitDeviceApprove+":user", actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return err
	}
	code, err := domain.NormalizeUserCode(rawUserCode)
	if err != nil {
		return err
	}
	if overrideTenant != nil && overrideTenant.IsZero() {
		return domain.FieldError("scoped_tenant_id", apperr.ViolationInvalidFormat, "valid scoped_tenant_id is required")
	}
	if s.deviceAuth == nil {
		return shared.NotConfigured("device auth repository")
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		now := s.clock.Now()
		rec, lockErr := s.deviceAuth.GetPendingDeviceAuthorization(txCtx, tx, code, true, now)
		if lockErr != nil {
			return lockErr
		}
		targetTenant := rec.ScopedTenantID
		if overrideTenant != nil {
			targetTenant = overrideTenant
		}
		if targetTenant != nil {
			if err := s.verifyApproverTenantScopes(txCtx, tx, user.ID, *targetTenant, rec.Scopes); err != nil {
				return err
			}
		}
		agg := domain.RehydrateDeviceAuthorization(rec)
		if err := agg.Approve(user.ID, targetTenant, now); err != nil {
			return err
		}
		if err := s.deviceAuth.ApproveDeviceAuthorization(txCtx, tx, rec.ID, user.ID, targetTenant, now); err != nil {
			return err
		}
		return s.security.RecordEvent(txCtx, tx, ports.AuthSecurityEvent{
			ID:         uuid.NewV7(),
			OccurredAt: now,
			ActorType:  shared.SecurityActorCustomer,
			ActorID:    new(user.ID.UUID()),
			Action:     shared.AuditDeviceApprove,
			TargetType: shared.AuditTargetDeviceAuth,
			TargetID:   public.FormatDeviceAuthorizationID(rec.ID),
			Outcome:    shared.SecurityOutcomeSuccess,
			IPMasked:   authctx.MaskIP(clientIP),
		})
	})
}

// DenyDeviceAuthorization marks a pending CLI device grant as DENIED.
func (s *Service) DenyDeviceAuthorization(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitDeviceDeny+":ip", public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitDeviceDeny+":user", actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return err
	}
	code, err := domain.NormalizeUserCode(rawUserCode)
	if err != nil {
		return err
	}
	if s.deviceAuth == nil {
		return shared.NotConfigured("device auth repository")
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, _ public.User, _ public.Session) error {
		now := s.clock.Now()
		rec, lockErr := s.deviceAuth.GetPendingDeviceAuthorization(txCtx, tx, code, true, now)
		if lockErr != nil {
			return lockErr
		}
		if err := domain.RehydrateDeviceAuthorization(rec).Deny(now); err != nil {
			return err
		}
		return s.deviceAuth.DenyDeviceAuthorization(txCtx, tx, rec.ID)
	})
}

// PollDeviceToken enforces IP and code-digest rate limits, RFC 8628 polling cadence,
// and redeems an approved grant into a Personal Access Token in a single transaction.
func (s *Service) PollDeviceToken(ctx context.Context, rawDeviceCode, clientIP string) (public.IssuedPersonalAccessToken, error) {
	if err := s.rates.AllowRate(ctx, rateLimitDevicePollIP, public.RateIPKey(clientIP), s.rates.PublicIPLimit(), devicePollRateWindow); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	if prefix, ok := crypto.VerifyStructuredTokenCRC32(rawDeviceCode); !ok || prefix != deviceCodePrefix {
		return public.IssuedPersonalAccessToken{}, domain.DeviceExpired("device_code")
	}
	digest := crypto.SHA256Sum(rawDeviceCode)
	if err := s.rates.AllowRate(ctx, rateLimitDevicePollCode, crypto.SHA256Hex(rawDeviceCode), s.rates.PublicIPLimit(), devicePollRateWindow); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}

	var (
		issued  public.IssuedPersonalAccessToken
		pollErr error
		action  domain.PollAction
		txErr   error
	)
	for range maxDevicePollLockAttempts {
		txErr = s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			issued, pollErr, action = public.IssuedPersonalAccessToken{}, nil, 0
			return s.pollDeviceTokenTx(txCtx, tx, digest[:], &issued, &pollErr, &action)
		})
		if errors.Is(txErr, errRetryDevicePoll) {
			continue
		}
		break
	}
	if errors.Is(txErr, errRetryDevicePoll) {
		action = domain.PollActionPending
		pollErr = apperr.FieldError(public.CodeDeviceAuthorizationPending, "device authorization is pending", "device_code", apperr.ViolationNotAllowed, "device authorization is pending")
		txErr = nil
	}
	if txErr != nil {
		s.metrics.RecordDevicePollAttempt(ctx, action, txErr)
		return public.IssuedPersonalAccessToken{}, txErr
	}
	if pollErr != nil {
		s.metrics.RecordDevicePollAttempt(ctx, action, pollErr)
		return public.IssuedPersonalAccessToken{}, pollErr
	}
	s.metrics.RecordDevicePollAttempt(ctx, action, nil)
	return issued, nil
}

func (s *Service) pollDeviceTokenTx(
	txCtx context.Context,
	tx db.GlobalTx,
	digest []byte,
	issued *public.IssuedPersonalAccessToken,
	pollErr *error,
	action *domain.PollAction,
) error {
	if s.deviceAuth == nil {
		return shared.NotConfigured("device auth repository")
	}
	now := s.clock.Now()
	lockedApproverID, lockedApprover, approverLockErr, probeErr := s.probeApprovedCustomerLockTx(txCtx, tx, digest, now)
	if probeErr != nil {
		return probeErr
	}
	rec, lockErr := s.deviceAuth.LockDeviceAuthorization(txCtx, tx, digest)
	if lockErr != nil {
		return lockErr
	}
	agg := domain.RehydrateDeviceAuthorization(rec)
	outcome := agg.Poll(now)
	*action = outcome.Action
	switch outcome.Action {
	case domain.PollActionPending, domain.PollActionSlowDown:
		if recErr := s.deviceAuth.RecordDevicePoll(txCtx, tx, rec.ID, now, outcome.IntervalDelta); recErr != nil {
			return recErr
		}
		*pollErr = outcome.Err
		return nil
	case domain.PollActionApproved:
		pat, err := s.redeemLockedApprovedDeviceTx(txCtx, tx, agg, rec, lockedApproverID, lockedApprover, approverLockErr, now)
		if err != nil {
			return err
		}
		*issued = pat
		return nil
	default:
		return outcome.Err
	}
}

func (s *Service) probeApprovedCustomerLockTx(
	txCtx context.Context,
	tx db.GlobalTx,
	digest []byte,
	now time.Time,
) (public.UserID, public.User, error, error) {
	// Probe unlocked first so an approved grant acquires iam_users BEFORE iam_device_authorizations,
	// matching account erasure and user revocation lock ordering.
	probe, probeErr := s.deviceAuth.GetDeviceAuthorizationByHash(txCtx, tx, digest)
	if probeErr != nil {
		return public.UserID{}, public.User{}, nil, probeErr
	}
	if probe.Status != domain.DeviceStatusApproved || !probe.ExpiresAt.After(now.UTC()) || probe.ApprovedBy == nil || *probe.ApprovedBy == uuid.Nil() {
		return public.UserID{}, public.User{}, nil, nil
	}
	approverID := public.UserIDFromUUID(*probe.ApprovedBy)
	lockedApprover, approverLockErr := s.sessions.LockActiveCustomer(txCtx, tx, approverID)
	if approverLockErr != nil && !shared.HasCode(approverLockErr, public.CodeUserInactive) {
		return public.UserID{}, public.User{}, nil, approverLockErr
	}
	return approverID, lockedApprover, approverLockErr, nil
}

func (s *Service) redeemLockedApprovedDeviceTx(
	txCtx context.Context,
	tx db.GlobalTx,
	agg *domain.DeviceAuthorization,
	rec domain.DeviceAuthorizationRecord,
	lockedApproverID public.UserID,
	lockedApprover public.User,
	approverLockErr error,
	now time.Time,
) (public.IssuedPersonalAccessToken, error) {
	if rec.ApprovedBy == nil || *rec.ApprovedBy == uuid.Nil() {
		return public.IssuedPersonalAccessToken{}, domain.DeviceExpired("device_code")
	}
	if public.UserIDFromUUID(*rec.ApprovedBy) != lockedApproverID {
		return public.IssuedPersonalAccessToken{}, errRetryDevicePoll
	}
	if approverLockErr != nil {
		return public.IssuedPersonalAccessToken{}, approverLockErr
	}
	return s.redeemApprovedDeviceTx(txCtx, tx, agg, rec, lockedApprover, now)
}

func (s *Service) redeemApprovedDeviceTx(
	txCtx context.Context,
	tx db.GlobalTx,
	agg *domain.DeviceAuthorization,
	rec domain.DeviceAuthorizationRecord,
	approver public.User,
	now time.Time,
) (public.IssuedPersonalAccessToken, error) {
	if err := agg.Consume(now); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	if approver.CredentialsRevokedAt != nil && (rec.ApprovedAt == nil || !rec.ApprovedAt.After(*approver.CredentialsRevokedAt)) {
		return public.IssuedPersonalAccessToken{}, domain.DeviceExpired("device_code")
	}
	approverID := approver.ID
	if rec.ScopedTenantID != nil {
		if err := s.verifyApproverTenantScopes(txCtx, tx, approverID, *rec.ScopedTenantID, rec.Scopes); err != nil {
			return public.IssuedPersonalAccessToken{}, err
		}
	}
	if err := s.deviceAuth.ConsumeDeviceAuthorization(txCtx, tx, rec.ID, now); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	patTTL := s.customerSettings.PATDefaultTTL
	if patTTL <= 0 {
		patTTL = 30 * 24 * time.Hour
	}
	return s.credSvc.CreatePATTx(txCtx, tx, public.PersonalAccessToken{
		UserID:         approverID,
		Name:           domain.DeviceClientLabelPrefix + rec.ClientName + domain.DeviceClientLabelSuffix,
		Scopes:         rec.Scopes,
		ScopedTenantID: rec.ScopedTenantID,
		Environment:    s.policy.ActiveCredentialEnvironment(),
		ExpiresAt:      now.Add(patTTL),
		CreatedAt:      now,
	})
}

func (s *Service) verifyApproverTenantScopes(ctx context.Context, tx db.GlobalTx, userID public.UserID, tenantID public.TenantID, scopes []string) error {
	if s.tenants == nil || s.tenantMembers == nil {
		return shared.NotConfigured("tenant repository")
	}
	return db.WithTenantScope(ctx, tx, tenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
		tenant, err := s.tenants.GetTenantByID(tenantCtx, tenantTx, tenantID)
		if err != nil {
			return err
		}
		if tenant.Status != public.TenantActive || tenant.IsSuspended() {
			return domain.TenantForbidden()
		}
		member, err := s.tenantMembers.GetTenantMember(tenantCtx, tenantTx, tenantID, userID)
		if err != nil {
			if shared.HasCode(err, public.CodeMemberNotFound) {
				return domain.TenantForbidden()
			}
			return err
		}
		// Tenant-scoped device PATs may only hold the approver's tenant role permissions plus SelfRead,
		// preventing single-tenant tokens from inheriting account-wide or cross-tenant AccountPerms.
		allowed := slices.Clone(s.policy.RolePermissions(member.Role))
		if !slices.Contains(allowed, authctx.SelfRead) {
			allowed = append(allowed, authctx.SelfRead)
		}
		_, err = domain.ValidateDeviceScopes(scopes, allowed)
		return err
	})
}

func generateUserCode() (string, error) {
	alphabetLen := big.NewInt(int64(len(domain.UserCodeAlphabet)))
	var buf strings.Builder
	buf.Grow(domain.UserCodeLen)
	for range domain.UserCodeLen {
		n, err := rand.Int(rand.Reader, alphabetLen)
		if err != nil {
			return "", err
		}
		buf.WriteByte(domain.UserCodeAlphabet[n.Int64()])
	}
	return buf.String(), nil
}

func formatUserCode(normalized string) string {
	if len(normalized) != domain.UserCodeLen {
		return normalized
	}
	return normalized[:domain.UserCodeGroupLen] + "-" + normalized[domain.UserCodeGroupLen:]
}

func (s *Service) normalizeDeviceScopes(scopes []string, tenantScoped bool) ([]string, error) {
	if len(scopes) == 0 {
		scopes = []string{string(authctx.SelfRead), string(public.PermTenantRead)}
	}
	allowed := slices.Clone(s.policy.RolePermissions(public.RoleOwner))
	accountPerms := s.policy.AccountPerms()
	if tenantScoped {
		accountPerms = []authctx.Permission{authctx.SelfRead}
	}
	for _, p := range accountPerms {
		if !slices.Contains(allowed, p) {
			allowed = append(allowed, p)
		}
	}
	return domain.ValidateDeviceScopes(scopes, allowed)
}

func (s *Service) allocateDeviceUserCode(
	ctx context.Context,
	codeDigest []byte,
	clientName string,
	scopes []string,
	scopedTenantID *public.TenantID,
	interval int32,
	lifetime time.Duration,
) (string, error) {
	if s.deviceAuth == nil {
		return "", shared.NotConfigured("device auth repository")
	}
	for range maxDeviceCodeCollisionTrials {
		rawCode, genErr := generateUserCode()
		if genErr != nil {
			return "", apperr.Wrap(genErr, apperr.KindInternal, public.CodeStoreFailed, "failed to generate user code")
		}
		devAgg, aggErr := domain.NewDeviceAuthorization(
			uuid.NewV7(), codeDigest, rawCode, clientName,
			scopes, scopedTenantID, interval, lifetime, s.clock.Now(),
		)
		if aggErr != nil {
			return "", aggErr
		}
		createErr := s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			return s.deviceAuth.CreateDeviceAuthorization(txCtx, tx, devAgg.Record)
		})
		if createErr == nil {
			return formatUserCode(rawCode), nil
		}
		if !shared.HasCode(createErr, public.CodeDeviceCodeConflict) {
			return "", createErr
		}
	}
	return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "failed to allocate unique device user code")
}

func clampSecondsInt32(d time.Duration) int32 {
	const maxSeconds = 86400 * 30
	secs := int64(d / time.Second)
	if secs <= 0 {
		return 0
	}
	if secs > maxSeconds {
		return maxSeconds
	}
	// #nosec G115 -- secs is bounded to [1, maxSeconds], well within int32.
	return int32(secs)
}

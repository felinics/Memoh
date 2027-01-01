package nativesession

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
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	rateLimitNativeStart      = "native.login.start"
	rateLimitNativeInspect    = "iam:native_login.inspect"
	rateLimitNativeApprove    = "iam:native_login.approve"
	rateLimitNativeDeny       = "iam:native_login.deny"
	rateLimitNativePollIP     = "iam:native_login.poll:ip"
	rateLimitNativePollCode   = "iam:native_login.poll:code"
	maxNativeCodeCollisions   = 5
	maxNativePollLockAttempts = 2
)

var errRetryNativePoll = errors.New("retry native login poll after concurrent approval")

type nativeClient struct {
	userAgentSummary, ipMasked string
}

// StartNativeLogin initiates an anonymous RFC 8628 + PKCE native daemon login ceremony.
func (s *Service) StartNativeLogin(ctx context.Context, in public.StartNativeLoginInput) (public.StartNativeLoginResult, error) {
	if err := s.rates.LimitPublicRequest(ctx, rateLimitNativeStart, in.ClientIP, ""); err != nil {
		return public.StartNativeLoginResult{}, err
	}
	clientName, err := domain.ValidateNativeClientName(in.ClientName, s.fedSettings.DefaultCLIClientNameOrDefault())
	if err != nil {
		return public.StartNativeLoginResult{}, err
	}
	challengeSHA256, err := domain.ParsePKCEVerifierChallenge(in.VerifierChallenge)
	if err != nil {
		return public.StartNativeLoginResult{}, err
	}
	deviceCode, _, codeDigest, err := crypto.GenerateStructuredToken(domain.NativeDeviceCodePrefix, domain.NativeDeviceCodeRandomLen)
	if err != nil {
		return public.StartNativeLoginResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate native device code")
	}
	lifetime := s.fedSettings.DeviceLifetimeOrDefault()
	interval := s.fedSettings.DevicePollIntervalOrDefault()
	ipMasked := authctx.MaskIP(in.ClientIP)
	uaSummary := authctx.SummarizeUserAgent(in.UserAgent)

	userCode, err := s.allocateNativeUserCode(ctx, codeDigest[:], clientName, challengeSHA256, interval, lifetime, ipMasked, uaSummary)
	if err != nil {
		return public.StartNativeLoginResult{}, err
	}
	return public.StartNativeLoginResult{
		DeviceCode:       deviceCode,
		UserCode:         userCode,
		ExpiresInSeconds: clampSecondsInt32(lifetime),
		IntervalSeconds:  interval,
	}, nil
}

// InspectNativeLogin returns pending native login metadata and the browser customer's selectable teams.
func (s *Service) InspectNativeLogin(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) (public.NativeLoginDetails, error) {
	if err := s.rates.AllowBucket(ctx, rateLimitNativeInspect+":ip", public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return public.NativeLoginDetails{}, err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitNativeInspect+":user", actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return public.NativeLoginDetails{}, err
	}
	code, err := domain.NormalizeUserCode(rawUserCode)
	if err != nil {
		return public.NativeLoginDetails{}, err
	}
	if s.store == nil {
		return public.NativeLoginDetails{}, shared.NotConfigured("native login repository")
	}
	var details public.NativeLoginDetails
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		now := s.clock.Now()
		rec, getErr := s.store.GetPendingNativeAuthorization(txCtx, tx, code, false, now)
		if getErr != nil {
			return getErr
		}
		if inspectErr := domain.RehydrateNativeAuthorization(rec).CanInspect(now); inspectErr != nil {
			return inspectErr
		}
		available, current, listErr := s.listEligibleTeamsTx(txCtx, tx, user.ID)
		if listErr != nil {
			return listErr
		}
		details = public.NativeLoginDetails{
			ClientName:       rec.ClientName,
			ExpiresAt:        rec.ExpiresAt,
			AvailableTeams:   available,
			CurrentTeam:      current,
			ClientIPMasked:   rec.ClientIPMasked,
			UserAgentSummary: rec.UserAgentSummary,
		}
		return nil
	})
	return details, err
}

// ApproveNativeLogin records interactive browser customer approval on a pending native login ceremony.
// It never copies the approving browser's step-up verification timestamp onto the native session.
func (s *Service) ApproveNativeLogin(ctx context.Context, actor public.SessionActor, rawUserCode string, selectedTenant *public.TenantID, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitNativeApprove+":ip", public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitNativeApprove+":user", actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return err
	}
	code, err := domain.NormalizeUserCode(rawUserCode)
	if err != nil {
		return err
	}
	if selectedTenant != nil && selectedTenant.IsZero() {
		return domain.FieldError("tenant_id", apperr.ViolationInvalidFormat, "valid tenant_id is required")
	}
	if s.store == nil {
		return shared.NotConfigured("native login repository")
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		now := s.clock.Now()
		rec, lockErr := s.store.GetPendingNativeAuthorization(txCtx, tx, code, true, now)
		if lockErr != nil {
			return lockErr
		}
		resolvedTenant, hasTenant, teamErr := s.resolveApprovedTenantTx(txCtx, tx, user.ID, selectedTenant)
		if teamErr != nil {
			return teamErr
		}
		var targetTenant *public.TenantID
		if hasTenant {
			targetTenant = &resolvedTenant
		}
		agg := domain.RehydrateNativeAuthorization(rec)
		if err := agg.Approve(user.ID, targetTenant, now); err != nil {
			return err
		}
		updated, err := s.store.ApproveNativeAuthorization(txCtx, tx, rec.ID, user.ID, targetTenant, now)
		if err != nil {
			return err
		}
		if !updated {
			return apperr.New(apperr.KindNotFound, public.CodeNativeLoginNotPending, "native login authorization is not pending or has expired")
		}
		return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
			ID:         uuid.NewV7(),
			OccurredAt: now,
			ActorType:  shared.SecurityActorCustomer,
			ActorID:    new(user.ID.UUID()),
			Action:     shared.AuditNativeLoginApprove,
			TargetType: shared.AuditTargetNativeAuth,
			TargetID:   public.FormatNativeAuthorizationID(rec.ID),
			Outcome:    shared.SecurityOutcomeSuccess,
			IPMasked:   authctx.MaskIP(clientIP),
		})
	})
}

// DenyNativeLogin rejects a pending native login ceremony from an authenticated browser customer session.
func (s *Service) DenyNativeLogin(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitNativeDeny+":ip", public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitNativeDeny+":user", actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return err
	}
	code, err := domain.NormalizeUserCode(rawUserCode)
	if err != nil {
		return err
	}
	if s.store == nil {
		return shared.NotConfigured("native login repository")
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		now := s.clock.Now()
		rec, lockErr := s.store.GetPendingNativeAuthorization(txCtx, tx, code, true, now)
		if lockErr != nil {
			return lockErr
		}
		if err := domain.RehydrateNativeAuthorization(rec).Deny(now); err != nil {
			return err
		}
		updated, err := s.store.DenyNativeAuthorization(txCtx, tx, rec.ID, now)
		if err != nil {
			return err
		}
		if !updated {
			return apperr.New(apperr.KindNotFound, public.CodeNativeLoginNotPending, "native login authorization is not pending or has expired")
		}
		return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
			ID:         uuid.NewV7(),
			OccurredAt: now,
			ActorType:  shared.SecurityActorCustomer,
			ActorID:    new(user.ID.UUID()),
			Action:     shared.AuditNativeLoginDeny,
			TargetType: shared.AuditTargetNativeAuth,
			TargetID:   public.FormatNativeAuthorizationID(rec.ID),
			Outcome:    shared.SecurityOutcomeSuccess,
			IPMasked:   authctx.MaskIP(clientIP),
		})
	})
}

// PollNativeLogin enforces polling rate limits, PKCE verifier binding, slow-down backoff,
// and single-use atomic redemption into a parent native session root grant.
func (s *Service) PollNativeLogin(ctx context.Context, rawDeviceCode, rawVerifier, clientIP string) (public.PollNativeLoginResult, error) {
	pollWindow := s.fedSettings.DevicePollRateLimitWindowOrDefault()
	if err := s.rates.AllowRate(ctx, rateLimitNativePollIP, public.RateIPKey(clientIP), s.rates.PublicIPLimit(), pollWindow); err != nil {
		return public.PollNativeLoginResult{}, err
	}
	if strings.TrimSpace(rawDeviceCode) == "" {
		return public.PollNativeLoginResult{}, domain.FieldError("device_code", apperr.ViolationRequired, "device_code is required")
	}
	verifier, err := domain.ValidatePKCEVerifier(rawVerifier)
	if err != nil {
		return public.PollNativeLoginResult{}, err
	}
	if prefix, ok := crypto.VerifyStructuredTokenCRC32(rawDeviceCode); !ok || prefix != domain.NativeDeviceCodePrefix {
		return public.PollNativeLoginResult{Status: public.NativeLoginPollExpired}, nil
	}
	digest := crypto.SHA256Sum(rawDeviceCode)
	if err := s.rates.AllowRate(ctx, rateLimitNativePollCode, crypto.SHA256Hex(rawDeviceCode), s.rates.PublicIPLimit(), pollWindow); err != nil {
		return public.PollNativeLoginResult{}, err
	}
	if s.store == nil {
		return public.PollNativeLoginResult{}, shared.NotConfigured("native login repository")
	}

	var (
		res   public.PollNativeLoginResult
		txErr error
	)
	for range maxNativePollLockAttempts {
		txErr = s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			res = public.PollNativeLoginResult{}
			var innerErr error
			res, innerErr = s.pollNativeLoginTx(txCtx, tx, digest[:], verifier)
			return innerErr
		})
		if errors.Is(txErr, errRetryNativePoll) {
			continue
		}
		break
	}
	if errors.Is(txErr, errRetryNativePoll) {
		return public.PollNativeLoginResult{Status: public.NativeLoginPollPending}, nil
	}
	if txErr != nil {
		return public.PollNativeLoginResult{}, txErr
	}
	return res, nil
}

func (s *Service) pollNativeLoginTx(
	txCtx context.Context,
	tx db.GlobalTx,
	digest []byte,
	verifier string,
) (public.PollNativeLoginResult, error) {
	now := s.clock.Now()
	lockedApproverID, lockedApprover, approverInactive, notFound, probeErr := s.probeNativeApproverLockTx(txCtx, tx, digest, verifier, now)
	if probeErr != nil {
		return public.PollNativeLoginResult{}, probeErr
	}
	if notFound {
		return public.PollNativeLoginResult{Status: public.NativeLoginPollExpired}, nil
	}

	rec, lockErr := s.store.LockNativeAuthorizationByHash(txCtx, tx, digest)
	if lockErr != nil {
		if shared.HasCode(lockErr, public.CodeDeviceExpiredToken) {
			return public.PollNativeLoginResult{Status: public.NativeLoginPollExpired}, nil
		}
		return public.PollNativeLoginResult{}, lockErr
	}
	if verErr := domain.VerifyPKCEVerifier(verifier, rec.VerifierChallengeSHA256); verErr != nil {
		return public.PollNativeLoginResult{}, verErr
	}
	outcome := domain.RehydrateNativeAuthorization(rec).Poll(now)
	if outcome.AlreadyUsed {
		return public.PollNativeLoginResult{}, apperr.New(apperr.KindPrecondition, public.CodeDeviceAlreadyConsumed, "native login authorization was already consumed")
	}
	if outcome.RecordPoll {
		if recErr := s.store.RecordNativeAuthorizationPoll(txCtx, tx, rec.ID, now, outcome.IntervalDelta); recErr != nil {
			return public.PollNativeLoginResult{}, recErr
		}
		return public.PollNativeLoginResult{Status: outcome.Status}, nil
	}
	if outcome.Status != public.NativeLoginPollApproved {
		return public.PollNativeLoginResult{Status: outcome.Status}, nil
	}
	return s.redeemLockedNativeLoginTx(txCtx, tx, rec, lockedApproverID, lockedApprover, approverInactive, now)
}

func (s *Service) probeNativeApproverLockTx(
	txCtx context.Context,
	tx db.GlobalTx,
	digest []byte,
	verifier string,
	now time.Time,
) (public.UserID, public.User, bool, bool, error) {
	probe, probeErr := s.store.GetNativeAuthorizationByHash(txCtx, tx, digest)
	if probeErr != nil {
		if shared.HasCode(probeErr, public.CodeDeviceExpiredToken) {
			return public.UserID{}, public.User{}, false, true, nil
		}
		return public.UserID{}, public.User{}, false, false, probeErr
	}
	// Verify PKCE binding before acquiring user locks or disclosing approval state.
	if verErr := domain.VerifyPKCEVerifier(verifier, probe.VerifierChallengeSHA256); verErr != nil {
		return public.UserID{}, public.User{}, false, false, verErr
	}
	if probe.Status != domain.DeviceStatusApproved || !probe.ExpiresAt.After(now.UTC()) || probe.ApprovedUserID == nil || *probe.ApprovedUserID == uuid.Nil() {
		return public.UserID{}, public.User{}, false, false, nil
	}
	approverID := public.UserIDFromUUID(*probe.ApprovedUserID)
	lockedApprover, approverLockErr := s.sessions.LockActiveCustomer(txCtx, tx, approverID)
	if approverLockErr != nil {
		if shared.HasCode(approverLockErr, public.CodeUserInactive) {
			return approverID, public.User{}, true, false, nil
		}
		return public.UserID{}, public.User{}, false, false, approverLockErr
	}
	return approverID, lockedApprover, false, false, nil
}

func (s *Service) redeemLockedNativeLoginTx(
	txCtx context.Context,
	tx db.GlobalTx,
	rec domain.NativeAuthorizationRecord,
	lockedApproverID public.UserID,
	lockedApprover public.User,
	approverInactive bool,
	now time.Time,
) (public.PollNativeLoginResult, error) {
	if rec.ApprovedUserID == nil || *rec.ApprovedUserID == uuid.Nil() {
		return public.PollNativeLoginResult{Status: public.NativeLoginPollExpired}, nil
	}
	if public.UserIDFromUUID(*rec.ApprovedUserID) != lockedApproverID {
		return public.PollNativeLoginResult{}, errRetryNativePoll
	}
	if approverInactive {
		return public.PollNativeLoginResult{Status: public.NativeLoginPollDenied}, nil
	}
	if lockedApprover.CredentialsRevokedAt != nil && (rec.ApprovedAt == nil || !rec.ApprovedAt.After(*lockedApprover.CredentialsRevokedAt)) {
		return public.PollNativeLoginResult{Status: public.NativeLoginPollExpired}, nil
	}

	resolvedTenant, hasTenant, teamErr := s.revalidateApprovedTenantTx(txCtx, tx, lockedApprover.ID, rec.ApprovedTenantID)
	if teamErr != nil {
		return public.PollNativeLoginResult{}, teamErr
	}
	var activeTenant *public.TenantID
	if hasTenant {
		activeTenant = &resolvedTenant
	}

	consumed, consumeErr := s.store.ConsumeNativeAuthorization(txCtx, tx, rec.ID, now)
	if consumeErr != nil {
		return public.PollNativeLoginResult{}, consumeErr
	}
	if !consumed {
		return public.PollNativeLoginResult{}, apperr.New(apperr.KindPrecondition, public.CodeDeviceAlreadyConsumed, "native login authorization was already consumed")
	}
	return s.mintNativeSessionTx(txCtx, tx, lockedApprover, nativeClient{rec.UserAgentSummary, rec.ClientIPMasked}, activeTenant, now)
}

func (s *Service) mintNativeSessionTx(
	txCtx context.Context,
	tx db.GlobalTx,
	approver public.User,
	client nativeClient,
	activeTenant *public.TenantID,
	now time.Time,
) (public.PollNativeLoginResult, error) {
	grantPrefix, prefixErr := domain.NativeRootGrantTokenPrefixForEnv(s.policy.ActiveCredentialEnvironment())
	if prefixErr != nil {
		return public.PollNativeLoginResult{}, prefixErr
	}
	grantToken, _, grantDigest, tokErr := crypto.GenerateStructuredToken(grantPrefix, domain.NativeRootGrantRandomLen)
	if tokErr != nil {
		return public.PollNativeLoginResult{}, apperr.Wrap(tokErr, apperr.KindInternal, public.CodeStoreFailed, "failed to generate native root grant")
	}

	maxTTL := s.customerSettings.SessionMaxTTLOrDefault()
	idleTTL := min(s.customerSettings.SessionIdleTTLOrDefault(), maxTTL)
	sessionRec, createErr := s.store.CreateNativeSession(
		txCtx, tx, uuid.NewV4(), approver.ID, grantDigest[:],
		client.userAgentSummary, client.ipMasked, activeTenant,
		now, now.Add(idleTTL), now.Add(maxTTL),
	)
	if createErr != nil {
		return public.PollNativeLoginResult{}, createErr
	}
	if auditErr := s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
		ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer, ActorID: new(approver.ID.UUID()),
		Action: shared.AuditNativeSessionCreated, TargetType: shared.AuditTargetSession, TargetID: public.FormatSessionID(sessionRec.ID),
		Outcome: shared.SecurityOutcomeSuccess, IPMasked: client.ipMasked, UserAgentSummary: client.userAgentSummary,
	}); auditErr != nil {
		return public.PollNativeLoginResult{}, auditErr
	}
	var tenantID public.TenantID
	if sessionRec.ActiveTenantID != nil {
		tenantID = *sessionRec.ActiveTenantID
	}
	return public.PollNativeLoginResult{
		Status:            public.NativeLoginPollApproved,
		GrantToken:        grantToken,
		SessionID:         public.SessionIDFromUUID(sessionRec.ID),
		UserID:            approver.ID,
		TenantID:          tenantID,
		ContextGeneration: sessionRec.ContextGeneration,
		ExpiresAt:         sessionRec.ExpiresAt.UTC(),
	}, nil
}

func (s *Service) listEligibleTeamsTx(ctx context.Context, tx db.GlobalTx, userID public.UserID) ([]public.Membership, *public.Membership, error) {
	var tenants []public.Membership
	if err := db.WithActorScope(ctx, tx, userID.UUID(), func(aCtx context.Context) error {
		var listErr error
		tenants, listErr = s.store.ListUserMemberships(aCtx, tx, store.ListUserMembershipsFilter{
			UserID:      userID,
			VisibleOnly: true,
			Limit:       pagination.MaxPageSize,
		})
		return listErr
	}); err != nil {
		return nil, nil, err
	}
	eligible := slices.DeleteFunc(tenants, func(m public.Membership) bool {
		return m.Tenant.Status != public.TenantActive || m.Tenant.IsSuspended() || !s.policy.ValidTenantRole(m.Member.Role)
	})
	var current *public.Membership
	if resolved, ok := domain.ResolveDefaultMembership(eligible); ok {
		current = &resolved
	}
	return eligible, current, nil
}

func (s *Service) resolveApprovedTenantTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, selected *public.TenantID) (public.TenantID, bool, error) {
	if selected != nil {
		if err := s.verifyActiveMemberInTx(ctx, tx, *selected, userID); err != nil {
			return public.TenantID{}, false, err
		}
		return *selected, true, nil
	}
	_, current, err := s.listEligibleTeamsTx(ctx, tx, userID)
	if err != nil {
		return public.TenantID{}, false, err
	}
	if current == nil {
		return public.TenantID{}, false, nil
	}
	return current.Tenant.ID, true, nil
}

func (s *Service) revalidateApprovedTenantTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, approved *public.TenantID) (public.TenantID, bool, error) {
	if approved != nil {
		err := s.verifyActiveMemberInTx(ctx, tx, *approved, userID)
		if err == nil {
			return *approved, true, nil
		}
		if !shared.HasCode(err, public.CodeTenantForbidden) && !shared.HasCode(err, public.CodeTenantNotFound) {
			return public.TenantID{}, false, err
		}
	}
	_, current, err := s.listEligibleTeamsTx(ctx, tx, userID)
	if err != nil {
		return public.TenantID{}, false, err
	}
	if current == nil {
		return public.TenantID{}, false, nil
	}
	return current.Tenant.ID, true, nil
}

func (s *Service) verifyActiveMemberInTx(ctx context.Context, tx db.GlobalTx, tenantID public.TenantID, userID public.UserID) error {
	return db.WithTenantReadScope(ctx, tx, tenantID.UUID(), func(tenantCtx context.Context, r db.Reader) error {
		tenant, role, err := s.store.GetTenantWithMemberRole(tenantCtx, r, tenantID, userID)
		if err != nil {
			if shared.HasCode(err, public.CodeTenantNotFound) {
				return domain.TenantForbidden()
			}
			return err
		}
		if tenant.Status != public.TenantActive || tenant.IsSuspended() || !s.policy.ValidTenantRole(role) {
			return domain.TenantForbidden()
		}
		return nil
	})
}

func (s *Service) allocateNativeUserCode(
	ctx context.Context,
	codeDigest []byte,
	clientName string,
	challengeSHA256 []byte,
	interval int32,
	lifetime time.Duration,
	ipMasked, uaSummary string,
) (string, error) {
	if s.store == nil {
		return "", shared.NotConfigured("native login repository")
	}
	for range maxNativeCodeCollisions {
		rawCode, genErr := generateNativeUserCode()
		if genErr != nil {
			return "", apperr.Wrap(genErr, apperr.KindInternal, public.CodeStoreFailed, "failed to generate native user code")
		}
		agg, aggErr := domain.NewNativeAuthorization(
			uuid.NewV7(),
			codeDigest,
			rawCode,
			clientName,
			challengeSHA256,
			interval,
			lifetime,
			ipMasked,
			uaSummary,
			s.clock.Now(),
		)
		if aggErr != nil {
			return "", aggErr
		}
		createErr := s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			return s.store.CreateNativeAuthorization(txCtx, tx, agg.Record)
		})
		if createErr == nil {
			return formatNativeUserCode(rawCode), nil
		}
		if !shared.HasCode(createErr, public.CodeDeviceCodeConflict) {
			return "", createErr
		}
	}
	return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "failed to allocate unique native user code")
}

func generateNativeUserCode() (string, error) {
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

func formatNativeUserCode(normalized string) string {
	if len(normalized) != domain.UserCodeLen {
		return normalized
	}
	return normalized[:domain.UserCodeGroupLen] + "-" + normalized[domain.UserCodeGroupLen:]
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

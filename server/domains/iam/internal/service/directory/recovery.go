package directory

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

const (
	adminEmailChangeDedupPrefix = "iam.admin_email_change:"
	adminEmailChangeAlertTTL    = 24 * time.Hour
)

type forcedOwnershipTransferOutcome struct {
	result       public.TenantOwnershipTransferResult
	alertTargets []public.User
	demotedIDs   []public.UserID
}

// ForceTransferTenantOwnershipTx implements iamspi.HostAdminAdapter.
func (s *Service) ForceTransferTenantOwnershipTx(
	ctx context.Context,
	tx db.GlobalTx,
	tenantID public.TenantID,
	newOwnerUserID public.UserID,
	now time.Time,
) (public.TenantOwnershipTransferResult, error) {
	if s.users == nil || s.tenants == nil || s.tenantMembers == nil || s.security == nil {
		return public.TenantOwnershipTransferResult{}, shared.NotConfigured("user, tenant, member, and security repositories")
	}
	if tenantID.IsZero() {
		return public.TenantOwnershipTransferResult{}, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if newOwnerUserID.IsZero() {
		return public.TenantOwnershipTransferResult{}, domain.FieldError("user_id", apperr.ViolationRequired, "new owner user_id is required")
	}
	ts := now.UTC()
	var outcome forcedOwnershipTransferOutcome
	err := db.WithTenantScope(ctx, tx, tenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
		var scopeErr error
		outcome, scopeErr = s.forceTransferTenantOwnershipScopedTx(tenantCtx, tenantTx, tenantID, newOwnerUserID, ts)
		return scopeErr
	})
	if err != nil {
		return public.TenantOwnershipTransferResult{}, err
	}
	if auditErr := s.recordForcedOwnershipTransferAlertsTx(
		ctx, tx, tenantID, outcome.result.PreviousOwnerUserID, newOwnerUserID, outcome.demotedIDs, outcome.alertTargets, ts,
	); auditErr != nil {
		return public.TenantOwnershipTransferResult{}, auditErr
	}
	return outcome.result, nil
}

func (s *Service) forceTransferTenantOwnershipScopedTx(
	tenantCtx context.Context,
	tenantTx db.Tx,
	tenantID public.TenantID,
	newOwnerUserID public.UserID,
	ts time.Time,
) (forcedOwnershipTransferOutcome, error) {
	lockedUsers, err := s.lockForceTransferParticipantsTx(tenantCtx, tenantTx, tenantID, newOwnerUserID)
	if err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	tenant, err := s.tenants.GetTenantForUpdate(tenantCtx, tenantTx, tenantID)
	if err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	members, err := s.tenantMembers.ListTenantMembers(tenantCtx, tenantTx, tenantID)
	if err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	if err = verifyCurrentOwnersLocked(members, lockedUsers); err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	targetUser, ok := lockedUsers[newOwnerUserID]
	if !ok {
		return forcedOwnershipTransferOutcome{}, apperr.New(apperr.KindNotFound, public.CodeUserNotFound, "user not found")
	}
	if err = domain.RehydrateUser(targetUser, domain.EnrolledFactors{}).RequireActive(); err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	demoted, promoted, prevOwner, evt, err := domain.RehydrateTenant(tenant, members).ForceTransferOwnership(newOwnerUserID, ts)
	if err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	newOwnerMember, demotedIDs, alertTargets, err := s.applyForcedOwnershipRoleChangesTx(tenantCtx, tenantTx, tenantID, promoted, demoted, lockedUsers, targetUser)
	if err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	if err = s.publishTenantOwnershipTransferredTx(tenantCtx, tenantTx, tenantID, evt); err != nil {
		return forcedOwnershipTransferOutcome{}, err
	}
	return forcedOwnershipTransferOutcome{
		result: public.TenantOwnershipTransferResult{
			Tenant:              tenant,
			PreviousOwnerUserID: prevOwner,
			NewOwner:            newOwnerMember,
		},
		alertTargets: alertTargets,
		demotedIDs:   demotedIDs,
	}, nil
}

func verifyCurrentOwnersLocked(members []public.TenantMember, lockedUsers map[public.UserID]public.User) error {
	for _, m := range members {
		if m.Role != public.RoleOwner {
			continue
		}
		if _, ok := lockedUsers[m.UserID]; !ok {
			return apperr.New(apperr.KindConflict, public.CodeTenantInvalidState, "tenant ownership changed concurrently; retry transfer")
		}
	}
	return nil
}

func (s *Service) applyForcedOwnershipRoleChangesTx(
	tenantCtx context.Context,
	tenantTx db.Tx,
	tenantID public.TenantID,
	promoted public.TenantMember,
	demoted []public.TenantMember,
	lockedUsers map[public.UserID]public.User,
	targetUser public.User,
) (public.TenantMember, []public.UserID, []public.User, error) {
	newOwnerMember, err := s.tenantMembers.UpdateTenantMemberRole(tenantCtx, tenantTx, tenantID, promoted.UserID, promoted.Role)
	if err != nil {
		return public.TenantMember{}, nil, nil, err
	}
	demotedIDs := make([]public.UserID, 0, len(demoted))
	alertTargets := make([]public.User, 0, len(demoted)+1)
	for _, prev := range demoted {
		if _, demoteErr := s.tenantMembers.UpdateTenantMemberRole(tenantCtx, tenantTx, tenantID, prev.UserID, prev.Role); demoteErr != nil {
			return public.TenantMember{}, nil, nil, demoteErr
		}
		demotedIDs = append(demotedIDs, prev.UserID)
		if u, found := lockedUsers[prev.UserID]; found && u.Status == public.UserActive {
			alertTargets = append(alertTargets, u)
		}
	}
	alertTargets = append(alertTargets, targetUser)
	return newOwnerMember, demotedIDs, alertTargets, nil
}

func (s *Service) publishTenantOwnershipTransferredTx(
	tenantCtx context.Context,
	tenantTx db.Tx,
	tenantID public.TenantID,
	evt public.TenantOwnershipTransferredV1,
) error {
	if s.events == nil {
		return nil
	}
	return s.events.PublishTx(tenantCtx, tenantTx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantOwnershipTransferredV1,
		Scope: events.ScopeTenant, TenantID: tenantID.UUID(), Subject: tenantID.String(), Time: evt.TransferredAt,
		Data: evt,
	})
}

func (s *Service) lockForceTransferParticipantsTx(
	ctx context.Context,
	tx db.Tx,
	tenantID public.TenantID,
	newOwnerUserID public.UserID,
) (map[public.UserID]public.User, error) {
	initialMembers, err := s.tenantMembers.ListTenantMembers(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	userIDs := []public.UserID{newOwnerUserID}
	for _, m := range initialMembers {
		if m.Role == public.RoleOwner && !m.UserID.IsZero() && !slices.Contains(userIDs, m.UserID) {
			userIDs = append(userIDs, m.UserID)
		}
	}
	slices.SortFunc(userIDs, func(a, b public.UserID) int {
		return strings.Compare(a.String(), b.String())
	})
	for _, uid := range userIDs {
		if lockErr := s.tenants.LockTenantOwner(ctx, tx, uid); lockErr != nil {
			return nil, lockErr
		}
	}
	locked := make(map[public.UserID]public.User, len(userIDs))
	for _, uid := range userIDs {
		user, lockErr := s.users.LockCustomer(ctx, tx, uid)
		if shared.HasCode(lockErr, public.CodeUserNotFound) {
			continue
		}
		if lockErr != nil {
			return nil, lockErr
		}
		locked[uid] = user
	}
	if lockErr := s.tenants.LockTenantLifecycle(ctx, tx, tenantID); lockErr != nil {
		return nil, lockErr
	}
	return locked, nil
}

func (s *Service) recordForcedOwnershipTransferAlertsTx(
	ctx context.Context,
	tx db.GlobalTx,
	tenantID public.TenantID,
	prevOwnerID, newOwnerID public.UserID,
	demotedIDs []public.UserID,
	alertTargets []public.User,
	ts time.Time,
) error {
	meta := map[string]any{
		"to_owner_user_id": newOwnerID.String(),
	}
	if !prevOwnerID.IsZero() {
		meta["from_owner_user_id"] = prevOwnerID.String()
	}
	if len(demotedIDs) > 1 {
		formatted := make([]string, 0, len(demotedIDs))
		for _, id := range demotedIDs {
			formatted = append(formatted, id.String())
		}
		meta["demoted_owner_user_ids"] = formatted
	}
	rawMeta, marshalErr := json.Marshal(meta)
	if marshalErr != nil {
		return apperr.Wrap(marshalErr, apperr.KindInternal, public.CodeStoreFailed, "failed to marshal ownership transfer audit metadata")
	}
	tenantUUID := tenantID.UUID()
	if err := s.security.RecordEvent(ctx, tx, ports.AuthSecurityEvent{
		ID:              uuid.NewV7(),
		OccurredAt:      ts,
		ActorType:       shared.SecurityActorSystem,
		ContextTenantID: &tenantUUID,
		Action:          shared.AuditTenantTransferOwnershipForced,
		TargetType:      shared.AuditTargetTenant,
		TargetID:        tenantID.String(),
		Outcome:         shared.SecurityOutcomeSuccess,
		Metadata:        rawMeta,
	}); err != nil {
		return err
	}
	for _, recipient := range alertTargets {
		if alertErr := s.security.PublishSecurityAlert(
			ctx, tx, recipient, uuid.NewV7(), public.SecurityAlertTenantOwnershipTransferred, "", "", ts,
		); alertErr != nil {
			return alertErr
		}
	}
	return nil
}

// ForceTransferTenantOwnershipByRef resolves a tenant (by ID, slug, or single-tenant default when empty)
// and a target member by email, then executes ForceTransferTenantOwnershipTx in a single global transaction.
func (s *Service) ForceTransferTenantOwnershipByRef(
	ctx context.Context,
	tenantRef, newOwnerEmail string,
	now time.Time,
) (public.TenantOwnershipTransferResult, error) {
	normEmail, err := domain.NormalizeEmail(newOwnerEmail)
	if err != nil {
		return public.TenantOwnershipTransferResult{}, err
	}
	if s.globalTx == nil || s.users == nil || s.tenants == nil {
		return public.TenantOwnershipTransferResult{}, shared.NotConfigured("global transaction runner, user, and tenant repositories")
	}
	var out public.TenantOwnershipTransferResult
	err = s.globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		targetUser, findErr := s.users.GetUserByNormalizedEmail(txCtx, tx, normEmail)
		if findErr != nil {
			return findErr
		}
		tenantID, resolveErr := s.resolveOperatorTenantIDTx(txCtx, tx, tenantRef, targetUser.ID)
		if resolveErr != nil {
			return resolveErr
		}
		var transferErr error
		out, transferErr = s.ForceTransferTenantOwnershipTx(txCtx, tx, tenantID, targetUser.ID, now)
		return transferErr
	})
	if err != nil {
		return public.TenantOwnershipTransferResult{}, err
	}
	return out, nil
}

func (s *Service) resolveOperatorTenantIDTx(
	ctx context.Context,
	tx db.GlobalTx,
	rawTenantRef string,
	memberUserID public.UserID,
) (public.TenantID, error) {
	trimmed := strings.TrimSpace(rawTenantRef)
	if trimmed == "" {
		if s.tenancyMode != public.TenancyModeSingle {
			return public.TenantID{}, domain.FieldError("tenant", apperr.ViolationRequired, "tenant ID or slug is required in multi-tenant mode")
		}
		if s.instanceState == nil {
			return public.TenantID{}, shared.NotConfigured("instance state repository")
		}
		state, ok, err := s.instanceState.GetInstanceState(ctx, tx)
		if err != nil {
			return public.TenantID{}, err
		}
		if !ok || state.DefaultTenantID.IsZero() {
			return public.TenantID{}, domain.TenantNotFound()
		}
		return state.DefaultTenantID, nil
	}
	if parsed, err := public.ParseTenantID(trimmed); err == nil && !parsed.IsZero() {
		return parsed, nil
	}
	slug := strings.ToLower(trimmed)
	var tenants []public.Tenant
	// Actor scope lets role_app_tenant resolve tenants where the target member belongs without bypassing FORCE RLS.
	if err := db.WithActorScope(ctx, tx, memberUserID.UUID(), func(actorCtx context.Context) error {
		var listErr error
		tenants, listErr = s.tenants.ListTenantsBySlugs(actorCtx, tx, []string{slug})
		return listErr
	}); err != nil {
		return public.TenantID{}, err
	}
	if len(tenants) == 0 {
		return public.TenantID{}, domain.TenantNotFound()
	}
	return tenants[0].ID, nil
}

// AdminChangeUserEmailTx implements iamspi.HostAdminAdapter.
func (s *Service) AdminChangeUserEmailTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	rawNewEmail string,
	now time.Time,
) (public.AdminEmailChangeResult, error) {
	if !s.adminEmailChangeDepsReady() {
		return public.AdminEmailChangeResult{}, shared.NotConfigured("user, session, device auth, email change, OTP, and security repositories")
	}
	if userID.IsZero() {
		return public.AdminEmailChangeResult{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	user, newEmail, err := s.prepareAdminEmailChangeTx(ctx, tx, userID, rawNewEmail)
	if err != nil {
		return public.AdminEmailChangeResult{}, err
	}
	ts := now.UTC()
	updatedUser, abortedCount, sessionsRevoked, err := s.applyAdminEmailChangeTx(ctx, tx, user, newEmail, ts)
	if err != nil {
		return public.AdminEmailChangeResult{}, err
	}
	if err = s.emitAdminEmailChangeAlertsTx(ctx, tx, user, updatedUser, newEmail, ts); err != nil {
		return public.AdminEmailChangeResult{}, err
	}
	return public.AdminEmailChangeResult{
		User:                       updatedUser,
		PreviousEmailNormalized:    user.EmailNormalized,
		PendingEmailChangesAborted: abortedCount,
		SessionsRevoked:            sessionsRevoked,
	}, nil
}

func (s *Service) adminEmailChangeDepsReady() bool {
	return s.users != nil &&
		s.sessionRepo != nil &&
		s.deviceAuth != nil &&
		s.emailChanges != nil &&
		s.otp != nil &&
		s.security != nil
}

func (s *Service) prepareAdminEmailChangeTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	rawNewEmail string,
) (public.User, string, error) {
	newEmail, err := domain.NormalizeIdentityEmailField(rawNewEmail, "new_email")
	if err != nil {
		return public.User{}, "", err
	}
	if strings.HasSuffix(newEmail, domain.TombstoneEmailDomain) {
		return public.User{}, "", domain.FieldError("new_email", apperr.ViolationInvalidFormat, "valid email address is required")
	}
	preRead, err := s.users.GetUserByID(ctx, tx, userID)
	if err != nil {
		return public.User{}, "", err
	}
	if err = s.lockAdminEmailChangeEmailsTx(ctx, tx, preRead.EmailNormalized, newEmail); err != nil {
		return public.User{}, "", err
	}
	user, err := s.users.LockCustomer(ctx, tx, userID)
	if err != nil {
		return public.User{}, "", err
	}
	if user.EmailNormalized != preRead.EmailNormalized {
		return public.User{}, "", apperr.New(apperr.KindConflict, public.CodeUserInvalidState, "user email changed concurrently; retry email change")
	}
	if err = domain.RehydrateUser(user, domain.EnrolledFactors{}).RequireActive(); err != nil {
		return public.User{}, "", err
	}
	if newEmail == user.EmailNormalized {
		return public.User{}, "", domain.FieldError("new_email", apperr.ViolationConflict, "new email matches current email")
	}
	if err = s.ensureAdminTargetEmailAvailableTx(ctx, tx, newEmail); err != nil {
		return public.User{}, "", err
	}
	return user, newEmail, nil
}

func (s *Service) lockAdminEmailChangeEmailsTx(ctx context.Context, tx db.GlobalTx, oldEmail, newEmail string) error {
	emails := make([]string, 0, 2)
	if oldEmail != "" {
		emails = append(emails, oldEmail)
	}
	if newEmail != "" && newEmail != oldEmail {
		emails = append(emails, newEmail)
	}
	slices.Sort(emails)
	// Acquire admission email locks in canonical order before LockCustomer to avoid AB-BA cycles
	// with concurrent OTP verifications and concurrent email changes.
	for _, email := range emails {
		if err := s.users.LockAdmissionEmail(ctx, tx, email); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ensureAdminTargetEmailAvailableTx(ctx context.Context, tx db.GlobalTx, newEmail string) error {
	_, lookupErr := s.users.GetUserByNormalizedEmail(ctx, tx, newEmail)
	if lookupErr == nil {
		return apperr.New(apperr.KindConflict, public.CodeEmailUnavailable, "email address is unavailable")
	}
	if !shared.HasCode(lookupErr, public.CodeUserNotFound) {
		return lookupErr
	}
	return nil
}

func (s *Service) applyAdminEmailChangeTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	newEmail string,
	ts time.Time,
) (public.User, int32, int32, error) {
	abortedIDs, err := s.emailChanges.AbortPendingEmailChanges(ctx, tx, user.ID)
	if err != nil {
		return public.User{}, 0, 0, err
	}
	if err = s.users.UpdateUserEmail(ctx, tx, user.ID, newEmail, ts); err != nil {
		return public.User{}, 0, 0, err
	}
	if err = s.otp.ExpireEmailOTPChallenges(ctx, tx, user.EmailNormalized, ts); err != nil {
		return public.User{}, 0, 0, err
	}
	if err = s.otp.ExpireEmailOTPChallenges(ctx, tx, newEmail, ts); err != nil {
		return public.User{}, 0, 0, err
	}
	sessionsRevoked, err := s.revokeLockedUserSessionsTx(ctx, tx, user.ID, ts)
	if err != nil {
		return public.User{}, 0, 0, err
	}
	updatedUser := user
	updatedUser.Email = newEmail
	updatedUser.EmailNormalized = newEmail
	updatedUser.CredentialsRevokedAt = new(ts)
	updatedUser.UpdatedAt = ts
	return updatedUser, clampCountInt32(len(abortedIDs)), sessionsRevoked, nil
}

func (s *Service) emitAdminEmailChangeAlertsTx(
	ctx context.Context,
	tx db.GlobalTx,
	prevUser, updatedUser public.User,
	newEmail string,
	ts time.Time,
) error {
	alertID := uuid.NewV7()
	maskedNew := public.MaskEmail(newEmail)
	// Deliver a direct critical alert to the superseded old mailbox inside the same transaction
	// because iam_users.email now holds newEmail; the emitted SecurityAlertV1 notifies the new mailbox and inbox.
	if s.mailer != nil && s.mailer.CanEnqueue() && strings.TrimSpace(prevUser.Email) != "" {
		oldAlert := iamspi.SecurityAlertMail{
			DedupKey:       adminEmailChangeDedupPrefix + alertID.String() + ":old",
			ToEmail:        prevUser.Email,
			Locale:         s.locale.Normalize(prevUser.Locale),
			AlertKind:      public.SecurityAlertEmailAdminChanged,
			NewEmailMasked: maskedNew,
			OccurredAtUTC:  ts.Format(time.RFC3339),
			ExpiresAt:      ts.Add(adminEmailChangeAlertTTL),
		}
		if mailErr := s.mailer.EnqueueSecurityAlertTx(ctx, tx, "admin_change_user_email", oldAlert); mailErr != nil {
			return mailErr
		}
	}
	return s.security.EmitSecurityAlert(ctx, tx, updatedUser, ports.AuthSecurityEvent{
		ID:         alertID,
		OccurredAt: ts,
		ActorType:  shared.SecurityActorSystem,
		Action:     shared.AuditUserEmailAdminChanged,
		TargetType: shared.AuditTargetUser,
		TargetID:   updatedUser.ID.String(),
		Outcome:    shared.SecurityOutcomeSuccess,
	}, public.SecurityAlertEmailAdminChanged, "", maskedNew)
}

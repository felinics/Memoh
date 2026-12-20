// Package directory implements cross-domain customer/tenant directory lookups and same-transaction
// host lifecycle mutations exposed through iamspi.HostAdminAdapter.
package directory

import (
	"context"
	"encoding/hex"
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
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	defaultDirectoryListLimit  = pagination.DefaultPageSize
	maxDirectoryListLimit      = pagination.MaxPageSize
	tenantAPIKeyNegCachePrefix = "iam:credential:v1:" + string(authctx.CredentialTenantAPIKey) + ":"
	tenantAPIKeyNegCacheTTL    = 15 * time.Second
)

var (
	_ public.DirectoryReader      = (*Service)(nil)
	_ public.EmailDirectoryReader = (*Service)(nil)
	_ iamspi.HostAdminAdapter     = (*Service)(nil)
)

// Deps bundles the dependencies required by the directory and host adapter service.
type Deps struct {
	SystemReader  db.SystemReadRunner
	GlobalReader  db.GlobalReader
	GlobalTx      db.GlobalTransactor
	Users         ports.UserCoreRepository
	Tenants       ports.TenantCoreRepository
	TenantMembers ports.TenantMemberRepository
	TenantAPIKeys ports.TenantAPIKeyRepository
	PATs          ports.PATRepository
	DeviceAuth    ports.DeviceAuthRepository
	SessionRepo   ports.SessionRepository
	Passkeys      ports.PasskeyRepository
	MFA           ports.MFARepository
	EmailChanges  ports.EmailChangeRepository
	OTP           ports.OTPRepository
	InstanceState ports.InstanceStateRepository
	Events        events.Publisher
	Mailer        *shared.OutboundMailer
	Locale        *i18n.Matcher
	TenancyMode   public.TenancyMode
	NegCache      public.NegativeCache
	Security      *shared.SecurityRecorder
}

// Service implements customer/tenant directory read lookups and authoritative host lifecycle mutations.
type Service struct {
	crossRead     db.CrossTenantReader
	globalTx      db.GlobalTransactor
	users         ports.UserCoreRepository
	tenants       ports.TenantCoreRepository
	tenantMembers ports.TenantMemberRepository
	tenantAPIKeys ports.TenantAPIKeyRepository
	pats          ports.PATRepository
	deviceAuth    ports.DeviceAuthRepository
	sessionRepo   ports.SessionRepository
	passkeys      ports.PasskeyRepository
	mfa           ports.MFARepository
	emailChanges  ports.EmailChangeRepository
	otp           ports.OTPRepository
	instanceState ports.InstanceStateRepository
	events        events.Publisher
	mailer        *shared.OutboundMailer
	locale        *i18n.Matcher
	tenancyMode   public.TenancyMode
	negCache      public.NegativeCache
	security      *shared.SecurityRecorder
}

// New constructs a directory Service.
func New(d Deps) *Service {
	locale := d.Locale
	if locale == nil {
		locale = i18n.DefaultMatcher()
	}
	return &Service{
		crossRead:     shared.NewCrossTenantReader(d.SystemReader, d.GlobalReader),
		globalTx:      d.GlobalTx,
		users:         d.Users,
		tenants:       d.Tenants,
		tenantMembers: d.TenantMembers,
		tenantAPIKeys: d.TenantAPIKeys,
		pats:          d.PATs,
		deviceAuth:    d.DeviceAuth,
		sessionRepo:   d.SessionRepo,
		passkeys:      d.Passkeys,
		mfa:           d.MFA,
		emailChanges:  d.EmailChanges,
		otp:           d.OTP,
		instanceState: d.InstanceState,
		events:        d.Events,
		mailer:        d.Mailer,
		locale:        locale,
		tenancyMode:   d.TenancyMode,
		negCache:      d.NegCache,
		security:      d.Security,
	}
}

// GetUserByIDGlobal implements public.DirectoryReader.
func (s *Service) GetUserByIDGlobal(ctx context.Context, userID public.UserID) (public.User, error) {
	if userID.IsZero() {
		return public.User{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.users == nil {
		return public.User{}, shared.NotConfigured("user repository")
	}
	var out public.User
	err := s.withinUserDirectoryRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var getErr error
		out, getErr = s.users.GetUserByID(rCtx, r, userID)
		return getErr
	})
	return out, err
}

// ListUsersByIDsGlobal implements public.DirectoryReader.
func (s *Service) ListUsersByIDsGlobal(ctx context.Context, userIDs []public.UserID) (map[public.UserID]public.User, error) {
	if s.users == nil {
		return nil, shared.NotConfigured("user repository")
	}
	deduped := shared.DedupeIDs(userIDs, public.UserID.IsZero)
	if len(deduped) == 0 {
		return map[public.UserID]public.User{}, nil
	}
	var rows []public.User
	if err := s.withinUserDirectoryRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var listErr error
		rows, listErr = s.users.ListUsersByIDs(rCtx, r, deduped)
		return listErr
	}); err != nil {
		return nil, err
	}
	out := make(map[public.UserID]public.User, len(rows))
	for _, row := range rows {
		out[row.ID] = row
	}
	return out, nil
}

// GetUserByEmailGlobal implements public.EmailDirectoryReader.
func (s *Service) GetUserByEmailGlobal(ctx context.Context, email string) (public.User, error) {
	norm, err := domain.NormalizeEmail(email)
	if err != nil {
		return public.User{}, err
	}
	if s.users == nil {
		return public.User{}, shared.NotConfigured("user repository")
	}
	var out public.User
	err = s.withinUserDirectoryRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var getErr error
		out, getErr = s.users.GetUserByNormalizedEmail(rCtx, r, norm)
		return getErr
	})
	return out, err
}

// ListUsersByEmailsGlobal implements public.EmailDirectoryReader.
func (s *Service) ListUsersByEmailsGlobal(ctx context.Context, emails []string) (map[string]public.User, error) {
	if s.users == nil {
		return nil, shared.NotConfigured("user repository")
	}
	normalized := make([]string, 0, len(emails))
	seen := make(map[string]struct{}, len(emails))
	for _, raw := range emails {
		norm, err := domain.NormalizeEmail(raw)
		if err != nil {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		normalized = append(normalized, norm)
	}
	if len(normalized) == 0 {
		return map[string]public.User{}, nil
	}
	var rows []public.User
	if err := s.withinUserDirectoryRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var listErr error
		rows, listErr = s.users.ListUsersByNormalizedEmails(rCtx, r, normalized)
		return listErr
	}); err != nil {
		return nil, err
	}
	out := make(map[string]public.User, len(rows))
	for _, row := range rows {
		key := strings.ToLower(strings.TrimSpace(row.EmailNormalized))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(row.Email))
		}
		if key != "" {
			out[key] = row
		}
	}
	return out, nil
}

// ListTenantsBySlugsGlobal batch-fetches non-deleted tenants matching lowercased slugs using the cross-tenant read handle.
func (s *Service) ListTenantsBySlugsGlobal(ctx context.Context, slugs []string) ([]public.Tenant, error) {
	if s.tenants == nil {
		return nil, shared.NotConfigured("tenant repository")
	}
	normalized := make([]string, 0, len(slugs))
	seen := make(map[string]struct{}, len(slugs))
	for _, rawSlug := range slugs {
		clean := strings.ToLower(strings.TrimSpace(rawSlug))
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		normalized = append(normalized, clean)
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	var out []public.Tenant
	err := s.withinDirectoryRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var listErr error
		out, listErr = s.tenants.ListTenantsBySlugs(rCtx, r, normalized)
		return listErr
	})
	return out, err
}

// SearchTenantsAdmin implements public.DirectoryReader for peer domains searching tenants by slug/display name.
func (s *Service) SearchTenantsAdmin(ctx context.Context, query string, limit int32) ([]public.Tenant, error) {
	if s.tenants == nil {
		return nil, shared.NotConfigured("tenant repository")
	}
	clamped, err := pagination.ValidatePageSize(limit, defaultDirectoryListLimit, maxDirectoryListLimit)
	if err != nil {
		return nil, err
	}
	queryLike, queryID := splitTenantSearchQuery(query)
	var out []public.Tenant
	err = s.withinDirectoryRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var searchErr error
		out, searchErr = s.tenants.SearchTenantsDirectory(rCtx, r, queryLike, queryID, clamped)
		return searchErr
	})
	return out, err
}

// SuspendUserTx implements iamspi.HostAdminAdapter.
func (s *Service) SuspendUserTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, now time.Time) (public.User, int32, error) {
	if s.users == nil || s.sessionRepo == nil || s.pats == nil || s.deviceAuth == nil {
		return public.User{}, 0, shared.NotConfigured("user, session, PAT, and device authorization repositories")
	}
	if userID.IsZero() {
		return public.User{}, 0, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	ts := now.UTC()
	user, err := s.users.LockCustomer(ctx, tx, userID)
	if err != nil {
		return public.User{}, 0, err
	}
	agg := domain.RehydrateUser(user, domain.EnrolledFactors{})
	if suspErr := agg.Suspend(ts); suspErr != nil {
		return public.User{}, 0, suspErr
	}
	updated, err := s.users.UpdateUserStatus(ctx, tx, userID, agg.Record.Status, ts)
	if err != nil {
		return public.User{}, 0, err
	}
	if bumpErr := s.users.BumpUserCredentialsRevokedAt(ctx, tx, userID, ts); bumpErr != nil {
		return public.User{}, 0, bumpErr
	}
	digests, err := s.sessionRepo.RevokeOtherSessions(ctx, tx, userID, uuid.Nil(), ts)
	if err != nil {
		return public.User{}, 0, err
	}
	if _, patErr := s.pats.RevokeAllPATs(ctx, tx, userID, ts); patErr != nil {
		return public.User{}, 0, patErr
	}
	if _, devErr := s.deviceAuth.CancelApprovedDeviceAuthorizationsByApprover(ctx, tx, userID); devErr != nil {
		return public.User{}, 0, devErr
	}
	return updated, clampCountInt32(len(digests)), nil
}

// UnsuspendUserTx implements iamspi.HostAdminAdapter.
func (s *Service) UnsuspendUserTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, now time.Time) (public.User, error) {
	if s.users == nil {
		return public.User{}, shared.NotConfigured("user repository")
	}
	if userID.IsZero() {
		return public.User{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	user, err := s.users.LockCustomer(ctx, tx, userID)
	if err != nil {
		return public.User{}, err
	}
	agg := domain.RehydrateUser(user, domain.EnrolledFactors{})
	if unsuspErr := agg.Unsuspend(now.UTC()); unsuspErr != nil {
		return public.User{}, unsuspErr
	}
	return s.users.UpdateUserStatus(ctx, tx, userID, agg.Record.Status, now.UTC())
}

// RevokeUserSessionsTx implements iamspi.HostAdminAdapter.
func (s *Service) RevokeUserSessionsTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, now time.Time) (int32, error) {
	if s.users == nil || s.sessionRepo == nil || s.deviceAuth == nil {
		return 0, shared.NotConfigured("user, session, and device authorization repositories")
	}
	if userID.IsZero() {
		return 0, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if _, err := s.users.LockCustomer(ctx, tx, userID); err != nil {
		return 0, err
	}
	return s.revokeLockedUserSessionsTx(ctx, tx, userID, now.UTC())
}

// ResetUserMFATx implements iamspi.HostAdminAdapter.
func (s *Service) ResetUserMFATx(ctx context.Context, tx db.GlobalTx, userID public.UserID, now time.Time) (public.MFAResetResult, error) {
	if s.users == nil || s.sessionRepo == nil || s.deviceAuth == nil || s.passkeys == nil || s.mfa == nil {
		return public.MFAResetResult{}, shared.NotConfigured("user, session, device authorization, passkey, and MFA repositories")
	}
	if userID.IsZero() {
		return public.MFAResetResult{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	ts := now.UTC()
	user, err := s.users.LockCustomer(ctx, tx, userID)
	if err != nil {
		return public.MFAResetResult{}, err
	}
	if activeErr := domain.RehydrateUser(user, domain.EnrolledFactors{}).RequireActive(); activeErr != nil {
		return public.MFAResetResult{}, activeErr
	}
	out, err := s.clearLockedUserMFAFactorsTx(ctx, tx, userID)
	if err != nil {
		return public.MFAResetResult{}, err
	}
	if out.SessionsRevoked, err = s.revokeLockedUserSessionsTx(ctx, tx, userID, ts); err != nil {
		return public.MFAResetResult{}, err
	}
	if alertErr := s.security.EmitSecurityAlert(ctx, tx, user, ports.AuthSecurityEvent{
		OccurredAt: ts,
		ActorType:  shared.SecurityActorSystem,
		Action:     shared.AuditMFAReset,
		TargetType: shared.AuditTargetUser,
		TargetID:   userID.String(),
		Outcome:    shared.SecurityOutcomeSuccess,
	}, public.SecurityAlertMFAReset, "", ""); alertErr != nil {
		return public.MFAResetResult{}, alertErr
	}
	return out, nil
}

// ResetUserMFAByEmail resolves an active customer by email and runs ResetUserMFATx in a single global transaction.
func (s *Service) ResetUserMFAByEmail(ctx context.Context, email string, now time.Time) (public.MFAResetResult, error) {
	norm, err := domain.NormalizeEmail(email)
	if err != nil {
		return public.MFAResetResult{}, err
	}
	if s.globalTx == nil || s.users == nil {
		return public.MFAResetResult{}, shared.NotConfigured("global transaction runner and user repository")
	}
	var out public.MFAResetResult
	err = s.globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		user, findErr := s.users.GetUserByNormalizedEmail(txCtx, tx, norm)
		if findErr != nil {
			return findErr
		}
		var resetErr error
		out, resetErr = s.ResetUserMFATx(txCtx, tx, user.ID, now)
		return resetErr
	})
	if err != nil {
		return public.MFAResetResult{}, err
	}
	return out, nil
}

// SuspendTenantTx implements iamspi.HostAdminAdapter.
func (s *Service) SuspendTenantTx(ctx context.Context, tx db.GlobalTx, tenantID public.TenantID, now time.Time) (public.Tenant, [][]byte, error) {
	if s.tenants == nil || s.tenantAPIKeys == nil {
		return public.Tenant{}, nil, shared.NotConfigured("tenant and API key repositories")
	}
	if tenantID.IsZero() {
		return public.Tenant{}, nil, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	var (
		updated           public.Tenant
		revokedKeyDigests [][]byte
	)
	err := db.WithTenantScope(ctx, tx, tenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
		tenant, loadErr := s.tenants.GetTenantForUpdate(tenantCtx, tenantTx, tenantID)
		if loadErr != nil {
			return loadErr
		}
		agg := domain.RehydrateTenant(tenant, nil)
		if suspErr := agg.Suspend(now.UTC()); suspErr != nil {
			return suspErr
		}
		var updErr error
		updated, updErr = s.tenants.UpdateTenantSuspension(tenantCtx, tenantTx, tenantID, agg.Record.SuspendedAt, now.UTC())
		if updErr != nil {
			return updErr
		}
		var revErr error
		revokedKeyDigests, revErr = s.tenantAPIKeys.RevokeAllTenantAPIKeys(tenantCtx, tenantTx, tenantID, now.UTC())
		return revErr
	})
	return updated, revokedKeyDigests, err
}

// UnsuspendTenantTx implements iamspi.HostAdminAdapter.
func (s *Service) UnsuspendTenantTx(ctx context.Context, tx db.GlobalTx, tenantID public.TenantID, now time.Time) (public.Tenant, error) {
	if s.users == nil || s.tenants == nil || s.tenantMembers == nil {
		return public.Tenant{}, shared.NotConfigured("user, tenant, and member repositories")
	}
	if tenantID.IsZero() {
		return public.Tenant{}, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	var updated public.Tenant
	err := db.WithTenantScope(ctx, tx, tenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
		// Acquire owner user share locks in deterministic UUID order before locking iam_tenants
		// so concurrent user suspension and account erasure serialize without AB-BA deadlocks.
		initialMembers, memErr := s.tenantMembers.ListTenantMembers(tenantCtx, tenantTx, tenantID)
		if memErr != nil {
			return memErr
		}
		lockedOwnerStatus, lockErr := s.shareLockTenantOwners(tenantCtx, tenantTx, initialMembers)
		if lockErr != nil {
			return lockErr
		}
		tenant, loadErr := s.tenants.GetTenantForUpdate(tenantCtx, tenantTx, tenantID)
		if loadErr != nil {
			return loadErr
		}
		members, memErr := s.tenantMembers.ListTenantMembers(tenantCtx, tenantTx, tenantID)
		if memErr != nil {
			return memErr
		}
		for i := range members {
			if members[i].Role != public.RoleOwner {
				continue
			}
			if status, locked := lockedOwnerStatus[members[i].UserID]; locked {
				members[i].UserStatus = status
			} else {
				members[i].UserStatus = public.UserSuspended
			}
		}
		agg := domain.RehydrateTenant(tenant, members)
		if unsuspErr := agg.Unsuspend(now.UTC()); unsuspErr != nil {
			return unsuspErr
		}
		var updErr error
		updated, updErr = s.tenants.UpdateTenantSuspension(tenantCtx, tenantTx, tenantID, agg.Record.SuspendedAt, now.UTC())
		return updErr
	})
	return updated, err
}

// InvalidateTenantAPIKeyDigests implements iamspi.HostAdminAdapter.
func (s *Service) InvalidateTenantAPIKeyDigests(ctx context.Context, digests [][]byte) {
	if s.negCache == nil {
		return
	}
	for _, digest := range digests {
		if len(digest) > 0 {
			s.negCache.MarkMissing(ctx, tenantAPIKeyNegCachePrefix+hex.EncodeToString(digest), tenantAPIKeyNegCacheTTL)
		}
	}
}

// RecordSecurityEventTx implements iamspi.HostAdminAdapter.
func (s *Service) RecordSecurityEventTx(ctx context.Context, tx db.GlobalTx, in iamspi.HostSecurityEventInput) error {
	if s.security == nil {
		return shared.NotConfigured("security event recorder")
	}
	id := in.ID
	if id == uuid.Nil() {
		id = uuid.NewV7()
	}
	return s.security.RecordEvent(ctx, tx, ports.AuthSecurityEvent{
		ID:               id,
		OccurredAt:       in.OccurredAt.UTC(),
		ActorType:        in.ActorType,
		ActorID:          in.ActorID,
		ContextTenantID:  in.ContextTenantID,
		Action:           in.Action,
		TargetType:       in.TargetType,
		TargetID:         in.TargetID,
		Outcome:          in.Outcome,
		IPMasked:         in.IPMasked,
		UserAgentSummary: in.UserAgentSummary,
		Reason:           in.Reason,
		Metadata:         in.Metadata,
	})
}

func (s *Service) revokeLockedUserSessionsTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, ts time.Time) (int32, error) {
	if bumpErr := s.users.BumpUserCredentialsRevokedAt(ctx, tx, userID, ts); bumpErr != nil {
		return 0, bumpErr
	}
	digests, err := s.sessionRepo.RevokeOtherSessions(ctx, tx, userID, uuid.Nil(), ts)
	if err != nil {
		return 0, err
	}
	if _, devErr := s.deviceAuth.CancelApprovedDeviceAuthorizationsByApprover(ctx, tx, userID); devErr != nil {
		return 0, devErr
	}
	return clampCountInt32(len(digests)), nil
}

func (s *Service) clearLockedUserMFAFactorsTx(ctx context.Context, tx db.GlobalTx, userID public.UserID) (public.MFAResetResult, error) {
	var (
		out public.MFAResetResult
		err error
	)
	if out.TOTPRemoved, err = s.mfa.DeleteTOTP(ctx, tx, userID); err != nil {
		return public.MFAResetResult{}, err
	}
	if out.PasskeysRemoved, err = s.passkeys.DeleteAllPasskeys(ctx, tx, userID); err != nil {
		return public.MFAResetResult{}, err
	}
	if out.RecoveryCodesRevoked, err = s.mfa.DeleteAllRecoveryCodes(ctx, tx, userID); err != nil {
		return public.MFAResetResult{}, err
	}
	return out, nil
}

func (s *Service) shareLockTenantOwners(
	ctx context.Context,
	tx db.WriteTx,
	members []public.TenantMember,
) (map[public.UserID]public.UserStatus, error) {
	ownerIDs := make([]public.UserID, 0, len(members))
	for _, m := range members {
		if m.Role == public.RoleOwner && !m.UserID.IsZero() && !slices.Contains(ownerIDs, m.UserID) {
			ownerIDs = append(ownerIDs, m.UserID)
		}
	}
	slices.SortFunc(ownerIDs, func(a, b public.UserID) int {
		return strings.Compare(a.String(), b.String())
	})
	statuses := make(map[public.UserID]public.UserStatus, len(ownerIDs))
	for _, ownerID := range ownerIDs {
		user, err := s.users.LockCustomerForShare(ctx, tx, ownerID)
		if shared.HasCode(err, public.CodeUserNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		statuses[ownerID] = user.Status
	}
	return statuses, nil
}

func (s *Service) withinUserDirectoryRead(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	if s.crossRead != nil {
		return s.crossRead.WithinCrossTenantRead(ctx, fn)
	}
	if s.globalTx != nil {
		return s.globalTx.WithinGlobalRead(ctx, nil, fn)
	}
	return shared.NotConfigured("directory read database handle")
}

func (s *Service) withinDirectoryRead(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	if s.crossRead == nil {
		return shared.NotConfigured("directory read database handle")
	}
	return s.crossRead.WithinCrossTenantRead(ctx, fn)
}

func splitTenantSearchQuery(raw string) (string, *uuid.UUID) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if id, err := public.ParseTenantUUID(trimmed); err == nil && id != uuid.Nil() {
		return "", &id
	}
	return pagination.EscapeLike(trimmed), nil
}

func clampCountInt32(n int) int32 {
	const maxCount = 1<<31 - 1
	if n <= 0 {
		return 0
	}
	if n > maxCount {
		return maxCount
	}
	// #nosec G115 -- n is bounded to [1, math.MaxInt32].
	return int32(n)
}

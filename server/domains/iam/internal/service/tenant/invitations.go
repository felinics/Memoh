package tenant

import (
	"context"
	"log/slog"
	"net/url"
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
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	portalurl "github.com/felinics/memoh/v2/server/kernel/weburl/portal"
)

const (
	rateLimitInviteActor   = "iam:invite:actor"
	rateLimitInviteInspect = "invite.inspect"
	inviteDedupPrefix      = "iam.invite:"
)

// CreateInvitation creates an email-bound invitation and either enqueues transactional email
// delivery (when an outbound mailer is configured) or returns a one-time manual invitation path.
func (s *Service) CreateInvitation(ctx context.Context, in public.CreateTenantInvitationInput) (public.IssuedTenantInvitation, error) {
	now := s.clock.Now()
	if err := s.checkTenantActor(in.TenantActor); err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	if s.invitations == nil {
		return public.IssuedTenantInvitation{}, shared.NotConfigured("invitation repository")
	}
	if !s.policy.ValidOrdinaryTenantRole(in.Role) {
		return public.IssuedTenantInvitation{}, domain.FieldError("role", apperr.ViolationInvalidEnum, "a valid non-OWNER tenant role is required")
	}
	invAgg, err := domain.NewInvitation(public.NewTenantInvitationID(), in.TenantID, in.Email, in.Role, in.ActorID, s.settings.InvitationTTLOrDefault(), now)
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	if rateErr := s.rates.AllowBucket(ctx, rateLimitInviteActor, in.ActorID.String(), s.rates.InviteLimit()); rateErr != nil {
		return public.IssuedTenantInvitation{}, rateErr
	}
	token, _, digest, err := crypto.GenerateStructuredToken(public.TenantInvitationTokenPrefix, 0)
	if err != nil {
		return public.IssuedTenantInvitation{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate invitation token")
	}
	var out public.IssuedTenantInvitation
	err = s.withLockedActorTenant(ctx, in.TenantActor, func(txCtx context.Context, tx db.Tx, inviter public.User, tenant public.Tenant) error {
		var txErr error
		out, txErr = s.createInvitationTx(txCtx, tx, in, inviter, tenant, invAgg.Record, token, digest[:])
		return txErr
	})
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	return out, nil
}

func (s *Service) createInvitationTx(
	ctx context.Context,
	tx db.Tx,
	in public.CreateTenantInvitationInput,
	inviter public.User,
	tenant public.Tenant,
	record public.TenantInvitation,
	token string,
	digest []byte,
) (public.IssuedTenantInvitation, error) {
	if err := s.RequireMemberPermission(ctx, tx, in.TenantActor, public.PermInvitationManage); err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	if admErr := s.enforceTenantInviteAdmissionTx(ctx, tx, record.EmailNormalized); admErr != nil {
		return public.IssuedTenantInvitation{}, admErr
	}
	hasPending, err := s.invitations.HasActivePendingTenantInvitation(ctx, tx, in.TenantID, record.EmailNormalized, s.clock.Now())
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	if hasPending {
		return public.IssuedTenantInvitation{}, apperr.New(apperr.KindConflict, public.CodeTenantInvitationAlreadyPending, "an active pending invitation already exists for this email")
	}
	out, err := s.invitations.InsertTenantInvitation(ctx, tx, record, digest)
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	return s.finalizeIssuedInvitationTx(ctx, tx, in.TenantActor, inviter, tenant, out, token, in.Locale, shared.AuditInvitationCreate, "create_tenant_invitation", inviteDedupPrefix+out.ID.String())
}

func (s *Service) finalizeIssuedInvitationTx(
	ctx context.Context,
	tx db.Tx,
	actor public.TenantActor,
	inviter public.User,
	tenant public.Tenant,
	out public.TenantInvitation,
	token, requestedLocale, auditAction, mailOp, dedupKey string,
) (public.IssuedTenantInvitation, error) {
	deliveryMode := public.InvitationDeliveryModeManualLink
	if s.mailer.CanEnqueue() {
		deliveryMode = public.InvitationDeliveryModeEmail
	}
	if auditErr := s.security.RecordTenantAudit(ctx, tx, actor.TenantID, actor.ActorID, auditAction, shared.AuditTargetInvitation, out.ID.String(), map[string]any{
		"delivery_mode": string(deliveryMode),
	}); auditErr != nil {
		return public.IssuedTenantInvitation{}, auditErr
	}
	actionPath := buildTenantInviteActionPath(s.settings.TenantInvitePathPrefixOrDefault(), token)
	if !s.mailer.CanEnqueue() {
		s.logger.InfoContext(ctx, "iam tenant invitation issued in manual link mode",
			slog.String("tenant_id", actor.TenantID.String()),
			slog.String("invitation_id", out.ID.String()),
			slog.String("delivery_mode", string(deliveryMode)),
			slog.String("operation", mailOp),
		)
		return public.IssuedTenantInvitation{
			Invitation:       out,
			DeliveryMode:     deliveryMode,
			ManualInvitePath: actionPath,
		}, nil
	}
	inviteeUserID, locale, err := s.resolveInviteeTarget(ctx, tx, inviter.Locale, out.EmailNormalized, requestedLocale)
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	err = s.mailer.EnqueueTenantInvitationTx(ctx, tx, mailOp, iamspi.TenantInvitationMail{
		DedupKey:        dedupKey,
		RecipientUserID: inviteeUserID,
		ToEmail:         out.EmailNormalized,
		Locale:          locale,
		TenantName:      tenant.DisplayName,
		InviterName:     inviter.DisplayName,
		ScopeTenantID:   actor.TenantID.UUID(),
		ActionPath:      crypto.NewBearer(actionPath),
	})
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	return public.IssuedTenantInvitation{
		Invitation:   out,
		DeliveryMode: deliveryMode,
	}, nil
}

func (s *Service) resolveInviteeTarget(ctx context.Context, tx db.Tx, inviterLocale, emailNormalized, requestedLocale string) (*uuid.UUID, string, error) {
	known, invitee, err := s.sessions.FindUser(ctx, tx, emailNormalized)
	if err != nil {
		return nil, "", err
	}
	if known && invitee.Status != public.UserDeletedTombstone {
		uid := invitee.ID.UUID()
		return &uid, s.locale.Normalize(invitee.Locale), nil
	}
	if loc, ok := s.locale.MatchTag(requestedLocale); ok {
		return nil, loc, nil
	}
	return nil, s.locale.Normalize(inviterLocale), nil
}

// ListInvitations returns a filtered, keyset-paginated page of tenant invitations for a caller with PermMemberRead.
func (s *Service) ListInvitations(ctx context.Context, in public.ListTenantInvitationsInput) (public.ListTenantInvitationsResult, error) {
	if s.invitations == nil {
		return public.ListTenantInvitationsResult{}, shared.NotConfigured("invitation repository")
	}
	now := s.clock.Now()
	baseFilter, digest, pageSize, err := buildInvitationsListBase(in, now)
	if err != nil {
		return public.ListTenantInvitationsResult{}, err
	}

	page, err := paginateTenantRead(ctx, s, tenantCursorPageSpec[public.TenantInvitation]{
		actor:        in.TenantActor,
		perm:         public.PermMemberRead,
		procedure:    procListTenantInvitations,
		sortField:    "created_at",
		sortDir:      pagination.SortDesc,
		filterDigest: digest,
		pageToken:    in.PageToken,
		pageSize:     pageSize,
		fetch: func(txCtx context.Context, tx db.Reader, cursorTs *time.Time, cursorID *uuid.UUID, backward bool) ([]public.TenantInvitation, error) {
			f := baseFilter
			f.CursorTs, f.CursorID, f.Backward = cursorTs, cursorID, backward
			return s.invitations.ListTenantInvitations(txCtx, tx, f)
		},
		cursorFor: func(inv public.TenantInvitation) pagination.Cursor {
			return pagination.TimeUUIDCursor(inv.CreatedAt, inv.ID.UUID())
		},
	})
	if err != nil {
		return public.ListTenantInvitationsResult{}, err
	}
	for i := range page.Items {
		page.Items[i].Status = domain.RehydrateInvitation(page.Items[i]).EffectiveStatus(now)
	}
	return public.ListTenantInvitationsResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// ResendInvitation rotates the token, extends expiry, and either re-dispatches email
// (when an outbound mailer is configured) or returns a new one-time manual invitation path.
func (s *Service) ResendInvitation(ctx context.Context, in public.ResendTenantInvitationInput) (public.IssuedTenantInvitation, error) {
	if err := s.checkTenantActor(in.TenantActor); err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	if s.invitations == nil {
		return public.IssuedTenantInvitation{}, shared.NotConfigured("invitation repository")
	}
	if in.InvitationID.IsZero() {
		return public.IssuedTenantInvitation{}, domain.FieldError("invitation_id", apperr.ViolationRequired, "invitation_id is required")
	}
	if rateErr := s.rates.AllowBucket(ctx, rateLimitInviteActor, in.ActorID.String(), s.rates.InviteLimit()); rateErr != nil {
		return public.IssuedTenantInvitation{}, rateErr
	}
	token, _, digest, err := crypto.GenerateStructuredToken(public.TenantInvitationTokenPrefix, 0)
	if err != nil {
		return public.IssuedTenantInvitation{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate invitation token")
	}
	var out public.IssuedTenantInvitation
	err = s.withLockedActorTenant(ctx, in.TenantActor, func(txCtx context.Context, tx db.Tx, inviter public.User, tenant public.Tenant) error {
		var txErr error
		out, txErr = s.resendInvitationTx(txCtx, tx, in, inviter, tenant, token, digest[:])
		return txErr
	})
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	return out, nil
}

// RevokeInvitation cancels a pending invitation without exposing its token.
func (s *Service) RevokeInvitation(ctx context.Context, in public.RevokeTenantInvitationInput) (public.TenantInvitation, error) {
	if in.InvitationID.IsZero() {
		return public.TenantInvitation{}, domain.FieldError("invitation_id", apperr.ViolationRequired, "invitation_id is required")
	}
	if s.invitations == nil {
		return public.TenantInvitation{}, shared.NotConfigured("invitation repository")
	}
	var out public.TenantInvitation
	err := s.withLockedTenant(ctx, in.TenantActor, func(txCtx context.Context, tx db.Tx, _ public.Tenant) error {
		if err := s.RequireMemberPermission(txCtx, tx, in.TenantActor, public.PermInvitationManage); err != nil {
			return err
		}
		var err error
		out, err = s.invitations.RevokeTenantInvitation(txCtx, tx, in.TenantID, in.InvitationID)
		if err != nil {
			return err
		}
		return s.security.RecordTenantAudit(txCtx, tx, in.TenantID, in.ActorID, shared.AuditInvitationRevoke, shared.AuditTargetInvitation, out.ID.String(), nil)
	})
	if err != nil {
		return public.TenantInvitation{}, err
	}
	return out, nil
}

// InspectTenantInvitation resolves public, PII-masked metadata for a raw invitation token without mutating state.
func (s *Service) InspectTenantInvitation(ctx context.Context, in public.InspectTenantInvitationInput) (public.TenantInvitationPreview, error) {
	token := strings.TrimSpace(in.Token)
	if token == "" {
		return public.TenantInvitationPreview{}, domain.FieldError("token", apperr.ViolationRequired, "invitation token is required")
	}
	if err := s.rates.LimitPublicRequest(ctx, rateLimitInviteInspect, in.ClientIP, ""); err != nil {
		return public.TenantInvitationPreview{}, err
	}
	if s.invitations == nil || s.tx == nil || s.tenants == nil {
		return public.TenantInvitationPreview{}, shared.NotConfigured("invitation preview ports")
	}
	if !public.IsTenantInvitationTokenShape(token) {
		return public.TenantInvitationPreview{}, domain.InvitationUnavailable()
	}
	digest := crypto.SHA256Sum(token)
	var inv public.TenantInvitation
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var discoverErr error
		inv, discoverErr = s.invitations.DiscoverTenantInvitationByHash(txCtx, tx, digest[:])
		return discoverErr
	})
	if err != nil {
		return public.TenantInvitationPreview{}, err
	}
	var tenant public.Tenant
	err = s.tx.WithinTenantRead(ctx, inv.TenantID.UUID(), func(txCtx context.Context, r db.Reader) error {
		var readErr error
		tenant, readErr = s.tenants.GetTenantByID(txCtx, r, inv.TenantID)
		if shared.HasCode(readErr, public.CodeTenantNotFound) || (readErr == nil && tenant.Status == public.TenantDeleted) {
			return domain.InvitationUnavailable()
		}
		return readErr
	})
	if err != nil {
		return public.TenantInvitationPreview{}, err
	}
	return public.TenantInvitationPreview{
		TenantName:  tenant.DisplayName,
		TenantSlug:  tenant.Slug,
		Role:        inv.Role,
		MaskedEmail: public.MaskEmail(inv.EmailNormalized),
		Status:      domain.RehydrateInvitation(inv).EffectiveStatus(s.clock.Now()),
		ExpiresAt:   inv.ExpiresAt,
	}, nil
}

// AcceptTenantInvitation joins the target tenant using the already verified email of an existing customer.
func (s *Service) AcceptTenantInvitation(ctx context.Context, in public.RespondTenantInvitationInput) (public.Membership, error) {
	return s.respondInvitation(ctx, in, true)
}

// DeclineTenantInvitation declines the invitation from the invited account without joining the tenant.
func (s *Service) DeclineTenantInvitation(ctx context.Context, in public.RespondTenantInvitationInput) error {
	_, err := s.respondInvitation(ctx, in, false)
	return err
}

func (s *Service) respondInvitation(ctx context.Context, in public.RespondTenantInvitationInput, accept bool) (public.Membership, error) {
	in.Token = strings.TrimSpace(in.Token)
	v := apperr.NewValidator(public.CodeInvalidInput, "user and invitation token are required")
	if in.UserID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if in.Token == "" {
		v.Add("token", apperr.ViolationRequired, "invitation token is required")
	}
	if err := v.Err(); err != nil {
		return public.Membership{}, err
	}
	if s.invitations == nil {
		return public.Membership{}, shared.NotConfigured("invitation repository")
	}
	var discovered public.TenantInvitation
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		user, err := s.sessions.ActiveUser(txCtx, tx, in.UserID)
		if err != nil {
			return err
		}
		discovered, err = s.DiscoverInvitation(txCtx, tx, in.Token, user.EmailNormalized, s.clock.Now())
		if err == nil && discovered.ID.IsZero() {
			return domain.InvitationUnavailable()
		}
		return err
	})
	if err != nil {
		return public.Membership{}, err
	}
	if s.tx == nil || s.tenants == nil {
		return public.Membership{}, shared.NotConfigured("tenant database transactor")
	}
	var out public.Membership
	err = s.tx.WithinTenantTx(ctx, discovered.TenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		var txErr error
		out, txErr = s.applyInvitationDecisionTx(txCtx, tx, discovered.TenantID, in, accept)
		return txErr
	})
	if err != nil {
		return public.Membership{}, err
	}
	return out, nil
}

func (s *Service) applyInvitationDecisionTx(
	ctx context.Context,
	tx db.Tx,
	tenantID public.TenantID,
	in public.RespondTenantInvitationInput,
	accept bool,
) (public.Membership, error) {
	user, err := s.sessions.ActiveUserForWrite(ctx, tx, in.UserID)
	if err != nil {
		return public.Membership{}, err
	}
	tenant, invite, err := s.LockInvitation(ctx, tx, tenantID, in.Token, user.EmailNormalized)
	if err != nil {
		return public.Membership{}, err
	}
	now := s.clock.Now()
	invAgg := domain.RehydrateInvitation(invite)
	if accept {
		if accErr := invAgg.Accept(user.ID, user.EmailNormalized, now); accErr != nil {
			return public.Membership{}, accErr
		}
		member, accErr := s.AcceptInvitationTx(ctx, tx, tenant, invAgg.Record, user.ID, now)
		return public.Membership{Tenant: tenant, Member: member}, accErr
	}
	if decErr := invAgg.Decline(user.ID, user.EmailNormalized, now); decErr != nil {
		return public.Membership{}, decErr
	}
	if _, respErr := s.invitations.RespondTenantInvitation(ctx, tx, invite.TenantID, invite.ID, user.ID, now, false); respErr != nil {
		return public.Membership{}, respErr
	}
	return public.Membership{}, s.security.RecordTenantAudit(ctx, tx, invite.TenantID, user.ID, shared.AuditInvitationDecline, shared.AuditTargetInvitation, invite.ID.String(), nil)
}

// DiscoverInvitation resolves a pending eligible invitation by raw token digest inside a global tx.
func (s *Service) DiscoverInvitation(ctx context.Context, tx db.GlobalTx, token, email string, at time.Time) (public.TenantInvitation, error) {
	if s.invitations == nil || !public.IsTenantInvitationTokenShape(token) {
		return public.TenantInvitation{}, nil
	}
	digest := crypto.SHA256Sum(token)
	invite, err := s.invitations.DiscoverTenantInvitationByHash(ctx, tx, digest[:])
	if shared.HasCode(err, public.CodeTenantInvitationNotFound) {
		return public.TenantInvitation{}, nil
	}
	if err != nil {
		return public.TenantInvitation{}, err
	}
	if !domain.RehydrateInvitation(invite).IsEligible(email, at) {
		return public.TenantInvitation{}, nil
	}
	return invite, nil
}

// LockInvitation locks the target tenant and invitation FOR UPDATE and re-verifies eligibility.
func (s *Service) LockInvitation(ctx context.Context, tx db.Tx, id public.TenantID, token, email string) (public.Tenant, public.TenantInvitation, error) {
	tenant, err := s.lockTenant(ctx, tx, id)
	if shared.HasCode(err, public.CodeTenantNotFound) {
		return public.Tenant{}, public.TenantInvitation{}, domain.InvitationUnavailable()
	}
	if err != nil {
		return public.Tenant{}, public.TenantInvitation{}, err
	}
	digest := crypto.SHA256Sum(token)
	invite, err := s.invitations.GetTenantInvitationForUpdate(ctx, tx, id, digest[:])
	if err != nil {
		return public.Tenant{}, public.TenantInvitation{}, err
	}
	if !domain.RehydrateInvitation(invite).IsEligible(email, s.clock.Now()) {
		return public.Tenant{}, public.TenantInvitation{}, domain.InvitationUnavailable()
	}
	return tenant, invite, nil
}

// AcceptInvitationTx marks the invitation accepted, adds the member if absent, and emits audit events.
func (s *Service) AcceptInvitationTx(ctx context.Context, tx db.Tx, tenant public.Tenant, invite public.TenantInvitation, id public.UserID, now time.Time) (public.TenantMember, error) {
	if _, err := s.invitations.RespondTenantInvitation(ctx, tx, invite.TenantID, invite.ID, id, now, true); err != nil {
		return public.TenantMember{}, err
	}
	member, err := s.tenantMembers.GetTenantMember(ctx, tx, invite.TenantID, id)
	if shared.HasCode(err, public.CodeMemberNotFound) {
		tenantAgg, loadErr := s.loadTenantAggregate(ctx, tx, tenant)
		if loadErr != nil {
			return public.TenantMember{}, loadErr
		}
		candidate, evt, domErr := tenantAgg.AddMember(id, invite.Role, now)
		if domErr != nil {
			return public.TenantMember{}, domErr
		}
		member, err = s.persistAddedMember(ctx, tx, candidate, evt)
	}
	if err != nil {
		return public.TenantMember{}, err
	}
	return member, s.security.RecordTenantAudit(ctx, tx, invite.TenantID, id, shared.AuditInvitationAccept, shared.AuditTargetInvitation, invite.ID.String(), nil)
}

func (s *Service) resendInvitationTx(
	ctx context.Context,
	tx db.Tx,
	in public.ResendTenantInvitationInput,
	inviter public.User,
	tenant public.Tenant,
	token string,
	digest []byte,
) (public.IssuedTenantInvitation, error) {
	if err := s.RequireMemberPermission(ctx, tx, in.TenantActor, public.PermInvitationManage); err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	existing, err := s.invitations.GetTenantInvitationByIDForUpdate(ctx, tx, in.TenantID, in.InvitationID)
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	now := s.clock.Now()
	if domain.RehydrateInvitation(existing).EffectiveStatus(now) != public.TenantInvitationPending {
		return public.IssuedTenantInvitation{}, apperr.New(apperr.KindPrecondition, public.CodeTenantInvitationNotPending, "only active pending invitations can be resent")
	}
	if admErr := s.enforceTenantInviteAdmissionTx(ctx, tx, existing.EmailNormalized); admErr != nil {
		return public.IssuedTenantInvitation{}, admErr
	}
	out, err := s.invitations.RotatePendingTenantInvitation(ctx, tx, in.TenantID, in.InvitationID, digest, now.Add(s.settings.InvitationTTLOrDefault()), now)
	if err != nil {
		return public.IssuedTenantInvitation{}, err
	}
	dedupKey := inviteDedupPrefix + out.ID.String() + ":resend:" + uuid.NewV7().String()
	return s.finalizeIssuedInvitationTx(ctx, tx, in.TenantActor, inviter, tenant, out, token, in.Locale, shared.AuditInvitationResend, "resend_tenant_invitation", dedupKey)
}

func (s *Service) enforceTenantInviteAdmissionTx(ctx context.Context, tx db.Tx, emailNormalized string) error {
	policy, err := shared.ResolveAdmissionPolicy(ctx, tx, s.signupAdmission, s.settings.Admission)
	if err != nil {
		return err
	}
	if policy.OpenSignup || policy.AllowTenantInviteSignup {
		return nil
	}
	if s.users == nil {
		return shared.NotConfigured("user repository")
	}
	hasActive, err := s.users.HasActiveUserByNormalizedEmail(ctx, tx, emailNormalized)
	if err != nil {
		return err
	}
	if !hasActive {
		return domain.TenantInviteSignupDisabled()
	}
	return nil
}

func buildInvitationsListBase(
	in public.ListTenantInvitationsInput,
	now time.Time,
) (ports.ListTenantInvitationsFilter, string, int32, error) {
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultTenantListPageSize, maxTenantListPageSize)
	if err != nil {
		return ports.ListTenantInvitationsFilter{}, "", 0, err
	}
	statuses, err := normalizeInvitationStatusFilter(in.Statuses)
	if err != nil {
		return ports.ListTenantInvitationsFilter{}, "", 0, err
	}
	trimmedQuery := strings.TrimSpace(in.Query)
	digest := pagination.NewFilterHasher().
		StringSet("statuses", statuses).
		String("query", trimmedQuery).
		Hex()
	baseFilter := ports.ListTenantInvitationsFilter{
		TenantID:  in.TenantID,
		Statuses:  statuses,
		Now:       now,
		QueryLike: pagination.EscapeLike(trimmedQuery),
		Limit:     pageSize + 1,
	}
	return baseFilter, digest, pageSize, nil
}

func normalizeInvitationStatusFilter(statuses []public.TenantInvitationStatus) ([]string, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(statuses))
	for _, st := range statuses {
		val := public.TenantInvitationStatus(strings.ToUpper(strings.TrimSpace(string(st))))
		switch val {
		case public.TenantInvitationPending, public.TenantInvitationAccepted, public.TenantInvitationRevoked, public.TenantInvitationExpired:
			if !slices.Contains(out, string(val)) {
				out = append(out, string(val))
			}
		default:
			return nil, domain.FieldError("statuses", apperr.ViolationInvalidEnum, "invalid invitation status filter")
		}
	}
	return out, nil
}

func buildTenantInviteActionPath(prefix, token string) string {
	if prefix == portalurl.PathTenantInvitePrefix {
		return portalurl.TenantInvite(token)
	}
	return prefix + url.PathEscape(strings.TrimSpace(token))
}

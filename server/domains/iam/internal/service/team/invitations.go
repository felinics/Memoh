package team

import (
	"context"
	"log/slog"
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
)

const (
	rateLimitInviteActor   = "iam:invite:actor"
	rateLimitInviteInspect = "invite.inspect"
	inviteDedupPrefix      = "iam.invite:"
)

// CreateInvitation creates an email-bound invitation and either enqueues transactional email
// delivery (when an outbound mailer is configured) or returns a one-time manual invitation path.
func (s *Service) CreateInvitation(ctx context.Context, in public.CreateTeamInvitationInput) (public.IssuedTeamInvitation, error) {
	now := s.clock.Now()
	if err := s.checkTeamActor(in.TeamActor); err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	if s.invitations == nil {
		return public.IssuedTeamInvitation{}, shared.NotConfigured("invitation repository")
	}
	if !s.policy.ValidOrdinaryTeamRole(in.Role) {
		return public.IssuedTeamInvitation{}, domain.FieldError("role", apperr.ViolationInvalidEnum, "a valid non-OWNER team role is required")
	}
	invAgg, err := domain.NewInvitation(public.NewTeamInvitationID(), in.TeamID, in.Email, in.Role, in.ActorID, s.settings.InvitationTTLOrDefault(), now)
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	if rateErr := s.rates.AllowBucket(ctx, rateLimitInviteActor, in.ActorID.String(), s.rates.InviteLimit()); rateErr != nil {
		return public.IssuedTeamInvitation{}, rateErr
	}
	token, _, digest, err := crypto.GenerateStructuredToken(public.TeamInvitationTokenPrefix, 0)
	if err != nil {
		return public.IssuedTeamInvitation{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate invitation token")
	}
	var out public.IssuedTeamInvitation
	err = s.withLockedTeam(ctx, in.TeamActor, func(txCtx context.Context, tx db.Tx, team public.Team) error {
		var txErr error
		out, txErr = s.createInvitationTx(txCtx, tx, in, team, invAgg.Record, token, digest[:])
		return txErr
	})
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	return out, nil
}

func (s *Service) createInvitationTx(
	ctx context.Context,
	tx db.Tx,
	in public.CreateTeamInvitationInput,
	team public.Team,
	record public.TeamInvitation,
	token string,
	digest []byte,
) (public.IssuedTeamInvitation, error) {
	if err := s.RequireMemberPermission(ctx, tx, in.TeamActor, public.PermInvitationManage); err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	inviter, err := s.sessions.ActiveUser(ctx, tx, in.ActorID)
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	if admErr := s.enforceTeamInviteAdmissionTx(ctx, tx, record.EmailNormalized); admErr != nil {
		return public.IssuedTeamInvitation{}, admErr
	}
	hasPending, err := s.invitations.HasActivePendingTeamInvitation(ctx, tx, in.TeamID, record.EmailNormalized, s.clock.Now())
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	if hasPending {
		return public.IssuedTeamInvitation{}, apperr.New(apperr.KindConflict, public.CodeTeamInvitationAlreadyPending, "an active pending invitation already exists for this email")
	}
	out, err := s.invitations.InsertTeamInvitation(ctx, tx, record, digest)
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	return s.finalizeIssuedInvitationTx(ctx, tx, in.TeamActor, inviter, team, out, token, in.Locale, shared.AuditInvitationCreate, "create_team_invitation", inviteDedupPrefix+out.ID.String())
}

func (s *Service) finalizeIssuedInvitationTx(
	ctx context.Context,
	tx db.Tx,
	actor public.TeamActor,
	inviter public.User,
	team public.Team,
	out public.TeamInvitation,
	token, requestedLocale, auditAction, mailOp, dedupKey string,
) (public.IssuedTeamInvitation, error) {
	deliveryMode := public.InvitationDeliveryModeManualLink
	if s.mailer.CanEnqueue() {
		deliveryMode = public.InvitationDeliveryModeEmail
	}
	if auditErr := s.security.RecordTeamAudit(ctx, tx, actor.TeamID, actor.ActorID, auditAction, shared.AuditTargetInvitation, out.ID.String(), map[string]any{
		"delivery_mode": string(deliveryMode),
	}); auditErr != nil {
		return public.IssuedTeamInvitation{}, auditErr
	}
	actionPath := s.settings.TeamInvitePathPrefixOrDefault() + token
	if !s.mailer.CanEnqueue() {
		s.logger.InfoContext(ctx, "iam team invitation issued in manual link mode",
			slog.String("team_id", actor.TeamID.String()),
			slog.String("invitation_id", out.ID.String()),
			slog.String("delivery_mode", string(deliveryMode)),
			slog.String("operation", mailOp),
		)
		return public.IssuedTeamInvitation{
			Invitation:       out,
			DeliveryMode:     deliveryMode,
			ManualInvitePath: actionPath,
		}, nil
	}
	inviteeUserID, locale, err := s.resolveInviteeTarget(ctx, tx, inviter.Locale, out.EmailNormalized, requestedLocale)
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	err = s.mailer.EnqueueTeamInvitationTx(ctx, tx, mailOp, iamspi.TeamInvitationMail{
		DedupKey:        dedupKey,
		RecipientUserID: inviteeUserID,
		ToEmail:         out.EmailNormalized,
		Locale:          locale,
		TeamName:        team.DisplayName,
		InviterName:     inviter.DisplayName,
		ScopeTeamID:     actor.TeamID.UUID(),
		ActionPath:      crypto.NewBearer(actionPath),
	})
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	return public.IssuedTeamInvitation{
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

// ListInvitations returns a filtered, keyset-paginated page of team invitations for a caller with PermMemberRead.
func (s *Service) ListInvitations(ctx context.Context, in public.ListTeamInvitationsInput) (public.ListTeamInvitationsResult, error) {
	if s.invitations == nil {
		return public.ListTeamInvitationsResult{}, shared.NotConfigured("invitation repository")
	}
	now := s.clock.Now()
	baseFilter, digest, pageSize, err := buildInvitationsListBase(in, now)
	if err != nil {
		return public.ListTeamInvitationsResult{}, err
	}

	page, err := paginateTeamRead(ctx, s, teamCursorPageSpec[public.TeamInvitation]{
		actor:        in.TeamActor,
		perm:         public.PermMemberRead,
		procedure:    procListTeamInvitations,
		sortField:    "created_at",
		sortDir:      pagination.SortDesc,
		filterDigest: digest,
		pageToken:    in.PageToken,
		pageSize:     pageSize,
		fetch: func(txCtx context.Context, tx db.Reader, cursorTs *time.Time, cursorID *uuid.UUID, backward bool) ([]public.TeamInvitation, error) {
			f := baseFilter
			f.CursorTs, f.CursorID, f.Backward = cursorTs, cursorID, backward
			return s.invitations.ListTeamInvitations(txCtx, tx, f)
		},
		cursorFor: func(inv public.TeamInvitation) pagination.Cursor {
			return pagination.TimeUUIDCursor(inv.CreatedAt, inv.ID.UUID())
		},
	})
	if err != nil {
		return public.ListTeamInvitationsResult{}, err
	}
	for i := range page.Items {
		page.Items[i].Status = domain.RehydrateInvitation(page.Items[i]).EffectiveStatus(now)
	}
	return public.ListTeamInvitationsResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// ResendInvitation rotates the token, extends expiry, and either re-dispatches email
// (when an outbound mailer is configured) or returns a new one-time manual invitation path.
func (s *Service) ResendInvitation(ctx context.Context, in public.ResendTeamInvitationInput) (public.IssuedTeamInvitation, error) {
	if err := s.checkTeamActor(in.TeamActor); err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	if s.invitations == nil {
		return public.IssuedTeamInvitation{}, shared.NotConfigured("invitation repository")
	}
	if in.InvitationID.IsZero() {
		return public.IssuedTeamInvitation{}, domain.FieldError("invitation_id", apperr.ViolationRequired, "invitation_id is required")
	}
	if rateErr := s.rates.AllowBucket(ctx, rateLimitInviteActor, in.ActorID.String(), s.rates.InviteLimit()); rateErr != nil {
		return public.IssuedTeamInvitation{}, rateErr
	}
	token, _, digest, err := crypto.GenerateStructuredToken(public.TeamInvitationTokenPrefix, 0)
	if err != nil {
		return public.IssuedTeamInvitation{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate invitation token")
	}
	var out public.IssuedTeamInvitation
	err = s.withLockedTeam(ctx, in.TeamActor, func(txCtx context.Context, tx db.Tx, team public.Team) error {
		var txErr error
		out, txErr = s.resendInvitationTx(txCtx, tx, in, team, token, digest[:])
		return txErr
	})
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	return out, nil
}

// RevokeInvitation cancels a pending invitation without exposing its token.
func (s *Service) RevokeInvitation(ctx context.Context, in public.RevokeTeamInvitationInput) (public.TeamInvitation, error) {
	if in.InvitationID.IsZero() {
		return public.TeamInvitation{}, domain.FieldError("invitation_id", apperr.ViolationRequired, "invitation_id is required")
	}
	if s.invitations == nil {
		return public.TeamInvitation{}, shared.NotConfigured("invitation repository")
	}
	var out public.TeamInvitation
	err := s.withLockedTeam(ctx, in.TeamActor, func(txCtx context.Context, tx db.Tx, _ public.Team) error {
		if err := s.RequireMemberPermission(txCtx, tx, in.TeamActor, public.PermInvitationManage); err != nil {
			return err
		}
		var err error
		out, err = s.invitations.RevokeTeamInvitation(txCtx, tx, in.TeamID, in.InvitationID)
		if err != nil {
			return err
		}
		return s.security.RecordTeamAudit(txCtx, tx, in.TeamID, in.ActorID, shared.AuditInvitationRevoke, shared.AuditTargetInvitation, out.ID.String(), nil)
	})
	if err != nil {
		return public.TeamInvitation{}, err
	}
	return out, nil
}

// InspectTeamInvitation resolves public, PII-masked metadata for a raw invitation token without mutating state.
func (s *Service) InspectTeamInvitation(ctx context.Context, in public.InspectTeamInvitationInput) (public.TeamInvitationPreview, error) {
	token := strings.TrimSpace(in.Token)
	if token == "" {
		return public.TeamInvitationPreview{}, domain.FieldError("token", apperr.ViolationRequired, "invitation token is required")
	}
	if err := s.rates.LimitPublicRequest(ctx, rateLimitInviteInspect, in.ClientIP, ""); err != nil {
		return public.TeamInvitationPreview{}, err
	}
	if s.invitations == nil || s.tx == nil || s.teams == nil {
		return public.TeamInvitationPreview{}, shared.NotConfigured("invitation preview ports")
	}
	if !public.IsTeamInvitationTokenShape(token) {
		return public.TeamInvitationPreview{}, domain.InvitationUnavailable()
	}
	digest := crypto.SHA256Sum(token)
	var inv public.TeamInvitation
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var discoverErr error
		inv, discoverErr = s.invitations.DiscoverTeamInvitationByHash(txCtx, tx, digest[:])
		return discoverErr
	})
	if err != nil {
		return public.TeamInvitationPreview{}, err
	}
	var team public.Team
	err = s.tx.WithinTeamRead(ctx, inv.TeamID.UUID(), func(txCtx context.Context, r db.Reader) error {
		var readErr error
		team, readErr = s.teams.GetTeamByID(txCtx, r, inv.TeamID)
		if shared.HasCode(readErr, public.CodeTeamNotFound) || (readErr == nil && team.Status == public.TeamDeleted) {
			return domain.InvitationUnavailable()
		}
		return readErr
	})
	if err != nil {
		return public.TeamInvitationPreview{}, err
	}
	return public.TeamInvitationPreview{
		TeamName:    team.DisplayName,
		TeamSlug:    team.Slug,
		Role:        inv.Role,
		MaskedEmail: domain.MaskEmail(inv.EmailNormalized),
		Status:      domain.RehydrateInvitation(inv).EffectiveStatus(s.clock.Now()),
		ExpiresAt:   inv.ExpiresAt,
	}, nil
}

// AcceptTeamInvitation joins the target team using the already verified email of an existing customer.
func (s *Service) AcceptTeamInvitation(ctx context.Context, in public.RespondTeamInvitationInput) (public.Membership, error) {
	return s.respondInvitation(ctx, in, true)
}

// DeclineTeamInvitation declines the invitation from the invited account without joining the team.
func (s *Service) DeclineTeamInvitation(ctx context.Context, in public.RespondTeamInvitationInput) error {
	_, err := s.respondInvitation(ctx, in, false)
	return err
}

func (s *Service) respondInvitation(ctx context.Context, in public.RespondTeamInvitationInput, accept bool) (public.Membership, error) {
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
	var discovered public.TeamInvitation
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
	if s.tx == nil || s.teams == nil {
		return public.Membership{}, shared.NotConfigured("team database transactor")
	}
	var out public.Membership
	err = s.tx.WithinTeamTx(ctx, discovered.TeamID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		var txErr error
		out, txErr = s.applyInvitationDecisionTx(txCtx, tx, discovered.TeamID, in, accept)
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
	teamID public.TeamID,
	in public.RespondTeamInvitationInput,
	accept bool,
) (public.Membership, error) {
	user, err := s.sessions.ActiveUserForWrite(ctx, tx, in.UserID)
	if err != nil {
		return public.Membership{}, err
	}
	team, invite, err := s.LockInvitation(ctx, tx, teamID, in.Token, user.EmailNormalized)
	if err != nil {
		return public.Membership{}, err
	}
	now := s.clock.Now()
	invAgg := domain.RehydrateInvitation(invite)
	if !accept {
		if decErr := invAgg.Decline(user.ID, user.EmailNormalized, now); decErr != nil {
			return public.Membership{}, decErr
		}
		if _, respErr := s.invitations.RespondTeamInvitation(ctx, tx, invite.TeamID, invite.ID, user.ID, now, false); respErr != nil {
			return public.Membership{}, respErr
		}
		return public.Membership{}, s.security.RecordTeamAudit(ctx, tx, invite.TeamID, user.ID, shared.AuditInvitationDecline, shared.AuditTargetInvitation, invite.ID.String(), nil)
	}
	if accErr := invAgg.Accept(user.ID, user.EmailNormalized, now); accErr != nil {
		return public.Membership{}, accErr
	}
	member, accErr := s.AcceptInvitationTx(ctx, tx, team, invAgg.Record, user.ID, now)
	if accErr != nil {
		return public.Membership{}, accErr
	}
	if s.users != nil {
		if prefErr := s.users.UpdateUserLastTeamID(ctx, tx, user.ID, &team.ID); prefErr != nil {
			return public.Membership{}, prefErr
		}
	}
	return public.Membership{Team: team, Member: member}, nil
}

// DiscoverInvitation resolves a pending eligible invitation by raw token digest inside a global tx.
func (s *Service) DiscoverInvitation(ctx context.Context, tx db.GlobalTx, token, email string, at time.Time) (public.TeamInvitation, error) {
	if s.invitations == nil || !public.IsTeamInvitationTokenShape(token) {
		return public.TeamInvitation{}, nil
	}
	digest := crypto.SHA256Sum(token)
	invite, err := s.invitations.DiscoverTeamInvitationByHash(ctx, tx, digest[:])
	if shared.HasCode(err, public.CodeTeamInvitationNotFound) {
		return public.TeamInvitation{}, nil
	}
	if err != nil {
		return public.TeamInvitation{}, err
	}
	if !domain.RehydrateInvitation(invite).IsEligible(email, at) {
		return public.TeamInvitation{}, nil
	}
	return invite, nil
}

// LockInvitation locks the target team and invitation FOR UPDATE and re-verifies eligibility.
func (s *Service) LockInvitation(ctx context.Context, tx db.Tx, id public.TeamID, token, email string) (public.Team, public.TeamInvitation, error) {
	team, err := s.lockTeam(ctx, tx, id)
	if shared.HasCode(err, public.CodeTeamNotFound) {
		return public.Team{}, public.TeamInvitation{}, domain.InvitationUnavailable()
	}
	if err != nil {
		return public.Team{}, public.TeamInvitation{}, err
	}
	digest := crypto.SHA256Sum(token)
	invite, err := s.invitations.GetTeamInvitationForUpdate(ctx, tx, id, digest[:])
	if err != nil {
		return public.Team{}, public.TeamInvitation{}, err
	}
	if !domain.RehydrateInvitation(invite).IsEligible(email, s.clock.Now()) {
		return public.Team{}, public.TeamInvitation{}, domain.InvitationUnavailable()
	}
	return team, invite, nil
}

// AcceptInvitationTx marks the invitation accepted, adds the member if absent, and emits audit events.
func (s *Service) AcceptInvitationTx(ctx context.Context, tx db.Tx, team public.Team, invite public.TeamInvitation, id public.UserID, now time.Time) (public.TeamMember, error) {
	if _, err := s.invitations.RespondTeamInvitation(ctx, tx, invite.TeamID, invite.ID, id, now, true); err != nil {
		return public.TeamMember{}, err
	}
	member, err := s.teamMembers.GetTeamMember(ctx, tx, invite.TeamID, id)
	if shared.HasCode(err, public.CodeMemberNotFound) {
		teamAgg, loadErr := s.loadTeamAggregate(ctx, tx, team)
		if loadErr != nil {
			return public.TeamMember{}, loadErr
		}
		candidate, evt, domErr := teamAgg.AddMember(id, invite.Role, now)
		if domErr != nil {
			return public.TeamMember{}, domErr
		}
		member, err = s.persistAddedMember(ctx, tx, candidate, evt)
	}
	if err != nil {
		return public.TeamMember{}, err
	}
	return member, s.security.RecordTeamAudit(ctx, tx, invite.TeamID, id, shared.AuditInvitationAccept, shared.AuditTargetInvitation, invite.ID.String(), nil)
}

func (s *Service) resendInvitationTx(
	ctx context.Context,
	tx db.Tx,
	in public.ResendTeamInvitationInput,
	team public.Team,
	token string,
	digest []byte,
) (public.IssuedTeamInvitation, error) {
	if err := s.RequireMemberPermission(ctx, tx, in.TeamActor, public.PermInvitationManage); err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	inviter, err := s.sessions.ActiveUser(ctx, tx, in.ActorID)
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	existing, err := s.invitations.GetTeamInvitationByIDForUpdate(ctx, tx, in.TeamID, in.InvitationID)
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	now := s.clock.Now()
	if domain.RehydrateInvitation(existing).EffectiveStatus(now) != public.TeamInvitationPending {
		return public.IssuedTeamInvitation{}, apperr.New(apperr.KindPrecondition, public.CodeTeamInvitationNotPending, "only active pending invitations can be resent")
	}
	if admErr := s.enforceTeamInviteAdmissionTx(ctx, tx, existing.EmailNormalized); admErr != nil {
		return public.IssuedTeamInvitation{}, admErr
	}
	out, err := s.invitations.RotatePendingTeamInvitation(ctx, tx, in.TeamID, in.InvitationID, digest, now.Add(s.settings.InvitationTTLOrDefault()), now)
	if err != nil {
		return public.IssuedTeamInvitation{}, err
	}
	dedupKey := inviteDedupPrefix + out.ID.String() + ":resend:" + uuid.NewV7().String()
	return s.finalizeIssuedInvitationTx(ctx, tx, in.TeamActor, inviter, team, out, token, in.Locale, shared.AuditInvitationResend, "resend_team_invitation", dedupKey)
}

func (s *Service) enforceTeamInviteAdmissionTx(ctx context.Context, tx db.Tx, emailNormalized string) error {
	policy, err := shared.ResolveAdmissionPolicy(ctx, tx, s.signupAdmission, s.settings.Admission)
	if err != nil {
		return err
	}
	if policy.OpenSignup || policy.AllowTeamInviteSignup {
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
		return domain.TeamInviteSignupDisabled()
	}
	return nil
}

func buildInvitationsListBase(
	in public.ListTeamInvitationsInput,
	now time.Time,
) (ports.ListTeamInvitationsFilter, string, int32, error) {
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultTeamListPageSize, maxTeamListPageSize)
	if err != nil {
		return ports.ListTeamInvitationsFilter{}, "", 0, err
	}
	statuses, err := normalizeInvitationStatusFilter(in.Statuses)
	if err != nil {
		return ports.ListTeamInvitationsFilter{}, "", 0, err
	}
	trimmedQuery := strings.TrimSpace(in.Query)
	digest := pagination.NewFilterHasher().
		StringSet("statuses", statuses).
		String("query", trimmedQuery).
		Hex()
	baseFilter := ports.ListTeamInvitationsFilter{
		TeamID:    in.TeamID,
		Statuses:  statuses,
		Now:       now,
		QueryLike: pagination.EscapeLike(trimmedQuery),
		Limit:     pageSize + 1,
	}
	return baseFilter, digest, pageSize, nil
}

func normalizeInvitationStatusFilter(statuses []public.TeamInvitationStatus) ([]string, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(statuses))
	for _, st := range statuses {
		val := public.TeamInvitationStatus(strings.ToUpper(strings.TrimSpace(string(st))))
		switch val {
		case public.TeamInvitationPending, public.TeamInvitationAccepted, public.TeamInvitationRevoked, public.TeamInvitationExpired:
			if !slices.Contains(out, string(val)) {
				out = append(out, string(val))
			}
		default:
			return nil, domain.FieldError("statuses", apperr.ViolationInvalidEnum, "invalid invitation status filter")
		}
	}
	return out, nil
}

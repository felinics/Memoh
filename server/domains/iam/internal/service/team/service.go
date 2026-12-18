// Package team implements IAM team lifecycle, membership management, and team invitations.
package team

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	metricTeamActionCreate  = "create"
	defaultTeamListPageSize = pagination.DefaultPageSize
	maxTeamListPageSize     = pagination.MaxPageSize
	procListMyTeams         = "/memoh.iam.v1.TeamService/ListMyTeams"
	procListTeamMembers     = "/memoh.iam.v1.TeamService/ListTeamMembers"
	procListTeamInvitations = "/memoh.iam.v1.TeamService/ListTeamInvitations"
)

// Deps bundles the narrow dependencies required by the team service.
type Deps struct {
	Tx              db.TeamTransactor
	SystemReader    db.SystemReadRunner
	GlobalReader    db.GlobalReader
	Users           ports.UserCoreRepository
	Teams           ports.TeamCoreRepository
	TeamMembers     ports.TeamMemberRepository
	TeamPurge       ports.TeamPurgeRepository
	Invitations     ports.InvitationRepository
	SignupAdmission iamspi.SignupAdmissionHook
	Events          events.Publisher
	Jobs            jobs.Enqueuer
	Flags           flags.Evaluator
	Mailer          *shared.OutboundMailer
	Middlewares     iamspi.TeamAdmissionMiddlewares
	Sessions        *shared.SessionHelper
	Security        *shared.SecurityRecorder
	Rates           *shared.RateGuard
	Policy          *shared.Policy
	Metrics         *metrics.Recorder
	Locale          *i18n.Matcher
	CursorSealer    *pagination.Sealer
	Logger          *slog.Logger
	Clock           shared.Clock
	Settings        shared.CustomerSettings
}

// Service orchestrates team creation, queries, membership management, invitations, and team deletion lifecycle.
type Service struct {
	tx              db.TeamTransactor
	crossRead       db.CrossTenantReader
	users           ports.UserCoreRepository
	teams           ports.TeamCoreRepository
	teamMembers     ports.TeamMemberRepository
	teamPurge       ports.TeamPurgeRepository
	invitations     ports.InvitationRepository
	signupAdmission iamspi.SignupAdmissionHook
	events          events.Publisher
	jobs            jobs.Enqueuer
	flags           flags.Evaluator
	mailer          *shared.OutboundMailer
	middlewares     iamspi.TeamAdmissionMiddlewares
	sessions        *shared.SessionHelper
	security        *shared.SecurityRecorder
	rates           *shared.RateGuard
	policy          *shared.Policy
	metrics         *metrics.Recorder
	locale          *i18n.Matcher
	cursorSealer    *pagination.Sealer
	logger          *slog.Logger
	clock           shared.Clock
	settings        shared.CustomerSettings
}

// New constructs a team Service.
func New(d Deps) *Service {
	loc := d.Locale
	if loc == nil {
		loc = i18n.DefaultMatcher()
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Service{
		tx:              d.Tx,
		crossRead:       shared.NewCrossTenantReader(d.SystemReader, d.GlobalReader),
		users:           d.Users,
		teams:           d.Teams,
		teamMembers:     d.TeamMembers,
		teamPurge:       d.TeamPurge,
		invitations:     d.Invitations,
		signupAdmission: d.SignupAdmission,
		events:          d.Events,
		jobs:            d.Jobs,
		flags:           d.Flags,
		mailer:          d.Mailer,
		middlewares:     d.Middlewares,
		sessions:        d.Sessions,
		security:        d.Security,
		rates:           d.Rates,
		policy:          d.Policy,
		metrics:         d.Metrics,
		locale:          loc,
		cursorSealer:    d.CursorSealer,
		logger:          logger,
		clock:           d.Clock,
		settings:        d.Settings,
	}
}

// RequireMemberPermission enforces both DB team role permissions (via SPI TeamRolePolicy)
// and machine credential scope upper bounds.
func (s *Service) RequireMemberPermission(ctx context.Context, tx db.Reader, in public.TeamActor, perm authctx.Permission) error {
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	member, err := s.teamMembers.GetTeamMember(ctx, tx, in.TeamID, in.ActorID)
	if err != nil && !shared.HasCode(err, public.CodeMemberNotFound) {
		return err
	}
	if err != nil || !slices.Contains(s.policy.RolePermissions(member.Role), perm) {
		return domain.TeamForbidden()
	}
	return nil
}

func (s *Service) requireMultiTenant(ctx context.Context, op string) error {
	if !s.settings.IsSingleTenant() {
		return nil
	}
	s.logger.WarnContext(ctx, "iam team operation rejected in single-tenant mode",
		slog.String("operation", op),
		slog.String("tenancy_mode", string(s.settings.TenancyMode)),
	)
	return domain.SingleTenantMode("operation is not available in single-tenant mode")
}

func (s *Service) checkTeamActor(in public.TeamActor) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "team_id and actor_id are required")
	if in.TeamID.IsZero() {
		v.Add("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if in.ActorID.IsZero() {
		v.Add("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if err := v.Err(); err != nil {
		return err
	}
	if s.tx == nil || s.teams == nil || s.teamMembers == nil {
		return shared.NotConfigured("team database ports")
	}
	return nil
}

func (s *Service) withLockedTeam(ctx context.Context, in public.TeamActor, fn func(context.Context, db.Tx, public.Team) error) error {
	if err := s.checkTeamActor(in); err != nil {
		return err
	}
	return s.tx.WithinTeamTx(ctx, in.TeamID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		team, err := s.lockTeam(txCtx, tx, in.TeamID)
		if err != nil {
			return err
		}
		return fn(txCtx, tx, team)
	})
}

// withLockedActorTeam share-locks the acting customer (and locks any interactive browser
// session) before acquiring the team row lock FOR UPDATE, preserving the canonical
// iam_users -> iam_sessions -> iam_teams lock order and preventing suspended actors or
// revoked sessions from committing invitation mutations.
func (s *Service) withLockedActorTeam(
	ctx context.Context,
	in public.TeamActor,
	fn func(context.Context, db.Tx, public.User, public.Team) error,
) error {
	if err := s.checkTeamActor(in); err != nil {
		return err
	}
	sessionID, hasSession, err := shared.ResolveCallerSession(ctx, in.ActorID, uuid.Nil())
	if err != nil {
		return err
	}
	return s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		actor, activeErr := s.sessions.ActiveUserForShare(txCtx, tx, in.ActorID)
		if activeErr != nil {
			return activeErr
		}
		if sessErr := s.sessions.VerifyCallerSessionTx(txCtx, tx, in.ActorID, sessionID, hasSession); sessErr != nil {
			return sessErr
		}
		return db.WithTeamScope(txCtx, tx, in.TeamID.UUID(), func(teamCtx context.Context, teamTx db.Tx) error {
			team, lockErr := s.lockTeam(teamCtx, teamTx, in.TeamID)
			if lockErr != nil {
				return lockErr
			}
			return fn(teamCtx, teamTx, actor, team)
		})
	})
}

func (s *Service) withTeamRead(ctx context.Context, in public.TeamActor, fn func(context.Context, db.Reader, public.Team) error) error {
	if err := s.checkTeamActor(in); err != nil {
		return err
	}
	return s.tx.WithinTeamRead(ctx, in.TeamID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		team, err := s.teams.GetTeamByID(txCtx, tx, in.TeamID)
		if err != nil {
			return err
		}
		if !domain.RehydrateTeam(team, nil).IsReadableInLifeline() {
			return domain.TeamNotFound()
		}
		return fn(txCtx, tx, team)
	})
}

// withTeamReadPermission verifies team readability and perm in a single joined query before running fn.
func (s *Service) withTeamReadPermission(
	ctx context.Context,
	in public.TeamActor,
	perm authctx.Permission,
	fn func(context.Context, db.Reader, public.Team) error,
) error {
	if err := s.checkTeamActor(in); err != nil {
		return err
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	ac, hasAuth := authctx.FromContext(ctx)
	isTeamKey := hasAuth && ac.CredentialKind == authctx.CredentialTeamAPIKey
	return s.tx.WithinTeamRead(ctx, in.TeamID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		var (
			team public.Team
			role public.Role
			err  error
		)
		if isTeamKey {
			team, err = s.teams.GetTeamByID(txCtx, tx, in.TeamID)
		} else {
			team, role, err = s.teams.GetTeamWithMemberRole(txCtx, tx, in.TeamID, in.ActorID)
		}
		if err != nil {
			return err
		}
		if !domain.RehydrateTeam(team, nil).IsReadableInLifeline() {
			return domain.TeamNotFound()
		}
		if isTeamKey {
			if ac.Plane != authctx.PlaneMachine || ac.TeamID != in.TeamID.UUID() || !slices.Contains(ac.Permissions, perm) {
				return domain.TeamForbidden()
			}
		} else if role == "" || !slices.Contains(s.policy.RolePermissions(role), perm) {
			return domain.TeamForbidden()
		}
		return fn(txCtx, tx, team)
	})
}

func (s *Service) lockTeam(ctx context.Context, tx db.Tx, teamID public.TeamID) (public.Team, error) {
	team, err := s.teams.GetTeamForUpdate(ctx, tx, teamID)
	if err != nil {
		return public.Team{}, err
	}
	if !domain.RehydrateTeam(team, nil).IsVisible() {
		return public.Team{}, domain.TeamNotFound()
	}
	return team, nil
}

func (s *Service) loadTeamAggregate(ctx context.Context, tx db.Reader, team public.Team) (*domain.Team, error) {
	members, err := s.teamMembers.ListTeamMembers(ctx, tx, team.ID)
	if err != nil {
		return nil, err
	}
	return domain.RehydrateTeam(team, members), nil
}

func (s *Service) requireMemberPermissionOnAgg(ctx context.Context, agg *domain.Team, actor public.UserID, perm authctx.Permission) error {
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	member, ok := agg.Member(actor)
	if !ok || !slices.Contains(s.policy.RolePermissions(member.Role), perm) {
		return domain.TeamForbidden()
	}
	return nil
}

func (s *Service) requireOwnerPermission(ctx context.Context, tx db.Tx, in public.TeamActor, perm authctx.Permission) error {
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	member, err := s.teamMembers.GetTeamMember(ctx, tx, in.TeamID, in.ActorID)
	if err != nil && !shared.HasCode(err, public.CodeMemberNotFound) {
		return err
	}
	if err != nil || !s.policy.IsOwnerRole(member.Role) || !slices.Contains(s.policy.RolePermissions(member.Role), perm) {
		return domain.TeamForbidden()
	}
	return nil
}

func (s *Service) lockTeamOwnerPair(ctx context.Context, tx db.WriteTx, a, b public.UserID) error {
	if a == b {
		return s.teams.LockTeamOwner(ctx, tx, a)
	}
	first, second := a, b
	if b.String() < a.String() {
		first, second = b, a
	}
	if err := s.teams.LockTeamOwner(ctx, tx, first); err != nil {
		return err
	}
	return s.teams.LockTeamOwner(ctx, tx, second)
}

func normalizeTeamStatusFilter(statuses []public.TeamStatus) ([]string, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(statuses))
	for _, st := range statuses {
		val := public.TeamStatus(strings.ToUpper(strings.TrimSpace(string(st))))
		switch val {
		case public.TeamActive, public.TeamPendingDeletion:
			if !slices.Contains(out, string(val)) {
				out = append(out, string(val))
			}
		default:
			return nil, domain.FieldError("statuses", apperr.ViolationInvalidEnum, "invalid team status filter")
		}
	}
	return out, nil
}

func normalizeRoleFilter(roles []public.Role) ([]string, error) {
	if len(roles) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		val := public.Role(strings.ToUpper(strings.TrimSpace(string(r))))
		if !val.Valid() {
			return nil, domain.FieldError("roles", apperr.ViolationInvalidEnum, "invalid role filter")
		}
		if !slices.Contains(out, string(val)) {
			out = append(out, string(val))
		}
	}
	return out, nil
}

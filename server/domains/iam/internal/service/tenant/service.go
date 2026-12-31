// Package tenant implements IAM tenant lifecycle, membership management, and tenant invitations.
package tenant

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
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
	metricTenantActionCreate  = "create"
	defaultTenantListPageSize = pagination.DefaultPageSize
	maxTenantListPageSize     = pagination.MaxPageSize
	procListMyTenants         = "/memoh.iam.v1.TenantService/ListMyTenants"
	procListTenantMembers     = "/memoh.iam.v1.TenantService/ListTenantMembers"
	procListTenantInvitations = "/memoh.iam.v1.TenantService/ListTenantInvitations"
)

// AvatarStore isolates image sanitization, tenant key generation, and object storage writes for tenant avatars.
type AvatarStore interface {
	Process(ctx context.Context, raw []byte, declaredContentType string) ([]byte, error)
	NewTenantKey(tenantID public.TenantID) (string, error)
	Put(ctx context.Context, key string, webpBytes []byte) error
	DeleteBestEffort(ctx context.Context, key string)
}

// Deps bundles the dependencies required by the tenant service.
type Deps struct {
	MemberRemovalHooks []iamspi.MemberRemovalHook
	MemberRevoker      shared.MemberAccessRevoker
	Tx                 db.TenantTransactor
	SystemReader       db.SystemReadRunner
	GlobalReader       db.GlobalReader
	Store              *store.Store
	Avatars            AvatarStore
	GenerateSlug       func(displayName string) (string, error)
	SignupAdmission    iamspi.SignupAdmissionProvider
	Events             events.Publisher
	Jobs               jobs.Enqueuer
	Flags              flags.Evaluator
	Mailer             *shared.OutboundMailer
	Middlewares        iamspi.TenantAdmissionMiddlewares
	Sessions           *shared.SessionHelper
	Security           *shared.SecurityRecorder
	Rates              *shared.RateGuard
	Policy             *shared.Policy
	Metrics            *metrics.Recorder
	Locale             *i18n.Matcher
	CursorSealer       *pagination.Sealer
	Logger             *slog.Logger
	Clock              shared.Clock
	Settings           shared.CustomerSettings
}

// Service orchestrates tenant creation, queries, membership management, invitations, and tenant deletion lifecycle.
type Service struct {
	memberRemovalHooks []iamspi.MemberRemovalHook
	memberRevoker      shared.MemberAccessRevoker
	tx                 db.TenantTransactor
	crossRead          db.CrossTenantReader
	store              *store.Store
	avatars            AvatarStore
	generateSlug       func(displayName string) (string, error)
	signupAdmission    iamspi.SignupAdmissionProvider
	events             events.Publisher
	jobs               jobs.Enqueuer
	flags              flags.Evaluator
	mailer             *shared.OutboundMailer
	middlewares        iamspi.TenantAdmissionMiddlewares
	sessions           *shared.SessionHelper
	security           *shared.SecurityRecorder
	rates              *shared.RateGuard
	policy             *shared.Policy
	metrics            *metrics.Recorder
	locale             *i18n.Matcher
	cursorSealer       *pagination.Sealer
	logger             *slog.Logger
	clock              shared.Clock
	settings           shared.CustomerSettings
}

// New constructs a tenant Service.
func New(d Deps) *Service {
	loc := d.Locale
	if loc == nil {
		loc = i18n.DefaultMatcher()
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	genSlug := d.GenerateSlug
	if genSlug == nil {
		genSlug = domain.GenerateTenantSlug
	}
	var removalHooks []iamspi.MemberRemovalHook
	for _, h := range d.MemberRemovalHooks {
		if h != nil {
			removalHooks = append(removalHooks, h)
		}
	}
	if len(d.MemberRevoker.Hooks) != 0 {
		removalHooks = append(removalHooks, d.MemberRevoker.RemovedTx)
	}
	return &Service{
		memberRemovalHooks: removalHooks,
		memberRevoker:      d.MemberRevoker,
		tx:                 d.Tx,
		crossRead:          shared.NewCrossTenantReader(d.SystemReader, d.GlobalReader),
		store:              d.Store,
		avatars:            d.Avatars,
		generateSlug:       genSlug,
		signupAdmission:    d.SignupAdmission,
		events:             d.Events,
		jobs:               d.Jobs,
		flags:              d.Flags,
		mailer:             d.Mailer,
		middlewares:        d.Middlewares,
		sessions:           d.Sessions,
		security:           d.Security,
		rates:              d.Rates,
		policy:             d.Policy,
		metrics:            d.Metrics,
		locale:             loc,
		cursorSealer:       d.CursorSealer,
		logger:             logger,
		clock:              d.Clock,
		settings:           d.Settings,
	}
}

// RequireMemberPermission enforces both DB tenant role permissions (via SPI TenantRolePolicy)
// and machine credential scope upper bounds.
func (s *Service) RequireMemberPermission(ctx context.Context, tx db.Reader, in public.TenantActor, perm authctx.Permission) error {
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	member, err := s.store.GetTenantMember(ctx, tx, in.TenantID, in.ActorID)
	if err != nil && !shared.HasCode(err, public.CodeMemberNotFound) {
		return err
	}
	if err != nil || !slices.Contains(s.policy.RolePermissions(member.Role), perm) {
		return domain.TenantForbidden()
	}
	return nil
}

func (s *Service) requireMultiTenant(ctx context.Context, op string) error {
	if !s.settings.IsSingleTenant() {
		return nil
	}
	s.logger.WarnContext(ctx, "iam tenant operation rejected in single-tenant mode",
		slog.String("operation", op),
		slog.String("tenancy_mode", string(s.settings.TenancyMode)),
	)
	return domain.SingleTenantMode("operation is not available in single-tenant mode")
}

func (s *Service) checkTenantActor(in public.TenantActor) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "tenant_id and actor_id are required")
	if in.TenantID.IsZero() {
		v.Add("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if in.ActorID.IsZero() {
		v.Add("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if err := v.Err(); err != nil {
		return err
	}
	if s.tx == nil || s.store == nil {
		return shared.NotConfigured("tenant database ports")
	}
	return nil
}

func (s *Service) withLockedTenant(ctx context.Context, in public.TenantActor, fn func(context.Context, db.Tx, public.Tenant) error) error {
	if err := s.checkTenantActor(in); err != nil {
		return err
	}
	var collector iamspi.PostCommitCollector
	err := s.tx.WithinTenantTx(ctx, in.TenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		collector = iamspi.PostCommitCollector{}
		tenant, err := s.lockTenant(txCtx, tx, in.TenantID)
		if err != nil {
			return err
		}
		return fn(iamspi.WithPostCommitCollector(txCtx, &collector), tx, tenant)
	})
	if err == nil {
		shared.ExecutePostCommits(ctx, s.logger, collector.Callbacks())
	}
	return err
}

// withLockedActorTenant share-locks the acting customer (and locks any interactive browser
// session) before acquiring the tenant row lock FOR UPDATE, preserving the canonical
// iam_users -> iam_sessions -> iam_tenants lock order and preventing suspended actors or
// revoked sessions from committing invitation mutations.
func (s *Service) withLockedActorTenant(
	ctx context.Context,
	in public.TenantActor,
	fn func(context.Context, db.Tx, public.User, public.Tenant) error,
) error {
	if err := s.checkTenantActor(in); err != nil {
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
		return db.WithTenantScope(txCtx, tx, in.TenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
			tenant, lockErr := s.lockTenant(tenantCtx, tenantTx, in.TenantID)
			if lockErr != nil {
				return lockErr
			}
			return fn(tenantCtx, tenantTx, actor, tenant)
		})
	})
}

func (s *Service) withTenantRead(ctx context.Context, in public.TenantActor, fn func(context.Context, db.Reader, public.Tenant) error) error {
	if err := s.checkTenantActor(in); err != nil {
		return err
	}
	return s.tx.WithinTenantRead(ctx, in.TenantID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		tenant, err := s.store.GetTenantByID(txCtx, tx, in.TenantID)
		if err != nil {
			return err
		}
		if !domain.RehydrateTenant(tenant, nil).IsReadableInLifeline() {
			return domain.TenantNotFound()
		}
		return fn(txCtx, tx, tenant)
	})
}

// withTenantReadPermission verifies tenant readability and perm in a single joined query before running fn.
func (s *Service) withTenantReadPermission(
	ctx context.Context,
	in public.TenantActor,
	perm authctx.Permission,
	fn func(context.Context, db.Reader, public.Tenant) error,
) error {
	if err := s.checkTenantActor(in); err != nil {
		return err
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	ac, hasAuth := authctx.FromContext(ctx)
	isTenantKey := hasAuth && ac.CredentialKind == authctx.CredentialTenantAPIKey
	return s.tx.WithinTenantRead(ctx, in.TenantID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		var (
			tenant public.Tenant
			role   public.Role
			err    error
		)
		if isTenantKey {
			tenant, err = s.store.GetTenantByID(txCtx, tx, in.TenantID)
		} else {
			tenant, role, err = s.store.GetTenantWithMemberRole(txCtx, tx, in.TenantID, in.ActorID)
		}
		if err != nil {
			return err
		}
		if !domain.RehydrateTenant(tenant, nil).IsReadableInLifeline() {
			return domain.TenantNotFound()
		}
		if isTenantKey {
			if ac.Plane != authctx.PlaneMachine || ac.TenantID != in.TenantID.UUID() || !slices.Contains(ac.Permissions, perm) {
				return domain.TenantForbidden()
			}
		} else if role == "" || !slices.Contains(s.policy.RolePermissions(role), perm) {
			return domain.TenantForbidden()
		}
		return fn(txCtx, tx, tenant)
	})
}

func (s *Service) lockTenant(ctx context.Context, tx db.Tx, tenantID public.TenantID) (public.Tenant, error) {
	tenant, err := s.store.GetTenantForUpdate(ctx, tx, tenantID)
	if err != nil {
		return public.Tenant{}, err
	}
	if !domain.RehydrateTenant(tenant, nil).IsVisible() {
		return public.Tenant{}, domain.TenantNotFound()
	}
	return tenant, nil
}

func (s *Service) loadTenantAggregate(ctx context.Context, tx db.Reader, tenant public.Tenant) (*domain.Tenant, error) {
	members, err := s.store.ListTenantMembers(ctx, tx, tenant.ID)
	if err != nil {
		return nil, err
	}
	return domain.RehydrateTenant(tenant, members), nil
}

func (s *Service) requireMemberPermissionOnAgg(ctx context.Context, agg *domain.Tenant, actor public.UserID, perm authctx.Permission) error {
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	member, ok := agg.Member(actor)
	if !ok || !slices.Contains(s.policy.RolePermissions(member.Role), perm) {
		return domain.TenantForbidden()
	}
	return nil
}

func (s *Service) requireOwnerPermission(ctx context.Context, tx db.Tx, in public.TenantActor, perm authctx.Permission) error {
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	member, err := s.store.GetTenantMember(ctx, tx, in.TenantID, in.ActorID)
	if err != nil && !shared.HasCode(err, public.CodeMemberNotFound) {
		return err
	}
	if err != nil || !s.policy.IsOwnerRole(member.Role) || !slices.Contains(s.policy.RolePermissions(member.Role), perm) {
		return domain.TenantForbidden()
	}
	return nil
}

func (s *Service) lockTenantOwnerPair(ctx context.Context, tx db.WriteTx, a, b public.UserID) error {
	if a == b {
		return s.store.LockTenantOwner(ctx, tx, a)
	}
	first, second := a, b
	if b.String() < a.String() {
		first, second = b, a
	}
	if err := s.store.LockTenantOwner(ctx, tx, first); err != nil {
		return err
	}
	return s.store.LockTenantOwner(ctx, tx, second)
}

func normalizeTenantStatusFilter(statuses []public.TenantStatus) ([]string, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(statuses))
	for _, st := range statuses {
		val := public.TenantStatus(strings.ToUpper(strings.TrimSpace(string(st))))
		switch val {
		case public.TenantActive, public.TenantPendingDeletion:
			if !slices.Contains(out, string(val)) {
				out = append(out, string(val))
			}
		default:
			return nil, domain.FieldError("statuses", apperr.ViolationInvalidEnum, "invalid tenant status filter")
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

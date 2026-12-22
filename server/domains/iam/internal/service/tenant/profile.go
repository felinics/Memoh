package tenant

import (
	"context"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	maxGeneratedSlugAttempts = 3
	rateLimitTenantAvatar    = "iam:tenant.avatar:tenant"
)

type tenantCursorPageSpec[T any] struct {
	actor        public.TenantActor
	perm         authctx.Permission
	procedure    string
	sortField    string
	sortDir      pagination.SortDir
	filterDigest string
	pageToken    string
	pageSize     int32
	fetch        func(ctx context.Context, tx db.Reader, cursorTs *time.Time, cursorID *uuid.UUID, backward bool) ([]T, error)
	cursorFor    func(T) pagination.Cursor
}

// CreateTenant creates a new tenant for an existing active user, executing SPI admission guards on the active tx.
func (s *Service) CreateTenant(ctx context.Context, in public.CreateTenantInput) (public.Membership, error) {
	if err := s.requireMultiTenant(ctx, "create_tenant"); err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionCreate, metrics.OutcomeDenied)
		return public.Membership{}, err
	}
	if in.OwnerID.IsZero() {
		return public.Membership{}, domain.FieldError("user_id", apperr.ViolationRequired, "owner user_id is required")
	}
	if s.flags != nil && s.flags.IsKillSwitchActive(ctx, public.FlagTenantCreationPaused, uuid.Nil()) {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionCreate, metrics.OutcomeDenied)
		return public.Membership{}, apperr.New(apperr.KindPermissionDenied, public.CodeRegistrationDisabled, "tenant registration is temporarily disabled")
	}
	id := public.NewTenantID()
	now := s.clock.Now()
	autoSlug := strings.TrimSpace(in.Slug) == ""
	tenantAgg, createdEvt, err := newCreateTenantAggregate(id, in, now, autoSlug)
	if err != nil {
		return public.Membership{}, err
	}
	if s.tx == nil || s.tenants == nil || s.tenantMembers == nil {
		return public.Membership{}, shared.NotConfigured("tenant database transactor")
	}
	out, err := s.persistCreatedTenantWithRetry(ctx, id, in, now, autoSlug, tenantAgg, createdEvt)
	if err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionCreate, metrics.OutcomeError)
		return public.Membership{}, err
	}
	s.metrics.RecordTenantLifecycle(ctx, metricTenantActionCreate, metrics.OutcomeSuccess)
	return out, nil
}

func (s *Service) persistCreatedTenantWithRetry(
	ctx context.Context,
	id public.TenantID,
	in public.CreateTenantInput,
	now time.Time,
	autoSlug bool,
	tenantAgg *domain.Tenant,
	createdEvt public.TenantCreatedV1,
) (public.Membership, error) {
	attempts := 1
	if autoSlug {
		attempts = maxGeneratedSlugAttempts
	}
	var (
		out public.Membership
		err error
	)
	for attempt := range attempts {
		if attempt > 0 {
			tenantAgg, createdEvt, err = newCreateTenantAggregate(id, in, now, true)
			if err != nil {
				return public.Membership{}, err
			}
		}
		err = s.tx.WithinTenantTx(ctx, id.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			var txErr error
			out, txErr = s.createTenantInTx(txCtx, tx, in.OwnerID, tenantAgg, createdEvt)
			return txErr
		})
		if err == nil || !autoSlug || !shared.HasCode(err, public.CodeTenantSlugTaken) {
			return out, err
		}
	}
	return public.Membership{}, err
}

func newCreateTenantAggregate(
	id public.TenantID,
	in public.CreateTenantInput,
	now time.Time,
	autoSlug bool,
) (*domain.Tenant, public.TenantCreatedV1, error) {
	slug := in.Slug
	if autoSlug {
		if strings.TrimSpace(in.DisplayName) == "" {
			return nil, public.TenantCreatedV1{}, domain.FieldError("display_name", apperr.ViolationRequired, "display_name is required")
		}
		var err error
		slug, err = domain.GenerateTenantSlug(in.DisplayName)
		if err != nil {
			return nil, public.TenantCreatedV1{}, err
		}
	}
	return domain.NewTenant(id, slug, in.DisplayName, in.OwnerID, now)
}

func (s *Service) createTenantInTx(
	ctx context.Context,
	tx db.Tx,
	ownerID public.UserID,
	tenantAgg *domain.Tenant,
	createdEvt public.TenantCreatedV1,
) (public.Membership, error) {
	if lockErr := s.tenants.LockTenantOwner(ctx, tx, ownerID); lockErr != nil {
		return public.Membership{}, lockErr
	}
	if _, activeErr := s.sessions.ActiveUserForWrite(ctx, tx, ownerID); activeErr != nil {
		return public.Membership{}, activeErr
	}
	var ownedTenantIDs []public.TenantID
	if listErr := db.WithActorScope(ctx, tx, ownerID.UUID(), func(aCtx context.Context) error {
		var qErr error
		ownedTenantIDs, qErr = s.tenantMembers.ListOwnedActiveTenantIDsInTx(aCtx, tx, ownerID, s.policy.OwnerRoles())
		return qErr
	}); listErr != nil {
		return public.Membership{}, listErr
	}
	if s.settings.MaxTenantsPerUser > 0 && len(ownedTenantIDs) >= s.settings.MaxTenantsPerUser {
		return public.Membership{}, apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "maximum owned tenants limit reached")
	}
	var out public.Membership
	err := s.middlewares.RunCreateTenant(ctx, tx, ownerID, ownedTenantIDs, func(mwCtx context.Context) error {
		if ctxErr := mwCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		var persistErr error
		out, persistErr = s.PersistNewTenant(ctx, tx, tenantAgg, createdEvt)
		return persistErr
	})
	return out, err
}

// PersistNewTenant inserts the Tenant, initial OWNER membership, and TenantCreatedV1 outbox event in tx.
func (s *Service) PersistNewTenant(ctx context.Context, tx db.Tx, tenantAgg *domain.Tenant, evt public.TenantCreatedV1) (public.Membership, error) {
	tenant, err := s.tenants.InsertTenant(ctx, tx, tenantAgg.Record)
	if err != nil {
		return public.Membership{}, err
	}
	member, err := s.tenantMembers.InsertTenantMember(ctx, tx, tenantAgg.Members[0])
	if err != nil {
		return public.Membership{}, err
	}
	if s.events != nil {
		if err := s.events.PublishTx(ctx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantCreatedV1,
			Scope: events.ScopeTenant, TenantID: tenant.ID.UUID(), Subject: tenant.ID.String(), Time: evt.CreatedAt,
			Data: evt,
		}); err != nil {
			return public.Membership{}, err
		}
	}
	return public.Membership{Tenant: tenant, Member: member}, nil
}

// GetCurrentTenant retrieves the active or suspended Tenant and caller's tenant role inside a 1-RTT FORCE RLS read-only transaction.
func (s *Service) GetCurrentTenant(ctx context.Context, tenantID public.TenantID) (public.Tenant, public.Role, error) {
	if tenantID.IsZero() {
		return public.Tenant{}, "", domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if s.tx == nil || s.tenants == nil {
		return public.Tenant{}, "", shared.NotConfigured("database transactor")
	}
	ac, hasAuth := authctx.FromContext(ctx)
	needRole := hasAuth && ac.CredentialKind != authctx.CredentialTenantAPIKey && ac.ActorID != uuid.Nil() && s.tenantMembers != nil
	var (
		out  public.Tenant
		role public.Role
	)
	err := db.SingleTenantRead(ctx, s.tx, tenantID.UUID(), func(txCtx context.Context, r db.Reader) error {
		var (
			tenant  public.Tenant
			readErr error
		)
		if needRole {
			tenant, role, readErr = s.tenants.GetTenantWithMemberRole(txCtx, r, tenantID, public.UserIDFromUUID(ac.ActorID))
		} else {
			tenant, readErr = s.tenants.GetTenantByID(txCtx, r, tenantID)
		}
		if readErr != nil {
			return readErr
		}
		if !domain.RehydrateTenant(tenant, nil).IsReadableInLifeline() {
			return domain.TenantNotFound()
		}
		out = tenant
		return nil
	})
	if err != nil {
		return public.Tenant{}, "", err
	}
	return out, role, nil
}

// GetTenantByIDGlobal reads any tenant by ID (preferring tenant-scoped read tx when available).
func (s *Service) GetTenantByIDGlobal(ctx context.Context, tenantID public.TenantID) (public.Tenant, error) {
	if tenantID.IsZero() {
		return public.Tenant{}, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if s.tenants == nil {
		return public.Tenant{}, shared.NotConfigured("tenant repository")
	}
	if s.tx != nil {
		var out public.Tenant
		err := s.tx.WithinTenantRead(ctx, tenantID.UUID(), func(txCtx context.Context, r db.Reader) error {
			var readErr error
			out, readErr = s.tenants.GetTenantByID(txCtx, r, tenantID)
			return readErr
		})
		return out, err
	}
	if s.crossRead != nil {
		var out public.Tenant
		err := s.crossRead.WithinCrossTenantRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
			var readErr error
			out, readErr = s.tenants.GetTenantByIDGlobal(txCtx, r, tenantID)
			return readErr
		})
		return out, err
	}
	return public.Tenant{}, shared.NotConfigured("tenant database reader")
}

// ListTenantsByIDsGlobal batch-fetches tenants by ID on role_system_ro (or adminReader fallback) without N+1 queries.
func (s *Service) ListTenantsByIDsGlobal(ctx context.Context, tenantIDs []public.TenantID) (map[public.TenantID]public.Tenant, error) {
	if s.tenants == nil {
		return nil, shared.NotConfigured("tenant repository")
	}
	deduped := shared.DedupeIDs(tenantIDs, public.TenantID.IsZero)
	if len(deduped) == 0 {
		return map[public.TenantID]public.Tenant{}, nil
	}
	rows, err := s.fetchTenantsByIDsGlobal(ctx, deduped)
	if err != nil {
		return nil, err
	}
	out := make(map[public.TenantID]public.Tenant, len(rows))
	for _, row := range rows {
		out[row.ID] = row
	}
	return out, nil
}

// GetTenantSummary reads both the tenant record and its primary OWNER inside a single tenant-scoped FORCE RLS read tx.
func (s *Service) GetTenantSummary(ctx context.Context, tenantID public.TenantID) (public.TenantSummary, error) {
	if tenantID.IsZero() {
		return public.TenantSummary{}, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if s.tx == nil || s.tenants == nil || s.tenantMembers == nil {
		return public.TenantSummary{}, shared.NotConfigured("tenant database transactor")
	}
	var out public.TenantSummary
	err := s.tx.WithinTenantRead(ctx, tenantID.UUID(), func(txCtx context.Context, r db.Reader) error {
		tenant, readErr := s.tenants.GetTenantByID(txCtx, r, tenantID)
		if readErr != nil {
			return readErr
		}
		members, listErr := s.tenantMembers.ListTenantMembers(txCtx, r, tenantID)
		if listErr != nil {
			return listErr
		}
		owner, ownerErr := domain.RehydrateTenant(tenant, members).PrimaryOwner()
		if ownerErr != nil {
			return ownerErr
		}
		out = public.TenantSummary{Tenant: tenant, PrimaryOwner: owner}
		return nil
	})
	if err != nil {
		return public.TenantSummary{}, err
	}
	return out, nil
}

// GetTenantPrimaryOwner returns the primary OWNER user ID for tenantID inside a tenant-scoped FORCE RLS read tx.
func (s *Service) GetTenantPrimaryOwner(ctx context.Context, tenantID public.TenantID) (public.UserID, error) {
	summary, err := s.GetTenantSummary(ctx, tenantID)
	if err != nil {
		return public.UserID{}, err
	}
	return summary.PrimaryOwner, nil
}

// IsTenantMember reports whether userID is an active member of an ACTIVE tenantID inside a single tenant-scoped FORCE RLS read tx.
func (s *Service) IsTenantMember(ctx context.Context, tenantID public.TenantID, userID public.UserID) (bool, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "tenant_id and user_id are required")
	if tenantID.IsZero() {
		v.Add("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if err := v.Err(); err != nil {
		return false, err
	}
	if s.tx == nil || s.tenants == nil || s.tenantMembers == nil {
		return false, shared.NotConfigured("tenant database transactor")
	}
	var isMember bool
	err := s.tx.WithinTenantRead(ctx, tenantID.UUID(), func(txCtx context.Context, r db.Reader) error {
		tenant, readErr := s.tenants.GetTenantByID(txCtx, r, tenantID)
		if readErr != nil {
			if shared.HasCode(readErr, public.CodeTenantNotFound) {
				return nil
			}
			return readErr
		}
		if !domain.RehydrateTenant(tenant, nil).IsVisible() {
			return nil
		}
		member, memErr := s.tenantMembers.GetTenantMember(txCtx, r, tenantID, userID)
		if memErr != nil {
			if shared.HasCode(memErr, public.CodeMemberNotFound) {
				return nil
			}
			return memErr
		}
		isMember = member.UserStatus == public.UserActive
		return nil
	})
	if err != nil {
		return false, err
	}
	return isMember, nil
}

// IsTenantActiveTx reads tenantID on a peer domain's already-scoped tenant transaction reader r
// (e.g. immediately after acquiring the tenant lifecycle advisory lock) and reports whether
// the tenant is ACTIVE with no scheduled deletion timestamp.
func (s *Service) IsTenantActiveTx(ctx context.Context, r db.Reader, tenantID public.TenantID) (bool, error) {
	if tenantID.IsZero() {
		return false, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if s.tenants == nil {
		return false, shared.NotConfigured("tenant repository")
	}
	tenant, err := s.tenants.GetTenantByID(ctx, r, tenantID)
	if err != nil {
		if shared.HasCode(err, public.CodeTenantNotFound) {
			return false, nil
		}
		return false, err
	}
	return tenant.Status == public.TenantActive && !tenant.IsSuspended() && tenant.DeleteAfter == nil, nil
}

// IsTenantPendingDeletionOrDeletedTx reads tenantID on a peer domain's already-scoped tenant transaction
// reader r (e.g. immediately after acquiring the tenant lifecycle advisory lock) and reports whether
// the tenant is missing, PENDING_DELETION, DELETED, or has a scheduled deletion timestamp.
// Reversible administrative suspension on an ACTIVE tenant returns false.
func (s *Service) IsTenantPendingDeletionOrDeletedTx(ctx context.Context, r db.Reader, tenantID public.TenantID) (bool, error) {
	if tenantID.IsZero() {
		return false, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if s.tenants == nil {
		return false, shared.NotConfigured("tenant repository")
	}
	tenant, err := s.tenants.GetTenantByID(ctx, r, tenantID)
	if err != nil {
		if shared.HasCode(err, public.CodeTenantNotFound) {
			return true, nil
		}
		return false, err
	}
	return tenant.Status == public.TenantPendingDeletion || tenant.Status == public.TenantDeleted || tenant.DeleteAfter != nil, nil
}

// ListOwnedActiveTenants returns all non-deleted tenants owned by ownerUserID using actor-scoped RLS.
func (s *Service) ListOwnedActiveTenants(ctx context.Context, ownerUserID public.UserID) ([]public.Tenant, error) {
	if ownerUserID.IsZero() {
		return nil, domain.FieldError("owner_user_id", apperr.ViolationRequired, "owner_user_id is required")
	}
	if s.tenantMembers == nil {
		return nil, shared.NotConfigured("tenant member repository")
	}
	var tenants []public.Tenant
	err := s.sessions.WithinActorRead(ctx, ownerUserID, func(txCtx context.Context, r db.GlobalReader) error {
		var (
			cursorTs *time.Time
			cursorID *uuid.UUID
		)
		for {
			page, err := s.tenantMembers.ListUserMemberships(txCtx, r, ports.ListUserMembershipsFilter{
				UserID:   ownerUserID,
				CursorTs: cursorTs,
				CursorID: cursorID,
				Limit:    maxTenantListPageSize,
			})
			if err != nil {
				return err
			}
			for _, m := range page {
				if s.policy.IsOwnerRole(m.Member.Role) && m.Tenant.Status != public.TenantDeleted {
					tenants = append(tenants, m.Tenant)
				}
			}
			if len(page) < int(maxTenantListPageSize) {
				return nil
			}
			last := page[len(page)-1]
			ts := last.Member.JoinedAt
			tid := last.Tenant.ID.UUID()
			cursorTs, cursorID = &ts, &tid
		}
	})
	if err != nil {
		return nil, err
	}
	return tenants, nil
}

// ListMyTenants returns a filtered, keyset-paginated page of the customer's visible or restorable tenant memberships.
func (s *Service) ListMyTenants(ctx context.Context, in public.ListMyTenantsInput) (public.ListMyTenantsResult, error) {
	if in.ActorID.IsZero() {
		return public.ListMyTenantsResult{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.tenantMembers == nil {
		return public.ListMyTenantsResult{}, shared.NotConfigured("tenant member repository")
	}
	baseFilter, digest, pageSize, err := buildMyTenantsListBase(in)
	if err != nil {
		return public.ListMyTenantsResult{}, err
	}

	var page pagination.PageResult[public.Membership]
	err = s.sessions.WithinActorRead(ctx, in.ActorID, func(txCtx context.Context, r db.GlobalReader) error {
		if _, userErr := s.sessions.ActiveUser(txCtx, r, in.ActorID); userErr != nil {
			return userErr
		}
		scope, scopeErr := pagination.BindScope(procListMyTenants, pagination.PrincipalUser(in.ActorID.UUID()), "joined_at", pagination.SortAsc, digest)
		if scopeErr != nil {
			return scopeErr
		}
		cursor, cursorTs, cursorID, curErr := openTimeUUIDCursor(s.cursorSealer, scope, in.PageToken)
		if curErr != nil {
			return curErr
		}
		seekFilter := baseFilter
		seekFilter.CursorTs, seekFilter.CursorID, seekFilter.Backward = cursorTs, cursorID, cursor.IsBackward()
		rows, listErr := s.tenantMembers.ListUserMemberships(txCtx, r, seekFilter)
		if listErr != nil {
			return listErr
		}
		var finErr error
		page, finErr = pagination.FinalizePageWithFallback(
			txCtx, s.cursorSealer, scope, cursor, rows, pageSize,
			func(m public.Membership) pagination.Cursor {
				return pagination.TimeUUIDCursor(m.Member.JoinedAt, m.Tenant.ID.UUID())
			},
			func(fbCtx context.Context) ([]public.Membership, error) {
				return s.tenantMembers.ListUserMemberships(fbCtx, r, baseFilter)
			},
		)
		return finErr
	})
	if err != nil {
		return public.ListMyTenantsResult{}, err
	}
	return public.ListMyTenantsResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

func buildMyTenantsListBase(in public.ListMyTenantsInput) (ports.ListUserMembershipsFilter, string, int32, error) {
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultTenantListPageSize, maxTenantListPageSize)
	if err != nil {
		return ports.ListUserMembershipsFilter{}, "", 0, err
	}
	statusStrings, err := normalizeTenantStatusFilter(in.Statuses)
	if err != nil {
		return ports.ListUserMembershipsFilter{}, "", 0, err
	}
	digest := pagination.NewFilterHasher().StringSet("statuses", statusStrings).Hex()
	baseFilter := ports.ListUserMembershipsFilter{
		UserID:      in.ActorID,
		Statuses:    statusStrings,
		VisibleOnly: true,
		Limit:       pageSize + 1,
	}
	return baseFilter, digest, pageSize, nil
}

func openTimeUUIDCursor(sealer *pagination.Sealer, scope pagination.Scope, pageToken string) (*pagination.Cursor, *time.Time, *uuid.UUID, error) {
	cursor, err := sealer.Open(pageToken, scope)
	if err != nil || cursor == nil {
		return nil, nil, nil, err
	}
	if err := cursor.RequireTime(false); err != nil {
		return nil, nil, nil, err
	}
	if err := cursor.RequireUUID(); err != nil {
		return nil, nil, nil, err
	}
	return cursor, cursor.TimeParam(), cursor.UUIDParam(), nil
}

func paginateTenantRead[T any](ctx context.Context, s *Service, spec tenantCursorPageSpec[T]) (pagination.PageResult[T], error) {
	var page pagination.PageResult[T]
	err := s.withTenantReadPermission(ctx, spec.actor, spec.perm, func(txCtx context.Context, tx db.Reader, _ public.Tenant) error {
		scope, scopeErr := pagination.BindScope(spec.procedure, pagination.PrincipalTenant(spec.actor.TenantID.UUID()), spec.sortField, spec.sortDir, spec.filterDigest)
		if scopeErr != nil {
			return scopeErr
		}
		cursor, cursorTs, cursorID, curErr := openTimeUUIDCursor(s.cursorSealer, scope, spec.pageToken)
		if curErr != nil {
			return curErr
		}
		rows, listErr := spec.fetch(txCtx, tx, cursorTs, cursorID, cursor.IsBackward())
		if listErr != nil {
			return listErr
		}
		var finErr error
		page, finErr = pagination.FinalizePageWithFallback(
			txCtx, s.cursorSealer, scope, cursor, rows, spec.pageSize,
			spec.cursorFor,
			func(fbCtx context.Context) ([]T, error) {
				return spec.fetch(fbCtx, tx, nil, nil, false)
			},
		)
		return finErr
	})
	return page, err
}

// UpdateTenant updates mutable profile fields (display_name and/or slug) on a visible tenant.
// In single_tenant mode, display_name updates are permitted while changing slug is rejected.
func (s *Service) UpdateTenant(ctx context.Context, in public.UpdateTenantInput) (public.Tenant, error) {
	if err := s.checkTenantActor(in.TenantActor); err != nil {
		return public.Tenant{}, err
	}
	var updated public.Tenant
	err := s.withLockedTenant(ctx, in.TenantActor, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		if permErr := s.RequireMemberPermission(txCtx, tx, in.TenantActor, public.PermTenantWrite); permErr != nil {
			return permErr
		}
		now := s.clock.Now()
		tenantAgg := domain.RehydrateTenant(tenant, nil)
		if updErr := tenantAgg.UpdateProfile(in.DisplayName, in.Slug, now); updErr != nil {
			return updErr
		}
		if s.settings.IsSingleTenant() && in.Slug != nil && tenantAgg.Record.Slug != tenant.Slug {
			return s.requireMultiTenant(txCtx, "update_tenant_slug")
		}
		var saveErr error
		updated, saveErr = s.tenants.UpdateTenantProfile(txCtx, tx, in.TenantID, tenantAgg.Record.DisplayName, tenantAgg.Record.Slug, now)
		if saveErr != nil {
			return saveErr
		}
		return s.security.RecordTenantAudit(txCtx, tx, in.TenantID, in.ActorID, shared.AuditTenantUpdate, shared.AuditTargetTenant, in.TenantID.String(), map[string]any{
			"old_display_name": tenant.DisplayName,
			"new_display_name": updated.DisplayName,
			"old_slug":         tenant.Slug,
			"new_slug":         updated.Slug,
		})
	})
	if err != nil {
		return public.Tenant{}, err
	}
	return updated, nil
}

// UploadTenantAvatar sanitizes and uploads a new avatar image for the target tenant,
// requiring iam:tenant:write permission (OWNER or ADMIN) and removing the superseded object post-commit.
func (s *Service) UploadTenantAvatar(ctx context.Context, in public.UploadTenantAvatarInput) (public.Tenant, error) {
	if err := s.checkTenantActor(in.TenantActor); err != nil {
		return public.Tenant{}, err
	}
	if s.avatars == nil {
		return public.Tenant{}, apperr.New(apperr.KindPrecondition, public.CodeAvatarUploadDisabled, "avatar upload is not enabled")
	}
	// Pre-flight RBAC check before consuming tenant rate-limit quota, image decoding, or S3 upload.
	if err := s.withTenantReadPermission(ctx, in.TenantActor, public.PermTenantWrite, func(_ context.Context, _ db.Reader, tenant public.Tenant) error {
		if !domain.RehydrateTenant(tenant, nil).IsVisible() {
			return domain.TenantNotFound()
		}
		return nil
	}); err != nil {
		return public.Tenant{}, err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitTenantAvatar, in.TenantID.String(), s.rates.AuthActionLimit()); err != nil {
		return public.Tenant{}, err
	}
	pngBytes, err := s.avatars.Process(ctx, in.ImageData, in.ContentType)
	if err != nil {
		return public.Tenant{}, err
	}
	newKey, err := s.avatars.NewTenantKey(in.TenantID)
	if err != nil {
		return public.Tenant{}, err
	}
	if putErr := s.avatars.Put(ctx, newKey, pngBytes); putErr != nil {
		return public.Tenant{}, putErr
	}
	updated, previousKey, err := s.commitTenantAvatarUpdate(ctx, in.TenantActor, newKey)
	if err != nil {
		s.avatars.DeleteBestEffort(ctx, newKey)
		return public.Tenant{}, err
	}
	if previousKey != "" && previousKey != newKey {
		s.avatars.DeleteBestEffort(ctx, previousKey)
	}
	return updated, nil
}

func (s *Service) commitTenantAvatarUpdate(ctx context.Context, actor public.TenantActor, newKey string) (public.Tenant, string, error) {
	var (
		updated     public.Tenant
		previousKey string
	)
	err := s.withLockedTenant(ctx, actor, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		previousKey = ""
		if permErr := s.RequireMemberPermission(txCtx, tx, actor, public.PermTenantWrite); permErr != nil {
			return permErr
		}
		previousKey = tenant.AvatarObjectKey
		now := s.clock.Now()
		var saveErr error
		updated, saveErr = s.tenants.UpdateTenantAvatar(txCtx, tx, actor.TenantID, newKey, now)
		if saveErr != nil {
			return saveErr
		}
		if previousKey != "" && previousKey != newKey {
			if jobErr := s.enqueueAvatarDeleteTx(txCtx, tx, previousKey); jobErr != nil {
				return jobErr
			}
		}
		return s.security.RecordTenantAudit(txCtx, tx, actor.TenantID, actor.ActorID, shared.AuditTenantAvatarUpdated, shared.AuditTargetTenant, actor.TenantID.String(), nil)
	})
	return updated, previousKey, err
}

// DeleteTenantAvatar clears the target tenant's avatar and removes the superseded object from storage.
func (s *Service) DeleteTenantAvatar(ctx context.Context, actor public.TenantActor) (public.Tenant, error) {
	if err := s.checkTenantActor(actor); err != nil {
		return public.Tenant{}, err
	}
	if s.avatars == nil {
		return public.Tenant{}, apperr.New(apperr.KindPrecondition, public.CodeAvatarUploadDisabled, "avatar upload is not enabled")
	}
	if err := s.withTenantReadPermission(ctx, actor, public.PermTenantWrite, func(_ context.Context, _ db.Reader, tenant public.Tenant) error {
		if !domain.RehydrateTenant(tenant, nil).IsVisible() {
			return domain.TenantNotFound()
		}
		return nil
	}); err != nil {
		return public.Tenant{}, err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitTenantAvatar, actor.TenantID.String(), s.rates.AuthActionLimit()); err != nil {
		return public.Tenant{}, err
	}
	var (
		updated     public.Tenant
		previousKey string
	)
	err := s.withLockedTenant(ctx, actor, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		previousKey = ""
		if permErr := s.RequireMemberPermission(txCtx, tx, actor, public.PermTenantWrite); permErr != nil {
			return permErr
		}
		previousKey = tenant.AvatarObjectKey
		if previousKey == "" {
			updated = tenant
			return nil
		}
		now := s.clock.Now()
		var saveErr error
		updated, saveErr = s.tenants.UpdateTenantAvatar(txCtx, tx, actor.TenantID, "", now)
		if saveErr != nil {
			return saveErr
		}
		if jobErr := s.enqueueAvatarDeleteTx(txCtx, tx, previousKey); jobErr != nil {
			return jobErr
		}
		return s.security.RecordTenantAudit(txCtx, tx, actor.TenantID, actor.ActorID, shared.AuditTenantAvatarDeleted, shared.AuditTargetTenant, actor.TenantID.String(), nil)
	})
	if err != nil {
		return public.Tenant{}, err
	}
	if previousKey != "" {
		s.avatars.DeleteBestEffort(ctx, previousKey)
	}
	return updated, nil
}

func (s *Service) enqueueAvatarDeleteTx(ctx context.Context, tx db.WriteTx, key string) error {
	if s.jobs == nil || key == "" {
		return nil
	}
	_, err := s.jobs.InsertTx(ctx, tx, ports.AvatarDeleteJobArgs{ObjectKey: key}, nil)
	return err
}

func (s *Service) fetchTenantsByIDsGlobal(ctx context.Context, deduped []public.TenantID) ([]public.Tenant, error) {
	switch {
	case s.crossRead != nil:
		var rows []public.Tenant
		err := s.crossRead.WithinCrossTenantRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
			var listErr error
			rows, listErr = s.tenants.ListTenantsByIDs(txCtx, r, deduped)
			return listErr
		})
		return rows, err
	case s.tx != nil:
		rows := make([]public.Tenant, 0, len(deduped))
		for _, id := range deduped {
			tenant, getErr := s.GetTenantByIDGlobal(ctx, id)
			if shared.HasCode(getErr, public.CodeTenantNotFound) {
				continue
			}
			if getErr != nil {
				return nil, getErr
			}
			rows = append(rows, tenant)
		}
		return rows, nil
	default:
		return nil, shared.NotConfigured("tenant global reader")
	}
}

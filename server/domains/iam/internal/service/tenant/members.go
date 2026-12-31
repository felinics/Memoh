package tenant

import (
	"context"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// GetTenantMembership explicitly looks up the customer's membership in the requested tenant.
func (s *Service) GetTenantMembership(ctx context.Context, in public.TenantActor) (public.Membership, error) {
	var out public.Membership
	err := s.withTenantRead(ctx, in, func(txCtx context.Context, tx db.Reader, tenant public.Tenant) error {
		member, err := s.store.GetTenantMember(txCtx, tx, in.TenantID, in.ActorID)
		out = public.Membership{Tenant: tenant, Member: member}
		return err
	})
	if err != nil {
		return public.Membership{}, err
	}
	return out, nil
}

// ListTenantMembers returns a filtered, keyset-paginated page of tenant members to a caller with PermMemberRead.
func (s *Service) ListTenantMembers(ctx context.Context, in public.ListTenantMembersInput) (public.ListTenantMembersResult, error) {
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultTenantListPageSize, maxTenantListPageSize)
	if err != nil {
		return public.ListTenantMembersResult{}, err
	}
	roleStrings, err := normalizeRoleFilter(in.Roles)
	if err != nil {
		return public.ListTenantMembersResult{}, err
	}
	trimmedQuery := strings.TrimSpace(in.Query)
	handleQuery := strings.TrimPrefix(strings.ToLower(trimmedQuery), "@")
	digest := pagination.NewFilterHasher().
		StringSet("roles", roleStrings).
		String("query", trimmedQuery).
		Hex()
	baseFilter := store.ListTenantMembersFilter{
		TenantID:   in.TenantID,
		Roles:      roleStrings,
		QueryLike:  pagination.EscapeLike(trimmedQuery),
		HandleLike: pagination.EscapeLike(handleQuery),
		Limit:      pageSize + 1,
	}

	page, err := paginateTenantRead(ctx, s, tenantCursorPageSpec[public.TenantMember]{
		actor:        in.TenantActor,
		perm:         public.PermMemberRead,
		procedure:    procListTenantMembers,
		sortField:    "joined_at",
		sortDir:      pagination.SortAsc,
		filterDigest: digest,
		pageToken:    in.PageToken,
		pageSize:     pageSize,
		fetch: func(txCtx context.Context, tx db.Reader, cursorTs *time.Time, cursorID *uuid.UUID, backward bool) ([]public.TenantMember, error) {
			f := baseFilter
			f.CursorTs, f.CursorUserID, f.Backward = cursorTs, cursorID, backward
			return s.store.ListTenantMembersPaginated(txCtx, tx, f)
		},
		cursorFor: func(m public.TenantMember) pagination.Cursor {
			return pagination.TimeUUIDCursor(m.JoinedAt, m.UserID.UUID())
		},
	})
	if err != nil {
		return public.ListTenantMembersResult{}, err
	}
	return public.ListTenantMembersResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// UpdateMemberRole changes an ordinary member's role via SPI TenantRolePolicy with PAT scope enforcement.
func (s *Service) UpdateMemberRole(ctx context.Context, in public.UpdateMemberRoleInput) (public.TenantMember, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "user_id and a valid non-OWNER tenant role are required")
	if in.UserID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !s.policy.ValidOrdinaryTenantRole(in.Role) {
		v.Add("role", apperr.ViolationInvalidEnum, "a valid non-OWNER tenant role is required")
	}
	if err := v.Err(); err != nil {
		return public.TenantMember{}, err
	}
	var changed public.TenantMember
	err := s.withLockedTenant(ctx, in.TenantActor, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		tenantAgg, err := s.loadTenantAggregate(txCtx, tx, tenant)
		if err != nil {
			return err
		}
		if permErr := s.requireMemberPermissionOnAgg(txCtx, tenantAgg, in.ActorID, public.PermMemberManage); permErr != nil {
			return permErr
		}
		existing, ok := tenantAgg.Member(in.UserID)
		if ok && existing.Role == in.Role {
			changed = existing
			return nil
		}
		updated, err := tenantAgg.ChangeMemberRole(in.UserID, in.Role)
		if err != nil {
			return err
		}
		changed, err = s.store.UpdateTenantMemberRole(txCtx, tx, in.TenantID, in.UserID, updated.Role)
		if err != nil {
			return err
		}
		if revokeErr := s.memberRevoker.RoleChangedTx(txCtx, tx, existing.Role, changed); revokeErr != nil {
			return revokeErr
		}
		return s.security.RecordTenantAudit(txCtx, tx, in.TenantID, in.ActorID, shared.AuditMemberUpdateRole, shared.AuditTargetUser, in.UserID.String(), map[string]any{
			"old_role": existing.Role,
			"new_role": in.Role,
		})
	})
	if err != nil {
		return public.TenantMember{}, err
	}
	return changed, nil
}

// RemoveMember removes an ordinary member with current PermMemberManage permission (enforcing PAT scope upper bound).
func (s *Service) RemoveMember(ctx context.Context, in public.TenantMemberInput) error {
	if in.UserID.IsZero() {
		return domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	return s.withLockedTenant(ctx, in.TenantActor, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		tenantAgg, err := s.loadTenantAggregate(txCtx, tx, tenant)
		if err != nil {
			return err
		}
		if permErr := s.requireMemberPermissionOnAgg(txCtx, tenantAgg, in.ActorID, public.PermMemberManage); permErr != nil {
			return permErr
		}
		if _, err := tenantAgg.RemoveMember(in.UserID); err != nil {
			return err
		}
		return s.RemoveMemberTx(txCtx, tx, in.TenantActor, in.UserID, shared.AuditMemberRemove)
	})
}

// LeaveTenant removes the caller's own membership unless they are the last owner.
func (s *Service) LeaveTenant(ctx context.Context, in public.TenantActor) error {
	if err := s.requireMultiTenant(ctx, "leave_tenant"); err != nil {
		return err
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTenantRead); err != nil {
		return err
	}
	return s.withLockedTenant(ctx, in, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		tenantAgg, err := s.loadTenantAggregate(txCtx, tx, tenant)
		if err != nil {
			return err
		}
		if _, err := tenantAgg.Leave(in.ActorID); err != nil {
			return err
		}
		return s.RemoveMemberTx(txCtx, tx, in, in.ActorID, shared.AuditMemberLeave)
	})
}

// HasMemberPermissionTx checks the active member's role without locking the tenant.
func (s *Service) HasMemberPermissionTx(ctx context.Context, r db.Reader, actor public.TenantActor, required authctx.Permission) (bool, error) {
	if required == "" {
		return false, nil
	}
	role, err := s.activeMemberRole(ctx, r, actor)
	return role != "" && slices.Contains(s.policy.RolePermissions(role), required), err
}

// LockMemberForPermissionTx serializes the check with member removal and tenant suspension.
func (s *Service) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor public.TenantActor, required authctx.Permission) (bool, error) {
	if required == "" {
		return false, nil
	}
	if _, err := s.lockTenant(ctx, tx, actor.TenantID); err != nil {
		if shared.HasCode(err, public.CodeTenantNotFound) {
			return false, nil
		}
		return false, err
	}
	// A separate statement sees membership changes committed while we waited for the lock.
	role, err := s.activeRoleInVisibleTenant(ctx, tx, actor)
	return role != "" && slices.Contains(s.policy.RolePermissions(role), required), err
}

// An empty role means there is no active membership in a visible tenant.
func (s *Service) activeMemberRole(ctx context.Context, r db.Reader, actor public.TenantActor) (public.Role, error) {
	tenant, err := s.store.GetTenantByID(ctx, r, actor.TenantID)
	if shared.HasCode(err, public.CodeTenantNotFound) {
		return "", nil
	}
	if err != nil || !domain.RehydrateTenant(tenant, nil).IsVisible() {
		return "", err
	}
	return s.activeRoleInVisibleTenant(ctx, r, actor)
}

func (s *Service) activeRoleInVisibleTenant(ctx context.Context, r db.Reader, actor public.TenantActor) (public.Role, error) {
	member, err := s.store.GetTenantMember(ctx, r, actor.TenantID, actor.ActorID)
	if shared.HasCode(err, public.CodeMemberNotFound) {
		return "", nil
	}
	if err != nil || member.UserStatus != public.UserActive {
		return "", err
	}
	return member.Role, nil
}

// RemoveMemberTx deletes a tenant membership, runs registered member-removal hooks in order,
// and emits a tenant audit event inside tx.
func (s *Service) RemoveMemberTx(ctx context.Context, tx db.Tx, in public.TenantActor, id public.UserID, action string) error {
	if _, err := s.store.DeleteTenantMember(ctx, tx, in.TenantID, id); err != nil {
		return err
	}
	for _, hook := range s.memberRemovalHooks {
		if err := hook(ctx, tx, in.TenantID, id); err != nil {
			return err
		}
	}
	return s.security.RecordTenantAudit(ctx, tx, in.TenantID, in.ActorID, action, shared.AuditTargetUser, id.String(), nil)
}

// TransferOwnership swaps member roles inside the locked tenant transaction, passing active tx to SPI guards.
func (s *Service) TransferOwnership(ctx context.Context, in public.TenantMemberInput) (public.TenantMember, error) {
	if in.UserID.IsZero() {
		return public.TenantMember{}, domain.FieldError("user_id", apperr.ViolationRequired, "new owner user_id is required")
	}
	if in.UserID == in.ActorID {
		return public.TenantMember{}, domain.FieldError("user_id", apperr.ViolationConflict, "a different new owner is required")
	}
	if err := s.checkTenantActor(in.TenantActor); err != nil {
		return public.TenantMember{}, err
	}
	if s.store == nil || s.sessions == nil {
		return public.TenantMember{}, shared.NotConfigured("user and session repositories")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTenantTransfer); err != nil {
		return public.TenantMember{}, err
	}

	sessionID, needsStepUp, err := s.resolveSteppedUpSession(ctx, in.TenantActor)
	if err != nil {
		return public.TenantMember{}, err
	}

	var owner public.TenantMember
	var collector iamspi.PostCommitCollector
	transfer := func(txCtx context.Context, tx db.Tx, targetUser public.User, targetErr error) error {
		collector = iamspi.PostCommitCollector{}
		var txErr error
		owner, txErr = s.transferOwnershipTx(iamspi.WithPostCommitCollector(txCtx, &collector), tx, in, targetUser, targetErr)
		return txErr
	}
	if needsStepUp {
		err = s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			actorUser, actorErr, targetUser, targetErr, lockErr := s.lockTransferParticipants(txCtx, tx, in.ActorID, in.UserID)
			if lockErr != nil {
				return lockErr
			}
			if stepErr := s.verifyLockedActorStepUp(txCtx, tx, actorUser, actorErr, sessionID); stepErr != nil {
				return stepErr
			}
			return db.WithTenantScope(txCtx, tx, in.TenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
				return transfer(tenantCtx, tenantTx, targetUser, targetErr)
			})
		})
	} else {
		err = s.tx.WithinTenantTx(ctx, in.TenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			_, _, targetUser, targetErr, lockErr := s.lockTransferParticipants(txCtx, tx, in.ActorID, in.UserID)
			if lockErr != nil {
				return lockErr
			}
			return transfer(txCtx, tx, targetUser, targetErr)
		})
	}
	if err != nil {
		return public.TenantMember{}, err
	}
	shared.ExecutePostCommits(ctx, s.logger, collector.Callbacks())
	return owner, nil
}

// lockTransferParticipants acquires the owner-pair advisory lock and both iam_users row locks
// in deterministic UUID order BEFORE any session or tenant lock to prevent AB-BA deadlocks with
// account erasure, invitation acceptance, and opposite-direction transfers.
func (s *Service) lockTransferParticipants(
	ctx context.Context,
	tx db.WriteTx,
	actorID, targetID public.UserID,
) (public.User, error, public.User, error, error) {
	if err := s.lockTenantOwnerPair(ctx, tx, actorID, targetID); err != nil {
		return public.User{}, nil, public.User{}, nil, err
	}
	first, second := actorID, targetID
	swapped := false
	if targetID.String() < actorID.String() {
		first, second = targetID, actorID
		swapped = true
	}
	u1, err1 := s.store.LockCustomer(ctx, tx, first)
	if err1 != nil && !shared.HasCode(err1, public.CodeUserNotFound) {
		return public.User{}, nil, public.User{}, nil, err1
	}
	u2, err2 := s.store.LockCustomer(ctx, tx, second)
	if err2 != nil && !shared.HasCode(err2, public.CodeUserNotFound) {
		return public.User{}, nil, public.User{}, nil, err2
	}
	if swapped {
		return u2, err2, u1, err1, nil
	}
	return u1, err1, u2, err2, nil
}

func (s *Service) transferOwnershipTx(
	txCtx context.Context,
	tx db.Tx,
	in public.TenantMemberInput,
	targetUser public.User,
	targetErr error,
) (public.TenantMember, error) {
	if lockErr := s.store.LockTenantLifecycle(txCtx, tx, in.TenantID); lockErr != nil {
		return public.TenantMember{}, lockErr
	}
	tenant, err := s.lockTenant(txCtx, tx, in.TenantID)
	if err != nil {
		return public.TenantMember{}, err
	}
	tenantAgg, err := s.loadTenantAggregate(txCtx, tx, tenant)
	if err != nil {
		return public.TenantMember{}, err
	}
	if permErr := s.requireMemberPermissionOnAgg(txCtx, tenantAgg, in.ActorID, public.PermTenantTransfer); permErr != nil {
		return public.TenantMember{}, permErr
	}
	if targetErr != nil {
		return public.TenantMember{}, targetErr
	}
	if activeErr := domain.RehydrateUser(targetUser, domain.EnrolledFactors{}).RequireActive(); activeErr != nil {
		return public.TenantMember{}, activeErr
	}
	demoted, promoted, evt, err := tenantAgg.TransferOwnership(in.ActorID, in.UserID, s.clock.Now())
	if err != nil {
		return public.TenantMember{}, err
	}
	toOwnerTenantIDs, err := s.enforceTransferOwnershipQuotaTx(txCtx, tx, in.UserID)
	if err != nil {
		return public.TenantMember{}, err
	}
	var owner public.TenantMember
	err = s.middlewares.RunTransferOwnership(txCtx, tx, in.TenantID, in.ActorID, in.UserID, toOwnerTenantIDs, func(mwCtx context.Context) error {
		if ctxErr := mwCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		var persistErr error
		owner, persistErr = s.persistOwnershipTransferTx(txCtx, tx, in, demoted, promoted, evt)
		return persistErr
	})
	return owner, err
}

func (s *Service) enforceTransferOwnershipQuotaTx(
	txCtx context.Context,
	tx db.Tx,
	newOwnerID public.UserID,
) ([]public.TenantID, error) {
	var toOwnerTenantIDs []public.TenantID
	if listErr := db.WithActorScope(txCtx, tx, newOwnerID.UUID(), func(aCtx context.Context) error {
		var qErr error
		toOwnerTenantIDs, qErr = s.store.ListOwnedActiveTenantIDsInTx(aCtx, tx, newOwnerID, s.policy.OwnerRoles())
		return qErr
	}); listErr != nil {
		return nil, listErr
	}
	if s.settings.MaxTenantsPerUser > 0 && len(toOwnerTenantIDs) >= s.settings.MaxTenantsPerUser {
		return nil, apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "maximum owned tenants limit reached")
	}
	return toOwnerTenantIDs, nil
}

func (s *Service) persistOwnershipTransferTx(
	txCtx context.Context,
	tx db.Tx,
	in public.TenantMemberInput,
	demoted public.TenantMember,
	promoted public.TenantMember,
	evt public.TenantOwnershipTransferredV1,
) (public.TenantMember, error) {
	owner, updErr := s.store.UpdateTenantMemberRole(txCtx, tx, in.TenantID, promoted.UserID, promoted.Role)
	if updErr != nil {
		return public.TenantMember{}, updErr
	}
	if _, demoteErr := s.store.UpdateTenantMemberRole(txCtx, tx, in.TenantID, demoted.UserID, demoted.Role); demoteErr != nil {
		return public.TenantMember{}, demoteErr
	}
	if revokeErr := s.memberRevoker.RoleChangedTx(txCtx, tx, public.RoleOwner, demoted); revokeErr != nil {
		return public.TenantMember{}, revokeErr
	}
	if s.events != nil {
		if pubErr := s.events.PublishTx(txCtx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantOwnershipTransferredV1,
			Scope: events.ScopeTenant, TenantID: in.TenantID.UUID(), Subject: in.TenantID.String(), Time: evt.TransferredAt,
			Data: evt,
		}); pubErr != nil {
			return public.TenantMember{}, pubErr
		}
	}
	if auditErr := s.security.RecordTenantAudit(txCtx, tx, in.TenantID, in.ActorID, shared.AuditTenantTransferOwnership, shared.AuditTargetUser, in.UserID.String(), nil); auditErr != nil {
		return public.TenantMember{}, auditErr
	}
	return owner, nil
}

// AddMemberToExistingTenantTx adds userID to an existing ACTIVE tenant inside an already-scoped tenant tx.
// Used by single-tenant OPEN admission to enroll new users into the default tenant without creating personal tenants.
func (s *Service) AddMemberToExistingTenantTx(
	ctx context.Context,
	tx db.Tx,
	tenantID public.TenantID,
	userID public.UserID,
	role public.Role,
	now time.Time,
) (public.Membership, error) {
	if s.store == nil {
		return public.Membership{}, shared.NotConfigured("tenant database ports")
	}
	tenant, err := s.lockTenant(ctx, tx, tenantID)
	if err != nil {
		return public.Membership{}, err
	}
	member, err := s.store.GetTenantMember(ctx, tx, tenantID, userID)
	if shared.HasCode(err, public.CodeMemberNotFound) {
		tenantAgg, loadErr := s.loadTenantAggregate(ctx, tx, tenant)
		if loadErr != nil {
			return public.Membership{}, loadErr
		}
		candidate, evt, domErr := tenantAgg.AddMember(userID, role, now)
		if domErr != nil {
			return public.Membership{}, domErr
		}
		member, err = s.persistAddedMember(ctx, tx, candidate, evt)
	}
	if err != nil {
		return public.Membership{}, err
	}
	return public.Membership{Tenant: tenant, Member: member}, nil
}

func (s *Service) persistAddedMember(ctx context.Context, tx db.Tx, in public.TenantMember, evt public.TenantMemberAddedV1) (public.TenantMember, error) {
	member, err := s.store.InsertTenantMember(ctx, tx, in)
	if err != nil || s.events == nil {
		return member, err
	}
	return member, s.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantMemberAddedV1,
		Scope: events.ScopeTenant, TenantID: member.TenantID.UUID(), Subject: member.UserID.String(), Time: evt.JoinedAt,
		Data: evt,
	})
}

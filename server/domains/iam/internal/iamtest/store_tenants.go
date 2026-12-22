package iamtest

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	_ ports.TenantCoreRepository    = (*TenantRepo)(nil)
	_ ports.TenantMemberRepository  = (*TenantRepo)(nil)
	_ ports.TenantPurgeRepository   = (*TenantRepo)(nil)
	_ ports.InvitationRepository    = (*InvitationRepo)(nil)
	_ ports.InstanceStateRepository = (*InstanceStateRepo)(nil)
)

// TenantRepo is a thread-safe in-memory implementation of TenantCoreRepository, TenantMemberRepository, and TenantPurgeRepository.
type TenantRepo struct {
	mu                sync.Mutex
	tenants           map[public.TenantID]public.Tenant
	order             []public.TenantID
	members           map[public.TenantID][]public.TenantMember
	lastMembersFilter ports.ListTenantMembersFilter
	lastListByIDs     []public.TenantID
	listByIDsCalls    int
}

// InvitationRepo is a thread-safe in-memory InvitationRepository.
type InvitationRepo struct {
	mu      sync.Mutex
	items   []public.TenantInvitation
	digests map[public.TenantInvitationID][]byte
}

// InstanceStateRepo is a thread-safe in-memory InstanceStateRepository.
type InstanceStateRepo struct {
	mu              sync.Mutex
	state           *ports.InstanceState
	getCalls        int
	lockCalls       int
	OnLockBootstrap func()
}

// NewTenantRepo constructs an initialized TenantRepo.
func NewTenantRepo() *TenantRepo {
	return &TenantRepo{
		tenants: make(map[public.TenantID]public.Tenant),
		members: make(map[public.TenantID][]public.TenantMember),
	}
}

// NewInvitationRepo constructs an initialized InvitationRepo.
func NewInvitationRepo() *InvitationRepo {
	return &InvitationRepo{digests: make(map[public.TenantInvitationID][]byte)}
}

// NewInstanceStateRepo constructs an initialized InstanceStateRepo.
func NewInstanceStateRepo() *InstanceStateRepo {
	return &InstanceStateRepo{}
}

func (r *TenantRepo) SeedTenant(tenant public.Tenant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tenants[tenant.ID]; !exists {
		r.order = append(r.order, tenant.ID)
	}
	r.tenants[tenant.ID] = tenant
}

func (r *TenantRepo) SeedMember(member public.TenantMember) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if member.UserStatus == "" {
		member.UserStatus = public.UserActive
	}
	r.members[member.TenantID] = append(r.members[member.TenantID], member)
}

func (r *TenantRepo) Get(id public.TenantID) (public.Tenant, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tenants[id]
	return t, ok
}

func (r *TenantRepo) AllTenants() []public.Tenant {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]public.Tenant, 0, len(r.order))
	for _, id := range r.order {
		if t, ok := r.tenants[id]; ok {
			out = append(out, t)
		}
	}
	return out
}

func (r *TenantRepo) LastMembersFilter() ports.ListTenantMembersFilter {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastMembersFilter
}

func (r *TenantRepo) LastListByIDs() []public.TenantID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]public.TenantID(nil), r.lastListByIDs...)
}

func (r *TenantRepo) ListByIDsCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listByIDsCalls
}

func (r *TenantRepo) InsertTenant(_ context.Context, _ db.Tx, tenant public.Tenant) (public.Tenant, error) {
	r.SeedTenant(tenant)
	return tenant, nil
}

func (r *TenantRepo) GetTenantByID(_ context.Context, _ db.Reader, id public.TenantID) (public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tenant, ok := r.tenants[id]
	if !ok {
		return public.Tenant{}, apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, errMsgNotFound)
	}
	return tenant, nil
}

func (r *TenantRepo) GetTenantWithMemberRole(_ context.Context, _ db.Reader, tenantID public.TenantID, userID public.UserID) (public.Tenant, public.Role, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tenant, ok := r.tenants[tenantID]
	if !ok {
		return public.Tenant{}, "", apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, errMsgNotFound)
	}
	for _, m := range r.members[tenantID] {
		if m.UserID == userID {
			return tenant, m.Role, nil
		}
	}
	return tenant, "", nil
}

func (r *TenantRepo) GetTenantByIDGlobal(ctx context.Context, _ db.GlobalReader, id public.TenantID) (public.Tenant, error) {
	return r.GetTenantByID(ctx, nil, id)
}

func (r *TenantRepo) ListTenantsByIDs(_ context.Context, _ db.GlobalReader, ids []public.TenantID) ([]public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listByIDsCalls++
	r.lastListByIDs = append([]public.TenantID(nil), ids...)
	out := make([]public.Tenant, 0, len(ids))
	for _, id := range ids {
		if tenant, ok := r.tenants[id]; ok {
			out = append(out, tenant)
		}
	}
	return out, nil
}

func (r *TenantRepo) ListTenantsBySlugs(_ context.Context, _ db.GlobalReader, slugs []string) ([]public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	wanted := make(map[string]struct{}, len(slugs))
	for _, slug := range slugs {
		wanted[strings.ToLower(strings.TrimSpace(slug))] = struct{}{}
	}
	var out []public.Tenant
	for _, id := range r.order {
		tenant := r.tenants[id]
		if tenant.Status == public.TenantDeleted {
			continue
		}
		if _, ok := wanted[strings.ToLower(tenant.Slug)]; ok {
			out = append(out, tenant)
		}
	}
	return out, nil
}

func (r *TenantRepo) SearchTenantsDirectory(_ context.Context, _ db.GlobalReader, queryLike string, queryID *uuid.UUID, limit int32) ([]public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := strings.ToLower(strings.TrimSpace(queryLike))
	var out []public.Tenant
	for _, id := range r.order {
		tenant := r.tenants[id]
		if tenant.Status == public.TenantDeleted {
			continue
		}
		if queryID != nil && *queryID != uuid.Nil() {
			if tenant.ID.UUID() == *queryID {
				out = append(out, tenant)
			}
			continue
		}
		if q == "" || strings.Contains(strings.ToLower(tenant.Slug), q) || strings.Contains(strings.ToLower(tenant.DisplayName), q) {
			out = append(out, tenant)
		}
	}
	if limit > 0 && int32Len(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *TenantRepo) GetTenantForUpdate(ctx context.Context, tx db.Tx, tenantID public.TenantID) (public.Tenant, error) {
	return r.GetTenantByID(ctx, tx, tenantID)
}

func (r *TenantRepo) UpdateTenantStatus(_ context.Context, _ db.Tx, tenantID public.TenantID, status public.TenantStatus, deleteAfter *time.Time, at time.Time) (public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tenant := r.tenants[tenantID]
	tenant.Status = status
	tenant.DeleteAfter = deleteAfter
	if status == public.TenantDeleted {
		tenant.AvatarObjectKey = ""
	}
	tenant.UpdatedAt = at
	r.tenants[tenantID] = tenant
	return tenant, nil
}

func (r *TenantRepo) UpdateTenantSuspension(_ context.Context, _ db.Tx, tenantID public.TenantID, suspendedAt *time.Time, at time.Time) (public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tenant, ok := r.tenants[tenantID]
	if !ok {
		return public.Tenant{}, apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, errMsgNotFound)
	}
	tenant.SuspendedAt = suspendedAt
	tenant.UpdatedAt = at
	r.tenants[tenantID] = tenant
	return tenant, nil
}

func (r *TenantRepo) UpdateTenantProfile(_ context.Context, _ db.Tx, tenantID public.TenantID, displayName, slug string, at time.Time) (public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tenant, ok := r.tenants[tenantID]
	if !ok {
		return public.Tenant{}, apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, errMsgNotFound)
	}
	tenant.DisplayName = displayName
	tenant.Slug = slug
	tenant.UpdatedAt = at
	r.tenants[tenantID] = tenant
	return tenant, nil
}

func (r *TenantRepo) UpdateTenantAvatar(_ context.Context, _ db.Tx, tenantID public.TenantID, avatarObjectKey string, at time.Time) (public.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tenant, ok := r.tenants[tenantID]
	if !ok || tenant.Status != public.TenantActive {
		return public.Tenant{}, apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, errMsgNotFound)
	}
	tenant.AvatarObjectKey = avatarObjectKey
	tenant.UpdatedAt = at
	r.tenants[tenantID] = tenant
	return tenant, nil
}

func (r *TenantRepo) LockTenantOwner(context.Context, db.WriteTx, public.UserID) error { return nil }

func (r *TenantRepo) LockTenantLifecycle(context.Context, db.WriteTx, public.TenantID) error {
	return nil
}

func (r *TenantRepo) InsertTenantMember(_ context.Context, _ db.Tx, member public.TenantMember) (public.TenantMember, error) {
	r.SeedMember(member)
	return member, nil
}

func (r *TenantRepo) GetTenantMember(_ context.Context, _ db.Reader, tenantID public.TenantID, userID public.UserID) (public.TenantMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.members[tenantID] {
		if m.UserID == userID {
			return m, nil
		}
	}
	return public.TenantMember{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
}

func (r *TenantRepo) ListTenantMembers(_ context.Context, _ db.Reader, tenantID public.TenantID) ([]public.TenantMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]public.TenantMember(nil), r.members[tenantID]...), nil
}

func (r *TenantRepo) ListTenantMembersPaginated(_ context.Context, _ db.Reader, filter ports.ListTenantMembersFilter) ([]public.TenantMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastMembersFilter = filter
	items := slices.Clone(r.members[filter.TenantID])
	slices.SortFunc(items, func(a, b public.TenantMember) int {
		c := compareTimeUUID(a.JoinedAt, a.UserID.UUID(), b.JoinedAt, b.UserID.UUID())
		if filter.Backward {
			return -c
		}
		return c
	})
	if filter.CursorTs != nil && filter.CursorUserID != nil && *filter.CursorUserID != uuid.Nil() {
		curTs, curID := *filter.CursorTs, *filter.CursorUserID
		var after []public.TenantMember
		for _, m := range items {
			c := compareTimeUUID(m.JoinedAt, m.UserID.UUID(), curTs, curID)
			if (!filter.Backward && c > 0) || (filter.Backward && c < 0) {
				after = append(after, m)
			}
		}
		items = after
	}
	if filter.Limit > 0 && int32Len(len(items)) > filter.Limit {
		items = items[:filter.Limit]
	}
	return items, nil
}

func (r *TenantRepo) ListTenantMembersGlobal(ctx context.Context, _ db.GlobalReader, tenantID public.TenantID) ([]public.TenantMember, error) {
	return r.ListTenantMembers(ctx, nil, tenantID)
}

func (r *TenantRepo) CountTenantMembersByRole(_ context.Context, _ db.Reader, tenantID public.TenantID, role public.Role) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var count int64
	for _, m := range r.members[tenantID] {
		if m.Role == role {
			count++
		}
	}
	return count, nil
}

func (r *TenantRepo) UpdateTenantMemberRole(_ context.Context, _ db.Tx, tenantID public.TenantID, userID public.UserID, role public.Role) (public.TenantMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, m := range r.members[tenantID] {
		if m.UserID == userID {
			r.members[tenantID][i].Role = role
			return r.members[tenantID][i], nil
		}
	}
	return public.TenantMember{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
}

func (r *TenantRepo) DeleteTenantMember(_ context.Context, _ db.Tx, tenantID public.TenantID, userID public.UserID) (public.TenantMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.members[tenantID]
	for i, m := range list {
		if m.UserID == userID {
			r.members[tenantID] = append(list[:i], list[i+1:]...)
			return m, nil
		}
	}
	return public.TenantMember{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
}

func (r *TenantRepo) ListUserMemberships(_ context.Context, _ db.GlobalReader, f ports.ListUserMembershipsFilter) ([]public.Membership, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := collectUserMemberships(r, f)
	slices.SortFunc(out, func(a, b public.Membership) int {
		c := compareTimeUUID(a.Member.JoinedAt, a.Tenant.ID.UUID(), b.Member.JoinedAt, b.Tenant.ID.UUID())
		if f.Backward {
			return -c
		}
		return c
	})
	if f.CursorTs != nil && f.CursorID != nil {
		out = filterMembershipsByCursor(out, *f.CursorTs, *f.CursorID, f.Backward)
	}
	if f.Limit > 0 && len(out) > int(f.Limit) {
		out = out[:f.Limit]
	}
	return out, nil
}

func collectUserMemberships(r *TenantRepo, f ports.ListUserMembershipsFilter) []public.Membership {
	var out []public.Membership
	for _, tid := range r.order {
		tenant := r.tenants[tid]
		if len(f.Statuses) > 0 && !slices.Contains(f.Statuses, string(tenant.Status)) {
			continue
		}
		for _, m := range r.members[tid] {
			if m.UserID == f.UserID && (!f.VisibleOnly || membershipVisible(tenant, m)) {
				out = append(out, public.Membership{Tenant: tenant, Member: m})
			}
		}
	}
	return out
}

func membershipVisible(tenant public.Tenant, m public.TenantMember) bool {
	if tenant.Status == public.TenantActive {
		return true
	}
	return tenant.Status == public.TenantPendingDeletion && !tenant.IsSuspended() && m.Role == public.RoleOwner
}

func filterMembershipsByCursor(items []public.Membership, curTs time.Time, curID uuid.UUID, backward bool) []public.Membership {
	filtered := items[:0]
	for _, item := range items {
		c := compareTimeUUID(item.Member.JoinedAt, item.Tenant.ID.UUID(), curTs, curID)
		if (!backward && c > 0) || (backward && c < 0) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func (r *TenantRepo) ListOwnedActiveTenantIDsInTx(_ context.Context, _ db.Reader, userID public.UserID, ownerRoles []string) ([]public.TenantID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []public.TenantID
	for _, tid := range r.order {
		tenant := r.tenants[tid]
		if tenant.Status == public.TenantDeleted {
			continue
		}
		for _, m := range r.members[tid] {
			if m.UserID == userID && slices.Contains(ownerRoles, string(m.Role)) {
				out = append(out, tid)
			}
		}
	}
	return out, nil
}

func (r *TenantRepo) ListExpiredPendingDeletionTenants(_ context.Context, _ db.GlobalReader, now time.Time, _ *ports.TenantPurgeCursor, limit int32) ([]ports.ExpiredPendingDeletionTenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ports.ExpiredPendingDeletionTenant
	for _, tid := range r.order {
		tenant := r.tenants[tid]
		if tenant.Status == public.TenantPendingDeletion && tenant.DeleteAfter != nil && !tenant.DeleteAfter.After(now) {
			out = append(out, ports.ExpiredPendingDeletionTenant{TenantID: tenant.ID, DeleteAfter: *tenant.DeleteAfter})
			if limit > 0 && int32Len(len(out)) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (r *TenantRepo) RevokeTenantCredentialsForDeletion(context.Context, db.Tx, public.TenantID, time.Time) ([][]byte, error) {
	return nil, nil
}

func (r *InvitationRepo) Digest(id public.TenantInvitationID) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.digests[id]...)
}

func (r *InvitationRepo) DiscoverTenantInvitationByHash(_ context.Context, _ db.GlobalTx, digest []byte) (public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if bytes.Equal(r.digests[inv.ID], digest) {
			return inv, nil
		}
	}
	return public.TenantInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) HasActivePendingTenantInvitation(_ context.Context, _ db.Reader, tenantID public.TenantID, normalizedEmail string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if inv.TenantID == tenantID && strings.EqualFold(inv.EmailNormalized, normalizedEmail) &&
			inv.Status == public.TenantInvitationPending && inv.ExpiresAt.After(now) {
			return true, nil
		}
	}
	return false, nil
}

func (r *InvitationRepo) InsertTenantInvitation(_ context.Context, _ db.Tx, invite public.TenantInvitation, digest []byte) (public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, invite)
	r.digests[invite.ID] = append([]byte(nil), digest...)
	return invite, nil
}

func (r *InvitationRepo) GetTenantInvitationForUpdate(_ context.Context, _ db.Tx, tenantID public.TenantID, digest []byte) (public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if inv.TenantID == tenantID && bytes.Equal(r.digests[inv.ID], digest) {
			return inv, nil
		}
	}
	return public.TenantInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) GetTenantInvitationByIDForUpdate(_ context.Context, _ db.Tx, tenantID public.TenantID, id public.TenantInvitationID) (public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if inv.TenantID == tenantID && inv.ID == id {
			return inv, nil
		}
	}
	return public.TenantInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) RotatePendingTenantInvitation(_ context.Context, _ db.Tx, tenantID public.TenantID, id public.TenantInvitationID, newDigest []byte, newExpiresAt, at time.Time) (public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, inv := range r.items {
		if inv.TenantID == tenantID && inv.ID == id && inv.Status == public.TenantInvitationPending && inv.ExpiresAt.After(at) {
			inv.ExpiresAt = newExpiresAt
			inv.UpdatedAt = at
			r.items[i] = inv
			r.digests[id] = append([]byte(nil), newDigest...)
			return inv, nil
		}
	}
	return public.TenantInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) RespondTenantInvitation(_ context.Context, _ db.Tx, tenantID public.TenantID, id public.TenantInvitationID, userID public.UserID, at time.Time, accept bool) (public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, inv := range r.items {
		if inv.TenantID == tenantID && inv.ID == id && inv.Status == public.TenantInvitationPending {
			if accept {
				inv.Status = public.TenantInvitationAccepted
				inv.AcceptedByUserID = &userID
				inv.AcceptedAt = &at
			} else {
				inv.Status = public.TenantInvitationRevoked
			}
			r.items[i] = inv
			return inv, nil
		}
	}
	return public.TenantInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) RevokeTenantInvitation(_ context.Context, _ db.Tx, tenantID public.TenantID, id public.TenantInvitationID) (public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, inv := range r.items {
		if inv.TenantID == tenantID && inv.ID == id && inv.Status == public.TenantInvitationPending {
			inv.Status = public.TenantInvitationRevoked
			r.items[i] = inv
			return inv, nil
		}
	}
	return public.TenantInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) ListTenantInvitations(_ context.Context, _ db.Reader, filter ports.ListTenantInvitationsFilter) ([]public.TenantInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []public.TenantInvitation
	for _, inv := range r.items {
		if matchesInvitationFilter(inv, filter) {
			out = append(out, inv)
		}
	}
	slices.SortFunc(out, func(a, b public.TenantInvitation) int {
		c := compareTimeUUID(a.CreatedAt, a.ID.UUID(), b.CreatedAt, b.ID.UUID())
		if filter.Backward {
			return c
		}
		return -c
	})
	if filter.CursorTs != nil && filter.CursorID != nil {
		curTs, curID := *filter.CursorTs, *filter.CursorID
		filtered := out[:0]
		for _, inv := range out {
			c := compareTimeUUID(inv.CreatedAt, inv.ID.UUID(), curTs, curID)
			if (filter.Backward && c > 0) || (!filter.Backward && c < 0) {
				filtered = append(filtered, inv)
			}
		}
		out = filtered
	}
	if filter.Limit > 0 && int32Len(len(out)) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out, nil
}

func matchesInvitationFilter(inv public.TenantInvitation, filter ports.ListTenantInvitationsFilter) bool {
	if inv.TenantID != filter.TenantID {
		return false
	}
	effStatus := inv.Status
	if effStatus == public.TenantInvitationPending && !filter.Now.IsZero() && !inv.ExpiresAt.After(filter.Now) {
		effStatus = public.TenantInvitationExpired
	}
	if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, string(effStatus)) {
		return false
	}
	if filter.QueryLike != "" && !strings.Contains(strings.ToLower(inv.EmailNormalized), strings.ToLower(filter.QueryLike)) {
		return false
	}
	return true
}

func (r *InstanceStateRepo) Seed(state ports.InstanceState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := state
	r.state = &cp
}

func (r *InstanceStateRepo) State() (ports.InstanceState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		return ports.InstanceState{}, false
	}
	return *r.state, true
}

func (r *InstanceStateRepo) GetCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getCalls
}

func (r *InstanceStateRepo) LockCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lockCalls
}

func (r *InstanceStateRepo) LockInstanceBootstrap(_ context.Context, _ db.WriteTx) error {
	r.mu.Lock()
	r.lockCalls++
	hook := r.OnLockBootstrap
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

func (r *InstanceStateRepo) GetInstanceState(_ context.Context, _ db.GlobalReader) (ports.InstanceState, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getCalls++
	if r.state == nil {
		return ports.InstanceState{}, false, nil
	}
	return *r.state, true, nil
}

func (r *InstanceStateRepo) InsertInstanceState(_ context.Context, _ db.WriteTx, defaultTenantID public.TenantID, initializedAt time.Time) (ports.InstanceState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != nil {
		return ports.InstanceState{}, apperr.New(apperr.KindConflict, public.CodeInitialSetupAlreadyDone, "instance has already completed initial setup")
	}
	st := ports.InstanceState{
		DefaultTenantID: defaultTenantID,
		InitializedAt:   initializedAt,
	}
	r.state = &st
	return st, nil
}

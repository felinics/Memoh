package domain

import (
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Tenant is the rich aggregate root governing tenant lifecycle, memberships, sole-owner protection,
// ownership transfers, scheduled deletion grace periods, and restoration.
type Tenant struct {
	Record  public.Tenant
	Members []public.TenantMember
}

// NewTenant constructs an active Tenant with an initial OWNER membership for founder and emits TenantCreatedV1.
func NewTenant(id public.TenantID, slug, displayName string, founder public.UserID, now time.Time) (*Tenant, public.TenantCreatedV1, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "tenant_id and founder are required")
	if id.IsZero() {
		v.Add("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if founder.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "founder user_id is required")
	}
	if err := v.Err(); err != nil {
		return nil, public.TenantCreatedV1{}, err
	}
	cleanSlug, err := NormalizeSlug(slug)
	if err != nil {
		return nil, public.TenantCreatedV1{}, err
	}
	cleanName := strings.TrimSpace(displayName)
	if cleanName == "" {
		return nil, public.TenantCreatedV1{}, FieldError("display_name", apperr.ViolationRequired, "display_name is required")
	}
	ts := now.UTC()
	record := public.Tenant{
		ID:          id,
		Slug:        cleanSlug,
		DisplayName: cleanName,
		CreatedBy:   founder,
		Status:      public.TenantActive,
		CreatedAt:   ts,
		UpdatedAt:   ts,
	}
	ownerMember := public.TenantMember{
		TenantID: id,
		UserID:   founder,
		Role:     public.RoleOwner,
		JoinedAt: ts,
	}
	evt := public.TenantCreatedV1{
		TenantID:    id.UUID(),
		Slug:        cleanSlug,
		DisplayName: cleanName,
		OwnerUserID: founder.UUID(),
		CreatedAt:   ts,
	}
	return &Tenant{
		Record:  record,
		Members: []public.TenantMember{ownerMember},
	}, evt, nil
}

// RehydrateTenant reconstructs a Tenant aggregate root from persistence records.
func RehydrateTenant(record public.Tenant, members []public.TenantMember) *Tenant {
	return &Tenant{
		Record:  record,
		Members: slices.Clone(members),
	}
}

// IsVisible reports whether the tenant is accessible for normal operations (ACTIVE and not suspended).
func (t *Tenant) IsVisible() bool {
	return t.Record.Status == public.TenantActive && !t.Record.IsSuspended()
}

// IsReadableInLifeline reports whether the tenant remains readable for portal context and appeals
// (ACTIVE regardless of administrative suspension).
func (t *Tenant) IsReadableInLifeline() bool {
	return t.Record.Status == public.TenantActive
}

// CanRestore reports whether the given role can restore a non-suspended tenant currently in PENDING_DELETION.
func (t *Tenant) CanRestore(role public.Role) bool {
	return t.Record.Status == public.TenantPendingDeletion && !t.Record.IsSuspended() && role == public.RoleOwner
}

// IsSelectableBy reports whether a member with role may select this tenant as their active tenant in the portal.
func (t *Tenant) IsSelectableBy(role public.Role) bool {
	return t.IsReadableInLifeline() || t.CanRestore(role)
}

// ResolveDefaultMembership selects the user's landing tenant membership using a deterministic priority order:
//  1. first healthy ACTIVE (non-suspended) tenant
//  2. first ACTIVE tenant (suspended lifeline)
//  3. first restorable PENDING_DELETION tenant owned by the user
func ResolveDefaultMembership(tenants []public.Membership) (public.Membership, bool) {
	var lifeline, restorable *public.Membership
	for i := range tenants {
		m := &tenants[i]
		agg := RehydrateTenant(m.Tenant, nil)
		if agg.IsVisible() {
			return *m, true
		}
		if lifeline == nil && agg.IsReadableInLifeline() {
			lifeline = m
		} else if restorable == nil && agg.CanRestore(m.Member.Role) {
			restorable = m
		}
	}
	if lifeline != nil {
		return *lifeline, true
	}
	if restorable != nil {
		return *restorable, true
	}
	return public.Membership{}, false
}

// UpdateProfile validates and applies display_name and/or slug updates on a visible tenant.
func (t *Tenant) UpdateProfile(displayName, slug *string, now time.Time) error {
	if !t.IsVisible() {
		return TenantNotFound()
	}
	if displayName != nil {
		trimmed := strings.TrimSpace(*displayName)
		if trimmed == "" {
			return FieldError("display_name", apperr.ViolationRequired, "display_name is required")
		}
		if len(trimmed) > maxDisplayNameLen || strings.ContainsFunc(trimmed, unicode.IsControl) {
			return FieldError("display_name", apperr.ViolationInvalidFormat, "valid display_name is required")
		}
		t.Record.DisplayName = trimmed
	}
	if slug != nil {
		cleanSlug, err := NormalizeSlug(*slug)
		if err != nil {
			return err
		}
		t.Record.Slug = cleanSlug
	}
	t.Record.UpdatedAt = now.UTC()
	return nil
}

// Member looks up a tenant member by UserID.
func (t *Tenant) Member(userID public.UserID) (public.TenantMember, bool) {
	for _, m := range t.Members {
		if m.UserID == userID {
			return m, true
		}
	}
	return public.TenantMember{}, false
}

// PrimaryOwner returns the deterministic primary OWNER of the tenant.
func (t *Tenant) PrimaryOwner() (public.UserID, error) {
	for _, m := range t.Members {
		if m.Role == public.RoleOwner {
			return m.UserID, nil
		}
	}
	return public.UserID{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, "tenant owner not found")
}

// AddMember adds a new ADMIN or MEMBER to an ACTIVE tenant and emits TenantMemberAddedV1.
// Direct OWNER assignment is forbidden; ownership changes must go through TransferOwnership.
func (t *Tenant) AddMember(target public.UserID, role public.Role, now time.Time) (public.TenantMember, public.TenantMemberAddedV1, error) {
	if target.IsZero() {
		return public.TenantMember{}, public.TenantMemberAddedV1{}, FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !OrdinaryRole(role) {
		return public.TenantMember{}, public.TenantMemberAddedV1{}, FieldError("role", apperr.ViolationInvalidEnum, "role must be ADMIN or MEMBER")
	}
	if !t.IsVisible() {
		return public.TenantMember{}, public.TenantMemberAddedV1{}, TenantNotFound()
	}
	if _, exists := t.Member(target); exists {
		return public.TenantMember{}, public.TenantMemberAddedV1{}, apperr.New(apperr.KindConflict, public.CodeMemberAlreadyExists, "user is already a member of this tenant")
	}
	ts := now.UTC()
	member := public.TenantMember{
		TenantID: t.Record.ID,
		UserID:   target,
		Role:     role,
		JoinedAt: ts,
	}
	t.Members = append(t.Members, member)
	evt := public.TenantMemberAddedV1{
		TenantID: t.Record.ID.UUID(),
		UserID:   target.UUID(),
		Role:     role,
		JoinedAt: ts,
	}
	return member, evt, nil
}

// ChangeMemberRole transitions an ordinary member's role between ADMIN and MEMBER.
// Ownership cannot be changed via this method (enforces Sole-Owner invariant).
func (t *Tenant) ChangeMemberRole(target public.UserID, role public.Role) (public.TenantMember, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "user_id and an ADMIN or MEMBER role are required")
	if target.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !OrdinaryRole(role) {
		v.Add("role", apperr.ViolationInvalidEnum, "role must be ADMIN or MEMBER")
	}
	if err := v.Err(); err != nil {
		return public.TenantMember{}, err
	}
	if !t.IsVisible() {
		return public.TenantMember{}, TenantNotFound()
	}
	idx := t.memberIndex(target)
	if idx < 0 {
		return public.TenantMember{}, memberNotFound()
	}
	if t.Members[idx].Role == public.RoleOwner {
		return public.TenantMember{}, OwnerChangeRequired()
	}
	t.Members[idx].Role = role
	return t.Members[idx], nil
}

// RemoveMember removes an ordinary member from a visible tenant.
// Owners cannot be removed directly (enforces Sole-Owner invariant).
func (t *Tenant) RemoveMember(target public.UserID) (public.TenantMember, error) {
	if target.IsZero() {
		return public.TenantMember{}, FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !t.IsVisible() {
		return public.TenantMember{}, TenantNotFound()
	}
	idx := t.memberIndex(target)
	if idx < 0 {
		return public.TenantMember{}, memberNotFound()
	}
	if t.Members[idx].Role == public.RoleOwner {
		return public.TenantMember{}, OwnerChangeRequired()
	}
	removed := t.Members[idx]
	t.Members = slices.Delete(t.Members, idx, idx+1)
	return removed, nil
}

// Leave removes the caller's own membership from a visible tenant unless they are the sole OWNER (Sole-Owner invariant).
func (t *Tenant) Leave(actor public.UserID) (public.TenantMember, error) {
	if actor.IsZero() {
		return public.TenantMember{}, FieldError("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if !t.IsVisible() {
		return public.TenantMember{}, TenantNotFound()
	}
	return t.detachSelf(actor)
}

// DetachOnAccountErasure removes actor from any non-DELETED tenant during GDPR account erasure.
// Sole owners are blocked ONLY on active, non-suspended tenants (they must transfer ownership or schedule deletion).
// On PENDING_DELETION tenants, the owner is detached and expediteDeletion=true signals immediate finalization.
// On suspended ACTIVE tenants, the owner is detached so GDPR account erasure is never deadlocked by suspension.
func (t *Tenant) DetachOnAccountErasure(actor public.UserID) (public.TenantMember, bool, error) {
	if actor.IsZero() {
		return public.TenantMember{}, false, FieldError("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if t.Record.Status == public.TenantDeleted {
		return public.TenantMember{}, false, TenantNotFound()
	}
	idx := t.memberIndex(actor)
	if idx < 0 {
		return public.TenantMember{}, false, memberNotFound()
	}
	soleOwner := t.Members[idx].Role == public.RoleOwner && t.ownerCount() < 2
	if soleOwner {
		if t.Record.Status == public.TenantPendingDeletion {
			removed := t.Members[idx]
			t.Members = slices.Delete(t.Members, idx, idx+1)
			return removed, true, nil
		}
		if t.Record.IsSuspended() {
			removed := t.Members[idx]
			t.Members = slices.Delete(t.Members, idx, idx+1)
			return removed, false, nil
		}
		return public.TenantMember{}, false, OwnerChangeRequired()
	}
	removed := t.Members[idx]
	t.Members = slices.Delete(t.Members, idx, idx+1)
	return removed, false, nil
}

// TransferOwnership atomically promotes an existing member to OWNER and demotes the current OWNER to ADMIN.
func (t *Tenant) TransferOwnership(actor, newOwner public.UserID, now time.Time) (public.TenantMember, public.TenantMember, public.TenantOwnershipTransferredV1, error) {
	if newOwner.IsZero() {
		return public.TenantMember{}, public.TenantMember{}, public.TenantOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationRequired, "new owner user_id is required")
	}
	if actor.IsZero() {
		return public.TenantMember{}, public.TenantMember{}, public.TenantOwnershipTransferredV1{}, FieldError("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if newOwner == actor {
		return public.TenantMember{}, public.TenantMember{}, public.TenantOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationConflict, "a different new owner is required")
	}
	if !t.IsVisible() {
		return public.TenantMember{}, public.TenantMember{}, public.TenantOwnershipTransferredV1{}, TenantNotFound()
	}
	actorIdx := t.memberIndex(actor)
	if actorIdx < 0 || t.Members[actorIdx].Role != public.RoleOwner {
		return public.TenantMember{}, public.TenantMember{}, public.TenantOwnershipTransferredV1{}, TenantForbidden()
	}
	targetIdx := t.memberIndex(newOwner)
	if targetIdx < 0 {
		return public.TenantMember{}, public.TenantMember{}, public.TenantOwnershipTransferredV1{}, memberNotFound()
	}
	ts := now.UTC()
	t.Members[targetIdx].Role = public.RoleOwner
	t.Members[actorIdx].Role = public.RoleAdmin
	t.Record.UpdatedAt = ts

	evt := public.TenantOwnershipTransferredV1{
		TenantID:        t.Record.ID.UUID(),
		FromOwnerUserID: actor.UUID(),
		ToOwnerUserID:   newOwner.UUID(),
		TransferredAt:   ts,
	}
	return t.Members[actorIdx], t.Members[targetIdx], evt, nil
}

// ForceTransferOwnership promotes an existing tenant member to OWNER and demotes any prior OWNER
// members to ADMIN for administrative recovery on any non-deleted tenant (including suspended or
// pending-deletion tenants, and zero-owner suspended tenants after sole-owner erasure).
func (t *Tenant) ForceTransferOwnership(newOwner public.UserID, now time.Time) ([]public.TenantMember, public.TenantMember, public.UserID, public.TenantOwnershipTransferredV1, error) {
	if newOwner.IsZero() {
		return nil, public.TenantMember{}, public.UserID{}, public.TenantOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationRequired, "new owner user_id is required")
	}
	if t.Record.Status == public.TenantDeleted {
		return nil, public.TenantMember{}, public.UserID{}, public.TenantOwnershipTransferredV1{}, TenantNotFound()
	}
	targetIdx := t.memberIndex(newOwner)
	if targetIdx < 0 {
		return nil, public.TenantMember{}, public.UserID{}, public.TenantOwnershipTransferredV1{}, memberNotFound()
	}
	if t.Members[targetIdx].Role == public.RoleOwner && t.ownerCount() == 1 {
		return nil, public.TenantMember{}, public.UserID{}, public.TenantOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationConflict, "target member is already the tenant owner")
	}
	ts := now.UTC()
	var (
		demoted       []public.TenantMember
		previousOwner public.UserID
	)
	for i := range t.Members {
		if i == targetIdx || t.Members[i].Role != public.RoleOwner {
			continue
		}
		if previousOwner.IsZero() {
			previousOwner = t.Members[i].UserID
		}
		t.Members[i].Role = public.RoleAdmin
		demoted = append(demoted, t.Members[i])
	}
	t.Members[targetIdx].Role = public.RoleOwner
	t.Record.UpdatedAt = ts

	evt := public.TenantOwnershipTransferredV1{
		TenantID:        t.Record.ID.UUID(),
		FromOwnerUserID: previousOwner.UUID(),
		ToOwnerUserID:   newOwner.UUID(),
		TransferredAt:   ts,
	}
	return demoted, t.Members[targetIdx], previousOwner, evt, nil
}

// ScheduleDeletion transitions a visible tenant to PENDING_DELETION with a grace-period deadline.
func (t *Tenant) ScheduleDeletion(grace time.Duration, now time.Time) (public.TenantDeletionScheduledV1, error) {
	if grace <= 0 {
		return public.TenantDeletionScheduledV1{}, FieldError("grace_period", apperr.ViolationMinValue, "positive deletion grace period is required")
	}
	if !t.IsVisible() {
		return public.TenantDeletionScheduledV1{}, TenantNotFound()
	}
	ts := now.UTC()
	deadline := ts.Add(grace)
	t.Record.Status = public.TenantPendingDeletion
	t.Record.DeleteAfter = &deadline
	t.Record.UpdatedAt = ts
	return public.TenantDeletionScheduledV1{
		TenantID:    t.Record.ID.UUID(),
		DeleteAfter: deadline,
		ScheduledAt: ts,
	}, nil
}

// Restore reactivates a non-suspended PENDING_DELETION tenant only while inside its grace period.
func (t *Tenant) Restore(now time.Time) (public.TenantRestoredV1, error) {
	if t.Record.Status == public.TenantDeleted {
		return public.TenantRestoredV1{}, TenantNotFound()
	}
	ts := now.UTC()
	if t.Record.IsSuspended() || t.Record.Status != public.TenantPendingDeletion || t.Record.DeleteAfter == nil || !ts.Before(*t.Record.DeleteAfter) {
		return public.TenantRestoredV1{}, apperr.New(apperr.KindPrecondition, public.CodeTenantRestoreUnavailable, "tenant is not within its deletion grace period")
	}
	t.Record.Status = public.TenantActive
	t.Record.DeleteAfter = nil
	t.Record.UpdatedAt = ts
	return public.TenantRestoredV1{
		TenantID:   t.Record.ID.UUID(),
		RestoredAt: ts,
	}, nil
}

// IsPurgeDue reports whether a PENDING_DELETION tenant's grace deadline has elapsed at now.
func (t *Tenant) IsPurgeDue(now time.Time) bool {
	return t.Record.Status == public.TenantPendingDeletion && t.Record.DeleteAfter != nil && !t.Record.DeleteAfter.After(now.UTC())
}

// Suspend places an ACTIVE or PENDING_DELETION tenant under orthogonal administrative suspension.
func (t *Tenant) Suspend(now time.Time) error {
	if t.Record.Status == public.TenantDeleted {
		return TenantNotFound()
	}
	if t.Record.IsSuspended() {
		return apperr.New(apperr.KindPrecondition, public.CodeTenantInvalidState, "tenant is already suspended")
	}
	ts := now.UTC()
	t.Record.SuspendedAt = &ts
	t.Record.UpdatedAt = ts
	return nil
}

// Unsuspend clears orthogonal administrative suspension on a non-DELETED tenant that has at least one active OWNER.
func (t *Tenant) Unsuspend(now time.Time) error {
	if t.Record.Status == public.TenantDeleted {
		return TenantNotFound()
	}
	if !t.Record.IsSuspended() {
		return apperr.New(apperr.KindPrecondition, public.CodeTenantInvalidState, "tenant is not suspended")
	}
	if !t.hasActiveOwner() {
		return apperr.New(apperr.KindPrecondition, public.CodeTenantNoActiveOwner, "tenant has no active owner and cannot be unsuspended")
	}
	t.Record.SuspendedAt = nil
	t.Record.UpdatedAt = now.UTC()
	return nil
}

// FinalizeDeletion marks the tenant DELETED and emits TenantDeletedV1.
func (t *Tenant) FinalizeDeletion(now time.Time) (public.TenantDeletedV1, error) {
	if t.Record.Status == public.TenantDeleted {
		return public.TenantDeletedV1{}, TenantNotFound()
	}
	ts := now.UTC()
	t.Record.Status = public.TenantDeleted
	t.Record.UpdatedAt = ts
	return public.TenantDeletedV1{
		TenantID:  t.Record.ID.UUID(),
		DeletedAt: ts,
	}, nil
}

func (t *Tenant) detachSelf(actor public.UserID) (public.TenantMember, error) {
	idx := t.memberIndex(actor)
	if idx < 0 {
		return public.TenantMember{}, memberNotFound()
	}
	if t.Members[idx].Role == public.RoleOwner && t.ownerCount() < 2 {
		return public.TenantMember{}, OwnerChangeRequired()
	}
	removed := t.Members[idx]
	t.Members = slices.Delete(t.Members, idx, idx+1)
	return removed, nil
}

func (t *Tenant) memberIndex(userID public.UserID) int {
	for i, m := range t.Members {
		if m.UserID == userID {
			return i
		}
	}
	return -1
}

func (t *Tenant) ownerCount() int {
	count := 0
	for _, m := range t.Members {
		if m.Role == public.RoleOwner {
			count++
		}
	}
	return count
}

func (t *Tenant) hasActiveOwner() bool {
	for _, m := range t.Members {
		if m.Role == public.RoleOwner && (m.UserStatus == "" || m.UserStatus == public.UserActive) {
			return true
		}
	}
	return false
}

func memberNotFound() error {
	return apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, "tenant member not found")
}

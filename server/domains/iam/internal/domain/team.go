package domain

import (
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Team is the rich aggregate root governing team lifecycle, memberships, sole-owner protection,
// ownership transfers, scheduled deletion grace periods, and restoration.
type Team struct {
	Record  public.Team
	Members []public.TeamMember
}

// NewTeam constructs an active Team with an initial OWNER membership for founder and emits TeamCreatedV1.
func NewTeam(id public.TeamID, slug, displayName string, founder public.UserID, now time.Time) (*Team, public.TeamCreatedV1, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "team_id and founder are required")
	if id.IsZero() {
		v.Add("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if founder.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "founder user_id is required")
	}
	if err := v.Err(); err != nil {
		return nil, public.TeamCreatedV1{}, err
	}
	cleanSlug, err := NormalizeSlug(slug)
	if err != nil {
		return nil, public.TeamCreatedV1{}, err
	}
	cleanName := strings.TrimSpace(displayName)
	if cleanName == "" {
		return nil, public.TeamCreatedV1{}, FieldError("display_name", apperr.ViolationRequired, "display_name is required")
	}
	ts := now.UTC()
	record := public.Team{
		ID:          id,
		Slug:        cleanSlug,
		DisplayName: cleanName,
		CreatedBy:   founder,
		Status:      public.TeamActive,
		CreatedAt:   ts,
		UpdatedAt:   ts,
	}
	ownerMember := public.TeamMember{
		TeamID:   id,
		UserID:   founder,
		Role:     public.RoleOwner,
		JoinedAt: ts,
	}
	evt := public.TeamCreatedV1{
		TeamID:      id.UUID(),
		Slug:        cleanSlug,
		DisplayName: cleanName,
		OwnerUserID: founder.UUID(),
		CreatedAt:   ts,
	}
	return &Team{
		Record:  record,
		Members: []public.TeamMember{ownerMember},
	}, evt, nil
}

// RehydrateTeam reconstructs a Team aggregate root from persistence records.
func RehydrateTeam(record public.Team, members []public.TeamMember) *Team {
	return &Team{
		Record:  record,
		Members: slices.Clone(members),
	}
}

// IsVisible reports whether the team is accessible for normal operations (ACTIVE and not suspended).
func (t *Team) IsVisible() bool {
	return t.Record.Status == public.TeamActive && !t.Record.IsSuspended()
}

// IsReadableInLifeline reports whether the team remains readable for portal context and appeals
// (ACTIVE regardless of administrative suspension).
func (t *Team) IsReadableInLifeline() bool {
	return t.Record.Status == public.TeamActive
}

// CanRestore reports whether the given role can restore a non-suspended team currently in PENDING_DELETION.
func (t *Team) CanRestore(role public.Role) bool {
	return t.Record.Status == public.TeamPendingDeletion && !t.Record.IsSuspended() && role == public.RoleOwner
}

// IsSelectableBy reports whether a member with role may select this team as their active team in the portal.
func (t *Team) IsSelectableBy(role public.Role) bool {
	return t.IsReadableInLifeline() || t.CanRestore(role)
}

// ResolveDefaultMembership selects the user's landing team membership using a deterministic priority order:
//  1. first healthy ACTIVE (non-suspended) team
//  2. first ACTIVE team (suspended lifeline)
//  3. first restorable PENDING_DELETION team owned by the user
func ResolveDefaultMembership(teams []public.Membership) (public.Membership, bool) {
	var lifeline, restorable *public.Membership
	for i := range teams {
		m := &teams[i]
		agg := RehydrateTeam(m.Team, nil)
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

// UpdateProfile validates and applies display_name and/or slug updates on a visible team.
func (t *Team) UpdateProfile(displayName, slug *string, now time.Time) error {
	if !t.IsVisible() {
		return TeamNotFound()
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

// Member looks up a team member by UserID.
func (t *Team) Member(userID public.UserID) (public.TeamMember, bool) {
	for _, m := range t.Members {
		if m.UserID == userID {
			return m, true
		}
	}
	return public.TeamMember{}, false
}

// PrimaryOwner returns the deterministic primary OWNER of the team.
func (t *Team) PrimaryOwner() (public.UserID, error) {
	for _, m := range t.Members {
		if m.Role == public.RoleOwner {
			return m.UserID, nil
		}
	}
	return public.UserID{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, "team owner not found")
}

// AddMember adds a new ADMIN or MEMBER to an ACTIVE team and emits TeamMemberAddedV1.
// Direct OWNER assignment is forbidden; ownership changes must go through TransferOwnership.
func (t *Team) AddMember(target public.UserID, role public.Role, now time.Time) (public.TeamMember, public.TeamMemberAddedV1, error) {
	if target.IsZero() {
		return public.TeamMember{}, public.TeamMemberAddedV1{}, FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !OrdinaryRole(role) {
		return public.TeamMember{}, public.TeamMemberAddedV1{}, FieldError("role", apperr.ViolationInvalidEnum, "role must be ADMIN or MEMBER")
	}
	if !t.IsVisible() {
		return public.TeamMember{}, public.TeamMemberAddedV1{}, TeamNotFound()
	}
	if _, exists := t.Member(target); exists {
		return public.TeamMember{}, public.TeamMemberAddedV1{}, apperr.New(apperr.KindConflict, public.CodeMemberAlreadyExists, "user is already a member of this team")
	}
	ts := now.UTC()
	member := public.TeamMember{
		TeamID:   t.Record.ID,
		UserID:   target,
		Role:     role,
		JoinedAt: ts,
	}
	t.Members = append(t.Members, member)
	evt := public.TeamMemberAddedV1{
		TeamID:   t.Record.ID.UUID(),
		UserID:   target.UUID(),
		Role:     role,
		JoinedAt: ts,
	}
	return member, evt, nil
}

// ChangeMemberRole transitions an ordinary member's role between ADMIN and MEMBER.
// Ownership cannot be changed via this method (enforces Sole-Owner invariant).
func (t *Team) ChangeMemberRole(target public.UserID, role public.Role) (public.TeamMember, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "user_id and an ADMIN or MEMBER role are required")
	if target.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !OrdinaryRole(role) {
		v.Add("role", apperr.ViolationInvalidEnum, "role must be ADMIN or MEMBER")
	}
	if err := v.Err(); err != nil {
		return public.TeamMember{}, err
	}
	if !t.IsVisible() {
		return public.TeamMember{}, TeamNotFound()
	}
	idx := t.memberIndex(target)
	if idx < 0 {
		return public.TeamMember{}, memberNotFound()
	}
	if t.Members[idx].Role == public.RoleOwner {
		return public.TeamMember{}, OwnerChangeRequired()
	}
	t.Members[idx].Role = role
	return t.Members[idx], nil
}

// RemoveMember removes an ordinary member from a visible team.
// Owners cannot be removed directly (enforces Sole-Owner invariant).
func (t *Team) RemoveMember(target public.UserID) (public.TeamMember, error) {
	if target.IsZero() {
		return public.TeamMember{}, FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !t.IsVisible() {
		return public.TeamMember{}, TeamNotFound()
	}
	idx := t.memberIndex(target)
	if idx < 0 {
		return public.TeamMember{}, memberNotFound()
	}
	if t.Members[idx].Role == public.RoleOwner {
		return public.TeamMember{}, OwnerChangeRequired()
	}
	removed := t.Members[idx]
	t.Members = slices.Delete(t.Members, idx, idx+1)
	return removed, nil
}

// Leave removes the caller's own membership from a visible team unless they are the sole OWNER (Sole-Owner invariant).
func (t *Team) Leave(actor public.UserID) (public.TeamMember, error) {
	if actor.IsZero() {
		return public.TeamMember{}, FieldError("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if !t.IsVisible() {
		return public.TeamMember{}, TeamNotFound()
	}
	return t.detachSelf(actor)
}

// DetachOnAccountErasure removes actor from any non-DELETED team during GDPR account erasure.
// Sole owners are blocked ONLY on active, non-suspended teams (they must transfer ownership or schedule deletion).
// On PENDING_DELETION teams, the owner is detached and expediteDeletion=true signals immediate finalization.
// On suspended ACTIVE teams, the owner is detached so GDPR account erasure is never deadlocked by suspension.
func (t *Team) DetachOnAccountErasure(actor public.UserID) (public.TeamMember, bool, error) {
	if actor.IsZero() {
		return public.TeamMember{}, false, FieldError("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if t.Record.Status == public.TeamDeleted {
		return public.TeamMember{}, false, TeamNotFound()
	}
	idx := t.memberIndex(actor)
	if idx < 0 {
		return public.TeamMember{}, false, memberNotFound()
	}
	soleOwner := t.Members[idx].Role == public.RoleOwner && t.ownerCount() < 2
	if soleOwner {
		if t.Record.Status == public.TeamPendingDeletion {
			removed := t.Members[idx]
			t.Members = slices.Delete(t.Members, idx, idx+1)
			return removed, true, nil
		}
		if t.Record.IsSuspended() {
			removed := t.Members[idx]
			t.Members = slices.Delete(t.Members, idx, idx+1)
			return removed, false, nil
		}
		return public.TeamMember{}, false, OwnerChangeRequired()
	}
	removed := t.Members[idx]
	t.Members = slices.Delete(t.Members, idx, idx+1)
	return removed, false, nil
}

// TransferOwnership atomically promotes an existing member to OWNER and demotes the current OWNER to ADMIN.
func (t *Team) TransferOwnership(actor, newOwner public.UserID, now time.Time) (public.TeamMember, public.TeamMember, public.TeamOwnershipTransferredV1, error) {
	if newOwner.IsZero() {
		return public.TeamMember{}, public.TeamMember{}, public.TeamOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationRequired, "new owner user_id is required")
	}
	if actor.IsZero() {
		return public.TeamMember{}, public.TeamMember{}, public.TeamOwnershipTransferredV1{}, FieldError("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if newOwner == actor {
		return public.TeamMember{}, public.TeamMember{}, public.TeamOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationConflict, "a different new owner is required")
	}
	if !t.IsVisible() {
		return public.TeamMember{}, public.TeamMember{}, public.TeamOwnershipTransferredV1{}, TeamNotFound()
	}
	actorIdx := t.memberIndex(actor)
	if actorIdx < 0 || t.Members[actorIdx].Role != public.RoleOwner {
		return public.TeamMember{}, public.TeamMember{}, public.TeamOwnershipTransferredV1{}, TeamForbidden()
	}
	targetIdx := t.memberIndex(newOwner)
	if targetIdx < 0 {
		return public.TeamMember{}, public.TeamMember{}, public.TeamOwnershipTransferredV1{}, memberNotFound()
	}
	ts := now.UTC()
	t.Members[targetIdx].Role = public.RoleOwner
	t.Members[actorIdx].Role = public.RoleAdmin
	t.Record.UpdatedAt = ts

	evt := public.TeamOwnershipTransferredV1{
		TeamID:          t.Record.ID.UUID(),
		FromOwnerUserID: actor.UUID(),
		ToOwnerUserID:   newOwner.UUID(),
		TransferredAt:   ts,
	}
	return t.Members[actorIdx], t.Members[targetIdx], evt, nil
}

// ForceTransferOwnership promotes an existing team member to OWNER and demotes any prior OWNER
// members to ADMIN for administrative recovery on any non-deleted team (including suspended or
// pending-deletion teams, and zero-owner suspended teams after sole-owner erasure).
func (t *Team) ForceTransferOwnership(newOwner public.UserID, now time.Time) ([]public.TeamMember, public.TeamMember, public.UserID, public.TeamOwnershipTransferredV1, error) {
	if newOwner.IsZero() {
		return nil, public.TeamMember{}, public.UserID{}, public.TeamOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationRequired, "new owner user_id is required")
	}
	if t.Record.Status == public.TeamDeleted {
		return nil, public.TeamMember{}, public.UserID{}, public.TeamOwnershipTransferredV1{}, TeamNotFound()
	}
	targetIdx := t.memberIndex(newOwner)
	if targetIdx < 0 {
		return nil, public.TeamMember{}, public.UserID{}, public.TeamOwnershipTransferredV1{}, memberNotFound()
	}
	if t.Members[targetIdx].Role == public.RoleOwner && t.ownerCount() == 1 {
		return nil, public.TeamMember{}, public.UserID{}, public.TeamOwnershipTransferredV1{}, FieldError("user_id", apperr.ViolationConflict, "target member is already the team owner")
	}
	ts := now.UTC()
	var (
		demoted       []public.TeamMember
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

	evt := public.TeamOwnershipTransferredV1{
		TeamID:          t.Record.ID.UUID(),
		FromOwnerUserID: previousOwner.UUID(),
		ToOwnerUserID:   newOwner.UUID(),
		TransferredAt:   ts,
	}
	return demoted, t.Members[targetIdx], previousOwner, evt, nil
}

// ScheduleDeletion transitions a visible team to PENDING_DELETION with a grace-period deadline.
func (t *Team) ScheduleDeletion(grace time.Duration, now time.Time) (public.TeamDeletionScheduledV1, error) {
	if grace <= 0 {
		return public.TeamDeletionScheduledV1{}, FieldError("grace_period", apperr.ViolationMinValue, "positive deletion grace period is required")
	}
	if !t.IsVisible() {
		return public.TeamDeletionScheduledV1{}, TeamNotFound()
	}
	ts := now.UTC()
	deadline := ts.Add(grace)
	t.Record.Status = public.TeamPendingDeletion
	t.Record.DeleteAfter = &deadline
	t.Record.UpdatedAt = ts
	return public.TeamDeletionScheduledV1{
		TeamID:      t.Record.ID.UUID(),
		DeleteAfter: deadline,
		ScheduledAt: ts,
	}, nil
}

// Restore reactivates a non-suspended PENDING_DELETION team only while inside its grace period.
func (t *Team) Restore(now time.Time) (public.TeamRestoredV1, error) {
	if t.Record.Status == public.TeamDeleted {
		return public.TeamRestoredV1{}, TeamNotFound()
	}
	ts := now.UTC()
	if t.Record.IsSuspended() || t.Record.Status != public.TeamPendingDeletion || t.Record.DeleteAfter == nil || !ts.Before(*t.Record.DeleteAfter) {
		return public.TeamRestoredV1{}, apperr.New(apperr.KindPrecondition, public.CodeTeamRestoreUnavailable, "team is not within its deletion grace period")
	}
	t.Record.Status = public.TeamActive
	t.Record.DeleteAfter = nil
	t.Record.UpdatedAt = ts
	return public.TeamRestoredV1{
		TeamID:     t.Record.ID.UUID(),
		RestoredAt: ts,
	}, nil
}

// IsPurgeDue reports whether a PENDING_DELETION team's grace deadline has elapsed at now.
func (t *Team) IsPurgeDue(now time.Time) bool {
	return t.Record.Status == public.TeamPendingDeletion && t.Record.DeleteAfter != nil && !t.Record.DeleteAfter.After(now.UTC())
}

// Suspend places an ACTIVE or PENDING_DELETION team under orthogonal administrative suspension.
func (t *Team) Suspend(now time.Time) error {
	if t.Record.Status == public.TeamDeleted {
		return TeamNotFound()
	}
	if t.Record.IsSuspended() {
		return apperr.New(apperr.KindPrecondition, public.CodeTeamInvalidState, "team is already suspended")
	}
	ts := now.UTC()
	t.Record.SuspendedAt = &ts
	t.Record.UpdatedAt = ts
	return nil
}

// Unsuspend clears orthogonal administrative suspension on a non-DELETED team that has at least one active OWNER.
func (t *Team) Unsuspend(now time.Time) error {
	if t.Record.Status == public.TeamDeleted {
		return TeamNotFound()
	}
	if !t.Record.IsSuspended() {
		return apperr.New(apperr.KindPrecondition, public.CodeTeamInvalidState, "team is not suspended")
	}
	if !t.hasActiveOwner() {
		return apperr.New(apperr.KindPrecondition, public.CodeTeamNoActiveOwner, "team has no active owner and cannot be unsuspended")
	}
	t.Record.SuspendedAt = nil
	t.Record.UpdatedAt = now.UTC()
	return nil
}

// FinalizeDeletion marks the team DELETED and emits TeamDeletedV1.
func (t *Team) FinalizeDeletion(now time.Time) (public.TeamDeletedV1, error) {
	if t.Record.Status == public.TeamDeleted {
		return public.TeamDeletedV1{}, TeamNotFound()
	}
	ts := now.UTC()
	t.Record.Status = public.TeamDeleted
	t.Record.UpdatedAt = ts
	return public.TeamDeletedV1{
		TeamID:    t.Record.ID.UUID(),
		DeletedAt: ts,
	}, nil
}

func (t *Team) detachSelf(actor public.UserID) (public.TeamMember, error) {
	idx := t.memberIndex(actor)
	if idx < 0 {
		return public.TeamMember{}, memberNotFound()
	}
	if t.Members[idx].Role == public.RoleOwner && t.ownerCount() < 2 {
		return public.TeamMember{}, OwnerChangeRequired()
	}
	removed := t.Members[idx]
	t.Members = slices.Delete(t.Members, idx, idx+1)
	return removed, nil
}

func (t *Team) memberIndex(userID public.UserID) int {
	for i, m := range t.Members {
		if m.UserID == userID {
			return i
		}
	}
	return -1
}

func (t *Team) ownerCount() int {
	count := 0
	for _, m := range t.Members {
		if m.Role == public.RoleOwner {
			count++
		}
	}
	return count
}

func (t *Team) hasActiveOwner() bool {
	for _, m := range t.Members {
		if m.Role == public.RoleOwner && (m.UserStatus == "" || m.UserStatus == public.UserActive) {
			return true
		}
	}
	return false
}

func memberNotFound() error {
	return apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, "team member not found")
}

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
	_ ports.TeamCoreRepository      = (*TeamRepo)(nil)
	_ ports.TeamMemberRepository    = (*TeamRepo)(nil)
	_ ports.TeamPurgeRepository     = (*TeamRepo)(nil)
	_ ports.InvitationRepository    = (*InvitationRepo)(nil)
	_ ports.InstanceStateRepository = (*InstanceStateRepo)(nil)
)

// TeamRepo is a thread-safe in-memory implementation of TeamCoreRepository, TeamMemberRepository, and TeamPurgeRepository.
type TeamRepo struct {
	mu                sync.Mutex
	teams             map[public.TeamID]public.Team
	order             []public.TeamID
	members           map[public.TeamID][]public.TeamMember
	lastMembersFilter ports.ListTeamMembersFilter
	lastListByIDs     []public.TeamID
	listByIDsCalls    int
}

// InvitationRepo is a thread-safe in-memory InvitationRepository.
type InvitationRepo struct {
	mu      sync.Mutex
	items   []public.TeamInvitation
	digests map[public.TeamInvitationID][]byte
}

// InstanceStateRepo is a thread-safe in-memory InstanceStateRepository.
type InstanceStateRepo struct {
	mu              sync.Mutex
	state           *ports.InstanceState
	getCalls        int
	lockCalls       int
	OnLockBootstrap func()
}

// NewTeamRepo constructs an initialized TeamRepo.
func NewTeamRepo() *TeamRepo {
	return &TeamRepo{
		teams:   make(map[public.TeamID]public.Team),
		members: make(map[public.TeamID][]public.TeamMember),
	}
}

// NewInvitationRepo constructs an initialized InvitationRepo.
func NewInvitationRepo() *InvitationRepo {
	return &InvitationRepo{digests: make(map[public.TeamInvitationID][]byte)}
}

// NewInstanceStateRepo constructs an initialized InstanceStateRepo.
func NewInstanceStateRepo() *InstanceStateRepo {
	return &InstanceStateRepo{}
}

func (r *TeamRepo) SeedTeam(team public.Team) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.teams[team.ID]; !exists {
		r.order = append(r.order, team.ID)
	}
	r.teams[team.ID] = team
}

func (r *TeamRepo) SeedMember(member public.TeamMember) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if member.UserStatus == "" {
		member.UserStatus = public.UserActive
	}
	r.members[member.TeamID] = append(r.members[member.TeamID], member)
}

func (r *TeamRepo) LastMembersFilter() ports.ListTeamMembersFilter {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastMembersFilter
}

func (r *TeamRepo) LastListByIDs() []public.TeamID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]public.TeamID(nil), r.lastListByIDs...)
}

func (r *TeamRepo) ListByIDsCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listByIDsCalls
}

func (r *TeamRepo) InsertTeam(_ context.Context, _ db.Tx, team public.Team) (public.Team, error) {
	r.SeedTeam(team)
	return team, nil
}

func (r *TeamRepo) GetTeamByID(_ context.Context, _ db.Reader, id public.TeamID) (public.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	team, ok := r.teams[id]
	if !ok {
		return public.Team{}, apperr.New(apperr.KindNotFound, public.CodeTeamNotFound, errMsgNotFound)
	}
	return team, nil
}

func (r *TeamRepo) GetTeamWithMemberRole(_ context.Context, _ db.Reader, teamID public.TeamID, userID public.UserID) (public.Team, public.Role, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	team, ok := r.teams[teamID]
	if !ok {
		return public.Team{}, "", apperr.New(apperr.KindNotFound, public.CodeTeamNotFound, errMsgNotFound)
	}
	for _, m := range r.members[teamID] {
		if m.UserID == userID {
			return team, m.Role, nil
		}
	}
	return team, "", nil
}

func (r *TeamRepo) GetTeamByIDGlobal(ctx context.Context, _ db.GlobalReader, id public.TeamID) (public.Team, error) {
	return r.GetTeamByID(ctx, nil, id)
}

func (r *TeamRepo) ListTeamsByIDs(_ context.Context, _ db.GlobalReader, ids []public.TeamID) ([]public.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listByIDsCalls++
	r.lastListByIDs = append([]public.TeamID(nil), ids...)
	out := make([]public.Team, 0, len(ids))
	for _, id := range ids {
		if team, ok := r.teams[id]; ok {
			out = append(out, team)
		}
	}
	return out, nil
}

func (r *TeamRepo) ListTeamsBySlugs(_ context.Context, _ db.GlobalReader, slugs []string) ([]public.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	wanted := make(map[string]struct{}, len(slugs))
	for _, slug := range slugs {
		wanted[strings.ToLower(strings.TrimSpace(slug))] = struct{}{}
	}
	var out []public.Team
	for _, id := range r.order {
		team := r.teams[id]
		if team.Status == public.TeamDeleted {
			continue
		}
		if _, ok := wanted[strings.ToLower(team.Slug)]; ok {
			out = append(out, team)
		}
	}
	return out, nil
}

func (r *TeamRepo) SearchTeamsDirectory(_ context.Context, _ db.GlobalReader, queryLike string, queryID *uuid.UUID, limit int32) ([]public.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := strings.ToLower(strings.TrimSpace(queryLike))
	var out []public.Team
	for _, id := range r.order {
		team := r.teams[id]
		if team.Status == public.TeamDeleted {
			continue
		}
		if queryID != nil && *queryID != uuid.Nil() {
			if team.ID.UUID() == *queryID {
				out = append(out, team)
			}
			continue
		}
		if q == "" || strings.Contains(strings.ToLower(team.Slug), q) || strings.Contains(strings.ToLower(team.DisplayName), q) {
			out = append(out, team)
		}
	}
	if limit > 0 && int32Len(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *TeamRepo) GetTeamForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID) (public.Team, error) {
	return r.GetTeamByID(ctx, tx, teamID)
}

func (r *TeamRepo) UpdateTeamStatus(_ context.Context, _ db.Tx, teamID public.TeamID, status public.TeamStatus, deleteAfter *time.Time, at time.Time) (public.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	team := r.teams[teamID]
	team.Status = status
	team.DeleteAfter = deleteAfter
	team.UpdatedAt = at
	r.teams[teamID] = team
	return team, nil
}

func (r *TeamRepo) UpdateTeamSuspension(_ context.Context, _ db.Tx, teamID public.TeamID, suspendedAt *time.Time, at time.Time) (public.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	team, ok := r.teams[teamID]
	if !ok {
		return public.Team{}, apperr.New(apperr.KindNotFound, public.CodeTeamNotFound, errMsgNotFound)
	}
	team.SuspendedAt = suspendedAt
	team.UpdatedAt = at
	r.teams[teamID] = team
	return team, nil
}

func (r *TeamRepo) UpdateTeamProfile(_ context.Context, _ db.Tx, teamID public.TeamID, displayName, slug string, at time.Time) (public.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	team, ok := r.teams[teamID]
	if !ok {
		return public.Team{}, apperr.New(apperr.KindNotFound, public.CodeTeamNotFound, errMsgNotFound)
	}
	team.DisplayName = displayName
	team.Slug = slug
	team.UpdatedAt = at
	r.teams[teamID] = team
	return team, nil
}

func (r *TeamRepo) LockTeamOwner(context.Context, db.WriteTx, public.UserID) error { return nil }
func (r *TeamRepo) LockTeamLifecycle(context.Context, db.WriteTx, public.TeamID) error {
	return nil
}

func (r *TeamRepo) InsertTeamMember(_ context.Context, _ db.Tx, member public.TeamMember) (public.TeamMember, error) {
	r.SeedMember(member)
	return member, nil
}

func (r *TeamRepo) GetTeamMember(_ context.Context, _ db.Reader, teamID public.TeamID, userID public.UserID) (public.TeamMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.members[teamID] {
		if m.UserID == userID {
			return m, nil
		}
	}
	return public.TeamMember{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
}

func (r *TeamRepo) ListTeamMembers(_ context.Context, _ db.Reader, teamID public.TeamID) ([]public.TeamMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]public.TeamMember(nil), r.members[teamID]...), nil
}

func (r *TeamRepo) ListTeamMembersPaginated(_ context.Context, _ db.Reader, filter ports.ListTeamMembersFilter) ([]public.TeamMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastMembersFilter = filter
	items := slices.Clone(r.members[filter.TeamID])
	slices.SortFunc(items, func(a, b public.TeamMember) int {
		c := compareTimeUUID(a.JoinedAt, a.UserID.UUID(), b.JoinedAt, b.UserID.UUID())
		if filter.Backward {
			return -c
		}
		return c
	})
	if filter.CursorTs != nil && filter.CursorUserID != nil && *filter.CursorUserID != uuid.Nil() {
		curTs, curID := *filter.CursorTs, *filter.CursorUserID
		var after []public.TeamMember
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

func (r *TeamRepo) ListTeamMembersGlobal(ctx context.Context, _ db.GlobalReader, teamID public.TeamID) ([]public.TeamMember, error) {
	return r.ListTeamMembers(ctx, nil, teamID)
}

func (r *TeamRepo) CountTeamMembersByRole(_ context.Context, _ db.Reader, teamID public.TeamID, role public.Role) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var count int64
	for _, m := range r.members[teamID] {
		if m.Role == role {
			count++
		}
	}
	return count, nil
}

func (r *TeamRepo) UpdateTeamMemberRole(_ context.Context, _ db.Tx, teamID public.TeamID, userID public.UserID, role public.Role) (public.TeamMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, m := range r.members[teamID] {
		if m.UserID == userID {
			r.members[teamID][i].Role = role
			return r.members[teamID][i], nil
		}
	}
	return public.TeamMember{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
}

func (r *TeamRepo) DeleteTeamMember(_ context.Context, _ db.Tx, teamID public.TeamID, userID public.UserID) (public.TeamMember, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.members[teamID]
	for i, m := range list {
		if m.UserID == userID {
			r.members[teamID] = append(list[:i], list[i+1:]...)
			return m, nil
		}
	}
	return public.TeamMember{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
}

func (r *TeamRepo) GetUserTeamMembership(_ context.Context, _ db.GlobalReader, userID public.UserID, teamID public.TeamID) (public.Membership, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	team, ok := r.teams[teamID]
	if !ok {
		return public.Membership{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
	}
	for _, m := range r.members[teamID] {
		if m.UserID == userID {
			return public.Membership{Team: team, Member: m}, nil
		}
	}
	return public.Membership{}, apperr.New(apperr.KindNotFound, public.CodeMemberNotFound, errMsgNotFound)
}

func (r *TeamRepo) ListUserMemberships(_ context.Context, _ db.GlobalReader, f ports.ListUserMembershipsFilter) ([]public.Membership, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := collectUserMemberships(r, f)
	slices.SortFunc(out, func(a, b public.Membership) int {
		c := compareTimeUUID(a.Member.JoinedAt, a.Team.ID.UUID(), b.Member.JoinedAt, b.Team.ID.UUID())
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

func collectUserMemberships(r *TeamRepo, f ports.ListUserMembershipsFilter) []public.Membership {
	var out []public.Membership
	for _, tid := range r.order {
		team := r.teams[tid]
		if len(f.Statuses) > 0 && !slices.Contains(f.Statuses, string(team.Status)) {
			continue
		}
		for _, m := range r.members[tid] {
			if m.UserID == f.UserID && (!f.VisibleOnly || membershipVisible(team, m)) {
				out = append(out, public.Membership{Team: team, Member: m})
			}
		}
	}
	return out
}

func membershipVisible(team public.Team, m public.TeamMember) bool {
	if team.Status == public.TeamActive {
		return true
	}
	return team.Status == public.TeamPendingDeletion && !team.IsSuspended() && m.Role == public.RoleOwner
}

func filterMembershipsByCursor(items []public.Membership, curTs time.Time, curID uuid.UUID, backward bool) []public.Membership {
	filtered := items[:0]
	for _, item := range items {
		c := compareTimeUUID(item.Member.JoinedAt, item.Team.ID.UUID(), curTs, curID)
		if (!backward && c > 0) || (backward && c < 0) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func (r *TeamRepo) ListOwnedActiveTeamIDsInTx(_ context.Context, _ db.Reader, userID public.UserID, ownerRoles []string) ([]public.TeamID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []public.TeamID
	for _, tid := range r.order {
		team := r.teams[tid]
		if team.Status == public.TeamDeleted {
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

func (r *TeamRepo) ListExpiredPendingDeletionTeams(_ context.Context, _ db.GlobalReader, now time.Time, _ *ports.TeamPurgeCursor, limit int32) ([]ports.ExpiredPendingDeletionTeam, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ports.ExpiredPendingDeletionTeam
	for _, tid := range r.order {
		team := r.teams[tid]
		if team.Status == public.TeamPendingDeletion && team.DeleteAfter != nil && !team.DeleteAfter.After(now) {
			out = append(out, ports.ExpiredPendingDeletionTeam{TeamID: team.ID, DeleteAfter: *team.DeleteAfter})
			if limit > 0 && int32Len(len(out)) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (r *TeamRepo) RevokeTeamCredentialsForDeletion(context.Context, db.Tx, public.TeamID, time.Time) ([][]byte, error) {
	return nil, nil
}

func (r *InvitationRepo) Digest(id public.TeamInvitationID) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.digests[id]...)
}

func (r *InvitationRepo) DiscoverTeamInvitationByHash(_ context.Context, _ db.GlobalTx, digest []byte) (public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if bytes.Equal(r.digests[inv.ID], digest) {
			return inv, nil
		}
	}
	return public.TeamInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTeamInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) HasActivePendingTeamInvitation(_ context.Context, _ db.Reader, teamID public.TeamID, normalizedEmail string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if inv.TeamID == teamID && strings.EqualFold(inv.EmailNormalized, normalizedEmail) &&
			inv.Status == public.TeamInvitationPending && inv.ExpiresAt.After(now) {
			return true, nil
		}
	}
	return false, nil
}

func (r *InvitationRepo) InsertTeamInvitation(_ context.Context, _ db.Tx, invite public.TeamInvitation, digest []byte) (public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, invite)
	r.digests[invite.ID] = append([]byte(nil), digest...)
	return invite, nil
}

func (r *InvitationRepo) GetTeamInvitationForUpdate(_ context.Context, _ db.Tx, teamID public.TeamID, digest []byte) (public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if inv.TeamID == teamID && bytes.Equal(r.digests[inv.ID], digest) {
			return inv, nil
		}
	}
	return public.TeamInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTeamInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) GetTeamInvitationByIDForUpdate(_ context.Context, _ db.Tx, teamID public.TeamID, id public.TeamInvitationID) (public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, inv := range r.items {
		if inv.TeamID == teamID && inv.ID == id {
			return inv, nil
		}
	}
	return public.TeamInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTeamInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) RotatePendingTeamInvitation(_ context.Context, _ db.Tx, teamID public.TeamID, id public.TeamInvitationID, newDigest []byte, newExpiresAt, at time.Time) (public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, inv := range r.items {
		if inv.TeamID == teamID && inv.ID == id && inv.Status == public.TeamInvitationPending && inv.ExpiresAt.After(at) {
			inv.ExpiresAt = newExpiresAt
			inv.UpdatedAt = at
			r.items[i] = inv
			r.digests[id] = append([]byte(nil), newDigest...)
			return inv, nil
		}
	}
	return public.TeamInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTeamInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) RespondTeamInvitation(_ context.Context, _ db.Tx, teamID public.TeamID, id public.TeamInvitationID, userID public.UserID, at time.Time, accept bool) (public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, inv := range r.items {
		if inv.TeamID == teamID && inv.ID == id && inv.Status == public.TeamInvitationPending {
			if accept {
				inv.Status = public.TeamInvitationAccepted
				inv.AcceptedByUserID = &userID
				inv.AcceptedAt = &at
			} else {
				inv.Status = public.TeamInvitationRevoked
			}
			r.items[i] = inv
			return inv, nil
		}
	}
	return public.TeamInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTeamInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) RevokeTeamInvitation(_ context.Context, _ db.Tx, teamID public.TeamID, id public.TeamInvitationID) (public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, inv := range r.items {
		if inv.TeamID == teamID && inv.ID == id && inv.Status == public.TeamInvitationPending {
			inv.Status = public.TeamInvitationRevoked
			r.items[i] = inv
			return inv, nil
		}
	}
	return public.TeamInvitation{}, apperr.New(apperr.KindNotFound, public.CodeTeamInvitationNotFound, errMsgNotFound)
}

func (r *InvitationRepo) ListTeamInvitations(_ context.Context, _ db.Reader, filter ports.ListTeamInvitationsFilter) ([]public.TeamInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []public.TeamInvitation
	for _, inv := range r.items {
		if matchesInvitationFilter(inv, filter) {
			out = append(out, inv)
		}
	}
	slices.SortFunc(out, func(a, b public.TeamInvitation) int {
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

func matchesInvitationFilter(inv public.TeamInvitation, filter ports.ListTeamInvitationsFilter) bool {
	if inv.TeamID != filter.TeamID {
		return false
	}
	effStatus := inv.Status
	if effStatus == public.TeamInvitationPending && !filter.Now.IsZero() && !inv.ExpiresAt.After(filter.Now) {
		effStatus = public.TeamInvitationExpired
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

func (r *InstanceStateRepo) InsertInstanceState(_ context.Context, _ db.WriteTx, defaultTeamID public.TeamID, initializedAt time.Time) (ports.InstanceState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != nil {
		return ports.InstanceState{}, apperr.New(apperr.KindConflict, public.CodeInitialSetupAlreadyDone, "instance has already completed initial setup")
	}
	st := ports.InstanceState{
		DefaultTeamID: defaultTeamID,
		InitializedAt: initializedAt,
	}
	r.state = &st
	return st, nil
}

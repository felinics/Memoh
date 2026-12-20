package notiftest

import (
	"context"
	"sync"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

const (
	errCodeIAMNotFound     = "iam.not_found"
	errCodeIAMTeamNotFound = "iam.team_not_found"
)

var (
	_ iampub.DirectoryReader = (*FakeDirectoryReader)(nil)
	_ iampub.TeamReader      = (*FakeTeamReader)(nil)
	_ ports.MetricsRecorder  = (*RecordingMetrics)(nil)
)

// FakeDirectoryReader is a thread-safe in-memory iampub.DirectoryReader for unit tests.
type FakeDirectoryReader struct {
	mu          sync.Mutex
	sysReader   *dbtest.FakeSystemReadRunner
	users       map[iampub.UserID]iampub.User
	lookupCount int
}

// FakeTeamReader is a thread-safe in-memory iampub.TeamReader for unit tests.
type FakeTeamReader struct {
	mu        sync.Mutex
	summaries map[iampub.TeamID]iampub.TeamSummary
	members   map[iampub.TeamID]map[iampub.UserID]bool
	checkErr  error
}

// RecordingMetrics captures inbox and preference metric observations for unit tests.
type RecordingMetrics struct {
	mu            sync.Mutex
	inboxCounts   map[string]int
	prefMutations map[string]int
}

// NewFakeDirectoryReader constructs a FakeDirectoryReader preloaded with users.
func NewFakeDirectoryReader(users ...iampub.User) *FakeDirectoryReader {
	r := &FakeDirectoryReader{users: make(map[iampub.UserID]iampub.User, len(users))}
	for _, u := range users {
		r.users[u.ID] = u
	}
	return r
}

// NewFakeTeamReader constructs a FakeTeamReader preloaded with team summaries.
func NewFakeTeamReader(summaries ...iampub.TeamSummary) *FakeTeamReader {
	r := &FakeTeamReader{
		summaries: make(map[iampub.TeamID]iampub.TeamSummary, len(summaries)),
		members:   make(map[iampub.TeamID]map[iampub.UserID]bool),
	}
	for _, s := range summaries {
		r.summaries[s.Team.ID] = s
	}
	return r
}

// NewRecordingMetrics constructs a RecordingMetrics instance.
func NewRecordingMetrics() *RecordingMetrics {
	return &RecordingMetrics{
		inboxCounts:   make(map[string]int),
		prefMutations: make(map[string]int),
	}
}

// --- FakeDirectoryReader ---

// WithSystemReader attaches an optional FakeSystemReadRunner invoked on global lookups
// to verify callers never nest system reads inside open transactions.
func (r *FakeDirectoryReader) WithSystemReader(sr *dbtest.FakeSystemReadRunner) *FakeDirectoryReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sysReader = sr
	return r
}

// LookupCount returns the total number of GetUserByIDGlobal calls made on r.
func (r *FakeDirectoryReader) LookupCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lookupCount
}

func (r *FakeDirectoryReader) GetUserByIDGlobal(ctx context.Context, id iampub.UserID) (iampub.User, error) {
	r.mu.Lock()
	r.lookupCount++
	sr := r.sysReader
	u, ok := r.users[id]
	r.mu.Unlock()

	if err := runOptionalSystemRead(ctx, sr); err != nil {
		return iampub.User{}, err
	}
	if !ok {
		return iampub.User{}, apperr.New(apperr.KindNotFound, errCodeIAMNotFound, "user not found")
	}
	return u, nil
}

func (r *FakeDirectoryReader) ListUsersByIDsGlobal(ctx context.Context, ids []iampub.UserID) (map[iampub.UserID]iampub.User, error) {
	r.mu.Lock()
	sr := r.sysReader
	out := make(map[iampub.UserID]iampub.User, len(ids))
	for _, id := range ids {
		if u, ok := r.users[id]; ok {
			out[id] = u
		}
	}
	r.mu.Unlock()

	if err := runOptionalSystemRead(ctx, sr); err != nil {
		return nil, err
	}
	return out, nil
}

func (*FakeDirectoryReader) ListTeamsBySlugsGlobal(context.Context, []string) ([]iampub.Team, error) {
	return nil, nil
}

func (*FakeDirectoryReader) SearchTeamsAdmin(context.Context, string, int32) ([]iampub.Team, error) {
	return nil, nil
}

// --- FakeTeamReader ---

func (r *FakeTeamReader) GetTeamSummary(_ context.Context, teamID iampub.TeamID) (iampub.TeamSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.summaries[teamID]; ok {
		return s, nil
	}
	return iampub.TeamSummary{}, apperr.New(apperr.KindNotFound, errCodeIAMTeamNotFound, "team not found")
}

func (r *FakeTeamReader) GetTeamByIDGlobal(ctx context.Context, teamID iampub.TeamID) (iampub.Team, error) {
	s, err := r.GetTeamSummary(ctx, teamID)
	return s.Team, err
}

func (r *FakeTeamReader) ListTeamsByIDsGlobal(_ context.Context, ids []iampub.TeamID) (map[iampub.TeamID]iampub.Team, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[iampub.TeamID]iampub.Team, len(ids))
	for _, id := range ids {
		if s, ok := r.summaries[id]; ok {
			out[id] = s.Team
		}
	}
	return out, nil
}

func (r *FakeTeamReader) GetTeamPrimaryOwner(ctx context.Context, teamID iampub.TeamID) (iampub.UserID, error) {
	s, err := r.GetTeamSummary(ctx, teamID)
	return s.PrimaryOwner, err
}

func (*FakeTeamReader) ListOwnedActiveTeams(context.Context, iampub.UserID) ([]iampub.Team, error) {
	return nil, nil
}

// SetMember sets membership status for userID in teamID.
func (r *FakeTeamReader) SetMember(teamID iampub.TeamID, userID iampub.UserID, isMember bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.members[teamID] == nil {
		r.members[teamID] = make(map[iampub.UserID]bool)
	}
	r.members[teamID][userID] = isMember
}

// SetCheckErr injects an error returned by IsTeamMember.
func (r *FakeTeamReader) SetCheckErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checkErr = err
}

// IsTeamMember reports whether userID is an active member of an active teamID.
func (r *FakeTeamReader) IsTeamMember(_ context.Context, teamID iampub.TeamID, userID iampub.UserID) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checkErr != nil {
		return false, r.checkErr
	}
	if summary, ok := r.summaries[teamID]; ok && ((summary.Team.Status != "" && summary.Team.Status != iampub.TeamActive) || summary.Team.IsSuspended()) {
		return false, nil
	}
	return r.members[teamID][userID], nil
}

// --- RecordingMetrics ---

// RecordInboxItem records an inbox item write outcome.
func (m *RecordingMetrics) RecordInboxItem(_ context.Context, category public.Category, outcome public.CreateInboxOutcome) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inboxCounts[string(category)+"|"+string(outcome)]++
}

// RecordPreferenceMutation records a preference mutation.
func (m *RecordingMetrics) RecordPreferenceMutation(_ context.Context, action string, channel public.Channel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prefMutations[action+"|"+string(channel)]++
}

// InboxCount returns the count of recorded inbox writes for (category, outcome).
func (m *RecordingMetrics) InboxCount(category public.Category, outcome public.CreateInboxOutcome) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inboxCounts[string(category)+"|"+string(outcome)]
}

// PreferenceMutationCount returns the count of recorded preference mutations for (action, channel).
func (m *RecordingMetrics) PreferenceMutationCount(action string, channel public.Channel) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.prefMutations[action+"|"+string(channel)]
}

func runOptionalSystemRead(ctx context.Context, sr *dbtest.FakeSystemReadRunner) error {
	if sr == nil {
		return nil
	}
	return sr.WithinSystemRead(ctx, func(context.Context, db.GlobalReader) error { return nil })
}

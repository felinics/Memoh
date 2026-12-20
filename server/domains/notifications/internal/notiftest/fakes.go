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
	errCodeIAMNotFound       = "iam.not_found"
	errCodeIAMTenantNotFound = "iam.tenant_not_found"
)

var (
	_ iampub.DirectoryReader = (*FakeDirectoryReader)(nil)
	_ iampub.TenantReader    = (*FakeTenantReader)(nil)
	_ ports.MetricsRecorder  = (*RecordingMetrics)(nil)
)

// FakeDirectoryReader is a thread-safe in-memory iampub.DirectoryReader for unit tests.
type FakeDirectoryReader struct {
	mu          sync.Mutex
	sysReader   *dbtest.FakeSystemReadRunner
	users       map[iampub.UserID]iampub.User
	lookupCount int
}

// FakeTenantReader is a thread-safe in-memory iampub.TenantReader for unit tests.
type FakeTenantReader struct {
	mu        sync.Mutex
	summaries map[iampub.TenantID]iampub.TenantSummary
	members   map[iampub.TenantID]map[iampub.UserID]bool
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

// NewFakeTenantReader constructs a FakeTenantReader preloaded with tenant summaries.
func NewFakeTenantReader(summaries ...iampub.TenantSummary) *FakeTenantReader {
	r := &FakeTenantReader{
		summaries: make(map[iampub.TenantID]iampub.TenantSummary, len(summaries)),
		members:   make(map[iampub.TenantID]map[iampub.UserID]bool),
	}
	for _, s := range summaries {
		r.summaries[s.Tenant.ID] = s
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

func (*FakeDirectoryReader) ListTenantsBySlugsGlobal(context.Context, []string) ([]iampub.Tenant, error) {
	return nil, nil
}

func (*FakeDirectoryReader) SearchTenantsAdmin(context.Context, string, int32) ([]iampub.Tenant, error) {
	return nil, nil
}

// --- FakeTenantReader ---

func (r *FakeTenantReader) GetTenantSummary(_ context.Context, tenantID iampub.TenantID) (iampub.TenantSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.summaries[tenantID]; ok {
		return s, nil
	}
	return iampub.TenantSummary{}, apperr.New(apperr.KindNotFound, errCodeIAMTenantNotFound, "tenant not found")
}

func (r *FakeTenantReader) GetTenantByIDGlobal(ctx context.Context, tenantID iampub.TenantID) (iampub.Tenant, error) {
	s, err := r.GetTenantSummary(ctx, tenantID)
	return s.Tenant, err
}

func (r *FakeTenantReader) ListTenantsByIDsGlobal(_ context.Context, ids []iampub.TenantID) (map[iampub.TenantID]iampub.Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[iampub.TenantID]iampub.Tenant, len(ids))
	for _, id := range ids {
		if s, ok := r.summaries[id]; ok {
			out[id] = s.Tenant
		}
	}
	return out, nil
}

func (r *FakeTenantReader) GetTenantPrimaryOwner(ctx context.Context, tenantID iampub.TenantID) (iampub.UserID, error) {
	s, err := r.GetTenantSummary(ctx, tenantID)
	return s.PrimaryOwner, err
}

func (*FakeTenantReader) ListOwnedActiveTenants(context.Context, iampub.UserID) ([]iampub.Tenant, error) {
	return nil, nil
}

// SetMember sets membership status for userID in tenantID.
func (r *FakeTenantReader) SetMember(tenantID iampub.TenantID, userID iampub.UserID, isMember bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.members[tenantID] == nil {
		r.members[tenantID] = make(map[iampub.UserID]bool)
	}
	r.members[tenantID][userID] = isMember
}

// SetCheckErr injects an error returned by IsTenantMember.
func (r *FakeTenantReader) SetCheckErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checkErr = err
}

// IsTenantMember reports whether userID is an active member of an active tenantID.
func (r *FakeTenantReader) IsTenantMember(_ context.Context, tenantID iampub.TenantID, userID iampub.UserID) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checkErr != nil {
		return false, r.checkErr
	}
	if summary, ok := r.summaries[tenantID]; ok && ((summary.Tenant.Status != "" && summary.Tenant.Status != iampub.TenantActive) || summary.Tenant.IsSuspended()) {
		return false, nil
	}
	return r.members[tenantID][userID], nil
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

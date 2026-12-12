package identity

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// NeedsInitialSetup reports whether the deployment is running in single_tenant mode
// and has not yet bootstrapped its initial owner and default workspace.
// Once initialized, the cached state is monotonic and avoids further database lookups.
func (s *Service) NeedsInitialSetup(ctx context.Context) (bool, error) {
	if !s.settings.IsSingleTenant() {
		return false, nil
	}
	if s.instanceInitialized.Load() {
		return false, nil
	}
	if s.instanceState == nil {
		return false, shared.NotConfigured("instance state repository")
	}
	var (
		state ports.InstanceState
		found bool
	)
	if err := s.readGlobal(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var readErr error
		state, found, readErr = s.instanceState.GetInstanceState(txCtx, r)
		return readErr
	}); err != nil {
		return false, err
	}
	if found {
		s.recordInstanceInitialized(state.DefaultTeamID)
		return false, nil
	}
	return true, nil
}

// DefaultTeamID returns the unique default workspace UUID in single_tenant mode once initialized.
// Returns (uuid.Nil(), false, nil) in multi_tenant mode or before first-user bootstrap completes.
func (s *Service) DefaultTeamID(ctx context.Context) (uuid.UUID, bool, error) {
	if !s.settings.IsSingleTenant() {
		return uuid.Nil(), false, nil
	}
	if cached := s.defaultTeamID.Load(); cached != nil && *cached != uuid.Nil() {
		return *cached, true, nil
	}
	if s.instanceState == nil {
		return uuid.Nil(), false, shared.NotConfigured("instance state repository")
	}
	var (
		state ports.InstanceState
		found bool
	)
	if err := s.readGlobal(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var readErr error
		state, found, readErr = s.instanceState.GetInstanceState(txCtx, r)
		return readErr
	}); err != nil {
		return uuid.Nil(), false, err
	}
	if !found || state.DefaultTeamID.IsZero() {
		return uuid.Nil(), false, nil
	}
	s.recordInstanceInitialized(state.DefaultTeamID)
	return state.DefaultTeamID.UUID(), true, nil
}

func (s *Service) recordInstanceInitialized(teamID public.TeamID) {
	if teamID.IsZero() {
		return
	}
	id := teamID.UUID()
	s.defaultTeamID.Store(&id)
	s.instanceInitialized.Store(true)
}

func (s *Service) getInstanceStateInTx(ctx context.Context, r db.GlobalReader) (ports.InstanceState, bool, error) {
	if s.instanceState == nil {
		return ports.InstanceState{}, false, shared.NotConfigured("instance state repository")
	}
	state, found, err := s.instanceState.GetInstanceState(ctx, r)
	if err != nil {
		return ports.InstanceState{}, false, err
	}
	if found && !state.DefaultTeamID.IsZero() {
		s.recordInstanceInitialized(state.DefaultTeamID)
	}
	return state, found, nil
}

func (s *Service) isSingleTenantUninitializedInTx(ctx context.Context, r db.GlobalReader) (bool, error) {
	if !s.settings.IsSingleTenant() {
		return false, nil
	}
	if s.instanceInitialized.Load() {
		return false, nil
	}
	_, found, err := s.getInstanceStateInTx(ctx, r)
	if err != nil {
		return false, err
	}
	return !found, nil
}

func (s *Service) effectiveAdmissionPolicyInTx(ctx context.Context, r db.GlobalReader) (public.AdmissionPolicy, error) {
	return shared.ResolveAdmissionPolicy(ctx, r, s.signupAdmission, s.settings.Admission)
}

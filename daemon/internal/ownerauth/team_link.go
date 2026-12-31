package ownerauth

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/daemon/owneripc"
)

type teamSwitchSnap struct {
	server     string
	grant      string
	sessionID  string
	revision   uint64
	contextGen uint64
	switchCtx  context.Context
}

type bindLinkPlan struct {
	resp   owneripc.LinkBindingResponse
	onBind func(context.Context, LinkBinding) error
	hooks  []func(context.Context, LinkBinding)
}

// Team switches the active team on the current owner session, advances both
// revision and context_generation, clears cached tickets, persists state, and
// wakes waiting Status listeners.
func (s *Service) Team(ctx context.Context, req owneripc.TeamRequest) (owneripc.TeamResponse, error) {
	targetTeamID := strings.TrimSpace(req.TargetTeamID)
	if targetTeamID == "" || hasControlChars(targetTeamID) {
		return owneripc.TeamResponse{}, owneripc.ErrInvalidRequest
	}
	snap, dispatch, err := s.beginTeamSwitch(req.ExpectedRevision)
	if len(dispatch.hooks) > 0 {
		invokeRevokedHooks(ctx, dispatch)
	}
	if err != nil {
		return owneripc.TeamResponse{}, err
	}

	callCtx, cancelCall := linkContext(ctx, snap.switchCtx)
	switched, switchErr := s.remote.SwitchNativeTeam(callCtx, SwitchTeamParams{
		ServerBaseURL:             snap.server,
		GrantToken:                snap.grant,
		SessionID:                 snap.sessionID,
		TargetTeamID:              targetTeamID,
		ExpectedContextGeneration: snap.contextGen,
	})
	cancelCall()
	snap.grant = ""

	resp, postDispatch, finishErr := s.finishTeamSwitch(snap, targetTeamID, switched, switchErr)
	if len(postDispatch.hooks) > 0 {
		invokeRevokedHooks(ctx, postDispatch)
	}
	return resp, finishErr
}

// SetLinkBinding records an explicit workspace link target binding on the
// active owner session after confirming it matches the session endpoints.
func (s *Service) SetLinkBinding(binding LinkBinding) error {
	norm, err := binding.normalized()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeActive {
		return s.errorForNonActiveModeLocked()
	}
	if err := matchSessionEndpoints(s.state, norm.APIBase, norm.ConnectorBase); err != nil {
		return err
	}
	next := s.state
	next.LinkBinding = &norm
	next.LinkMigrated = true
	next.Revision = s.revision + 1
	if writeErr := writePersistedState(s.root, next); writeErr != nil {
		return writeErr
	}
	s.state = next
	s.revision = next.Revision
	clear(s.tickets)
	s.broadcastRevisionLocked()
	return nil
}

// BindLink validates expected_revision, local workspace registration match,
// and active parent session endpoints before atomically persisting the workspace
// link binding and invoking registered bind hooks.
func (s *Service) BindLink(ctx context.Context, req owneripc.LinkBindingRequest) (owneripc.LinkBindingResponse, error) {
	norm, err := (LinkBinding{
		WorkspaceID:    req.WorkspaceID,
		CredentialID:   req.CredentialID,
		APIBase:        req.APIBase,
		ConnectorBase:  req.ConnectorBase,
		BindingVersion: 1,
	}).normalized()
	if err != nil {
		return owneripc.LinkBindingResponse{}, owneripc.ErrInvalidRequest
	}
	if targetErr := s.validateLocalWorkspaceTarget(norm); targetErr != nil {
		return owneripc.LinkBindingResponse{}, targetErr
	}
	plan, dispatch, err := s.commitBindLink(norm, req.ExpectedRevision)
	if len(dispatch.hooks) > 0 {
		invokeRevokedHooks(ctx, dispatch)
	}
	if err != nil {
		return owneripc.LinkBindingResponse{}, err
	}
	if plan.onBind != nil {
		if bindErr := plan.onBind(ctx, norm); bindErr != nil {
			return owneripc.LinkBindingResponse{}, owneripc.ErrInternal
		}
	}
	for _, fn := range plan.hooks {
		fn(ctx, norm)
	}
	return plan.resp, nil
}

// ClearLinkBinding removes the recorded workspace link binding and invalidates
// any cached internal link tickets.
func (s *Service) ClearLinkBinding() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return owneripc.ErrDaemonUnavailable
	}
	if s.state.LinkBinding == nil {
		s.deleteLinkTicketsLocked()
		s.linkActive = false
		return nil
	}
	next := s.state
	next.LinkBinding = nil
	next.Revision = s.revision + 1
	if writeErr := writePersistedState(s.root, next); writeErr != nil {
		return writeErr
	}
	s.state = next
	s.revision = next.Revision
	s.linkActive = false
	s.deleteLinkTicketsLocked()
	clear(s.tickets)
	s.broadcastRevisionLocked()
	return nil
}

// CheckLinkBinding verifies that the active session has an explicit link
// binding whose api_base, connector_base, and workspace_id exactly match the
// requested targets, rejecting any target drift.
func (s *Service) CheckLinkBinding(apiBase, connectorBase, workspaceID string) (LinkBinding, error) {
	normAPI, err := normalizeBaseURL(apiBase)
	if err != nil {
		return LinkBinding{}, ErrLinkBindingMismatch
	}
	normConn, err := normalizeBaseURL(connectorBase)
	if err != nil {
		return LinkBinding{}, ErrLinkBindingMismatch
	}
	wsID := strings.TrimSpace(workspaceID)
	if wsID == "" {
		return LinkBinding{}, ErrLinkBindingMismatch
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return LinkBinding{}, owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeActive {
		return LinkBinding{}, s.errorForNonActiveModeLocked()
	}
	if s.state.LinkBinding == nil {
		return LinkBinding{}, ErrLinkNotBound
	}
	binding := *s.state.LinkBinding
	if err := matchSessionEndpoints(s.state, normAPI, normConn); err != nil {
		return LinkBinding{}, err
	}
	if binding.APIBase != normAPI || binding.ConnectorBase != normConn || binding.WorkspaceID != wsID {
		return LinkBinding{}, ErrLinkBindingMismatch
	}
	return binding, nil
}

// LinkBinding returns a copy of the currently recorded workspace link binding.
func (s *Service) LinkBinding() (LinkBinding, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.LinkBinding == nil {
		return LinkBinding{}, false
	}
	return *s.state.LinkBinding, true
}

func (s *Service) beginTeamSwitch(expectedRev uint64) (teamSwitchSnap, revokedDispatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return teamSwitchSnap{}, revokedDispatch{}, owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeActive {
		if s.mode == modeSwitching && expectedRev != s.revision {
			return teamSwitchSnap{}, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
		}
		return teamSwitchSnap{}, revokedDispatch{}, s.errorForNonActiveModeLocked()
	}
	if s.state.ExpiresAt != nil && !s.now().Before(*s.state.ExpiresAt) {
		return teamSwitchSnap{}, s.transitionTerminalLocked(owneripc.ModeExpired), owneripc.ErrExpired
	}
	if expectedRev != s.revision {
		return teamSwitchSnap{}, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
	}
	swCtx, swCancel := context.WithCancel(s.lifecycleCtx)
	s.mode = modeSwitching
	s.switchCancel = swCancel
	return teamSwitchSnap{
		server:     s.state.Server,
		grant:      s.state.Grant,
		sessionID:  s.state.SessionID,
		revision:   s.revision,
		contextGen: s.state.ContextGeneration,
		switchCtx:  swCtx,
	}, revokedDispatch{}, nil
}

func (s *Service) finishTeamSwitch(
	snap teamSwitchSnap,
	targetTeamID string,
	switched SwitchedTeam,
	switchErr error,
) (owneripc.TeamResponse, revokedDispatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.switchCancel != nil {
		s.switchCancel()
		s.switchCancel = nil
	}
	if s.closed {
		return owneripc.TeamResponse{}, revokedDispatch{}, owneripc.ErrDaemonUnavailable
	}
	if s.mode != modeSwitching || s.state.SessionID != snap.sessionID || s.revision != snap.revision {
		return owneripc.TeamResponse{}, revokedDispatch{}, s.staleFlightErrorLocked()
	}
	if switchErr != nil {
		dispatch, err := s.handleTeamSwitchErrorLocked(switchErr)
		return owneripc.TeamResponse{}, dispatch, err
	}
	resp, err := s.commitTeamSwitchLocked(targetTeamID, switched)
	return resp, revokedDispatch{}, err
}

func (s *Service) commitTeamSwitchLocked(targetTeamID string, switched SwitchedTeam) (owneripc.TeamResponse, error) {
	nextTeamID := strings.TrimSpace(switched.TeamID)
	if nextTeamID == "" {
		nextTeamID = targetTeamID
	}
	nextCtxGen := switched.ContextGeneration
	if nextCtxGen <= s.state.ContextGeneration {
		nextCtxGen = s.state.ContextGeneration + 1
	}
	next := s.state
	next.Mode = owneripc.ModeActive
	next.TeamID = nextTeamID
	next.ContextGeneration = nextCtxGen
	next.Revision = s.revision + 1
	if writeErr := writePersistedState(s.root, next); writeErr != nil {
		s.mode = owneripc.ModeActive
		return owneripc.TeamResponse{}, owneripc.ErrInternal
	}
	s.state = next
	s.revision = next.Revision
	s.mode = owneripc.ModeActive
	clear(s.tickets)
	s.cancelInflightLocked()
	s.broadcastRevisionLocked()
	return owneripc.TeamResponse{
		UserID:            next.UserID,
		TeamID:            next.TeamID,
		SessionID:         next.SessionID,
		Revision:          next.Revision,
		ContextGeneration: next.ContextGeneration,
	}, nil
}

func (s *Service) handleTeamSwitchErrorLocked(switchErr error) (revokedDispatch, error) {
	switch {
	case errors.Is(switchErr, ErrRemoteSessionExpired):
		return s.transitionTerminalLocked(owneripc.ModeExpired), owneripc.ErrExpired
	case errors.Is(switchErr, ErrRemoteSessionRevoked):
		return s.transitionTerminalLocked(owneripc.ModeRevoked), owneripc.ErrRevoked
	case errors.Is(switchErr, ErrRemoteTeamForbidden):
		s.mode = owneripc.ModeActive
		return revokedDispatch{}, owneripc.ErrTeamForbidden
	case errors.Is(switchErr, ErrRemoteRevisionConflict):
		s.mode = owneripc.ModeActive
		return revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
	default:
		s.mode = owneripc.ModeActive
		if errors.Is(switchErr, context.Canceled) || errors.Is(switchErr, context.DeadlineExceeded) {
			return revokedDispatch{}, switchErr
		}
		return revokedDispatch{}, owneripc.ErrInternal
	}
}

func (s *Service) deleteLinkTicketsLocked() {
	for k := range s.tickets {
		if k.audience == TicketAudienceLink {
			delete(s.tickets, k)
		}
	}
}

func (s *Service) validateLocalWorkspaceTarget(norm LinkBinding) error {
	if s.localWorkspaceProvider == nil {
		return nil
	}
	local := s.localWorkspaceProvider()
	if local == nil {
		return owneripc.ErrConflict
	}
	if !linkBindingMatchesLocal(norm, *local) {
		return owneripc.ErrConflict
	}
	return nil
}

func (s *Service) commitBindLink(norm LinkBinding, expectedRev uint64) (bindLinkPlan, revokedDispatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return bindLinkPlan{}, revokedDispatch{}, owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeActive {
		if s.mode == modeSwitching && expectedRev != s.revision {
			return bindLinkPlan{}, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
		}
		return bindLinkPlan{}, revokedDispatch{}, s.errorForNonActiveModeLocked()
	}
	if s.state.ExpiresAt != nil && !s.now().Before(*s.state.ExpiresAt) {
		return bindLinkPlan{}, s.transitionTerminalLocked(owneripc.ModeExpired), owneripc.ErrExpired
	}
	if expectedRev != s.revision {
		return bindLinkPlan{}, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
	}
	if err := matchSessionEndpoints(s.state, norm.APIBase, norm.ConnectorBase); err != nil {
		return bindLinkPlan{}, revokedDispatch{}, owneripc.ErrConflict
	}
	next := s.state
	next.LinkBinding = &norm
	next.LinkMigrated = true
	next.Revision = s.revision + 1
	if writeErr := writePersistedState(s.root, next); writeErr != nil {
		return bindLinkPlan{}, revokedDispatch{}, owneripc.ErrInternal
	}
	s.state = next
	s.revision = next.Revision
	clear(s.tickets)
	s.broadcastRevisionLocked()
	return bindLinkPlan{
		resp: owneripc.LinkBindingResponse{
			Bound:        true,
			WorkspaceID:  norm.WorkspaceID,
			CredentialID: norm.CredentialID,
			Revision:     next.Revision,
		},
		onBind: s.onBindLink,
		hooks:  slices.Clone(s.linkBindingHooks),
	}, revokedDispatch{}, nil
}

func linkBindingMatchesLocal(binding LinkBinding, local owneripc.LocalWorkspaceInfo) bool {
	wsID := strings.TrimSpace(local.WorkspaceID)
	if wsID == "" || binding.WorkspaceID != wsID {
		return false
	}
	localAPI, err := normalizeBaseURL(local.APIBase)
	if err != nil || binding.APIBase != localAPI {
		return false
	}
	localConn, err := normalizeBaseURL(local.ConnectorBase)
	if err != nil || binding.ConnectorBase != localConn {
		return false
	}
	return true
}

func matchSessionEndpoints(st PersistedState, normAPI, normConn string) error {
	sessionServer, err := normalizeBaseURL(st.Server)
	if err != nil || sessionServer != normAPI {
		return ErrLinkBindingMismatch
	}
	if st.Connector != "" {
		sessionConn, connErr := normalizeBaseURL(st.Connector)
		if connErr != nil || sessionConn != normConn {
			return ErrLinkBindingMismatch
		}
	}
	return nil
}

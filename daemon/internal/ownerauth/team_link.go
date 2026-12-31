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

type bindVerifySnap struct {
	server     string
	grant      string
	sessionID  string
	revision   uint64
	contextGen uint64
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
	if s.state.LinkBinding != nil && norm.BindingVersion <= s.state.LinkBinding.BindingVersion {
		norm.BindingVersion = s.state.LinkBinding.BindingVersion + 1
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
	s.deleteLinkTicketsLocked()
	s.cancelLinkInflightLocked()
	s.broadcastRevisionLocked()
	return nil
}

// BindLink validates expected_revision, local workspace registration match,
// active parent session endpoints, and a fresh uncached LINK ticket exchange
// outside the state lock before atomically persisting the workspace link
// binding and invoking registered bind hooks.
func (s *Service) BindLink(ctx context.Context, req owneripc.LinkBindingRequest) (owneripc.LinkBindingResponse, error) {
	norm, err := (LinkBinding{
		WorkspaceID:    req.WorkspaceID,
		CredentialID:   req.CredentialID,
		APIBase:        req.APIBase,
		ConnectorBase:  req.ConnectorBase,
		LinkTenantID:   req.LinkTenantID,
		BindingVersion: 1,
	}).normalized()
	if err != nil {
		return owneripc.LinkBindingResponse{}, owneripc.ErrInvalidRequest
	}
	if targetErr := s.validateLocalWorkspaceTarget(norm); targetErr != nil {
		return owneripc.LinkBindingResponse{}, targetErr
	}
	snap, prepDispatch, err := s.prepareBindLinkVerify(norm, req.ExpectedRevision)
	if len(prepDispatch.hooks) > 0 {
		invokeRevokedHooks(ctx, prepDispatch)
	}
	if err != nil {
		return owneripc.LinkBindingResponse{}, err
	}

	confirmedTenant, verifyDispatch, verifyErr := s.verifyFreshLinkTicket(ctx, snap, norm.CredentialID, norm.LinkTenantID)
	if len(verifyDispatch.hooks) > 0 {
		invokeRevokedHooks(ctx, verifyDispatch)
	}
	if verifyErr != nil {
		return owneripc.LinkBindingResponse{}, verifyErr
	}
	if norm.LinkTenantID == "" && confirmedTenant != "" {
		norm.LinkTenantID = confirmedTenant
	}
	if targetErr := s.validateLocalWorkspaceTarget(norm); targetErr != nil {
		return owneripc.LinkBindingResponse{}, targetErr
	}

	plan, dispatch, err := s.commitBindLink(norm, snap.sessionID, req.ExpectedRevision)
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
// any cached internal link tickets without disturbing the active root session
// or API/connector access leases.
func (s *Service) ClearLinkBinding() error {
	_, err := s.ClearLinkBindingIfMatch("", "")
	return err
}

// ClearLinkBindingIfMatch removes the recorded workspace link binding when it
// matches the optional workspaceID and credentialID filters, invalidating only
// internal LINK tickets and preserving the active user root grant.
func (s *Service) ClearLinkBindingIfMatch(workspaceID, credentialID string) (bool, error) {
	wsFilter := strings.TrimSpace(workspaceID)
	credFilter := strings.TrimSpace(credentialID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, owneripc.ErrDaemonUnavailable
	}
	if s.state.LinkBinding == nil {
		s.deleteLinkTicketsLocked()
		s.cancelLinkInflightLocked()
		s.linkActive = false
		return false, nil
	}
	if (wsFilter != "" && s.state.LinkBinding.WorkspaceID != wsFilter) ||
		(credFilter != "" && s.state.LinkBinding.CredentialID != credFilter) {
		return false, nil
	}
	next := s.state
	next.LinkBinding = nil
	next.Revision = s.revision + 1
	if writeErr := writePersistedState(s.root, next); writeErr != nil {
		return false, writeErr
	}
	s.state = next
	s.revision = next.Revision
	s.linkActive = false
	s.deleteLinkTicketsLocked()
	s.cancelLinkInflightLocked()
	s.broadcastRevisionLocked()
	return true, nil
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
	s.deleteNonLinkTicketsLocked()
	s.cancelNonLinkInflightLocked()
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

func (s *Service) deleteNonLinkTicketsLocked() {
	for k := range s.tickets {
		if k.audience != TicketAudienceLink {
			delete(s.tickets, k)
		}
	}
}

func (s *Service) cancelLinkInflightLocked() {
	for k, fl := range s.inflight {
		if k.audience == TicketAudienceLink {
			fl.cancel()
			delete(s.inflight, k)
		}
	}
}

func (s *Service) cancelNonLinkInflightLocked() {
	for k, fl := range s.inflight {
		if k.audience != TicketAudienceLink {
			fl.cancel()
			delete(s.inflight, k)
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

func (s *Service) prepareBindLinkVerify(norm LinkBinding, expectedRev uint64) (bindVerifySnap, revokedDispatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return bindVerifySnap{}, revokedDispatch{}, owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeActive {
		if s.mode == modeSwitching && expectedRev != s.revision {
			return bindVerifySnap{}, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
		}
		return bindVerifySnap{}, revokedDispatch{}, s.errorForNonActiveModeLocked()
	}
	if s.state.ExpiresAt != nil && !s.now().Before(*s.state.ExpiresAt) {
		return bindVerifySnap{}, s.transitionTerminalLocked(owneripc.ModeExpired), owneripc.ErrExpired
	}
	if expectedRev != s.revision {
		return bindVerifySnap{}, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
	}
	if err := matchSessionEndpoints(s.state, norm.APIBase, norm.ConnectorBase); err != nil {
		return bindVerifySnap{}, revokedDispatch{}, owneripc.ErrConflict
	}
	return bindVerifySnap{
		server:     s.state.Server,
		grant:      s.state.Grant,
		sessionID:  s.state.SessionID,
		revision:   s.revision,
		contextGen: s.state.ContextGeneration,
	}, revokedDispatch{}, nil
}

func (s *Service) verifyFreshLinkTicket(
	ctx context.Context,
	snap bindVerifySnap,
	credID, linkTenantID string,
) (string, revokedDispatch, error) {
	callCtx, cancel := linkContext(ctx, s.lifecycleCtx)
	defer cancel()
	callCtx, timeoutCancel := context.WithTimeout(callCtx, defaultRemoteCallTimeout)
	defer timeoutCancel()

	params := IssueTicketParams{
		ServerBaseURL:             snap.server,
		GrantToken:                snap.grant,
		SessionID:                 snap.sessionID,
		Audience:                  TicketAudienceLink,
		ExpectedContextGeneration: snap.contextGen,
		TeamID:                    linkTenantID,
		WorkspaceCredentialID:     credID,
	}
	issued, remoteErr := s.remote.IssueNativeTicket(callCtx, params)
	params.GrantToken = ""
	_ = issued.AccessToken

	if remoteErr != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return "", revokedDispatch{}, owneripc.ErrDaemonUnavailable
		}
		if s.state.SessionID != snap.sessionID {
			return "", revokedDispatch{}, s.staleFlightErrorLocked()
		}
		if errors.Is(remoteErr, context.Canceled) || errors.Is(remoteErr, context.DeadlineExceeded) {
			return "", revokedDispatch{}, remoteErr
		}
		if errors.Is(remoteErr, ErrRemoteLinkCredentialInvalid) {
			return "", revokedDispatch{}, owneripc.ErrTeamForbidden
		}
		dispatch, _, err := s.handleRemoteTicketErrorLocked(ticketCacheKey{}, remoteErr)
		return "", dispatch, err
	}
	if issued.ExpiresAt.IsZero() {
		return "", revokedDispatch{}, owneripc.ErrInternal
	}
	gotTenant := strings.TrimSpace(issued.TeamID)
	if linkTenantID != "" && gotTenant != "" && gotTenant != linkTenantID {
		return "", revokedDispatch{}, owneripc.ErrConflict
	}
	if gotTenant == "" {
		gotTenant = linkTenantID
	}
	return gotTenant, revokedDispatch{}, nil
}

func (s *Service) commitBindLink(norm LinkBinding, expectedSessionID string, expectedRev uint64) (bindLinkPlan, revokedDispatch, error) {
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
	if expectedRev != s.revision || s.state.SessionID != expectedSessionID {
		return bindLinkPlan{}, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
	}
	if err := matchSessionEndpoints(s.state, norm.APIBase, norm.ConnectorBase); err != nil {
		return bindLinkPlan{}, revokedDispatch{}, owneripc.ErrConflict
	}
	if s.state.LinkBinding != nil {
		norm.BindingVersion = s.state.LinkBinding.BindingVersion + 1
	} else if norm.BindingVersion == 0 {
		norm.BindingVersion = 1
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
	s.deleteLinkTicketsLocked()
	s.cancelLinkInflightLocked()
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

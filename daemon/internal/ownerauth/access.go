package ownerauth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/daemon/owneripc"
)

type ticketCacheKey struct {
	sessionID             string
	revision              uint64
	audience              TicketAudience
	teamID                string
	workspaceCredentialID string
}

type cachedTicket struct {
	baseURL               string
	connectorBaseURL      string
	userID                string
	teamID                string
	sessionID             string
	revision              uint64
	contextGeneration     uint64
	leaseID               string
	accessToken           string
	workspaceCredentialID string
	expiresAt             time.Time
}

type ticketFlight struct {
	done   chan struct{}
	cancel context.CancelFunc
	ticket cachedTicket
	err    error
}

type ticketRequest struct {
	audience              TicketAudience
	expectedRevision      *uint64
	rejectedLeaseID       string
	teamID                string
	workspaceCredentialID string
}

type ticketFlightSnap struct {
	server            string
	connector         string
	userID            string
	sessionID         string
	revision          uint64
	contextGeneration uint64
}

// Access issues or serves a cached short-lived ticket for api or connector
// audiences only. Internal link audiences are strictly rejected.
func (s *Service) Access(ctx context.Context, req owneripc.AccessRequest) (owneripc.AccessResponse, error) {
	var aud TicketAudience
	switch req.Audience {
	case "":
		return owneripc.AccessResponse{}, owneripc.ErrInvalidRequest
	case owneripc.AudienceAPI:
		aud = TicketAudienceAPI
	case owneripc.AudienceConnector:
		aud = TicketAudienceConnector
	default:
		return owneripc.AccessResponse{}, owneripc.ErrAudienceForbidden
	}
	if hasControlChars(req.RejectedLeaseID) || hasControlChars(req.TeamID) {
		return owneripc.AccessResponse{}, owneripc.ErrInvalidRequest
	}
	ticket, err := s.acquireTicket(ctx, ticketRequest{
		audience:         aud,
		expectedRevision: req.ExpectedRevision,
		rejectedLeaseID:  strings.TrimSpace(req.RejectedLeaseID),
		teamID:           strings.TrimSpace(req.TeamID),
	})
	if err != nil {
		return owneripc.AccessResponse{}, err
	}
	return owneripc.AccessResponse{
		BaseURL:          ticket.baseURL,
		ConnectorBaseURL: ticket.connectorBaseURL,
		UserID:           ticket.userID,
		TeamID:           ticket.teamID,
		SessionID:        ticket.sessionID,
		Revision:         ticket.revision,
		LeaseID:          ticket.leaseID,
		AccessToken:      ticket.accessToken,
		ExpiresAt:        ticket.expiresAt,
	}, nil
}

// IssueLinkTicket mints or serves a cached short-lived internal link ticket
// bound to workspaceCredentialID. This method is strictly internal to the
// daemon and is never exposed via owneripc.
func (s *Service) IssueLinkTicket(ctx context.Context, workspaceCredentialID string) (LinkTicket, error) {
	return s.RefreshLinkTicket(ctx, workspaceCredentialID, "")
}

// RefreshLinkTicket invalidates rejectedTicketID when it matches the cached
// link ticket and exchanges a fresh internal link ticket via singleflight.
func (s *Service) RefreshLinkTicket(ctx context.Context, workspaceCredentialID, rejectedTicketID string) (LinkTicket, error) {
	credID := strings.TrimSpace(workspaceCredentialID)
	if credID == "" || hasControlChars(credID) || hasControlChars(rejectedTicketID) {
		return LinkTicket{}, owneripc.ErrInvalidRequest
	}
	ticket, err := s.acquireTicket(ctx, ticketRequest{
		audience:              TicketAudienceLink,
		rejectedLeaseID:       strings.TrimSpace(rejectedTicketID),
		workspaceCredentialID: credID,
	})
	if err != nil {
		return LinkTicket{}, err
	}
	return LinkTicket{
		AccessToken:           ticket.accessToken,
		TicketID:              ticket.leaseID,
		SessionID:             ticket.sessionID,
		UserID:                ticket.userID,
		TeamID:                ticket.teamID,
		WorkspaceCredentialID: ticket.workspaceCredentialID,
		ConnectorBaseURL:      ticket.connectorBaseURL,
		Revision:              ticket.revision,
		ContextGeneration:     ticket.contextGeneration,
		ExpiresAt:             ticket.expiresAt,
	}, nil
}

func (s *Service) acquireTicket(ctx context.Context, req ticketRequest) (cachedTicket, error) {
	cached, flight, dispatch, err := s.lookupOrStartTicketFlight(ctx, req)
	if len(dispatch.hooks) > 0 {
		invokeRevokedHooks(ctx, dispatch)
	}
	if err != nil {
		return cachedTicket{}, err
	}
	if flight == nil {
		return cached, nil
	}
	select {
	case <-flight.done:
		return flight.ticket, flight.err
	case <-ctx.Done():
		return cachedTicket{}, ctx.Err()
	}
}

func (s *Service) lookupOrStartTicketFlight(ctx context.Context, req ticketRequest) (cachedTicket, *ticketFlight, revokedDispatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return cachedTicket{}, nil, revokedDispatch{}, owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeActive {
		if s.mode == modeSwitching && req.expectedRevision != nil && *req.expectedRevision != s.revision {
			return cachedTicket{}, nil, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
		}
		return cachedTicket{}, nil, revokedDispatch{}, s.errorForNonActiveModeLocked()
	}
	if s.state.ExpiresAt != nil && !s.now().Before(*s.state.ExpiresAt) {
		dispatch := s.transitionTerminalLocked(owneripc.ModeExpired)
		return cachedTicket{}, nil, dispatch, owneripc.ErrExpired
	}
	if req.expectedRevision != nil && *req.expectedRevision != s.revision {
		return cachedTicket{}, nil, revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
	}
	teamID := req.teamID
	if teamID == "" {
		teamID = s.state.TeamID
	}
	key := ticketCacheKey{
		sessionID:             s.state.SessionID,
		revision:              s.revision,
		audience:              req.audience,
		teamID:                teamID,
		workspaceCredentialID: req.workspaceCredentialID,
	}
	if hit, ok := s.tryCachedTicketLocked(key, req.rejectedLeaseID); ok {
		return hit, nil, revokedDispatch{}, nil
	}
	if existing, ok := s.inflight[key]; ok {
		return cachedTicket{}, existing, revokedDispatch{}, nil
	}
	flight := s.startTicketFlightLocked(ctx, key)
	return cachedTicket{}, flight, revokedDispatch{}, nil
}

func (s *Service) tryCachedTicketLocked(key ticketCacheKey, rejectedLeaseID string) (cachedTicket, bool) {
	cached, ok := s.tickets[key]
	if !ok {
		return cachedTicket{}, false
	}
	if rejectedLeaseID != "" && rejectedLeaseID == cached.leaseID {
		delete(s.tickets, key)
		return cachedTicket{}, false
	}
	if !s.now().Add(s.preRefreshWindow).Before(cached.expiresAt) {
		return cachedTicket{}, false
	}
	return cached, true
}

func (s *Service) startTicketFlightLocked(ctx context.Context, key ticketCacheKey) *ticketFlight {
	hookCtx, hookCancel := linkContext(context.WithoutCancel(ctx), s.lifecycleCtx)
	fctx, fcancel := context.WithTimeout(hookCtx, defaultRemoteCallTimeout)
	flight := &ticketFlight{
		done: make(chan struct{}),
		cancel: func() {
			fcancel()
			hookCancel()
		},
	}
	s.inflight[key] = flight

	params := IssueTicketParams{
		ServerBaseURL:             s.state.Server,
		GrantToken:                s.state.Grant,
		SessionID:                 s.state.SessionID,
		Audience:                  key.audience,
		ExpectedContextGeneration: s.state.ContextGeneration,
		TeamID:                    key.teamID,
		WorkspaceCredentialID:     key.workspaceCredentialID,
	}
	snap := ticketFlightSnap{
		server:            s.state.Server,
		connector:         s.state.Connector,
		userID:            s.state.UserID,
		sessionID:         s.state.SessionID,
		revision:          s.revision,
		contextGeneration: s.state.ContextGeneration,
	}
	go s.runTicketFlight(fctx, hookCtx, key, flight, params, snap)
	return flight
}

func (s *Service) runTicketFlight(fctx, hookCtx context.Context, key ticketCacheKey, flight *ticketFlight, params IssueTicketParams, snap ticketFlightSnap) {
	defer flight.cancel()

	issued, remoteErr := s.remote.IssueNativeTicket(fctx, params)
	params.GrantToken = ""

	ticket, dispatch, err := s.finishTicketFlight(key, flight, snap, issued, remoteErr)
	if len(dispatch.hooks) > 0 {
		invokeRevokedHooks(hookCtx, dispatch)
	}
	flight.ticket = ticket
	flight.err = err
	close(flight.done)
}

func (s *Service) finishTicketFlight(
	key ticketCacheKey,
	flight *ticketFlight,
	snap ticketFlightSnap,
	issued IssuedTicket,
	remoteErr error,
) (cachedTicket, revokedDispatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight[key] == flight {
		delete(s.inflight, key)
	}
	if s.closed {
		issued.AccessToken = ""
		return cachedTicket{}, revokedDispatch{}, owneripc.ErrDaemonUnavailable
	}
	// Strict fencing: discard any response whose session, revision, or mode moved.
	if s.mode != owneripc.ModeActive || s.state.SessionID != snap.sessionID || s.revision != snap.revision {
		issued.AccessToken = ""
		return cachedTicket{}, revokedDispatch{}, s.staleFlightErrorLocked()
	}
	if remoteErr != nil {
		issued.AccessToken = ""
		dispatch, err := s.handleRemoteTicketErrorLocked(remoteErr)
		return cachedTicket{}, dispatch, err
	}
	ticket, err := s.storeIssuedTicketLocked(key, snap, issued)
	return ticket, revokedDispatch{}, err
}

func (s *Service) handleRemoteTicketErrorLocked(remoteErr error) (revokedDispatch, error) {
	switch {
	case errors.Is(remoteErr, ErrRemoteSessionExpired):
		return s.transitionTerminalLocked(owneripc.ModeExpired), owneripc.ErrExpired
	case errors.Is(remoteErr, ErrRemoteSessionRevoked):
		return s.transitionTerminalLocked(owneripc.ModeRevoked), owneripc.ErrRevoked
	case errors.Is(remoteErr, ErrRemoteTeamForbidden):
		return revokedDispatch{}, owneripc.ErrTeamForbidden
	case errors.Is(remoteErr, ErrRemoteRevisionConflict):
		return revokedDispatch{}, owneripc.NewRevisionMismatchError(s.revision)
	default:
		return revokedDispatch{}, owneripc.ErrInternal
	}
}

func (s *Service) storeIssuedTicketLocked(key ticketCacheKey, snap ticketFlightSnap, issued IssuedTicket) (cachedTicket, error) {
	if issued.AccessToken == "" || issued.ExpiresAt.IsZero() {
		return cachedTicket{}, owneripc.ErrInternal
	}
	leaseID := strings.TrimSpace(issued.TicketID)
	if leaseID == "" {
		var err error
		leaseID, err = randomHexID("lease_", leaseIDRandomBytes)
		if err != nil {
			return cachedTicket{}, owneripc.ErrInternal
		}
	}
	teamID := strings.TrimSpace(issued.TeamID)
	if teamID == "" {
		teamID = key.teamID
	}
	ctxGen := issued.ContextGeneration
	if ctxGen == 0 {
		ctxGen = snap.contextGeneration
	}
	ticket := cachedTicket{
		baseURL:               snap.server,
		connectorBaseURL:      snap.connector,
		userID:                snap.userID,
		teamID:                teamID,
		sessionID:             snap.sessionID,
		revision:              snap.revision,
		contextGeneration:     ctxGen,
		leaseID:               leaseID,
		accessToken:           issued.AccessToken,
		workspaceCredentialID: key.workspaceCredentialID,
		expiresAt:             issued.ExpiresAt.UTC(),
	}
	if s.now().Before(ticket.expiresAt) {
		s.tickets[key] = ticket
	}
	if key.audience == TicketAudienceLink {
		s.linkActive = true
	}
	return ticket, nil
}

func (s *Service) staleFlightErrorLocked() error {
	if s.mode == owneripc.ModeActive || s.mode == modeSwitching {
		return owneripc.NewRevisionMismatchError(s.revision)
	}
	return s.errorForNonActiveModeLocked()
}

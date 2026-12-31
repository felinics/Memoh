package ownerauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	modeSwitching owneripc.Mode = "switching"

	defaultPreRefreshWindow  = 30 * time.Second
	defaultClientName        = "memoh"
	defaultLoginTTL          = 10 * time.Minute
	defaultRemoteCallTimeout = 15 * time.Second
	pkceVerifierBytes        = 32
	txIDRandomBytes          = 16
	leaseIDRandomBytes       = 12
)

var _ owneripc.Handler = (*Service)(nil)

// LogoutEvent carries non-secret metadata delivered to logout hooks when the
// daemon closes its ticket gate and tears down local session bindings.
type LogoutEvent struct {
	SessionID string
	Revision  uint64
}

// RevokedEvent carries non-secret metadata delivered to revocation hooks when
// the root session expires or is revoked upstream.
type RevokedEvent struct {
	Mode      owneripc.Mode
	SessionID string
	Revision  uint64
}

// LinkTicket holds an internal daemon-only short-lived ticket for the
// workspace link connector. It is never exposed through owneripc.
type LinkTicket struct {
	AccessToken           string
	TicketID              string
	SessionID             string
	UserID                string
	TeamID                string
	WorkspaceCredentialID string
	ConnectorBaseURL      string
	Revision              uint64
	ContextGeneration     uint64
	ExpiresAt             time.Time
}

// Config configures an ownerauth Service instance.
type Config struct {
	ServiceDir              string
	Remote                  RemoteClient
	DefaultServer           string
	DefaultClientName       string
	PreRefreshWindow        time.Duration
	Clock                   func() time.Time
	Logger                  *slog.Logger
	LocalWorkspaceProvider  func() *owneripc.LocalWorkspaceInfo
	WorkspaceStatusProvider func(context.Context) (owneripc.WorkspaceStatusResponse, error)
	OnLogout                func(context.Context, LogoutEvent)
	OnRevoked               func(context.Context, RevokedEvent)
	OnBindLink              func(context.Context, LinkBinding) error
}

// Service implements the unified single-host daemon owner auth state machine
// and satisfies owneripc.Handler.
type Service struct {
	root                    *os.Root
	ownerDir                string
	remote                  RemoteClient
	defaultServer           string
	defaultClientName       string
	preRefreshWindow        time.Duration
	clock                   func() time.Time
	logger                  *slog.Logger
	localWorkspaceProvider  func() *owneripc.LocalWorkspaceInfo
	workspaceStatusProvider func(context.Context) (owneripc.WorkspaceStatusResponse, error)
	onBindLink              func(context.Context, LinkBinding) error

	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc

	mu               sync.Mutex
	closed           bool
	mode             owneripc.Mode
	revision         uint64
	state            PersistedState
	loginTx          *loginTransaction
	switchCancel     context.CancelFunc
	tickets          map[ticketCacheKey]cachedTicket
	inflight         map[ticketCacheKey]*ticketFlight
	linkActive       bool
	revCh            chan struct{}
	logoutHooks      []func(context.Context, LogoutEvent)
	revokedHooks     []func(context.Context, RevokedEvent)
	linkBindingHooks []func(context.Context, LinkBinding)
	linkClearedHooks []func(context.Context, LinkBinding)
}

type logoutPlan struct {
	server      string
	grant       string
	sessionID   string
	newRevision uint64
	hadLink     bool
	hadGrant    bool
	tombstone   PersistedState
	hooks       []func(context.Context, LogoutEvent)
}

type revokedDispatch struct {
	event RevokedEvent
	hooks []func(context.Context, RevokedEvent)
}

// NewService loads or initializes <serviceDir>/owner/state.json and returns a
// ready owner auth Service. Callers running as a daemon should hold
// OwnerInstanceLock for the same serviceDir.
func NewService(cfg Config) (*Service, error) {
	if cfg.Remote == nil {
		return nil, errors.New("ownerauth: remote client is required")
	}
	defaultServer, err := parseOptionalDefaultServer(cfg.DefaultServer)
	if err != nil {
		return nil, err
	}
	root, ownerDir, err := openOwnerRoot(cfg.ServiceDir)
	if err != nil {
		return nil, err
	}
	st, found, err := readPersistedState(root, ownerDir)
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	svc := newServiceInstance(cfg, root, ownerDir, defaultServer, st)
	if found && st.Mode == owneripc.ModeActive && st.ExpiresAt != nil && !svc.now().Before(*st.ExpiresAt) {
		if expireErr := svc.persistInitialExpirationLocked(); expireErr != nil {
			return nil, errors.Join(expireErr, root.Close())
		}
	}
	return svc, nil
}

// Close cancels all in-flight operations, wakes waiting status listeners, and
// closes the pinned owner directory handle.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.cancelPendingOpsLocked()
	clear(s.tickets)
	s.state.Grant = ""
	s.broadcastRevisionLocked()
	root := s.root
	s.mu.Unlock()

	s.lifecycleCancel()
	if root != nil {
		return root.Close()
	}
	return nil
}

// AddLogoutHook registers a callback invoked during Logout before remote
// revocation so local connectors and tool delegations can close immediately.
func (s *Service) AddLogoutHook(fn func(context.Context, LogoutEvent)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logoutHooks = append(s.logoutHooks, fn)
}

// AddRevokedHook registers a callback invoked when the root session is found
// expired or revoked so internal link connections can tear down immediately.
func (s *Service) AddRevokedHook(fn func(context.Context, RevokedEvent)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revokedHooks = append(s.revokedHooks, fn)
}

// AddLinkBindingHook registers a callback invoked after BindLink atomically
// persists a workspace link binding so the daemon can clean up replaced static
// credentials and switch its live link connection.
func (s *Service) AddLinkBindingHook(fn func(context.Context, LinkBinding)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linkBindingHooks = append(s.linkBindingHooks, fn)
}

// AddLinkBindingClearedHook registers a callback invoked after an invalidated
// single workspace link binding is cleared while preserving the active root grant.
func (s *Service) AddLinkBindingClearedHook(fn func(context.Context, LinkBinding)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linkClearedHooks = append(s.linkClearedHooks, fn)
}

// LinkMigrated reports whether this host's workspace link has been explicitly
// migrated to native owner-session authorization.
func (s *Service) LinkMigrated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.LinkMigrated
}

// Mode returns the current external owner auth mode.
func (s *Service) Mode() owneripc.Mode {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == modeSwitching {
		return owneripc.ModeActive
	}
	return s.mode
}

// WorkspaceStatus reports the local workspace registration, native binding, and
// in-memory link readiness snapshot.
func (s *Service) WorkspaceStatus(ctx context.Context) (owneripc.WorkspaceStatusResponse, error) {
	if s.workspaceStatusProvider != nil {
		return s.workspaceStatusProvider(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return owneripc.WorkspaceStatusResponse{}, owneripc.ErrDaemonUnavailable
	}
	rev := int64(math.MaxInt64)
	if s.revision <= math.MaxInt64 {
		rev = int64(s.revision)
	}
	resp := owneripc.WorkspaceStatusResponse{
		RegistrationState: owneripc.RegistrationStateNone,
		LinkState:         owneripc.LinkStateStandby,
		SessionID:         s.state.SessionID,
		Revision:          rev,
	}
	if s.mode == owneripc.ModeActive && s.state.LinkBinding != nil {
		resp.WorkspaceID = s.state.LinkBinding.WorkspaceID
		resp.ServerOrigin = s.state.LinkBinding.APIBase
		resp.ConnectorOrigin = s.state.LinkBinding.ConnectorBase
		resp.CredentialID = s.state.LinkBinding.CredentialID
		resp.LinkTenantID = s.state.LinkBinding.LinkTenantID
	}
	return resp, nil
}

// Status returns sanitized owner auth status, optionally blocking until the
// auth revision advances beyond req.WaitAfterRevision, timeout elapses, or ctx
// is canceled.
func (s *Service) Status(ctx context.Context, req owneripc.StatusRequest) (owneripc.StatusResponse, error) {
	if req.Timeout < 0 {
		return owneripc.StatusResponse{}, owneripc.ErrInvalidRequest
	}
	s.mu.Lock()
	if req.WaitAfterRevision == nil || *req.WaitAfterRevision == 0 || s.revision > *req.WaitAfterRevision || s.closed {
		resp, binding := s.statusSnapshotLocked()
		s.mu.Unlock()
		return s.attachLocalWorkspace(resp, binding), nil
	}
	targetRev := *req.WaitAfterRevision
	wait := resolveStatusWaitTimeout(req.Timeout)
	ch := s.revCh
	s.mu.Unlock()

	return s.waitForRevision(ctx, targetRev, wait, ch)
}

// Logout closes ticket issuance, advances revision, cancels in-flight login
// and ticket operations, notifies logout hooks, persists a secret-free
// signed_out tombstone, and attempts at most one remote session revocation.
func (s *Service) Logout(ctx context.Context, req owneripc.LogoutRequest) (owneripc.LogoutResponse, error) {
	plan, immediateResp, err := s.beginLogout(req.ExpectedRevision)
	if err != nil {
		return owneripc.LogoutResponse{}, err
	}
	if immediateResp != nil {
		return *immediateResp, nil
	}

	invokeLogoutHooks(ctx, plan.hooks, LogoutEvent{
		SessionID: plan.sessionID,
		Revision:  plan.newRevision,
	})

	if persistErr := s.persistLogoutTombstone(plan.tombstone); persistErr != nil {
		plan.grant = ""
		s.finishLogoutLockedState(plan.tombstone, false)
		return owneripc.LogoutResponse{}, owneripc.ErrInternal
	}

	remoteStatus := s.attemptSingleRemoteRevoke(ctx, plan)
	plan.grant = ""
	s.finishLogoutLockedState(plan.tombstone, true)

	return owneripc.LogoutResponse{
		LocalCleared:     true,
		RemoteRevocation: remoteStatus,
		LinkClosed:       plan.hadLink,
		SessionID:        plan.sessionID,
	}, nil
}

func (s *Service) beginLogout(expectedRev uint64) (logoutPlan, *owneripc.LogoutResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return logoutPlan{}, nil, owneripc.ErrDaemonUnavailable
	}
	if s.mode == owneripc.ModeRevoking {
		return logoutPlan{}, nil, owneripc.ErrConflict
	}
	if expectedRev != s.revision {
		return logoutPlan{}, nil, owneripc.NewRevisionMismatchError(s.revision)
	}
	if s.mode == owneripc.ModeSignedOut {
		clear(s.tickets)
		resp := owneripc.LogoutResponse{
			LocalCleared:     true,
			RemoteRevocation: owneripc.RemoteRevocationNotApplicable,
			LinkClosed:       false,
			SessionID:        s.state.SessionID,
		}
		return logoutPlan{}, &resp, nil
	}

	prevGrant := s.state.Grant
	prevServer := s.state.Server
	prevSessionID := s.state.SessionID
	hadLink := s.state.LinkBinding != nil || s.linkActive

	s.mode = owneripc.ModeRevoking
	s.revision++
	newRev := s.revision
	s.state.Grant = ""
	s.linkActive = false
	clear(s.tickets)
	s.cancelPendingOpsLocked()

	hooks := slices.Clone(s.logoutHooks)
	tombstone := PersistedState{
		Schema:       StateSchema,
		Mode:         owneripc.ModeSignedOut,
		Revision:     newRev,
		SessionID:    prevSessionID,
		LinkMigrated: s.state.LinkMigrated,
	}
	return logoutPlan{
		server:      prevServer,
		grant:       prevGrant,
		sessionID:   prevSessionID,
		newRevision: newRev,
		hadLink:     hadLink,
		hadGrant:    prevGrant != "" && prevServer != "" && prevSessionID != "",
		tombstone:   tombstone,
		hooks:       hooks,
	}, nil, nil
}

func (s *Service) persistLogoutTombstone(tombstone PersistedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return owneripc.ErrDaemonUnavailable
	}
	if err := writePersistedState(s.root, tombstone); err != nil {
		s.logger.Warn("persist logout tombstone failed", slog.Uint64("revision", tombstone.Revision))
		return err
	}
	s.state = tombstone
	return nil
}

func (s *Service) attemptSingleRemoteRevoke(ctx context.Context, plan logoutPlan) owneripc.RemoteRevocation {
	if !plan.hadGrant {
		return owneripc.RemoteRevocationNotApplicable
	}
	if err := s.remote.RevokeNativeSession(ctx, plan.server, plan.grant, plan.sessionID); err != nil {
		s.logger.WarnContext(ctx, "remote session revocation unconfirmed",
			slog.String("session_id", plan.sessionID),
			slog.Uint64("revision", plan.newRevision),
		)
		return owneripc.RemoteRevocationUnconfirmed
	}
	return owneripc.RemoteRevocationConfirmed
}

func (s *Service) finishLogoutLockedState(tombstone PersistedState, persisted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = tombstone
	s.state.Grant = ""
	clear(s.tickets)
	if persisted || s.mode == owneripc.ModeRevoking {
		s.mode = owneripc.ModeSignedOut
	}
	s.broadcastRevisionLocked()
}

func (s *Service) waitForRevision(ctx context.Context, targetRev uint64, wait time.Duration, ch chan struct{}) (owneripc.StatusResponse, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ch:
			s.mu.Lock()
			if s.revision > targetRev || s.closed {
				resp, binding := s.statusSnapshotLocked()
				s.mu.Unlock()
				return s.attachLocalWorkspace(resp, binding), nil
			}
			ch = s.revCh
			s.mu.Unlock()
		case <-timer.C:
			s.mu.Lock()
			resp, binding := s.statusSnapshotLocked()
			s.mu.Unlock()
			return s.attachLocalWorkspace(resp, binding), nil
		case <-ctx.Done():
			return owneripc.StatusResponse{}, ctx.Err()
		}
	}
}

func (s *Service) statusSnapshotLocked() (owneripc.StatusResponse, *LinkBinding) {
	mode := s.mode
	if mode == modeSwitching {
		mode = owneripc.ModeActive
	}
	var bindingCopy *LinkBinding
	if s.state.LinkBinding != nil {
		cp := *s.state.LinkBinding
		bindingCopy = &cp
	}
	return owneripc.StatusResponse{
		Mode:              mode,
		Server:            s.state.Server,
		Connector:         s.state.Connector,
		SessionID:         s.state.SessionID,
		UserID:            s.state.UserID,
		TeamID:            s.state.TeamID,
		Revision:          s.revision,
		ContextGeneration: s.state.ContextGeneration,
		ExpiresAt:         cloneTimePtr(s.state.ExpiresAt),
		LinkBound:         s.state.LinkBinding != nil,
	}, bindingCopy
}

func (s *Service) attachLocalWorkspace(resp owneripc.StatusResponse, binding *LinkBinding) owneripc.StatusResponse {
	if s.localWorkspaceProvider == nil {
		return resp
	}
	raw := s.localWorkspaceProvider()
	if raw == nil {
		return resp
	}
	info := owneripc.LocalWorkspaceInfo{
		WorkspaceID:   strings.TrimSpace(raw.WorkspaceID),
		APIBase:       strings.TrimSpace(raw.APIBase),
		ConnectorBase: strings.TrimSpace(raw.ConnectorBase),
	}
	if resp.Mode == owneripc.ModeActive && binding != nil && linkBindingMatchesLocal(*binding, info) {
		info.Bound = true
		info.CredentialID = binding.CredentialID
	}
	resp.LocalWorkspace = &info
	return resp
}

func (s *Service) transitionTerminalLocked(mode owneripc.Mode) revokedDispatch {
	sessionID := s.state.SessionID
	s.revision++
	newRev := s.revision
	next := PersistedState{
		Schema:            StateSchema,
		Mode:              mode,
		Revision:          newRev,
		Server:            s.state.Server,
		Connector:         s.state.Connector,
		SessionID:         sessionID,
		UserID:            s.state.UserID,
		TeamID:            s.state.TeamID,
		ContextGeneration: s.state.ContextGeneration,
		ExpiresAt:         cloneTimePtr(s.state.ExpiresAt),
		LinkMigrated:      s.state.LinkMigrated,
	}
	s.mode = mode
	s.state = next
	s.state.Grant = ""
	s.linkActive = false
	clear(s.tickets)
	s.cancelPendingOpsLocked()
	if !s.closed {
		if err := writePersistedState(s.root, next); err != nil {
			s.logger.Warn("persist terminal auth state failed",
				slog.String("mode", string(mode)),
				slog.Uint64("revision", newRev),
			)
		}
	}
	s.broadcastRevisionLocked()
	hooks := slices.Clone(s.revokedHooks)
	return revokedDispatch{
		event: RevokedEvent{
			Mode:      mode,
			SessionID: sessionID,
			Revision:  newRev,
		},
		hooks: hooks,
	}
}

func (s *Service) persistInitialExpirationLocked() error {
	next := s.state
	next.Mode = owneripc.ModeExpired
	next.Grant = ""
	next.LinkBinding = nil
	if err := writePersistedState(s.root, next); err != nil {
		return err
	}
	s.state = next
	s.mode = owneripc.ModeExpired
	return nil
}

func (s *Service) cancelPendingOpsLocked() {
	if s.loginTx != nil {
		s.loginTx.cancel()
		s.loginTx = nil
	}
	if s.switchCancel != nil {
		s.switchCancel()
		s.switchCancel = nil
	}
	s.cancelInflightLocked()
}

func (s *Service) cancelInflightLocked() {
	for _, fl := range s.inflight {
		fl.cancel()
	}
	clear(s.inflight)
}

func (s *Service) broadcastRevisionLocked() {
	close(s.revCh)
	s.revCh = make(chan struct{})
}

func (s *Service) errorForNonActiveModeLocked() error {
	switch s.mode {
	case owneripc.ModeSignedOut, owneripc.ModeAuthorizing:
		return owneripc.ErrSignedOut
	case owneripc.ModeExpired:
		return owneripc.ErrExpired
	case owneripc.ModeRevoked, owneripc.ModeRevoking:
		return owneripc.ErrRevoked
	case modeSwitching:
		return owneripc.ErrConflict
	default:
		return owneripc.ErrInternal
	}
}

func (s *Service) now() time.Time {
	return s.clock().UTC()
}

func newServiceInstance(cfg Config, root *os.Root, ownerDir, defaultServer string, st PersistedState) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	preRefresh := cfg.PreRefreshWindow
	if preRefresh <= 0 {
		preRefresh = defaultPreRefreshWindow
	}
	clientName := strings.TrimSpace(cfg.DefaultClientName)
	if clientName == "" {
		clientName = defaultClientName
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	lctx, lcancel := context.WithCancel(context.Background())
	svc := &Service{
		root:                    root,
		ownerDir:                ownerDir,
		remote:                  cfg.Remote,
		defaultServer:           defaultServer,
		defaultClientName:       clientName,
		preRefreshWindow:        preRefresh,
		clock:                   clock,
		logger:                  logger,
		localWorkspaceProvider:  cfg.LocalWorkspaceProvider,
		workspaceStatusProvider: cfg.WorkspaceStatusProvider,
		onBindLink:              cfg.OnBindLink,
		lifecycleCtx:            lctx,
		lifecycleCancel:         lcancel,
		mode:                    st.Mode,
		revision:                st.Revision,
		state:                   st,
		tickets:                 make(map[ticketCacheKey]cachedTicket),
		inflight:                make(map[ticketCacheKey]*ticketFlight),
		revCh:                   make(chan struct{}),
	}
	if cfg.OnLogout != nil {
		svc.logoutHooks = append(svc.logoutHooks, cfg.OnLogout)
	}
	if cfg.OnRevoked != nil {
		svc.revokedHooks = append(svc.revokedHooks, cfg.OnRevoked)
	}
	return svc
}

func parseOptionalDefaultServer(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	norm, err := normalizeBaseURL(raw)
	if err != nil {
		return "", fmt.Errorf("ownerauth: invalid default server URL: %w", err)
	}
	return norm, nil
}

func resolveStatusWaitTimeout(reqTimeout time.Duration) time.Duration {
	if reqTimeout <= 0 {
		return owneripc.DefaultStatusWaitTimeout
	}
	return min(reqTimeout, owneripc.MaxStatusWaitTimeout)
}

func invokeLogoutHooks(ctx context.Context, hooks []func(context.Context, LogoutEvent), ev LogoutEvent) {
	for _, fn := range hooks {
		fn(ctx, ev)
	}
}

func invokeRevokedHooks(ctx context.Context, dispatch revokedDispatch) {
	for _, fn := range dispatch.hooks {
		fn(ctx, dispatch.event)
	}
}

func linkContext(parent, guard context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(guard, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

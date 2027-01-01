package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	ownerIPCShutdownTimeout = 3 * time.Second
	ownerTokenHeader        = "Authorization"
)

var (
	errOwnerLinkAuthEnded = errors.New("ownerauth: link session logged out or revoked")
	errOwnerBindingDrift  = errors.New("ownerauth: owner session binding changed before freeze")
)

// ownerRuntimeHost manages the single-host OwnerInstanceLock (O), ownerauth.Service,
// and owneripc.Server for one canonical daemon process.
//
// Lock ordering invariant: G -> U -> W -> O.
// Acquiring O happens strictly after W (or standalone in owner-only mode).
// On shutdown, the IPC server and ownerauth service close before releasing O,
// and O is always released before W.
type ownerRuntimeHost struct {
	serviceDir     string
	instanceID     string
	localWorkspace *owneripc.LocalWorkspaceInfo
	lock           *ownerauth.OwnerInstanceLock
	svc            *ownerauth.Service
	ipcServer      *owneripc.Server

	mu             sync.Mutex
	started        bool
	closed         bool
	closeErr       error
	stopCh         chan struct{}
	stopClosed     bool
	reloadCh       chan struct{}
	reloadGen      uint64
	handoffCh      chan struct{}
	handoffOnce    sync.Once
	regState       string
	regTenantID    string
	regOwnerScope  string
	linkState      string
	connGeneration int64
	ready          bool
	activeCredID   string
}

// ownerRuntimeConfig configures an ownerRuntimeHost instance.
type ownerRuntimeConfig struct {
	serviceDir     string
	instanceID     string
	defaultServer  string
	regState       string
	tenantID       string
	ownerScope     string
	localWorkspace *owneripc.LocalWorkspaceInfo
	remote         ownerauth.RemoteClient
	logger         *slog.Logger
	clock          func() time.Time
	peerValidator  func(owneripc.Peer) error
}

// frozenOwnerBinding captures non-secret metadata from a prior native binding
// cleared during a target replacement so post-setup guidance can explicitly
// confirm and migrate the session binding.
type frozenOwnerBinding struct {
	WorkspaceID   string
	CredentialID  string
	LinkTenantID  string
	SessionID     string
	APIBase       string
	ConnectorBase string
}

type ownerIPCHandler struct {
	*ownerauth.Service
	host *ownerRuntimeHost
}

type trackedLinkDialer struct {
	inner        *upstreamconnect.Dialer
	host         *ownerRuntimeHost
	credentialID string
	extraOnReady func()
}

// ownerLinkTransport authenticates Link v8 GetIdentity and Connect requests using
// short-lived internal LINK tickets supplied by ownerauth.Service, refreshing once
// with rejectedTicketID if the connector returns HTTP 401.
type ownerLinkTransport struct {
	next         http.RoundTripper
	svc          *ownerauth.Service
	credentialID string
	stopCh       <-chan struct{}
}

func (h ownerIPCHandler) Handoff(ctx context.Context) error {
	return h.host.handleHandoff(ctx)
}

func acquireOwnerRuntime(cfg ownerRuntimeConfig) (*ownerRuntimeHost, error) {
	if strings.TrimSpace(cfg.serviceDir) == "" {
		return nil, errors.New("owner runtime: service directory is required")
	}
	remote := cfg.remote
	if remote == nil {
		remote = newNativeSessionRemoteClient()
	}
	lock, err := ownerauth.AcquireOwnerInstanceLock(cfg.serviceDir)
	if err != nil {
		return nil, err
	}
	var localWS *owneripc.LocalWorkspaceInfo
	var localProvider func() *owneripc.LocalWorkspaceInfo
	if cfg.localWorkspace != nil {
		cp := *cfg.localWorkspace
		localWS = &cp
		localProvider = func() *owneripc.LocalWorkspaceInfo {
			snap := *localWS
			return &snap
		}
	}
	host := &ownerRuntimeHost{
		serviceDir:     cfg.serviceDir,
		instanceID:     cfg.instanceID,
		localWorkspace: localWS,
		lock:           lock,
		stopCh:         make(chan struct{}),
		reloadCh:       make(chan struct{}),
		handoffCh:      make(chan struct{}),
		regState:       resolveInitialRegState(cfg.regState, localWS),
		regTenantID:    strings.TrimSpace(cfg.tenantID),
		regOwnerScope:  strings.TrimSpace(cfg.ownerScope),
		linkState:      owneripc.LinkStateStandby,
	}
	svc, err := ownerauth.NewService(ownerauth.Config{
		ServiceDir:              cfg.serviceDir,
		Remote:                  remote,
		DefaultServer:           cfg.defaultServer,
		Logger:                  cfg.logger,
		Clock:                   cfg.clock,
		LocalWorkspaceProvider:  localProvider,
		WorkspaceStatusProvider: host.workspaceStatus,
	})
	if err != nil {
		return nil, errors.Join(err, lock.Release())
	}
	host.svc = svc
	registerOwnerRuntimeHooks(host, svc, cfg.logger)
	return host, nil
}

func resolveInitialRegState(raw string, localWS *owneripc.LocalWorkspaceInfo) string {
	if s := strings.TrimSpace(raw); s != "" {
		return s
	}
	if localWS != nil && strings.TrimSpace(localWS.WorkspaceID) != "" {
		return owneripc.RegistrationStateRegistered
	}
	return owneripc.RegistrationStateNone
}

func registerOwnerRuntimeHooks(host *ownerRuntimeHost, svc *ownerauth.Service, logger *slog.Logger) {
	svc.AddLogoutHook(func(_ context.Context, _ ownerauth.LogoutEvent) {
		removePendingBindingMigration(host.serviceDir)
		host.signalAuthStop()
	})
	svc.AddRevokedHook(func(_ context.Context, _ ownerauth.RevokedEvent) {
		removePendingBindingMigration(host.serviceDir)
		host.signalAuthStop()
	})
	svc.AddLinkBindingHook(func(hookCtx context.Context, binding ownerauth.LinkBinding) {
		removePendingBindingMigration(host.serviceDir)
		purgeLegacyStaticCredentialBestEffort(hookCtx, binding.ConnectorBase, binding.WorkspaceID, logger)
		host.notifyLinkBindingChanged()
	})
	svc.AddLinkBindingClearedHook(func(_ context.Context, _ ownerauth.LinkBinding) {
		host.notifyLinkBindingChanged()
	})
}

// PublishIPC binds the local owner IPC listener and atomically publishes owner-endpoint.json.
// For detached update candidates, call PublishIPC strictly after COMMIT and identity verification.
func (h *ownerRuntimeHost) PublishIPC(peerValidator func(owneripc.Peer) error) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return owneripc.ErrDaemonUnavailable
	}
	if h.started {
		return nil
	}
	srv, err := owneripc.StartServer(owneripc.ServerConfig{
		ServiceDir:    h.serviceDir,
		InstanceID:    h.instanceID,
		Handler:       ownerIPCHandler{Service: h.svc, host: h},
		PeerValidator: peerValidator,
	})
	if err != nil {
		return err
	}
	h.ipcServer = srv
	h.started = true
	return nil
}

// Service returns the hosted ownerauth.Service.
func (h *ownerRuntimeHost) Service() *ownerauth.Service {
	if h == nil {
		return nil
	}
	return h.svc
}

// Record returns the published owneripc.EndpointRecord if PublishIPC succeeded.
func (h *ownerRuntimeHost) Record() (owneripc.EndpointRecord, bool) {
	if h == nil {
		return owneripc.EndpointRecord{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ipcServer == nil {
		return owneripc.EndpointRecord{}, false
	}
	return h.ipcServer.Record(), true
}

// AuthStopChan returns a channel closed immediately when the active owner session logs out or is revoked.
func (h *ownerRuntimeHost) AuthStopChan() <-chan struct{} {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopCh
}

// LinkBindingChangedChan returns a channel closed when a new local workspace link binding is recorded.
func (h *ownerRuntimeHost) LinkBindingChangedChan() <-chan struct{} {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reloadCh
}

// LinkBindingState returns the current link-reload generation and notification channel atomically.
func (h *ownerRuntimeHost) LinkBindingState() (uint64, <-chan struct{}) {
	if h == nil {
		return 0, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reloadGen, h.reloadCh
}

// Close shuts down the owner IPC server, closes ownerauth.Service, and releases lock O.
func (h *ownerRuntimeHost) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	ipcSrv, svc, lock, alreadyClosed, prevErr := h.beginClose()
	if alreadyClosed {
		return prevErr
	}
	err := errors.Join(closeOwnerIPCServer(ctx, ipcSrv), closeOwnerService(svc), releaseOwnerLock(lock))
	h.mu.Lock()
	h.closeErr = err
	h.mu.Unlock()
	return err
}

// HandoffChan returns a channel closed when a newly registered workspace daemon
// requests an owner-only daemon to cleanly release owner.lock.
func (h *ownerRuntimeHost) HandoffChan() <-chan struct{} {
	if h == nil {
		return nil
	}
	return h.handoffCh
}

func (h *ownerRuntimeHost) beginClose() (*owneripc.Server, *ownerauth.Service, *ownerauth.OwnerInstanceLock, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, nil, true, h.closeErr
	}
	h.closed = true
	h.ready = false
	h.linkState = owneripc.LinkStateStopped
	ipcSrv := h.ipcServer
	h.ipcServer = nil
	return ipcSrv, h.svc, h.lock, false, nil
}

func closeOwnerIPCServer(ctx context.Context, ipcSrv *owneripc.Server) error {
	if ipcSrv == nil {
		return nil
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ownerIPCShutdownTimeout)
	defer cancel()
	return ipcSrv.Close(shutdownCtx)
}

func closeOwnerService(svc *ownerauth.Service) error {
	if svc == nil {
		return nil
	}
	return svc.Close()
}

func releaseOwnerLock(lock *ownerauth.OwnerInstanceLock) error {
	if lock == nil {
		return nil
	}
	return lock.Release()
}

func (h *ownerRuntimeHost) signalAuthStop() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = false
	h.linkState = owneripc.LinkStateStandby
	h.activeCredID = ""
	if !h.stopClosed {
		close(h.stopCh)
		h.stopClosed = true
	}
}

func (h *ownerRuntimeHost) notifyLinkBindingChanged() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = false
	h.linkState = owneripc.LinkStateStandby
	if h.stopClosed {
		h.stopCh = make(chan struct{})
		h.stopClosed = false
	}
	h.reloadGen++
	close(h.reloadCh)
	h.reloadCh = make(chan struct{})
}

func purgeLegacyStaticCredentialBestEffort(ctx context.Context, origin, workspaceID string, logger *slog.Logger) {
	if origin == "" || workspaceID == "" {
		return
	}
	if _, rmErr := vault.PurgeLegacyTarget(ctx, origin, workspaceID); rmErr != nil && logger != nil {
		logger.WarnContext(ctx, "purge legacy static machine credential failed",
			slog.String("workspace_id", workspaceID),
		)
	}
}

func (t *ownerLinkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.stopped() {
		return nil, errOwnerLinkAuthEnded
	}
	ticket, err := t.svc.IssueLinkTicket(req.Context(), t.credentialID)
	if err != nil {
		return nil, err
	}
	resp, err := t.roundTripWithToken(req, ticket.AccessToken)
	if err != nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	if !canReplayLinkRequest(req) || t.stopped() {
		return resp, nil
	}
	_ = resp.Body.Close()
	refreshed, refreshErr := t.svc.RefreshLinkTicket(req.Context(), t.credentialID, ticket.TicketID)
	if refreshErr != nil {
		return nil, refreshErr
	}
	return t.roundTripWithToken(req, refreshed.AccessToken)
}

func (t *ownerLinkTransport) roundTripWithToken(req *http.Request, token string) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		clone.Body = body
	}
	clone.Header.Set(ownerTokenHeader, "Bearer "+token)
	return t.next.RoundTrip(clone)
}

func (t *ownerLinkTransport) stopped() bool {
	if t.stopCh == nil {
		return false
	}
	select {
	case <-t.stopCh:
		return true
	default:
		return false
	}
}

func canReplayLinkRequest(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

func newOwnerLinkClient(server string, svc *ownerauth.Service, credentialID string, stopCh <-chan struct{}) *connectrpc.Client {
	client := &http.Client{
		Timeout: requestTimeout,
		Transport: &ownerLinkTransport{
			next:         newTransport(server),
			svc:          svc,
			credentialID: credentialID,
			stopCh:       stopCh,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return connectrpc.NewClient(connecthttp.NewTransport(client, server, connecthttp.WithWebSocket()))
}

// resolveOwnerLinkBinding checks whether the hosted ownerauth.Service has an active
// explicit link binding matching apiBase, connectorBase, and workspaceID.
// Legacy static mc_wk_* connections never fall back into or escalate to owner login.
func resolveOwnerLinkBinding(host *ownerRuntimeHost, apiBase, connectorBase, workspaceID string) (ownerauth.LinkBinding, bool) {
	if host == nil || host.svc == nil || apiBase == "" || connectorBase == "" || workspaceID == "" {
		return ownerauth.LinkBinding{}, false
	}
	binding, err := host.svc.CheckLinkBinding(apiBase, connectorBase, workspaceID)
	if err != nil {
		return ownerauth.LinkBinding{}, false
	}
	return binding, true
}

// runOwnerOnlyDaemon runs the canonical daemon in owner-only mode when no workspace
// registration.json exists yet, acquiring OwnerInstanceLock (O) and serving owneripc
// for local CLI login, short-lived tickets, team switching, and logout until ctx ends.
func (h *ownerRuntimeHost) handleHandoff(_ context.Context) error {
	if h == nil || h.localWorkspace != nil {
		return owneripc.ErrConflict
	}
	r, ok, err := readSavedRegistration(h.serviceDir)
	if err != nil || !ok || strings.TrimSpace(r.Workspace) == "" {
		return owneripc.ErrConflict
	}
	h.handoffOnce.Do(func() {
		close(h.handoffCh)
	})
	return nil
}

func runOwnerOnlyDaemon(ctx context.Context, cfg ownerRuntimeConfig) error {
	host, err := acquireOwnerRuntime(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = host.Close(ctx) }()
	if err := publishOwnerIPC(host, cfg.peerValidator); err != nil { //nolint:contextcheck // owneripc.StartServer binds the local Unix socket/pipe synchronously without a context parameter.
		return err
	}
	select {
	case <-ctx.Done():
	case <-host.HandoffChan():
	}
	return nil
}

// publishOwnerIPC delegates to owneripc.StartServer, which binds the local OS socket/pipe
// without taking a request context.
func publishOwnerIPC(host *ownerRuntimeHost, peerValidator func(owneripc.Peer) error) error {
	return host.PublishIPC(peerValidator)
}

func runOwnerOnlyForeground(ctx context.Context, serviceDir string, stderr io.Writer) int {
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	err := runOwnerOnlyDaemon(ctx, ownerRuntimeConfig{
		serviceDir: serviceDir,
		logger:     logger,
	})
	if err != nil {
		if errors.Is(err, ownerauth.ErrLockHeld) {
			return daemonFailure(stderr, clikit.Configf("another owner daemon instance is already running"))
		}
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}

// freezeOwnerContextForTargetChange clears any mismatched owner link binding when
// setup replaces a registration with a different server, connector, or workspace so
// the old owner binding is never lent to a new target while preserving a valid
// active user root grant.
// Caller holds G and has already ensured any previous daemon released W and O;
// this acquires O non-blocking (G -> O, preserving G -> U -> W -> O), performs a
// final CAS verification against expectedSnap under O lock before any mutation,
// invokes beforeClear (e.g. to durably persist pending_binding_migration.json)
// BEFORE clearing the link binding, and never clears an unconfirmed new binding.
func freezeOwnerContextForTargetChange(
	ctx context.Context,
	serviceDir, oldServer, oldConnector, oldWorkspace, newServer, newConnector, newWorkspace string,
	expectedSnap *ownerBindingSnapshot,
	beforeClear func(frozenOwnerBinding) error,
) (frozenOwnerBinding, bool, error) {
	if !freezeTargetChanged(serviceDir, oldServer, oldConnector, oldWorkspace, newServer, newConnector, newWorkspace) {
		return frozenOwnerBinding{}, false, nil
	}
	stateExists, err := ownerStateFileExists(serviceDir)
	if err != nil {
		return frozenOwnerBinding{}, false, err
	}
	if !stateExists {
		if expectedSnap != nil && expectedSnap.hasState {
			return frozenOwnerBinding{}, false, errOwnerBindingDrift
		}
		return frozenOwnerBinding{}, false, nil
	}
	lock, err := ownerauth.AcquireOwnerInstanceLock(serviceDir)
	if err != nil {
		return frozenOwnerBinding{}, false, err
	}
	defer func() { _ = lock.Release() }()

	svc, err := ownerauth.NewService(ownerauth.Config{
		ServiceDir: serviceDir,
		Remote:     newNativeSessionRemoteClient(),
	})
	if err != nil {
		return frozenOwnerBinding{}, false, err
	}
	defer func() { _ = svc.Close() }()

	return clearFrozenOwnerBindingLocked(ctx, svc, expectedSnap, beforeClear)
}

func freezeTargetChanged(serviceDir, oldServer, oldConnector, oldWorkspace, newServer, newConnector, newWorkspace string) bool {
	if strings.TrimSpace(serviceDir) == "" {
		return false
	}
	return !sameNormalizedOrigin(oldServer, newServer) ||
		!sameNormalizedOrigin(oldConnector, newConnector) ||
		strings.TrimSpace(oldWorkspace) != strings.TrimSpace(newWorkspace)
}

func ownerStateFileExists(serviceDir string) (bool, error) {
	_, err := os.Lstat(ownerauth.StateFilePath(serviceDir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func clearFrozenOwnerBindingLocked(
	ctx context.Context,
	svc *ownerauth.Service,
	expectedSnap *ownerBindingSnapshot,
	beforeClear func(frozenOwnerBinding) error,
) (frozenOwnerBinding, bool, error) {
	curSnap, err := snapshotOwnerServiceState(ctx, svc)
	if err != nil {
		return frozenOwnerBinding{}, false, err
	}
	if expectedSnap != nil && curSnap != *expectedSnap {
		return frozenOwnerBinding{}, false, errOwnerBindingDrift
	}
	if !curSnap.hasBinding {
		return frozenOwnerBinding{}, false, nil
	}
	frozen := frozenOwnerBinding{
		WorkspaceID:   curSnap.binding.WorkspaceID,
		CredentialID:  curSnap.binding.CredentialID,
		LinkTenantID:  curSnap.binding.LinkTenantID,
		SessionID:     curSnap.sessionID,
		APIBase:       curSnap.binding.APIBase,
		ConnectorBase: curSnap.binding.ConnectorBase,
	}
	if beforeClear != nil {
		if cbErr := beforeClear(frozen); cbErr != nil {
			return frozenOwnerBinding{}, false, cbErr
		}
	}
	if clearErr := svc.ClearLinkBinding(); clearErr != nil &&
		!errors.Is(clearErr, owneripc.ErrSignedOut) &&
		!errors.Is(clearErr, owneripc.ErrExpired) &&
		!errors.Is(clearErr, owneripc.ErrRevoked) {
		return frozenOwnerBinding{}, false, clearErr
	}
	return frozen, true, nil
}

func snapshotOwnerServiceState(ctx context.Context, svc *ownerauth.Service) (ownerBindingSnapshot, error) {
	st, err := svc.Status(ctx, owneripc.StatusRequest{})
	if err != nil {
		return ownerBindingSnapshot{}, err
	}
	snap := ownerBindingSnapshot{
		hasState:          true,
		mode:              st.Mode,
		userID:            strings.TrimSpace(st.UserID),
		sessionID:         strings.TrimSpace(st.SessionID),
		teamID:            st.TeamID,
		contextGeneration: st.ContextGeneration,
		server:            strings.TrimSpace(st.Server),
		connector:         strings.TrimSpace(st.Connector),
	}
	if binding, hasBinding := svc.LinkBinding(); hasBinding {
		snap.hasBinding = true
		snap.binding = binding
	}
	return snap, nil
}

func sameNormalizedOrigin(a, b string) bool {
	na := strings.ToLower(strings.TrimRight(strings.TrimSpace(a), "/"))
	nb := strings.ToLower(strings.TrimRight(strings.TrimSpace(b), "/"))
	return na == nb
}

func canRunOwnerOnlyRegistration(serviceDir string) (bool, error) {
	r, ok, err := readSavedRegistration(serviceDir)
	if err != nil {
		return false, err
	}
	if ok && r.legacyNoFilesDisabled {
		return false, nil
	}
	return !ok || r.Workspace == "", nil
}

func ensureOwnerOnlyServiceDir() (string, error) {
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return "", err
	}
	if err := ensurePrivateBaseDir(serviceDir); err != nil {
		return "", err
	}
	return serviceDir, nil
}

func formatOwnerLockConflict(err error) error {
	if errors.Is(err, ownerauth.ErrLockHeld) {
		return clikit.Configf("owner daemon lock is already held by another instance")
	}
	return fmt.Errorf("acquire owner runtime: %w", err)
}

func (h *ownerRuntimeHost) workspaceStatus(ctx context.Context) (owneripc.WorkspaceStatusResponse, error) {
	if h == nil || h.svc == nil {
		return owneripc.WorkspaceStatusResponse{}, owneripc.ErrDaemonUnavailable
	}
	st, err := h.svc.Status(ctx, owneripc.StatusRequest{})
	if err != nil {
		return owneripc.WorkspaceStatusResponse{}, err
	}
	binding, hasBinding := h.svc.LinkBinding()

	h.mu.Lock()
	closed := h.closed
	regState := h.regState
	tenantID := h.regTenantID
	ownerScope := h.regOwnerScope
	linkState := h.linkState
	connGen := h.connGeneration
	ready := h.ready
	activeCredID := h.activeCredID
	localWS := h.localWorkspace
	h.mu.Unlock()

	if closed {
		return owneripc.WorkspaceStatusResponse{}, owneripc.ErrDaemonUnavailable
	}
	resp := buildBaseWorkspaceStatus(regState, tenantID, ownerScope, linkState, connGen, st, localWS)
	applyBoundWorkspaceStatus(&resp, st, binding, hasBinding, ready, activeCredID, connGen)
	h.applyPendingMigrationStatus(&resp, st)
	return resp, nil
}

func buildBaseWorkspaceStatus(
	regState, tenantID, ownerScope, linkState string,
	connGen int64,
	st owneripc.StatusResponse,
	localWS *owneripc.LocalWorkspaceInfo,
) owneripc.WorkspaceStatusResponse {
	rev := int64(math.MaxInt64)
	if st.Revision <= math.MaxInt64 {
		rev = int64(st.Revision)
	}
	resp := owneripc.WorkspaceStatusResponse{
		TenantID:             tenantID,
		OwnerScope:           ownerScope,
		RegistrationState:    regState,
		LinkState:            linkState,
		ConnectionGeneration: connGen,
		SessionID:            st.SessionID,
		Revision:             rev,
	}
	if localWS != nil {
		resp.WorkspaceID = strings.TrimSpace(localWS.WorkspaceID)
		resp.ServerOrigin = strings.TrimSpace(localWS.APIBase)
		resp.ConnectorOrigin = strings.TrimSpace(localWS.ConnectorBase)
	}
	return resp
}

func (h *ownerRuntimeHost) applyPendingMigrationStatus(resp *owneripc.WorkspaceStatusResponse, st owneripc.StatusResponse) {
	if resp.Bound || resp.WorkspaceID == "" || resp.ServerOrigin == "" {
		return
	}
	mig, hasMig, migErr := readPendingBindingMigration(h.serviceDir)
	if migErr != nil || !hasMig || !pendingMigrationMatchesStatus(mig, *resp, st) {
		return
	}
	resp.PendingReplaceWorkspaceID = mig.PreviousWorkspaceID
	resp.PendingReplaceCredentialID = mig.PreviousCredentialID
	resp.PendingReplaceLinkTenantID = mig.PreviousLinkTenantID
}

func pendingMigrationMatchesStatus(
	mig pendingBindingMigrationRecord,
	resp owneripc.WorkspaceStatusResponse,
	st owneripc.StatusResponse,
) bool {
	if mig.TargetWorkspaceID != resp.WorkspaceID ||
		!sameNormalizedOrigin(mig.TargetServerOrigin, resp.ServerOrigin) ||
		!sameNormalizedOrigin(mig.PreviousServerOrigin, resp.ServerOrigin) {
		return false
	}
	if mig.PreviousSessionID != "" && st.Mode == owneripc.ModeActive &&
		strings.TrimSpace(st.SessionID) != mig.PreviousSessionID {
		return false
	}
	return true
}

func handoffOwnerOnlyDaemon(ctx context.Context, serviceDir string) error {
	if strings.TrimSpace(serviceDir) == "" {
		return nil
	}
	rec, err := owneripc.ReadEndpointRecord(serviceDir)
	if err != nil {
		return nil
	}
	client, err := owneripc.NewClientForRecord(rec, owneripc.ClientConfig{
		ServiceDir:     serviceDir,
		RequestTimeout: 2 * time.Second,
	})
	if err != nil {
		return nil
	}
	ws, wsErr := client.WorkspaceStatus(ctx)
	if wsErr != nil || ws.RegistrationState != owneripc.RegistrationStateNone {
		return nil
	}
	if handoffErr := client.Handoff(ctx); handoffErr != nil && !errors.Is(handoffErr, owneripc.ErrDaemonUnavailable) {
		return handoffErr
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		lock, lockErr := ownerauth.AcquireOwnerInstanceLock(serviceDir)
		if lockErr == nil {
			_ = lock.Release()
			return nil
		}
		if !errors.Is(lockErr, ownerauth.ErrLockHeld) {
			return lockErr
		}
		select {
		case <-waitCtx.Done():
			return clikit.Configf("timed out waiting for owner-only daemon to release owner.lock")
		case <-tick.C:
		}
	}
}

func applyBoundWorkspaceStatus(
	resp *owneripc.WorkspaceStatusResponse,
	st owneripc.StatusResponse,
	binding ownerauth.LinkBinding,
	hasBinding bool,
	ready bool,
	activeCredID string,
	connGen int64,
) {
	if st.Mode != owneripc.ModeActive || st.LocalWorkspace == nil || !st.LocalWorkspace.Bound || !hasBinding {
		return
	}
	if binding.WorkspaceID != strings.TrimSpace(st.LocalWorkspace.WorkspaceID) ||
		binding.CredentialID != strings.TrimSpace(st.LocalWorkspace.CredentialID) {
		return
	}
	resp.Bound = true
	resp.CredentialID = binding.CredentialID
	resp.LinkTenantID = binding.LinkTenantID
	if resp.TenantID == "" {
		resp.TenantID = binding.LinkTenantID
	}
	if ready && activeCredID == binding.CredentialID && connGen > 0 {
		resp.Ready = true
	}
}

func (h *ownerRuntimeHost) markLinkStandby() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.linkState = owneripc.LinkStateStandby
	h.ready = false
	h.activeCredID = ""
	h.mu.Unlock()
}

func (h *ownerRuntimeHost) markLinkStopped() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.linkState = owneripc.LinkStateStopped
	h.ready = false
	h.activeCredID = ""
	h.mu.Unlock()
}

func (h *ownerRuntimeHost) beginLinkAttempt(credID string) int64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.connGeneration++
	gen := h.connGeneration
	h.activeCredID = strings.TrimSpace(credID)
	h.ready = false
	if gen > 1 {
		h.linkState = owneripc.LinkStateReconnecting
	} else {
		h.linkState = owneripc.LinkStateConnecting
	}
	return gen
}

func (h *ownerRuntimeHost) markLinkConnected(gen int64) {
	if h == nil || gen <= 0 {
		return
	}
	h.mu.Lock()
	if h.connGeneration == gen && (h.linkState == owneripc.LinkStateConnecting || h.linkState == owneripc.LinkStateReconnecting) {
		h.linkState = owneripc.LinkStateConnected
		h.ready = false
	}
	h.mu.Unlock()
}

func (h *ownerRuntimeHost) markLinkReady(gen int64, credID string) bool {
	if h == nil || gen <= 0 || credID == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connGeneration != gen || h.activeCredID != credID || h.linkState != owneripc.LinkStateConnected {
		return false
	}
	h.linkState = owneripc.LinkStateReady
	h.ready = true
	return true
}

func (h *ownerRuntimeHost) markLinkDisconnected(gen int64) {
	if h == nil || gen <= 0 {
		return
	}
	h.mu.Lock()
	if h.connGeneration == gen {
		h.ready = false
		if h.linkState != owneripc.LinkStateStandby && h.linkState != owneripc.LinkStateStopped {
			h.linkState = owneripc.LinkStateReconnecting
		}
	}
	h.mu.Unlock()
}

func (d *trackedLinkDialer) Identify(ctx context.Context) (upstream.Identity, error) {
	return d.inner.Identify(ctx)
}

func (d *trackedLinkDialer) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	gen := d.host.beginLinkAttempt(d.credentialID)
	d.inner.OnReady = func() {
		if d.host.markLinkReady(gen, d.credentialID) && d.extraOnReady != nil {
			d.extraOnReady()
		}
	}
	conn, err := d.inner.Dial(ctx, instanceID)
	if err != nil {
		d.host.markLinkDisconnected(gen)
		return nil, err
	}
	d.host.markLinkConnected(gen)
	if connCtx := conn.Context(); connCtx != nil {
		go func(done <-chan struct{}) {
			<-done
			d.host.markLinkDisconnected(gen)
		}(connCtx.Done())
	}
	return conn, nil
}

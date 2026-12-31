package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	ownerIPCShutdownTimeout = 3 * time.Second
	ownerTokenHeader        = "Authorization"
)

var errOwnerLinkAuthEnded = errors.New("ownerauth: link session logged out or revoked")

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

	mu         sync.Mutex
	started    bool
	closed     bool
	closeErr   error
	stopCh     chan struct{}
	stopClosed bool
	reloadCh   chan struct{}
	reloadGen  uint64
}

// ownerRuntimeConfig configures an ownerRuntimeHost instance.
type ownerRuntimeConfig struct {
	serviceDir     string
	instanceID     string
	defaultServer  string
	localWorkspace *owneripc.LocalWorkspaceInfo
	remote         ownerauth.RemoteClient
	logger         *slog.Logger
	clock          func() time.Time
	peerValidator  func(owneripc.Peer) error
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
	svc, err := ownerauth.NewService(ownerauth.Config{
		ServiceDir:             cfg.serviceDir,
		Remote:                 remote,
		DefaultServer:          cfg.defaultServer,
		Logger:                 cfg.logger,
		Clock:                  cfg.clock,
		LocalWorkspaceProvider: localProvider,
	})
	if err != nil {
		return nil, errors.Join(err, lock.Release())
	}
	host := &ownerRuntimeHost{
		serviceDir:     cfg.serviceDir,
		instanceID:     cfg.instanceID,
		localWorkspace: localWS,
		lock:           lock,
		svc:            svc,
		stopCh:         make(chan struct{}),
		reloadCh:       make(chan struct{}),
	}
	svc.AddLogoutHook(func(_ context.Context, _ ownerauth.LogoutEvent) {
		host.signalAuthStop()
	})
	svc.AddRevokedHook(func(_ context.Context, _ ownerauth.RevokedEvent) {
		host.signalAuthStop()
	})
	svc.AddLinkBindingHook(func(hookCtx context.Context, binding ownerauth.LinkBinding) {
		removeLocalStaticCredentialBestEffort(hookCtx, binding.ConnectorBase, binding.WorkspaceID, cfg.logger)
		host.notifyLinkBindingChanged()
	})
	return host, nil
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
		Handler:       h.svc,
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

func (h *ownerRuntimeHost) beginClose() (*owneripc.Server, *ownerauth.Service, *ownerauth.OwnerInstanceLock, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, nil, true, h.closeErr
	}
	h.closed = true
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
	if h.stopClosed {
		h.stopCh = make(chan struct{})
		h.stopClosed = false
	}
	h.reloadGen++
	close(h.reloadCh)
	h.reloadCh = make(chan struct{})
}

func removeLocalStaticCredentialBestEffort(ctx context.Context, origin, workspaceID string, logger *slog.Logger) {
	if origin == "" || workspaceID == "" {
		return
	}
	target, err := vault.NewTarget(origin, workspaceID)
	if err != nil {
		return
	}
	if rmErr := target.Remove(ctx); rmErr != nil && !errors.Is(rmErr, vault.ErrNotFound) && logger != nil {
		logger.WarnContext(ctx, "remove replaced static machine credential failed",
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
func runOwnerOnlyDaemon(ctx context.Context, cfg ownerRuntimeConfig) error {
	host, err := acquireOwnerRuntime(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = host.Close(ctx) }()
	if err := publishOwnerIPC(host, cfg.peerValidator); err != nil { //nolint:contextcheck // owneripc.StartServer binds the local Unix socket/pipe synchronously without a context parameter.
		return err
	}
	<-ctx.Done()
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
// the old owner grant is never lent to a new target.
// Caller holds G and has already ensured any previous daemon released W and O;
// this acquires O non-blocking (G -> O, preserving G -> U -> W -> O) and never
// revives a logout tombstone or modifies active sessions targeting the same server.
func freezeOwnerContextForTargetChange(serviceDir, oldServer, oldConnector, newServer, newConnector string) error {
	if strings.TrimSpace(serviceDir) == "" {
		return nil
	}
	targetChanged := !sameNormalizedOrigin(oldServer, newServer) || !sameNormalizedOrigin(oldConnector, newConnector)
	if !targetChanged {
		return nil
	}
	if _, err := os.Lstat(ownerauth.StateFilePath(serviceDir)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	lock, err := ownerauth.AcquireOwnerInstanceLock(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	svc, err := ownerauth.NewService(ownerauth.Config{
		ServiceDir: serviceDir,
		Remote:     newNativeSessionRemoteClient(),
	})
	if err != nil {
		return err
	}
	defer func() { _ = svc.Close() }()

	if _, hasBinding := svc.LinkBinding(); hasBinding {
		if clearErr := svc.ClearLinkBinding(); clearErr != nil &&
			!errors.Is(clearErr, owneripc.ErrSignedOut) &&
			!errors.Is(clearErr, owneripc.ErrExpired) &&
			!errors.Is(clearErr, owneripc.ErrRevoked) {
			return clearErr
		}
	}
	return nil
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

func newLinkClientForRun(cfg config, ownerHost *ownerRuntimeHost) (*connectrpc.Client, <-chan struct{}, bool) {
	if binding, ok := resolveOwnerLinkBinding(ownerHost, cfg.apiServer, cfg.server, cfg.workspaceID); ok {
		stopCh := ownerHost.AuthStopChan()
		return newOwnerLinkClient(cfg.server, ownerHost.Service(), binding.CredentialID, stopCh), stopCh, true
	}
	return newClient(cfg), nil, false
}

func validateOwnerLinkConfig(cfg config) bool {
	return cfg.savedRegistration && cfg.serviceDir != "" && !cfg.disableOwnerHost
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

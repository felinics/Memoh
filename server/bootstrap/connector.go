package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	"github.com/felinics/memoh/v2/server/clientconnector"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	acpLeaseProbeInterval  = 5 * time.Second
	acpLeaseProbeTimeout   = 3 * time.Second
	acpSessionCloseTimeout = 3 * time.Second
)

type (
	acpBridgeFunc func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error)

	leasedACPSession struct {
		streamCtx     context.Context
		ioCtx         context.Context
		cancelIO      context.CancelFunc
		base          sessionpub.ACPSession
		verify        func(context.Context) error
		verifyMu      sync.Mutex
		probeInterval time.Duration
		probeTimeout  time.Duration
		closeTimeout  time.Duration
		stopCh        chan struct{}
		stopOnce      sync.Once
		closeBaseOnce sync.Once
		closeErr      error
		errMu         sync.Mutex
		failErr       error
	}
)

func (ext Extension) validateRole(cfg APIConfig) error {
	if !ext.Role.Valid() {
		return fmt.Errorf("bootstrap: invalid host role %d", ext.Role)
	}
	if ext.WorkspaceForwarding != nil && !cfg.InternalRPC.Enabled {
		return errors.New("bootstrap: workspace forwarding requires the internal plane")
	}
	if ext.Role == app.RoleBusinessAPI && ext.WorkspaceForwarding != nil && ext.WorkspaceForwarding.Listener != nil {
		return errors.New("bootstrap: business API cannot own a forwarding listener")
	}
	if ext.Role == app.RoleClientConnector {
		return ext.WorkspaceOperationsServer.Validate(cfg.InternalRPC, cfg.IsDevEnv())
	}
	if ext.WorkspaceOperationsServer != (clientconnector.ServerConfig{}) {
		return errors.New("bootstrap: workspace operations server requires the client connector role")
	}
	return nil
}

func (a *Assembly) mountConnector(cfg APIConfig, listenerCfg clientconnector.ServerConfig, deps InfraDeps) error {
	if a.IAM == nil || !a.Workspace.NativeLinkReady() {
		return errors.New("bootstrap: client connector requires customer and native link resolvers")
	}
	// Keep the container for authorization, event topology and drain hooks.
	// Mounting the whole container would also expose business and overlay RPCs.
	a.Workspace.RegisterStreams(a.PublicRegistrar, a.PublicRouter)
	a.AgentSession.RegisterStreams(a.PublicRegistrar, a.PublicRouter)
	operations := a.Workspace.WorkspaceOperations(a.AgentSession)
	if operations == nil {
		return errors.New("bootstrap: connector has no workspace operations service")
	}
	clientconnector.Mount(
		a.InternalRegistrar,
		a.InternalRouter,
		operations,
		clientconnector.NewConnectIssuer(a.AgentSession, a.Workspace),
		clientconnector.WithACPBridge(acpBridgeFunc(a.openACP)),
	)
	if err := errors.Join(a.PublicRegistrar.ValidateAllAnnotated(), a.InternalRegistrar.ValidateAllAnnotated()); err != nil {
		return err
	}
	httpCfg := cfg.InternalRPC.HTTP
	httpCfg.GRPCReflectionEnabled = false
	handler := httpkit.InternalEdgeMiddleware(a.InternalRouter, deps.Logger)
	serverCfg := httpCfg
	serverCfg.MaxBodyBytes = 0
	wrapped := wrapConnectorHandler(handler, httpCfg.MaxBodyBytes)
	a.connectorServer = &httpkit.ManagedServer{
		Name:   "internal_rpc",
		Config: httpCfg,
		Server: httpkit.NewHTTPServer(serverCfg, wrapped, !listenerCfg.TLSEnabled()),
	}
	if !listenerCfg.TLSEnabled() {
		return nil
	}
	listener, err := listenerCfg.ListenTLS(httpCfg.Addr)
	if err != nil {
		return err
	}
	a.connectorServer.Listener = listener
	// Release a pre-bound socket even if startup fails before Serve takes it.
	a.Container.Add(closerFunc(func() error {
		if err := listener.Close(); !errors.Is(err, net.ErrClosed) {
			return err
		}
		return nil
	}))
	return nil
}

func (f acpBridgeFunc) OpenACP(ctx context.Context, req sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
	return f(ctx, req)
}

// Keep MaxBytesHandler and ReadTimeout intact for every route except exact HTTP/2 POST OpenACP,
// which enforces per-frame limits and clears its read deadline only after auth and init validation.
func wrapConnectorHandler(next http.Handler, maxBodyBytes int64) http.Handler {
	limited := next
	if maxBodyBytes > 0 {
		limited = http.MaxBytesHandler(next, maxBodyBytes)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.ProtoMajor >= 2 && r.URL.Path == operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure {
			rc := http.NewResponseController(w)
			ctx := clientconnector.WithOpenACPReadDeadline(r.Context(), rc.SetReadDeadline)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		limited.ServeHTTP(w, r)
	})
}

// Keep MaxBytesHandler intact for every unary holder route except exact HTTP/2
// POST ForwardACP, which enforces per-frame limits and clears stream deadlines
// only after mutual TLS, auth, and sealed init validation succeed.
func wrapForwardingHandler(next http.Handler, maxBodyBytes int64) http.Handler {
	limited := next
	if maxBodyBytes > 0 {
		limited = http.MaxBytesHandler(next, maxBodyBytes)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.ProtoMajor >= 2 && r.URL.Path == forwardingv1connect.HolderServiceForwardACPProcedure {
			next.ServeHTTP(w, r)
			return
		}
		limited.ServeHTTP(w, r)
	})
}

func (a *Assembly) openACP(ctx context.Context, target sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
	if a == nil || a.AgentSession == nil || a.Workspace == nil {
		return nil, apperr.New(apperr.KindPrecondition, "agentcore.workspace_operation_unavailable", "workspace operation result unavailable")
	}
	return resolveAndOpenACP(
		ctx,
		target,
		a.AgentSession.ResolveACP,
		a.Workspace.OpenACP,
		acpLeaseProbeInterval,
		acpLeaseProbeTimeout,
		acpSessionCloseTimeout,
	)
}

func resolveAndOpenACP(
	ctx context.Context,
	target sessionpub.ACPOpenRequest,
	resolve func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPOpenRequest, func(context.Context) error, error),
	open func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error),
	probeInterval, probeTimeout, closeTimeout time.Duration,
) (sessionpub.ACPSession, error) {
	if resolve == nil || open == nil {
		return nil, apperr.New(apperr.KindPrecondition, "agentcore.workspace_operation_unavailable", "workspace operation result unavailable")
	}
	// Pass only identity, fence, expected provider, and starting clocks to ResolveACP.
	sanitized := sessionpub.ACPOpenRequest{
		TenantID:            target.TenantID,
		SessionID:           target.SessionID,
		WorkspaceID:         target.WorkspaceID,
		WorkerFence:         target.WorkerFence,
		ExpectedProviderID:  target.ExpectedProviderID,
		ExpectedTurnClock:   target.ExpectedTurnClock,
		ExpectedRevertClock: target.ExpectedRevertClock,
	}
	intent, verify, err := resolve(ctx, sanitized)
	if err != nil {
		return nil, err
	}
	if verify == nil {
		return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace operation denied")
	}
	if preErr := verifyACPOnce(ctx, verify, probeTimeout); preErr != nil {
		return nil, preErr
	}
	base, err := open(ctx, intent)
	if err != nil {
		return nil, err
	}
	if base == nil {
		return nil, apperr.New(apperr.KindPrecondition, "agentcore.workspace_operation_unavailable", "workspace operation result unavailable")
	}
	if postErr := verifyACPOnce(ctx, verify, probeTimeout); postErr != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		_ = base.Close(closeCtx)
		cancel()
		return nil, postErr
	}
	return newLeasedACPSession(ctx, base, verify, probeInterval, probeTimeout, closeTimeout), nil
}

func verifyACPOnce(ctx context.Context, verify func(context.Context) error, timeout time.Duration) error {
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return verify(checkCtx)
}

func newLeasedACPSession(
	ctx context.Context,
	base sessionpub.ACPSession,
	verify func(context.Context) error,
	probeInterval, probeTimeout, closeTimeout time.Duration,
) *leasedACPSession {
	ioCtx, cancelIO := context.WithCancel(ctx)
	s := &leasedACPSession{
		streamCtx:     ctx,
		ioCtx:         ioCtx,
		cancelIO:      cancelIO,
		base:          base,
		verify:        verify,
		probeInterval: probeInterval,
		probeTimeout:  probeTimeout,
		closeTimeout:  closeTimeout,
		stopCh:        make(chan struct{}),
	}
	go s.probeLoop(ctx)
	return s
}

func (s *leasedACPSession) SendLine(ctx context.Context, line string) error {
	if err := s.checkLease(ctx); err != nil {
		_ = s.abort(ctx, err)
		return err
	}
	callCtx, release := s.bindCallContext(ctx)
	err := s.base.SendLine(callCtx, line)
	release()
	if s.stopped() {
		return s.err()
	}
	return err
}

func (s *leasedACPSession) RecvLine(ctx context.Context) (string, error) {
	if s.stopped() {
		return "", s.err()
	}
	callCtx, release := s.bindCallContext(ctx)
	line, err := s.base.RecvLine(callCtx)
	release()
	if s.stopped() {
		return "", s.err()
	}
	if err != nil && ctx.Err() != nil {
		return "", err
	}
	if leaseErr := s.checkLease(ctx); leaseErr != nil {
		_ = s.abort(ctx, leaseErr)
		return "", leaseErr
	}
	if err != nil {
		return "", err
	}
	return line, nil
}

func (s *leasedACPSession) Close(ctx context.Context) error {
	return s.abort(ctx, io.EOF)
}

func (s *leasedACPSession) probeLoop(streamCtx context.Context) {
	ticker := time.NewTicker(s.probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-streamCtx.Done():
			_ = s.abort(streamCtx, streamCtx.Err())
			return
		case <-ticker.C:
			probeCtx, cancel := context.WithTimeout(streamCtx, s.probeTimeout)
			err := s.checkLease(probeCtx)
			cancel()
			if err != nil {
				_ = s.abort(streamCtx, err)
				return
			}
		}
	}
}

func (s *leasedACPSession) abort(ctx context.Context, err error) error {
	s.setFailErr(err)
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.cancelIO()
	return s.closeBase(ctx)
}

func (s *leasedACPSession) closeBase(ctx context.Context) error {
	s.closeBaseOnce.Do(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.closeTimeout)
		defer cancel()
		s.closeErr = s.base.Close(closeCtx)
	})
	return s.closeErr
}

func (s *leasedACPSession) checkLease(ctx context.Context) error {
	if s.stopped() {
		return s.err()
	}
	checkCtx, cancel := context.WithTimeout(ctx, s.probeTimeout)
	defer cancel()
	s.verifyMu.Lock()
	err := s.verify(checkCtx)
	s.verifyMu.Unlock()
	if err != nil {
		return err
	}
	if s.stopped() {
		return s.err()
	}
	return nil
}

func (s *leasedACPSession) bindCallContext(ctx context.Context) (context.Context, func()) {
	if ctx == s.streamCtx {
		return s.ioCtx, func() {}
	}
	callCtx, cancel := context.WithCancel(s.ioCtx)
	stop := context.AfterFunc(ctx, cancel)
	return callCtx, func() {
		stop()
		cancel()
	}
}

func (s *leasedACPSession) stopped() bool {
	select {
	case <-s.stopCh:
		return true
	default:
		return false
	}
}

func (s *leasedACPSession) setFailErr(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	if s.failErr == nil {
		s.failErr = err
	}
	s.errMu.Unlock()
}

func (s *leasedACPSession) err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.failErr != nil {
		return s.failErr
	}
	return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace operation denied")
}

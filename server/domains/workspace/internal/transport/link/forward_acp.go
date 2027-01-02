package link

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"connectrpc.com/connect/v2"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	acpForwardOpenTimeout  = 20 * time.Second
	acpForwardMaxLifetime  = 2 * time.Minute
	acpForwardCloseTimeout = 3 * time.Second
	// Leave 64 KiB for protobuf/Connect framing inside the default 4 MiB ReadMaxBytes cap.
	acpForwardMaxLineBytes = (4 << 20) - (64 << 10)
	acpForwardMaxArgs      = 128
	acpForwardMaxEnv       = 128
	acpForwardMaxArgBytes  = 8192
	statusInvalidACP       = "invalid"
)

type (
	forwardACPReadDeadlineKey  struct{}
	forwardACPWriteDeadlineKey struct{}

	decodedACPInit struct {
		callID  uuid.UUID
		expires int64
		access  shared.ForwardAccess
		req     sessionpub.ACPOpenRequest
	}

	forwardedACPSession struct {
		stream      forwardACPClientStream
		cancel      context.CancelFunc
		sendMu      sync.Mutex
		lines       chan string
		closed      chan struct{}
		failOnce    sync.Once
		closeMu     sync.Mutex
		sendActive  bool
		closeWanted bool
		streamDone  bool
		closeErr    error
		errMu       sync.Mutex
		exitErr     error
	}

	forwardACPStream struct {
		ctx             context.Context
		sessCtx         context.Context
		cancelSess      context.CancelFunc
		stream          forwardingv1connect.HolderServiceForwardACPServerStream
		sess            sessionpub.ACPSession
		stopCancel      func() bool
		closeOnce       sync.Once
		expireReadOnce  sync.Once
		expireWriteOnce sync.Once
		inDone          chan struct{}
		inStarted       bool
		outCh           chan string
		inTerm          chan string
		outTerm         chan string
	}

	forwardACPClientStream interface {
		Send(*forwardingv1.ForwardACPRequest) error
		Receive() (*forwardingv1.ForwardACPResponse, error)
		Close() error
	}
)

// WithForwardACPDeadlines attaches per-stream read and write deadline setters
// backed by http.ResponseController. The holder clears the read deadline only
// after auth, sealed-init verification, and target checks succeed, and expires
// both deadlines on teardown so blocked I/O always unblocks.
func WithForwardACPDeadlines(ctx context.Context, setRead, setWrite func(time.Time) error) context.Context {
	if setRead != nil {
		ctx = context.WithValue(ctx, forwardACPReadDeadlineKey{}, setRead)
	}
	if setWrite != nil {
		ctx = context.WithValue(ctx, forwardACPWriteDeadlineKey{}, setWrite)
	}
	return ctx
}

// WrapForwardACPHandler attaches per-stream deadline controllers to exact
// HTTP/2 POST ForwardACP requests while passing all other holder routes through unchanged.
func WrapForwardACPHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.ProtoMajor >= 2 && r.URL.Path == forwardingv1connect.HolderServiceForwardACPProcedure {
			rc := http.NewResponseController(w)
			next.ServeHTTP(w, r.WithContext(WithForwardACPDeadlines(r.Context(), rc.SetReadDeadline, rc.SetWriteDeadline)))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func setForwardACPReadDeadline(ctx context.Context, t time.Time) error {
	if setRead, ok := ctx.Value(forwardACPReadDeadlineKey{}).(func(time.Time) error); ok && setRead != nil {
		return setRead(t)
	}
	return nil
}

func expireForwardACPReadDeadline(ctx context.Context) {
	if setRead, ok := ctx.Value(forwardACPReadDeadlineKey{}).(func(time.Time) error); ok && setRead != nil {
		_ = setRead(time.Unix(1, 0))
	}
}

func expireForwardACPWriteDeadline(ctx context.Context) {
	if setWrite, ok := ctx.Value(forwardACPWriteDeadlineKey{}).(func(time.Time) error); ok && setWrite != nil {
		_ = setWrite(time.Unix(1, 0))
	}
}

func validForwardedACPLine(line string) bool {
	return len(line) <= acpForwardMaxLineBytes &&
		utf8.ValidString(line) &&
		!strings.ContainsAny(line, "\r\n\x00")
}

func validACPInitSpec(req sessionpub.ACPOpenRequest) bool {
	if !req.SessionID.IsZero() || strings.TrimSpace(req.Command) == "" || len(req.Command) > acpForwardMaxArgBytes || strings.ContainsRune(req.Command, 0) {
		return false
	}
	if len(req.Directory) > acpForwardMaxArgBytes || strings.ContainsRune(req.Directory, 0) {
		return false
	}
	if len(req.Args) > acpForwardMaxArgs || len(req.Env) > acpForwardMaxEnv {
		return false
	}
	for _, a := range req.Args {
		if len(a) > acpForwardMaxArgBytes || strings.ContainsRune(a, 0) {
			return false
		}
	}
	for _, e := range req.Env {
		if len(e) > acpForwardMaxArgBytes || strings.ContainsRune(e, 0) {
			return false
		}
	}
	return true
}

func sealACPInit(
	keys *crypto.Keyring,
	callID uuid.UUID,
	expires int64,
	workspace public.WorkspaceID,
	route shared.Route,
	access shared.ForwardAccess,
	req sessionpub.ACPOpenRequest,
) (*forwardingv1.Sealed, error) {
	if keys == nil || callID == uuid.Nil() || access.Tenant == uuid.Nil() || !validACPInitSpec(req) {
		return nil, process.ErrCommandUnreadable
	}
	msg := &forwardingv1.ACPInit{
		ExpiresUnixMillis: expires,
		CallId:            callID.String(),
		TenantId:          access.Tenant.String(),
		Access:            encodeAccess(access.Principal, "", access.Revision, access.Scope),
		Directory:         req.Directory,
		Command:           req.Command,
		Args:              slices.Clone(req.Args),
		Env:               slices.Clone(req.Env),
	}
	return sealPayload(keys, msg, callBinding(workspace, route))
}

func openACPInit(keys *crypto.Keyring, sealed *forwardingv1.Sealed, workspace public.WorkspaceID, route shared.Route) (decodedACPInit, error) {
	var msg forwardingv1.ACPInit
	if err := openPayload(keys, sealed, callBinding(workspace, route), &msg); err != nil {
		return decodedACPInit{}, err
	}
	callID, callErr := uuid.Parse(msg.GetCallId())
	tenantID, tenantErr := uuid.Parse(msg.GetTenantId())
	access, accessErr := decodeAccess(msg.GetAccess())
	if callErr != nil || callID == uuid.Nil() || tenantErr != nil || tenantID == uuid.Nil() || accessErr != nil {
		return decodedACPInit{}, process.ErrCommandUnreadable
	}
	access.Tenant = tenantID
	req := sessionpub.ACPOpenRequest{
		TenantID:    tenantID,
		ActorID:     access.Scope.MemberID,
		WorkspaceID: workspace,
		Directory:   msg.GetDirectory(),
		Command:     msg.GetCommand(),
		Args:        slices.Clone(msg.GetArgs()),
		Env:         slices.Clone(msg.GetEnv()),
	}
	if !validACPInitSpec(req) {
		return decodedACPInit{}, process.ErrCommandUnreadable
	}
	return decodedACPInit{
		callID:  callID,
		expires: msg.GetExpiresUnixMillis(),
		access:  access,
		req:     req,
	}, nil
}

// OpenACP opens a sessionless ACP stdio bridge on the pinned remote holder over mTLS HTTP/2.
func (s Forwarder) OpenACP(
	ctx context.Context,
	route shared.Route,
	workspace public.WorkspaceID,
	access shared.ForwardAccess,
	req sessionpub.ACPOpenRequest,
) (sessionpub.ACPSession, error) {
	peer, sealed, err := s.prepareForwardACP(ctx, route, workspace, access, req)
	if err != nil {
		return nil, err
	}
	return openForwardedACPStream(ctx, peer, route, workspace, sealed)
}

func (s Forwarder) prepareForwardACP(
	ctx context.Context,
	route shared.Route,
	workspace public.WorkspaceID,
	access shared.ForwardAccess,
	req sessionpub.ACPOpenRequest,
) (forwardingv1connect.HolderServiceClient, *forwardingv1.Sealed, error) {
	if !route.ValidForward() || s.Keyring == nil || s.Base == nil || workspace.IsZero() || !validACPInitSpec(req) {
		return nil, nil, public.ErrWorkspaceOffline
	}
	peer := s.StreamPeers[route.Holder]
	if peer == nil || s.RouteCurrent == nil || !s.RouteCurrent(ctx, access.Tenant, workspace, route) {
		return nil, nil, public.ErrWorkspaceOffline
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	sealed, err := sealACPInit(s.Keyring, uuid.NewV7(), callDeadline(ctx, time.Now()).UnixMilli(), workspace, route, access, req)
	if err != nil {
		return nil, nil, public.ErrWorkspaceOffline
	}
	return peer, sealed, nil
}

func openForwardedACPStream(
	ctx context.Context,
	peer forwardingv1connect.HolderServiceClient,
	route shared.Route,
	workspace public.WorkspaceID,
	sealed *forwardingv1.Sealed,
) (sessionpub.ACPSession, error) {
	openCtx, cancelOpen := context.WithTimeout(ctx, acpForwardOpenTimeout)
	defer cancelOpen()

	streamCtx, cancelStream := context.WithTimeout(context.WithoutCancel(ctx), acpForwardMaxLifetime)
	stream, err := peer.ForwardACP(streamCtx)
	if err != nil {
		cancelStream()
		return nil, mapForwardACPRPCError(openCtx, err)
	}
	stopHandshake := context.AfterFunc(openCtx, cancelStream)
	abort := func(retErr error) (sessionpub.ACPSession, error) {
		stopHandshake()
		cancelStream()
		_ = stream.Close()
		return nil, retErr
	}
	if sendErr := stream.Send(&forwardingv1.ForwardACPRequest{
		Body: &forwardingv1.ForwardACPRequest_Open{
			Open: &forwardingv1.ForwardACPOpen{Target: encodeTarget(route, workspace), SealedInit: sealed},
		},
	}); sendErr != nil {
		return abort(mapForwardACPRPCError(openCtx, sendErr))
	}
	resp, recvErr := stream.Receive()
	stopHandshake()
	if recvErr != nil {
		return abort(mapForwardACPRPCError(openCtx, recvErr))
	}
	if readyErr := checkForwardACPReady(resp); readyErr != nil {
		return abort(readyErr)
	}
	sess := &forwardedACPSession{
		stream: stream,
		cancel: cancelStream,
		lines:  make(chan string),
		closed: make(chan struct{}),
	}
	go sess.readLoop(streamCtx)
	return sess, nil
}

func checkForwardACPReady(resp *forwardingv1.ForwardACPResponse) error {
	if len(resp.ProtoReflect().GetUnknown()) != 0 {
		return public.ErrWorkspaceOffline
	}
	switch body := resp.GetBody().(type) {
	case *forwardingv1.ForwardACPResponse_Ready:
		if !body.Ready {
			return public.ErrWorkspaceOffline
		}
		return nil
	case *forwardingv1.ForwardACPResponse_Failure:
		return mapForwardACPFailure(body.Failure)
	default:
		return public.ErrWorkspaceOffline
	}
}

func (s *forwardedACPSession) SendLine(ctx context.Context, line string) error {
	if !validForwardedACPLine(line) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid ACP line", "line", apperr.ViolationInvalidFormat, "ACP line must be valid single-line UTF-8")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isClosed() {
		return s.err()
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if err := s.beginSend(ctx); err != nil {
		return err
	}
	// Cancel I/O without closing the stream concurrently with Send.
	stopWatch := context.AfterFunc(ctx, func() {
		s.fail(ctx.Err())
		s.cancel()
	})
	sendErr := s.stream.Send(&forwardingv1.ForwardACPRequest{
		Body: &forwardingv1.ForwardACPRequest_Line{Line: line},
	})
	stopWatch()
	_ = s.closeStreamIfReady(true)
	if sendErr != nil {
		if ctx.Err() != nil {
			_ = s.abort(ctx.Err())
			return ctx.Err()
		}
		if s.isClosed() {
			return s.err()
		}
		_ = s.abort(sendErr)
		return sendErr
	}
	return nil
}

func (s *forwardedACPSession) RecvLine(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.isClosed() {
		return "", s.err()
	}
	select {
	case <-s.closed:
		return "", s.err()
	case line := <-s.lines:
		return line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *forwardedACPSession) Close(_ context.Context) error {
	// Cancel stream I/O immediately without waiting on sendMu or readLoop.
	return s.abort(io.EOF)
}

func (s *forwardedACPSession) readLoop(streamCtx context.Context) {
	for {
		resp, err := s.stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				_ = s.abort(io.EOF)
			} else {
				_ = s.abort(mapForwardACPRPCError(streamCtx, err))
			}
			return
		}
		if len(resp.ProtoReflect().GetUnknown()) != 0 {
			_ = s.abort(public.ErrWorkspaceOffline)
			return
		}
		switch body := resp.GetBody().(type) {
		case *forwardingv1.ForwardACPResponse_Line:
			if !validForwardedACPLine(body.Line) {
				_ = s.abort(apperr.FieldError(public.CodeInvalidInput, "invalid ACP line", "line", apperr.ViolationInvalidFormat, "ACP line must be valid single-line UTF-8"))
				return
			}
			select {
			case s.lines <- body.Line:
			case <-s.closed:
				return
			case <-streamCtx.Done():
				_ = s.abort(streamCtx.Err())
				return
			}
		case *forwardingv1.ForwardACPResponse_Failure:
			_ = s.abort(mapForwardACPFailure(body.Failure))
			return
		default:
			_ = s.abort(public.ErrWorkspaceOffline)
			return
		}
	}
}

func (s *forwardedACPSession) beginSend(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closeWanted || s.streamDone || s.isClosed() {
		return s.err()
	}
	s.sendActive = true
	return nil
}

func (s *forwardedACPSession) abort(err error) error {
	s.fail(err)
	s.cancel()
	return s.closeStreamIfReady(false)
}

func (s *forwardedACPSession) closeStreamIfReady(clearSend bool) error {
	s.closeMu.Lock()
	if clearSend {
		s.sendActive = false
	} else {
		s.closeWanted = true
	}
	canClose := s.closeWanted && !s.sendActive && !s.streamDone
	if canClose {
		s.streamDone = true
	}
	err := s.closeErr
	s.closeMu.Unlock()
	if canClose {
		err = s.stream.Close()
		s.closeMu.Lock()
		s.closeErr = err
		s.closeMu.Unlock()
	}
	return err
}

func (s *forwardedACPSession) fail(err error) {
	s.errMu.Lock()
	if s.exitErr == nil {
		s.exitErr = err
	}
	s.errMu.Unlock()
	s.failOnce.Do(func() {
		close(s.closed)
	})
}

func (s *forwardedACPSession) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *forwardedACPSession) err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.exitErr != nil {
		return s.exitErr
	}
	return io.EOF
}

// ForwardACP serves a relayed sessionless ACP stdio bridge on the workspace holder.
func (s HolderRPC) ForwardACP(ctx context.Context, stream forwardingv1connect.HolderServiceForwardACPServerStream) error {
	first, err := stream.Receive()
	if err != nil {
		return nil
	}
	c, init, openCtx, cancelOpen, failStatus := s.acceptForwardACP(ctx, first)
	if failStatus != "" {
		return sendForwardACPFailure(stream, failStatus)
	}
	if !time.Now().Before(time.UnixMilli(init.expires)) || openCtx.Err() != nil {
		cancelOpen()
		return sendForwardACPFailure(stream, statusOffline)
	}
	sess, openErr := s.openACPBridge(openCtx, c, init.req, ACPToolOptions{Access: init.access})
	cancelOpen()
	if openErr != nil {
		return sendForwardACPFailure(stream, classifyForwardACPError(openErr))
	}

	relay := newForwardACPStream(ctx, stream, sess)
	defer relay.cleanup(ctx)
	relay.run()
	return nil
}

func (s HolderRPC) acceptForwardACP(
	ctx context.Context,
	first *forwardingv1.ForwardACPRequest,
) (*serverConn, decodedACPInit, context.Context, context.CancelFunc, string) {
	open := first.GetOpen()
	if open == nil || len(first.ProtoReflect().GetUnknown()) != 0 {
		return nil, decodedACPInit{}, nil, nil, statusInvalidACP
	}
	route, workspace, valid := decodeTarget(open.GetTarget())
	if !valid || !s.acceptsACPRoute(route) {
		return nil, decodedACPInit{}, nil, nil, statusOffline
	}
	init, err := openACPInit(s.Receiver.Keyring, open.GetSealedInit(), workspace, route)
	if err != nil {
		return nil, decodedACPInit{}, nil, nil, statusOffline
	}
	expiresAt := time.UnixMilli(init.expires)
	if !time.Now().Before(expiresAt) {
		return nil, decodedACPInit{}, nil, nil, statusOffline
	}
	c, err := s.Receiver.connection(route, init.access.Tenant, workspace)
	if err != nil || !c.forwarded.take(init.callID, init.expires) {
		return nil, decodedACPInit{}, nil, nil, statusOffline
	}
	openCtx, cancelOpen := context.WithDeadline(ctx, expiresAt)
	current, found, routeErr := s.lookupACPRoute(openCtx, init.access.Tenant, workspace)
	if routeErr != nil || !found || current != route {
		cancelOpen()
		return nil, decodedACPInit{}, nil, nil, statusOffline
	}
	if _, checkErr := s.checkACPTarget(openCtx, init.access, shared.OperationTarget{Workspace: workspace, Route: route}); checkErr != nil {
		cancelOpen()
		return nil, decodedACPInit{}, nil, nil, statusForbidden
	}
	if !c.Capabilities().SupportsACP {
		cancelOpen()
		return nil, decodedACPInit{}, nil, nil, statusUnsupported
	}
	if dlErr := setForwardACPReadDeadline(ctx, time.Time{}); dlErr != nil {
		cancelOpen()
		return nil, decodedACPInit{}, nil, nil, statusOffline
	}
	return c, init, openCtx, cancelOpen, ""
}

func (s HolderRPC) acceptsACPRoute(r shared.Route) bool {
	if s.routeLookup != nil {
		return r.Holder == s.Receiver.Holder
	}
	return s.accepts(r)
}

func (s HolderRPC) lookupACPRoute(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Route, bool, error) {
	if s.routeLookup != nil {
		return s.routeLookup(ctx, tenant, workspace)
	}
	return s.Routes.Lookup(ctx, tenant, workspace)
}

func (s HolderRPC) checkACPTarget(ctx context.Context, access shared.ForwardAccess, target shared.OperationTarget) (domain.Execution, error) {
	if s.checkTarget != nil {
		return s.checkTarget(ctx, access, target)
	}
	return s.Receiver.Executions.CheckLinkTarget(ctx, access, target)
}

func (s HolderRPC) openACPBridge(ctx context.Context, c *serverConn, req sessionpub.ACPOpenRequest, opts ACPToolOptions) (sessionpub.ACPSession, error) {
	if s.openBridge != nil {
		return s.openBridge(ctx, c, req, opts)
	}
	return c.openACP(ctx, req, opts)
}

func newForwardACPStream(
	ctx context.Context,
	stream forwardingv1connect.HolderServiceForwardACPServerStream,
	sess sessionpub.ACPSession,
) *forwardACPStream {
	sessCtx, cancelSess := context.WithTimeout(ctx, acpForwardMaxLifetime)
	r := &forwardACPStream{
		ctx:        ctx,
		sessCtx:    sessCtx,
		cancelSess: cancelSess,
		stream:     stream,
		sess:       sess,
		inDone:     make(chan struct{}),
		outCh:      make(chan string),
		inTerm:     make(chan string, 1),
		outTerm:    make(chan string, 1),
	}
	r.stopCancel = context.AfterFunc(sessCtx, func() {
		// Forced cancellation/timeout: expire BOTH read and write deadlines first
		// so any blocked HTTP/2 Send or Receive unblocks independently of sess.Close.
		r.cancelIO(sessCtx, true)
	})
	return r
}

func (r *forwardACPStream) run() {
	if r.stream.Send(&forwardingv1.ForwardACPResponse{
		Body: &forwardingv1.ForwardACPResponse_Ready{Ready: true},
	}) != nil {
		return
	}
	r.inStarted = true
	go r.readLoop()
	go r.pipeOutput()

	var failStatus string
	for {
		select {
		case line := <-r.outCh:
			if r.stream.Send(&forwardingv1.ForwardACPResponse{
				Body: &forwardingv1.ForwardACPResponse_Line{Line: line},
			}) != nil {
				return
			}
		case failStatus = <-r.inTerm:
			if failStatus != "" {
				_ = sendForwardACPFailure(r.stream, failStatus)
			}
			return
		case failStatus = <-r.outTerm:
			if failStatus != "" {
				_ = sendForwardACPFailure(r.stream, failStatus)
			}
			return
		case <-r.sessCtx.Done():
			return
		}
	}
}

func (r *forwardACPStream) readLoop() {
	defer close(r.inDone)
	for {
		msg, err := r.stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) || r.sessCtx.Err() != nil {
				r.inTerm <- ""
			} else {
				r.inTerm <- statusOffline
			}
			return
		}
		if len(msg.ProtoReflect().GetUnknown()) != 0 {
			r.inTerm <- statusInvalidACP
			return
		}
		switch body := msg.GetBody().(type) {
		case *forwardingv1.ForwardACPRequest_Line:
			if !validForwardedACPLine(body.Line) {
				r.inTerm <- statusInvalidACP
				return
			}
			if sendErr := r.sess.SendLine(r.sessCtx, body.Line); sendErr != nil {
				if errors.Is(sendErr, io.EOF) || r.sessCtx.Err() != nil {
					r.inTerm <- ""
				} else {
					r.inTerm <- classifyForwardACPError(sendErr)
				}
				return
			}
		case *forwardingv1.ForwardACPRequest_Close:
			r.inTerm <- ""
			return
		default:
			// Reject duplicate Open and empty frames with explicit invalid status.
			r.inTerm <- statusInvalidACP
			return
		}
	}
}

func (r *forwardACPStream) pipeOutput() {
	for {
		line, err := r.sess.RecvLine(r.sessCtx)
		if err != nil {
			if errors.Is(err, io.EOF) || r.sessCtx.Err() != nil {
				r.outTerm <- ""
			} else {
				r.outTerm <- classifyForwardACPError(err)
			}
			return
		}
		if !validForwardedACPLine(line) {
			r.outTerm <- statusInvalidACP
			return
		}
		select {
		case r.outCh <- line:
		case <-r.sessCtx.Done():
			return
		}
	}
}

func (r *forwardACPStream) cancelIO(ctx context.Context, forceWriteReset bool) {
	// Always unblock pending reads BEFORE waiting on underlying session close.
	r.expireReadOnce.Do(func() {
		expireForwardACPReadDeadline(ctx)
	})
	if forceWriteReset {
		// Only expire the write deadline on forced cancellation/timeout; expiring it on
		// normal EOF resets the HTTP/2 stream before Connect flushes the final response frame.
		r.expireWriteOnce.Do(func() {
			expireForwardACPWriteDeadline(ctx)
		})
	}
	r.closeSession(ctx)
}

func (r *forwardACPStream) closeSession(ctx context.Context) {
	r.closeOnce.Do(func() {
		closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), acpForwardCloseTimeout)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = r.sess.Close(closeCtx)
		}()
		select {
		case <-done:
		case <-closeCtx.Done():
		}
		cancelClose()
	})
}

func (r *forwardACPStream) cleanup(ctx context.Context) {
	forced := r.sessCtx.Err() != nil
	if r.stopCancel != nil {
		r.stopCancel()
	}
	r.cancelSess()
	r.cancelIO(ctx, forced)
	if r.inStarted {
		timer := time.NewTimer(acpForwardCloseTimeout)
		defer timer.Stop()
		select {
		case <-r.inDone:
		case <-timer.C:
		}
	}
}

func sendForwardACPFailure(stream forwardingv1connect.HolderServiceForwardACPServerStream, status string) error {
	_ = stream.Send(&forwardingv1.ForwardACPResponse{
		Body: &forwardingv1.ForwardACPResponse_Failure{Failure: status},
	})
	return nil
}

func classifyForwardACPError(err error) string {
	switch {
	case errors.Is(err, public.ErrUnsupported):
		return statusUnsupported
	case errors.Is(err, public.ErrWorkspaceOffline):
		return statusOffline
	default:
		if ae, ok := errors.AsType[*apperr.Error](err); ok {
			if ae.Kind == apperr.KindPermissionDenied {
				return statusForbidden
			}
			if ae.Kind == apperr.KindInvalidInput {
				return statusInvalidACP
			}
		}
		return statusOffline
	}
}

func mapForwardACPFailure(status string) error {
	switch status {
	case statusUnsupported:
		return public.ErrUnsupported
	case statusForbidden:
		return shared.Forbidden()
	case statusInvalidACP:
		return apperr.FieldError(public.CodeInvalidInput, "invalid ACP frame", "frame", apperr.ViolationInvalidFormat, "invalid forwarded ACP frame")
	default:
		return public.ErrWorkspaceOffline
	}
}

func mapForwardACPRPCError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if rpcErr, ok := errors.AsType[*connect.Error](err); ok && rpcErr.Code() == connect.CodePermissionDenied {
		return shared.Forbidden()
	}
	return public.ErrWorkspaceOffline
}

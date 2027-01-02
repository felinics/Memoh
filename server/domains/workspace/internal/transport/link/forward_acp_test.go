package link

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type echoACPSession struct {
	ch     chan string
	closed chan struct{}
	closeN atomic.Int32
	once   sync.Once
	onSend func(context.Context, string) error
}

type blockingForwardACPClientStream struct {
	sendEntered chan struct{}
	release     chan struct{}
	closed      atomic.Bool
}

type wedgedSendLinkPeer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	connect.ServerStream
	serve       func(linkv1connect.LinkServiceConnectServerStream)
	sendEntered chan struct{}
	release     chan struct{}
}

func (*wedgedSendLinkPeer) Receive(any) error { return io.EOF }

func (p *wedgedSendLinkPeer) Connect(_ context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	if p.serve != nil {
		p.serve(stream)
	}
	return nil
}

func (p *wedgedSendLinkPeer) Send(any) error {
	select {
	case <-p.sendEntered:
	default:
		close(p.sendEntered)
	}
	<-p.release
	return errors.New("wedged link closed")
}

func (*blockingForwardACPClientStream) Receive() (*forwardingv1.ForwardACPResponse, error) {
	return nil, io.EOF
}

func (b *blockingForwardACPClientStream) Send(*forwardingv1.ForwardACPRequest) error {
	close(b.sendEntered)
	<-b.release
	return context.Canceled
}

func (b *blockingForwardACPClientStream) Close() error {
	b.closed.Store(true)
	return nil
}

func (e *echoACPSession) SendLine(ctx context.Context, line string) error {
	if e.onSend != nil {
		return e.onSend(ctx, line)
	}
	select {
	case <-e.closed:
		return io.EOF
	case e.ch <- `{"echo":` + line + `}`:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *echoACPSession) RecvLine(ctx context.Context) (string, error) {
	select {
	case line := <-e.ch:
		return line, nil
	default:
	}
	select {
	case line := <-e.ch:
		return line, nil
	case <-e.closed:
		select {
		case line := <-e.ch:
			return line, nil
		default:
			return "", io.EOF
		}
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (e *echoACPSession) Close(_ context.Context) error {
	e.once.Do(func() {
		e.closeN.Add(1)
		close(e.closed)
	})
	return nil
}

func TestForwardACPSealingAndErrorClassification(t *testing.T) {
	t.Parallel()
	rawKey := make([]byte, 32)
	if _, err := rand.Read(rawKey); err != nil {
		t.Fatal(err)
	}
	kr, err := crypto.NewKeyring("k1", rawKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	wsID := public.NewWorkspaceID()
	route := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2}
	access := shared.ForwardAccess{
		Tenant:    tenantID,
		Principal: memberID,
		Revision:  3,
		Scope:     domain.Caller{MemberID: memberID, Session: true},
	}
	req := sessionpub.ACPOpenRequest{
		TenantID:    tenantID,
		ActorID:     memberID,
		WorkspaceID: wsID,
		Directory:   ".",
		Command:     "/bin/sh",
		Args:        []string{"-c", "echo hi"},
	}
	callID := uuid.NewV7()
	expires := time.Now().Add(time.Minute).UnixMilli()

	sealed, err := sealACPInit(kr, callID, expires, wsID, route, access, req)
	if err != nil {
		t.Fatalf("sealACPInit: %v", err)
	}
	decoded, err := openACPInit(kr, sealed, wsID, route)
	if err != nil {
		t.Fatalf("openACPInit: %v", err)
	}
	if decoded.callID != callID || decoded.expires != expires || decoded.access.Tenant != tenantID || decoded.access.Scope.MemberID != memberID || decoded.req.Command != "/bin/sh" {
		t.Fatalf("unexpected decoded ACPInit: %+v", decoded)
	}

	// Tampered workspace or route binding must fail decryption.
	if _, err := openACPInit(kr, sealed, public.NewWorkspaceID(), route); err == nil {
		t.Fatal("openACPInit accepted mismatched workspace binding")
	}
	otherRoute := route
	otherRoute.Epoch++
	if _, err := openACPInit(kr, sealed, wsID, otherRoute); err == nil {
		t.Fatal("openACPInit accepted mismatched route epoch")
	}

	// Non-zero SessionID must never be sealed for HolderService.ForwardACP.
	withSession := req
	withSession.SessionID = sessionpub.NewSessionID()
	if _, err := sealACPInit(kr, callID, expires, wsID, route, access, withSession); err == nil {
		t.Fatal("sealACPInit allowed non-zero SessionID")
	}

	// Failure classification mapping invariants.
	if got := mapForwardACPFailure(statusUnsupported); !errors.Is(got, public.ErrUnsupported) {
		t.Fatalf("mapForwardACPFailure(unsupported) = %v, want ErrUnsupported", got)
	}
	if got := mapForwardACPFailure(statusForbidden); true {
		if ae, ok := errors.AsType[*apperr.Error](got); !ok || ae.Kind != apperr.KindPermissionDenied {
			t.Fatalf("mapForwardACPFailure(forbidden) = %v, want Forbidden", got)
		}
	}
	if got := mapForwardACPFailure(statusInvalidACP); true {
		if ae, ok := errors.AsType[*apperr.Error](got); !ok || ae.Kind != apperr.KindInvalidInput {
			t.Fatalf("mapForwardACPFailure(invalid) = %v, want InvalidInput", got)
		}
	}
	if got := mapForwardACPFailure(statusOffline); !errors.Is(got, public.ErrWorkspaceOffline) {
		t.Fatalf("mapForwardACPFailure(offline) = %v, want ErrWorkspaceOffline", got)
	}
}

// TestProductionHolderRPCForwardACPMTLSH2AndSecurityInvariants mounts the actual
// production HolderRPC.ForwardACP behind pinned mTLS HTTP/2 and verifies:
//   - happy-path round-trip and clean teardown (sess.Close invoked)
//   - sealed-init replay rejection (forwarded.take)
//   - expired sealed-init rejection on the holder
//   - holder-side stale route rejection (bypassing client RouteCurrent)
//   - SupportsACP=false rejection with ErrUnsupported
//   - duplicate Open & invalid frame rejection with explicit invalid failure (not silent EOF)
//   - bounded Close & SendLine cancellation under backpressure
func TestProductionHolderRPCForwardACPMTLSH2AndSecurityInvariants(t *testing.T) {
	t.Parallel()
	rawKey := make([]byte, 32)
	if _, err := rand.Read(rawKey); err != nil {
		t.Fatal(err)
	}
	kr, err := crypto.NewKeyring("k1", rawKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	secret := config.NewSecret(rand.Text() + rand.Text())

	holderTCP, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	holderCfg := nodeFixture(t, 0)
	holderCfg.Listener = holderTCP
	clientCfg := nodeFixture(t, 0)
	clientCfg.Listener = nil
	holderCfg.ClientPins = map[uuid.UUID][]byte{clientCfg.Node: clientCfg.Identity.Certificate[0]}
	clientCfg.Peers = map[uuid.UUID]spi.ForwardPeer{
		holderCfg.Node: {
			Address:     netip.MustParseAddrPort(holderTCP.Addr().String()),
			Certificate: holderCfg.Identity.Certificate[0],
		},
	}

	holderNodes, err := NewNodes(holderCfg, secret)
	if err != nil {
		t.Fatalf("NewNodes: %v", err)
	}
	clientNodes, err := NewClientNodes(clientCfg, secret)
	if err != nil {
		t.Fatalf("NewClientNodes: %v", err)
	}
	t.Cleanup(clientNodes.CloseIdleConnections)

	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	wsID := public.NewWorkspaceID()
	credID := domain.NewCredentialID()
	route := shared.Route{Holder: holderCfg.Node, Credential: credID, Start: 1, Epoch: 1}

	peer := &linkPeer{responses: make(chan *linkv1.ConnectResponse, 16)}
	var conn *serverConn
	sharedBase := &shared.Base{}
	svc := NewService(connection.New(sharedBase, nil), nil, nil, Timing{})
	peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		conn = newServerConn(stream, svc, tenantID, credID)
		conn.caps = connections.Capabilities{SupportsACP: true}
		conn.authorize = func(context.Context, *operation, bool) error { return nil }
		svc.registry.Track(conn.entry)
		svc.registry.Assign(conn.entry, wsID, connection.Assignment{StartSequence: 1, Epoch: 1})
		if !svc.registry.Adopt(conn.entry) {
			t.Fatal("could not adopt test connection")
		}
	}
	linkRPC := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(linkRPC, peer)
	if callErr := linkRPC.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); callErr != nil {
		t.Fatalf("connect test peer: %v", callErr)
	}
	t.Cleanup(func() {
		conn.silence.Stop()
		conn.Close(connections.CloseUnspecified)
		svc.registry.Remove(conn.entry)
		close(peer.responses)
	})

	var activeRouteMu sync.Mutex
	activeRoute := route
	var lastSessMu sync.Mutex
	var lastSess *echoACPSession
	var openCount atomic.Int32
	var nextOnSendMu sync.Mutex
	var nextOnSend func(*echoACPSession, context.Context, string)

	// Mount PRODUCTION HolderRPC directly behind Nodes.Authenticated + WrapForwardACPHandler.
	holderRPC := HolderRPC{
		Nodes: holderNodes,
		Receiver: HolderReceiver{
			Keyring:    kr,
			Holder:     holderCfg.Node,
			Daemon:     daemon.NewClient(svc.registry),
			Executions: &process.Service{Base: sharedBase},
		},
		routeLookup: func(_ context.Context, tID uuid.UUID, w public.WorkspaceID) (shared.Route, bool, error) {
			activeRouteMu.Lock()
			cur := activeRoute
			activeRouteMu.Unlock()
			if tID == tenantID && w == wsID {
				return cur, true, nil
			}
			return shared.Route{}, false, nil
		},
		checkTarget: func(_ context.Context, access shared.ForwardAccess, target shared.OperationTarget) (domain.Execution, error) {
			if access.Tenant != tenantID || target.Workspace != wsID {
				return domain.Execution{}, shared.Forbidden()
			}
			return domain.Execution{}, nil
		},
		openBridge: func(_ context.Context, _ *serverConn, _ sessionpub.ACPOpenRequest, _ ACPToolOptions) (sessionpub.ACPSession, error) {
			openCount.Add(1)
			s := &echoACPSession{ch: make(chan string, 8), closed: make(chan struct{})}
			nextOnSendMu.Lock()
			hook := nextOnSend
			nextOnSend = nil
			nextOnSendMu.Unlock()
			if hook != nil {
				s.onSend = func(ctx context.Context, line string) error {
					hook(s, ctx, line)
					return nil
				}
			}
			lastSessMu.Lock()
			lastSess = s
			lastSessMu.Unlock()
			return s, nil
		},
	}

	mux := http.NewServeMux()
	connectSrv := connect.NewServer()
	forwardingv1connect.RegisterHolderServiceHandler(connectSrv, holderRPC)
	connecthttp.Mount(mux, connectSrv)
	srv := httpkit.NewHTTPServer(httpkit.DefaultServerConfig("127.0.0.1:0"), holderNodes.Authenticated(WrapForwardACPHandler(mux)), false)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	srv.Protocols = &protocols
	done := make(chan error, 1)
	go func() { done <- srv.Serve(holderNodes.Listener) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if serveErr := <-done; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			t.Errorf("serve: %v", serveErr)
		}
	})

	fwd := Forwarder{
		Base:    &shared.Base{},
		Keyring: kr,
		RouteCurrent: func(_ context.Context, tID uuid.UUID, w public.WorkspaceID, r shared.Route) bool {
			return tID == tenantID && w == wsID && r == route
		},
		Peers:       clientNodes.Clients,
		StreamPeers: clientNodes.StreamClients,
	}
	access := shared.ForwardAccess{
		Tenant:    tenantID,
		Principal: memberID,
		Revision:  1,
		Scope:     domain.Caller{MemberID: memberID, Session: true},
	}
	openReq := sessionpub.ACPOpenRequest{
		TenantID:    tenantID,
		ActorID:     memberID,
		WorkspaceID: wsID,
		Directory:   ".",
		Command:     "/bin/sh",
		Args:        []string{"-c", "true"},
	}
	streamPeer := clientNodes.StreamClients[holderCfg.Node]

	// 1. Happy path round-trip & clean Close tears down holder session.
	sess, err := fwd.OpenACP(t.Context(), route, wsID, access, openReq)
	if err != nil {
		t.Fatalf("Forwarder.OpenACP: %v", err)
	}
	if sendErr := sess.SendLine(t.Context(), `{"id":1}`); sendErr != nil {
		t.Fatalf("SendLine: %v", sendErr)
	}
	got, err := sess.RecvLine(t.Context())
	if err != nil || got != `{"echo":{"id":1}}` {
		t.Fatalf("RecvLine = (%q, %v), want echo", got, err)
	}
	if closeErr := sess.Close(t.Context()); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lastSessMu.Lock()
		closed := lastSess != nil && lastSess.closeN.Load() == 1
		lastSessMu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	lastSessMu.Lock()
	if lastSess == nil || lastSess.closeN.Load() != 1 {
		lastSessMu.Unlock()
		t.Fatal("holder did not close underlying ACPSession after client Close")
	}
	lastSessMu.Unlock()

	// 2. Sealed-init replay must be rejected by production HolderRPC.ForwardACP.
	replayCallID := uuid.NewV7()
	replaySealed, err := sealACPInit(kr, replayCallID, time.Now().Add(10*time.Second).UnixMilli(), wsID, route, access, openReq)
	if err != nil {
		t.Fatalf("seal replay: %v", err)
	}
	firstReplaySess, err := openForwardedACPStream(t.Context(), streamPeer, route, wsID, replaySealed)
	if err != nil {
		t.Fatalf("first open with sealed init failed: %v", err)
	}
	_ = firstReplaySess.Close(t.Context())
	beforeReplayOpens := openCount.Load()
	if _, replayErr := openForwardedACPStream(t.Context(), streamPeer, route, wsID, replaySealed); !errors.Is(replayErr, public.ErrWorkspaceOffline) {
		t.Fatalf("replayed sealed ACPInit = %v, want ErrWorkspaceOffline", replayErr)
	}
	if openCount.Load() != beforeReplayOpens {
		t.Fatal("replayed sealed ACPInit invoked openBridge")
	}

	// 3. Expired sealed-init must be rejected by production HolderRPC.ForwardACP without opening a bridge.
	expiredSealed, err := sealACPInit(kr, uuid.NewV7(), time.Now().Add(-time.Second).UnixMilli(), wsID, route, access, openReq)
	if err != nil {
		t.Fatalf("seal expired: %v", err)
	}
	beforeExpiredOpens := openCount.Load()
	if _, expErr := openForwardedACPStream(t.Context(), streamPeer, route, wsID, expiredSealed); !errors.Is(expErr, public.ErrWorkspaceOffline) {
		t.Fatalf("expired sealed ACPInit = %v, want ErrWorkspaceOffline", expErr)
	}
	if openCount.Load() != beforeExpiredOpens {
		t.Fatal("expired sealed ACPInit invoked openBridge")
	}

	// 4. Duplicate Open frame on live stream must produce explicit InvalidInput failure (not silent EOF).
	dupSealed, err := sealACPInit(kr, uuid.NewV7(), time.Now().Add(10*time.Second).UnixMilli(), wsID, route, access, openReq)
	if err != nil {
		t.Fatalf("seal dup: %v", err)
	}
	rawStream, err := streamPeer.ForwardACP(t.Context())
	if err != nil {
		t.Fatalf("raw ForwardACP: %v", err)
	}
	openFrame := &forwardingv1.ForwardACPRequest{
		Body: &forwardingv1.ForwardACPRequest_Open{Open: &forwardingv1.ForwardACPOpen{Target: encodeTarget(route, wsID), SealedInit: dupSealed}},
	}
	if sendErr := rawStream.Send(openFrame); sendErr != nil {
		t.Fatalf("send open: %v", sendErr)
	}
	readyResp, err := rawStream.Receive()
	if err != nil || !readyResp.GetReady() {
		t.Fatalf("ready = (%v, %v), want ready=true", readyResp, err)
	}
	if sendErr := rawStream.Send(openFrame); sendErr != nil {
		t.Fatalf("send duplicate open: %v", sendErr)
	}
	dupResp, err := rawStream.Receive()
	if err != nil || dupResp.GetFailure() != statusInvalidACP {
		t.Fatalf("duplicate open reply = (%v, %v), want failure=%q", dupResp, err, statusInvalidACP)
	}
	_ = rawStream.Close()

	// 5. Holder-side route mismatch (bypassing client RouteCurrent) must fail closed on the holder.
	activeRouteMu.Lock()
	activeRoute = shared.Route{Holder: holderCfg.Node, Credential: credID, Start: 1, Epoch: 2}
	activeRouteMu.Unlock()
	staleHolderSealed, err := sealACPInit(kr, uuid.NewV7(), time.Now().Add(10*time.Second).UnixMilli(), wsID, route, access, openReq)
	if err != nil {
		t.Fatalf("seal stale holder: %v", err)
	}
	beforeStaleOpens := openCount.Load()
	if _, staleErr := openForwardedACPStream(t.Context(), streamPeer, route, wsID, staleHolderSealed); !errors.Is(staleErr, public.ErrWorkspaceOffline) {
		t.Fatalf("holder stale route = %v, want ErrWorkspaceOffline", staleErr)
	}
	if openCount.Load() != beforeStaleOpens {
		t.Fatal("holder stale route invoked openBridge")
	}
	activeRouteMu.Lock()
	activeRoute = route
	activeRouteMu.Unlock()

	// 6. SupportsACP == false must fail closed with ErrUnsupported.
	conn.capsMu.Lock()
	conn.caps.SupportsACP = false
	conn.capsMu.Unlock()
	if _, unsupErr := fwd.OpenACP(t.Context(), route, wsID, access, openReq); !errors.Is(unsupErr, public.ErrUnsupported) {
		t.Fatalf("SupportsACP=false OpenACP = %v, want ErrUnsupported", unsupErr)
	}

	// 7. Oversize line rejected symmetrically (> 4 MiB).
	if validForwardedACPLine(strings.Repeat("a", acpForwardMaxLineBytes+1)) {
		t.Fatal("validForwardedACPLine accepted line exceeding acpForwardMaxLineBytes")
	}

	// Re-enable ACP for boundary & remote-EOF tests.
	conn.capsMu.Lock()
	conn.caps.SupportsACP = true
	conn.capsMu.Unlock()

	// 8. P2-2: Exact acpForwardMaxLineBytes boundary line traverses real mTLS HTTP/2 RPC without hitting ReadMaxBytes.
	nextOnSendMu.Lock()
	nextOnSend = func(s *echoACPSession, _ context.Context, line string) {
		s.ch <- line
	}
	nextOnSendMu.Unlock()
	boundarySess, err := fwd.OpenACP(t.Context(), route, wsID, access, openReq)
	if err != nil {
		t.Fatalf("OpenACP(boundary): %v", err)
	}
	maxLine := `{"p":"` + strings.Repeat("b", acpForwardMaxLineBytes-8) + `"}`
	if len(maxLine) != acpForwardMaxLineBytes {
		t.Fatalf("maxLine len = %d, want %d", len(maxLine), acpForwardMaxLineBytes)
	}
	if sendErr := boundarySess.SendLine(t.Context(), maxLine); sendErr != nil {
		t.Fatalf("SendLine(exact maxLine): %v", sendErr)
	}
	gotMax, recvMaxErr := boundarySess.RecvLine(t.Context())
	if recvMaxErr != nil || gotMax != maxLine {
		t.Fatalf("RecvLine(exact maxLine) len=%d err=%v, want exact round-trip", len(gotMax), recvMaxErr)
	}
	_ = boundarySess.Close(t.Context())

	// 9. P2-1: Normal remote EOF must arrive as exact io.EOF (not HTTP/2 stream reset / ErrWorkspaceOffline).
	nextOnSendMu.Lock()
	nextOnSend = func(s *echoACPSession, ctx context.Context, line string) {
		s.ch <- `{"final":` + line + `}`
		_ = s.Close(ctx)
	}
	nextOnSendMu.Unlock()
	eofSess, err := fwd.OpenACP(t.Context(), route, wsID, access, openReq)
	if err != nil {
		t.Fatalf("OpenACP(remote EOF): %v", err)
	}
	if sendErr := eofSess.SendLine(t.Context(), `1`); sendErr != nil {
		t.Fatalf("SendLine(remote EOF): %v", sendErr)
	}
	gotFinal, err := eofSess.RecvLine(t.Context())
	if err != nil || gotFinal != `{"final":1}` {
		t.Fatalf("RecvLine before EOF = (%q, %v), want final line", gotFinal, err)
	}
	if _, eofErr := eofSess.RecvLine(t.Context()); !errors.Is(eofErr, io.EOF) {
		t.Fatalf("RecvLine after normal remote exit = %v, want io.EOF (must not reset HTTP/2 stream)", eofErr)
	}
	_ = eofSess.Close(t.Context())
}

// TestOpenACPCanceledBeforeAckSendsClose verifies P1-1: when AcpOpen has been
// written to the live link stream and the caller cancels before AcpAck arrives,
// serverConn.openACP emits a bounded AcpClose frame so the daemon kills any
// subprocess it may have started.
func TestOpenACPCanceledBeforeAckSendsClose(t *testing.T) {
	t.Parallel()
	peer := &linkPeer{responses: make(chan *linkv1.ConnectResponse, 8)}
	var conn *serverConn
	svc := NewService(nil, nil, nil, Timing{})
	tenantID := uuid.NewV7()
	wsID := public.NewWorkspaceID()
	credID := domain.NewCredentialID()
	peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		conn = newServerConn(stream, svc, tenantID, credID)
		conn.caps = connections.Capabilities{SupportsACP: true}
		conn.authorize = func(context.Context, *operation, bool) error { return nil }
		conn.acpAccessCheck = func(context.Context, shared.ForwardAccess) error { return nil }
		svc.registry.Track(conn.entry)
		svc.registry.Assign(conn.entry, wsID, connection.Assignment{StartSequence: 1, Epoch: 1})
		if !svc.registry.Adopt(conn.entry) {
			t.Fatal("could not adopt test connection")
		}
	}
	linkRPC := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(linkRPC, peer)
	if callErr := linkRPC.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); callErr != nil {
		t.Fatalf("connect test peer: %v", callErr)
	}
	t.Cleanup(func() {
		conn.silence.Stop()
		conn.Close(connections.CloseUnspecified)
		svc.registry.Remove(conn.entry)
		close(peer.responses)
	})

	// Use a short-lived context so sendACPRequestTracked writes AcpOpen, then times out waiting for AcpAck.
	openCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	_, err := conn.openACP(openCtx, sessionpub.ACPOpenRequest{
		TenantID:    tenantID,
		ActorID:     uuid.NewV7(),
		WorkspaceID: wsID,
		Command:     "/bin/sh",
	}, ACPToolOptions{
		Access: shared.ForwardAccess{
			Tenant:    tenantID,
			Principal: uuid.NewV7(),
			Scope:     domain.Caller{MemberID: uuid.NewV7(), Session: true},
		},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("openACP err = %v, want context.DeadlineExceeded", err)
	}
	first := <-peer.responses
	second := <-peer.responses
	if first.GetAcpRequest().GetOpen() == nil {
		t.Fatalf("first link frame = %v, want AcpOpen", first)
	}
	if second.GetAcpRequest().GetClose() == nil || second.GetAcpRequest().GetBridgeId() != first.GetAcpRequest().GetBridgeId() {
		t.Fatalf("second link frame = %v, want AcpClose for bridge %q", second, first.GetAcpRequest().GetBridgeId())
	}
}

// TestForwardedACPSessionBackpressureCancelAndClose verifies P1-4: Close never
// blocks on sendMu while SendLine is stuck in HTTP/2 backpressure, and canceling
// SendLine's context immediately triggers underlying stream cancellation.
func TestForwardedACPSessionBackpressureCancelAndClose(t *testing.T) {
	t.Parallel()
	streamCtx, cancelStream := context.WithCancel(t.Context())
	st := &blockingForwardACPClientStream{
		sendEntered: make(chan struct{}),
		release:     make(chan struct{}),
	}
	sess := &forwardedACPSession{
		stream: st,
		cancel: func() {
			cancelStream()
			select {
			case <-st.release:
			default:
				close(st.release)
			}
		},
		lines:  make(chan string),
		closed: make(chan struct{}),
	}

	sendCtx, cancelSend := context.WithCancel(t.Context())
	defer cancelSend()
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- sess.SendLine(sendCtx, `{"id":1}`)
	}()
	<-st.sendEntered

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- sess.Close(t.Context())
	}()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close blocked while SendLine was stuck under backpressure")
	}
	select {
	case err := <-sendDone:
		if err == nil {
			t.Fatal("expected SendLine to fail after Close cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("SendLine did not unblock after Close canceled streamCtx")
	}
	if streamCtx.Err() == nil || !st.closed.Load() {
		t.Fatalf("expected streamCtx canceled (%v) and stream closed (%t)", streamCtx.Err(), st.closed.Load())
	}
}

// TestSendACPCloseBoundedUnblocksWhenLinkSendWedged verifies P1-2: even when
// c.sendMu is held indefinitely by a wedged Link write, sendACPCloseBounded
// returns within ctx's deadline and closes the connection so the daemon tears
// down all bridges via CloseAll.
func TestSendACPCloseBoundedUnblocksWhenLinkSendWedged(t *testing.T) {
	t.Parallel()
	peer := &linkPeer{responses: make(chan *linkv1.ConnectResponse, 4)}
	var conn *serverConn
	svc := NewService(nil, nil, nil, Timing{})
	peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		conn = newServerConn(stream, svc, uuid.NewV7(), domain.NewCredentialID())
	}
	linkRPC := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(linkRPC, peer)
	if callErr := linkRPC.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); callErr != nil {
		t.Fatalf("connect test peer: %v", callErr)
	}
	t.Cleanup(func() {
		conn.silence.Stop()
		conn.Close(connections.CloseUnspecified)
		close(peer.responses)
	})

	// Hold sendMu to simulate a wedged WebSocket write.
	conn.sendMu.Lock()
	defer conn.sendMu.Unlock()

	closeCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := conn.sendACPCloseBounded(closeCtx, "acp_wedged")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sendACPCloseBounded with wedged sendMu = %v, want context.DeadlineExceeded", err)
	}
	if !conn.Closed() {
		t.Fatal("expected wedged link connection to be closed on AcpClose timeout")
	}
}

// TestOpenACPUnblocksWhenLinkSendWedged verifies P1-2 for the initial AcpOpen
// frame itself:
//  1. Pre-write cancellation while another caller holds sendMu returns immediately
//     WITHOUT closing the shared Link and writes zero frames once sendMu releases.
//  2. Genuine transport write stall inside stream.Send escalates after grace to
//     closing the wedged Link connection so the daemon cleans up via CloseAll.
func TestOpenACPUnblocksWhenLinkSendWedged(t *testing.T) {
	t.Parallel()
	t.Run("cancel_while_waiting_on_sendMu_preserves_shared_link", func(t *testing.T) {
		t.Parallel()
		peer := &linkPeer{responses: make(chan *linkv1.ConnectResponse, 4)}
		var conn *serverConn
		svc := NewService(nil, nil, nil, Timing{})
		tenantID := uuid.NewV7()
		wsID := public.NewWorkspaceID()
		peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
			conn = newServerConn(stream, svc, tenantID, domain.NewCredentialID())
			conn.caps = connections.Capabilities{SupportsACP: true, SupportsCLI: true}
			conn.acpAccessCheck = func(context.Context, shared.ForwardAccess) error { return nil }
		}
		linkRPC := connect.NewServer()
		linkv1connect.RegisterLinkServiceHandler(linkRPC, peer)
		if callErr := linkRPC.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); callErr != nil {
			t.Fatalf("connect test peer: %v", callErr)
		}
		t.Cleanup(func() {
			conn.silence.Stop()
			conn.Close(connections.CloseUnspecified)
			close(peer.responses)
		})

		// Simulate another request holding sendMu longer than acpSendCancelGrace (e.g., slow DB check).
		conn.sendMu.Lock()
		openCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		_, err := conn.openACP(openCtx, sessionpub.ACPOpenRequest{
			TenantID:    tenantID,
			ActorID:     uuid.NewV7(),
			WorkspaceID: wsID,
			Command:     "/bin/sh",
		}, ACPToolOptions{
			Access: shared.ForwardAccess{
				Tenant:    tenantID,
				Principal: uuid.NewV7(),
				Scope:     domain.Caller{MemberID: uuid.NewV7(), Session: true},
			},
			ExecutionID:    "exec_wait_sendmu",
			ToolCredential: []byte("secret-tool-cred"),
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			conn.sendMu.Unlock()
			t.Fatalf("openACP canceled while awaiting sendMu = %v, want context.DeadlineExceeded", err)
		}
		if conn.Closed() {
			conn.sendMu.Unlock()
			t.Fatal("pre-write cancellation while waiting for sendMu must NOT close the shared Link")
		}
		conn.sendMu.Unlock()
		// Allow the sending goroutine to wake up and observe acpSendCanceled; zero frames may be sent.
		time.Sleep(30 * time.Millisecond)
		select {
		case unexpected := <-peer.responses:
			t.Fatalf("canceled openACP wrote frame after sendMu release: %v", unexpected)
		default:
		}
	})

	t.Run("genuine_stream_send_stall_escalates_to_closing_wedged_link", func(t *testing.T) {
		t.Parallel()
		peer := &wedgedSendLinkPeer{
			sendEntered: make(chan struct{}),
			release:     make(chan struct{}),
		}
		var conn *serverConn
		svc := NewService(nil, nil, nil, Timing{})
		tenantID := uuid.NewV7()
		wsID := public.NewWorkspaceID()
		peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
			conn = newServerConn(stream, svc, tenantID, domain.NewCredentialID())
			conn.caps = connections.Capabilities{SupportsACP: true, SupportsCLI: true}
			conn.acpAccessCheck = func(context.Context, shared.ForwardAccess) error { return nil }
		}
		linkRPC := connect.NewServer()
		linkv1connect.RegisterLinkServiceHandler(linkRPC, peer)
		if callErr := linkRPC.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); callErr != nil {
			t.Fatalf("connect test peer: %v", callErr)
		}
		t.Cleanup(func() {
			close(peer.release)
			conn.silence.Stop()
			conn.Close(connections.CloseUnspecified)
		})

		openCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := conn.openACP(openCtx, sessionpub.ACPOpenRequest{
			TenantID:    tenantID,
			ActorID:     uuid.NewV7(),
			WorkspaceID: wsID,
			Command:     "/bin/sh",
		}, ACPToolOptions{
			Access: shared.ForwardAccess{
				Tenant:    tenantID,
				Principal: uuid.NewV7(),
				Scope:     domain.Caller{MemberID: uuid.NewV7(), Session: true},
			},
			ExecutionID:    "exec_wedged_send",
			ToolCredential: []byte("secret-tool-cred"),
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("openACP with wedged stream.Send = %v, want context.DeadlineExceeded", err)
		}
		if !conn.Closed() {
			t.Fatal("expected genuinely wedged stream.Send to close the shared Link after grace")
		}
	})
}

// TestOpenACPCanceledDuringAccessCheckDoesNotCloseSharedLink verifies P1-2:
// a normal caller cancellation during checkACPAccess (before stream.Send) aborts
// only this request and leaves the shared daemon Link connection open.
func TestOpenACPCanceledDuringAccessCheckDoesNotCloseSharedLink(t *testing.T) {
	t.Parallel()
	peer := &linkPeer{responses: make(chan *linkv1.ConnectResponse, 4)}
	var conn *serverConn
	svc := NewService(nil, nil, nil, Timing{})
	tenantID := uuid.NewV7()
	wsID := public.NewWorkspaceID()
	inAccessCheck := make(chan struct{})
	peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		conn = newServerConn(stream, svc, tenantID, domain.NewCredentialID())
		conn.caps = connections.Capabilities{SupportsACP: true, SupportsCLI: true}
		conn.acpAccessCheck = func(ctx context.Context, _ shared.ForwardAccess) error {
			close(inAccessCheck)
			<-ctx.Done()
			return ctx.Err()
		}
	}
	linkRPC := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(linkRPC, peer)
	if callErr := linkRPC.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); callErr != nil {
		t.Fatalf("connect test peer: %v", callErr)
	}
	t.Cleanup(func() {
		conn.silence.Stop()
		conn.Close(connections.CloseUnspecified)
		close(peer.responses)
	})

	openCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := conn.openACP(openCtx, sessionpub.ACPOpenRequest{
			TenantID:    tenantID,
			ActorID:     uuid.NewV7(),
			WorkspaceID: wsID,
			Command:     "/bin/sh",
		}, ACPToolOptions{
			Access: shared.ForwardAccess{
				Tenant:    tenantID,
				Principal: uuid.NewV7(),
				Scope:     domain.Caller{MemberID: uuid.NewV7(), Session: true},
			},
			ExecutionID:    "exec_access_cancel",
			ToolCredential: []byte("secret-tool-cred"),
		})
		done <- err
	}()
	<-inAccessCheck
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("openACP canceled in access check = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("openACP did not return promptly after cancellation in access check")
	}
	if conn.Closed() {
		t.Fatal("normal caller cancellation closed the shared daemon Link connection")
	}
	select {
	case unexpected := <-peer.responses:
		t.Fatalf("expected zero link frames on pre-send cancel, got %v", unexpected)
	default:
	}
}

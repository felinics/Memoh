package bootstrap_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/wrapperspb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const (
	linkProcedure      = "/wslinktest.v1.LinkService/Exchange"
	linkTokenPrefix    = "mc_tk_live"
	linkReplyTimeout   = 10 * time.Second
	idleProxyThreshold = 35 * time.Second
	defaultProxiedIdle = 40 * time.Second
	// linkIdleEnv overrides how long the proxied stream stays silent, in Go duration syntax.
	linkIdleEnv = "MEMOH_TEST_WEBSOCKET_IDLE"
	// linkRequireIntegrationEnv disables -short skipping when full integration runs are required.
	linkRequireIntegrationEnv = "MEMOH_REQUIRE_INTEGRATION"
)

var linkSpec = connect.Spec{StreamType: connect.StreamTypeBidi, Procedure: linkProcedure}

// linkServer runs the bootstrap public HTTP listener with one tenant-scoped bidi procedure that accepts
// WebSocket streams. Only the credential lookup behind PublicAuthenticator is replaced: it knows one
// tenant API key and rejects every other well-formed credential.
type linkServer struct {
	addr              string
	url               string
	validToken        string
	unauthorizedToken string
	actorID           uuid.UUID
	tenantID          uuid.UUID
	calls             atomic.Int32
	identity          atomic.Pointer[authctx.AuthContext]
}

// handshakeRecorder sets the Bearer credential on every outbound request, the way a daemon's HTTP transport
// does, and records the HTTP status of the latest response so tests can tell a refused handshake from an upgrade.
type handshakeRecorder struct {
	next   http.RoundTripper
	bearer string
	status atomic.Int32
}

type linkReply struct {
	value string
	err   error
}

// publicMounterFunc mounts test routes as a host module.
type publicMounterFunc func(*rpckit.ServiceRegistrar, *httpkit.Router)

// openLink is an upgraded client stream whose replies are drained in the background, so the client keeps
// answering WebSocket pings while the test holds the stream idle.
type openLink struct {
	stream  connect.ClientStream
	replies <-chan linkReply
}

// idleDropProxy relays TCP connections and drops both sides as soon as either direction stays silent for
// threshold, like a load balancer or reverse proxy with an idle read timeout.
type idleDropProxy struct {
	addr      string
	upstream  string
	threshold time.Duration
	idleDrops atomic.Int32
}

func TestWebSocketBidiStreamWithValidBearerRepliesInOrderUnderCredentialIdentity(t *testing.T) {
	t.Parallel()

	srv := startLinkServer(t, nil)
	client, rec := newLinkClient(t, srv.url, srv.validToken)
	stream, err := client.CallClientStream(t.Context(), linkSpec)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	const messages = 8
	for i := range messages {
		if sendErr := stream.Send(wrapperspb.String("msg-" + strconv.Itoa(i))); sendErr != nil {
			t.Fatalf("send message %d (handshake HTTP status %d): %v", i, rec.status.Load(), sendErr)
		}
	}
	if closeErr := stream.CloseSend(); closeErr != nil {
		t.Fatalf("close send side: %v", closeErr)
	}
	for i := range messages {
		var reply wrapperspb.StringValue
		if recvErr := stream.Receive(&reply); recvErr != nil {
			t.Fatalf("receive reply %d (handshake HTTP status %d): %v", i, rec.status.Load(), recvErr)
		}
		if want := "echo:msg-" + strconv.Itoa(i); reply.GetValue() != want {
			t.Fatalf("reply %d = %q, want %q", i, reply.GetValue(), want)
		}
	}
	var extra wrapperspb.StringValue
	if endErr := stream.Receive(&extra); !errors.Is(endErr, io.EOF) {
		t.Fatalf("expected io.EOF after %d replies, got value=%q err=%v", messages, extra.GetValue(), endErr)
	}

	if got := rec.status.Load(); got != http.StatusSwitchingProtocols {
		t.Fatalf("handshake HTTP status = %d, want %d", got, http.StatusSwitchingProtocols)
	}
	if got := srv.calls.Load(); got != 1 {
		t.Fatalf("handler invocations = %d, want 1", got)
	}
	ac := srv.identity.Load()
	if ac == nil {
		t.Fatal("handler saw no authenticated principal")
	}
	if ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialTenantAPIKey ||
		ac.ActorID != srv.actorID || ac.TenantID != srv.tenantID {
		t.Fatalf("handler principal = plane %q kind %q actor %s tenant %s, want plane %q kind %q actor %s tenant %s",
			ac.Plane, ac.CredentialKind, ac.ActorID, ac.TenantID,
			authctx.PlaneMachine, authctx.CredentialTenantAPIKey, srv.actorID, srv.tenantID)
	}
}

func corruptCredentialCRC(token string) string {
	last := "0"
	if token[len(token)-1] == '0' {
		last = "1"
	}
	return token[:len(token)-1] + last
}

func TestWebSocketHandshakeWithInvalidBearerIsRefusedBeforeUpgrade(t *testing.T) {
	t.Parallel()

	srv := startLinkServer(t, nil)
	unknown, _, _, err := crypto.GenerateStructuredToken(linkTokenPrefix, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		bearer string
	}{
		{name: "well-formed credential the resolver rejects", bearer: unknown},
		{name: "credential failing the checksum precheck", bearer: corruptCredentialCRC(srv.validToken)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, rec := newLinkClient(t, srv.url, tc.bearer)
			requireRefusedBeforeUpgrade(t.Context(), t, client, rec, authctx.CodeInvalidToken)
		})
	}
	if got := srv.calls.Load(); got != 0 {
		t.Fatalf("handler invocations = %d, want 0", got)
	}
}

func TestWebSocketHandshakeWithMissingPermissionIsRefusedBeforeUpgrade(t *testing.T) {
	t.Parallel()

	srv := startLinkServer(t, nil)
	client, rec := newLinkClient(t, srv.url, srv.unauthorizedToken)
	stream, err := client.CallClientStream(t.Context(), linkSpec)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	_ = stream.Send(wrapperspb.String("hello"))
	var reply wrapperspb.StringValue
	recvErr := stream.Receive(&reply)
	if got := rec.status.Load(); got != http.StatusForbidden {
		t.Fatalf("handshake HTTP status = %d, want %d before any upgrade (receive error: %v)", got, http.StatusForbidden, recvErr)
	}
	rpckittest.RequireCode(t, recvErr, connect.CodePermissionDenied, authctx.CodeForbidden)
	if got := srv.calls.Load(); got != 0 {
		t.Fatalf("handler invocations = %d, want 0", got)
	}
}

func TestWebSocketHandshakeWithoutBearerIsRefusedBeforeUpgrade(t *testing.T) {
	t.Parallel()

	srv := startLinkServer(t, nil)
	t.Run("no credential on the handshake or in the first message", func(t *testing.T) {
		client, rec := newLinkClient(t, srv.url, "")
		requireRefusedBeforeUpgrade(t.Context(), t, client, rec, authctx.CodeUnauthenticated)
	})
	t.Run("valid credential only in the first WebSocket message", func(t *testing.T) {
		client, rec := newLinkClient(t, srv.url, "")
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+srv.validToken)
		requireRefusedBeforeUpgrade(ctx, t, client, rec, authctx.CodeUnauthenticated)
	})
	if got := srv.calls.Load(); got != 0 {
		t.Fatalf("handler invocations = %d, want 0", got)
	}
}

func TestWebSocketStreamOutlivesShorterPublicHTTPServerTimeouts(t *testing.T) {
	t.Parallel()

	// WriteTimeout also bounds the handshake until the 101 response is flushed, so serverTimeout keeps room
	// for a slow race-enabled run while staying well below the idle period.
	const (
		serverTimeout = time.Second
		idle          = 3 * time.Second
	)
	srv := startLinkServer(t, func(cfg *bootstrap.APIConfig) {
		cfg.PublicHTTP.ReadHeaderTimeout = serverTimeout
		cfg.PublicHTTP.ReadTimeout = serverTimeout
		cfg.PublicHTTP.WriteTimeout = serverTimeout
		cfg.PublicHTTP.IdleTimeout = serverTimeout
	})
	link := openLinkStream(t, srv.url, srv.validToken)
	link.requireEcho(t, "before-idle")
	link.holdIdle(t, idle)
	link.requireEcho(t, "after-idle")
	if got := srv.calls.Load(); got != 1 {
		t.Fatalf("handler invocations = %d, want 1 stream for the whole exchange", got)
	}
}

func TestWebSocketStreamSurvivesIdleBehindProxyDroppingSilentConnections(t *testing.T) {
	if testing.Short() && os.Getenv(linkRequireIntegrationEnv) != "1" {
		t.Skip("holds a stream idle past the proxy's 35s silence threshold")
	}
	t.Parallel()

	idle := proxiedIdleDuration(t)
	srv := startLinkServer(t, nil)
	proxy := startIdleDropProxy(t, srv.addr, idleProxyThreshold)
	link := openLinkStream(t, "http://"+proxy.addr, srv.validToken)
	link.requireEcho(t, "before-idle")
	link.holdIdle(t, idle)
	link.requireEcho(t, "after-idle")
	if got := proxy.idleDrops.Load(); got != 0 {
		t.Fatalf("proxy dropped %d silent connections, want 0", got)
	}
	if got := srv.calls.Load(); got != 1 {
		t.Fatalf("handler invocations = %d, want 1 stream for the whole exchange", got)
	}
}

func (f publicMounterFunc) RegisterPublic(reg *rpckit.ServiceRegistrar, rt *httpkit.Router) {
	f(reg, rt)
}

func startLinkServer(t *testing.T, configure func(*bootstrap.APIConfig)) *linkServer {
	t.Helper()

	validToken, _, _, err := crypto.GenerateStructuredToken(linkTokenPrefix, 0)
	if err != nil {
		t.Fatal(err)
	}
	unauthorizedToken, _, _, err := crypto.GenerateStructuredToken(linkTokenPrefix, 0)
	if err != nil {
		t.Fatal(err)
	}
	srv := &linkServer{validToken: validToken, unauthorizedToken: unauthorizedToken, actorID: uuid.NewV7(), tenantID: uuid.NewV7()}
	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "wslinktest.v1",
		Name:    "LinkService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{{
			Name: "Exchange",
			Auth: &commonv1.MethodAuthRule{
				Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
				Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
				AllowMachine: true,
				Permission:   string(iampub.PermTenantRead),
			},
			ClientStreaming: true,
			ServerStreaming: true,
		}},
	})

	cfg := bootstrap.DefaultAPIConfig()
	if configure != nil {
		configure(&cfg)
	}
	mounter := publicMounterFunc(func(reg *rpckit.ServiceRegistrar, rt *httpkit.Router) {
		reg.MountRouter(rt, sd, func(cs *connect.Server) {
			cs.Register(connect.Method{Spec: linkSpec, Handler: srv.exchange})
		}, connecthttp.WithWebSocket())
	})
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{Modules: []any{mounter}}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	if annErr := asm.PublicRegistrar.ValidateAllAnnotated(); annErr != nil {
		t.Fatalf("test service annotations: %v", annErr)
	}

	servers := bootstrap.NewHTTPServersWithCredentialResolver(cfg, asm, nil, credentialResolverFunc(srv.resolve))
	ln := listenLoopback(t)
	go func() { _ = servers.Public.Serve(ln) }()
	t.Cleanup(func() { _ = servers.Public.Close() })
	srv.addr = ln.Addr().String()
	srv.url = "http://" + srv.addr
	return srv
}

func (s *linkServer) resolve(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
	if in.Kind != authctx.CredentialTenantAPIKey {
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
	}
	switch in.Token {
	case s.validToken:
		return authctx.AuthContext{
			Plane:          authctx.PlaneMachine,
			CredentialKind: authctx.CredentialTenantAPIKey,
			ActorID:        s.actorID,
			TenantID:       s.tenantID,
			Permissions:    []authctx.Permission{iampub.PermTenantRead},
		}, nil
	case s.unauthorizedToken:
		return authctx.AuthContext{
			Plane:          authctx.PlaneMachine,
			CredentialKind: authctx.CredentialTenantAPIKey,
			ActorID:        s.actorID,
			TenantID:       s.tenantID,
		}, nil
	default:
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
	}
}

// exchange answers each inbound message with "echo:<value>" until the client closes its send side.
func (s *linkServer) exchange(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
	s.calls.Add(1)
	if ac, ok := authctx.FromContext(ctx); ok {
		s.identity.Store(&ac)
	}
	for {
		var msg wrapperspb.StringValue
		if err := stream.Receive(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := stream.Send(wrapperspb.String("echo:" + msg.GetValue())); err != nil {
			return err
		}
	}
}

func newLinkClient(t *testing.T, baseURL, bearer string) (*connect.Client, *handshakeRecorder) {
	t.Helper()

	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	rec := &handshakeRecorder{next: transport, bearer: bearer}
	return rpckit.NewClient(&http.Client{Transport: rec}, baseURL, connecthttp.WithWebSocket()), rec
}

func (h *handshakeRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if h.bearer != "" {
		req = req.Clone(req.Context())
		req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+h.bearer)
	}
	resp, err := h.next.RoundTrip(req)
	if resp != nil {
		h.status.Store(int32(resp.StatusCode))
	}
	return resp, err
}

// requireRefusedBeforeUpgrade asserts that the handshake is answered with HTTP 401 instead of 101 and that
// the client observes unauthenticated carrying wantDetailCode.
func requireRefusedBeforeUpgrade(
	ctx context.Context,
	t *testing.T,
	client *connect.Client,
	rec *handshakeRecorder,
	wantDetailCode string,
) {
	t.Helper()

	stream, err := client.CallClientStream(ctx, linkSpec)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	// A refused handshake fails Send too; Receive reports the RPC's error either way.
	_ = stream.Send(wrapperspb.String("hello"))
	var reply wrapperspb.StringValue
	recvErr := stream.Receive(&reply)
	if got := rec.status.Load(); got != http.StatusUnauthorized {
		t.Fatalf("handshake HTTP status = %d, want %d before any upgrade (receive error: %v)", got, http.StatusUnauthorized, recvErr)
	}
	rpckittest.RequireCode(t, recvErr, connect.CodeUnauthenticated, wantDetailCode)
}

func openLinkStream(t *testing.T, baseURL, bearer string) *openLink {
	t.Helper()

	client, rec := newLinkClient(t, baseURL, bearer)
	stream, err := client.CallClientStream(t.Context(), linkSpec)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	if hsErr := stream.SendHeaders(); hsErr != nil {
		t.Fatalf("WebSocket handshake failed with HTTP status %d: %v", rec.status.Load(), hsErr)
	}
	if got := rec.status.Load(); got != http.StatusSwitchingProtocols {
		t.Fatalf("handshake HTTP status = %d, want %d", got, http.StatusSwitchingProtocols)
	}
	replies := make(chan linkReply, 16)
	go func() {
		defer close(replies)
		for {
			var msg wrapperspb.StringValue
			if recvErr := stream.Receive(&msg); recvErr != nil {
				replies <- linkReply{err: recvErr}
				return
			}
			replies <- linkReply{value: msg.GetValue()}
		}
	}()
	return &openLink{stream: stream, replies: replies}
}

func (l *openLink) requireEcho(t *testing.T, value string) {
	t.Helper()

	if err := l.stream.Send(wrapperspb.String(value)); err != nil {
		t.Fatalf("send %q: %v", value, err)
	}
	timer := time.NewTimer(linkReplyTimeout)
	defer timer.Stop()
	select {
	case got, ok := <-l.replies:
		if !ok || got.err != nil {
			t.Fatalf("receive reply to %q: %v", value, got.err)
		}
		if want := "echo:" + value; got.value != want {
			t.Fatalf("reply = %q, want %q", got.value, want)
		}
	case <-timer.C:
		t.Fatalf("no reply to %q within %s", value, linkReplyTimeout)
	}
}

// holdIdle sends nothing for d and fails as soon as the stream ends during that time.
func (l *openLink) holdIdle(t *testing.T, d time.Duration) {
	t.Helper()

	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case got := <-l.replies:
		t.Fatalf("stream ended while idle: value=%q err=%v", got.value, got.err)
	}
}

func proxiedIdleDuration(t *testing.T) time.Duration {
	t.Helper()

	raw := os.Getenv(linkIdleEnv)
	if raw == "" {
		return defaultProxiedIdle
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= idleProxyThreshold {
		t.Fatalf("%s=%q must be a Go duration longer than %s", linkIdleEnv, raw, idleProxyThreshold)
	}
	return d
}

func startIdleDropProxy(t *testing.T, upstream string, threshold time.Duration) *idleDropProxy {
	t.Helper()

	ln := listenLoopback(t)
	t.Cleanup(func() { _ = ln.Close() })
	p := &idleDropProxy{addr: ln.Addr().String(), upstream: upstream, threshold: threshold}
	ctx := t.Context()
	go func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(ctx, down)
		}
	}()
	return p
}

func (p *idleDropProxy) serve(ctx context.Context, down net.Conn) {
	var dialer net.Dialer
	up, err := dialer.DialContext(ctx, "tcp", p.upstream)
	if err != nil {
		_ = down.Close()
		return
	}
	var once sync.Once
	closeBoth := func(silent bool) {
		once.Do(func() {
			if silent {
				p.idleDrops.Add(1)
			}
			_ = down.Close()
			_ = up.Close()
		})
	}
	go p.relay(up, down, closeBoth)
	go p.relay(down, up, closeBoth)
}

// relay copies src to dst and drops the pair once src has been silent for the threshold.
func (p *idleDropProxy) relay(dst, src net.Conn, closeBoth func(silent bool)) {
	buf := make([]byte, 32<<10)
	for {
		if err := src.SetReadDeadline(time.Now().Add(p.threshold)); err != nil {
			closeBoth(false)
			return
		}
		n, err := src.Read(buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				closeBoth(false)
				return
			}
		}
		if err != nil {
			closeBoth(errors.Is(err, os.ErrDeadlineExceeded))
			return
		}
	}
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	return ln
}

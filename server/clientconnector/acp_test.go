package clientconnector

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type (
	stubACPBridge struct {
		open func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error)
	}

	pipeACPSession struct {
		inCh        chan string
		outCh       chan string
		closed      chan struct{}
		closeOnce   sync.Once
		errMu       sync.Mutex
		exitErr     error
		closes      atomic.Int32
		closeLive   atomic.Bool
		closeHasDL  atomic.Bool
		blockOnRecv bool
		releaseRecv chan struct{}
	}

	// eofSendStream sends once and reports io.EOF, as Send does when the server has already ended the call.
	eofSendStream struct {
		connect.ClientStream
	}

	mismatchReadyHandler struct {
		operationsv1connect.UnimplementedWorkspaceOperationsServiceHandler
	}
)

func (s eofSendStream) Send(msg any) error {
	if err := s.ClientStream.Send(msg); err != nil {
		return err
	}
	return io.EOF
}

func (s stubACPBridge) OpenACP(ctx context.Context, req sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
	return s.open(ctx, req)
}

func newPipeACPSession() *pipeACPSession {
	return &pipeACPSession{
		inCh:        make(chan string, 16),
		outCh:       make(chan string, 16),
		closed:      make(chan struct{}),
		releaseRecv: make(chan struct{}),
	}
}

func (p *pipeACPSession) SendLine(ctx context.Context, line string) error {
	select {
	case <-p.closed:
		return p.err()
	case <-ctx.Done():
		return ctx.Err()
	case p.inCh <- line:
		return nil
	}
}

func (p *pipeACPSession) RecvLine(ctx context.Context) (string, error) {
	if p.blockOnRecv {
		<-p.releaseRecv
		return "", io.EOF
	}
	select {
	case line := <-p.outCh:
		return line, nil
	default:
	}
	select {
	case line := <-p.outCh:
		return line, nil
	case <-p.closed:
		select {
		case line := <-p.outCh:
			return line, nil
		default:
			return "", p.err()
		}
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (p *pipeACPSession) Close(ctx context.Context) error {
	p.closes.Add(1)
	_, hasDL := ctx.Deadline()
	p.closeHasDL.Store(hasDL)
	p.closeLive.Store(ctx.Err() == nil)
	p.finish(io.EOF)
	return nil
}

func (p *pipeACPSession) finish(err error) {
	p.errMu.Lock()
	if p.exitErr == nil {
		p.exitErr = err
	}
	p.errMu.Unlock()
	p.closeOnce.Do(func() { close(p.closed) })
}

func (p *pipeACPSession) err() error {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	if p.exitErr != nil {
		return p.exitErr
	}
	return io.EOF
}

func testACPRequest() sessionpub.ACPOpenRequest {
	return sessionpub.ACPOpenRequest{
		TenantID:            uuid.NewV7(),
		ActorID:             uuid.NewV7(),
		SessionID:           sessionpub.NewSessionID(),
		WorkspaceID:         workspacepub.NewWorkspaceID(),
		Directory:           "/ignored/by/wire",
		Command:             "ignored-command",
		Args:                []string{"--ignored"},
		Env:                 []string{"IGNORED=1"},
		WorkerFence:         strings.Repeat("a", 64),
		ExpectedProviderID:  llm.NewProviderID().String(),
		ExpectedTurnClock:   7,
		ExpectedRevertClock: 3,
	}
}

func newH2CACPTestServer(t *testing.T, secret config.Secret, register func(*connect.Server), wrap func(http.Handler) http.Handler) (*httptest.Server, Client) {
	t.Helper()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	reg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(secret))
	router := httpkit.NewRouter()
	sd := operationsv1.File_memoh_workspace_operations_v1_workspace_operations_proto.Services().ByName("WorkspaceOperationsService")
	reg.MountRouter(router, sd, register, codecs(), serverMessageLimits())
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatal(err)
	}
	h := httpkit.InternalEdgeMiddleware(router, nil)
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewUnstartedServer(h)
	srvProtos := new(http.Protocols)
	srvProtos.SetHTTP1(true)
	srvProtos.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = srvProtos
	srv.Start()
	t.Cleanup(srv.Close)

	h1Protos := new(http.Protocols)
	h1Protos.SetHTTP1(true)
	unaryTr := &http.Transport{Protocols: h1Protos, DisableKeepAlives: true}
	t.Cleanup(unaryTr.CloseIdleConnections)

	h2cProtos := new(http.Protocols)
	h2cProtos.SetUnencryptedHTTP2(true)
	streamTr := &http.Transport{Protocols: h2cProtos}
	t.Cleanup(streamTr.CloseIdleConnections)

	return srv, NewClient(srv.URL, secret, unaryTr, WithStreamTransport(streamTr))
}

func newACPTestServer(t *testing.T, secret config.Secret, bridge sessionpub.ACPBridge, wrap func(http.Handler) http.Handler) (*httptest.Server, Client) {
	t.Helper()
	return newH2CACPTestServer(t, secret, func(server *connect.Server) {
		operationsv1connect.RegisterWorkspaceOperationsServiceHandler(server, handler{operations: executionStub{}, acpBridge: bridge})
	}, wrap)
}

func wrapACPReadDeadline(next http.Handler, onClear, onExpire func()) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		ctx := WithOpenACPReadDeadline(r.Context(), func(deadline time.Time) error {
			if deadline.IsZero() {
				if onClear != nil {
					onClear()
				}
			} else if onExpire != nil {
				onExpire()
			}
			return rc.SetReadDeadline(deadline)
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func rawH2CClient(t *testing.T, baseURL string, secret config.Secret, extra ...connect.ClientInterceptor) operationsv1connect.WorkspaceOperationsServiceClient {
	t.Helper()
	h2cProtos := new(http.Protocols)
	h2cProtos.SetUnencryptedHTTP2(true)
	tr := &http.Transport{Protocols: h2cProtos}
	t.Cleanup(tr.CloseIdleConnections)
	rpcCfg := rpckit.DefaultClientConfig(baseURL)
	rpcCfg.SharedSecret = secret
	rpcCfg.DefaultCallTimeout = 0
	return operationsv1connect.NewWorkspaceOperationsServiceClient(rpckit.NewClientWithInterceptors(
		newHTTPClient(tr), baseURL, append(extra, rpckit.NewClientInterceptor(rpcCfg)), codecs(), clientMessageLimits(),
	))
}

func TestOpenACPRoundTripStripsUntrustedFieldsAndConcurrency(t *testing.T) {
	t.Parallel()
	secret := config.NewSecret(rand.Text() + rand.Text())
	req := testACPRequest()
	pipe := newPipeACPSession()
	var seenTimeoutMS atomic.Int64
	var deadlineCleared, deadlineExpired atomic.Int32
	var receivedTarget sessionpub.ACPOpenRequest

	_, cli := newACPTestServer(t, secret, stubACPBridge{
		open: func(_ context.Context, got sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
			receivedTarget = got
			return pipe, nil
		},
	}, func(next http.Handler) http.Handler {
		wrapped := wrapACPReadDeadline(next, func() { deadlineCleared.Add(1) }, func() { deadlineExpired.Add(1) })
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ms, err := strconv.ParseInt(r.Header.Get("Connect-Timeout-Ms"), 10, 64); err == nil {
				seenTimeoutMS.Store(ms)
			}
			wrapped.ServeHTTP(w, r)
		})
	})

	// Cancelling the open context after handshake must preserve the stream for session/cancel.
	openCtx, cancelOpen := context.WithCancel(t.Context())
	sess, err := cli.OpenACP(openCtx, req)
	if err != nil {
		t.Fatalf("OpenACP: %v", err)
	}
	cancelOpen()
	remoteSess, ok := sess.(*remoteACPSession)
	if !ok {
		t.Fatalf("OpenACP returned %T, want *remoteACPSession", sess)
	}
	if cap(remoteSess.lines) != 0 {
		t.Fatalf("remoteACPSession.lines buffer cap = %d, want 0", cap(remoteSess.lines))
	}

	// Stream must not inherit the 30s unary timeout.
	if ms := seenTimeoutMS.Load(); ms <= defaultCallTimeout.Milliseconds() {
		t.Fatalf("OpenACP Connect-Timeout-Ms = %d, want > %d", ms, defaultCallTimeout.Milliseconds())
	}
	if deadlineCleared.Load() != 1 {
		t.Fatalf("read deadline clear calls = %d, want 1", deadlineCleared.Load())
	}
	if receivedTarget.ActorID != uuid.Nil() || receivedTarget.Directory != "" || receivedTarget.Command != "" ||
		len(receivedTarget.Args) != 0 || len(receivedTarget.Env) != 0 {
		t.Fatalf("untrusted fields crossed the wire: %+v", receivedTarget)
	}
	if receivedTarget.TenantID != req.TenantID || receivedTarget.SessionID != req.SessionID ||
		receivedTarget.WorkspaceID != req.WorkspaceID || receivedTarget.WorkerFence != req.WorkerFence ||
		receivedTarget.ExpectedProviderID != req.ExpectedProviderID ||
		receivedTarget.ExpectedTurnClock != req.ExpectedTurnClock ||
		receivedTarget.ExpectedRevertClock != req.ExpectedRevertClock {
		t.Fatalf("target mismatch: got=%+v want=%+v", receivedTarget, req)
	}

	// Concurrent send and receive including a max-size 4 MiB valid JSON-RPC object.
	const prefix = `{"jsonrpc":"2.0","method":"big","params":{"data":"`
	const suffix = `"}}`
	maxLine := prefix + strings.Repeat("x", acpMaxLineBytes-len(prefix)-len(suffix)) + suffix
	if len(maxLine) != acpMaxLineBytes {
		t.Fatalf("maxLine len = %d, want %d", len(maxLine), acpMaxLineBytes)
	}
	cancelLine := `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"ext_1"}}`
	replyLine := `{"jsonrpc":"2.0","id":1,"result":{"stopReason":"cancelled"}}`

	var wg sync.WaitGroup
	wg.Go(func() {
		if sendErr := sess.SendLine(t.Context(), cancelLine); sendErr != nil {
			t.Errorf("SendLine session/cancel: %v", sendErr)
		}
		if sendErr := sess.SendLine(t.Context(), maxLine); sendErr != nil {
			t.Errorf("SendLine 4MiB: %v", sendErr)
		}
	})
	pipe.outCh <- replyLine
	gotReply, err := sess.RecvLine(t.Context())
	if err != nil || gotReply != replyLine {
		t.Fatalf("RecvLine = (%q, %v), want %q", gotReply, err, replyLine)
	}
	wg.Wait()

	if got := <-pipe.inCh; got != cancelLine {
		t.Fatalf("first server line = %q, want %q", got, cancelLine)
	}
	if got := <-pipe.inCh; got != maxLine {
		t.Fatalf("second server line len = %d, want %d", len(got), len(maxLine))
	}

	_ = sess.Close(t.Context())
	deadline := time.Now().Add(2 * time.Second)
	for deadlineExpired.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if deadlineExpired.Load() == 0 {
		t.Fatal("server teardown did not expire HTTP/2 read deadline before returning")
	}
}

func TestOpenACPValidationAndAuth(t *testing.T) {
	t.Parallel()
	secret := config.NewSecret(rand.Text() + rand.Text())
	req := testACPRequest()
	var opens, deadlineCleared atomic.Int32

	srv, cli := newACPTestServer(t, secret, stubACPBridge{
		open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
			opens.Add(1)
			return newPipeACPSession(), nil
		},
	}, func(next http.Handler) http.Handler {
		return wrapACPReadDeadline(next, func() { deadlineCleared.Add(1) }, nil)
	})

	// 1. Client without dedicated stream transport fails closed.
	h1Protos := new(http.Protocols)
	h1Protos.SetHTTP1(true)
	unaryOnly := NewClient(srv.URL, secret, &http.Transport{Protocols: h1Protos, DisableKeepAlives: true})
	if _, err := unaryOnly.OpenACP(t.Context(), req); err == nil {
		t.Fatal("unary-only client opened ACP stream")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, "agentcore.workspace_operation_unavailable")
	}

	// 2. Workload auth rejects wrong token without clearing deadline or opening bridge.
	badRPC := rawH2CClient(t, srv.URL, config.NewSecret(rand.Text()+rand.Text()))
	badCtx, cancelBad := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelBad()
	badStream, err := badRPC.OpenACP(badCtx)
	if err != nil {
		t.Fatalf("open bad token stream: %v", err)
	}
	initMsg, ok := encodeOpenACPInit(req)
	if !ok {
		t.Fatal("encodeOpenACPInit failed")
	}
	_ = badStream.Send(&operationsv1.OpenACPRequest{Body: &operationsv1.OpenACPRequest_Init{Init: initMsg}})
	if _, recvErr := badStream.Receive(); connect.CodeOf(recvErr) != connect.CodeUnauthenticated {
		t.Fatalf("wrong workload token: got %v, want unauthenticated", recvErr)
	}
	_ = badStream.Close()

	// 3. Local validation rejects invalid target fields before reaching the network.
	zeroRevert := req
	zeroRevert.ExpectedRevertClock = 0
	if zeroInit, zeroOK := encodeOpenACPInit(zeroRevert); !zeroOK || zeroInit.GetExpectedRevertClock() != 0 {
		t.Fatalf("expected revert clock 0 to encode cleanly: ok=%t init=%v", zeroOK, zeroInit)
	} else if decoded, decOK := decodeOpenACPInit(zeroInit); !decOK || decoded.ExpectedRevertClock != 0 || decoded.ExpectedTurnClock != req.ExpectedTurnClock {
		t.Fatalf("expected revert clock 0 to decode cleanly: ok=%t decoded=%+v", decOK, decoded)
	}
	for _, change := range []func(*sessionpub.ACPOpenRequest){
		func(r *sessionpub.ACPOpenRequest) { r.TenantID = uuid.Nil() },
		func(r *sessionpub.ACPOpenRequest) { r.SessionID = sessionpub.SessionID{} },
		func(r *sessionpub.ACPOpenRequest) { r.WorkspaceID = workspacepub.WorkspaceID{} },
		func(r *sessionpub.ACPOpenRequest) { r.WorkerFence = "" },
		func(r *sessionpub.ACPOpenRequest) { r.WorkerFence = strings.Repeat("A", 64) },
		func(r *sessionpub.ACPOpenRequest) { r.ExpectedProviderID = "" },
		func(r *sessionpub.ACPOpenRequest) { r.ExpectedProviderID = "not-a-provider-id" },
		func(r *sessionpub.ACPOpenRequest) { r.ExpectedTurnClock = -1 },
		func(r *sessionpub.ACPOpenRequest) { r.ExpectedRevertClock = -1 },
	} {
		bad := req
		change(&bad)
		if _, err := cli.OpenACP(t.Context(), bad); err == nil {
			t.Fatalf("accepted invalid OpenACP target: %+v", bad)
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, sessionpub.CodeInvalidInput)
		}
	}

	// 4. Server rejects non-init, empty, and unknown-field init frames before clearing deadline.
	rawRPC := rawH2CClient(t, srv.URL, secret)
	badInit := proto.CloneOf(initMsg)
	badInit.ProtoReflect().SetUnknown([]byte{0x50, 1})
	badBinding := proto.CloneOf(initMsg)
	badBinding.GetBinding().ProtoReflect().SetUnknown([]byte{0x50, 1})
	negTurnClock := proto.CloneOf(initMsg)
	negTurnClock.ExpectedTurnClock = -1
	negRevertClock := proto.CloneOf(initMsg)
	negRevertClock.ExpectedRevertClock = -1
	for name, first := range map[string]*operationsv1.OpenACPRequest{
		"line_before_init":  {Body: &operationsv1.OpenACPRequest_Line{Line: &operationsv1.OpenACPLine{Line: `{"jsonrpc":"2.0"}`}}},
		"close_before_init": {Body: &operationsv1.OpenACPRequest_Close{Close: &operationsv1.OpenACPClose{}}},
		"empty_first":       {},
		"unknown_init":      {Body: &operationsv1.OpenACPRequest_Init{Init: badInit}},
		"unknown_binding":   {Body: &operationsv1.OpenACPRequest_Init{Init: badBinding}},
		"neg_turn_clock":    {Body: &operationsv1.OpenACPRequest_Init{Init: negTurnClock}},
		"neg_revert_clock":  {Body: &operationsv1.OpenACPRequest_Init{Init: negRevertClock}},
	} {
		t.Run("first_"+name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			st, openErr := rawRPC.OpenACP(ctx)
			if openErr != nil {
				t.Fatalf("OpenACP: %v", openErr)
			}
			_ = st.Send(first)
			if _, recvErr := st.Receive(); connect.CodeOf(recvErr) != connect.CodeInvalidArgument {
				t.Fatalf("%s err = %v, want invalid_argument", name, recvErr)
			}
			_ = st.Close()
		})
	}
	if opens.Load() != 0 || deadlineCleared.Load() != 0 {
		t.Fatalf("invalid/unauthorized requests reached open=%d or cleared deadline=%d", opens.Load(), deadlineCleared.Load())
	}

	// 5. Reject invalid lines (empty, CR/LF, NUL, UTF-8, non-JSON-RPC, duplicate keys, >4MiB) and accept escaped newline.
	for name, line := range map[string]string{
		"empty":         "",
		"whitespace":    "   ",
		"cr":            "{\"jsonrpc\":\"2.0\"}\r",
		"lf":            "{\"jsonrpc\":\"2.0\"}\n",
		"nul":           "{\"jsonrpc\":\"2.0\",\"x\":\"\x00\"}",
		"bad_utf8":      string([]byte{'{', 0xff, '}'}),
		"null":          "null",
		"array":         `[{"jsonrpc":"2.0"}]`,
		"missing_ver":   `{"method":"initialize"}`,
		"wrong_case":    `{"JSONRPC":"2.0"}`,
		"trailing":      `{"jsonrpc":"2.0"}{"jsonrpc":"2.0"}`,
		"duplicate_key": `{"jsonrpc":"2.0","a":1,"a":2}`,
		"nested_dup":    `{"jsonrpc":"2.0","extra":{"a":1,"a":2}}`,
		"oversized":     `{"jsonrpc":"2.0","x":"` + strings.Repeat("a", acpMaxLineBytes) + `"}`,
	} {
		if validACPLine(line) {
			t.Errorf("validACPLine accepted %s", name)
		}
	}
	if !validACPLine(`{"jsonrpc":"2.0","text":"a\nb"}`) {
		t.Error("validACPLine rejected JSON-escaped newline")
	}

	// 6. Server rejects duplicate init, empty frame, invalid line, and unknown close field after ready.
	for name, badFrame := range map[string]*operationsv1.OpenACPRequest{
		"dup_init":    {Body: &operationsv1.OpenACPRequest_Init{Init: initMsg}},
		"empty_frame": {},
		"invalid_ln":  {Body: &operationsv1.OpenACPRequest_Line{Line: &operationsv1.OpenACPLine{Line: `{"not":"jsonrpc"}`}}},
		"unknown_close": func() *operationsv1.OpenACPRequest {
			cl := &operationsv1.OpenACPClose{}
			cl.ProtoReflect().SetUnknown([]byte{0x50, 1})
			return &operationsv1.OpenACPRequest{Body: &operationsv1.OpenACPRequest_Close{Close: cl}}
		}(),
	} {
		t.Run("after_ready_"+name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			st, openErr := rawRPC.OpenACP(ctx)
			if openErr != nil {
				t.Fatalf("OpenACP: %v", openErr)
			}
			if sendErr := st.Send(&operationsv1.OpenACPRequest{Body: &operationsv1.OpenACPRequest_Init{Init: initMsg}}); sendErr != nil {
				t.Fatalf("send init: %v", sendErr)
			}
			readyResp, recvErr := st.Receive()
			if recvErr != nil || !proto.Equal(readyResp.GetReady().GetInit(), initMsg) {
				t.Fatalf("expected matching ready, got (%v, %v)", readyResp, recvErr)
			}
			_ = st.Send(badFrame)
			if _, recvErr := st.Receive(); connect.CodeOf(recvErr) != connect.CodeInvalidArgument {
				t.Fatalf("%s err = %v, want invalid_argument", name, recvErr)
			}
			_ = st.Close()
		})
	}
}

func TestOpenACPReportsServerErrorAfterInitSendEOF(t *testing.T) {
	t.Parallel()
	secret := config.NewSecret(rand.Text() + rand.Text())
	srv, _ := newACPTestServer(t, secret, stubACPBridge{
		open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
			return nil, workspacepub.ErrWorkspaceOffline
		},
	}, nil)
	reportSendEOF := func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			stream, err := next(ctx, spec)
			if err != nil {
				return nil, err
			}
			return eofSendStream{stream}, nil
		}
	}
	for _, tc := range []struct {
		name  string
		token config.Secret
		kind  apperr.Kind
		code  string
	}{
		{"wrong workload token", config.NewSecret(rand.Text() + rand.Text()), apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"workspace offline", secret, apperr.KindPrecondition, workspacepub.CodeWorkspaceOffline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := client{streamRPC: rawH2CClient(t, srv.URL, tc.token, reportSendEOF)}
			sess, err := cli.OpenACP(t.Context(), testACPRequest())
			if sess != nil {
				t.Fatal("rejected call returned a session")
			}
			_ = apperrtest.RequireError(t, err, tc.kind, tc.code)
		})
	}
}

func TestOpenACPReportsUnreachableConnectorAsUnavailable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()

	cli := client{streamRPC: rawH2CClient(t, url, config.NewSecret(rand.Text()+rand.Text()))}
	sess, err := cli.OpenACP(t.Context(), testACPRequest())
	if sess != nil {
		t.Fatal("unreachable connector returned a session")
	}
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, "agentcore.workspace_operation_unavailable")
}

func TestOpenACPErrorsEOFAndNonBlockingClose(t *testing.T) {
	t.Parallel()
	secret := config.NewSecret(rand.Text() + rand.Text())
	req := testACPRequest()

	for _, tc := range []struct {
		name     string
		openErr  error
		wantKind apperr.Kind
		wantCode string
	}{
		{"offline", workspacepub.ErrWorkspaceOffline, apperr.KindPrecondition, workspacepub.CodeWorkspaceOffline},
		{"unsupported", workspacepub.ErrUnsupported, apperr.KindPrecondition, workspacepub.CodeProtocolUnsupported},
		{"denied", apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "private diagnostics"), apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"spawn_failed", errors.New("private diagnostics"), apperr.KindDependency, codeACPSessionFailed},
	} {
		t.Run("open_"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, cli := newACPTestServer(t, secret, stubACPBridge{
				open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
					return nil, tc.openErr
				},
			}, nil)
			_, err := cli.OpenACP(t.Context(), req)
			_ = apperrtest.RequireError(t, err, tc.wantKind, tc.wantCode)
			if strings.Contains(err.Error(), "private diagnostics") {
				t.Fatalf("leaked private diagnostics: %v", err)
			}
		})
	}

	t.Run("clean_eof_drains_and_crash_scrubs", func(t *testing.T) {
		t.Parallel()
		pipe := newPipeACPSession()
		_, cli := newACPTestServer(t, secret, stubACPBridge{
			open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
				return pipe, nil
			},
		}, nil)
		sess, err := cli.OpenACP(t.Context(), req)
		if err != nil {
			t.Fatalf("OpenACP: %v", err)
		}
		defer func() { _ = sess.Close(t.Context()) }()
		pipe.outCh <- `{"jsonrpc":"2.0","method":"done"}`
		pipe.finish(io.EOF)
		if line, recvErr := sess.RecvLine(t.Context()); recvErr != nil || line != `{"jsonrpc":"2.0","method":"done"}` {
			t.Fatalf("RecvLine = (%q, %v)", line, recvErr)
		}
		if _, recvErr := sess.RecvLine(t.Context()); !errors.Is(recvErr, io.EOF) {
			t.Fatalf("RecvLine after EOF = %v, want io.EOF", recvErr)
		}

		crashPipe := newPipeACPSession()
		_, crashCli := newACPTestServer(t, secret, stubACPBridge{
			open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
				return crashPipe, nil
			},
		}, nil)
		crashSess, err := crashCli.OpenACP(t.Context(), req)
		if err != nil {
			t.Fatalf("OpenACP crash: %v", err)
		}
		defer func() { _ = crashSess.Close(t.Context()) }()
		crashPipe.finish(errors.New("private subprocess crash"))
		_, err = crashSess.RecvLine(t.Context())
		_ = apperrtest.RequireError(t, err, apperr.KindDependency, codeACPSessionFailed)
		if strings.Contains(err.Error(), "private subprocess crash") {
			t.Fatalf("leaked private crash text: %v", err)
		}
	})

	t.Run("server_cancel_closes_once_without_waiting_blocked_recv", func(t *testing.T) {
		t.Parallel()
		pipe := newPipeACPSession()
		pipe.blockOnRecv = true
		defer close(pipe.releaseRecv)
		_, cli := newACPTestServer(t, secret, stubACPBridge{
			open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
				return pipe, nil
			},
		}, nil)
		sess, err := cli.OpenACP(t.Context(), req)
		if err != nil {
			t.Fatalf("OpenACP: %v", err)
		}
		closedCtx, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		_ = sess.Close(closedCtx)
		_ = sess.Close(closedCtx)
		if time.Since(start) > time.Second {
			t.Fatal("Close blocked waiting on Recv")
		}
		deadline := time.Now().Add(2 * time.Second)
		for pipe.closes.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if pipe.closes.Load() != 1 || !pipe.closeHasDL.Load() || !pipe.closeLive.Load() {
			t.Fatalf("server close invariants violated: closes=%d deadline=%t live=%t", pipe.closes.Load(), pipe.closeHasDL.Load(), pipe.closeLive.Load())
		}
	})

	t.Run("deadline_setter_error_fails_closed", func(t *testing.T) {
		t.Parallel()
		var opens atomic.Int32
		_, cli := newACPTestServer(t, secret, stubACPBridge{
			open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
				opens.Add(1)
				return newPipeACPSession(), nil
			},
		}, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := WithOpenACPReadDeadline(r.Context(), func(time.Time) error {
					return errors.New("cannot set deadline")
				})
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		})
		if _, err := cli.OpenACP(t.Context(), req); err == nil || opens.Load() != 0 {
			t.Fatalf("setter failure must fail closed: err=%v opens=%d", err, opens.Load())
		}
	})

	t.Run("mismatched_ready_and_open_timeout", func(t *testing.T) {
		t.Parallel()
		_, cli := newH2CACPTestServer(t, secret, func(server *connect.Server) {
			operationsv1connect.RegisterWorkspaceOperationsServiceHandler(server, mismatchReadyHandler{})
		}, nil)
		if _, err := cli.OpenACP(t.Context(), req); err == nil {
			t.Fatal("accepted mismatched OpenACPReady init")
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, "agentcore.workspace_operation_unavailable")
		}
		initMsg, ok := encodeOpenACPInit(req)
		if !ok {
			t.Fatal("encodeOpenACPInit failed")
		}
		diffTurn := proto.CloneOf(initMsg)
		diffTurn.ExpectedTurnClock++
		diffRevert := proto.CloneOf(initMsg)
		diffRevert.ExpectedRevertClock++
		for name, badReady := range map[string]*operationsv1.OpenACPInit{
			"turn_clock":   diffTurn,
			"revert_clock": diffRevert,
		} {
			resp := &operationsv1.OpenACPResponse{Body: &operationsv1.OpenACPResponse_Ready{Ready: &operationsv1.OpenACPReady{Init: badReady}}}
			if validOpenACPReady(resp, initMsg) {
				t.Errorf("validOpenACPReady accepted mismatched %s", name)
			}
		}

		// Caller open timeout aborts handshake when server never responds with ready.
		stallCtx, cancelStall := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancelStall()
		_, stallCli := newACPTestServer(t, secret, stubACPBridge{
			open: func(ctx context.Context, _ sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}, nil)
		if _, err := stallCli.OpenACP(stallCtx, req); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled OpenACP err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("close_defers_stream_close_while_send_active", func(t *testing.T) {
		t.Parallel()
		cancelCalled := make(chan struct{})
		sess := &remoteACPSession{
			// Leave stream zero-valued: calling stream.Close while sendActive would panic.
			cancel: func() { close(cancelCalled) },
			lines:  make(chan string),
			closed: make(chan struct{}),
		}
		sess.closeMu.Lock()
		sess.sendActive = true
		sess.closeMu.Unlock()

		// Real Close must cancel I/O immediately without blocking on sendMu or closing concurrently.
		if err := sess.Close(t.Context()); err != nil {
			t.Fatalf("Close err = %v, want nil", err)
		}
		select {
		case <-cancelCalled:
		default:
			t.Fatal("Close did not cancel I/O before deferring stream.Close")
		}
		sess.closeMu.Lock()
		deferred := sess.closeWanted && !sess.streamDone
		sess.sendActive = false
		if deferred {
			sess.streamDone = true
		}
		sess.closeMu.Unlock()
		if !deferred || !sess.isClosed() {
			t.Fatalf("deferred close invariants violated: deferred=%t closed=%t", deferred, sess.isClosed())
		}
	})
}

func (mismatchReadyHandler) OpenACP(_ context.Context, stream operationsv1connect.WorkspaceOperationsServiceOpenACPServerStream) error {
	if _, err := stream.Receive(); err != nil {
		return err
	}
	initMsg, _ := encodeOpenACPInit(testACPRequest())
	return stream.Send(&operationsv1.OpenACPResponse{
		Body: &operationsv1.OpenACPResponse_Ready{
			Ready: &operationsv1.OpenACPReady{Init: initMsg},
		},
	})
}

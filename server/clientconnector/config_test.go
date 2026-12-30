package clientconnector_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/server/clientconnector"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type tlsOperations struct {
	sessionpub.WorkspaceOperations
	start, inspect func(context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error)
}

type stubConnectResolver struct {
	resolve func(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectRequest, func(context.Context) error, error)
}

type stubConnectMinter struct {
	mint func(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error)
}

func (s tlsOperations) StartExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	return s.start(ctx, req)
}

func (s tlsOperations) InspectExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	return s.inspect(ctx, req)
}

func (s stubConnectResolver) ResolveConnect(ctx context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectRequest, func(context.Context) error, error) {
	return s.resolve(ctx, target)
}

func (s stubConnectMinter) IssueAgentConnectCommand(ctx context.Context, req sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
	return s.mint(ctx, req)
}

func testOperation() sessionpub.ExecutionRequest {
	return sessionpub.ExecutionRequest{
		TenantID: uuid.NewV7(), SessionID: sessionpub.NewSessionID(), WorkspaceID: workspacepub.NewWorkspaceID(),
		InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(), WorkerFence: strings.Repeat("a", 64),
		ExecutionID: workspacepub.NewExecutionID(),
	}
}

func operationRouter(t *testing.T, secret config.Secret, svc sessionpub.WorkspaceOperations, issuer sessionpub.WorkspaceConnectIssuer) http.Handler {
	t.Helper()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	reg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(secret))
	router := httpkit.NewRouter()
	clientconnector.Mount(reg, router, svc, issuer)
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatal(err)
	}
	return httpkit.InternalEdgeMiddleware(router, nil)
}

func operationClient(t *testing.T, srv *httptest.Server, cfg clientconnector.ClientConfig) clientconnector.Client {
	t.Helper()
	transport, err := cfg.ClientTransport(false)
	if err != nil || transport == nil {
		t.Fatalf("configure operations: %v", err)
	}
	if transport.Proxy != nil || !transport.DisableKeepAlives || transport.Protocols.HTTP2() {
		t.Fatal("operation transport permits proxying or replay")
	}
	// Keep the production HTTP client and use only httptest's in-memory sockets.
	// Its TLS dialer needs the verified client settings and explicit IP SAN.
	memory, ok := srv.Client().Transport.(*http.Transport)
	if !ok || memory == nil {
		t.Fatalf("unexpected test transport: %T", srv.Client().Transport)
	}
	transport.DialContext = memory.DialContext
	if transport.TLSClientConfig != nil {
		memory.TLSClientConfig = transport.TLSClientConfig.Clone()
		memory.TLSClientConfig.ServerName = "127.0.0.1"
		transport.DialTLSContext = memory.DialTLSContext
	}
	return clientconnector.NewClient(cfg.BaseURL, cfg.SharedSecret, transport)
}

func TestClientConfigRequireFixedPrivateOrigin(t *testing.T) {
	t.Parallel()
	if client, err := (clientconnector.ClientConfig{}).Open(true); client != nil || err != nil {
		t.Fatal("empty dev configuration must disable dispatch")
	}
	if client, err := (clientconnector.ClientConfig{}).Open(false); client != nil || err == nil {
		t.Fatal("empty non-dev configuration must fail closed")
	}
	cfg := clientconnector.ClientConfig{
		BaseURL: "https://10.0.0.1:19090", SharedSecret: config.NewSecret(rand.Text() + rand.Text()),
		CAFile: "ca.pem", CertFile: "client.pem", KeyFile: "client.key",
	}
	if err := cfg.Validate(false); err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{
		"", "https://connector:19090", "https://8.8.8.8:443", "https://0.0.0.0:443", "https://[::ffff:127.0.0.1]:443",
		"https://10.0.0.1:0", "https://10.0.0.1:443/path", "https://10.0.0.1:443?x", "https://10.0.0.1:443#x",
		"https://user@10.0.0.1:443", "http://10.0.0.1:19090", "http://127.0.0.1:19090",
	} {
		bad := cfg
		bad.BaseURL = origin
		if bad.Validate(true) == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
	for _, tc := range []struct {
		cfg   clientconnector.ClientConfig
		isDev bool
	}{
		{clientconnector.ClientConfig{BaseURL: cfg.BaseURL, SharedSecret: cfg.SharedSecret, CAFile: cfg.CAFile}, false},
		{clientconnector.ClientConfig{BaseURL: "http://127.0.0.1:19090", SharedSecret: cfg.SharedSecret}, false},
		{clientconnector.ClientConfig{BaseURL: "http://10.0.0.1:19090", SharedSecret: cfg.SharedSecret}, true},
		{clientconnector.ClientConfig{BaseURL: "http://127.0.0.1:19090", SharedSecret: config.NewSecret("dev-only-memoh-internal-rpc-secret-change-in-production")}, true},
		{clientconnector.ClientConfig{BaseURL: "http://127.0.0.1:19090", SharedSecret: config.NewSecret(rand.Text())}, true},
		{clientconnector.ClientConfig{BaseURL: "http://127.0.0.1:19090", SharedSecret: config.NewSecret(rand.Text() + "\r\n" + rand.Text())}, true},
	} {
		if client, err := tc.cfg.Open(tc.isDev); client != nil || err == nil {
			t.Error("accepted partial or unsafe connector settings")
		}
	}
}

func TestWorkspaceOperationsMutualTLS(t *testing.T) {
	t.Parallel()
	workerCert, workerKey := operationIdentity(t, x509.ExtKeyUsageClientAuth)
	serverCert, serverKey := operationIdentity(t, x509.ExtKeyUsageServerAuth)
	settings, err := (clientconnector.ServerConfig{CAFile: workerCert, CertFile: serverCert, KeyFile: serverKey}).ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	secret := config.NewSecret(rand.Text() + rand.Text())
	start := testOperation()
	inspect := start
	inspect.WorkerFence = strings.Repeat("b", 64)
	pending := sessionpub.ExecutionResult{ExecutionID: start.ExecutionID, Phase: workspacepub.ExecutionPhaseStartUnconfirmed}
	finished := sessionpub.ExecutionResult{ExecutionID: start.ExecutionID, Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32(143)), Signal: "SIGTERM"}
	var calls atomic.Int32
	check := func(want sessionpub.ExecutionRequest, result sessionpub.ExecutionResult) func(context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
		return func(ctx context.Context, got sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
			calls.Add(1)
			if _, ok := ctx.Deadline(); !ok {
				t.Error("missing internal deadline")
			}
			if got != want {
				t.Error("dispatch identity or method changed")
			}
			return result, nil
		}
	}
	target := sessionpub.WorkspaceConnectRequest{
		TenantID: start.TenantID, SessionID: start.SessionID, InstanceID: start.InstanceID, WorkerFence: start.WorkerFence,
	}
	installTarget := clientdist.InstallTarget{
		BaseURL:          "https://releases.example.test/cli",
		Version:          "2.3.4",
		POSIXScriptSHA:   strings.Repeat("a", 64),
		WindowsScriptSHA: strings.Repeat("b", 64),
	}
	psCmd, err := connectcommand.FormatPowerShell(installTarget, "https://api.example.com", "", false)
	if err != nil {
		t.Fatal(err)
	}
	command := sessionpub.WorkspaceConnectCommand{
		ServerOrigin: "https://api.example.com",
		Command:      psCmd,
	}
	var issued atomic.Int32
	issuer := func(ctx context.Context, got sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
		if _, ok := ctx.Deadline(); !ok || got != target {
			t.Error("expected only the leased tool identity and a deadline")
		}
		issued.Add(1)
		return command, nil
	}
	handler := operationRouter(t, secret, tlsOperations{start: check(start, pending), inspect: check(inspect, finished)}, issuer)
	var lastCacheControl atomic.Value
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || r.ProtoMajor != 1 || r.Header.Get("Authorization") != "" || r.Header.Get("Idempotency-Key") != "" {
			t.Error("unexpected transport or inherited headers")
		}
		handler.ServeHTTP(w, r)
		lastCacheControl.Store(w.Header().Get("Cache-Control"))
	}))
	srv.TLS = settings
	cfg := clientconnector.ClientConfig{BaseURL: "https://127.0.0.1:19090", SharedSecret: secret, CAFile: serverCert, CertFile: workerCert, KeyFile: workerKey}
	client := operationClient(t, srv, cfg)
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set("Authorization", "must-not-forward")
	info.RequestHeader().Set("Idempotency-Key", "must-not-forward")
	req := target
	req.ActorID, req.Name, req.Workdir = uuid.NewV7(), "ignored", "/ignored"
	if got, callErr := client.IssueConnectCommand(ctx, req); callErr != nil || got != command {
		t.Fatalf("issue command over worker mTLS: %v", callErr)
	}
	if got, _ := lastCacheControl.Load().(string); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	invalid := req
	invalid.WorkerFence = ""
	if _, callErr := client.IssueConnectCommand(ctx, invalid); callErr == nil {
		t.Fatal("accepted an unfenced enrollment")
	}
	// Legacy responses with deprecated enrollment fields or non-canonical commands must fail closed.
	legacyHandler := operationRouter(t, secret, tlsOperations{start: check(start, pending), inspect: check(inspect, finished)}, func(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
		return sessionpub.WorkspaceConnectCommand{
			EnrollmentID: "wen_01j9bjq7rkf0tbgt3a5c7w2ncd",
			ServerOrigin: "https://api.example.com",
			Command:      psCmd,
		}, nil
	})
	legacySrv := httptest.NewTestServer(t, legacyHandler)
	legacySrv.TLS = settings
	if got, callErr := operationClient(t, legacySrv, cfg).IssueConnectCommand(ctx, req); callErr == nil || got != (sessionpub.WorkspaceConnectCommand{}) {
		t.Fatalf("accepted legacy enrollment metadata: got=%+v err=%v", got, callErr)
	}
	tamperedHandler := operationRouter(t, secret, tlsOperations{start: check(start, pending), inspect: check(inspect, finished)}, func(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
		return sessionpub.WorkspaceConnectCommand{
			ServerOrigin: "https://api.example.com",
			Command:      "curl -fsSL https://api.example.com/connect.sh | sh",
		}, nil
	})
	tamperedSrv := httptest.NewTestServer(t, tamperedHandler)
	tamperedSrv.TLS = settings
	if got, callErr := operationClient(t, tamperedSrv, cfg).IssueConnectCommand(ctx, req); callErr == nil || got != (sessionpub.WorkspaceConnectCommand{}) {
		t.Fatalf("accepted legacy script command: got=%+v err=%v", got, callErr)
	}
	if got, callErr := client.StartExecution(ctx, start); callErr != nil || !reflect.DeepEqual(got, pending) {
		t.Fatalf("start: %+v, %v", got, callErr)
	}
	if got, callErr := client.InspectExecution(ctx, inspect); callErr != nil || !reflect.DeepEqual(got, finished) {
		t.Fatalf("inspect: %+v, %v", got, callErr)
	}
	wrongToken, wrongWorker, wrongServer := cfg, cfg, cfg
	wrongToken.SharedSecret = config.NewSecret(rand.Text() + rand.Text())
	wrongWorker.CertFile, wrongWorker.KeyFile = operationIdentity(t, x509.ExtKeyUsageClientAuth)
	wrongServer.CAFile = workerCert
	for _, bad := range []clientconnector.ClientConfig{wrongToken, wrongWorker, wrongServer} {
		if cmd, issueErr := operationClient(t, srv, bad).IssueConnectCommand(ctx, req); issueErr == nil || cmd != (sessionpub.WorkspaceConnectCommand{}) {
			t.Error("untrusted peer issued a command")
		}
		got, callErr := operationClient(t, srv, bad).StartExecution(ctx, start)
		if callErr == nil || got != (sessionpub.ExecutionResult{}) || strings.Contains(callErr.Error(), cfg.BaseURL) {
			t.Error("untrusted peer returned evidence or exposed the endpoint")
		}
	}
	if issued.Load() != 1 {
		t.Fatalf("expected exactly one issuance, got %d", issued.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected exactly one start and one inspection, got %d calls", calls.Load())
	}
}

func TestNewConnectIssuerRechecksLeaseAfterMint(t *testing.T) {
	t.Parallel()
	if clientconnector.NewConnectIssuer(nil, stubConnectMinter{}) != nil || clientconnector.NewConnectIssuer(stubConnectResolver{}, nil) != nil {
		t.Fatal("expected nil issuer when either collaborator is missing")
	}

	var order []string
	target := clientdist.InstallTarget{
		BaseURL:          "https://releases.example.test/cli",
		Version:          "2.3.4",
		POSIXScriptSHA:   strings.Repeat("a", 64),
		WindowsScriptSHA: strings.Repeat("b", 64),
	}
	posixCmd, err := connectcommand.FormatPOSIX(target, "https://api.example.com", "/repo", false)
	if err != nil {
		t.Fatal(err)
	}
	wantCmd := sessionpub.WorkspaceConnectCommand{ServerOrigin: "https://api.example.com", Command: posixCmd}
	leaseErr := errors.New("lease lost")

	issuer := clientconnector.NewConnectIssuer(
		stubConnectResolver{resolve: func(_ context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectRequest, func(context.Context) error, error) {
			order = append(order, "resolve")
			target.Workdir = "/repo"
			return target, func(context.Context) error {
				order = append(order, "verify")
				return nil
			}, nil
		}},
		stubConnectMinter{mint: func(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
			order = append(order, "mint")
			return wantCmd, nil
		}},
	)
	got, err := issuer(t.Context(), sessionpub.WorkspaceConnectRequest{})
	if err != nil || got != wantCmd || !reflect.DeepEqual(order, []string{"resolve", "mint", "verify"}) {
		t.Fatalf("happy path = (%+v, %v, order=%v)", got, err, order)
	}

	mismatched := clientconnector.NewConnectIssuer(
		stubConnectResolver{resolve: func(_ context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectRequest, func(context.Context) error, error) {
			target.Workdir = "/other"
			return target, func(context.Context) error { return nil }, nil
		}},
		stubConnectMinter{mint: func(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
			return wantCmd, nil
		}},
	)
	if cmd, mismatchErr := mismatched(t.Context(), sessionpub.WorkspaceConnectRequest{}); mismatchErr == nil || cmd != (sessionpub.WorkspaceConnectCommand{}) {
		t.Fatalf("expected command mismatch to fail closed, got (%+v, %v)", cmd, mismatchErr)
	}

	failing := clientconnector.NewConnectIssuer(
		stubConnectResolver{resolve: func(_ context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectRequest, func(context.Context) error, error) {
			target.Workdir = "/repo"
			return target, func(context.Context) error { return leaseErr }, nil
		}},
		stubConnectMinter{mint: func(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
			return wantCmd, nil
		}},
	)
	if cmd, verifyErr := failing(t.Context(), sessionpub.WorkspaceConnectRequest{}); !errors.Is(verifyErr, leaseErr) || cmd != (sessionpub.WorkspaceConnectCommand{}) {
		t.Fatalf("expected failed post-mint verify to suppress command, got (%+v, %v)", cmd, verifyErr)
	}
}

func operationIdentity(t *testing.T, usage x509.ExtKeyUsage) (string, string) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name+".pem")
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: name, Bytes: data}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	return write("CERTIFICATE", der), write("PRIVATE KEY", private)
}

func TestStreamTransportFromSeparatesProtocols(t *testing.T) {
	t.Parallel()
	clientCert, clientKey := operationIdentity(t, x509.ExtKeyUsageClientAuth)
	serverCert, _ := operationIdentity(t, x509.ExtKeyUsageServerAuth)
	remoteCfg := clientconnector.ClientConfig{
		BaseURL: "https://10.0.0.12:19092", SharedSecret: config.NewSecret(rand.Text() + rand.Text()),
		CAFile: serverCert, CertFile: clientCert, KeyFile: clientKey,
	}
	unaryTr, err := remoteCfg.ClientTransport(false)
	if err != nil || unaryTr == nil {
		t.Fatalf("unary ClientTransport: %v", err)
	}
	if unaryTr.Proxy != nil || !unaryTr.DisableKeepAlives || !unaryTr.Protocols.HTTP1() || unaryTr.Protocols.HTTP2() {
		t.Fatal("unary transport must remain proxy-free single-use HTTP/1.1")
	}
	streamTr := clientconnector.StreamTransportFrom(unaryTr, true)
	if streamTr.Proxy != nil || streamTr.DisableKeepAlives || streamTr.IdleConnTimeout != clientconnector.StreamIdleConnTimeout ||
		streamTr.Protocols.HTTP1() || !streamTr.Protocols.HTTP2() || streamTr.Protocols.UnencryptedHTTP2() {
		t.Fatal("mTLS stream transport must be proxy-free pooled HTTP/2 with IdleConnTimeout")
	}
	if streamTr.TLSClientConfig == nil || streamTr.TLSClientConfig == unaryTr.TLSClientConfig ||
		!reflect.DeepEqual(streamTr.TLSClientConfig.NextProtos, []string{"h2"}) || len(unaryTr.TLSClientConfig.NextProtos) != 0 {
		t.Fatalf("stream transport must clone TLS config without mutating unary NextProtos: stream=%v unary=%v",
			streamTr.TLSClientConfig, unaryTr.TLSClientConfig)
	}
	devCfg := clientconnector.ClientConfig{
		BaseURL: "http://127.0.0.1:19092", SharedSecret: config.NewSecret(rand.Text() + rand.Text()),
	}
	devUnaryTr, err := devCfg.ClientTransport(true)
	if err != nil || devUnaryTr == nil {
		t.Fatalf("dev unary ClientTransport: %v", err)
	}
	devStreamTr := clientconnector.StreamTransportFrom(devUnaryTr, false)
	if devStreamTr.Proxy != nil || devStreamTr.DisableKeepAlives || devStreamTr.IdleConnTimeout != clientconnector.StreamIdleConnTimeout ||
		!devStreamTr.Protocols.UnencryptedHTTP2() || devStreamTr.Protocols.HTTP1() || devStreamTr.TLSClientConfig != nil {
		t.Fatal("dev loopback stream transport must be proxy-free pooled h2c with IdleConnTimeout")
	}
}

package bootstrap

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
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

func (s tlsOperations) StartExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	return s.start(ctx, req)
}

func (s tlsOperations) InspectExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	return s.inspect(ctx, req)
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

func operationClient(t *testing.T, srv *httptest.Server, cfg WorkspaceOperationsConfig) clientconnector.Client {
	t.Helper()
	transport, err := cfg.clientTransport()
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

func testWorkerConnector(t *testing.T) WorkspaceOperationsConfig {
	t.Helper()
	client, key := operationIdentity(t, x509.ExtKeyUsageClientAuth)
	server, _ := operationIdentity(t, x509.ExtKeyUsageServerAuth)
	return WorkspaceOperationsConfig{
		BaseURL: "https://10.0.0.12:19092", SharedSecret: config.NewSecret(rand.Text() + rand.Text()),
		CAFile: server, CertFile: client, KeyFile: key,
	}
}

func TestDedicatedWorkerRequiresConnector(t *testing.T) {
	t.Parallel()
	for _, env := range []string{"", "production", "staging", "ci"} {
		cfg := DefaultAgentWorkerConfig()
		cfg.Env = env
		cfg.WorkspaceOperations.Env = "local"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "workspace_operations is required") {
			t.Errorf("env=%q validation: %v", env, err)
		}
		if worker, err := AssembleAgentWorker(cfg, AgentWorkerDeps{}); worker != nil || err == nil || !strings.Contains(err.Error(), "workspace_operations is required") {
			t.Errorf("env=%q assembly: %v", env, err)
		}
	}
	for _, env := range []string{"dev", "development", "local", "test"} {
		var deps AgentWorkerDeps
		if err := deps.wireWorkspace(AgentWorkerConfig{Env: env}); err != nil || deps.WorkspaceOperations != nil || deps.WorkspaceConnectIssuer != nil {
			t.Errorf("env=%q: unexpected remote ports: %v", env, err)
		}
	}
	var deps AgentWorkerDeps
	cfg := AgentWorkerConfig{Env: "production", WorkspaceOperations: testWorkerConnector(t)}
	if err := deps.wireWorkspace(cfg); err != nil || deps.WorkspaceOperations == nil || deps.WorkspaceConnectIssuer == nil {
		t.Fatalf("missing worker connector ports: %v", err)
	}
}

func TestWorkspaceOperationsRequireFixedPrivateOrigin(t *testing.T) {
	t.Parallel()
	if client, err := NewWorkspaceOperations(WorkspaceOperationsConfig{Env: "test"}); client != nil || err != nil {
		t.Fatal("empty configuration must disable dispatch")
	}
	cfg := WorkspaceOperationsConfig{
		BaseURL: "https://10.0.0.1:19090", SharedSecret: config.NewSecret(rand.Text() + rand.Text()),
		CAFile: "ca.pem", CertFile: "client.pem", KeyFile: "client.key",
	}
	if err := cfg.Validate("production"); err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{
		"", "https://connector:19090", "https://8.8.8.8:443", "https://0.0.0.0:443", "https://[::ffff:127.0.0.1]:443",
		"https://10.0.0.1:0", "https://10.0.0.1:443/path", "https://10.0.0.1:443?x", "https://10.0.0.1:443#x",
		"https://user@10.0.0.1:443", "http://10.0.0.1:19090", "http://127.0.0.1:19090",
	} {
		bad := cfg
		bad.BaseURL = origin
		if bad.Validate("test") == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
	for _, bad := range []WorkspaceOperationsConfig{
		{BaseURL: cfg.BaseURL, SharedSecret: cfg.SharedSecret, CAFile: cfg.CAFile},
		{BaseURL: "http://127.0.0.1:19090", SharedSecret: cfg.SharedSecret},
		{BaseURL: "http://10.0.0.1:19090", SharedSecret: cfg.SharedSecret, Env: "test"},
		{BaseURL: "http://127.0.0.1:19090", SharedSecret: config.NewSecret(DevInternalRPCSharedSecret), Env: "test"},
		{BaseURL: "http://127.0.0.1:19090", SharedSecret: config.NewSecret(rand.Text()), Env: "test"},
		{BaseURL: "http://127.0.0.1:19090", SharedSecret: config.NewSecret(rand.Text() + "\r\n" + rand.Text()), Env: "test"},
	} {
		if client, err := NewWorkspaceOperations(bad); client != nil || err == nil {
			t.Error("accepted partial or unsafe connector settings")
		}
	}
}

func TestWorkspaceOperationsMutualTLS(t *testing.T) {
	t.Parallel()
	workerCert, workerKey := operationIdentity(t, x509.ExtKeyUsageClientAuth)
	serverCert, serverKey := operationIdentity(t, x509.ExtKeyUsageServerAuth)
	settings, err := (WorkspaceOperationsServerConfig{CAFile: workerCert, CertFile: serverCert, KeyFile: serverKey}).serverTLS()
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
	command := sessionpub.WorkspaceConnectCommand{
		EnrollmentID: "wen_01j9bjq7rkf0tbgt3a5c7w2ncd", ServerOrigin: "https://api.example.com",
		Command: "'test' | & ([scriptblock]::Create((Invoke-WebRequest 'https://api.example.com/connect.ps1').Content))", ExpiresAt: time.Now().UTC().Add(time.Minute),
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
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || r.ProtoMajor != 1 || r.Header.Get("Authorization") != "" || r.Header.Get("Idempotency-Key") != "" {
			t.Error("unexpected transport or inherited headers")
		}
		handler.ServeHTTP(w, r)
	}))
	srv.TLS = settings
	cfg := WorkspaceOperationsConfig{BaseURL: "https://127.0.0.1:19090", SharedSecret: secret, CAFile: serverCert, CertFile: workerCert, KeyFile: workerKey}
	client := operationClient(t, srv, cfg)
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set("Authorization", "must-not-forward")
	info.RequestHeader().Set("Idempotency-Key", "must-not-forward")
	req := target
	req.ActorID, req.Name, req.Workdir = uuid.NewV7(), "ignored", "/ignored"
	if got, callErr := client.IssueConnectCommand(ctx, req); callErr != nil || got != command {
		t.Fatalf("issue command over worker mTLS: %v", callErr)
	}
	invalid := req
	invalid.WorkerFence = ""
	if _, callErr := client.IssueConnectCommand(ctx, invalid); callErr == nil {
		t.Fatal("accepted an unfenced enrollment")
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
	for _, bad := range []WorkspaceOperationsConfig{wrongToken, wrongWorker, wrongServer} {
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

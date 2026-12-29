package cliapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	testTeamID    = "tnt_01j9bjq7rkf0tbgt3a5c7w2ncd"
	testPairingID = "wpr_01j9bjq7rkf0tbgt3a5c7w2nce"
	testUserCode  = "ABCD2345EFGH"
	testFormatted = "ABCD-2345-EFGH"
	testPairEnv   = "test"
)

type fakePairingServer struct {
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler

	mu           sync.Mutex
	startCalls   int
	pollCalls    int
	cancelCalls  int
	lastStart    *workspacev1.StartPairingRequest
	polls        []*workspacev1.PollPairingRequest
	lastCancel   *workspacev1.CancelPairingRequest
	onStart      func(context.Context, *workspacev1.StartPairingRequest) (*workspacev1.StartPairingResponse, error)
	onPoll       func(int, *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error)
	onCancel     func(*workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error)
	onRedeem     func(*workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error)
	userCodeSeen atomic.Bool
}

func (f *fakePairingServer) RedeemConnectToken(_ context.Context, req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
	f.mu.Lock()
	fn := f.onRedeem
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	cred, _, _, err := crypto.GenerateStructuredToken("mc_wk_"+testPairEnv, 0)
	if err != nil {
		return nil, err
	}
	name := req.GetName()
	if name == "" {
		name = "enrolled-box"
	}
	return &workspacev1.RedeemConnectTokenResponse{
		WorkspaceId:     testWorkspace,
		WorkspaceName:   name,
		TenantId:        testTeamID,
		CredentialToken: cred,
	}, nil
}

func (f *fakePairingServer) StartPairing(ctx context.Context, req *workspacev1.StartPairingRequest) (*workspacev1.StartPairingResponse, error) {
	f.mu.Lock()
	f.startCalls++
	f.lastStart = req
	fn := f.onStart
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &workspacev1.StartPairingResponse{
		PairingId:   testPairingID,
		UserCode:    testUserCode,
		Environment: testPairEnv,
		ExpiresAt:   timestamppb.New(time.Now().Add(10 * time.Minute)),
	}, nil
}

func (f *fakePairingServer) PollPairing(_ context.Context, req *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
	f.mu.Lock()
	f.pollCalls++
	call := f.pollCalls
	f.polls = append(f.polls, req)
	fn := f.onPoll
	f.mu.Unlock()
	if fn != nil {
		return fn(call, req)
	}
	if call == 1 {
		return &workspacev1.PollPairingResponse{
			Pairing: &workspacev1.WorkspacePairing{
				PairingId: testPairingID,
				Status:    workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
				ExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute)),
			},
		}, nil
	}
	return &workspacev1.PollPairingResponse{
		Pairing: &workspacev1.WorkspacePairing{
			PairingId:   testPairingID,
			Status:      workspacev1.PairingStatus_PAIRING_STATUS_APPROVED,
			ExpiresAt:   timestamppb.New(time.Now().Add(10 * time.Minute)),
			WorkspaceId: testWorkspace,
		},
	}, nil
}

func (f *fakePairingServer) CancelPairing(_ context.Context, req *workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error) {
	f.mu.Lock()
	f.cancelCalls++
	f.lastCancel = req
	fn := f.onCancel
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return &workspacev1.CancelPairingResponse{
		Pairing: &workspacev1.WorkspacePairing{
			PairingId: testPairingID,
			Status:    workspacev1.PairingStatus_PAIRING_STATUS_CANCELLED,
			ExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute)),
		},
	}, nil
}

func newTLSPairingServer(t *testing.T, svc *fakePairingServer) *httptest.Server {
	t.Helper()
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func connectTestRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: private test fixture directory.
			t.Fatal(err)
		}
	}
	return dir
}

func newTestConnectFixture(t *testing.T, srv *httptest.Server) (connectDeps, string, string, string) {
	t.Helper()
	root := connectTestRoot(t)
	installRoot := filepath.Join(root, "install")
	launcher := filepath.Join(installRoot, "bin", "memoh"+exeSuffix)
	if err := os.MkdirAll(filepath.Dir(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("launcher-fixture"), 0o700); err != nil { //nolint:gosec // G306: private test launcher fixture must be executable by its owner.
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(root, "config")
	if err := os.Mkdir(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	xdgHome := filepath.Join(root, "xdg")
	if err := os.Mkdir(xdgHome, 0o700); err != nil {
		t.Fatal(err)
	}
	env := configEnv{"XDG_CONFIG_HOME": xdgHome}
	deps := connectDeps{
		ctx:          func() (context.Context, context.CancelFunc) { return context.WithCancel(t.Context()) },
		sleep:        func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		pollInterval: time.Millisecond,
		maxWait:      maxPairingWait,
		lookupEnv:    env.lookup,
		toolAlias:    func() bool { return false },
		launcher:     func() string { return launcher },
		pinLauncher:  service.PinLauncher,
		configDir:    func() (string, error) { return cfgDir, nil },
		getwd:        func() (string, error) { return project, nil },
		currentUser:  func() string { return "alice (uid=1000)" },
		isTTY:        func(any) bool { return true },
		transport: func(string) http.RoundTripper {
			if srv != nil {
				return srv.Client().Transport
			}
			return http.DefaultTransport
		},
		handoff: func(_ string, _ *service.Executable, _ []string, _ config, _ io.Writer) int {
			return clikit.ExitOK
		},
	}
	return deps, launcher, project, cfgDir
}

func TestConnectFlagsNormalizeHTTPSOriginAndRejectUnsafeValues(t *testing.T) {
	opts, err := connectFlags([]string{"--server", "HTTPS://MEMOH.EXAMPLE.COM:443/", "--team", testTeamID}, io.Discard)
	if err != nil || opts.server != "https://memoh.example.com" || opts.tenantID != testTeamID {
		t.Fatalf("connectFlags = (%+v, %v), want normalized HTTPS origin and team", opts, err)
	}
	if _, err = connectFlags([]string{"--server", "https://example.com", "--team", testTeamID, "--scope", "other"}, io.Discard); err == nil {
		t.Fatal("accepted unknown ownership")
	}
	teamOpts, err := connectFlags([]string{"--server", "https://example.com", "--team", testTeamID, "--scope", "tenant"}, io.Discard)
	if err != nil || teamOpts.scope == opts.scope {
		t.Fatal("expected explicit shared scope", err)
	}
	httpOpts, err := connectFlags([]string{"--server", "HTTP://LOCALHOST:3029/", "--team", testTeamID}, io.Discard)
	if err != nil || httpOpts.server != "http://localhost:3029" || httpOpts.tenantID != testTeamID {
		t.Fatalf("connectFlags(http) = (%+v, %v), want normalized HTTP origin and team", httpOpts, err)
	}
	enrToken, _, _, err := crypto.GenerateStructuredToken("mc_enr_"+testPairEnv, 0)
	if err != nil {
		t.Fatal(err)
	}
	tokOpts, err := connectFlags([]string{"--server", "http://127.0.0.1:18080/", "--token", enrToken, "--name", "dev-mac", "--workdir", "/tmp"}, io.Discard)
	if err != nil || tokOpts.server != "http://127.0.0.1:18080" || tokOpts.token != enrToken || tokOpts.name != "dev-mac" || tokOpts.workdir != "/tmp" || tokOpts.noFiles {
		t.Fatalf("connectFlags(token) = (%+v, %v), want normalized token enroll options", tokOpts, err)
	}
	for _, bad := range []string{
		"ftp://memoh.example.com",
		"http://0.0.0.0:18080",
		"https://user:secret@memoh.example.com",
		"https://memoh.example.com/api",
		"https://memoh.example.com?team=1",
		"https://memoh.example.com#frag",
	} {
		_, err = connectFlags([]string{"--server", bad, "--team", testTeamID}, io.Discard)
		if clikit.ExitCode(err) != clikit.ExitUsage || strings.Contains(err.Error(), "secret") {
			t.Errorf("connectFlags(%q) = %v, want sanitized ExitUsage", bad, err)
		}
	}
}

func TestConnectFlagsRejectForbiddenAndAutoConfirmFlags(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--server", "https://example.com"},
		{"--team", testTeamID},
		{"--server", "https://example.com", "--team", "wrk_01j9bjq7rkf0tbgt3a5c7w2ncd"},
		{"--server", "https://example.com", "--team", strings.ToUpper(testTeamID)},
		{"--server", "https://example.com", "--team", testTeamID, "--yes"},
		{"--server", "https://example.com", "--team", testTeamID, "-y"},
		{"--server", "https://example.com", "--team", testTeamID, "--auto-confirm"},
		{"--server", "https://example.com", "--team", testTeamID, "--non-interactive"},
		{"--server", "https://example.com", "--team", testTeamID, "--file-root", "/tmp"},
		{"--server", "https://example.com", "--team", testTeamID, "--state-dir", "/tmp"},
		{"--server", "https://example.com", "--team", testTeamID, "--workspace", testWorkspace},
		{"--server", "https://example.com", "--team", testTeamID, "--profile", "default"},
		{"--server", "https://example.com", "--team", testTeamID, "--token", privateDetail},
		{"--server", "https://example.com", "--token", privateDetail},
		{"--server", "https://example.com", "--team", testTeamID, "extra"},
	} {
		_, err := connectFlags(args, io.Discard)
		if clikit.ExitCode(err) != clikit.ExitUsage {
			t.Errorf("connectFlags(%q) exit = %d (%v), want ExitUsage", args, clikit.ExitCode(err), err)
		}
		if err != nil && strings.Contains(err.Error(), privateDetail) {
			t.Errorf("connectFlags(%q) leaked token in %v", args, err)
		}
	}
}

func TestConnectRefusesUnsafeEnvironments(t *testing.T) {
	svc := &fakePairingServer{}
	srv := newTLSPairingServer(t, svc)
	args := []string{"--server", srv.URL, "--team", testTeamID}

	t.Run("standalone core prints help", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.launcher = func() string { return "" }
		if code := runConnectWithDeps([]string{"--help"}, strings.NewReader(""), io.Discard, io.Discard, deps); code != clikit.ExitOK {
			t.Fatalf("exit = %d, want ExitOK", code)
		}
	})
	t.Run("tool alias", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.toolAlias = func() bool { return true }
		var stderr bytes.Buffer
		if code := runConnectWithDeps(args, strings.NewReader("\nyes\n"), io.Discard, &stderr, deps); code != clikit.ExitConfig {
			t.Fatalf("exit = %d, want ExitConfig", code)
		}
	})
	t.Run("tool socket env even empty", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.lookupEnv = configEnv{toolipc.SocketEnv: ""}.lookup
		if code := runConnectWithDeps(args, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig {
			t.Fatalf("exit = %d, want ExitConfig", code)
		}
	})
	t.Run("no profile env without tool socket", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.lookupEnv = configEnv{noProfileEnv: "1"}.lookup
		if code := runConnectWithDeps(args, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig {
			t.Fatalf("exit = %d, want ExitConfig", code)
		}
	})
	t.Run("token env even empty", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.lookupEnv = configEnv{tokenEnv: ""}.lookup
		if code := runConnectWithDeps(args, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig {
			t.Fatalf("exit = %d, want ExitConfig", code)
		}
	})
	t.Run("non-interactive terminal", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.isTTY = func(any) bool { return false }
		if code := runConnectWithDeps(args, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig {
			t.Fatalf("exit = %d, want ExitConfig", code)
		}
	})
	t.Run("missing launcher", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.launcher = func() string { return "" }
		if code := runConnectWithDeps(args, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig {
			t.Fatalf("exit = %d, want ExitConfig", code)
		}
	})
	t.Run("stored credential in profile", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		xdg := t.TempDir()
		writeProfile(t, xdg, 0o600, privateDetail)
		deps.lookupEnv = configEnv{"XDG_CONFIG_HOME": xdg}.lookup
		var stderr bytes.Buffer
		if code := runConnectWithDeps(args, strings.NewReader("\nyes\n"), io.Discard, &stderr, deps); code != clikit.ExitConfig || strings.Contains(stderr.String(), privateDetail) {
			t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
		}
	})
	if svc.startCalls != 0 {
		t.Fatalf("StartPairing called %d times, want 0", svc.startCalls)
	}
}

func TestConnectConfirmationAndDirectoryValidation(t *testing.T) {
	svc := &fakePairingServer{}
	srv := newTLSPairingServer(t, svc)
	args := []string{"--server", srv.URL, "--team", testTeamID}

	t.Run("cancel on empty confirmation", func(t *testing.T) {
		deps, _, _, cfgDir := newTestConnectFixture(t, srv)
		var out bytes.Buffer
		if code := runConnectWithDeps(args, strings.NewReader("\n\n"), &out, io.Discard, deps); code != clikit.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if svc.startCalls != 0 || !strings.Contains(out.String(), "canceled") {
			t.Fatalf("expected clean cancellation without StartPairing: calls=%d out=%q", svc.startCalls, out.String())
		}
		entries, err := os.ReadDir(cfgDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("state dir created despite cancel: entries=%v err=%v", entries, err)
		}
	})

	t.Run("reject relative directory", func(t *testing.T) {
		deps, _, _, _ := newTestConnectFixture(t, srv)
		if code := runConnectWithDeps(args, strings.NewReader("relative/path\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitUsage {
			t.Fatalf("exit = %d, want ExitUsage", code)
		}
	})

	t.Run("reject directory containing launcher", func(t *testing.T) {
		deps, launcher, _, _ := newTestConnectFixture(t, srv)
		installRoot := filepath.Dir(filepath.Dir(launcher))
		if code := runConnectWithDeps(args, strings.NewReader(installRoot+"\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig {
			t.Fatalf("exit = %d, want ExitConfig", code)
		}
	})
}

func TestConnectPairingHappyPathAndNoSecretLeak(t *testing.T) {
	var out bytes.Buffer
	svc := &fakePairingServer{}
	svc.onPoll = func(call int, _ *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
		if call == 1 {
			// The user code must never be displayed before the first poll succeeds.
			if strings.Contains(out.String(), testUserCode) || strings.Contains(out.String(), testFormatted) {
				svc.userCodeSeen.Store(true)
			}
			return &workspacev1.PollPairingResponse{
				Pairing: &workspacev1.WorkspacePairing{
					PairingId: testPairingID,
					Status:    workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
					ExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute)),
				},
			}, nil
		}
		if call == 2 {
			// After the first poll succeeds, the formatted code must be shown.
			if !strings.Contains(out.String(), testFormatted) {
				return nil, connectrpc.NewError(connectrpc.CodeInternal, "user code was not shown after first poll")
			}
			return &workspacev1.PollPairingResponse{
				Pairing: &workspacev1.WorkspacePairing{
					PairingId: testPairingID,
					Status:    workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
					ExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute)),
				},
			}, nil
		}
		return &workspacev1.PollPairingResponse{
			Pairing: &workspacev1.WorkspacePairing{
				PairingId:   testPairingID,
				Status:      workspacev1.PairingStatus_PAIRING_STATUS_APPROVED,
				ExpiresAt:   timestamppb.New(time.Now().Add(10 * time.Minute)),
				WorkspaceId: testWorkspace,
			},
		}, nil
	}

	srv := newTLSPairingServer(t, svc)
	deps, launcher, project, cfgDir := newTestConnectFixture(t, srv)

	var gotLauncher string
	var gotArgs []string
	var gotCfg config
	handoffCalled := false
	deps.handoff = func(l string, pinned *service.Executable, canonicalArgs []string, cfg config, _ io.Writer) int {
		handoffCalled = true
		gotLauncher = l
		if requirePinnedLauncher && pinned == nil {
			t.Error("expected pinned launcher on POSIX")
		}
		gotArgs = slices.Clone(canonicalArgs)
		gotCfg = cfg
		return clikit.ExitOK
	}

	var stderr bytes.Buffer
	code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), &out, &stderr, deps)
	if code != clikit.ExitOK || !handoffCalled {
		t.Fatalf("exit=%d handoff=%t stderr=%q out=%q", code, handoffCalled, stderr.String(), out.String())
	}
	if svc.userCodeSeen.Load() {
		t.Fatal("user code was displayed before first PollPairing succeeded")
	}
	if svc.startCalls != 1 || svc.pollCalls != 3 || svc.cancelCalls != 0 {
		t.Fatalf("unexpected RPC counts: start=%d poll=%d cancel=%d", svc.startCalls, svc.pollCalls, svc.cancelCalls)
	}
	if svc.lastStart.GetTenantId() != testTeamID || len(svc.lastStart.GetProofSha256()) != sha256.Size {
		t.Fatalf("invalid StartPairing request: tenant=%q digestLen=%d", svc.lastStart.GetTenantId(), len(svc.lastStart.GetProofSha256()))
	}

	first := svc.polls[0]
	if len(first.GetProof()) != pairingProofBytes {
		t.Fatalf("proof length = %d, want %d", len(first.GetProof()), pairingProofBytes)
	}
	if got := sha256.Sum256(first.GetProof()); !bytes.Equal(got[:], svc.lastStart.GetProofSha256()) {
		t.Fatal("proof digest mismatch between StartPairing and PollPairing")
	}
	for i, req := range svc.polls {
		if req.GetTenantId() != testTeamID || req.GetPairingId() != testPairingID ||
			!bytes.Equal(req.GetProof(), first.GetProof()) ||
			!bytes.Equal(req.GetTokenSha256(), first.GetTokenSha256()) ||
			req.GetTokenPrefix() != first.GetTokenPrefix() {
			t.Fatalf("poll %d differed from first poll", i+1)
		}
	}

	prefix, ok := crypto.VerifyStructuredTokenCRC32(gotCfg.token)
	if !ok || prefix != "mc_wk_"+testPairEnv {
		t.Fatalf("handoff token has invalid format/prefix: %q ok=%t", prefix, ok)
	}
	tokenSum := sha256.Sum256([]byte(gotCfg.token))
	if !bytes.Equal(tokenSum[:], first.GetTokenSha256()) {
		t.Fatal("handoff token digest does not match PollPairing token_sha256")
	}
	if !strings.HasPrefix(gotCfg.token, first.GetTokenPrefix()) || !strings.HasPrefix(first.GetTokenPrefix(), "mc_wk_"+testPairEnv+"_") {
		t.Fatal("token_prefix does not match generated token")
	}

	if gotLauncher != launcher {
		t.Fatalf("handoff launcher = %q, want %q", gotLauncher, launcher)
	}
	wantArgs := []string{"--server", srv.URL, "--workspace", testWorkspace, "--state-dir", gotCfg.stateDir, "--workdir", project, "--file-root", project}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("canonical args = %q, want %q", gotArgs, wantArgs)
	}
	if gotCfg.fileRoot != project {
		t.Fatalf("file access must be enabled by default for project, got %q want %q", gotCfg.fileRoot, project)
	}
	if !strings.HasPrefix(gotCfg.stateDir, filepath.Join(cfgDir, appName)+string(filepath.Separator)) {
		t.Fatalf("stateDir %q not inside private config dir %q", gotCfg.stateDir, cfgDir)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Lstat(gotCfg.stateDir)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("stateDir mode/type invalid: info=%v err=%v", info, err)
		}
	}
	if strings.Contains(out.String(), gotCfg.token) || strings.Contains(stderr.String(), gotCfg.token) ||
		strings.Contains(out.String(), "mc_wk_") || strings.Contains(stderr.String(), "mc_wk_") {
		t.Fatal("machine credential leaked to output")
	}
}

func TestConnectFirstPollFailureHidesCodeCancelsAndCleansStateDir(t *testing.T) {
	svc := &fakePairingServer{}
	svc.onPoll = func(int, *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
		return nil, connectrpc.NewError(connectrpc.CodeFailedPrecondition, "rejected "+testUserCode+" mc_wk_leak")
	}
	srv := newTLSPairingServer(t, svc)
	deps, _, _, cfgDir := newTestConnectFixture(t, srv)

	var out, stderr bytes.Buffer
	code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), &out, &stderr, deps)
	if code == clikit.ExitOK {
		t.Fatal("expected failure when first poll fails")
	}
	if svc.cancelCalls != 1 {
		t.Fatalf("CancelPairing calls = %d, want 1", svc.cancelCalls)
	}
	combined := out.String() + stderr.String()
	if strings.Contains(combined, testUserCode) || strings.Contains(combined, testFormatted) || strings.Contains(combined, "mc_wk_") {
		t.Fatalf("sensitive value leaked: %q", combined)
	}
	entries, err := os.ReadDir(filepath.Join(cfgDir, appName))
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty state dir was not removed: entries=%v err=%v", entries, err)
	}
}

func TestConnectStartFailureNeverRetriesAndCleansStateDir(t *testing.T) {
	svc := &fakePairingServer{}
	svc.onStart = func(context.Context, *workspacev1.StartPairingRequest) (*workspacev1.StartPairingResponse, error) {
		return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "temporarily unavailable")
	}
	srv := newTLSPairingServer(t, svc)
	deps, _, _, cfgDir := newTestConnectFixture(t, srv)

	if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitUnavailable {
		t.Fatalf("exit = %d, want ExitUnavailable", code)
	}
	if svc.startCalls != 1 || svc.pollCalls != 0 {
		t.Fatalf("unexpected RPC counts: start=%d poll=%d", svc.startCalls, svc.pollCalls)
	}
	entries, err := os.ReadDir(filepath.Join(cfgDir, appName))
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty state dir was not removed: entries=%v err=%v", entries, err)
	}
}

func TestConnectRejectsInvalidServerResponses(t *testing.T) {
	cases := map[string]*workspacev1.StartPairingResponse{
		"bad pairing id":     {PairingId: "bad", UserCode: testUserCode, Environment: testPairEnv, ExpiresAt: timestamppb.New(time.Now().Add(time.Minute))},
		"bad user code":      {PairingId: testPairingID, UserCode: "abcd2345efgh", Environment: testPairEnv, ExpiresAt: timestamppb.New(time.Now().Add(time.Minute))},
		"bad env":            {PairingId: testPairingID, UserCode: testUserCode, Environment: "BAD!", ExpiresAt: timestamppb.New(time.Now().Add(time.Minute))},
		"missing expires_at": {PairingId: testPairingID, UserCode: testUserCode, Environment: testPairEnv},
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			svc := &fakePairingServer{
				onStart: func(context.Context, *workspacev1.StartPairingRequest) (*workspacev1.StartPairingResponse, error) {
					return resp, nil
				},
			}
			srv := newTLSPairingServer(t, svc)
			deps, _, _, _ := newTestConnectFixture(t, srv)
			if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code == clikit.ExitOK {
				t.Fatalf("accepted invalid start response for %s", name)
			}
		})
	}
}

func TestConnectRetriesTransientPollErrorsAndHandlesTerminalStatuses(t *testing.T) {
	t.Run("transient poll error recovers", func(t *testing.T) {
		svc := &fakePairingServer{}
		svc.onPoll = func(call int, _ *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
			switch call {
			case 1:
				return &workspacev1.PollPairingResponse{Pairing: &workspacev1.WorkspacePairing{
					PairingId: testPairingID, Status: workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
					ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Minute)),
				}}, nil
			case 2:
				return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "network blip")
			default:
				return &workspacev1.PollPairingResponse{Pairing: &workspacev1.WorkspacePairing{
					PairingId: testPairingID, Status: workspacev1.PairingStatus_PAIRING_STATUS_APPROVED,
					ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Minute)), WorkspaceId: testWorkspace,
				}}, nil
			}
		}
		srv := newTLSPairingServer(t, svc)
		deps, _, _, _ := newTestConnectFixture(t, srv)
		if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if svc.pollCalls != 3 {
			t.Fatalf("pollCalls = %d, want 3", svc.pollCalls)
		}
	})

	for _, status := range []workspacev1.PairingStatus{
		workspacev1.PairingStatus_PAIRING_STATUS_DENIED,
		workspacev1.PairingStatus_PAIRING_STATUS_CANCELLED,
		workspacev1.PairingStatus_PAIRING_STATUS_EXPIRED,
	} {
		t.Run(status.String(), func(t *testing.T) {
			svc := &fakePairingServer{}
			svc.onPoll = func(call int, _ *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
				st := workspacev1.PairingStatus_PAIRING_STATUS_PENDING
				if call > 1 {
					st = status
				}
				return &workspacev1.PollPairingResponse{Pairing: &workspacev1.WorkspacePairing{
					PairingId: testPairingID, Status: st,
					ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Minute)),
				}}, nil
			}
			srv := newTLSPairingServer(t, svc)
			deps, _, _, cfgDir := newTestConnectFixture(t, srv)
			if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig {
				t.Fatalf("status %s exit = %d, want ExitConfig", status, code)
			}
			entries, err := os.ReadDir(filepath.Join(cfgDir, appName))
			if err != nil || len(entries) != 0 {
				t.Fatalf("empty state dir was not removed: entries=%v err=%v", entries, err)
			}
		})
	}

	t.Run("approved race during cancel warns owner", func(t *testing.T) {
		svc := &fakePairingServer{}
		svc.onCancel = func(*workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error) {
			return &workspacev1.CancelPairingResponse{Pairing: &workspacev1.WorkspacePairing{
				PairingId: testPairingID, Status: workspacev1.PairingStatus_PAIRING_STATUS_APPROVED,
				ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Minute)), WorkspaceId: testWorkspace,
			}}, nil
		}
		srv := newTLSPairingServer(t, svc)
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.sleep = func(context.Context, time.Duration) error { return errors.New("canceled") }
		var out bytes.Buffer
		if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), &out, io.Discard, deps); code == clikit.ExitOK {
			t.Fatal("expected failure after cancel")
		}
		if svc.cancelCalls != 1 || !strings.Contains(out.String(), testWorkspace) || !strings.Contains(out.String(), "Revoke") {
			t.Fatalf("expected approved race warning, cancel=%d out=%q", svc.cancelCalls, out.String())
		}
	})
}

func TestConnectDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	deps, _, _, cfgDir := newTestConnectFixture(t, srv)
	if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code == clikit.ExitOK {
		t.Fatal("pairing succeeded through a redirect")
	}
	if redirected.Load() {
		t.Fatal("pairing client followed a redirect")
	}
	entries, err := os.ReadDir(filepath.Join(cfgDir, appName))
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty state dir was not removed after redirect: entries=%v err=%v", entries, err)
	}
}

func TestConnectStateDirDisjointProtection(t *testing.T) {
	t.Run("disjointFromDirs checks containment, ancestry, and symlinks", func(t *testing.T) {
		root := connectTestRoot(t)
		stateDir := filepath.Join(root, "state")
		stateChild := filepath.Join(stateDir, "child")
		sibling := filepath.Join(root, "sibling")
		parent := filepath.Dir(stateDir)
		for _, dir := range []string{stateChild, sibling} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if !disjointFromDirs(stateDir, sibling) {
			t.Fatal("disjoint sibling directory was rejected")
		}
		for name, target := range map[string]string{
			"equal":  stateDir,
			"parent": parent,
			"child":  stateChild,
		} {
			if disjointFromDirs(stateDir, target) {
				t.Errorf("overlapping %s directory %q was accepted", name, target)
			}
		}
		if runtime.GOOS != "windows" {
			alias := filepath.Join(root, "alias-to-state")
			if err := os.Symlink(stateDir, alias); err != nil {
				t.Fatal(err)
			}
			if disjointFromDirs(stateDir, alias) {
				t.Fatal("symlink alias pointing to stateDir was accepted")
			}
			childAlias := filepath.Join(root, "alias-to-child")
			if err := os.Symlink(stateChild, childAlias); err != nil {
				t.Fatal(err)
			}
			if disjointFromDirs(stateDir, childAlias) {
				t.Fatal("symlink alias pointing inside stateDir was accepted")
			}
		}
	})

	t.Run("configDir inside workdir refuses before StartPairing and cleans empty subdir", func(t *testing.T) {
		svc := &fakePairingServer{}
		srv := newTLSPairingServer(t, svc)
		deps, _, project, _ := newTestConnectFixture(t, srv)
		nestedCfg := filepath.Join(project, "cfg")
		if err := os.Mkdir(nestedCfg, 0o700); err != nil {
			t.Fatal(err)
		}
		deps.configDir = func() (string, error) { return nestedCfg, nil }
		var stderr bytes.Buffer
		code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, &stderr, deps)
		if code != clikit.ExitConfig || svc.startCalls != 0 {
			t.Fatalf("code=%d startCalls=%d stderr=%q, want ExitConfig with 0 StartPairing calls", code, svc.startCalls, stderr.String())
		}
		entries, err := os.ReadDir(filepath.Join(nestedCfg, appName))
		if err != nil || len(entries) != 0 {
			t.Fatalf("empty state subdir was not removed: entries=%v err=%v", entries, err)
		}
	})

	t.Run("configDir inside installation refuses before StartPairing and cleans empty subdir", func(t *testing.T) {
		svc := &fakePairingServer{}
		srv := newTLSPairingServer(t, svc)
		deps, launcher, _, _ := newTestConnectFixture(t, srv)
		installRoot := filepath.Dir(filepath.Dir(launcher))
		nestedCfg := filepath.Join(installRoot, "cfg")
		if err := os.Mkdir(nestedCfg, 0o700); err != nil {
			t.Fatal(err)
		}
		deps.configDir = func() (string, error) { return nestedCfg, nil }
		var stderr bytes.Buffer
		code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, &stderr, deps)
		if code != clikit.ExitConfig || svc.startCalls != 0 {
			t.Fatalf("code=%d startCalls=%d stderr=%q, want ExitConfig with 0 StartPairing calls", code, svc.startCalls, stderr.String())
		}
		entries, err := os.ReadDir(filepath.Join(nestedCfg, appName))
		if err != nil || len(entries) != 0 {
			t.Fatalf("empty state subdir was not removed: entries=%v err=%v", entries, err)
		}
	})
}

func TestConnectIgnoresLocalWallClockExpiration(t *testing.T) {
	// Server timestamps in the past simulate a client wall clock far ahead of the server.
	past := timestamppb.New(time.Now().Add(-2 * time.Hour))
	svc := &fakePairingServer{
		onStart: func(context.Context, *workspacev1.StartPairingRequest) (*workspacev1.StartPairingResponse, error) {
			return &workspacev1.StartPairingResponse{
				PairingId:   testPairingID,
				UserCode:    testUserCode,
				Environment: testPairEnv,
				ExpiresAt:   past,
			}, nil
		},
		onPoll: func(call int, _ *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
			if call == 1 {
				return &workspacev1.PollPairingResponse{Pairing: &workspacev1.WorkspacePairing{
					PairingId: testPairingID,
					Status:    workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
					ExpiresAt: past,
				}}, nil
			}
			return &workspacev1.PollPairingResponse{Pairing: &workspacev1.WorkspacePairing{
				PairingId:   testPairingID,
				Status:      workspacev1.PairingStatus_PAIRING_STATUS_APPROVED,
				ExpiresAt:   past,
				WorkspaceId: testWorkspace,
			}}, nil
		},
	}
	srv := newTLSPairingServer(t, svc)
	deps, _, _, cfgDir := newTestConnectFixture(t, srv)
	deps.sleep = sleepWithContext
	deps.pollInterval = 5 * time.Millisecond
	deps.maxWait = time.Second

	var gotStateDir string
	handoffCalled := false
	deps.handoff = func(_ string, _ *service.Executable, _ []string, cfg config, _ io.Writer) int {
		handoffCalled = true
		gotStateDir = cfg.stateDir
		return clikit.ExitOK
	}
	if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitOK || !handoffCalled {
		t.Fatalf("code=%d handoff=%t, want pairing to succeed using server authority", code, handoffCalled)
	}
	if !strings.HasPrefix(gotStateDir, filepath.Join(cfgDir, appName)+string(filepath.Separator)) {
		t.Fatalf("stateDir %q not inside %q", gotStateDir, cfgDir)
	}
	if svc.pollCalls != 2 || svc.cancelCalls != 0 {
		t.Fatalf("unexpected RPC counts: poll=%d cancel=%d", svc.pollCalls, svc.cancelCalls)
	}
}

func TestConnectWaitLimitReconcilesWithCancel(t *testing.T) {
	newPendingServer := func(onCancel func(*workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error)) *fakePairingServer {
		return &fakePairingServer{
			onPoll: func(int, *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
				return &workspacev1.PollPairingResponse{Pairing: &workspacev1.WorkspacePairing{
					PairingId: testPairingID,
					Status:    workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
					ExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute)),
				}}, nil
			},
			onCancel: onCancel,
		}
	}

	t.Run("approved race keeps held credential and hands off", func(t *testing.T) {
		svc := newPendingServer(func(*workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error) {
			return &workspacev1.CancelPairingResponse{Pairing: &workspacev1.WorkspacePairing{
				PairingId:   testPairingID,
				Status:      workspacev1.PairingStatus_PAIRING_STATUS_APPROVED,
				ExpiresAt:   timestamppb.New(time.Now().Add(10 * time.Minute)),
				WorkspaceId: testWorkspace,
			}}, nil
		})
		srv := newTLSPairingServer(t, svc)
		deps, _, _, _ := newTestConnectFixture(t, srv)
		deps.sleep = sleepWithContext
		deps.pollInterval = 200 * time.Millisecond
		deps.maxWait = 25 * time.Millisecond

		var gotCfg config
		handoffCalled := false
		deps.handoff = func(_ string, _ *service.Executable, _ []string, cfg config, _ io.Writer) int {
			handoffCalled = true
			gotCfg = cfg
			return clikit.ExitOK
		}
		if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitOK || !handoffCalled {
			t.Fatalf("code=%d handoff=%t, want approved credential handoff", code, handoffCalled)
		}
		if svc.cancelCalls != 1 {
			t.Fatalf("cancelCalls=%d, want 1", svc.cancelCalls)
		}
		proofDigest := sha256.Sum256(svc.lastCancel.GetProof())
		if !bytes.Equal(proofDigest[:], svc.lastStart.GetProofSha256()) {
			t.Fatal("CancelPairing did not send the original proof")
		}
		tokenSum := sha256.Sum256([]byte(gotCfg.token))
		if !bytes.Equal(tokenSum[:], svc.polls[0].GetTokenSha256()) {
			t.Fatal("handoff lost or replaced the held machine credential")
		}
	})

	t.Run("cancelled cleans empty state dir without handoff", func(t *testing.T) {
		svc := newPendingServer(nil)
		srv := newTLSPairingServer(t, svc)
		deps, _, _, cfgDir := newTestConnectFixture(t, srv)
		deps.sleep = sleepWithContext
		deps.pollInterval = 200 * time.Millisecond
		deps.maxWait = 25 * time.Millisecond

		handoffCalled := false
		deps.handoff = func(_ string, _ *service.Executable, _ []string, _ config, _ io.Writer) int {
			handoffCalled = true
			return clikit.ExitOK
		}
		if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps); code != clikit.ExitConfig || handoffCalled {
			t.Fatalf("code=%d handoff=%t, want ExitConfig without handoff", code, handoffCalled)
		}
		if svc.cancelCalls != 1 {
			t.Fatalf("cancelCalls=%d, want 1", svc.cancelCalls)
		}
		entries, err := os.ReadDir(filepath.Join(cfgDir, appName))
		if err != nil || len(entries) != 0 {
			t.Fatalf("empty state dir was not removed: entries=%v err=%v", entries, err)
		}
	})

	for name, onCancel := range map[string]func(*workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error){
		"lost cancel reply": func(*workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error) {
			return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "network lost")
		},
		"unexpected pending cancel status": func(*workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error) {
			return &workspacev1.CancelPairingResponse{Pairing: &workspacev1.WorkspacePairing{
				PairingId: testPairingID,
				Status:    workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
				ExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute)),
			}}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc := newPendingServer(onCancel)
			srv := newTLSPairingServer(t, svc)
			deps, _, _, cfgDir := newTestConnectFixture(t, srv)
			deps.sleep = sleepWithContext
			deps.pollInterval = 200 * time.Millisecond
			deps.maxWait = 25 * time.Millisecond

			var stderr bytes.Buffer
			if code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, &stderr, deps); code != clikit.ExitConfig {
				t.Fatalf("code=%d, want ExitConfig", code)
			}
			if svc.cancelCalls != 1 || !strings.Contains(stderr.String(), "/settings/workspaces") || !strings.Contains(stderr.String(), "revoke") {
				t.Fatalf("expected inspect/revoke guidance, cancel=%d stderr=%q", svc.cancelCalls, stderr.String())
			}
			entries, err := os.ReadDir(filepath.Join(cfgDir, appName))
			if err != nil || len(entries) != 0 {
				t.Fatalf("empty state dir was not removed: entries=%v err=%v", entries, err)
			}
		})
	}
}

func TestConnectOneLineTokenEnrollNonInteractiveAndEnablesFileAccess(t *testing.T) {
	enrToken, _, _, err := crypto.GenerateStructuredToken("mc_enr_"+testPairEnv, 0)
	if err != nil {
		t.Fatal(err)
	}
	var gotReq *workspacev1.RedeemConnectTokenRequest
	svc := &fakePairingServer{
		onRedeem: func(req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
			gotReq = req
			cred, _, _, genErr := crypto.GenerateStructuredToken("mc_wk_"+testPairEnv, 0)
			if genErr != nil {
				return nil, genErr
			}
			return &workspacev1.RedeemConnectTokenResponse{
				WorkspaceId:     testWorkspace,
				WorkspaceName:   req.GetName(),
				TenantId:        testTeamID,
				CredentialToken: cred,
			}, nil
		},
	}
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)

	deps, launcher, project, cfgDir := newTestConnectFixture(t, httpSrv)
	deps.transport = func(string) http.RoundTripper { return httpSrv.Client().Transport }
	deps.isTTY = func(any) bool { return false }
	deps.hostname = func() (string, error) { return "my-dev-mac", nil }
	var gotLauncher string
	var gotArgs []string
	var gotCfg config
	deps.handoff = func(l string, _ *service.Executable, args []string, cfg config, _ io.Writer) int {
		gotLauncher, gotArgs, gotCfg = l, slices.Clone(args), cfg
		return clikit.ExitOK
	}

	var stdout, stderr bytes.Buffer
	code := runConnectWithDeps(
		[]string{"--server", httpSrv.URL, "--token", enrToken},
		strings.NewReader(""),
		&stdout,
		&stderr,
		deps,
	)
	if code != clikit.ExitOK {
		t.Fatalf("one-line enroll exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if gotReq == nil || gotReq.GetToken() != enrToken || gotReq.GetName() != "my-dev-mac" {
		t.Fatalf("unexpected redeem request: %+v", gotReq)
	}
	if gotLauncher != launcher || gotCfg.workspaceID != testWorkspace || gotCfg.workdir != project || gotCfg.fileRoot != project {
		t.Fatalf("handoff mismatch: launcher=%q cfg=%+v want project=%q", gotLauncher, gotCfg, project)
	}
	wantArgs := []string{"--server", httpSrv.URL, "--workspace", testWorkspace, "--state-dir", gotCfg.stateDir, "--workdir", project, "--file-root", project}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("canonical args = %q, want %q", gotArgs, wantArgs)
	}
	if !strings.HasPrefix(gotCfg.stateDir, filepath.Join(cfgDir, appName)+string(filepath.Separator)) {
		t.Fatalf("stateDir %q not inside config dir %q", gotCfg.stateDir, cfgDir)
	}
	if strings.Contains(stdout.String(), gotCfg.token) || strings.Contains(stderr.String(), gotCfg.token) {
		t.Fatal("machine credential leaked to output")
	}

	// Verify --no-files opt-out disables fileRoot cleanly.
	gotArgs = nil
	gotCfg = config{}
	stdout.Reset()
	stderr.Reset()
	code = runConnectWithDeps(
		[]string{"--server", httpSrv.URL, "--token", enrToken, "--name", "custom-box", "--no-files"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		deps,
	)
	if code != clikit.ExitOK || gotCfg.fileRoot != "" || slices.Contains(gotArgs, "--file-root") {
		t.Fatalf("--no-files opt-out failed: code=%d cfg=%+v args=%q stderr=%q", code, gotCfg, gotArgs, stderr.String())
	}
}

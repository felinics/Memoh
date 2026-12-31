//go:build linux || darwin

package integration_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

// The external daemon owns PKCE, its local binding and the real Link stream.
// Simulate only the remote IAM ceremony for the already scoped test device.
type deviceIssuer struct {
	iamv1connect.UnimplementedNativeSessionServiceHandler
	server                 *linkServer
	mu                     sync.Mutex
	code, challenge, grant string
	approved               bool
}

func (d *deviceIssuer) StartNativeLogin(_ context.Context, req *iamv1.StartNativeLoginRequest) (*iamv1.StartNativeLoginResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.challenge = req.GetVerifierChallenge()
	d.approved = false
	return &iamv1.StartNativeLoginResponse{UserCode: "ABCD-EFGH", DeviceCode: d.code, IntervalSeconds: 1, ExpiresInSeconds: 300}, nil
}

func (d *deviceIssuer) PollNativeLogin(_ context.Context, req *iamv1.PollNativeLoginRequest) (*iamv1.PollNativeLoginResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	digest := sha256.Sum256([]byte(req.GetVerifier()))
	if !d.approved || req.GetDeviceCode() != d.code || d.challenge != base64.RawURLEncoding.EncodeToString(digest[:]) {
		return nil, connect.NewError(connect.CodeUnauthenticated, "unapproved device")
	}
	d.approved = false
	a := d.server.device
	return &iamv1.PollNativeLoginResponse{
		Status: iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_APPROVED, GrantToken: d.grant,
		UserId: a.user.String(), SessionId: a.input.NativeSessionID.String(), TenantId: iampub.TenantIDFromUUID(a.input.TenantID).String(),
		ContextGeneration: 1, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}, nil
}

func (d *deviceIssuer) IssueNativeTicket(ctx context.Context, req *iamv1.IssueNativeTicketRequest) (*iamv1.IssueNativeTicketResponse, error) {
	s := d.server
	if req.GetAudience() != iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_LINK || req.GetWorkspaceCredentialId() != s.CredentialID.String() ||
		req.GetTenantId() != iampub.TenantIDFromUUID(s.TenantID).String() || req.GetExpectedContextGeneration() != 1 {
		return nil, connect.NewError(connect.CodePermissionDenied, "wrong binding")
	}
	token, err := s.devices.issueLink(ctx, s.API.linkCredentialService, s.device, s.CredentialID)
	if err != nil {
		return nil, err
	}
	return &iamv1.IssueNativeTicketResponse{AccessToken: token, TenantId: req.GetTenantId(), ContextGeneration: 1, ExpiresAt: timestamppb.New(time.Now().Add(time.Minute))}, nil
}

func (d *deviceIssuer) authenticate(r *http.Request) (authctx.AuthContext, error) {
	token := strings.TrimPrefix(r.Header.Get(httpkit.HeaderAuthorization), httpkit.AuthSchemeBearerPrefix)
	if token == "" {
		return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
	}
	if token == d.grant && r.URL.Path == iamv1connect.NativeSessionServiceIssueNativeTicketProcedure {
		return authctx.AuthContext{Plane: authctx.PlaneCustomer, ActorID: d.server.device.user.UUID(), CredentialKind: authctx.CredentialSession, Permissions: []authctx.Permission{iampub.PermNativeSessionManage}}, nil
	}
	return d.server.devices.Authenticate(r.Context(), token)
}

func privateTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func (s *linkServer) ConfigureDaemon(t *testing.T, cmd *exec.Cmd) func() {
	t.Helper()
	issuer := &deviceIssuer{server: s, code: rand.Text(), grant: rand.Text()}
	edge := rpckittest.NewEdgeServer(t, func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
		desc := iamv1.File_memoh_iam_v1_native_session_proto.Services().ByName("NativeSessionService")
		reg.MountRouter(router, desc, func(server *connect.Server) { iamv1connect.RegisterNativeSessionServiceHandler(server, issuer) })
		s.links.RegisterPublic(reg, router)
	}, rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(issuer.authenticate)))
	origin, home := edge.URL(), privateTempDir(t)
	cmd.Env = append(cmd.Env, "HOME="+home, "MEMOHD_SERVER="+origin, "MEMOHD_WORKSPACE="+s.WorkspaceID.String())
	return func() {
		t.Helper()
		config := filepath.Join(home, ".config")
		if runtime.GOOS == "darwin" {
			config = filepath.Join(home, "Library", "Application Support")
		}
		dir := filepath.Join(config, "memohd", "service")
		linkRequireEventually(t, "owner endpoint", func() bool {
			rec, e := owneripc.ReadEndpointRecord(dir)
			return e == nil && rec.PID == cmd.Process.Pid
		})
		owner := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: dir})
		ctx := t.Context()
		start, err := owner.Login(ctx, owneripc.LoginRequest{Action: owneripc.LoginActionBegin, Server: origin, ClientName: "Link test"})
		if err != nil || start.UserCode != "ABCD-EFGH" {
			t.Fatal("start device login", err)
		}
		issuer.mu.Lock()
		issuer.approved = true
		issuer.mu.Unlock()
		login, err := owner.Login(ctx, owneripc.LoginRequest{Action: owneripc.LoginActionPoll, TransactionID: start.TransactionID})
		if err != nil || login.Context == nil || login.Context.SessionID != s.device.input.NativeSessionID.String() {
			t.Fatal("poll device login", err)
		}
		local, err := owner.BindLink(ctx, owneripc.LinkBindingRequest{APIBase: origin, ConnectorBase: origin, WorkspaceID: s.WorkspaceID.String(), CredentialID: s.CredentialID.String(), LinkTenantID: login.Context.TeamID, ExpectedRevision: login.Context.Revision})
		if err != nil || !local.Bound {
			t.Fatal("commit local binding", err)
		}
		linkRequireEventually(t, "first Link ACK", func() bool {
			status, e := owner.WorkspaceStatus(ctx)
			return e == nil && status.Ready && status.CredentialID == s.CredentialID.String() && status.ConnectionGeneration > 0
		})
	}
}

// Count actual program starts independently of the scripted peer's dispatch counter.
func TestMemohdSpawnAcrossProcesses(t *testing.T) {
	dbtest.RequirePostgres(t)
	redistest.RequireRedis(t)
	bin := filepath.Join(privateTempDir(t), "memoh-test")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./cli/memoh") //nolint:gosec // G204: build the unified memoh core in a test-owned directory.
	build.Dir = filepath.Join("..", "..", "..", "..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v: %s", err, output)
	}
	runDaemon := func(t *testing.T, srv *linkServer, project string, run func()) {
		t.Helper()
		daemon := exec.CommandContext(t.Context(), bin, "daemon", "run", "--workdir", project, "--file-root", project) //nolint:gosec // G204: run only the binary built by this test.
		daemon.Env = []string{"PATH=/usr/bin:/bin", "MEMOHD_STATE_DIR=" + t.TempDir()}
		authorize := srv.ConfigureDaemon(t, daemon)
		if err := daemon.Start(); err != nil {
			t.Fatal(err)
		}
		var waitErr error
		done := make(chan struct{})
		go func() {
			waitErr = daemon.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			_ = daemon.Process.Kill()
			<-done
		})
		authorize()
		waitForConnectionRoute(t, srv, srv.WorkspaceID)
		run()
		if err := daemon.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
			if waitErr != nil {
				t.Fatal(waitErr)
			}
		case <-time.After(linkWaitTimeout):
			t.Fatal("daemon shutdown timed out")
		}
	}
	for mode, want := range map[string]string{"delivered": "x", "lost reply": "x", "expired": ""} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cfg, srv, routes := startSpawnHolder(t, mode)
			cfg.Project = t.TempDir()
			runDaemon(t, srv, cfg.Project, func() {
				waitForSharedRoute(t, routes, srv, shared.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: 1, Epoch: 1})
				cfg.runChild(t)
			})
			data, err := os.ReadFile(filepath.Join(cfg.Project, "starts"))
			if want == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected marker after expiration: %v", err)
				}
			} else if err != nil || string(data) != want {
				t.Fatalf("expected one marker, got %d bytes: %v", len(data), err)
			}
		})
	}
	t.Run("committed kill without forward", func(t *testing.T) {
		t.Parallel()
		srv := newLinkServer(t)
		previous := connectLinkDaemon(t, srv, srv.linkWorkspace)
		barrier := linkLaunchExecution(t, srv, srv.WorkspaceID).ID
		if err := previous.stream.Close(); err != nil {
			t.Fatal(err)
		}
		waitForNoConnectionRoute(t, srv)
		routes := srv.redisRoutes(redistest.Connect(t).NewClient(t), 50*time.Millisecond)
		srv.StartRoutedHolder(t, routes)
		project := t.TempDir()
		runDaemon(t, srv, project, func() {
			linkRequireEventually(t, "initial route ready", func() bool {
				_, found, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID)
				return err == nil && found
			})
			_ = barrier
			route, found, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID)
			if err != nil || !found || route.Holder != srv.Receiver.Holder || route.Credential != srv.CredentialID {
				t.Fatalf("missing original daemon route: %v", err)
			}
			target, err := srv.API.Launch(srv.Member(t.Context()), process.LaunchInput{
				TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: domain.NewExecutionID(),
				Script: "printf x >> starts; exec sleep 60", Timeout: 2 * linkWaitTimeout,
			})
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(project, "starts")
			linkRequireEventually(t, "running child", func() bool { data, _ := os.ReadFile(marker); return string(data) == "x" })
			if _, err = srv.API.RequestKill(srv.Member(t.Context()), spi.ProcessKey{WorkspaceID: target.WorkspaceID, ExecutionID: target.ID}); err != nil {
				t.Fatal(err)
			}
			linkRequireEventually(t, "daemon kill result", func() bool { return linkResultOf(t, srv, srv.WorkspaceID, target.ID) == domain.ResultKill })
			got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, target.ID)
			if got.FinalEventID == "" || !got.SameAttempt(target) || got.BootSequence != route.Start || srv.SpawnCount(target.ID) != 1 {
				t.Fatal("expected the original daemon's final event for one launch")
			}
			waitForSharedRoute(t, routes, srv, route)
			if data, err := os.ReadFile(marker); err != nil || string(data) != "x" {
				t.Fatalf("expected one program start, got %d bytes: %v", len(data), err)
			}
		})
	})
}
